package api

import (
	"bufio"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"testing"
)

// forwardedUserHeaderSet is every identity header muvee (authservice, the CLI
// proxy) ever hands a tenant. A client must never be able to supply any of
// them: on routes without ForwardAuth (bypass paths, public projects) Traefik
// would otherwise forward a client-sent value verbatim, and on ForwardAuth
// routes it only replaces the headers listed in authResponseHeaders.
var forwardedUserHeaderSet = []string{
	"X-Forwarded-User",
	"X-Forwarded-User-Id",
	"X-Forwarded-User-Name",
	"X-Forwarded-User-Avatar",
	"X-Forwarded-User-Provider",
}

// wantStripSpellings is every spelling of forwardedUserHeaderSet with each
// '-' independently written as '-' or '_' (4 for X-Forwarded-User, 8 for each
// of the other four: 36). WSGI/CGI and Rack map '-' and '_' to the same
// HTTP_X_FORWARDED_USER key, so a client-sent X_Forwarded_User would otherwise
// reach the tenant as the identity header. Computed here by bitmask, not by the
// production helper, so the test does not just restate the implementation.
func wantStripSpellings() []string {
	var out []string
	for _, base := range forwardedUserHeaderSet {
		out = append(out, allSpellings(base)...)
	}
	return out
}

// allSpellings is base with each '-' independently written as '-' or '_'
// (mask 0 is base itself).
func allSpellings(base string) []string {
	parts := strings.Split(base, "-")
	var out []string
	for mask := 0; mask < 1<<(len(parts)-1); mask++ {
		var b strings.Builder
		b.WriteString(parts[0])
		for i, p := range parts[1:] {
			if mask&(1<<i) != 0 {
				b.WriteByte('_')
			} else {
				b.WriteByte('-')
			}
			b.WriteString(p)
		}
		out = append(out, b.String())
	}
	return out
}

// wantEdgeForged are headers no hop in front of a tenant writes — muvee
// never hands them to a tenant over the public entrypoints, Traefik neither
// sets nor strips them — so every spelling, the canonical one included, is a
// client forgery: mesh caller identity (project-mesh.md), RFC 7239 Forwarded,
// IIS/Symfony URL overrides, and Rack/Rails scheme hints.
var wantEdgeForged = []string{
	"X-Muvee-Caller-Project",
	"X-Muvee-Caller-Project-Id",
	"X-Muvee-Caller-Id",
	"Forwarded",
	"X-Original-Url",
	"X-Rewrite-Url",
	"X-Forwarded-Ssl",
	"X-Forwarded-Scheme",
	"X-Url-Scheme",
	"Front-End-Https",
}

// wantTraefikWritten are set by Traefik's entrypoint (forwardedHeaders) or
// reverse proxy before the router's middlewares run. A headers middleware that
// deletes the canonical name deletes Traefik's own value and nothing puts it
// back (measured, wiki §11.2), so only the '_' spellings may be listed.
var wantTraefikWritten = []string{
	"X-Forwarded-Host",
	"X-Forwarded-Proto",
	"X-Forwarded-For",
	"X-Forwarded-Prefix",
	"X-Forwarded-Port",
	"X-Forwarded-Uri",
	"X-Forwarded-Method",
	"X-Forwarded-Server",
	"X-Real-Ip",
}

// wantEdgeStripHeaders is the full key set of muvee-strip-user-headers:
// identity (36) + always-forged (all spellings) + Traefik-written ('_' only).
func wantEdgeStripHeaders() []string {
	out := wantStripSpellings()
	for _, base := range wantEdgeForged {
		out = append(out, allSpellings(base)...)
	}
	for _, base := range wantTraefikWritten {
		out = append(out, allSpellings(base)[1:]...)
	}
	return out
}

// checkStripUserHeadersMiddleware asserts the strip middleware is declared as
// a plain headers middleware that deletes (empty value) exactly the identity
// header set in every '-'/'_' spelling.
func checkStripUserHeadersMiddleware(t *testing.T, cfg *traefikDynamicConfig) {
	t.Helper()
	mw, ok := cfg.HTTP.Middlewares["muvee-strip-user-headers"]
	if !ok {
		t.Fatalf("muvee-strip-user-headers not declared; middlewares = %v", keysOf(cfg.HTTP.Middlewares))
	}
	if mw.Headers == nil || mw.ForwardAuth != nil || mw.Plugin != nil {
		t.Fatalf("muvee-strip-user-headers = %+v, want a plain headers middleware", mw)
	}
	got := mw.Headers.CustomRequestHeaders
	want := wantEdgeStripHeaders()
	if len(got) != len(want) {
		t.Errorf("customRequestHeaders has %d entries %v, want exactly the %d spellings %v", len(got), sortedKeys(got), len(want), want)
	}
	checkNoTraefikCanonical(t, "muvee-strip-user-headers", got)
	for _, h := range want {
		v, ok := got[h]
		if !ok {
			t.Errorf("customRequestHeaders is missing %s", h)
		} else if v != "" {
			t.Errorf("customRequestHeaders[%s] = %q, want \"\" (delete)", h, v)
		}
	}
	// An empty value only deletes the header if it is actually serialised;
	// an omitempty slip would silently turn the middleware into a no-op.
	raw, _ := json.Marshal(mw)
	for _, h := range want {
		if !strings.Contains(string(raw), `"`+h+`":""`) {
			t.Errorf("serialised middleware %s does not carry %s with an empty value", raw, h)
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	out := keysOf(m)
	sort.Strings(out)
	return out
}

// checkNoTraefikCanonical is the guard for wiki §11.2: a strip middleware must
// never name (in any letter case — Traefik deletes with req.Header.Del, which
// canonicalises) the canonical form of a header Traefik itself writes.
func checkNoTraefikCanonical(t *testing.T, mwName string, hdrs map[string]string) {
	t.Helper()
	for k := range hdrs {
		for _, canon := range wantTraefikWritten {
			if http.CanonicalHeaderKey(k) == canon {
				t.Errorf("%s deletes %q: that is Traefik's own %s value and nothing writes it back", mwName, k, canon)
			}
		}
	}
}

// T-a: beyond the identity set, the edge strip covers the mesh caller headers,
// Forwarded and the URL/scheme overrides in every spelling, and the '_'
// spellings of the Traefik-written X-Forwarded-* / X-Real-Ip.
func TestStripUserHeadersMiddleware_EdgeHeaders(t *testing.T) {
	cfg := newTestTraefikConfig()
	ensureStripUserHeadersMiddleware(cfg)
	got := cfg.HTTP.Middlewares["muvee-strip-user-headers"].Headers.CustomRequestHeaders
	for _, h := range []string{
		"X-Muvee-Caller-Project", "X_Muvee_Caller_Project", "X-Muvee-Caller-Project-Id", "X_Muvee-Caller_Project-Id",
		"X-Muvee-Caller-Id", "X_Muvee_Caller_Id",
		"Forwarded", "X-Original-Url", "X_Original_Url", "X-Rewrite_Url",
		"X-Forwarded-Ssl", "X_Forwarded_Scheme", "X-Url-Scheme", "Front_End_Https",
		"X_Forwarded_Host", "X-Forwarded_For", "X_Forwarded-Proto", "X_Forwarded_Prefix",
		"X_Forwarded_Port", "X_Forwarded_Uri", "X_Forwarded_Method", "X_Forwarded_Server", "X_Real_Ip", "X-Real_Ip",
	} {
		if v, ok := got[h]; !ok || v != "" {
			t.Errorf("customRequestHeaders[%q] = %q (present=%v), want present with \"\"", h, v, ok)
		}
	}
	checkStripUserHeadersMiddleware(t, cfg)
}

// T-b (guard): the canonical X-Forwarded-Host/Proto/For/... and X-Real-Ip are
// Traefik's own values by the time the middleware runs; listing them would
// silently drop them for every tenant.
func TestStripUserHeadersMiddleware_KeepsTraefikCanonical(t *testing.T) {
	cfg := newTestTraefikConfig()
	ensureStripUserHeadersMiddleware(cfg)
	checkNoTraefikCanonical(t, "muvee-strip-user-headers", cfg.HTTP.Middlewares["muvee-strip-user-headers"].Headers.CustomRequestHeaders)
}

// The strip middleware covers all 36 '-'/'_' identity spellings, including the
// mixed ones a client can send to dodge an exact-name match.
func TestStripUserHeadersMiddleware_UnderscoreSpellings(t *testing.T) {
	cfg := newTestTraefikConfig()
	ensureStripUserHeadersMiddleware(cfg)
	got := cfg.HTTP.Middlewares["muvee-strip-user-headers"].Headers.CustomRequestHeaders
	for _, h := range []string{
		"X-Forwarded-User", "X_Forwarded_User", "X-Forwarded_User", "X_Forwarded-User",
		"X-Forwarded-User-Id", "X_Forwarded_User_Id", "X-Forwarded_User-Id", "X-Forwarded-User_Id",
		"X_Forwarded-User_Name", "X-Forwarded_User_Avatar", "X_Forwarded_User-Provider",
	} {
		if v, ok := got[h]; !ok || v != "" {
			t.Errorf("customRequestHeaders[%q] = %q (present=%v), want present with \"\"", h, v, ok)
		}
	}
	checkStripUserHeadersMiddleware(t, cfg)
}

// Traefik's headers middleware deletes each empty-valued customRequestHeaders
// key with req.Header.Del, which canonicalises the key the same way Go
// canonicalised the client's header name on the way in (X_Forwarded_User ->
// X_forwarded_user). Replay that on a request parsed off the wire: no identity
// header in any '-'/'_' or case spelling may survive, unrelated ones must.
func TestStripUserHeadersMiddleware_DeletesWireSpellings(t *testing.T) {
	raw := "GET / HTTP/1.1\r\nHost: site.test\r\n" +
		"X_Forwarded_User: evil@attacker.test\r\n" +
		"x-forwarded_user: evil2@attacker.test\r\n" +
		"X-FORWARDED-USER: evil3@attacker.test\r\n" +
		"X-Forwarded_User-Id: spoofed-uid\r\n" +
		"X_Forwarded_User_Name: Evil\r\n" +
		"X-Forwarded-User_Avatar: http://evil.test/a.png\r\n" +
		"X_Forwarded-User-Provider: evil-prov\r\n" +
		"X-Muvee-Caller-Project: site-admin-tool\r\n" +
		"x_muvee_caller_project-id: 00000000-0000-0000-0000-000000000001\r\n" +
		"Forwarded: for=6.6.6.6;host=evil.test;proto=http\r\n" +
		"X_Original_Url: /admin\r\n" +
		"x-rewrite-url: /admin\r\n" +
		"X-Forwarded-Ssl: on\r\n" +
		"X_Forwarded_Host: evil.test\r\n" +
		"X_Forwarded_Proto: http\r\n" +
		"X_REAL_IP: 6.6.6.6\r\n" +
		"X-Forwarded-Host: site.test\r\n" +
		"X-Real-Ip: 198.51.100.1\r\n" +
		"X-Forwarded-For: 203.0.113.9\r\n" +
		"X_Custom_Thing: keep\r\n\r\n"
	req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(raw)))
	if err != nil {
		t.Fatal(err)
	}
	cfg := newTestTraefikConfig()
	ensureStripUserHeadersMiddleware(cfg)
	for k, v := range cfg.HTTP.Middlewares["muvee-strip-user-headers"].Headers.CustomRequestHeaders {
		if v == "" {
			req.Header.Del(k)
		}
	}
	for k, vs := range req.Header {
		norm := strings.ToLower(strings.ReplaceAll(k, "_", "-"))
		if strings.HasPrefix(norm, "x-forwarded-user") || strings.HasPrefix(norm, "x-muvee-caller-") ||
			norm == "forwarded" || norm == "x-original-url" || norm == "x-rewrite-url" || norm == "x-forwarded-ssl" {
			t.Errorf("forged header %q = %v survived the strip middleware", k, vs)
		}
		if strings.Contains(k, "_") && (norm == "x-forwarded-host" || norm == "x-forwarded-proto" || norm == "x-real-ip") {
			t.Errorf("underscore spelling %q = %v survived the strip middleware", k, vs)
		}
	}
	// Canonical X-Forwarded-* / X-Real-Ip stand in for Traefik's own values.
	if req.Header.Get("X-Forwarded-For") != "203.0.113.9" || req.Header.Get("X-Forwarded-Host") != "site.test" ||
		req.Header.Get("X-Real-Ip") != "198.51.100.1" || req.Header.Get("X_Custom_Thing") != "keep" {
		t.Errorf("Traefik-written and unrelated headers must pass through: %v", req.Header)
	}
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// Bypass routers skip ForwardAuth, so nothing else would remove a client-sent
// identity header: the strip middleware must come first, ahead of the cookie
// strip instance.
func TestAddBypassRouters_StripsForwardedUserHeadersFirst(t *testing.T) {
	cfg := newTestTraefikConfig()
	addBypassRouters(cfg, "myapp", "myapp", []string{"myapp.example.com"}, nil, "/health\n/api/public/*")
	if len(cfg.HTTP.Routers) != 2 {
		t.Fatalf("routers = %v, want 2 bypass routers", keysOf(cfg.HTTP.Routers))
	}
	for name, r := range cfg.HTTP.Routers {
		want := []string{"muvee-strip-user-headers", stripFwdSessionMiddlewareName}
		if strings.Join(r.Middlewares, ",") != strings.Join(want, ",") {
			t.Errorf("bypass router %q middlewares = %v, want %v", name, r.Middlewares, want)
		}
	}
	checkStripUserHeadersMiddleware(t, cfg)
}

// A config with no bypass paths declares no bypass routers and therefore
// needs no strip middleware from addBypassRouters.
func TestAddBypassRouters_NoPathsNoRouters(t *testing.T) {
	cfg := newTestTraefikConfig()
	addBypassRouters(cfg, "myapp", "myapp", []string{"myapp.example.com"}, nil, "\n  \n")
	if len(cfg.HTTP.Routers) != 0 {
		t.Errorf("routers = %v, want none", keysOf(cfg.HTTP.Routers))
	}
}
