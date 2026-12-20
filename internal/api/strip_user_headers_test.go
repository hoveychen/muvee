package api

import (
	"encoding/json"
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

// checkStripUserHeadersMiddleware asserts the strip middleware is declared as
// a plain headers middleware that deletes (empty value) exactly the identity
// header set.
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
	if len(got) != len(forwardedUserHeaderSet) {
		t.Errorf("customRequestHeaders = %v, want exactly %v", got, forwardedUserHeaderSet)
	}
	for _, h := range forwardedUserHeaderSet {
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
	for _, h := range forwardedUserHeaderSet {
		if !strings.Contains(string(raw), `"`+h+`":""`) {
			t.Errorf("serialised middleware %s does not carry %s with an empty value", raw, h)
		}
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
