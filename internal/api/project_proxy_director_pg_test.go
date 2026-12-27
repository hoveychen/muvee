package api

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/hoveychen/muvee/internal/auth"
	"github.com/hoveychen/muvee/internal/scheduler"
	"github.com/hoveychen/muvee/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestProjectProxy_DirectorStripsForgeries_PG drives the real
// handleProjectProxy against a recording backend: the unit tests pin
// applyForwardedUserHeaders, this pins that the Director actually calls it
// (and drops Authorization / platform cookies) on the wire.
func TestProjectProxy_DirectorStripsForgeries_PG(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping Postgres integration test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := store.Migrate(ctx, pool, "../../db/migrations"); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st := store.New(pool)

	const email = "proxy-director-test@example.com"
	if _, err := pool.Exec(ctx, `INSERT INTO users (email, name) VALUES ($1, 'Real Proxy User') ON CONFLICT (email) DO UPDATE SET name = EXCLUDED.name`, email); err != nil {
		t.Fatal(err)
	}
	owner, err := st.GetUserByEmail(ctx, email)
	if err != nil || owner == nil {
		t.Fatalf("get user: %v", err)
	}

	// Recording tenant backend.
	got := make(chan *http.Request, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Clone(context.Background())
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(backend.Close)
	host, portStr, _ := net.SplitHostPort(strings.TrimPrefix(backend.URL, "http://"))
	port, _ := strconv.Atoi(portStr)

	node, err := st.UpsertNode(ctx, &store.Node{Hostname: "proxy-director-test-node", Role: store.NodeRoleDeploy, HostIP: host})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM nodes WHERE id = $1`, node.ID) })
	p, err := st.CreateProject(ctx, &store.Project{Name: "proxy-director-test", DomainPrefix: "proxy-director-test",
		OwnerID: owner.ID, ProjectType: store.ProjectTypeDeployment, ContainerPort: 8080})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE id = $1`, p.ID) })
	d, err := st.CreateDeployment(ctx, &store.Deployment{ProjectID: p.ID, NodeID: &node.ID, ImageTag: "example.invalid/x:1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetDeploymentHostPort(ctx, d.ID, port); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateDeploymentStatus(ctx, d.ID, store.DeploymentStatusRunning, ""); err != nil {
		t.Fatal(err)
	}

	s := &Server{store: st, sched: scheduler.New(st)}
	r := chi.NewRouter()
	r.With(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), auth.CtxUserKey, owner)))
		})
	}).HandleFunc("/api/projects/{id}/proxy/*", s.handleProjectProxy)

	req := httptest.NewRequest(http.MethodGet, "/api/projects/"+p.ID.String()+"/proxy/hello?x=1", nil)
	req.Header.Set("Authorization", "Bearer mvt_secret")
	forged := map[string]string{
		"X-Forwarded-User":          "attacker@evil.test",
		"X-Forwarded-User-Id":       "spoofed-uid",
		"X-Forwarded-User-Name":     "Spoofed Admin",
		"X-Forwarded-User-Provider": "google",
		"X-Muvee-Caller-Project":    "spoofed-project",
		"X-Forwarded-Prefix":        "/evil",
		"X-Forwarded-Method":        "DELETE",
		"Forwarded":                 "for=1.2.3.4;proto=https",
	}
	for k, v := range forged {
		req.Header.Set(k, v)
	}
	// '_' spellings land under keys Set never touches.
	req.Header["X_Forwarded_User_Id"] = []string{"spoofed-uid-underscore"}
	req.Header["X_Forwarded_User"] = []string{"attacker@evil.test"}
	req.Header["X_Forwarded_Proto"] = []string{"http"}
	// Traefik-written canonical value must survive.
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Cookie", "muvee_session=platform-secret; app_pref=dark")

	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("proxy status = %d body=%s", w.Code, w.Body.String())
	}
	var b *http.Request
	select {
	case b = <-got:
	default:
		t.Fatal("backend received no request")
	}

	if b.URL.Path != "/hello" || b.URL.RawQuery != "x=1" {
		t.Errorf("backend path = %q?%q, want /hello?x=1", b.URL.Path, b.URL.RawQuery)
	}
	if v := b.Header.Get("X-Forwarded-User"); v != email {
		t.Errorf("X-Forwarded-User = %q, want %q", v, email)
	}
	if v := b.Header.Get("X-Forwarded-User-Name"); v != "Real Proxy User" {
		t.Errorf("X-Forwarded-User-Name = %q, want the real name", v)
	}
	if v := b.Header.Get("X-Forwarded-Proto"); v != "https" {
		t.Errorf("X-Forwarded-Proto = %q, want https (Traefik-written canonical kept)", v)
	}
	if v := b.Header.Get("Authorization"); v != "" {
		t.Errorf("Authorization leaked to tenant: %q", v)
	}
	if c := b.Header.Get("Cookie"); strings.Contains(c, "muvee_session") || !strings.Contains(c, "app_pref=dark") {
		t.Errorf("Cookie = %q, want platform cookie stripped and app_pref kept", c)
	}
	for k, vs := range b.Header {
		norm := http.CanonicalHeaderKey(strings.ReplaceAll(k, "_", "-"))
		switch {
		case norm == "X-Forwarded-User-Id", norm == "X-Forwarded-User-Provider",
			strings.HasPrefix(norm, "X-Muvee-Caller-"),
			norm == "X-Forwarded-Prefix", norm == "X-Forwarded-Method", norm == "Forwarded":
			t.Errorf("forged header reached tenant: %s: %v", k, vs)
		case strings.Contains(k, "_"):
			t.Errorf("underscore header reached tenant: %s: %v", k, vs)
		}
		for _, v := range vs {
			if strings.Contains(v, "evil.test") || strings.Contains(v, "spoofed") {
				t.Errorf("spoofed value reached tenant: %s: %q", k, v)
			}
		}
	}
}
