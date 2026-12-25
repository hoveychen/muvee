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

// T-d: on the CLI proxy path no hop writes the mesh caller headers, Forwarded,
// the URL/scheme overrides or any X-Forwarded-* / X-Real-Ip (Traefik is not in
// front of it), so every spelling a `projects curl -H` caller sends — canonical
// ones included — must be gone before the platform identity is written.
func TestApplyForwardedUserHeaders_StripsEdgeForgeries(t *testing.T) {
	raw := "GET / HTTP/1.1\r\nHost: x\r\n" +
		"X-Muvee-Caller-Project: site-admin-tool\r\n" +
		"X_Muvee_Caller_Project: site-admin-tool\r\n" +
		"X-Muvee-Caller-Project-Id: 00000000-0000-0000-0000-000000000001\r\n" +
		"x_muvee-caller_project_id: 00000000-0000-0000-0000-000000000001\r\n" +
		"Forwarded: for=6.6.6.6;host=evil.test;proto=http\r\n" +
		"X-Original-Url: /admin\r\n" +
		"X_Rewrite_Url: /admin\r\n" +
		"X-Forwarded-Host: evil.test\r\n" +
		"X_Forwarded_Proto: http\r\n" +
		"X-Forwarded-For: 6.6.6.6\r\n" +
		"X-Forwarded-Prefix: /evil\r\n" +
		"X-Forwarded-Port: 1\r\n" +
		"X-Forwarded-Uri: /evil\r\n" +
		"X-Forwarded-Method: DELETE\r\n" +
		"X-Forwarded-Server: evil\r\n" +
		"X-Real-Ip: 6.6.6.6\r\n" +
		"X-Forwarded-Ssl: on\r\n" +
		"Front-End-Https: on\r\n" +
		"X_Custom_Thing: keep\r\n\r\n"
	req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(raw)))
	if err != nil {
		t.Fatal(err)
	}
	h := req.Header
	applyForwardedUserHeaders(h, &store.User{Email: "real@example.com", Name: "Real User"})

	forged := map[string]bool{
		"forwarded": true, "x-original-url": true, "x-rewrite-url": true,
		"x-forwarded-ssl": true, "x-forwarded-scheme": true, "x-url-scheme": true, "front-end-https": true,
		"x-real-ip": true,
	}
	for k, vs := range h {
		norm := strings.ToLower(strings.ReplaceAll(k, "_", "-"))
		if strings.HasPrefix(norm, "x-muvee-caller-") || forged[norm] ||
			(strings.HasPrefix(norm, "x-forwarded-") && !strings.HasPrefix(norm, "x-forwarded-user")) {
			t.Errorf("client-sent %q = %v reached the container", k, vs)
		}
	}
	if h.Get("X-Forwarded-User") != "real@example.com" || h.Get("X_Custom_Thing") != "keep" {
		t.Errorf("platform identity / unrelated header wrong: %v", h)
	}
}
