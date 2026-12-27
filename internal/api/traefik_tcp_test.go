package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/hoveychen/muvee/internal/store"
)

// TCP router generation (migration 051). Like the other Traefik tests here the
// store is a concrete type that can't be mocked, so these drive the helpers the
// handler uses rather than the full HTTP handler.

func tcpDep(prefix string, port *int) *store.RunningDeploymentInfo {
	return &store.RunningDeploymentInfo{
		DeploymentID:    uuid.New(),
		ProjectID:       uuid.New(),
		DomainPrefix:    "app",
		HostIP:          "10.0.0.5",
		HostPort:        32768,
		TCPDomainPrefix: prefix,
		TCPHostPort:     port,
	}
}

func intp(v int) *int { return &v }

func TestAddTCPRouteEmitsSNIRouterAndService(t *testing.T) {
	s := &Server{baseDomain: "example.com"}
	cfg := traefikDynamicConfig{}

	if !s.addTCPRoute(&cfg, tcpDep("lkturn", intp(5349))) {
		t.Fatal("addTCPRoute reported no route for a fully configured project")
	}
	if cfg.TCP == nil {
		t.Fatal("tcp section not created")
	}
	r, ok := cfg.TCP.Routers["lkturn-tcp"]
	if !ok {
		t.Fatalf("router lkturn-tcp missing, got %v", cfg.TCP.Routers)
	}
	// Must match on SNI, not Host: a TCP router never sees an HTTP header.
	if r.Rule != "HostSNI(`lkturn.example.com`)" {
		t.Errorf("rule = %q", r.Rule)
	}
	// Shares 443 with the HTTP routers — that is the whole point, since the
	// motivating protocol (TURN) is only reachable on 443 in locked-down nets.
	if len(r.EntryPoints) != 1 || r.EntryPoints[0] != "websecure" {
		t.Errorf("entryPoints = %v, want [websecure]", r.EntryPoints)
	}
	// A TLS block on a TCP router means *terminate*, which is what lets the
	// backend speak plaintext and hold no cert.
	if r.TLS == nil || r.TLS.CertResolver != "letsencrypt" {
		t.Fatalf("tls = %+v, want letsencrypt termination", r.TLS)
	}
	if len(r.TLS.Domains) != 1 || r.TLS.Domains[0].Main != "lkturn.example.com" {
		t.Errorf("tls.domains = %+v", r.TLS.Domains)
	}

	svc, ok := cfg.TCP.Services["lkturn-tcp"]
	if !ok {
		t.Fatalf("service lkturn-tcp missing")
	}
	// TCP services address host:port and have no scheme — an "http://" here
	// would make Traefik reject the whole dynamic config.
	if len(svc.LoadBalancer.Servers) != 1 || svc.LoadBalancer.Servers[0].Address != "10.0.0.5:5349" {
		t.Fatalf("servers = %+v", svc.LoadBalancer.Servers)
	}
	// Routing must use the project's *own* published TCP port, never the
	// muvee-assigned HTTP host port.
	if strings.Contains(svc.LoadBalancer.Servers[0].Address, "32768") {
		t.Error("TCP service points at the HTTP host port")
	}
}

func TestAddTCPRouteMultiDomain(t *testing.T) {
	s := &Server{baseDomain: "muveeai.com", baseDomains: []string{"muveeai.com", "muvee.ai"}}
	cfg := traefikDynamicConfig{}
	s.addTCPRoute(&cfg, tcpDep("lkturn", intp(5349)))

	r := cfg.TCP.Routers["lkturn-tcp"]
	want := "(HostSNI(`lkturn.muveeai.com`) || HostSNI(`lkturn.muvee.ai`))"
	if r.Rule != want {
		t.Errorf("rule = %q, want %q", r.Rule, want)
	}
	// One HTTP-01 cert per base domain, same as the HTTP path — no wildcard.
	if len(r.TLS.Domains) != 2 {
		t.Errorf("tls.domains = %+v, want one per base domain", r.TLS.Domains)
	}
}

func TestAddTCPRouteSkippedWhenUnconfigured(t *testing.T) {
	s := &Server{baseDomain: "example.com"}
	for _, dep := range []*store.RunningDeploymentInfo{
		tcpDep("", intp(5349)), // no hostname
		tcpDep("lkturn", nil),  // no port
		tcpDep("lkturn", intp(0)),
	} {
		cfg := traefikDynamicConfig{}
		if s.addTCPRoute(&cfg, dep) {
			t.Errorf("half-configured project produced a route: %+v", dep)
		}
		if cfg.TCP != nil {
			t.Errorf("tcp section created for a project with no TCP route")
		}
	}
}

// Traefik's HTTP provider rejects the **whole** document if it contains an
// empty map — one empty section takes every project's routing down. These
// shapes were checked against a live traefik:v3.6.1 over the HTTP provider on
// 2026-09-01; the accept/reject split below is what that instance actually did.
func TestPruneEmptyProducesShapesTraefikAccepts(t *testing.T) {
	// Nothing configured at all → `{}`. Accepted (verified live).
	cfg := traefikDynamicConfig{HTTP: &traefikHTTP{
		Routers:  map[string]traefikRouter{},
		Services: map[string]traefikService{},
	}}
	cfg.pruneEmpty()
	if b := mustJSON(t, cfg); b != "{}" {
		t.Fatalf("empty config = %s, want {}", b)
	}

	// A TCP route with no HTTP routers → the http key must be gone, not `{}`
	// ("http":{} is rejected live).
	cfg = traefikDynamicConfig{HTTP: &traefikHTTP{
		Routers:  map[string]traefikRouter{},
		Services: map[string]traefikService{},
	}}
	s := &Server{baseDomain: "example.com"}
	s.addTCPRoute(&cfg, tcpDep("lkturn", intp(5349)))
	cfg.pruneEmpty()
	b := mustJSON(t, cfg)
	if strings.Contains(b, `"http"`) {
		t.Errorf("empty http section not pruned: %s", b)
	}
	if !strings.Contains(b, `"tcp"`) {
		t.Errorf("tcp section missing: %s", b)
	}

	// No TCP route → the tcp key must be absent entirely.
	cfg = traefikDynamicConfig{HTTP: &traefikHTTP{
		Routers:  map[string]traefikRouter{"r": {Rule: "Host(`a.example.com`)"}},
		Services: map[string]traefikService{"r": {}},
	}}
	cfg.pruneEmpty()
	if b := mustJSON(t, cfg); strings.Contains(b, `"tcp"`) {
		t.Errorf("tcp key present with no TCP routes: %s", b)
	}
}

// A half-empty http section is rejected too (routers set, services empty ->
// "routers cannot be a standalone element"), so the maps carry omitempty.
func TestEmptyMapsAreNeverSerialised(t *testing.T) {
	cfg := traefikDynamicConfig{HTTP: &traefikHTTP{
		Routers:  map[string]traefikRouter{"r": {Rule: "Host(`a.example.com`)"}},
		Services: map[string]traefikService{},
	}}
	cfg.pruneEmpty()
	b := mustJSON(t, cfg)
	if strings.Contains(b, `"services":{}`) {
		t.Errorf("empty services map serialised: %s", b)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSNIMatchRule(t *testing.T) {
	if got := sniMatchRule([]string{"a.example.com"}); got != "HostSNI(`a.example.com`)" {
		t.Errorf("single host = %q, want bare HostSNI with no parens", got)
	}
	if got := sniMatchRule([]string{"a.x.com", "a.y.com"}); got != "(HostSNI(`a.x.com`) || HostSNI(`a.y.com`))" {
		t.Errorf("multi host = %q", got)
	}
}

// ── 校验 ────────────────────────────────────────────────────────────────

func strp(v string) *string { return &v }

func TestValidateTCPRouteRejectsSelfCollision(t *testing.T) {
	// 最危险的一种配错：把 TCP 路由指到项目自己的域名上。Traefik 会让
	// TCP router 赢，于是这个项目的 HTTPS（连同登录网关）整个消失——而你
	// 正要用那个页面去查为什么坏了。
	p := &store.Project{DomainPrefix: "app", TCPDomainPrefix: strp("app"), TCPHostPort: intp(5349)}
	err := validateTCPRoute(p)
	if err == nil {
		t.Fatal("自己撞自己的域名居然通过了")
	}
	if !strings.Contains(err.Error(), "must differ") {
		t.Errorf("错误信息没解释清楚: %v", err)
	}
}

func TestValidateTCPRouteBothOrNeither(t *testing.T) {
	// 只有一半的路由永远不可能工作，与其留着不如当场拒绝。
	for _, p := range []*store.Project{
		{DomainPrefix: "app", TCPDomainPrefix: strp("lkturn")},
		{DomainPrefix: "app", TCPHostPort: intp(5349)},
	} {
		if err := validateTCPRoute(p); err == nil {
			t.Errorf("半配的路由通过了: %+v", p)
		}
	}
	// 两个都空 = 没配，要归一成 nil，免得留下半截路由
	p := &store.Project{DomainPrefix: "app", TCPDomainPrefix: strp("  "), TCPHostPort: intp(0)}
	if err := validateTCPRoute(p); err != nil {
		t.Fatalf("两个都空应当算「没配」: %v", err)
	}
	if p.TCPDomainPrefix != nil || p.TCPHostPort != nil {
		t.Errorf("没归一成 nil: %v %v", p.TCPDomainPrefix, p.TCPHostPort)
	}
}

func TestValidateTCPRouteChecksPortAndPrefix(t *testing.T) {
	if err := validateTCPRoute(&store.Project{
		DomainPrefix: "app", TCPDomainPrefix: strp("lkturn"), TCPHostPort: intp(70000),
	}); err == nil {
		t.Error("端口越界没拦")
	}
	if err := validateTCPRoute(&store.Project{
		DomainPrefix: "app", TCPDomainPrefix: strp("Bad_Prefix!"), TCPHostPort: intp(5349),
	}); err == nil {
		t.Error("非法域名前缀没拦")
	}
	// 正常配置要能过，并且前后空白被清掉
	p := &store.Project{DomainPrefix: "app", TCPDomainPrefix: strp(" lkturn "), TCPHostPort: intp(5349)}
	if err := validateTCPRoute(p); err != nil {
		t.Fatalf("正常配置被拒: %v", err)
	}
	if *p.TCPDomainPrefix != "lkturn" {
		t.Errorf("空白没清: %q", *p.TCPDomainPrefix)
	}
}

func TestTCPRouteChangedDetectsBothFields(t *testing.T) {
	// 不变时必须报 false，否则任何一次无关的 PATCH 都会被 admin 闸挡下来。
	base := &store.Project{TCPDomainPrefix: strp("lkturn"), TCPHostPort: intp(5349)}
	same := &store.Project{TCPDomainPrefix: strp("lkturn"), TCPHostPort: intp(5349)}
	if tcpRouteChanged(base, same) {
		t.Error("没变却报变了")
	}
	for _, other := range []*store.Project{
		{TCPDomainPrefix: strp("other"), TCPHostPort: intp(5349)},
		{TCPDomainPrefix: strp("lkturn"), TCPHostPort: intp(443)},
		{}, // 清空也是一种变更
	} {
		if !tcpRouteChanged(base, other) {
			t.Errorf("变了却报没变: %+v", other)
		}
	}
}

// ── TLS passthrough (migration 062) ─────────────────────────────────────

func passthroughDep(prefix string, port int) *store.RunningDeploymentInfo {
	dep := tcpDep(prefix, &port)
	dep.TCPTLSPassthrough = true
	return dep
}

// The whole tls block must be exactly {"passthrough":true}: a certResolver or
// domains next to it would make Traefik request certs nobody serves. The shape
// was checked against a live traefik:v3.6.1 over the HTTP provider on
// 2026-12-26.
func TestAddTCPRoutePassthrough(t *testing.T) {
	s := &Server{baseDomain: "a.test", baseDomains: []string{"a.test", "b.test"}}
	cfg := traefikDynamicConfig{}
	s.addTCPRoute(&cfg, passthroughDep("dev", 9443))
	want := "{\"tcp\":{\"routers\":{\"dev-tcp\":{\"rule\":\"(HostSNI(`dev.a.test`) || HostSNI(`dev.b.test`))\"," +
		`"entryPoints":["websecure"],"service":"dev-tcp","tls":{"passthrough":true}}},` +
		`"services":{"dev-tcp":{"loadBalancer":{"servers":[{"address":"10.0.0.5:9443"}]}}}}}`
	if got := mustJSON(t, cfg); got != want {
		t.Errorf("passthrough config\n got %s\nwant %s", got, want)
	}
}

// A terminating route must serialise byte for byte as it did before 062.
func TestAddTCPRouteTerminatingUnchanged(t *testing.T) {
	s := &Server{baseDomain: "a.test"}
	cfg := traefikDynamicConfig{}
	s.addTCPRoute(&cfg, tcpDep("lkturn", intp(5349)))
	want := "{\"tcp\":{\"routers\":{\"lkturn-tcp\":{\"rule\":\"HostSNI(`lkturn.a.test`)\"," +
		`"entryPoints":["websecure"],"service":"lkturn-tcp","tls":{"certResolver":"letsencrypt","domains":[{"main":"lkturn.a.test"}]}}},` +
		`"services":{"lkturn-tcp":{"loadBalancer":{"servers":[{"address":"10.0.0.5:5349"}]}}}}}`
	if got := mustJSON(t, cfg); got != want {
		t.Errorf("terminating config\n got %s\nwant %s", got, want)
	}
}

func TestValidateTCPRouteClearsPassthroughWithRoute(t *testing.T) {
	p := &store.Project{DomainPrefix: "app", TCPTLSPassthrough: true}
	if err := validateTCPRoute(p); err != nil {
		t.Fatal(err)
	}
	if p.TCPTLSPassthrough {
		t.Error("passthrough survived a cleared route")
	}
	p = &store.Project{DomainPrefix: "app", TCPDomainPrefix: strp("dev"), TCPHostPort: intp(9443), TCPTLSPassthrough: true}
	if err := validateTCPRoute(p); err != nil || !p.TCPTLSPassthrough {
		t.Errorf("passthrough on a real route: err=%v flag=%v", err, p.TCPTLSPassthrough)
	}
}

func TestTCPRouteChangedDetectsPassthrough(t *testing.T) {
	base := &store.Project{TCPDomainPrefix: strp("dev"), TCPHostPort: intp(9443)}
	on := *base
	on.TCPTLSPassthrough = true
	if !tcpRouteChanged(base, &on) || !tcpRouteChanged(&on, base) {
		t.Error("toggling passthrough not detected — the admin gate would be skipped")
	}
}
