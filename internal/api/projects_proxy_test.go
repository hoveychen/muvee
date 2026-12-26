package api

import (
	"bufio"
	"net/http"
	"strings"
	"testing"

	"github.com/hoveychen/muvee/internal/store"
)

// TestApplyForwardedUserHeaders_OverwritesSpoofed locks in that the project
// proxy overwrites the ENTIRE X-Forwarded-User-* set with the authenticated
// user's identity. `projects curl -H` lets a caller set arbitrary headers; if
// only X-Forwarded-User were set, a spoofed X-Forwarded-User-Name / -Avatar /
// -Provider would reach the container and be trusted as the identity.
func TestApplyForwardedUserHeaders_OverwritesSpoofed(t *testing.T) {
	h := http.Header{}
	h.Set("X-Forwarded-User", "attacker@evil.com")
	h.Set("X-Forwarded-User-Name", "Spoofed Admin")
	h.Set("X-Forwarded-User-Avatar", "http://evil.example/a.png")
	h.Set("X-Forwarded-User-Provider", "google")
	h.Set("X-Forwarded-User-Id", "spoofed-uid-123")

	user := &store.User{
		Email:     "real@example.com",
		Name:      "Real User",
		AvatarURL: "http://ok.example/a.png",
	}
	applyForwardedUserHeaders(h, user)

	if got := h.Get("X-Forwarded-User"); got != "real@example.com" {
		t.Errorf("X-Forwarded-User = %q, want real@example.com", got)
	}
	if got := h.Get("X-Forwarded-User-Name"); got != "Real User" {
		t.Errorf("X-Forwarded-User-Name = %q, want %q — spoofed value must be overwritten", got, "Real User")
	}
	if got := h.Get("X-Forwarded-User-Avatar"); got != "http://ok.example/a.png" {
		t.Errorf("X-Forwarded-User-Avatar = %q, want the real avatar — spoofed value must be overwritten", got)
	}
	if got := h.Get("X-Forwarded-User-Provider"); got != "" {
		t.Errorf("X-Forwarded-User-Provider = %q, want empty — CLI proxy identity has no provider, spoofed value must be removed", got)
	}
	// muvee does not hand tenants a user-id header at all, so a client-sent
	// one must not survive either.
	if got := h.Get("X-Forwarded-User-Id"); got != "" {
		t.Errorf("X-Forwarded-User-Id = %q, want empty — spoofed value must be removed", got)
	}
}

// `projects curl -H X_Forwarded_User:...` arrives as a non-canonical key
// (X_forwarded_user) that Set/Del on the canonical names never touches, yet
// WSGI/Rack tenants read it as HTTP_X_FORWARDED_USER. Every '-'/'_' spelling
// must be gone; only the canonical platform values remain.
func TestApplyForwardedUserHeaders_StripsUnderscoreSpellings(t *testing.T) {
	raw := "GET / HTTP/1.1\r\nHost: x\r\n" +
		"X_Forwarded_User: attacker@evil.com\r\n" +
		"X-Forwarded_User: attacker2@evil.com\r\n" +
		"X-Forwarded_User-Id: spoofed-uid\r\n" +
		"X_Forwarded_User_Name: Spoofed\r\n" +
		"X-Forwarded-User_Avatar: http://evil.example/a.png\r\n" +
		"X_Forwarded-User-Provider: google\r\n" +
		"X_Custom_Thing: keep\r\n\r\n"
	req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(raw)))
	if err != nil {
		t.Fatal(err)
	}
	h := req.Header
	applyForwardedUserHeaders(h, &store.User{Email: "real@example.com", Name: "Real User", AvatarURL: "http://ok.example/a.png"})

	want := map[string]string{
		"X-Forwarded-User":        "real@example.com",
		"X-Forwarded-User-Name":   "Real User",
		"X-Forwarded-User-Avatar": "http://ok.example/a.png",
	}
	for k, vs := range h {
		norm := strings.ToLower(strings.ReplaceAll(k, "_", "-"))
		if !strings.HasPrefix(norm, "x-forwarded-user") {
			continue
		}
		if w, ok := want[k]; !ok || len(vs) != 1 || vs[0] != w {
			t.Errorf("header %q = %v reached the container; want only the canonical platform set %v", k, vs, want)
		}
	}
	if h.Get("X_Custom_Thing") != "keep" {
		t.Errorf("unrelated header dropped: %v", h)
	}
}

// T-d: `projects curl -H` must not hand the tenant a forged mesh caller,
// Forwarded, URL/scheme override, or forwarding header in any spelling. The
// CLI proxy request itself comes in through Traefik's websecure (or panel_cf)
// router, so the canonical X-Forwarded-Host/Proto/For/Port/Server and
// X-Real-Ip on it are Traefik's values (websecure trusts no client copy) and
// must survive — dropping X-Forwarded-Proto: https sends force-SSL tenants
// into a redirect. Only their '_' spellings are forgeries; Traefik never
// writes X-Forwarded-Prefix/-Uri/-Method for a backend, so those go in every
// spelling.
func TestApplyForwardedUserHeaders_StripsEdgeForgeries(t *testing.T) {
	raw := "GET / HTTP/1.1\r\nHost: x\r\n" +
		"X-Muvee-Caller-Project: site-admin-tool\r\n" +
		"X_Muvee_Caller_Project: site-admin-tool\r\n" +
		"X-Muvee-Caller-Project-Id: 00000000-0000-0000-0000-000000000001\r\n" +
		"x_muvee-caller_project_id: 00000000-0000-0000-0000-000000000001\r\n" +
		"X-Muvee-Caller-Id: evil\r\n" +
		"Forwarded: for=6.6.6.6;host=evil.test;proto=http\r\n" +
		"X-Original-Url: /admin\r\n" +
		"X_Rewrite_Url: /admin\r\n" +
		"X-Forwarded-Ssl: off\r\n" +
		"X-Forwarded-Scheme: http\r\n" +
		"X_Url_Scheme: http\r\n" +
		"Front-End-Https: off\r\n" +
		"X-Forwarded-Prefix: /evil\r\n" +
		"X-Forwarded-Uri: /evil\r\n" +
		"X_Forwarded_Method: DELETE\r\n" +
		"X_Forwarded_Host: evil.test\r\n" +
		"X_Forwarded_Proto: http\r\n" +
		"X-Forwarded_For: 6.6.6.6\r\n" +
		"X_Real_Ip: 6.6.6.6\r\n" +
		"X_Forwarded_Port: 6666\r\n" +
		"X_Forwarded_Server: evil\r\n" +
		// What Traefik's websecure entrypoint wrote for this request.
		"X-Forwarded-Host: site.test\r\n" +
		"X-Forwarded-Proto: https\r\n" +
		"X-Forwarded-For: 203.0.113.9\r\n" +
		"X-Forwarded-Port: 443\r\n" +
		"X-Forwarded-Server: traefik-1\r\n" +
		"X-Real-Ip: 203.0.113.9\r\n" +
		"X_Custom_Thing: keep\r\n\r\n"
	req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(raw)))
	if err != nil {
		t.Fatal(err)
	}
	h := req.Header
	applyForwardedUserHeaders(h, &store.User{Email: "real@example.com", Name: "Real User"})

	for k, vs := range h {
		norm := strings.ToLower(strings.ReplaceAll(k, "_", "-"))
		if strings.HasPrefix(norm, "x-forwarded-user") {
			continue
		}
		for _, v := range vs {
			if strings.Contains(v, "evil") || strings.Contains(v, "6.6.6.6") || strings.Contains(v, "6666") ||
				strings.Contains(v, "/admin") || strings.Contains(v, "site-admin-tool") || v == "http" || v == "off" || v == "DELETE" ||
				strings.HasPrefix(v, "00000000-") {
				t.Errorf("client-sent %q = %v reached the container", k, vs)
			}
		}
	}
	for k, want := range map[string]string{
		"X-Forwarded-Host": "site.test", "X-Forwarded-Proto": "https", "X-Forwarded-For": "203.0.113.9",
		"X-Forwarded-Port": "443", "X-Forwarded-Server": "traefik-1", "X-Real-Ip": "203.0.113.9",
		"X-Forwarded-User": "real@example.com", "X_Custom_Thing": "keep",
	} {
		if got := h.Values(k); len(got) != 1 || got[0] != want {
			t.Errorf("%s = %v, want [%s] (Traefik-written / platform / unrelated header must survive)", k, got, want)
		}
	}
}

// Traefik never writes X-Forwarded-Prefix/-Uri/-Method for a backend, so on
// the CLI proxy every spelling of them is a client's, the canonical one
// included (StripsEdgeForgeries only sends the canonical Prefix/Uri and an
// all-underscore Method, so a canonical Method slipping through went
// unnoticed). The Traefik-written canonical names still survive.
func TestApplyForwardedUserHeaders_StripsPrefixUriMethodAllSpellings(t *testing.T) {
	raw := "GET / HTTP/1.1\r\nHost: x\r\n" +
		"X-Forwarded-Method: DELETE\r\n" +
		"X-Forwarded_Method: PUT\r\n" +
		"X_Forwarded-Prefix: /evil-prefix\r\n" +
		"X-Forwarded_Uri: /evil-uri\r\n" +
		"X-Forwarded-Proto: https\r\n" +
		"X-Forwarded-Host: site.test\r\n\r\n"
	req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(raw)))
	if err != nil {
		t.Fatal(err)
	}
	h := req.Header
	applyForwardedUserHeaders(h, &store.User{Email: "real@example.com"})
	for k, vs := range h {
		switch strings.ToLower(strings.ReplaceAll(k, "_", "-")) {
		case "x-forwarded-method", "x-forwarded-prefix", "x-forwarded-uri":
			t.Errorf("client-sent %q = %v reached the container", k, vs)
		}
	}
	if h.Get("X-Forwarded-Proto") != "https" || h.Get("X-Forwarded-Host") != "site.test" {
		t.Errorf("Traefik-written canonical headers must survive: %v", h)
	}
}
