package api

import (
	"net/http"
	"strings"
	"testing"
)

func cfTunnelTestServer() *Server {
	return &Server{
		baseDomain:      "muveeai.com",
		baseDomains:     []string{"muveeai.com", "cfdemo.com"},
		cfTunnelDomains: []string{"cfdemo.com"},
		authServiceURL:  "http://muvee-authservice:4181",
	}
}

// A project prefix served under an ACME base and a tunnel base must split into
// the ACME router (websecure, one cert per ACME host) and a `_cf` sibling on
// cftunnel with no TLS — including the path-scoped bypass/device-flow routers.
func TestApplyCFTunnelDomainsSplitsRouters(t *testing.T) {
	s := cfTunnelTestServer()
	hosts := s.hostsForPrefix("foo")
	cfg := traefikDynamicConfig{HTTP: &traefikHTTP{
		Routers:  map[string]traefikRouter{},
		Services: map[string]traefikService{},
	}}
	tls := &traefikTLS{CertResolver: "letsencrypt", Domains: tlsDomainsFor(hosts)}
	cfg.HTTP.Routers["foo"] = traefikRouter{
		Rule:        hostMatchRule(hosts),
		EntryPoints: []string{"websecure"},
		Service:     "foo",
		TLS:         tls,
		Middlewares: []string{"foo-auth", embedBridgeMiddlewareName},
	}
	addDeviceFlowRouter(&cfg, "foo", hosts, tls, "project:p-foo")

	s.applyCFTunnelDomains(&cfg)

	acme := cfg.HTTP.Routers["foo"]
	if acme.Rule != "Host(`foo.muveeai.com`)" {
		t.Errorf("ACME router rule = %q", acme.Rule)
	}
	if acme.TLS == nil || len(acme.TLS.Domains) != 1 || acme.TLS.Domains[0].Main != "foo.muveeai.com" {
		t.Errorf("ACME router TLS = %+v, want one cert for foo.muveeai.com", acme.TLS)
	}
	if len(tls.Domains) != 2 {
		t.Errorf("shared TLS block was mutated in place: %+v", tls.Domains)
	}

	cf, ok := cfg.HTTP.Routers["foo_cf"]
	if !ok {
		t.Fatal("tunnel sibling foo_cf not emitted")
	}
	if cf.Rule != "Host(`foo.cfdemo.com`)" || cf.TLS != nil {
		t.Errorf("tunnel router = rule %q TLS %+v, want Host(`foo.cfdemo.com`) without TLS", cf.Rule, cf.TLS)
	}
	if len(cf.EntryPoints) != 1 || cf.EntryPoints[0] != "cftunnel" {
		t.Errorf("tunnel router entrypoints = %v, want [cftunnel]", cf.EntryPoints)
	}
	if len(cf.Middlewares) != 3 || cf.Middlewares[0] != cfStripName || cf.Middlewares[1] != "foo-auth" {
		t.Errorf("tunnel router lost the auth chain (want CF strip, then it): %v", cf.Middlewares)
	}

	df := cfg.HTTP.Routers["foo-device-flow_cf"]
	if df.Rule != "Host(`foo.cfdemo.com`) && PathPrefix(`/_oauth`)" || df.Priority != 200 {
		t.Errorf("device-flow sibling = %+v", df)
	}
	// The tunnel sibling keeps the X-Muvee-Aud injection (BACKLOG-20261117-007).
	if len(df.Middlewares) != 2 || df.Middlewares[0] != cfStripName || df.Middlewares[1] != "foo-aud" {
		t.Errorf("device-flow sibling middlewares = %v, want [%s foo-aud]", df.Middlewares, cfStripName)
	}
	if got := cfg.HTTP.Routers["foo-device-flow"].Rule; got != "Host(`foo.muveeai.com`) && PathPrefix(`/_oauth`)" {
		t.Errorf("ACME device-flow rule = %q", got)
	}
}

// With CF_TUNNEL_DOMAINS unset the config must be byte-identical to before.
func TestApplyCFTunnelDomainsNoop(t *testing.T) {
	s := &Server{baseDomain: "muveeai.com", baseDomains: []string{"muveeai.com", "muvee.ai"}}
	hosts := s.hostsForPrefix("foo")
	cfg := traefikDynamicConfig{HTTP: &traefikHTTP{
		Routers: map[string]traefikRouter{"foo": {
			Rule:        hostMatchRule(hosts),
			EntryPoints: []string{"websecure"},
			TLS:         &traefikTLS{CertResolver: "letsencrypt", Domains: tlsDomainsFor(hosts)},
		}},
		Services: map[string]traefikService{},
	}}
	s.applyCFTunnelDomains(&cfg)
	if len(cfg.HTTP.Routers) != 1 || cfg.HTTP.Routers["foo"].Rule != hostMatchRule(hosts) {
		t.Errorf("routers changed with no tunnel domains: %+v", cfg.HTTP.Routers)
	}
}

// A router whose hosts are all tunnel hosts moves wholesale; a TCP route drops
// its tunnel hosts (SNI passthrough doesn't survive the tunnel).
func TestApplyCFTunnelDomainsTunnelOnlyAndTCP(t *testing.T) {
	s := cfTunnelTestServer()
	cfg := traefikDynamicConfig{
		HTTP: &traefikHTTP{
			Routers: map[string]traefikRouter{"alias": {
				Rule:        "Host(`shop.cfdemo.com`)",
				EntryPoints: []string{"websecure"},
				TLS:         &traefikTLS{CertResolver: "letsencrypt"},
			}},
			Services: map[string]traefikService{},
		},
	}
	s.addTCPRoute(&cfg, tcpDep("lkturn", intp(5349)))
	s.applyCFTunnelDomains(&cfg)

	if _, ok := cfg.HTTP.Routers["alias"]; ok {
		t.Error("tunnel-only router kept its ACME original")
	}
	if r := cfg.HTTP.Routers["alias_cf"]; r.Rule != "Host(`shop.cfdemo.com`)" || r.TLS != nil {
		t.Errorf("alias_cf = %+v", r)
	}

	tcp := cfg.TCP.Routers["lkturn-tcp"]
	if tcp.Rule != "HostSNI(`lkturn.muveeai.com`)" {
		t.Errorf("TCP rule = %q, want only the ACME host", tcp.Rule)
	}
	if len(tcp.TLS.Domains) != 1 {
		t.Errorf("TCP TLS domains = %+v", tcp.TLS.Domains)
	}
}

func TestApplyCFTunnelDomainsPanelRouters(t *testing.T) {
	s := cfTunnelTestServer()
	cfg := traefikDynamicConfig{}
	s.applyCFTunnelDomains(&cfg)

	panel := cfg.HTTP.Routers["panel_cf"]
	if panel.Rule != "(Host(`cfdemo.com`) || Host(`app.cfdemo.com`))" || panel.Service != "muvee@docker" {
		t.Errorf("panel_cf = %+v", panel)
	}
	oauth := cfg.HTTP.Routers["panel-oauth_cf"]
	if oauth.Service != deviceFlowServiceName || oauth.Priority != 200 {
		t.Errorf("panel-oauth_cf = %+v", oauth)
	}
	// The panel hosts include the central sign-in host: a client-sent
	// X-Muvee-Aud must be deleted there (BACKLOG-20261117-007).
	if len(oauth.Middlewares) != 2 || oauth.Middlewares[0] != cfStripName || oauth.Middlewares[1] != clearAudMiddlewareName {
		t.Errorf("panel-oauth_cf middlewares = %v, want [%s %s]", oauth.Middlewares, cfStripName, clearAudMiddlewareName)
	}
	if h := cfg.HTTP.Middlewares[clearAudMiddlewareName].Headers; h == nil || len(h.CustomRequestHeaders) != 1 || h.CustomRequestHeaders["X-Muvee-Aud"] != "" {
		t.Errorf("clear-aud middleware = %+v", h)
	} else if _, ok := h.CustomRequestHeaders["X-Muvee-Aud"]; !ok {
		t.Error("clear-aud middleware does not name X-Muvee-Aud")
	}
	if svc := cfg.HTTP.Services[deviceFlowServiceName]; len(svc.LoadBalancer.Servers) != 1 {
		t.Errorf("authservice backend not declared: %+v", svc)
	}
}

func TestIsCFTunnelHost(t *testing.T) {
	s := cfTunnelTestServer()
	for host, want := range map[string]bool{
		"cfdemo.com":         true,
		"foo.cfdemo.com":     true,
		"APP.cfdemo.com:443": true,
		"foo.muveeai.com":    false,
		"notcfdemo.com":      false,
		"shop.example.org":   false,
	} {
		if got := s.isCFTunnelHost(host); got != want {
			t.Errorf("isCFTunnelHost(%q) = %v, want %v", host, got, want)
		}
	}
}

// cfStripName is the middleware that removes client-forgeable forwarding
// headers on the cftunnel entrypoint (which trusts 127.0.0.1, i.e. cloudflared,
// so Traefik keeps whatever X-Forwarded-Host/... the client sent through CF).
const cfStripName = "muvee-strip-cf-forwarded"

// checkCFStripFirst asserts chain carries cfStripName exactly once, right
// after muvee-strip-user-headers when that leads (else first), and therefore
// ahead of every -auth / -aud middleware.
func checkCFStripFirst(t *testing.T, name string, chain []string) {
	t.Helper()
	want := 0
	if len(chain) > 0 && chain[0] == stripUserHeadersMiddlewareName {
		want = 1
	}
	n, at := 0, -1
	for i, m := range chain {
		if m == cfStripName {
			n++
			at = i
		}
	}
	if n != 1 || at != want {
		t.Errorf("router %q middlewares = %v, want %s once at index %d", name, chain, cfStripName, want)
	}
}

// T-c: every `_cf` sibling — project, bypass, device-flow, alias, tunnel,
// domain-only alike, whatever its chain — and the generated panel_cf /
// panel-oauth_cf strip the forgeable forwarding headers before ForwardAuth
// reads them; the ACME originals do not (websecure trusts no one, so Traefik
// already rewrote them). X-Forwarded-For and -Proto are kept: deleting them in
// a headers middleware drops cloudflared's https and the client IP for good.
func TestApplyCFTunnelDomainsStripsForwardedHeaders(t *testing.T) {
	s := cfTunnelTestServer()
	hosts := s.hostsForPrefix("foo")
	cfg := traefikDynamicConfig{HTTP: &traefikHTTP{
		Routers:  map[string]traefikRouter{},
		Services: map[string]traefikService{},
	}}
	tls := &traefikTLS{CertResolver: "letsencrypt", Domains: tlsDomainsFor(hosts)}
	strip := stripUserHeadersMiddlewareName
	cfg.HTTP.Routers["foo"] = traefikRouter{Rule: hostMatchRule(hosts), EntryPoints: []string{"websecure"}, TLS: tls,
		Middlewares: []string{strip, "foo-auth", embedBridgeMiddlewareName}}
	cfg.HTTP.Routers["foo-bypass-0"] = traefikRouter{Rule: hostMatchRule(hosts) + " && PathPrefix(`/api/public`)", EntryPoints: []string{"websecure"}, TLS: tls,
		Middlewares: []string{strip, stripFwdSessionMiddlewareName}, Priority: 100}
	cfg.HTTP.Routers["pub"] = traefikRouter{Rule: hostMatchRule(s.hostsForPrefix("pub")), EntryPoints: []string{"websecure"}, TLS: tls,
		Middlewares: []string{strip, embedBridgeMiddlewareName}}
	cfg.HTTP.Routers["alias"] = traefikRouter{Rule: "Host(`shop.cfdemo.com`)", EntryPoints: []string{"websecure"}, TLS: tls,
		Middlewares: []string{strip, "foo-auth", embedBridgeMiddlewareName}}
	cfg.HTTP.Routers["bare"] = traefikRouter{Rule: "Host(`bare.cfdemo.com`)", EntryPoints: []string{"websecure"}}
	addDeviceFlowRouter(&cfg, "foo", hosts, tls, "project:p-foo")

	s.applyCFTunnelDomains(&cfg)

	siblings := 0
	for name, r := range cfg.HTTP.Routers {
		onCF := len(r.EntryPoints) == 1 && r.EntryPoints[0] == cfTunnelEntryPoint
		if !onCF {
			for _, m := range r.Middlewares {
				if m == cfStripName {
					t.Errorf("ACME router %q carries %s: %v", name, cfStripName, r.Middlewares)
				}
			}
			continue
		}
		siblings++
		checkCFStripFirst(t, name, r.Middlewares)
	}
	for _, name := range []string{"foo_cf", "foo-bypass-0_cf", "pub_cf", "alias_cf", "bare_cf", "foo-device-flow_cf", "panel_cf", "panel-oauth_cf"} {
		if _, ok := cfg.HTTP.Routers[name]; !ok {
			t.Errorf("router %q not generated", name)
		}
	}
	if siblings != 8 {
		t.Errorf("swept %d cftunnel routers, want 8", siblings)
	}
	// The rest of each chain is untouched and in order.
	if got := strings.Join(cfg.HTTP.Routers["foo_cf"].Middlewares, ","); got != strings.Join([]string{strip, cfStripName, "foo-auth", embedBridgeMiddlewareName}, ",") {
		t.Errorf("foo_cf chain = %s", got)
	}
	if got := strings.Join(cfg.HTTP.Routers["foo-device-flow_cf"].Middlewares, ","); got != cfStripName+",foo-aud" {
		t.Errorf("foo-device-flow_cf chain = %s", got)
	}
	if got := strings.Join(cfg.HTTP.Routers["panel_cf"].Middlewares, ","); got != cfStripName+",strip-internal-key@file,block-internal-api@file" {
		t.Errorf("panel_cf chain = %s", got)
	}
	if got := strings.Join(cfg.HTTP.Routers["panel-oauth_cf"].Middlewares, ","); got != cfStripName+","+clearAudMiddlewareName {
		t.Errorf("panel-oauth_cf chain = %s", got)
	}
	// ACME originals keep their chain byte for byte.
	if got := strings.Join(cfg.HTTP.Routers["foo"].Middlewares, ","); got != strings.Join([]string{strip, "foo-auth", embedBridgeMiddlewareName}, ",") {
		t.Errorf("ACME foo chain = %s", got)
	}

	checkCFStripMiddleware(t, &cfg)
}

func checkCFStripMiddleware(t *testing.T, cfg *traefikDynamicConfig) {
	t.Helper()
	mw, ok := cfg.HTTP.Middlewares[cfStripName]
	if !ok || mw.Headers == nil || mw.ForwardAuth != nil || mw.Plugin != nil {
		t.Fatalf("%s = %+v (declared=%v), want a plain headers middleware", cfStripName, mw, ok)
	}
	got := mw.Headers.CustomRequestHeaders
	want := []string{"X-Forwarded-Host", "X-Forwarded-Uri", "X-Forwarded-Method", "X-Forwarded-Prefix", "X-Forwarded-Port", "X-Real-Ip"}
	if len(got) != len(want) {
		t.Errorf("%s headers = %v, want exactly %v", cfStripName, got, want)
	}
	for _, h := range want {
		if v, ok := got[h]; !ok || v != "" {
			t.Errorf("%s[%q] = %q (present=%v), want present with \"\"", cfStripName, h, v, ok)
		}
	}
	for k := range got {
		if c := http.CanonicalHeaderKey(k); c == "X-Forwarded-For" || c == "X-Forwarded-Proto" {
			t.Errorf("%s deletes %s: cloudflared's value would be lost (scheme falls back to http)", cfStripName, k)
		}
	}
}

// No CF_TUNNEL_DOMAINS → the CF strip middleware is not even declared.
func TestApplyCFTunnelDomainsNoopNoCFStrip(t *testing.T) {
	s := &Server{baseDomain: "muveeai.com", baseDomains: []string{"muveeai.com"}}
	cfg := traefikDynamicConfig{HTTP: &traefikHTTP{Routers: map[string]traefikRouter{}, Services: map[string]traefikService{}}}
	s.applyCFTunnelDomains(&cfg)
	if _, ok := cfg.HTTP.Middlewares[cfStripName]; ok {
		t.Errorf("%s declared without tunnel domains", cfStripName)
	}
}

// A passthrough TCP route loses its tunnel hosts like any TCP route, but must
// not gain cert domains; when every base is a tunnel it disappears.
func TestApplyCFTunnelDomainsPassthroughTCP(t *testing.T) {
	s := cfTunnelTestServer()
	cfg := traefikDynamicConfig{}
	s.addTCPRoute(&cfg, passthroughDep("dev", 9443))
	s.applyCFTunnelDomains(&cfg)
	r := cfg.TCP.Routers["dev-tcp"]
	if r.Rule != "HostSNI(`dev.muveeai.com`)" {
		t.Errorf("rule = %q, want only the ACME host", r.Rule)
	}
	if got := mustJSON(t, r.TLS); got != `{"passthrough":true}` {
		t.Errorf("tls = %s, want passthrough only", got)
	}

	s.cfTunnelDomains = s.baseDomains
	cfg = traefikDynamicConfig{}
	s.addTCPRoute(&cfg, passthroughDep("dev", 9443))
	s.applyCFTunnelDomains(&cfg)
	cfg.pruneEmpty()
	if cfg.TCP != nil {
		t.Errorf("tcp section left behind with only tunnel bases: %+v", cfg.TCP)
	}
}
