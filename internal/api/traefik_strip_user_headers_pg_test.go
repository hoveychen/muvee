package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hoveychen/muvee/internal/store"
)

// TestTraefikConfig_StripForwardedUserHeaders_PG drives handleTraefikConfig
// against a real database and checks that every router that reaches a tenant
// — deployed projects (private and public), their custom-domain aliases, bypass
// paths, live tunnels (project-bound and project-less, with and without auth),
// domain-only placeholders (private and public) and the Cloudflare Tunnel
// siblings of all of these — runs muvee-strip-user-headers FIRST, so a
// client-sent X-Forwarded-User* header never reaches the tenant. ForwardAuth
// routes keep their auth middleware right after it (so the platform values are
// written back) and embed-bridge last.
//
//	docker run -d -p 15432:5432 -e POSTGRES_USER=muvee -e POSTGRES_PASSWORD=muvee -e POSTGRES_DB=muvee postgres:16-alpine
//	TEST_DATABASE_URL=postgres://muvee:muvee@localhost:15432/muvee?sslmode=disable go test ./internal/api/ -run TestTraefikConfig_StripForwardedUserHeaders_PG
func TestTraefikConfig_StripForwardedUserHeaders_PG(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping Postgres integration test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	// Cleanups run in reverse before pool.Close (t.Cleanup would run after it).
	var cleanups []func()
	defer func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	}()
	if err := store.Migrate(ctx, pool, "../../db/migrations"); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st := store.New(pool)

	if _, err := pool.Exec(ctx,
		`INSERT INTO users (email, name, role) VALUES ('xfus-traefik@example.com', 'xf', 'admin')
		 ON CONFLICT (email) DO NOTHING`); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	owner, _ := st.GetUserByEmail(ctx, "xfus-traefik@example.com")

	var nodeID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO nodes (hostname, role, host_ip) VALUES ('xfus-node-' || gen_random_uuid(), 'deploy', '10.0.0.11')
		 RETURNING id`).Scan(&nodeID); err != nil {
		t.Fatalf("insert node: %v", err)
	}
	cleanups = append(cleanups, func() { pool.Exec(ctx, `DELETE FROM nodes WHERE id = $1`, nodeID) })

	deploy := func(prefix, accessMode, bypass, alias string, port int) *store.Project {
		t.Helper()
		p, err := st.CreateProject(ctx, &store.Project{Name: prefix, DomainPrefix: prefix, OwnerID: owner.ID})
		if err != nil {
			t.Fatalf("create project %s: %v", prefix, err)
		}
		cleanups = append(cleanups, func() { pool.Exec(ctx, `DELETE FROM projects WHERE id = $1`, p.ID) })
		if _, err := pool.Exec(ctx, `UPDATE projects SET access_mode = $2, auth_bypass_paths = $3 WHERE id = $1`,
			p.ID, accessMode, bypass); err != nil {
			t.Fatalf("update project %s: %v", prefix, err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO deployments (project_id, status, node_id, host_port) VALUES ($1, 'running', $2, $3)`,
			p.ID, nodeID, port); err != nil {
			t.Fatalf("insert deployment %s: %v", prefix, err)
		}
		if alias != "" {
			if _, err := st.AddProjectAlias(ctx, p.ID, alias); err != nil {
				t.Fatalf("add alias %s: %v", alias, err)
			}
		}
		return p
	}
	domainOnly := func(prefix, accessMode, bypass string) *store.Project {
		t.Helper()
		p, err := st.CreateProject(ctx, &store.Project{
			Name: prefix, ProjectType: store.ProjectTypeDomainOnly, DomainPrefix: prefix, OwnerID: owner.ID,
		})
		if err != nil {
			t.Fatalf("create domain_only %s: %v", prefix, err)
		}
		cleanups = append(cleanups, func() { pool.Exec(ctx, `DELETE FROM projects WHERE id = $1`, p.ID) })
		if _, err := pool.Exec(ctx, `UPDATE projects SET access_mode = $2, auth_bypass_paths = $3 WHERE id = $1`,
			p.ID, accessMode, bypass); err != nil {
			t.Fatalf("update domain_only %s: %v", prefix, err)
		}
		return p
	}

	deploy("xfus-priv", "private", "/health\n/api/public/*", "xfus-priv.example.org", 18091)
	deploy("xfus-pub", "public", "", "xfus-pub.example.org", 18092)
	domainOnly("xfus-bound", "private", "/ping")
	domainOnly("xfus-dpriv", "private", "/hook")
	domainOnly("xfus-dpub", "public", "")

	tunnels := newTunnelRegistry()
	tc := func(auth bool) *tunnelConn {
		return &tunnelConn{userEmail: "xfus-traefik@example.com", authRequired: auth, connectedAt: time.Now(), streams: map[uint32]*tunnelStream{}}
	}
	tunnels.register("xfus-bound", tc(false))
	tunnels.register("t-xfus-fox", tc(true))
	tunnels.register("t-xfus-open", tc(false))

	s := &Server{
		store: st, tunnels: tunnels,
		baseDomain:       "site-a.test",
		baseDomains:      []string{"site-a.test", "cfdemo.com"},
		cfTunnelDomains:  []string{"cfdemo.com"},
		authServiceURL:   "http://authservice:4181",
		tunnelBackendURL: "http://muvee-server:8080",
	}
	w := httptest.NewRecorder()
	s.handleTraefikConfig(w, httptest.NewRequest(http.MethodGet, "/api/traefik/config", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("traefik config: %d %s", w.Code, w.Body.String())
	}
	var cfg traefikDynamicConfig
	if err := json.Unmarshal(w.Body.Bytes(), &cfg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	assertTraefikRefsResolve(t, &cfg)

	aliasRouter := func(host string) string {
		for name, r := range cfg.HTTP.Routers {
			if r.Rule == "Host(`"+host+"`)" {
				return name
			}
		}
		t.Fatalf("alias router for %s not generated", host)
		return ""
	}
	privAlias := aliasRouter("xfus-priv.example.org")
	pubAlias := aliasRouter("xfus-pub.example.org")

	const strip = "muvee-strip-user-headers"
	chain := func(name string) []string {
		t.Helper()
		r, ok := cfg.HTTP.Routers[name]
		if !ok {
			t.Errorf("router %q not generated", name)
			return nil
		}
		return r.Middlewares
	}
	expect := func(name string, want ...string) {
		t.Helper()
		if got := chain(name); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("router %q middlewares = %v, want %v", name, got, want)
		}
	}

	// Explicit per-kind chains. Authenticated: strip → auth → embed-bridge.
	// Public: strip → embed-bridge. Bypass: strip → cookie strip.
	eb := embedBridgeMiddlewareName
	sf := stripFwdSessionMiddlewareName
	// Cloudflare Tunnel siblings additionally strip the forgeable forwarding
	// headers right after the identity strip, ahead of ForwardAuth.
	cs := "muvee-strip-cf-forwarded"
	for _, sfx := range []string{"", cfTunnelRouterSuffix} {
		var c []string
		if sfx != "" {
			c = []string{cs}
		}
		w := func(rest ...string) []string { return append(append([]string{strip}, c...), rest...) }
		expect("xfus-priv"+sfx, w("xfus-priv-auth", eb)...)
		expect("xfus-priv-bypass-0"+sfx, w(sf)...)
		expect("xfus-priv-bypass-1"+sfx, w(sf)...)
		expect("xfus-pub"+sfx, w(eb)...)
		expect("tunnel-xfus-bound"+sfx, w("tunnel-xfus-bound-auth", eb)...)
		expect("tunnel-xfus-bound-bypass-0"+sfx, w(sf)...)
		expect("tunnel-t-xfus-fox"+sfx, w("tunnel-t-xfus-fox-auth", eb)...)
		expect("tunnel-t-xfus-open"+sfx, w(eb)...)
		expect("domain-xfus-dpriv"+sfx, w("domain-xfus-dpriv-auth", eb)...)
		expect("domain-xfus-dpriv-bypass-0"+sfx, w(sf)...)
		expect("domain-xfus-dpub"+sfx, w(eb)...)
	}
	// Every cftunnel router (tenant, /_oauth device-flow, panel) strips the
	// forgeable forwarding headers before anything reads them; no websecure
	// router does.
	for name, r := range cfg.HTTP.Routers {
		onCF := len(r.EntryPoints) == 1 && r.EntryPoints[0] == cfTunnelEntryPoint
		idx := -1
		for i, m := range r.Middlewares {
			if m == cs {
				idx = i
			}
		}
		wantIdx := -1
		if onCF {
			wantIdx = 0
			if len(r.Middlewares) > 0 && r.Middlewares[0] == strip {
				wantIdx = 1
			}
		}
		if idx != wantIdx {
			t.Errorf("router %q (cftunnel=%v) middlewares = %v, want %s at index %d", name, onCF, r.Middlewares, cs, wantIdx)
		}
	}
	// Aliases inherit the primary router's chain (the copy is taken after the
	// strip middleware is in place), and get their own bypass routers.
	expect(privAlias, strip, "xfus-priv-auth", eb)
	expect(privAlias+"-bypass-0", strip, sf)
	expect(privAlias+"-bypass-1", strip, sf)
	expect(pubAlias, strip, eb)

	// Sweep: every router that is not an authservice /_oauth route or the
	// control panel reaches a tenant and must strip first, exactly once.
	tenant := 0
	for name, r := range cfg.HTTP.Routers {
		if r.Service == deviceFlowServiceName || name == "panel"+cfTunnelRouterSuffix {
			for _, m := range r.Middlewares {
				if m == strip {
					t.Errorf("non-tenant router %q unexpectedly carries %s: %v", name, strip, r.Middlewares)
				}
			}
			continue
		}
		tenant++
		if len(r.Middlewares) == 0 || r.Middlewares[0] != strip {
			t.Errorf("tenant router %q middlewares = %v, want %s first", name, r.Middlewares, strip)
		}
		n := 0
		for _, m := range r.Middlewares {
			if m == strip {
				n++
			}
		}
		if n != 1 {
			t.Errorf("tenant router %q lists %s %d times: %v", name, strip, n, r.Middlewares)
		}
	}
	// 11 routers per entrypoint (ACME + Cloudflare Tunnel sibling) + 4 alias
	// routers; more only if another test left rows behind.
	if tenant < 26 {
		t.Errorf("swept %d tenant routers, expected the fixture to produce at least 26", tenant)
	}
	checkStripUserHeadersMiddleware(t, &cfg)
}
