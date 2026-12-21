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
