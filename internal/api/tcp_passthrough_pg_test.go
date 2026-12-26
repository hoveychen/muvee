package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hoveychen/muvee/internal/auth"
	"github.com/hoveychen/muvee/internal/store"
)

// TestTCPPassthrough_PG drives tcp_tls_passthrough (migration 062) through the
// real create/update handlers, the store and handleTraefikConfig: the admin
// gate, the route requirement, persistence, clearing with the route, the
// generated router, and its absence from the certificate panel.
//
//	TEST_DATABASE_URL=postgres://muvee:muvee@localhost:15432/muvee?sslmode=disable go test ./internal/api/ -run TestTCPPassthrough_PG
func TestTCPPassthrough_PG(t *testing.T) {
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
	t.Setenv("JWT_SECRET", "test-secret-at-least-32-bytes-long!!")
	t.Setenv("GOOGLE_CLIENT_ID", "test-client-id")
	t.Setenv("GOOGLE_CLIENT_SECRET", "test-client-secret")
	authSvc, err := auth.New(st)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	s := &Server{store: st, auth: authSvc, tunnels: newTunnelRegistry(), baseDomain: "a.test"}

	mkUser := func(email, role string) *store.User {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO users (email, name, role) VALUES ($1, 'x', $2) ON CONFLICT (email) DO NOTHING`, email, role); err != nil {
			t.Fatalf("insert user: %v", err)
		}
		u, _ := st.GetUserByEmail(ctx, email)
		t.Cleanup(func() { pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, u.ID) })
		return u
	}
	member := mkUser("tcppt-member@example.com", "member")
	admin := mkUser("tcppt-admin@example.com", "admin")
	t.Cleanup(func() { pool.Exec(ctx, `DELETE FROM projects WHERE domain_prefix LIKE 'tcppt-%'`) })

	create := func(u *store.User, name, extra string) (int, *store.Project) {
		t.Helper()
		body := `{"name":"` + name + `","domain_prefix":"` + name + `","project_type":"image","image_ref":"example.invalid/app:latest","container_port":8080` + extra + `}`
		r := httptest.NewRequest(http.MethodPost, "/api/projects", strings.NewReader(body))
		w := httptest.NewRecorder()
		s.createProject(w, r.WithContext(context.WithValue(ctx, auth.CtxUserKey, u)))
		var p store.Project
		_ = json.Unmarshal(w.Body.Bytes(), &p)
		t.Logf("create %s: %d %.120s", name, w.Code, w.Body.String())
		return w.Code, &p
	}
	const route = `,"tcp_domain_prefix":"tcppt-dev","tcp_host_port":9443`

	if code, _ := create(member, "tcppt-m", route+`,"tcp_tls_passthrough":true`); code != 403 {
		t.Errorf("member create with passthrough = %d, want 403", code)
	}
	if code, _ := create(admin, "tcppt-x", `,"tcp_tls_passthrough":true`); code != 400 {
		t.Errorf("create with passthrough and no route = %d, want 400", code)
	}
	code, p := create(admin, "tcppt-app", route+`,"tcp_tls_passthrough":true`)
	if code != 200 {
		t.Fatalf("admin create = %d", code)
	}
	// The member can edit the project from here on, so only the gate stops them.
	if _, err := pool.Exec(ctx, `INSERT INTO project_members (project_id, user_id) VALUES ($1, $2)`, p.ID, member.ID); err != nil {
		t.Fatal(err)
	}

	update := func(u *store.User, body string) int {
		t.Helper()
		rc := chi.NewRouteContext()
		rc.URLParams.Add("id", p.ID.String())
		c := context.WithValue(context.WithValue(ctx, chi.RouteCtxKey, rc), auth.CtxUserKey, u)
		w := httptest.NewRecorder()
		s.updateProject(w, httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body)).WithContext(c))
		return w.Code
	}
	check := func(step string, wantRoute, wantPass bool) {
		t.Helper()
		got, err := st.GetProject(ctx, p.ID)
		if err != nil || got == nil {
			t.Fatalf("%s: get: %v", step, err)
		}
		if (got.TCPDomainPrefix != nil) != wantRoute || got.TCPTLSPassthrough != wantPass {
			t.Errorf("%s: route=%v passthrough=%v, want %v %v", step, got.TCPDomainPrefix != nil, got.TCPTLSPassthrough, wantRoute, wantPass)
		}
	}
	check("create", true, true)

	if code := update(member, `{"description":"hi"}`); code != 200 {
		t.Errorf("member unrelated edit = %d, want 200", code)
	}
	check("unrelated edit", true, true)
	if code := update(member, `{"tcp_tls_passthrough":false}`); code != 403 {
		t.Errorf("member toggling passthrough = %d, want 403", code)
	}
	check("refused toggle", true, true)

	// Generated config and certificate panel for a running deployment.
	var nodeID string
	if err := pool.QueryRow(ctx, `INSERT INTO nodes (hostname, role, host_ip) VALUES ('tcppt-node-' || gen_random_uuid(), 'deploy', '10.0.0.9') RETURNING id`).Scan(&nodeID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Exec(ctx, `DELETE FROM deployments WHERE node_id = $1`, nodeID)
		pool.Exec(ctx, `DELETE FROM nodes WHERE id = $1`, nodeID)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO deployments (project_id, status, node_id, host_port) VALUES ($1, 'running', $2, 18080)`, p.ID, nodeID); err != nil {
		t.Fatal(err)
	}
	tlsBlock := func() string {
		t.Helper()
		w := httptest.NewRecorder()
		s.handleTraefikConfig(w, httptest.NewRequest(http.MethodGet, "/", nil))
		var cfg struct {
			TCP struct {
				Routers map[string]struct {
					TLS json.RawMessage `json:"tls"`
				} `json:"routers"`
			} `json:"tcp"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &cfg); err != nil {
			t.Fatal(err)
		}
		return string(cfg.TCP.Routers["tcppt-dev-tcp"].TLS)
	}
	if got := tlsBlock(); got != `{"passthrough":true}` {
		t.Errorf("passthrough tls = %s", got)
	}
	for _, c := range s.expectedDomains(ctx) {
		if strings.HasPrefix(c.Domain, "tcppt-dev.") {
			t.Errorf("certificate panel lists passthrough host %s", c.Domain)
		}
	}
	if code := update(admin, `{"tcp_tls_passthrough":false}`); code != 200 {
		t.Errorf("admin toggle off = %d", code)
	}
	check("toggle off", true, false)
	if got := tlsBlock(); got != `{"certResolver":"letsencrypt","domains":[{"main":"tcppt-dev.a.test"}]}` {
		t.Errorf("terminating tls = %s", got)
	}

	// Clearing the route takes passthrough with it, even when the client (an
	// older muveectl) doesn't mention the flag.
	if code := update(admin, `{"tcp_tls_passthrough":true}`); code != 200 {
		t.Errorf("admin toggle on = %d", code)
	}
	if code := update(admin, `{"tcp_domain_prefix":null,"tcp_host_port":null}`); code != 200 {
		t.Errorf("clear route = %d", code)
	}
	check("clear", false, false)
	if code := update(admin, `{"tcp_tls_passthrough":true}`); code != 400 {
		t.Errorf("passthrough without a route = %d, want 400", code)
	}
}
