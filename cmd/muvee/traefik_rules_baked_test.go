package main

import (
	"os"
	"strings"
	"testing"
)

// TestTraefikRulesShipInImage guards BACKLOG-20261220-001: the edge rules in
// traefik/dynamic.yml must ship inside the muvee-traefik image, not be
// bind-mounted from the host. A host mount is never touched by a release, so
// hosts silently kept stale rules (momoso.com/yipu.us served the internal
// /api/traefik/config to the public internet for weeks).
func TestTraefikRulesShipInImage(t *testing.T) {
	read := func(p string) string {
		t.Helper()
		b, err := os.ReadFile("../../" + p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		return string(b)
	}

	df := read("Dockerfile.traefik")
	if !strings.Contains(df, "COPY traefik/dynamic.yml /etc/traefik/dynamic/00-muvee.yml") {
		t.Errorf("Dockerfile.traefik must COPY traefik/dynamic.yml to /etc/traefik/dynamic/00-muvee.yml")
	}

	ty := read("traefik/traefik.yml")
	if !strings.Contains(ty, "directory: /etc/traefik/dynamic") {
		t.Errorf("traefik/traefik.yml file provider must load the directory /etc/traefik/dynamic")
	}
	if strings.Contains(ty, "filename: /etc/traefik/dynamic.yml") {
		t.Errorf("traefik/traefik.yml still loads the host-mounted /etc/traefik/dynamic.yml")
	}

	for _, p := range []string{"docker-compose.yml", "docker-compose.server.yml"} {
		c := read(p)
		if strings.Contains(c, "./traefik/dynamic.yml:") {
			t.Errorf("%s bind-mounts traefik/dynamic.yml; it ships in the muvee-traefik image", p)
		}
		if !strings.Contains(c, "./traefik/local:/etc/traefik/dynamic/local:ro") {
			t.Errorf("%s must mount ./traefik/local at /etc/traefik/dynamic/local for per-stack rules", p)
		}
	}
}
