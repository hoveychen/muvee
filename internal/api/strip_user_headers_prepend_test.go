package api

import (
	"strings"
	"testing"
)

// Project, alias, tunnel and domain-only routers get the strip middleware at
// the very front of the chain: ahead of the project's ForwardAuth (which then
// writes the platform values back) and of embed-bridge (whose accountMarkable
// reads X-Forwarded-User as "this request passed ForwardAuth").
func TestPrependStripUserHeaders_Order(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []string
		want []string
	}{
		{"public project (empty chain)", nil, []string{"muvee-strip-user-headers"}},
		{"auth project", []string{"myapp-auth"}, []string{"muvee-strip-user-headers", "myapp-auth"}},
		{"already present", []string{"muvee-strip-user-headers", "myapp-auth"}, []string{"muvee-strip-user-headers", "myapp-auth"}},
		{"present but not first", []string{"myapp-auth", "muvee-strip-user-headers"}, []string{"muvee-strip-user-headers", "myapp-auth"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newTestTraefikConfig()
			r := traefikRouter{Middlewares: tc.in}
			prependStripUserHeaders(cfg, &r)
			if strings.Join(r.Middlewares, ",") != strings.Join(tc.want, ",") {
				t.Errorf("middlewares = %v, want %v", r.Middlewares, tc.want)
			}
			checkStripUserHeadersMiddleware(t, cfg)
		})
	}
}

// The order handleTraefikConfig applies them in: strip first, then the auth
// middleware, then embed-bridge last.
func TestPrependStripUserHeaders_WithEmbedBridge(t *testing.T) {
	cfg := newTestTraefikConfig()
	r := traefikRouter{Middlewares: []string{"myapp-auth"}}
	prependStripUserHeaders(cfg, &r)
	attachEmbedBridge(cfg, &r)
	want := []string{"muvee-strip-user-headers", "myapp-auth", embedBridgeMiddlewareName}
	if strings.Join(r.Middlewares, ",") != strings.Join(want, ",") {
		t.Errorf("middlewares = %v, want %v", r.Middlewares, want)
	}
}
