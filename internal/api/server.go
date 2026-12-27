package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/google/uuid"
	"github.com/hoveychen/muvee/internal/auth"
	"github.com/hoveychen/muvee/internal/domains"
	"github.com/hoveychen/muvee/internal/gitrepo"
	"github.com/hoveychen/muvee/internal/monitor"
	"github.com/hoveychen/muvee/internal/muveectlbin"
	"github.com/hoveychen/muvee/internal/projectevents"
	"github.com/hoveychen/muvee/internal/scheduler"
	"github.com/hoveychen/muvee/internal/skill"
	"github.com/hoveychen/muvee/internal/sms"
	"github.com/hoveychen/muvee/internal/store"
)

type Server struct {
	store              *store.Store
	auth               *auth.Service
	devSMS             *sms.LogVerifyProvider // persistent dev fallback (in-memory codes); used when PNVS settings/env absent
	smsOverride        sms.VerifyProvider     // test-only: when non-nil, smsProvider returns this
	sched              *scheduler.Scheduler
	monitor            *monitor.Monitor
	baseDomain         string
	baseDomains        []string // all configured platform base domains (canonical first); see internal/domains
	cfTunnelDomains    []string // subset of baseDomains reached through a Cloudflare Tunnel; see cftunnel.go
	authServiceURL     string   // base URL of muvee-authservice, e.g. http://muvee-authservice:4181
	agentSecret        string   // shared secret for agent ↔ server authentication
	registryAddr       string   // address of the Docker registry distributed to agents
	registryUser       string   // registry basic-auth username distributed to agents
	registryPassword   string   // registry basic-auth password distributed to agents
	volumeNFSBasePath  string   // base NFS path for project workspace volumes
	datasetNFSBasePath string   // base NFS path for dataset files
	gitRepoBasePath    string   // base path for hosted bare git repos
	brandingDir        string   // directory for uploaded branding assets (logo, favicon)
	tunnelBackendURL   string   // URL that Traefik uses to reach this server for tunnel traffic
	acmeStoragePath    string   // path to Traefik's acme.json (admin cert-status panel)
	serverVersion      string   // git-release version baked into the binary, surfaced via /api/runtime/config
	tunnels            *tunnelRegistry
	cliPending         sync.Map // state -> cliPendingEntry
	oauthPending       sync.Map // state -> oauthPendingEntry; fallback when cookie is missing (cross-host callback)

	// domainOnlyMu guards domainOnlyPrefixes, a cache of the current set of
	// domain_only project subdomains. Refreshed whenever the Traefik config is
	// generated (polled periodically by Traefik) and on project CRUD. Used by
	// TunnelAwareHandler to decide whether a non-"t-*" subdomain request should
	// be routed through the tunnel handler (serving live traffic or the offline
	// placeholder page).
	domainOnlyMu       sync.RWMutex
	domainOnlyPrefixes map[string]bool

	// visits buffers ForwardAuth allow events and flushes them to
	// project_visits in batches. nil-safe: Push is a no-op on a nil
	// recorder, so tests that construct a Server without StartBackgroundWorkers
	// don't have to bother wiring this up.
	visits *visitRecorder

	// baseIPCache memoises DNS resolution of baseDomain (used by
	// handleRuntimeConfig to surface the platform's public IPs to the
	// Custom domains panel so users know what to point apex A records at).
	baseIPCache baseDomainIPCache
}

type ServerConfig struct {
	BaseDomain         string
	BaseDomains        []string // full set of platform base domains, canonical first (see internal/domains.Parse)
	CFTunnelDomains    []string // subset of BaseDomains served via cloudflared instead of ACME (CF_TUNNEL_DOMAINS)
	AuthServiceURL     string
	AgentSecret        string
	RegistryAddr       string
	RegistryUser       string
	RegistryPassword   string
	VolumeNFSBasePath  string
	DatasetNFSBasePath string
	GitRepoBasePath    string
	BrandingDir        string
	TunnelBackendURL   string // URL Traefik uses to reach this server for tunnel proxy (e.g. http://muvee-server:8080)
	ACMEStoragePath    string // path to Traefik's acme.json (defaults to /letsencrypt/acme.json)
	ServerVersion      string // git-release version baked into the binary (e.g. v1.13.0-3-g1d875ac)
}

func NewServer(st *store.Store, authSvc *auth.Service, sched *scheduler.Scheduler, mon *monitor.Monitor, cfg ServerConfig) *Server {
	if cfg.AuthServiceURL == "" {
		cfg.AuthServiceURL = "http://muvee-authservice:4181"
	}
	// Backward compat / tests: a Server constructed with only BaseDomain still
	// gets a one-element base-domain set so host resolution has something to
	// match against.
	if len(cfg.BaseDomains) == 0 && cfg.BaseDomain != "" {
		cfg.BaseDomains = []string{strings.ToLower(cfg.BaseDomain)}
	}
	return &Server{
		store:              st,
		auth:               authSvc,
		devSMS:             sms.NewLogVerifyProvider(),
		sched:              sched,
		monitor:            mon,
		baseDomain:         cfg.BaseDomain,
		baseDomains:        cfg.BaseDomains,
		cfTunnelDomains:    cfg.CFTunnelDomains,
		authServiceURL:     cfg.AuthServiceURL,
		agentSecret:        cfg.AgentSecret,
		registryAddr:       cfg.RegistryAddr,
		registryUser:       cfg.RegistryUser,
		registryPassword:   cfg.RegistryPassword,
		volumeNFSBasePath:  cfg.VolumeNFSBasePath,
		datasetNFSBasePath: cfg.DatasetNFSBasePath,
		gitRepoBasePath:    cfg.GitRepoBasePath,
		brandingDir:        cfg.BrandingDir,
		tunnelBackendURL:   cfg.TunnelBackendURL,
		acmeStoragePath:    cfg.ACMEStoragePath,
		serverVersion:      cfg.ServerVersion,
		tunnels:            newTunnelRegistry(),
		domainOnlyPrefixes: make(map[string]bool),
		visits:             newVisitRecorder(st),
	}
}

// Traffic retention: project_traffic gets one row per HTTP request Traefik
// serves, so it has to expire on a timer that covers every project. It used to
// be pruned inside GetProjectTraffic, which meant a project nobody opened the
// traffic page for never expired anything — that grew to 18M rows / 5.2GB and
// filled the server's disk.
const (
	defaultTrafficRetention = 7 * 24 * time.Hour
	trafficPurgeInterval    = time.Hour
	trafficPurgeQueryBudget = 5 * time.Minute
)

// trafficRetentionWindow reads the TRAFFIC_RETENTION override, so a node whose
// disk or page cache cannot carry a week of one row per request can keep less
// without a rebuild. Any Go duration is accepted ("48h", "36h30m"); anything
// unparseable or non-positive falls back to the default rather than silently
// disabling retention or deleting everything.
func trafficRetentionWindow() time.Duration {
	raw := strings.TrimSpace(os.Getenv("TRAFFIC_RETENTION"))
	if raw == "" {
		return defaultTrafficRetention
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("traffic retention: ignoring invalid TRAFFIC_RETENTION %q, using %s", raw, defaultTrafficRetention)
		return defaultTrafficRetention
	}
	return d
}

// StartBackgroundWorkers launches the server's long-running goroutines (visit
// recorder batch flusher, traffic retention sweeper, etc.). Safe to skip in
// tests that don't exercise those paths.
func (s *Server) StartBackgroundWorkers(ctx context.Context) {
	go s.visits.Run(ctx)
	go s.runTrafficRetention(ctx)
}

// runTrafficRetention sweeps expired project_traffic rows until ctx is
// cancelled, starting with one sweep at boot so a backlog is not left waiting
// for the first tick.
func (s *Server) runTrafficRetention(ctx context.Context) {
	retention := trafficRetentionWindow()
	log.Printf("traffic retention: keeping %s of project traffic", retention)
	ticker := time.NewTicker(trafficPurgeInterval)
	defer ticker.Stop()
	for {
		purgeCtx, cancel := context.WithTimeout(ctx, trafficPurgeQueryBudget)
		n, err := s.store.PurgeOldProjectTraffic(purgeCtx, retention)
		cancel()
		if err != nil {
			log.Printf("traffic retention: purged %d rows then failed: %v", n, err)
		} else if n > 0 {
			log.Printf("traffic retention: purged %d rows older than %s", n, retention)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// refreshDomainOnlyCache replaces the in-memory set of domain_only project
// prefixes with a fresh snapshot from the database. Called after project CRUD
// and from handleTraefikConfig on every Traefik poll.
func (s *Server) refreshDomainOnlyCache(ctx context.Context) {
	projects, err := s.store.ListDomainOnlyProjects(ctx)
	if err != nil {
		log.Printf("refresh domain_only cache: %v", err)
		return
	}
	set := make(map[string]bool, len(projects))
	for _, p := range projects {
		set[p.DomainPrefix] = true
	}
	s.domainOnlyMu.Lock()
	s.domainOnlyPrefixes = set
	s.domainOnlyMu.Unlock()
}

func (s *Server) isDomainOnlyPrefix(prefix string) bool {
	s.domainOnlyMu.RLock()
	defer s.domainOnlyMu.RUnlock()
	return s.domainOnlyPrefixes[prefix]
}

// baseDomainForHost returns the configured platform base domain that the
// request host belongs to, falling back to the canonical baseDomain when the
// host matches none (direct-IP access, an unknown Host header, etc.). This is
// the multi-domain hook: cookies, OAuth callbacks and CORS all resolve the
// base domain per request so they land on whatever domain the user is on.
func (s *Server) baseDomainForHost(host string) string {
	if b, ok := domains.Match(host, s.baseDomains); ok {
		return b
	}
	return s.baseDomain
}

// requestHost returns the user-visible host for this request. Behind Traefik
// the original Host arrives in X-Forwarded-Host; bare requests fall back to
// r.Host.
func requestHost(r *http.Request) string {
	if h := r.Header.Get("X-Forwarded-Host"); h != "" {
		return strings.ToLower(strings.TrimSpace(h))
	}
	return strings.ToLower(strings.TrimSpace(r.Host))
}

// projectPrefixForHost splits a lowercased host into its project domain prefix
// under whichever configured base domain it belongs to (longest match wins,
// see domains.Match). apex is true when host is a base domain itself;
// underBase is false when host is under none of them (custom-domain alias).
func projectPrefixForHost(host string, bases []string) (prefix string, apex, underBase bool) {
	base, ok := domains.Match(host, bases)
	if !ok {
		return "", false, false
	}
	h := domains.NormalizeHost(host)
	if h == base {
		return "", true, true
	}
	return strings.TrimSuffix(h, "."+base), false, true
}

// oauthRedirectFor returns the per-request OAuth callback URL for a provider:
// the provider's canonical baked redirect with its host rebased onto the base
// domain the request arrived on, so a panel login started on app.muvee.ai
// comes back to app.muvee.ai (and drops its session cookie there) instead of
// the canonical muveeai.com. Returns "" when the provider is unknown or has no
// baked redirect, in which case callers fall back to the provider default.
func (s *Server) oauthRedirectFor(providerName string, r *http.Request) string {
	canonical, err := s.auth.CanonicalRedirectURL(providerName)
	if err != nil || canonical == "" {
		return ""
	}
	return domains.RebaseHost(canonical, s.baseDomains, s.baseDomainForHost(requestHost(r)))
}

// internalAPIKey returns the deterministic shared key used by muvee-authservice
// to call this server's /api/internal/* endpoints. Both processes derive it
// from JWT_SECRET so no extra env var is required.
func internalAPIKey() string {
	h := sha256.Sum256([]byte(os.Getenv("JWT_SECRET")))
	return hex.EncodeToString(h[:])
}

// handleInternalAccessCheck answers Traefik ForwardAuth's per-project access
// query. Called only by muvee-authservice on the internal docker network and
// authenticated via X-Muvee-Internal-Key.
func (s *Server) handleInternalAccessCheck(w http.ResponseWriter, r *http.Request) {
	expected := internalAPIKey()
	got := r.Header.Get("X-Muvee-Internal-Key")
	if expected == "" || subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	projectIDStr := r.URL.Query().Get("project_id")
	email := strings.TrimSpace(strings.ToLower(r.URL.Query().Get("email")))
	userIDStr := strings.TrimSpace(r.URL.Query().Get("user_id"))
	// email stays the primary key; user_id is the fallback for downstream
	// users whose IdP surfaced no address (identity bound on (provider, sub)
	// in oauth_accounts), so a session must carry at least one of them.
	if projectIDStr == "" || (email == "" && userIDStr == "") {
		jsonErr(w, fmt.Errorf("project_id and one of email or user_id are required"), 400)
		return
	}
	projectID, err := uuid.Parse(projectIDStr)
	if err != nil {
		jsonErr(w, fmt.Errorf("invalid project_id"), 400)
		return
	}
	sids := parseSessionIDs(r)
	var res store.AccessCheckResult
	if email != "" {
		res, err = s.store.IsProjectAccessAllowedByEmail(r.Context(), email, projectID, sids)
	} else {
		userID, perr := uuid.Parse(userIDStr)
		if perr != nil {
			jsonErr(w, fmt.Errorf("invalid user_id"), 400)
			return
		}
		res, err = s.store.IsProjectAccessAllowedByUserID(r.Context(), userID, projectID, sids)
	}
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	resp := map[string]interface{}{
		"allowed": res.Allowed,
		"mode":    res.Mode,
		// The project's account badge switch, for authservice's
		// /_oauth/account-ui (BACKLOG-20261121-001). An older authservice
		// ignores the field.
		"account_badge": res.AccountBadge,
	}
	// Console-logout revocation of browser sessions (session_iat,
	// BACKLOG-20261117-008), of CLI device-flow tokens (cli_iat,
	// BACKLOG-20261117-009) and per-session sid revocation
	// (BACKLOG-20261117-007), all answered by the same query that read the
	// users row above. Each time point is compared with its own column only.
	iat, hasIAT, perr := parseSessionIAT(r)
	if perr != nil {
		jsonErr(w, perr, 400)
		return
	}
	cliIAT, hasCLIIAT, perr := parseCLIIAT(r)
	if perr != nil {
		jsonErr(w, perr, 400)
		return
	}
	if (hasIAT && fwdSessionRevoked(res.FwdSessionsRevokedAt, iat)) ||
		(hasCLIIAT && fwdSessionRevoked(res.CLITokensRevokedAt, cliIAT)) ||
		res.SessionIDRevoked {
		resp["session_revoked"] = true
		jsonOK(w, resp)
		return
	}
	if res.Allowed && !res.IsAdmin && res.UserID != uuid.Nil {
		// Buffered batch UPSERT into project_visits; non-blocking.
		s.visits.Push(projectID, res.UserID)
	}
	// On deny we no longer set reject_redirect_url here — the request-access
	// page now lives on the project subdomain itself, so muvee-authservice
	// constructs that redirect from its own X-Forwarded-Host. muvee-server
	// has no way to know which subdomain the user came from.
	jsonOK(w, resp)
}

// handleInternalProjectInfo returns minimal project info (id, name, access_mode,
// owner display) so muvee-authservice can render the request-access page on
// the project subdomain without forwarding the user to the platform domain.
// Subdomain ForwardAuth never has a platform JWT, so this path is gated on
// X-Muvee-Internal-Key instead. The projection deliberately omits git_url,
// secrets, env, etc. — anything that could leak project internals.
func (s *Server) handleInternalProjectInfo(w http.ResponseWriter, r *http.Request) {
	expected := internalAPIKey()
	got := r.Header.Get("X-Muvee-Internal-Key")
	if expected == "" || subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if p == nil {
		jsonErr(w, nil, http.StatusNotFound)
		return
	}
	jsonOK(w, projectMinimalInfo(p))
}

// handleInternalProjectByHost resolves a project from an inbound Host header
// and returns the auth-relevant configuration. A host under any of the
// configured base domains (BASE_DOMAINS) resolves by its prefix, so
// `x.<alias-base>` finds the same project as `x.<canonical-base>`. Used by authservice for
// endpoints that only know the subdomain (e.g. /_oauth/providers,
// /_oauth/login-token) — the request never carries a project_id.
func (s *Server) handleInternalProjectByHost(w http.ResponseWriter, r *http.Request) {
	expected := internalAPIKey()
	got := r.Header.Get("X-Muvee-Internal-Key")
	if expected == "" || subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	host := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("host")))
	if host == "" {
		jsonErr(w, fmt.Errorf("host param required"), http.StatusBadRequest)
		return
	}
	bases := s.baseDomains
	if len(bases) == 0 && s.baseDomain != "" {
		bases = []string{s.baseDomain}
	}
	prefix, apex, underBase := projectPrefixForHost(host, bases)
	var p *store.Project
	switch {
	case underBase && !apex:
		var err error
		p, err = s.store.GetProjectByDomainPrefix(r.Context(), prefix)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if p == nil {
			// Not a project's default `<prefix>.<base>` — it may still be a
			// base-domain alias (a second prefix) attached to a project.
			p, err = s.store.GetProjectByAliasHost(r.Context(), host)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
		}
	case apex:
		jsonErr(w, fmt.Errorf("apex host carries no project"), http.StatusNotFound)
		return
	default:
		// Not under the platform base_domain — could still be a custom-domain
		// alias attached to a project. project_aliases enforces lowercase, and
		// `host` is already lowercased above.
		var err error
		p, err = s.store.GetProjectByAliasHost(r.Context(), host)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
	}
	if p == nil {
		// include_tunnel=1 (the central SSO host resolving a sign-in target,
		// BACKLOG-20261117-007): a live tunnel with no bound project is still
		// a muvee-routed host. Its credential audience is host:<prefix>, which,
		// like project:<id>, is the same under every base domain. Other callers
		// keep the "404 = no project" contract.
		if underBase && !apex && r.URL.Query().Get("include_tunnel") == "1" && s.tunnels != nil && s.tunnels.get(prefix) != nil {
			jsonOK(w, map[string]any{
				"aud":    "host:" + prefix,
				"tunnel": true,
			})
			return
		}
		jsonErr(w, nil, http.StatusNotFound)
		return
	}
	// Per-project branding columns drive the forward-auth login page visual.
	// Empty values fall back to platform-wide system_settings (read here so
	// authservice doesn't need a separate roundtrip), and finally to built-in
	// defaults baked into the Go template.
	platformSiteName, _ := s.store.GetSetting(r.Context(), "site_name")
	platformLogoURL, _ := s.store.GetSetting(r.Context(), "logo_url")
	platformFaviconURL, _ := s.store.GetSetting(r.Context(), "favicon_url")
	// password_login toggles the username/password form on the downstream
	// login page. It is intentionally orthogonal to enabled_providers (that
	// whitelist governs OAuth providers; empty there means "inherit all",
	// which must not accidentally enable password entry): the form appears
	// exactly when the project has at least one enabled demo account.
	passwordAccounts, err := s.store.CountEnabledProjectPasswordAccounts(r.Context(), p.ID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]any{
		"project_id":        p.ID.String(),
		"aud":               "project:" + p.ID.String(),
		"project_name":      p.Name,
		"domain_prefix":     p.DomainPrefix,
		"enabled_providers": p.EnabledProviders,
		"auth_required":     p.AuthRequired,
		"access_mode":       p.AccessMode,
		"password_login":    passwordAccounts > 0,
		"sms_login":         p.SMSLoginEnabled,
		"branding": map[string]any{
			"site_name":            p.BrandingSiteName,
			"logo_url":             p.BrandingLogoURL,
			"favicon_url":          p.BrandingFaviconURL,
			"primary_color":        p.BrandingPrimaryColor,
			"sidebar_bg":           p.BrandingSidebarBg,
			"tagline":              p.BrandingTagline,
			"description":          p.BrandingDescription,
			"footer_text":          p.BrandingFooterText,
			"trust_text":           p.BrandingTrustText,
			"platform_site_name":   platformSiteName,
			"platform_logo_url":    platformLogoURL,
			"platform_favicon_url": platformFaviconURL,
		},
	})
}

// handleInternalSubmitAccessRequest is called by muvee-authservice when a user
// submits the request-access form on a project subdomain. The user is
// identified by email (extracted from the muvee_fwd_session JWT validated by
// authservice) rather than by a platform JWT, so this endpoint must be
// internal-key-gated. Body: {project_id, email, reason}.
func (s *Server) handleInternalSubmitAccessRequest(w http.ResponseWriter, r *http.Request) {
	expected := internalAPIKey()
	got := r.Header.Get("X-Muvee-Internal-Key")
	if expected == "" || subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var body struct {
		ProjectID string `json:"project_id"`
		Email     string `json:"email"`
		UserID    string `json:"user_id"`
		Reason    string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, fmt.Errorf("invalid json: %w", err), http.StatusBadRequest)
		return
	}
	body.Email = strings.TrimSpace(strings.ToLower(body.Email))
	body.UserID = strings.TrimSpace(body.UserID)
	// The request row is keyed on users.id either way; email is just the more
	// common way to find it. An email-less requester sends the id directly.
	if body.ProjectID == "" || (body.Email == "" && body.UserID == "") {
		jsonErr(w, fmt.Errorf("project_id and one of email or user_id are required"), http.StatusBadRequest)
		return
	}
	projectID, err := uuid.Parse(body.ProjectID)
	if err != nil {
		jsonErr(w, fmt.Errorf("invalid project_id"), http.StatusBadRequest)
		return
	}
	var user *store.User
	if body.Email != "" {
		user, err = s.store.GetUserByEmail(r.Context(), body.Email)
	} else {
		userID, perr := uuid.Parse(body.UserID)
		if perr != nil {
			jsonErr(w, fmt.Errorf("invalid user_id"), http.StatusBadRequest)
			return
		}
		user, err = s.store.GetUserByID(r.Context(), userID)
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if user == nil {
		jsonErr(w, fmt.Errorf("user not found"), http.StatusNotFound)
		return
	}
	reason := strings.TrimSpace(body.Reason)
	if len(reason) > 1000 {
		reason = reason[:1000]
	}
	req, err := s.store.CreateAccessRequest(r.Context(), projectID, user.ID, reason)
	if err != nil {
		if errors.Is(err, store.ErrAccessRequestAlreadyApproved) {
			jsonOK(w, map[string]any{"already_allowed": true})
			return
		}
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]any{
		"already_allowed": false,
		"request":         req,
	})
}

// projectMinimalInfo is the shared projection for endpoints that expose
// project metadata to non-members (request-access flow). Keeps everything
// safe to share with users who do not yet have ACL access.
func projectMinimalInfo(p *store.Project) map[string]any {
	return map[string]any{
		"id":          p.ID.String(),
		"name":        p.Name,
		"access_mode": p.AccessMode,
		"owner_name":  p.OwnerName,
		"owner_email": p.OwnerEmail,
	}
}

// handleInternalAuthUpsert lets the standalone authservice (which terminates
// per-subdomain ForwardAuth OAuth flows) register the user it just verified
// into muvee-server's `users` table. Without this, users that only ever
// authenticated through a per-project subdomain (e.g. flab.muveeai.com via
// Feishu) never get a row created and trip the "not a member of this project"
// rejection in IsProjectAccessAllowedByEmail even for public projects.
//
// Authenticated via X-Muvee-Internal-Key (sha256 of the shared JWT_SECRET).
// Errors map: 401 (key), 400 (payload), 403 + {"code":"not_invited"} when
// invite mode rejects the email, 500 otherwise.
func (s *Server) handleInternalAuthUpsert(w http.ResponseWriter, r *http.Request) {
	expected := internalAPIKey()
	got := r.Header.Get("X-Muvee-Internal-Key")
	if expected == "" || subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var body struct {
		Email       string `json:"email"`
		Name        string `json:"name"`
		AvatarURL   string `json:"avatar_url"`
		Provider    string `json:"provider"`
		InviteToken string `json:"invite_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, fmt.Errorf("invalid json: %w", err), http.StatusBadRequest)
		return
	}
	body.Email = strings.TrimSpace(strings.ToLower(body.Email))
	body.Provider = strings.TrimSpace(body.Provider)
	if body.Email == "" || body.Provider == "" {
		jsonErr(w, fmt.Errorf("email and provider are required"), http.StatusBadRequest)
		return
	}
	user, err := s.auth.EnsureUser(r.Context(), body.Provider, body.Email, body.Name, body.AvatarURL, body.InviteToken)
	if err != nil {
		if errors.Is(err, auth.ErrNotInvited) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"code":  "not_invited",
				"error": err.Error(),
			})
			return
		}
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]interface{}{
		"user_id": user.ID.String(),
		// The stored avatar, which is not necessarily the one the caller sent:
		// an inlined data URI has been materialised into a URL, and an admin
		// override (users.avatar_overridden) wins over the provider's value
		// entirely. authservice signs its session with this, so the two planes
		// agree on what the user's avatar is.
		"avatar_url": user.AvatarURL,
		"role":       string(user.Role),
		"authorized": user.Authorized,
	})
}

// handleInternalAuthIdentityUpsert is the lightweight counterpart to
// handleInternalAuthUpsert: it performs an identity-only upsert (writes the
// users row, skips ALLOWED_DOMAINS, invite-mode gate, and ADMIN_EMAILS
// promotion) so subdomain ForwardAuth callbacks can record their users
// without inheriting platform-side policy. ALLOWED_DOMAINS is a platform
// admission rule and invite mode is a platform invite gate; subdomain
// projects have their own AuthAllowedDomains and ACL list and should not be
// blocked by either.
//
// The identity may be keyed either way: `email` takes precedence when the IdP
// surfaced one (so the user keeps matching a project's auth_allowed_domains
// whitelist and any pre-existing email-keyed row), and (`provider`,
// `provider_user_id`) is the fallback for IdPs that surface no address —
// Twitter/X, Discord without the email scope, Apple Hide-My-Email. The latter
// lands in oauth_accounts with users.email left NULL, so such a user can only
// reach a private project through an explicit project_access_users grant.
//
// Authenticated via X-Muvee-Internal-Key. Errors map: 401 (key), 400
// (payload), 500 otherwise. Unlike upsert, this endpoint never returns 403 /
// not_invited because the invite gate does not apply.
func (s *Server) handleInternalAuthIdentityUpsert(w http.ResponseWriter, r *http.Request) {
	expected := internalAPIKey()
	got := r.Header.Get("X-Muvee-Internal-Key")
	if expected == "" || subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var body struct {
		Email          string `json:"email"`
		Name           string `json:"name"`
		AvatarURL      string `json:"avatar_url"`
		Provider       string `json:"provider"`
		ProviderUserID string `json:"provider_user_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, fmt.Errorf("invalid json: %w", err), http.StatusBadRequest)
		return
	}
	body.Email = strings.TrimSpace(strings.ToLower(body.Email))
	body.Provider = strings.TrimSpace(body.Provider)
	body.ProviderUserID = strings.TrimSpace(body.ProviderUserID)
	subjectKeyed := body.Provider != "" && body.ProviderUserID != ""
	if body.Email == "" && !subjectKeyed {
		jsonErr(w, fmt.Errorf("email, or both provider and provider_user_id, are required"), http.StatusBadRequest)
		return
	}
	var user *store.User
	var err error
	if body.Email != "" {
		user, err = s.auth.EnsureIdentity(r.Context(), body.Email, body.Name, body.AvatarURL)
	} else {
		user, err = s.auth.EnsureIdentityFromOAuth(r.Context(), body.Provider, body.ProviderUserID, body.Name, body.AvatarURL)
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]interface{}{
		"user_id": user.ID.String(),
		// See handleInternalAuthUpsert: the stored avatar, post-materialisation
		// and post-admin-override, which is what authservice puts in the
		// session rather than the value it sent up.
		"avatar_url": user.AvatarURL,
	})
}

// handleInternalAuthProjectInvite consumes a project-scoped invitation link on
// behalf of a user identified by id. It exists because the email-keyed
// /api/internal/auth/upsert cannot serve an identity that has no email: the
// link would be dropped and the invitee would land on request-access despite
// holding a valid invitation.
//
// Authenticated via X-Muvee-Internal-Key. Errors map: 401 (key), 400 (payload,
// or a platform-scoped link, which grants membership this path cannot),
// 500 otherwise. A token matching no valid link answers 200 with
// {"granted":false} — expired and revoked links must not break a login that is
// otherwise fine.
func (s *Server) handleInternalAuthProjectInvite(w http.ResponseWriter, r *http.Request) {
	expected := internalAPIKey()
	got := r.Header.Get("X-Muvee-Internal-Key")
	if expected == "" || subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var body struct {
		UserID      string `json:"user_id"`
		InviteToken string `json:"invite_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, fmt.Errorf("invalid json: %w", err), http.StatusBadRequest)
		return
	}
	body.UserID = strings.TrimSpace(body.UserID)
	body.InviteToken = strings.TrimSpace(body.InviteToken)
	if body.UserID == "" || body.InviteToken == "" {
		jsonErr(w, fmt.Errorf("user_id and invite_token are required"), http.StatusBadRequest)
		return
	}
	userID, err := uuid.Parse(body.UserID)
	if err != nil {
		jsonErr(w, fmt.Errorf("invalid user_id"), http.StatusBadRequest)
		return
	}
	granted, err := s.auth.ConsumeProjectInviteForUserID(r.Context(), userID, body.InviteToken)
	if err != nil {
		if errors.Is(err, auth.ErrInviteNotProjectScoped) {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]interface{}{"granted": granted})
}

// loadSocialConfigsFromSettings reads system_settings and assembles the set
// of social-OAuth providers admins have enabled via /admin/settings. Returns
// a zero-value SocialConfigs (all nil pointers) when nothing is enabled.
// Shared between handleInternalOAuthSocialProviders (which ships the result
// — secrets and all — to muvee-authservice) and handleListDownstreamProviders
// (which only needs the enabled set, never the secrets).
func (s *Server) loadSocialConfigsFromSettings(ctx context.Context) (auth.SocialConfigs, error) {
	settings, err := s.store.GetAllSettings(ctx)
	if err != nil {
		return auth.SocialConfigs{}, err
	}
	var cfg auth.SocialConfigs
	if settings["google_enabled"] == "true" {
		cfg.Google = &auth.GoogleConfig{
			ClientID:     settings["google_client_id"],
			ClientSecret: settings["google_client_secret"],
		}
	}
	if settings["discord_enabled"] == "true" {
		cfg.Discord = &auth.DiscordConfig{
			ClientID:     settings["discord_client_id"],
			ClientSecret: settings["discord_client_secret"],
		}
	}
	if settings["facebook_enabled"] == "true" {
		cfg.Facebook = &auth.FacebookConfig{
			ClientID:     settings["facebook_client_id"],
			ClientSecret: settings["facebook_client_secret"],
		}
	}
	if settings["twitter_enabled"] == "true" {
		cfg.Twitter = &auth.TwitterConfig{
			ClientID:     settings["twitter_client_id"],
			ClientSecret: settings["twitter_client_secret"],
		}
	}
	if settings["entra_enabled"] == "true" {
		// Same resolver the platform-side provider uses, so one credential set
		// (settings first, ENTRA_* env fallback) drives both planes.
		ec := auth.EntraConfigFromSettings(settings)
		cfg.Entra = &ec
	}
	if settings["apple_enabled"] == "true" {
		cfg.Apple = &auth.AppleConfig{
			ClientID:      settings["apple_client_id"],
			TeamID:        settings["apple_team_id"],
			KeyID:         settings["apple_key_id"],
			PrivateKeyPEM: settings["apple_private_key_p8"],
		}
	}
	return cfg, nil
}

// handleInternalOAuthSocialProviders returns the social provider configs
// (Discord / Apple / Facebook / Twitter) read from system_settings. Used by
// muvee-authservice at startup and on /_oauth/internal/reload so admins can
// configure social providers at runtime via /admin/settings instead of env
// vars. Body contains client secrets + Apple .p8 PEM, so X-Muvee-Internal-Key
// authentication is mandatory.
func (s *Server) handleInternalOAuthSocialProviders(w http.ResponseWriter, r *http.Request) {
	expected := internalAPIKey()
	got := r.Header.Get("X-Muvee-Internal-Key")
	if expected == "" || subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	cfg, err := s.loadSocialConfigsFromSettings(r.Context())
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, cfg)
}

// agentSecretMiddleware rejects requests that do not carry the correct X-Agent-Secret header.
// Fails closed when no secret is configured (the server refuses to start without one,
// so this branch is defense-in-depth) and uses constant-time comparison.
func (s *Server) agentSecretMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("X-Agent-Secret")
		if s.agentSecret == "" || subtle.ConstantTimeCompare([]byte(got), []byte(s.agentSecret)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// allowedOrigin reports whether origin should be allowed by the chi-cors
// middleware. The previous setting was `AllowedOrigins: ["*"] + AllowCredentials: true`
// which (in PAT-bearer flows that aren't subject to the browser's credentialed
// wildcard rejection) effectively let any third-party site read authenticated
// API responses. We now allow only the platform's own base domain. The
// per-subdomain user-info endpoint has its own dedicated middleware
// (applyUserInfoCORS) that mirrors any *.baseDomain origin — that path is
// intentional and unaffected by this restriction.
func (s *Server) allowedOrigin(origin string) bool {
	if origin == "" {
		return false
	}
	base := strings.ToLower(strings.TrimSpace(s.baseDomain))
	if base == "" {
		return false
	}
	// Local dev shorthand: baseDomain may include a port (e.g. "localhost:8080").
	if base == "localhost" || strings.HasPrefix(base, "localhost:") || strings.HasPrefix(base, "127.0.0.1:") {
		// Permit any localhost / 127.0.0.1 origin (http/https, any port) during local dev.
		lo := strings.ToLower(origin)
		if strings.HasPrefix(lo, "http://localhost") ||
			strings.HasPrefix(lo, "https://localhost") ||
			strings.HasPrefix(lo, "http://127.0.0.1") ||
			strings.HasPrefix(lo, "https://127.0.0.1") {
			return true
		}
	}
	// Strict: only the https://${base} origin of a configured base domain is
	// allowed. Under multi-domain the panel is served under each apex, so each
	// canonical base-domain origin must pass CORS.
	bases := s.baseDomains
	if len(bases) == 0 {
		bases = []string{s.baseDomain}
	}
	for _, b := range bases {
		if strings.EqualFold(origin, "https://"+strings.ToLower(strings.TrimSpace(b))) {
			return true
		}
	}
	return false
}

func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	r.Use(cors.Handler(cors.Options{
		AllowOriginFunc:  func(_ *http.Request, origin string) bool { return s.allowedOrigin(origin) },
		AllowedMethods:   []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Accept", "Authorization", "Content-Type"},
		AllowCredentials: true,
	}))
	// Refuse browser writes from other origins before any route runs
	// (BUG-20261123-001); see crossOriginGuard.
	r.Use(s.crossOriginGuard)

	// Auth – provider-agnostic routes (/auth/{provider}/login and /auth/{provider}/callback)
	r.Get("/auth/{provider}/login", s.handleProviderLogin)
	r.Get("/auth/{provider}/callback", s.handleProviderCallback)
	r.Post("/auth/logout", s.handleLogout)

	// Public platform (admin-plane) phone / SMS verification-code login. Gated
	// by PLATFORM_PHONE_LOGIN (404 when off). Distinct from the internal-key
	// downstream SMS endpoints under /api/internal/auth/sms/.
	r.Post("/auth/phone/send-code", s.handlePlatformSMSSendCode)
	r.Post("/auth/phone/verify", s.handlePlatformSMSVerify)

	// CLI device-flow auth
	r.Get("/auth/cli/login", s.handleCLILogin)

	// Public: list enabled auth providers (used by frontend to render login buttons)
	r.Get("/api/auth/providers", s.handleListProviders)
	// Public: list providers available to the downstream sign-in flow — env
	// providers ∪ social providers admins enabled via /admin/settings. The
	// project Auth tab's SIGN-IN PROVIDERS checkboxes read from this so what
	// project owners see matches what muvee-authservice actually serves on
	// the subdomain /_oauth/login page.
	r.Get("/api/auth/downstream-providers", s.handleListDownstreamProviders)

	// Public skill document for Claude
	r.Get("/api/skill", s.handleSkill)
	// Public one-liner install script for muveectl
	r.Get("/api/install.sh", s.handleInstallScript)
	// Public muveectl binary download; served from embed when available,
	// otherwise 302-redirected to the matching GitHub release asset.
	r.Get("/api/muveectl/{asset}", s.handleMuveectlDownload)

	// Traefik HTTP provider – no auth, consumed only by Traefik on the internal network
	r.Get("/api/traefik/config", s.handleTraefikConfig)

	// Internal access-check endpoint called by muvee-authservice during ForwardAuth.
	// Authenticated via X-Muvee-Internal-Key (derived from JWT_SECRET).
	r.Get("/api/internal/access/check", s.handleInternalAccessCheck)
	r.Get("/api/internal/auth/session-revoked", s.handleInternalSessionRevoked)
	r.Post("/api/internal/auth/revoke-sids", s.handleInternalRevokeSessionIDs)
	// Internal project info + access-request submission endpoints — used by
	// muvee-authservice to render and process the request-access page directly
	// on the project subdomain (no platform-domain hop needed).
	r.Get("/api/internal/projects/{id}", s.handleInternalProjectInfo)
	// Lookup variant keyed by Host header — used by SDK / authservice endpoints
	// that only have the inbound subdomain (no project_id query param), e.g.
	// /_oauth/providers and /_oauth/login-token.
	r.Get("/api/internal/projects/by-host", s.handleInternalProjectByHost)
	r.Post("/api/internal/access/submit-request", s.handleInternalSubmitAccessRequest)
	// Internal identity-only user upsert called by muvee-authservice after a
	// per-subdomain OAuth callback completes, so server's users table stays in
	// sync with users that authenticated only on subdomains. Identity-only
	// means no domain check, no invite gate, no platform_members row — those
	// are platform-side concerns that subdomain users should not inherit.
	r.Post("/api/internal/auth/identity-upsert", s.handleInternalAuthIdentityUpsert)
	r.Post("/api/internal/auth/project-invite", s.handleInternalAuthProjectInvite)
	// Internal credential check for the downstream password ("demo account")
	// login form rendered by muvee-authservice. Verifies the bcrypt hash and
	// upserts the identity via oauth_accounts (provider='password').
	r.Post("/api/internal/auth/password-login", s.handleInternalAuthPasswordLogin)
	r.Post("/api/internal/auth/sms/send-code", s.handleInternalAuthSMSSendCode)
	r.Post("/api/internal/auth/sms/verify", s.handleInternalAuthSMSVerify)
	// Internal endpoint: returns the current social-OAuth provider configs
	// (Discord / Apple / Facebook / Twitter) for authservice to instantiate.
	// Body contains secrets, so X-Muvee-Internal-Key is mandatory.
	r.Get("/api/internal/oauth/social-providers", s.handleInternalOAuthSocialProviders)
	// Legacy upsert endpoint kept for rolling-upgrade compatibility with
	// older authservice binaries that still call this path. New code should
	// not depend on it; remove once everything is on identity-upsert.
	r.Post("/api/internal/auth/upsert", s.handleInternalAuthUpsert)

	// Public community feed – no auth required
	r.Get("/api/public/projects", s.handlePublicProjects)

	// Public system settings (branding, onboarding state) – no auth required
	r.Get("/api/public/settings", s.handleGetPublicSettings)

	// Public branding assets (uploaded logo/favicon) – no auth required
	r.Get("/api/public/branding/{filename}", s.handleServeBranding)
	// Public avatar files (materialised from providers that inline the image,
	// i.e. Entra) – no auth required, loaded by <img> on project subdomains
	r.Get("/api/public/avatars/{filename}", s.handleServeAvatar)

	// Git Smart HTTP protocol – uses its own Basic Auth (API tokens)
	if s.gitRepoBasePath != "" {
		r.Handle("/git/*", gitrepo.HTTPHandler(s.gitRepoBasePath, s.gitHTTPAuth, s.gitPostReceive))
	}

	// Protected
	r.Group(func(r chi.Router) {
		r.Use(s.auth.Middleware)

		r.Get("/api/me", s.handleMe)
		r.Patch("/api/me", s.handleUpdateMe)
		// Personal Access Tokens — per-user, not project-scoped. Used by AI
		// agents and other programmatic clients to call the API on behalf of
		// the signed-in user without holding their JWT.
		r.Get("/api/me/tokens", s.listUserTokens)
		r.Post("/api/me/tokens", s.createUserToken)
		r.Delete("/api/me/tokens/{tokenId}", s.deleteUserToken)
		// Void every CLI device-flow token issued to the caller so far
		// (BACKLOG-20261117-009); console session and subsite sessions stay.
		r.Post("/api/me/cli-tokens/revoke", s.handleRevokeCLITokens)
		// Console "subsite sign-ins" card (BACKLOG-20261121-001): sign out of
		// every subsite (console session and CLI tokens stay), and the
		// subsites visited recently, each linking to its /_oauth/me.
		r.Post("/api/me/fwd-sessions/revoke", s.handleRevokeFwdSessions)
		r.Get("/api/me/visited-projects", s.handleListVisitedProjects)
		r.Get("/api/runtime/config", s.handleRuntimeConfig)

		// Authorization – any authenticated user can check status and submit requests
		r.Get("/api/authorization/status", s.handleAuthorizationStatus)
		r.Post("/api/authorization/request", s.handleCreateAuthorizationRequest)

		// Projects (list is available to all authenticated users; unauthorized users see public projects)
		r.Get("/api/projects", s.listProjects)

		// Project-scoped API Tokens (requires authorization)
		r.Get("/api/projects/{id}/tokens", s.listProjectTokens)
		r.Post("/api/projects/{id}/tokens", s.createProjectToken)
		r.Delete("/api/projects/{id}/tokens/{tokenId}", s.deleteProjectToken)

		// Secrets (requires authorization for create)
		r.Get("/api/secrets", s.listSecrets)
		r.Post("/api/secrets", s.requireAuthorized(s.createSecret))
		r.Delete("/api/secrets/{id}", s.deleteSecret)

		// Projects (write operations require authorization)
		r.Post("/api/projects", s.requireAuthorized(s.createProject))
		// /info returns the same minimal projection that subdomain authservice
		// uses. Open to any authenticated user so the platform-domain
		// /request-access deep-link can render even before the user has been
		// approved (the regular getProject endpoint 404s non-members).
		r.Get("/api/projects/{id}/info", s.getProjectInfo)
		r.Get("/api/projects/{id}", s.getProject)
		r.Put("/api/projects/{id}", s.requireAuthorized(s.updateProject))
		r.Delete("/api/projects/{id}", s.requireAuthorized(s.deleteProject))
		r.Get("/api/projects/{id}/datasets", s.getProjectDatasets)
		r.Put("/api/projects/{id}/datasets", s.requireAuthorized(s.setProjectDatasets))
		r.Get("/api/projects/{id}/env-vars", s.listProjectEnvVars)
		r.Post("/api/projects/{id}/env-vars", s.requireAuthorized(s.createProjectEnvVar))
		r.Patch("/api/projects/{id}/env-vars/{varId}", s.requireAuthorized(s.updateProjectEnvVar))
		r.Delete("/api/projects/{id}/env-vars/{varId}", s.requireAuthorized(s.deleteProjectEnvVar))
		r.Get("/api/projects/{id}/git-credential", s.getProjectGitCredential)
		r.Put("/api/projects/{id}/git-credential", s.requireAuthorized(s.setProjectGitCredential))
		r.Get("/api/projects/{id}/access-users", s.listProjectAccessUsers)
		r.Post("/api/projects/{id}/access-users", s.requireAuthorized(s.addProjectAccessUser))
		r.Delete("/api/projects/{id}/access-users/{userId}", s.requireAuthorized(s.removeProjectAccessUser))
		r.Get("/api/projects/{id}/invitation-links", s.listProjectInvitationLinks)
		r.Post("/api/projects/{id}/invitation-links", s.requireAuthorized(s.createProjectInvitationLink))
		r.Delete("/api/projects/{id}/invitation-links/{linkId}", s.requireAuthorized(s.deleteProjectInvitationLink))
		r.Get("/api/projects/{id}/invitation-links/{linkId}/uses", s.listProjectInvitationLinkUses)
		r.Get("/api/projects/{id}/password-accounts", s.listProjectPasswordAccounts)
		r.Post("/api/projects/{id}/password-accounts", s.requireAuthorized(s.createProjectPasswordAccount))
		r.Patch("/api/projects/{id}/password-accounts/{accountId}", s.requireAuthorized(s.updateProjectPasswordAccount))
		r.Delete("/api/projects/{id}/password-accounts/{accountId}", s.requireAuthorized(s.deleteProjectPasswordAccount))
		r.Get("/api/projects/{id}/aliases", s.listProjectAliases)
		r.Post("/api/projects/{id}/aliases", s.requireAuthorized(s.createProjectAlias))
		r.Delete("/api/projects/{id}/aliases/{aliasId}", s.requireAuthorized(s.deleteProjectAlias))
		r.Get("/api/projects/{id}/visits", s.listProjectVisits)
		r.Get("/api/projects/{id}/access-requests", s.listProjectAccessRequests)
		r.Post("/api/projects/{id}/access-requests", s.createAccessRequest)
		r.Get("/api/access-requests/pending", s.listPendingAccessRequestsForOwner)
		r.Post("/api/access-requests/{id}/approve", s.requireAuthorized(s.approveAccessRequest))
		r.Post("/api/access-requests/{id}/deny", s.requireAuthorized(s.denyAccessRequest))
		r.Post("/api/projects/{id}/deploy", s.requireAuthorized(s.triggerDeploy))
		r.Get("/api/projects/{id}/deployments", s.listDeployments)
		r.Post("/api/projects/{id}/runtime-logs", s.requireAuthorized(s.triggerRuntimeLogs))
		r.Post("/api/projects/{id}/restart", s.requireAuthorized(s.triggerRestart))
		r.Post("/api/projects/{id}/pause", s.requireAuthorized(s.triggerPause))
		r.Post("/api/projects/{id}/resume", s.requireAuthorized(s.triggerResume))
		r.Post("/api/projects/{id}/env", s.requireAuthorized(s.triggerEnvInspect))
		r.Post("/api/projects/{id}/describe", s.requireAuthorized(s.triggerDescribe))
		r.Get("/api/projects/{id}/events", s.getProjectEvents)
		r.Get("/api/tasks/{id}", s.getTaskStatus)
		r.Get("/api/projects/{id}/metrics", s.getProjectMetrics)
		r.Get("/api/projects/{id}/traffic", s.getProjectTraffic)
		r.Get("/api/projects/{id}/workspace", s.workspaceList)
		r.Get("/api/projects/{id}/workspace/download", s.workspaceDownload)
		r.Post("/api/projects/{id}/workspace/upload", s.requireAuthorized(s.workspaceUpload))
		r.Delete("/api/projects/{id}/workspace", s.requireAuthorized(s.workspaceDelete))

		// Project proxy – forward requests to the running container
		r.HandleFunc("/api/projects/{id}/proxy", s.handleProjectProxy)
		r.HandleFunc("/api/projects/{id}/proxy/*", s.handleProjectProxy)

		// Run a command inside the project container with a host PTY, routed
		// through the agent control channel. Auth required + project access
		// check happens inside the handler.
		r.Get("/api/projects/{id}/exec", s.handleProjectExec)
		// Copy files to/from the project container, routed through the agent
		// control channel via `docker cp` tar streams on the agent side.
		r.Get("/api/projects/{id}/cp", s.handleProjectCp)

		// Adhoc tunnel – WebSocket endpoint for CLI tunnel connections.
		// Gated on requireAuthorized: publishing on the platform's apex domain
		// (even ephemeral t-* prefixes) requires the same authorization a deploy
		// does. Otherwise an unprivileged user under invite/request access mode
		// could host arbitrary content under the platform's TLS/reputation.
		r.Get("/api/tunnel/connect", s.requireAuthorized(s.handleTunnelConnect))

		// Hosted git repository browser
		r.Get("/api/projects/{id}/repo/tree", s.repoTree)
		r.Get("/api/projects/{id}/repo/blob", s.repoBlob)
		r.Get("/api/projects/{id}/repo/commits", s.repoCommits)
		r.Get("/api/projects/{id}/repo/branches", s.repoBranches)

		// Datasets (write operations require authorization)
		r.Get("/api/datasets", s.listDatasets)
		r.Post("/api/datasets", s.requireAuthorized(s.createDataset))
		r.Get("/api/datasets/{id}", s.getDataset)
		r.Put("/api/datasets/{id}", s.requireAuthorized(s.updateDataset))
		r.Delete("/api/datasets/{id}", s.requireAuthorized(s.deleteDataset))
		r.Post("/api/datasets/{id}/scan", s.requireAuthorized(s.scanDataset))
		r.Get("/api/datasets/{id}/snapshots", s.listSnapshots)
		r.Get("/api/datasets/{id}/history", s.listFileHistory)

		// Dataset file operations (OSS-style)
		r.Get("/api/datasets/{id}/files", s.datasetFileList)
		r.Get("/api/datasets/{id}/files/download", s.datasetFileDownload)
		r.Post("/api/datasets/{id}/files/upload", s.requireAuthorized(s.datasetFileUpload))
		r.Delete("/api/datasets/{id}/files", s.requireAuthorized(s.datasetFileDelete))
		r.Post("/api/datasets/{id}/files/mkdir", s.requireAuthorized(s.datasetFileMkdir))
		r.Post("/api/datasets/{id}/files/move", s.requireAuthorized(s.datasetFileMove))
		r.Post("/api/datasets/{id}/files/copy", s.requireAuthorized(s.datasetFileCopy))

		// Nodes & admin-only operations
		r.Group(func(r chi.Router) {
			r.Use(auth.AdminOnly)
			r.Get("/api/nodes", s.listNodes)
			r.Delete("/api/nodes/{id}", s.deleteNode)
			r.Get("/api/nodes/{id}/metrics", s.getNodeMetrics)
			r.Get("/api/users", s.listUsers)
			r.Put("/api/users/{id}/role", s.setUserRole)
			// Reassign a project to a different owner (admin-only).
			r.Put("/api/projects/{id}/owner", s.changeProjectOwner)
			// System settings (admin-only read/write)
			r.Get("/api/admin/settings", s.handleGetAdminSettings)
			r.Put("/api/admin/settings", s.handleUpdateAdminSettings)
			r.Post("/api/admin/branding/upload", s.handleBrandingUpload)
			// Server-side health checks
			r.Get("/api/admin/health", s.handleGetSystemHealth)
			// ACME / TLS certificate status per expected domain
			r.Get("/api/admin/certs", s.handleGetCertificateStatus)
			// Active tunnels and history
			r.Get("/api/admin/tunnels", s.listActiveTunnels)
			r.Get("/api/admin/tunnels/history", s.listTunnelHistory)
			// Authorization management (admin-only)
			r.Get("/api/admin/authorization/requests", s.handleListAuthorizationRequests)
			r.Put("/api/admin/authorization/requests/{id}/approve", s.handleApproveAuthorizationRequest)
			r.Put("/api/admin/authorization/requests/{id}/reject", s.handleRejectAuthorizationRequest)
			// Invitations: email white-list (used in invite-only access mode)
			r.Get("/api/admin/invitations", s.handleListInvitations)
			r.Post("/api/admin/invitations", s.handleCreateInvitation)
			r.Delete("/api/admin/invitations/{id}", s.handleDeleteInvitation)
			// Single-use invitation links (used in invite-only access mode)
			r.Get("/api/admin/invitation-links", s.handleListInvitationLinks)
			r.Post("/api/admin/invitation-links", s.handleCreateInvitationLink)
			r.Delete("/api/admin/invitation-links/{id}", s.handleDeleteInvitationLink)
		})
	})

	// Agent endpoints – protected by shared secret (X-Agent-Secret header)
	r.Group(func(r chi.Router) {
		r.Use(s.agentSecretMiddleware)
		r.Get("/api/agent/tasks", s.pollTasks)
		r.Post("/api/agent/tasks/{id}/complete", s.completeTask)
		r.Post("/api/agent/register", s.registerNode)
		r.Get("/api/agent/config", s.handleAgentConfig)
		r.Get("/api/agent/mesh/resolve", s.handleAgentMeshResolve)
		r.Post("/api/agent/container-statuses", s.handleContainerStatuses)
		r.Post("/api/agent/container-metrics", s.handleContainerMetrics)
		r.Post("/api/agent/node-metrics", s.handleNodeMetrics)
		r.Post("/api/agent/health-report", s.handleAgentHealthReport)
		r.Post("/api/deployments/{id}/logs", s.appendDeploymentLog)
		// Phase 0 spike: outbound control channel from agent for exec routing.
		r.Get("/api/agent/control", s.handleAgentControl)
	})

	return r
}

// ─── Auth Handlers ───────────────────────────────────────────────────────────

func (s *Server) handleListProviders(w http.ResponseWriter, r *http.Request) {
	jsonOK(w, map[string]any{
		"providers":   s.auth.ListProviders(),
		"phone_login": s.platformPhoneLoginEnabled(r.Context()),
	})
}

// mergeDownstreamProviders merges env-registered providers with the social
// providers admins enabled via /admin/settings. envProviders comes from
// auth.Service.ListProviders() and takes precedence on ID conflicts (so a
// Google enabled both via env var AND via /admin/settings shows up exactly
// once, with env-side ordering preserved). The returned list is append-only
// — existing env-side ordering is kept; DB-enabled providers are appended in
// the canonical SocialProviderMetadata() order.
func mergeDownstreamProviders(envProviders []auth.ProviderInfo, cfg auth.SocialConfigs) []auth.ProviderInfo {
	out := append([]auth.ProviderInfo(nil), envProviders...)
	seen := make(map[string]bool, len(out))
	for _, p := range out {
		seen[p.ID] = true
	}
	enabled := map[string]bool{
		"google":   cfg.Google != nil,
		"discord":  cfg.Discord != nil,
		"apple":    cfg.Apple != nil,
		"facebook": cfg.Facebook != nil,
		"twitter":  cfg.Twitter != nil,
		"entra":    cfg.Entra != nil,
	}
	for _, m := range auth.SocialProviderMetadata() {
		if enabled[m.ID] && !seen[m.ID] {
			out = append(out, m)
			seen[m.ID] = true
		}
	}
	return out
}

// handleListDownstreamProviders returns the union of (env-registered
// providers) and (social providers admins enabled via /admin/settings). This
// is the source of truth for the project Auth tab's SIGN-IN PROVIDERS
// checkboxes — those checkboxes gate which providers downstream end-users
// see on the project subdomain's /_oauth/login page, which is exactly the
// merged set that muvee-authservice loads.
func (s *Server) handleListDownstreamProviders(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.loadSocialConfigsFromSettings(r.Context())
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, mergeDownstreamProviders(s.auth.ListProviders(), cfg))
}

// baseDomainIPCache memoises the DNS resolution of baseDomain so the runtime
// config endpoint doesn't issue a fresh lookup on every page load. 60s is
// long enough to absorb a burst of dashboard visitors without staleness that
// matters — operators updating DNS at the platform level are minutes-scale
// events, not seconds-scale.
// Entries are keyed per base domain: with BASE_DOMAINS each request reports
// the IPs of the base domain it arrived on, and the domains may resolve to
// different addresses (e.g. one behind a CDN or tunnel).
type baseDomainIPCache struct {
	mu      sync.Mutex
	entries map[string]baseDomainIPEntry
}

type baseDomainIPEntry struct {
	at       time.Time
	resolved []string
}

func (c *baseDomainIPCache) get(baseDomain string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[baseDomain]; ok && time.Since(e.at) < 60*time.Second && e.resolved != nil {
		return e.resolved
	}
	ips := resolveBaseDomainIPs(baseDomain)
	if c.entries == nil {
		c.entries = make(map[string]baseDomainIPEntry)
	}
	c.entries[baseDomain] = baseDomainIPEntry{at: time.Now(), resolved: ips}
	return ips
}

func resolveBaseDomainIPs(baseDomain string) []string {
	baseDomain = strings.TrimSpace(baseDomain)
	if baseDomain == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupHost(ctx, baseDomain)
	if err != nil {
		return nil
	}
	sort.Strings(addrs)
	return addrs
}

func (s *Server) handleRuntimeConfig(w http.ResponseWriter, r *http.Request) {
	// base_domain follows the domain the panel was opened on (BASE_DOMAINS),
	// so every project / invitation link the UI builds from it stays on that
	// domain instead of jumping to the canonical BASE_DOMAIN.
	base := s.baseDomainForHost(requestHost(r))
	jsonOK(w, map[string]any{
		"dataset_nfs_base_path": s.datasetNFSBasePath,
		"base_domain":           base,
		"public_ips":            s.baseIPCache.get(base),
		"secrets_enabled":       s.store.SecretsEnabled(),
		"server_version":        s.serverVersion,
		// Project types this platform currently accepts. Always the resolved
		// set (never the raw setting), so a client can render the create form
		// straight from it without knowing that "" means "all". The server
		// re-checks on create — this is only there to keep the UI honest.
		"enabled_project_types": projectTypeNames(s.enabledProjectTypes(r.Context())),
	})
}

func (s *Server) handleProviderLogin(w http.ResponseWriter, r *http.Request) {
	providerName := chi.URLParam(r, "provider")
	state := uuid.New().String()
	authURL, err := s.auth.AuthCodeURL(providerName, state, s.oauthRedirectFor(providerName, r))
	if err != nil {
		http.Error(w, "unknown provider", http.StatusNotFound)
		return
	}
	// Encode provider into the state cookie name so the callback knows which provider to use.
	http.SetCookie(w, &http.Cookie{
		Name: "oauth_state", Value: providerName + ":" + state,
		MaxAge: 300, HttpOnly: true, Path: "/",
		SameSite: http.SameSiteLaxMode, Secure: true,
	})
	// Optional invitation-link token: stash it in a short-lived cookie so the
	// callback can authorize a brand-new user under invite-only mode.
	if t := strings.TrimSpace(r.URL.Query().Get("invite_token")); t != "" {
		http.SetCookie(w, &http.Cookie{
			Name: "muvee_invite_token", Value: t,
			MaxAge: 600, HttpOnly: true, Path: "/",
			SameSite: http.SameSiteLaxMode, Secure: true,
		})
	}
	// Optional post-login redirect target. Constrained to same-origin paths
	// (must start with a single "/") so a crafted URL can't bounce the user
	// to an external domain after login.
	if dest := safePostLoginRedirect(r.URL.Query().Get("redirect")); dest != "" {
		http.SetCookie(w, &http.Cookie{
			Name: "muvee_post_login_redirect", Value: dest,
			MaxAge: 600, HttpOnly: true, Path: "/",
			SameSite: http.SameSiteLaxMode, Secure: true,
		})
	}
	s.storeOAuthPending(state, providerName)
	http.Redirect(w, r, authURL, http.StatusFound)
}

// safePostLoginRedirect returns dest unchanged if it's a same-origin path
// (starts with a single "/" and doesn't smuggle a protocol-relative host via
// "//evil.com"). Anything else returns "" so the caller falls back to the
// default landing page. Backslashes and control characters are refused
// anywhere: browsers read "/\evil.com" as "//evil.com" and strip tab/CR/LF,
// so "/\t/evil.com" would otherwise turn protocol-relative after this check.
func safePostLoginRedirect(dest string) string {
	dest = strings.TrimSpace(dest)
	if dest == "" || !strings.HasPrefix(dest, "/") || strings.HasPrefix(dest, "//") {
		return ""
	}
	for i := 0; i < len(dest); i++ {
		if c := dest[i]; c < 0x20 || c == 0x7f || c == '\\' {
			return ""
		}
	}
	return dest
}

// pendingLoginTTL bounds how long an unfinished OAuth/CLI login state stays
// valid. Without it the in-memory maps grow forever from unauthenticated
// /auth/*/login hits, and a harvested state never expires.
const pendingLoginTTL = 10 * time.Minute

type oauthPendingEntry struct {
	Provider string
	Created  time.Time
}

func pendingExpired(created time.Time) bool { return time.Since(created) > pendingLoginTTL }

// storeOAuthPending records a login state and opportunistically evicts
// expired entries from both pending maps.
func (s *Server) storeOAuthPending(state, provider string) {
	s.oauthPending.Range(func(k, v any) bool {
		if pendingExpired(v.(oauthPendingEntry).Created) {
			s.oauthPending.Delete(k)
		}
		return true
	})
	s.cliPending.Range(func(k, v any) bool {
		if pendingExpired(v.(cliPendingEntry).Created) {
			s.cliPending.Delete(k)
		}
		return true
	})
	s.oauthPending.Store(state, oauthPendingEntry{Provider: provider, Created: time.Now()})
}

// cliPendingEntry carries the state the server needs to complete a CLI login
// after the OAuth provider redirects back to us.
type cliPendingEntry struct {
	Port     int
	Created  time.Time
	Hostname string // machine name of the CLI caller; used to label the issued API token
}

// handleCLILogin initiates the device-flow OAuth for muveectl.
// The CLI passes ?port=PORT, an optional ?provider=NAME, and an optional
// ?hostname=HOSTNAME used to label the issued token.
// Defaults to the first configured provider when provider is omitted.
func (s *Server) handleCLILogin(w http.ResponseWriter, r *http.Request) {
	// port ends up inside an inline <script> on the callback page, so it must
	// be a plain TCP port number — anything else is an XSS vector.
	port, err := strconv.Atoi(r.URL.Query().Get("port"))
	if err != nil || port < 1 || port > 65535 {
		http.Error(w, "port must be a number between 1 and 65535", http.StatusBadRequest)
		return
	}
	providerName := r.URL.Query().Get("provider")
	if providerName == "" {
		providerName = s.auth.DefaultProvider()
	}
	state := uuid.New().String()
	authURL, err := s.auth.AuthCodeURL(providerName, state, s.oauthRedirectFor(providerName, r))
	if err != nil {
		http.Error(w, "unknown provider", http.StatusNotFound)
		return
	}
	hostname := strings.TrimSpace(r.URL.Query().Get("hostname"))
	if len(hostname) > 64 {
		hostname = hostname[:64]
	}
	s.cliPending.Store(state, cliPendingEntry{Port: port, Created: time.Now(), Hostname: hostname})
	http.SetCookie(w, &http.Cookie{
		Name: "oauth_state", Value: providerName + ":" + state,
		MaxAge: 300, HttpOnly: true, Path: "/",
		SameSite: http.SameSiteLaxMode, Secure: true,
	})
	s.storeOAuthPending(state, providerName)
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (s *Server) handleProviderCallback(w http.ResponseWriter, r *http.Request) {
	providerName := chi.URLParam(r, "provider")
	queryState := r.URL.Query().Get("state")

	var state string
	if cookie, err := r.Cookie("oauth_state"); err == nil {
		// Cookie value format: "{provider}:{state}"
		cookieParts := strings.SplitN(cookie.Value, ":", 2)
		if len(cookieParts) == 2 && cookieParts[0] == providerName && cookieParts[1] == queryState {
			state = cookieParts[1]
		}
	}
	// Fallback: verify state against server-side store when cookie is missing (e.g. incognito)
	if state == "" {
		if v, ok := s.oauthPending.Load(queryState); ok && v.(oauthPendingEntry).Provider == providerName && !pendingExpired(v.(oauthPendingEntry).Created) {
			state = queryState
		}
	}
	if state == "" {
		http.Error(w, "invalid state", http.StatusBadRequest)
		return
	}
	s.oauthPending.Delete(state)

	code := r.URL.Query().Get("code")
	if code == "" {
		code = r.URL.Query().Get("authCode") // DingTalk uses authCode instead of code
	}

	// Pull the optional invitation token stashed by handleProviderLogin and
	// always clear the cookie so a stale token from an aborted flow can't
	// leak into a later login.
	inviteToken := ""
	if c, err := r.Cookie("muvee_invite_token"); err == nil {
		inviteToken = c.Value
	}
	http.SetCookie(w, &http.Cookie{
		Name: "muvee_invite_token", Value: "", MaxAge: -1, Path: "/",
	})

	user, jwtToken, err := s.auth.HandleCallback(r.Context(), providerName, code, inviteToken, s.oauthRedirectFor(providerName, r))
	if err != nil {
		// Surface the not-invited case as a 403 with a known error code so the
		// frontend can render a friendly hint instead of a generic 401.
		if errors.Is(err, auth.ErrNotInvited) {
			http.Redirect(w, r, "/login?error=not_invited", http.StatusFound)
			return
		}
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}

	// Check if this was initiated by the CLI device-flow
	if entryVal, ok := s.cliPending.LoadAndDelete(state); ok && !pendingExpired(entryVal.(cliPendingEntry).Created) {
		entry := entryVal.(cliPendingEntry)
		tokenName := "CLI Token"
		if entry.Hostname != "" {
			tokenName = fmt.Sprintf("CLI Token (%s)", entry.Hostname)
		}
		apiToken, err := s.auth.CreateAPIToken(r.Context(), user.ID, nil, tokenName, nil)
		if err != nil {
			http.Error(w, "failed to create token", http.StatusInternalServerError)
			return
		}
		port := entry.Port
		// Show the token on the page for remote/headless use, and also attempt
		// the local redirect via JS so the normal flow still works seamlessly.
		callbackURL := fmt.Sprintf("http://127.0.0.1:%d?token=%s", port, url.QueryEscape(apiToken.Token))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<html><head><meta charset="utf-8"></head>
<body style="font-family:system-ui,monospace;background:#0f0f0f;color:#e0e0e0;padding:2rem;max-width:600px;margin:0 auto">
<h2>✓ Authentication successful</h2>
<p>If the CLI did not log in automatically, copy the token below and paste it into your terminal:</p>
<pre id="token" style="background:#1a1a2e;padding:1rem;border-radius:8px;word-break:break-all;user-select:all;cursor:pointer">%s</pre>
<button onclick="navigator.clipboard.writeText(document.getElementById('token').textContent).then(()=>{this.textContent='Copied!'})" style="padding:0.5rem 1rem;border-radius:4px;border:none;background:#4a9eff;color:#fff;cursor:pointer;font-size:14px">Copy Token</button>
<p style="color:#888;margin-top:2rem;font-size:13px">Attempting automatic callback...</p>
<script>
fetch(%q).catch(function(){});
</script>
</body></html>`, apiToken.Token, callbackURL)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name: "muvee_session", Value: jwtToken,
		MaxAge: 7 * 24 * 3600, HttpOnly: true, Path: "/", SameSite: http.SameSiteLaxMode,
	})
	// Honor the post-login redirect saved by handleProviderLogin so deep
	// links into pages like /request-access survive the OAuth round-trip.
	dest := "/"
	if c, err := r.Cookie("muvee_post_login_redirect"); err == nil {
		if safe := safePostLoginRedirect(c.Value); safe != "" {
			dest = safe
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name: "muvee_post_login_redirect", Value: "", MaxAge: -1, Path: "/",
	})
	http.Redirect(w, r, dest, http.StatusFound)
}

// handleLogout signs the user out of the console and, through
// users.fwd_sessions_revoked_at, out of every project subdomain on every device
// and base domain (BACKLOG-20261117-008): authservice rejects subsite sessions
// issued at or before that instant. The same statement stamps
// users.cli_tokens_revoked_at, voiding every CLI device-flow token the user
// was issued so far (BACKLOG-20261117-009); the CLI gets a 401 telling it to
// run the device flow again. The route sits outside the auth middleware, so
// the user is read from the request's own muvee_session; a missing or invalid
// one just clears the cookie. API tokens (personal / project) are not revoked.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if userID, ok := s.consoleSessionUserID(r); ok {
		if err := s.store.RevokeConsoleLogout(r.Context(), userID); err != nil {
			log.Printf("logout: revoke subsite sessions and CLI tokens for user %s: %v", userID, err)
		}
	}
	http.SetCookie(w, &http.Cookie{Name: "muvee_session", MaxAge: -1, Path: "/"})
	jsonOK(w, map[string]string{"status": "ok"})
}

// handleRevokeCLITokens voids every CLI device-flow token the signed-in user
// has been issued so far, on every subsite, by stamping
// users.cli_tokens_revoked_at (BACKLOG-20261117-009). Unlike logout it keeps
// the console session and the user's subsite browser sessions. Tokens from a
// device flow completed after this call work as usual.
func (s *Server) handleRevokeCLITokens(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromCtx(r.Context())
	if user == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if err := s.store.RevokeCLITokens(r.Context(), user.ID); err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]string{"status": "ok"})
}

// consoleSessionUserID returns the user behind the request's muvee_session
// cookie, if it carries a valid console JWT.
func (s *Server) consoleSessionUserID(r *http.Request) (uuid.UUID, bool) {
	if s.auth == nil {
		return uuid.Nil, false
	}
	c, err := r.Cookie("muvee_session")
	if err != nil || c.Value == "" {
		return uuid.Nil, false
	}
	claims, err := s.auth.ParseJWT(c.Value)
	if err != nil {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(claims.UserID)
	if err != nil {
		return uuid.Nil, false
	}
	return id, true
}

// fwdSessionRevoked reports whether a subsite session issued at issuedAt (unix
// seconds; 0 for a session signed before sessions carried an issued-at time)
// predates the user's last console logout. JWT iat has second precision, so the
// comparison is in whole seconds and a session issued in the same second as the
// logout counts as revoked: failing safe costs at most one extra sign-in for a
// login completed within the same second as the logout.
func fwdSessionRevoked(revokedAt *time.Time, issuedAt int64) bool {
	return revokedAt != nil && issuedAt <= revokedAt.Unix()
}

// parseSessionIAT reads the optional session_iat query parameter authservice
// sends for sessions subject to console-logout revocation.
func parseSessionIAT(r *http.Request) (int64, bool, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("session_iat"))
	if raw == "" {
		return 0, false, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("invalid session_iat")
	}
	return v, true, nil
}

// parseCLIIAT reads the optional cli_iat query parameter: the auth_time of a
// kind=cli device-flow token, compared with users.cli_tokens_revoked_at
// (BACKLOG-20261117-009). Kept apart from session_iat so a CLI token is never
// compared with fwd_sessions_revoked_at, and so a server that predates it
// simply ignores the parameter.
func parseCLIIAT(r *http.Request) (int64, bool, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("cli_iat"))
	if raw == "" {
		return 0, false, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("invalid cli_iat")
	}
	return v, true, nil
}

// parseSessionIDs reads the optional comma-separated sids query parameter: the
// credential's own sid plus, for a subsite session, its sso_sid
// (BACKLOG-20261117-007). At most a handful are meaningful; extra entries are
// dropped so a malformed caller cannot inflate the query.
func parseSessionIDs(r *http.Request) []string {
	raw := strings.TrimSpace(r.URL.Query().Get("sids"))
	if raw == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" && len(p) <= 128 {
			out = append(out, p)
		}
		if len(out) == 4 {
			break
		}
	}
	return out
}

// handleInternalSessionRevoked answers authservice's revocation check for the
// subsite-credential paths that do not run the per-project access check
// (verify without a project, verify-admin, /_oauth/userinfo, request-access,
// renewal, the central SSO session). Independent questions in one query:
//   - a browser / SSO session: the user's console-logout time point
//     (session_iat with email or user_id; BACKLOG-20261117-008);
//   - a CLI device-flow token: the user's CLI-token time point (cli_iat with
//     cli_email or cli_user_id; BACKLOG-20261117-009). The identity has its own
//     parameter names so a server that predates them, which requires
//     session_iat alongside email / user_id, answers the sids question instead
//     of rejecting the request;
//   - whether any of sids is revoked (BACKLOG-20261117-007).
//
// Password / SMS sessions have no user row and send only sids. Internal-key
// gated.
func (s *Server) handleInternalSessionRevoked(w http.ResponseWriter, r *http.Request) {
	expected := internalAPIKey()
	got := r.Header.Get("X-Muvee-Internal-Key")
	if expected == "" || subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	q := r.URL.Query()
	email := strings.TrimSpace(strings.ToLower(q.Get("email")))
	userIDStr := strings.TrimSpace(q.Get("user_id"))
	cliEmail := strings.TrimSpace(strings.ToLower(q.Get("cli_email")))
	cliUserIDStr := strings.TrimSpace(q.Get("cli_user_id"))
	sids := parseSessionIDs(r)
	iat, hasIAT, err := parseSessionIAT(r)
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	cliIAT, hasCLIIAT, err := parseCLIIAT(r)
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	hasUser := email != "" || userIDStr != ""
	hasCLIUser := cliEmail != "" || cliUserIDStr != ""
	if hasUser != hasIAT || hasCLIUser != hasCLIIAT || (hasUser && hasCLIUser) ||
		(!hasUser && !hasCLIUser && len(sids) == 0) {
		jsonErr(w, fmt.Errorf("session_iat with one of email or user_id, or cli_iat with one of cli_email or cli_user_id, and/or sids, are required"), 400)
		return
	}
	if hasCLIUser {
		email, userIDStr = cliEmail, cliUserIDStr
	}
	var userID uuid.UUID
	if email == "" && userIDStr != "" {
		if userID, err = uuid.Parse(userIDStr); err != nil {
			jsonErr(w, fmt.Errorf("invalid user_id"), 400)
			return
		}
	}
	rev, err := s.store.FwdSessionRevocation(r.Context(), email, userID, sids)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	revoked := rev.SIDRevoked ||
		(hasIAT && fwdSessionRevoked(rev.SessionsRevokedAt, iat)) ||
		(hasCLIIAT && fwdSessionRevoked(rev.CLITokensRevokedAt, cliIAT))
	jsonOK(w, map[string]bool{"revoked": revoked})
}

// fwdSessionRevocationTTL is how long a revoked sid stays listed: the longest
// lifetime of any credential that can carry it — the central SSO session's
// 7 days. A revoked credential is never renewed, so nothing outlives it.
const fwdSessionRevocationTTL = 7 * 24 * time.Hour

// handleInternalRevokeSessionIDs records sids revoked by a subsite sign-out
// (the subsite session's sid and its sso_sid; BACKLOG-20261117-007).
// Body: {"sids": ["…", …]}. Internal-key gated.
func (s *Server) handleInternalRevokeSessionIDs(w http.ResponseWriter, r *http.Request) {
	expected := internalAPIKey()
	got := r.Header.Get("X-Muvee-Internal-Key")
	if expected == "" || subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var body struct {
		SIDs []string `json:"sids"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&body); err != nil {
		jsonErr(w, fmt.Errorf("invalid body"), 400)
		return
	}
	if len(body.SIDs) == 0 || len(body.SIDs) > 4 {
		jsonErr(w, fmt.Errorf("sids must hold 1 to 4 ids"), 400)
		return
	}
	for _, sid := range body.SIDs {
		if len(sid) > 128 {
			jsonErr(w, fmt.Errorf("sid too long"), 400)
			return
		}
	}
	if err := s.store.RevokeFwdSessionIDs(r.Context(), body.SIDs, fwdSessionRevocationTTL); err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]bool{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromCtx(r.Context())
	jsonOK(w, user)
}

// validateProfileUpdate enforces the same rules used by handleUpdateMe so the
// validation can be exercised by a pure unit test without spinning up a DB.
// nil arguments mean "leave that field unchanged"; an empty avatar URL is
// allowed as a way to clear the avatar.
func validateProfileUpdate(name *string, avatarURL *string) error {
	if name != nil {
		t := strings.TrimSpace(*name)
		if len(t) < 1 || len(t) > 100 {
			return fmt.Errorf("name must be 1-100 characters")
		}
	}
	if avatarURL != nil {
		t := strings.TrimSpace(*avatarURL)
		if t != "" && !strings.HasPrefix(t, "http://") && !strings.HasPrefix(t, "https://") {
			return fmt.Errorf("avatar_url must start with http:// or https://")
		}
	}
	return nil
}

func (s *Server) handleUpdateMe(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromCtx(r.Context())
	var body struct {
		Name      *string `json:"name"`
		AvatarURL *string `json:"avatar_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, err, 400)
		return
	}
	if err := validateProfileUpdate(body.Name, body.AvatarURL); err != nil {
		jsonErr(w, err, 400)
		return
	}
	if body.Name != nil {
		trimmed := strings.TrimSpace(*body.Name)
		body.Name = &trimmed
	}
	if body.AvatarURL != nil {
		trimmed := strings.TrimSpace(*body.AvatarURL)
		body.AvatarURL = &trimmed
	}
	updated, err := s.store.UpdateUserProfile(r.Context(), user.ID, body.Name, body.AvatarURL)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, updated)
}

// handleSkill serves a Markdown skill document that teaches Claude how to use muveectl.
// The server URL is derived from the BASE_DOMAIN environment variable so the example
// is always correct regardless of proxy headers.
func (s *Server) handleSkill(w http.ResponseWriter, r *http.Request) {
	serverURL := "https://" + s.baseDomain
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	fmt.Fprint(w, strings.ReplaceAll(skill.Muveectl, "YOUR_SERVER_URL", serverURL))
}

// handleInstallScript serves a shell script that installs muveectl with the server URL pre-filled.
func (s *Server) handleInstallScript(w http.ResponseWriter, r *http.Request) {
	serverURL := "https://" + s.baseDomain
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", "inline; filename=install.sh")
	fmt.Fprint(w, strings.ReplaceAll(installScript, "YOUR_SERVER_URL", serverURL))
}

// muveectlAssetPattern matches the subset of asset names that the release
// workflow publishes, so we never redirect unknown names to GitHub.
var muveectlAssetPattern = regexp.MustCompile(`^muveectl_(linux|darwin|windows)_(amd64|arm64)(\.exe)?$`)

const muveectlGitHubBase = "https://github.com/hoveychen/muvee/releases/latest/download/"

// handleMuveectlDownload streams the embedded muveectl binary for the given
// asset name, or 302-redirects to the matching GitHub release asset when the
// hub was built without embedded binaries (local dev).
func (s *Server) handleMuveectlDownload(w http.ResponseWriter, r *http.Request) {
	asset := chi.URLParam(r, "asset")
	if !muveectlAssetPattern.MatchString(asset) {
		http.Error(w, "unknown muveectl asset", http.StatusNotFound)
		return
	}
	rc, err := muveectlbin.Open(asset)
	if err != nil {
		http.Redirect(w, r, muveectlGitHubBase+asset, http.StatusFound)
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+asset+`"`)
	if _, err := io.Copy(w, rc); err != nil {
		log.Printf("muveectl stream %s: %v", asset, err)
	}
}

const installScript = `#!/bin/sh
# muveectl installer — auto-generated by YOUR_SERVER_URL
set -e

SERVER_URL="YOUR_SERVER_URL"
INSTALL_DIR="/usr/local/bin"

OS="$(uname -s)"
ARCH="$(uname -m)"

case "$OS" in
  Darwin)
    case "$ARCH" in
      arm64)   ASSET="muveectl_darwin_arm64" ;;
      x86_64)  ASSET="muveectl_darwin_amd64" ;;
      *) echo "Unsupported architecture: $ARCH" >&2; exit 1 ;;
    esac
    ;;
  Linux)
    case "$ARCH" in
      x86_64)         ASSET="muveectl_linux_amd64" ;;
      aarch64|arm64)  ASSET="muveectl_linux_arm64" ;;
      *) echo "Unsupported architecture: $ARCH" >&2; exit 1 ;;
    esac
    ;;
  *)
    echo "Unsupported OS: $OS" >&2
    echo "For Windows, download muveectl from $SERVER_URL/api/muveectl/muveectl_windows_amd64.exe" >&2
    exit 1
    ;;
esac

# The hub serves embedded binaries from /api/muveectl/ and transparently
# 302-redirects to GitHub releases when it wasn't built with them embedded.
DOWNLOAD_URL="$SERVER_URL/api/muveectl/$ASSET"
TMP_BIN="$(mktemp)"

echo "Downloading muveectl ($ASSET) from $SERVER_URL..."
curl -fsSL "$DOWNLOAD_URL" -o "$TMP_BIN"
chmod +x "$TMP_BIN"

if [ -w "$INSTALL_DIR" ]; then
  mv "$TMP_BIN" "$INSTALL_DIR/muveectl"
else
  sudo mv "$TMP_BIN" "$INSTALL_DIR/muveectl"
fi

echo "muveectl installed to $INSTALL_DIR/muveectl"

muveectl install-claude-skill

echo ""
echo "Run the following to authenticate:"
echo ""
echo "  muveectl login --server $SERVER_URL"
echo ""
`

// ─── API Tokens ──────────────────────────────────────────────────────────────

// safeUserToken is the client-safe representation of a Personal Access Token.
// token_hash is never returned; the raw token value is only surfaced once at
// creation time (see createUserToken).
type safeUserToken struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	LastUsedAt *string `json:"last_used_at"`
	ExpiresAt  *string `json:"expires_at"`
	CreatedAt  string  `json:"created_at"`
}

func toSafeUserToken(t *store.ApiToken) safeUserToken {
	out := safeUserToken{
		ID:        t.ID.String(),
		Name:      t.Name,
		CreatedAt: t.CreatedAt.Format(time.RFC3339),
	}
	if t.LastUsedAt != nil {
		v := t.LastUsedAt.Format(time.RFC3339)
		out.LastUsedAt = &v
	}
	if t.ExpiresAt != nil {
		v := t.ExpiresAt.Format(time.RFC3339)
		out.ExpiresAt = &v
	}
	return out
}

func (s *Server) listUserTokens(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromCtx(r.Context())
	tokens, err := s.store.ListUserAPITokens(r.Context(), user.ID)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	out := make([]safeUserToken, 0, len(tokens))
	for _, t := range tokens {
		out = append(out, toSafeUserToken(t))
	}
	jsonOK(w, out)
}

func (s *Server) createUserToken(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromCtx(r.Context())
	var body struct {
		Name      string `json:"name"`
		ExpiresIn string `json:"expires_in"` // Go duration string, e.g. "720h"; empty = never
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, err, 400)
		return
	}
	if strings.TrimSpace(body.Name) == "" {
		body.Name = "Personal Access Token"
	}
	var expiresAt *time.Time
	if body.ExpiresIn != "" {
		d, err := time.ParseDuration(body.ExpiresIn)
		if err != nil || d <= 0 {
			jsonErr(w, fmt.Errorf("invalid expires_in: want positive Go duration like 720h"), 400)
			return
		}
		t := time.Now().Add(d)
		expiresAt = &t
	}
	token, err := s.auth.CreateAPIToken(r.Context(), user.ID, nil, body.Name, expiresAt)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	resp := map[string]interface{}{
		"id":    token.ID.String(),
		"name":  token.Name,
		"token": token.Token,
	}
	if token.ExpiresAt != nil {
		resp["expires_at"] = token.ExpiresAt.Format(time.RFC3339)
	}
	jsonOK(w, resp)
}

func (s *Server) deleteUserToken(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromCtx(r.Context())
	tokenID, ok := parsePathUUID(w, r, "tokenId")
	if !ok {
		return
	}
	if err := s.store.DeleteUserAPIToken(r.Context(), tokenID, user.ID); err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]string{"status": "ok"})
}

func (s *Server) listProjectTokens(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, projectID, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 404)
		return
	}
	tokens, err := s.store.ListAPITokensForProject(r.Context(), projectID)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	// Mask token_hash before sending to client
	type safeToken struct {
		ID         string  `json:"id"`
		Name       string  `json:"name"`
		LastUsedAt *string `json:"last_used_at"`
		CreatedAt  string  `json:"created_at"`
	}
	out := make([]safeToken, 0, len(tokens))
	for _, t := range tokens {
		st := safeToken{
			ID:        t.ID.String(),
			Name:      t.Name,
			CreatedAt: t.CreatedAt.Format(time.RFC3339),
		}
		if t.LastUsedAt != nil {
			s := t.LastUsedAt.Format(time.RFC3339)
			st.LastUsedAt = &s
		}
		out = append(out, st)
	}
	jsonOK(w, out)
}

func (s *Server) createProjectToken(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromCtx(r.Context())
	projectID, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, projectID, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 404)
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, err, 400)
		return
	}
	if body.Name == "" {
		body.Name = "Git Token"
	}
	token, err := s.auth.CreateAPIToken(r.Context(), user.ID, &projectID, body.Name, nil)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	// Return the raw token value only on creation
	jsonOK(w, map[string]string{
		"id":    token.ID.String(),
		"name":  token.Name,
		"token": token.Token,
	})
}

func (s *Server) deleteProjectToken(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	tokenID, ok := parsePathUUID(w, r, "tokenId")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, projectID, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 404)
		return
	}
	if err := s.store.DeleteAPIToken(r.Context(), tokenID, user.ID); err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]string{"status": "ok"})
}

// ─── Projects ────────────────────────────────────────────────────────────────

// reservedDomainPrefixes are subdomain prefixes occupied by system services.
// User-created projects must not use these names to avoid routing conflicts.
var reservedDomainPrefixes = map[string]bool{
	"registry": true,
	"traefik":  true,
	"muvee":    true,
}

// validDomainPrefix matches RFC-1123 subdomain labels: lowercase alphanumeric
// and hyphens, must start and end with an alphanumeric character.
var validDomainPrefix = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

func validateDomainPrefix(prefix string) error {
	if prefix == "" {
		return fmt.Errorf("domain prefix must not be empty")
	}
	if !validDomainPrefix.MatchString(prefix) {
		return fmt.Errorf("domain prefix %q is invalid: only lowercase letters, digits, and hyphens are allowed, and must start/end with a letter or digit", prefix)
	}
	if reservedDomainPrefixes[prefix] {
		return fmt.Errorf("domain prefix %q is reserved", prefix)
	}
	return nil
}

// validateProject checks required fields and resolves DomainPrefix.
// If DomainPrefix is not set, Name is used as the default; if Name is not a
// valid subdomain label either, an explicit DomainPrefix is required.
// validateFixedPort enforces the both-or-neither rule between FixedHostPort and
// FixedNodeID, the port range, and that fixed bindings only apply to project
// types that actually run a container. The (node, port) uniqueness check lives
// in the handlers — it needs DB access.
func validateFixedPort(p *store.Project) error {
	hasPort := p.FixedHostPort != nil
	hasNode := p.FixedNodeID != nil
	if hasPort != hasNode {
		return fmt.Errorf("fixed_host_port and fixed_node_id must be set together (or both omitted)")
	}
	if !hasPort {
		return nil
	}
	if *p.FixedHostPort < 1024 || *p.FixedHostPort > 65535 {
		return fmt.Errorf("fixed_host_port must be between 1024 and 65535")
	}
	if *p.FixedNodeID == uuid.Nil {
		return fmt.Errorf("fixed_node_id must not be the zero UUID")
	}
	if p.ProjectType == store.ProjectTypeDomainOnly {
		return fmt.Errorf("fixed_host_port is not supported for domain_only projects")
	}
	return nil
}

// fixedPortChanged reports whether either fixed_host_port or fixed_node_id
// differs between the existing project and the merged update payload. Used
// to gate the admin-only check on UpdateProject — non-admin owners can save
// the rest of the project without re-asserting these fields.
func fixedPortChanged(existing, updated *store.Project) bool {
	return !intPtrEq(existing.FixedHostPort, updated.FixedHostPort) ||
		!uuidPtrEq(existing.FixedNodeID, updated.FixedNodeID)
}

func intPtrEq(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func uuidPtrEq(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// checkFixedNodeAndPortFree confirms the chosen deployer node exists and that
// no other project (excluding excludeID) has already pinned the same
// (node, port) pair. Returns (httpStatus, err) on failure; (0, nil) on success.
func (s *Server) checkFixedNodeAndPortFree(ctx context.Context, nodeID uuid.UUID, port int, excludeID uuid.UUID) (int, error) {
	node, err := s.store.GetNode(ctx, nodeID)
	if err != nil {
		return 500, err
	}
	if node == nil {
		return 400, fmt.Errorf("fixed_node_id %s does not match any registered deployer node", nodeID)
	}
	inUse, err := s.store.IsFixedPortInUse(ctx, nodeID, port, excludeID)
	if err != nil {
		return 500, err
	}
	if inUse {
		return 409, fmt.Errorf("port %d on node %s is already pinned by another fixed-port project", port, node.Hostname)
	}
	return 0, nil
}

// tcpRouteChanged reports whether any TCP-route field differs, so an
// unrelated PATCH doesn't get bounced by the admin gate.
func tcpRouteChanged(existing, updated *store.Project) bool {
	sameStr := func(a, b *string) bool {
		if a == nil || b == nil {
			return a == nil && b == nil
		}
		return *a == *b
	}
	sameInt := func(a, b *int) bool {
		if a == nil || b == nil {
			return a == nil && b == nil
		}
		return *a == *b
	}
	return !sameStr(existing.TCPDomainPrefix, updated.TCPDomainPrefix) ||
		!sameInt(existing.TCPHostPort, updated.TCPHostPort) ||
		existing.TCPTLSPassthrough != updated.TCPTLSPassthrough
}

// checkPassthroughHasRoute rejects turning passthrough on for a project with no
// TCP route. It runs before validateTCPRoute, which silently resets the flag on
// a route-less project (that is how clearing a route clears it too).
// wasOn is the stored value: a request that only clears the route still carries
// the old flag and must not be rejected.
func checkPassthroughHasRoute(p *store.Project, wasOn bool) error {
	noPrefix := p.TCPDomainPrefix == nil || strings.TrimSpace(*p.TCPDomainPrefix) == ""
	noPort := p.TCPHostPort == nil || *p.TCPHostPort == 0
	if p.TCPTLSPassthrough && !wasOn && noPrefix && noPort {
		return fmt.Errorf("tcp_tls_passthrough requires a TCP route (tcp_domain_prefix and tcp_host_port)")
	}
	return nil
}

// validateTCPRoute enforces the both-or-neither rule between TCPDomainPrefix
// and TCPHostPort plus the port range and prefix shape. Cross-project
// uniqueness needs DB access and lives in checkTCPPrefixFree.
func validateTCPRoute(p *store.Project) error {
	prefix := ""
	if p.TCPDomainPrefix != nil {
		prefix = strings.TrimSpace(*p.TCPDomainPrefix)
	}
	port := 0
	if p.TCPHostPort != nil {
		port = *p.TCPHostPort
	}
	if prefix == "" && port == 0 {
		// Normalise "half-empty" into "unset" so a cleared field doesn't leave
		// a dangling route behind. Passthrough is a property of the route and
		// goes with it, or the next route would silently inherit it.
		p.TCPDomainPrefix, p.TCPHostPort = nil, nil
		p.TCPTLSPassthrough = false
		return nil
	}
	if prefix == "" || port == 0 {
		return fmt.Errorf("tcp_domain_prefix and tcp_host_port must be set together (a route with only one half would never work)")
	}
	if port < 1 || port > 65535 {
		return fmt.Errorf("tcp_host_port must be between 1 and 65535")
	}
	if err := validateDomainPrefix(prefix); err != nil {
		return fmt.Errorf("tcp_domain_prefix: %w", err)
	}
	if p.DomainPrefix != "" && prefix == p.DomainPrefix {
		// Self-collision. Traefik would prefer the TCP router for this SNI and
		// the project's own HTTPS would stop working — including its sign-in
		// gateway, which is how you would go look at why it broke.
		return fmt.Errorf("tcp_domain_prefix %q must differ from the project's own domain_prefix — a TCP router takes precedence over the HTTP router on the same hostname and would disable this project's HTTPS", prefix)
	}
	p.TCPDomainPrefix, p.TCPHostPort = &prefix, &port
	return nil
}

// checkTCPPrefixFree returns (httpStatus, error); 0 means free.
func (s *Server) checkTCPPrefixFree(ctx context.Context, p *store.Project, excludeID uuid.UUID) (int, error) {
	if p.TCPDomainPrefix == nil || *p.TCPDomainPrefix == "" {
		return 0, nil
	}
	taken, err := s.store.IsTCPDomainPrefixTaken(ctx, *p.TCPDomainPrefix, excludeID)
	if err != nil {
		return 500, err
	}
	if taken {
		return 409, fmt.Errorf("hostname %q is already used by another project (as its subdomain or its TCP route) — routing a TCP router there would take that project's HTTPS away", *p.TCPDomainPrefix)
	}
	return 0, nil
}

// knownProviderIDs returns the set of provider IDs that may appear in a
// project's enabled_providers whitelist. This must match what the project
// Auth tab actually offers — i.e. env-registered providers ∪ social
// providers admins enabled via /admin/settings — otherwise saving a
// selection that includes a DB-enabled provider would be rejected by
// normaliseEnabledProviders. A DB read error here falls back to the
// env-only set so a transient settings outage doesn't lose the ability to
// validate the providers that were definitely registered at boot.
func (s *Server) knownProviderIDs(ctx context.Context) map[string]bool {
	envInfos := s.auth.ListProviders()
	cfg, err := s.loadSocialConfigsFromSettings(ctx)
	if err != nil {
		out := make(map[string]bool, len(envInfos))
		for _, p := range envInfos {
			out[p.ID] = true
		}
		return out
	}
	infos := mergeDownstreamProviders(envInfos, cfg)
	out := make(map[string]bool, len(infos))
	for _, p := range infos {
		out[p.ID] = true
	}
	return out
}

// withExistingProviders returns known extended with every provider ID already
// stored in a project's enabled_providers, for validating updates.
func withExistingProviders(known map[string]bool, existing string) map[string]bool {
	out := make(map[string]bool, len(known))
	for id := range known {
		out[id] = true
	}
	for _, tok := range strings.Split(existing, ",") {
		if id := strings.ToLower(strings.TrimSpace(tok)); id != "" && id != EnabledProvidersNone {
			out[id] = true
		}
	}
	return out
}

// EnabledProvidersNone is the sentinel value for enabled_providers meaning
// "no OAuth providers for this project" — distinct from "" (inherit all). Used
// to make a project password/SMS-only. Honoured by projectEnabledFwdProviders.
const EnabledProvidersNone = "none"

// normaliseEnabledProviders validates and canonicalises a comma-separated
// provider whitelist. Empty input is allowed and returns "" — that means
// "inherit the globally-configured set" (the SDK / login pages fall back to
// every registered provider). The special value "none" disables all OAuth for
// the project. Non-empty input is split, trimmed, lower-cased, deduplicated,
// and sorted; every token must be a key in knownIDs.
func normaliseEnabledProviders(raw string, knownIDs map[string]bool) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	if strings.EqualFold(strings.TrimSpace(raw), EnabledProvidersNone) {
		return EnabledProvidersNone, nil
	}
	seen := make(map[string]bool)
	var names []string
	for _, tok := range strings.Split(raw, ",") {
		name := strings.ToLower(strings.TrimSpace(tok))
		if name == "" {
			continue
		}
		if !knownIDs[name] {
			return "", fmt.Errorf("enabled_providers contains unknown provider %q", name)
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ","), nil
}

// dangerousIconPattern matches icon strings that, if rendered inline as HTML,
// would execute JavaScript in viewers' browsers (same-origin stored XSS).
// Defense in depth — the Portal also renders SVG icons via <img src=data:>,
// which browsers run in a script-disabled context, but this server-side
// check prevents the dangerous payload from ever entering the database.
var dangerousIconPattern = regexp.MustCompile(`(?i)<script\b|<iframe\b|<object\b|<embed\b|<foreignObject\b|\son[a-z]+\s*=|javascript:|<!--`)

func validateIcon(icon string) error {
	if dangerousIconPattern.MatchString(icon) {
		return fmt.Errorf("icon contains disallowed markup (script/iframe/event handler/javascript: URL)")
	}
	return nil
}

// validBypassPath reports whether one auth_bypass_paths line is safe to splice
// into a Traefik rule. Rule strings are backtick-delimited, so a backtick (or
// whitespace/control chars) would let a tenant append arbitrary matchers such
// as "|| Host(`victim`)" and hijack other domains. "*" is only meaningful as a
// trailing PathPrefix marker.
func validBypassPath(p string) bool {
	if !strings.HasPrefix(p, "/") {
		return false
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c <= 0x20 || c == 0x7f || c == '`' || c == '\\' {
			return false
		}
		if c == '*' && i != len(p)-1 {
			return false
		}
	}
	return true
}

func validateBypassPaths(raw string) error {
	for _, line := range strings.Split(raw, "\n") {
		p := strings.TrimSpace(line)
		if p == "" {
			continue
		}
		if !validBypassPath(p) {
			return fmt.Errorf("invalid auth_bypass_paths entry %q: must start with /, contain no spaces, backticks or backslashes, and use * only as a trailing wildcard", p)
		}
	}
	return nil
}

func validateProject(p *store.Project) error {
	if strings.TrimSpace(p.Name) == "" {
		return fmt.Errorf("project name must not be empty")
	}
	if err := validateIcon(p.Icon); err != nil {
		return err
	}
	if err := validateBypassPaths(p.AuthBypassPaths); err != nil {
		return err
	}
	if p.ProjectType == "" {
		p.ProjectType = store.ProjectTypeDeployment
	}
	if p.AccessMode == "" {
		p.AccessMode = store.ProjectAccessModePublic
	}
	if p.AccessMode != store.ProjectAccessModePublic && p.AccessMode != store.ProjectAccessModePrivate {
		return fmt.Errorf("access_mode must be 'public' or 'private'")
	}
	if err := validateFixedPort(p); err != nil {
		return err
	}
	if err := validateTCPRoute(p); err != nil {
		return err
	}
	switch p.ProjectType {
	case store.ProjectTypeDeployment:
		if p.GitSource == "" {
			p.GitSource = store.GitSourceExternal
		}
		if p.GitSource != store.GitSourceExternal && p.GitSource != store.GitSourceHosted {
			return fmt.Errorf("git_source must be 'external' or 'hosted'")
		}
		if strings.TrimSpace(p.DockerfilePath) == "" {
			p.DockerfilePath = "Dockerfile"
		}
		if strings.TrimSpace(p.GitBranch) == "" {
			p.GitBranch = "main"
		}
		if p.DomainPrefix == "" {
			if err := validateDomainPrefix(p.Name); err != nil {
				return fmt.Errorf("domain_prefix is required because project name %q cannot be used as a subdomain: %w", p.Name, err)
			}
			p.DomainPrefix = p.Name
			return nil
		}
		return validateDomainPrefix(p.DomainPrefix)
	case store.ProjectTypeDomainOnly:
		// Git-related fields are forbidden and silently zeroed so that they do
		// not end up stored against a project that will never be built.
		if p.GitURL != "" || p.GitSource == store.GitSourceHosted {
			return fmt.Errorf("domain_only projects must not specify git_url or git_source")
		}
		p.GitURL = ""
		p.GitBranch = ""
		p.GitSource = ""
		p.DockerfilePath = ""
		p.ContainerPort = 0
		p.MemoryLimit = ""
		p.VolumeMountPath = ""
		if p.DomainPrefix == "" {
			return fmt.Errorf("domain_prefix is required for domain_only projects")
		}
		if err := validateDomainPrefix(p.DomainPrefix); err != nil {
			return err
		}
		// The "t-" namespace is reserved for ephemeral tunnel domains.
		if strings.HasPrefix(p.DomainPrefix, "t-") {
			return fmt.Errorf("domain_prefix %q conflicts with the ephemeral tunnel namespace (t-*)", p.DomainPrefix)
		}
		return nil
	case store.ProjectTypeCompose:
		if p.GitSource == "" {
			p.GitSource = store.GitSourceExternal
		}
		if p.GitSource != store.GitSourceExternal && p.GitSource != store.GitSourceHosted {
			return fmt.Errorf("git_source must be 'external' or 'hosted'")
		}
		// External compose still requires a git_url; hosted compose creates a
		// bare repo on the server and the user pushes to it later, so git_url
		// is left empty at creation time.
		if p.GitSource == store.GitSourceExternal && p.GitURL == "" {
			return fmt.Errorf("git_url is required for compose projects")
		}
		if p.GitSource == store.GitSourceHosted {
			p.GitURL = ""
		}
		if strings.TrimSpace(p.GitBranch) == "" {
			p.GitBranch = "main"
		}
		// Build-related fields don't apply: compose images come pre-built.
		p.DockerfilePath = ""
		p.MemoryLimit = ""
		p.VolumeMountPath = ""
		if strings.TrimSpace(p.ComposeFilePath) == "" {
			p.ComposeFilePath = "docker-compose.yml"
		}
		if strings.TrimSpace(p.ExposeService) == "" {
			return fmt.Errorf("expose_service is required for compose projects")
		}
		if p.ExposePort <= 0 || p.ExposePort > 65535 {
			return fmt.Errorf("expose_port must be between 1 and 65535")
		}
		// container_port mirrors expose_port so the rest of the system (router,
		// health checks) can keep treating it as the canonical app port.
		p.ContainerPort = p.ExposePort
		if p.DomainPrefix == "" {
			if err := validateDomainPrefix(p.Name); err != nil {
				return fmt.Errorf("domain_prefix is required because project name %q cannot be used as a subdomain: %w", p.Name, err)
			}
			p.DomainPrefix = p.Name
			return nil
		}
		return validateDomainPrefix(p.DomainPrefix)
	case store.ProjectTypeImage:
		// Image projects bind a pre-built OCI image directly — no git, no
		// dockerfile, no compose file. The deploy path synthesises a tiny
		// inline compose YAML on the fly so it can reuse the compose runtime.
		if strings.TrimSpace(p.ImageRef) == "" {
			return fmt.Errorf("image_ref is required for image projects")
		}
		if p.ContainerPort <= 0 || p.ContainerPort > 65535 {
			return fmt.Errorf("container_port must be between 1 and 65535")
		}
		// Git/build/compose fields don't apply.
		p.GitURL = ""
		p.GitBranch = ""
		p.GitSource = ""
		p.DockerfilePath = ""
		p.ComposeFilePath = ""
		p.ExposeService = ""
		p.ExposePort = 0
		if p.DomainPrefix == "" {
			if err := validateDomainPrefix(p.Name); err != nil {
				return fmt.Errorf("domain_prefix is required because project name %q cannot be used as a subdomain: %w", p.Name, err)
			}
			p.DomainPrefix = p.Name
			return nil
		}
		return validateDomainPrefix(p.DomainPrefix)
	case store.ProjectTypeBuild:
		// Build projects only run the builder; they don't launch a container,
		// don't allocate a host port, and don't register a Traefik route. The
		// resulting image tag is exposed via `last_image_tag` for downstream
		// compose / image projects to consume.
		if p.GitSource == "" {
			p.GitSource = store.GitSourceExternal
		}
		if p.GitSource != store.GitSourceExternal && p.GitSource != store.GitSourceHosted {
			return fmt.Errorf("git_source must be 'external' or 'hosted'")
		}
		if p.GitSource == store.GitSourceExternal && p.GitURL == "" {
			return fmt.Errorf("git_url is required for build projects")
		}
		if p.GitSource == store.GitSourceHosted {
			p.GitURL = ""
		}
		if strings.TrimSpace(p.GitBranch) == "" {
			p.GitBranch = "main"
		}
		if strings.TrimSpace(p.DockerfilePath) == "" {
			p.DockerfilePath = "Dockerfile"
		}
		// Reject fields that don't apply to build-only projects so a caller
		// can't accidentally pin behaviour they won't get.
		if p.ContainerPort != 0 {
			return fmt.Errorf("container_port is not allowed for build projects (they do not serve traffic)")
		}
		if p.ExposePort != 0 || p.ExposeService != "" {
			return fmt.Errorf("expose_port / expose_service are not allowed for build projects")
		}
		if p.AuthRequired {
			return fmt.Errorf("auth_required is not allowed for build projects")
		}
		if p.AuthAllowedDomains != "" || p.AuthBypassPaths != "" {
			return fmt.Errorf("auth_* fields are not allowed for build projects")
		}
		if p.ImageRef != "" {
			return fmt.Errorf("image_ref is not allowed for build projects")
		}
		if p.ComposeFilePath != "" {
			return fmt.Errorf("compose_file_path is not allowed for build projects")
		}
		if p.MemoryLimit != "" {
			return fmt.Errorf("memory_limit is not allowed for build projects (no container is started)")
		}
		if p.VolumeMountPath != "" {
			return fmt.Errorf("volume_mount_path is not allowed for build projects")
		}
		if p.FixedHostPort != nil || p.FixedNodeID != nil {
			return fmt.Errorf("fixed_host_port / fixed_node_id are not allowed for build projects")
		}
		// access_mode is irrelevant (nothing is routed) but we accept the
		// default 'public' for schema consistency; reject anything else so
		// admins don't think 'private' would gate access to /api/projects/<id>.
		if p.AccessMode != store.ProjectAccessModePublic {
			return fmt.Errorf("access_mode must be 'public' for build projects (no route is registered)")
		}
		if p.DomainPrefix == "" {
			if err := validateDomainPrefix(p.Name); err != nil {
				return fmt.Errorf("domain_prefix is required because project name %q cannot be used as a subdomain: %w", p.Name, err)
			}
			p.DomainPrefix = p.Name
			return nil
		}
		return validateDomainPrefix(p.DomainPrefix)
	default:
		return fmt.Errorf("project_type must be 'deployment', 'domain_only', 'compose', 'image', or 'build'")
	}
}

// handlePublicProjects returns all currently running projects with owner info.
// This endpoint requires no authentication and is used by the community homepage.
// Each project URL is built on the base domain the request arrived on (see
// baseDomainForHost), so a portal opened on an alias base domain links to
// that domain's project subdomains.
func (s *Server) handlePublicProjects(w http.ResponseWriter, r *http.Request) {
	base := s.baseDomainForHost(requestHost(r))
	projects, err := s.store.ListPublicRunningProjects(r.Context())
	if err != nil {
		jsonErr(w, err, 500)
		return
	}

	// Also include domain_only projects that have an active tunnel connection.
	activeDomains := make(map[string]struct{})
	for _, t := range s.tunnels.activeTunnels() {
		activeDomains[t.Domain] = struct{}{}
	}
	if len(activeDomains) > 0 {
		domainOnly, err := s.store.ListPublicDomainOnlyProjects(r.Context())
		if err != nil {
			jsonErr(w, err, 500)
			return
		}
		for _, p := range domainOnly {
			if _, ok := activeDomains[p.DomainPrefix]; ok {
				projects = append(projects, p)
			}
		}
	}

	type publicProjectOut struct {
		ID             string `json:"id"`
		Name           string `json:"name"`
		DomainPrefix   string `json:"domain_prefix"`
		Description    string `json:"description"`
		Icon           string `json:"icon"`
		Tags           string `json:"tags"`
		URL            string `json:"url"`
		AuthRequired   bool   `json:"auth_required"`
		AccessMode     string `json:"access_mode"`
		OwnerName      string `json:"owner_name"`
		OwnerAvatarURL string `json:"owner_avatar_url"`
		UpdatedAt      int64  `json:"updated_at"`
	}
	out := make([]publicProjectOut, 0, len(projects))
	for _, p := range projects {
		out = append(out, publicProjectOut{
			ID:             p.ID.String(),
			Name:           p.Name,
			DomainPrefix:   p.DomainPrefix,
			Description:    p.Description,
			Icon:           p.Icon,
			Tags:           p.Tags,
			URL:            fmt.Sprintf("https://%s.%s", p.DomainPrefix, base),
			AuthRequired:   p.AuthRequired,
			AccessMode:     p.AccessMode,
			OwnerName:      p.OwnerName,
			OwnerAvatarURL: p.OwnerAvatarURL,
			UpdatedAt:      p.UpdatedAt.Unix(),
		})
	}
	jsonOK(w, out)
}

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromCtx(r.Context())
	projects, err := s.store.ListProjectsForUser(r.Context(), user.ID, user.Role == store.UserRoleAdmin)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	for _, p := range projects {
		if p.GitSource == store.GitSourceHosted {
			p.GitPushURL = s.hostedGitPushURL(p.ID)
		}
	}
	jsonOK(w, projects)
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromCtx(r.Context())
	// allow_project_access defaults to ON (migration 056); a body that omits
	// it must not silently opt the new project out of the mesh. account_badge
	// is ON for new projects too (existing ones stay off, migration 061).
	p := store.Project{AllowProjectAccess: true, AccountBadge: true}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		jsonErr(w, err, 400)
		return
	}
	if err := checkPassthroughHasRoute(&p, false); err != nil {
		jsonErr(w, err, 400)
		return
	}
	if err := validateProject(&p); err != nil {
		jsonErr(w, err, 400)
		return
	}
	// Platform-wide project-type whitelist. Checked only on create: the type
	// is immutable afterwards (see updateProject), so an existing project of a
	// since-disabled type keeps deploying as before — narrowing the list stops
	// new load from arriving, it does not break what is already running.
	if err := s.checkProjectTypeEnabled(r.Context(), p.ProjectType); err != nil {
		jsonErr(w, err, 403)
		return
	}
	if normalised, err := normaliseEnabledProviders(p.EnabledProviders, s.knownProviderIDs(r.Context())); err != nil {
		jsonErr(w, err, 400)
		return
	} else {
		p.EnabledProviders = normalised
	}
	if existing, err := s.store.GetProjectByDomainPrefix(r.Context(), p.DomainPrefix); err != nil {
		jsonErr(w, err, 500)
		return
	} else if existing != nil {
		jsonErr(w, fmt.Errorf("domain prefix %q is already in use by another project", p.DomainPrefix), 409)
		return
	}
	// The prefix must also not be claimed as a `<prefix>.<base>` alias on another
	// project — that would produce two Traefik routers for the same host.
	if s.baseDomain != "" {
		aliasHost := p.DomainPrefix + "." + strings.ToLower(s.baseDomain)
		if owner, err := s.store.GetProjectByAliasHost(r.Context(), aliasHost); err != nil {
			jsonErr(w, err, 500)
			return
		} else if owner != nil {
			jsonErr(w, fmt.Errorf("domain prefix %q is already claimed as an alias by another project", p.DomainPrefix), 409)
			return
		}
	}
	if existing, err := s.store.GetProjectByOwnerAndName(r.Context(), user.ID, p.Name); err != nil {
		jsonErr(w, err, 500)
		return
	} else if existing != nil {
		jsonErr(w, fmt.Errorf("project name %q is already taken", p.Name), 409)
		return
	}
	if p.FixedHostPort != nil {
		if user.Role != store.UserRoleAdmin {
			jsonErr(w, fmt.Errorf("only admins can set fixed_host_port / fixed_node_id"), 403)
			return
		}
		if status, err := s.checkFixedNodeAndPortFree(r.Context(), *p.FixedNodeID, *p.FixedHostPort, uuid.Nil); err != nil {
			jsonErr(w, err, status)
			return
		}
	}
	// A TCP route publishes a raw port and can shadow another project's HTTPS,
	// so it carries the same admin gate as fixed ports.
	if p.TCPDomainPrefix != nil {
		if user.Role != store.UserRoleAdmin {
			jsonErr(w, fmt.Errorf("only admins can set tcp_domain_prefix / tcp_host_port / tcp_tls_passthrough"), 403)
			return
		}
		if status, err := s.checkTCPPrefixFree(r.Context(), &p, uuid.Nil); err != nil {
			jsonErr(w, err, status)
			return
		}
	}

	// For hosted repos: initialize a bare git repo and set the sentinel git_url.
	if (p.ProjectType == store.ProjectTypeDeployment || p.ProjectType == store.ProjectTypeCompose || p.ProjectType == store.ProjectTypeBuild) && p.GitSource == store.GitSourceHosted {
		if s.gitRepoBasePath == "" {
			jsonErr(w, fmt.Errorf("hosted git repositories are not enabled on this server (GIT_REPO_BASE_PATH not set)"), 400)
			return
		}
	}

	p.OwnerID = user.ID
	created, err := s.store.CreateProject(r.Context(), &p)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}

	if (created.ProjectType == store.ProjectTypeDeployment || created.ProjectType == store.ProjectTypeCompose || created.ProjectType == store.ProjectTypeBuild) && created.GitSource == store.GitSourceHosted {
		repoPath := gitrepo.RepoPath(s.gitRepoBasePath, created.ID)
		if err := gitrepo.InitBareRepo(repoPath); err != nil {
			// Clean up the project if repo init fails.
			_ = s.store.DeleteProject(r.Context(), created.ID)
			jsonErr(w, fmt.Errorf("failed to initialize git repository: %w", err), 500)
			return
		}
		created.GitURL = "hosted://" + created.ID.String()
		_ = s.store.UpdateProject(r.Context(), created)
		created.GitPushURL = s.hostedGitPushURL(created.ID)
	}

	if created.ProjectType == store.ProjectTypeDomainOnly {
		s.refreshDomainOnlyCache(r.Context())
	}

	jsonOK(w, created)
}

// getProjectInfo returns the minimal projection of a project to any
// authenticated user. Used by the platform-domain /request-access deep-link
// page (which gets here even when the caller is not yet a member, so it can
// show the project name and submit a request). git_url, secrets, env, and
// other internals are deliberately excluded.
func (s *Server) getProjectInfo(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if p == nil {
		jsonErr(w, nil, http.StatusNotFound)
		return
	}
	jsonOK(w, projectMinimalInfo(p))
}

func (s *Server) getProject(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 404)
		return
	}
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil || p == nil {
		jsonErr(w, err, 404)
		return
	}
	if p.GitSource == store.GitSourceHosted {
		p.GitPushURL = s.hostedGitPushURL(p.ID)
	}
	jsonOK(w, p)
}

// mergeProjectUpdate decodes a JSON request body into a copy of the existing
// project. Fields present in the JSON overwrite the existing values; fields
// absent from the JSON retain their database values. This prevents partial
// payloads (e.g. saving from a single tab) from zeroing out unrelated fields.
func mergeProjectUpdate(existing *store.Project, body io.Reader) (*store.Project, error) {
	p := *existing
	// `p := *existing` 是浅拷贝：指针字段与 existing 指向同一个对象。而
	// encoding/json 对**非 nil 指针字段**是「写穿」的——它不新分配，直接把新值
	// 写进原对象。于是 existing 会被一起改掉，随后每一个
	// `xxxChanged(existing, p)` 都变成自己跟自己比，永远报「没变」。
	//
	// 后果不是脏数据，是**闸门整个失灵**：admin 闸、TCP 域名撞名检查、固定端口
	// 占用检查全被跳过。2026-09-01 在线上实测到过：把一个项目的 tcp 域名改成
	// 另一个项目的 domain_prefix，PUT 返回 200 且真的存进去了，而同样的值走
	// create 路径会被正确地 409 拒掉。
	detachPointerFields(&p)
	if err := json.NewDecoder(body).Decode(&p); err != nil {
		return nil, err
	}
	return &p, nil
}

// detachPointerFields 让每个非 nil 指针字段指向自己的副本，断开与来源结构体的
// 共享。用反射而不是逐个字段手写，是因为这个 bug 的失败方式是**静默的**——
// 漏掉一个字段不会报错，只会让那个字段的校验闸悄悄不生效；而 Project 上的指针
// 字段还会继续增加。
func detachPointerFields(p *store.Project) {
	v := reflect.ValueOf(p).Elem()
	for i := 0; i < v.NumField(); i++ {
		f := v.Field(i)
		if f.Kind() != reflect.Ptr || f.IsNil() || !f.CanSet() {
			continue
		}
		dup := reflect.New(f.Type().Elem())
		dup.Elem().Set(f.Elem())
		f.Set(dup)
	}
}

func (s *Server) updateProject(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 403)
		return
	}
	existing, err := s.store.GetProject(r.Context(), id)
	if err != nil || existing == nil {
		jsonErr(w, err, 404)
		return
	}
	p, err := mergeProjectUpdate(existing, r.Body)
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	// project_type is immutable after creation — the client cannot switch a
	// deployment project into a domain_only one (or vice versa).
	if p.ProjectType != "" && p.ProjectType != existing.ProjectType {
		jsonErr(w, fmt.Errorf("project_type cannot be changed after creation"), 400)
		return
	}
	p.ProjectType = existing.ProjectType
	// last_tracked_commit_sha, last_tracked_image_digests, and last_image_tag
	// are server-managed — never accept them from the client. Forcing a
	// redeploy must go through POST /api/projects/:id/deploy.
	p.LastTrackedCommitSHA = existing.LastTrackedCommitSHA
	p.LastTrackedImageDigests = existing.LastTrackedImageDigests
	p.LastImageTag = existing.LastImageTag
	// Auto-deploy can only be enabled for project types that actually deploy.
	if p.AutoDeployEnabled && existing.ProjectType == store.ProjectTypeDomainOnly {
		jsonErr(w, fmt.Errorf("auto_deploy_enabled is not supported for domain_only projects"), 400)
		return
	}
	if err := checkPassthroughHasRoute(p, existing.TCPTLSPassthrough); err != nil {
		jsonErr(w, err, 400)
		return
	}
	if err := validateProject(p); err != nil {
		jsonErr(w, err, 400)
		return
	}
	// Providers already stored on the project stay accepted even if an admin
	// has since disabled them platform-wide: otherwise every later save —
	// including edits that never touch enabled_providers — is rejected with
	// "unknown provider". Only newly added values must be currently known.
	// Stale values are kept as-is (not pruned): knownProviderIDs degrades to
	// the env-only set on a settings read error, so pruning could silently
	// drop a DB-enabled provider.
	if normalised, err := normaliseEnabledProviders(p.EnabledProviders, withExistingProviders(s.knownProviderIDs(r.Context()), existing.EnabledProviders)); err != nil {
		jsonErr(w, err, 400)
		return
	} else {
		p.EnabledProviders = normalised
	}
	if byPrefix, err := s.store.GetProjectByDomainPrefix(r.Context(), p.DomainPrefix); err != nil {
		jsonErr(w, err, 500)
		return
	} else if byPrefix != nil && byPrefix.ID != id {
		jsonErr(w, fmt.Errorf("domain prefix %q is already in use by another project", p.DomainPrefix), 409)
		return
	}
	// The prefix must also not be claimed as a `<prefix>.<base>` alias on another
	// project — that would produce two Traefik routers for the same host.
	if s.baseDomain != "" {
		aliasHost := p.DomainPrefix + "." + strings.ToLower(s.baseDomain)
		if owner, err := s.store.GetProjectByAliasHost(r.Context(), aliasHost); err != nil {
			jsonErr(w, err, 500)
			return
		} else if owner != nil && owner.ID != id {
			jsonErr(w, fmt.Errorf("domain prefix %q is already claimed as an alias by another project", p.DomainPrefix), 409)
			return
		}
	}
	if p.Name != existing.Name {
		if byName, err := s.store.GetProjectByOwnerAndName(r.Context(), existing.OwnerID, p.Name); err != nil {
			jsonErr(w, err, 500)
			return
		} else if byName != nil && byName.ID != id {
			jsonErr(w, fmt.Errorf("project name %q is already taken", p.Name), 409)
			return
		}
	}
	if fixedPortChanged(existing, p) {
		if user.Role != store.UserRoleAdmin {
			jsonErr(w, fmt.Errorf("only admins can change fixed_host_port / fixed_node_id"), 403)
			return
		}
		if p.FixedHostPort != nil {
			if status, err := s.checkFixedNodeAndPortFree(r.Context(), *p.FixedNodeID, *p.FixedHostPort, id); err != nil {
				jsonErr(w, err, status)
				return
			}
		}
	}
	if tcpRouteChanged(existing, p) {
		if user.Role != store.UserRoleAdmin {
			jsonErr(w, fmt.Errorf("only admins can change tcp_domain_prefix / tcp_host_port / tcp_tls_passthrough"), 403)
			return
		}
		if status, err := s.checkTCPPrefixFree(r.Context(), p, id); err != nil {
			jsonErr(w, err, status)
			return
		}
	}
	p.ID = id
	p.OwnerID = existing.OwnerID
	if err := s.store.UpdateProject(r.Context(), p); err != nil {
		jsonErr(w, err, 500)
		return
	}
	if p.ProjectType == store.ProjectTypeDomainOnly {
		s.refreshDomainOnlyCache(r.Context())
	}
	jsonOK(w, p)
}

// changeProjectOwner reassigns a project to a different owner.
// Admin-only (enforced by the route group's AdminOnly middleware).
func (s *Server) changeProjectOwner(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	var body struct {
		OwnerID uuid.UUID `json:"owner_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, err, 400)
		return
	}
	if body.OwnerID == uuid.Nil {
		jsonErr(w, fmt.Errorf("owner_id is required"), 400)
		return
	}
	existing, err := s.store.GetProject(r.Context(), id)
	if err != nil || existing == nil {
		jsonErr(w, err, 404)
		return
	}
	if existing.OwnerID == body.OwnerID {
		jsonOK(w, existing)
		return
	}
	newOwner, err := s.store.GetUserByID(r.Context(), body.OwnerID)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	if newOwner == nil {
		jsonErr(w, fmt.Errorf("user not found"), 404)
		return
	}
	// Project name must be unique per owner (projects_owner_name_key).
	if byName, err := s.store.GetProjectByOwnerAndName(r.Context(), body.OwnerID, existing.Name); err != nil {
		jsonErr(w, err, 500)
		return
	} else if byName != nil && byName.ID != id {
		jsonErr(w, fmt.Errorf("target user already has a project named %q", existing.Name), 409)
		return
	}
	if err := s.store.UpdateProjectOwner(r.Context(), id, body.OwnerID); err != nil {
		jsonErr(w, err, 500)
		return
	}
	updated, err := s.store.GetProject(r.Context(), id)
	if err != nil || updated == nil {
		jsonErr(w, err, 500)
		return
	}
	if updated.GitSource == store.GitSourceHosted {
		updated.GitPushURL = s.hostedGitPushURL(updated.ID)
	}
	jsonOK(w, updated)
}

// listProjectAccessUsers returns the explicit allow-list for a private project's
// downstream service. Available to anyone who can already see the project (admin
// or project_members row) so members can see who else is allowed in.
func (s *Server) listProjectAccessUsers(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 404)
		return
	}
	users, err := s.store.ListProjectAccessUsers(r.Context(), id)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, users)
}

// addProjectAccessUser grants a user access to a project's downstream service
// by email lookup. Restricted to project owner or system admin. Body: {email}.
func (s *Server) addProjectAccessUser(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	proj, err := s.store.GetProject(r.Context(), id)
	if err != nil || proj == nil {
		jsonErr(w, err, 404)
		return
	}
	if user.Role != store.UserRoleAdmin && proj.OwnerID != user.ID {
		jsonErr(w, fmt.Errorf("only the project owner or a system admin can manage access users"), 403)
		return
	}
	var body struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, err, 400)
		return
	}
	body.Email = strings.TrimSpace(strings.ToLower(body.Email))
	if body.Email == "" {
		jsonErr(w, fmt.Errorf("email is required"), 400)
		return
	}
	target, err := s.store.GetUserByEmail(r.Context(), body.Email)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	if target == nil {
		jsonErr(w, fmt.Errorf("no muvee user with email %q (they need to sign in once before being added)", body.Email), 404)
		return
	}
	if target.ID == proj.OwnerID {
		jsonErr(w, fmt.Errorf("project owner already has access — no need to add"), 400)
		return
	}
	if err := s.store.AddProjectAccessUser(r.Context(), id, target.ID, &user.ID); err != nil {
		jsonErr(w, err, 500)
		return
	}
	users, err := s.store.ListProjectAccessUsers(r.Context(), id)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, users)
}

// removeProjectAccessUser revokes a user's access to a project's downstream
// service. Restricted to project owner or system admin.
func (s *Server) removeProjectAccessUser(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	userID, ok := parsePathUUID(w, r, "userId")
	if !ok {
		return
	}
	caller := auth.UserFromCtx(r.Context())
	proj, err := s.store.GetProject(r.Context(), id)
	if err != nil || proj == nil {
		jsonErr(w, err, 404)
		return
	}
	if caller.Role != store.UserRoleAdmin && proj.OwnerID != caller.ID {
		jsonErr(w, fmt.Errorf("only the project owner or a system admin can manage access users"), 403)
		return
	}
	if err := s.store.RemoveProjectAccessUser(r.Context(), id, userID); err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]string{"status": "ok"})
}

// listProjectVisits returns recent unique visitors of a project's downstream
// service, with allow-list membership noted per row. Visible to anyone who
// can already see the project (owner, project_member, or platform admin).
func (s *Server) listProjectVisits(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 404)
		return
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	visits, err := s.store.ListProjectVisits(r.Context(), id, limit)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, visits)
}

// listProjectAccessRequests returns the access-request inbox for one project.
// Restricted to project owner / platform admin (the people who can decide).
// Optional ?status=pending|approved|denied filters; default is pending.
func (s *Server) listProjectAccessRequests(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	caller := auth.UserFromCtx(r.Context())
	proj, err := s.store.GetProject(r.Context(), id)
	if err != nil || proj == nil {
		jsonErr(w, err, 404)
		return
	}
	if caller.Role != store.UserRoleAdmin && proj.OwnerID != caller.ID {
		jsonErr(w, fmt.Errorf("only the project owner or a system admin can view access requests"), 403)
		return
	}
	statusFilter := store.ProjectAccessRequestStatus(strings.TrimSpace(r.URL.Query().Get("status")))
	if statusFilter == "" {
		statusFilter = store.ProjectAccessRequestPending
	}
	if statusFilter != store.ProjectAccessRequestPending &&
		statusFilter != store.ProjectAccessRequestApproved &&
		statusFilter != store.ProjectAccessRequestDenied &&
		statusFilter != "all" {
		jsonErr(w, fmt.Errorf("invalid status filter: %q", statusFilter), 400)
		return
	}
	if statusFilter == "all" {
		statusFilter = ""
	}
	reqs, err := s.store.ListAccessRequests(r.Context(), id, statusFilter)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, reqs)
}

// createAccessRequest is called by an authenticated user to request access to
// a project's downstream service. The /request-access page POSTs here. The
// caller must already be in the users table (i.e. have signed in once).
// Body: {reason?}.
func (s *Server) createAccessRequest(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	caller := auth.UserFromCtx(r.Context())
	if caller == nil {
		jsonErr(w, fmt.Errorf("authentication required"), 401)
		return
	}
	proj, err := s.store.GetProject(r.Context(), id)
	if err != nil || proj == nil {
		jsonErr(w, err, 404)
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if r.ContentLength > 0 {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			jsonErr(w, err, 400)
			return
		}
	}
	body.Reason = strings.TrimSpace(body.Reason)
	if len(body.Reason) > 1000 {
		body.Reason = body.Reason[:1000]
	}
	req, err := s.store.CreateAccessRequest(r.Context(), id, caller.ID, body.Reason)
	if err != nil {
		if errors.Is(err, store.ErrAccessRequestAlreadyApproved) {
			jsonErr(w, err, 400)
			return
		}
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, req)
}

// listPendingAccessRequestsForOwner returns pending requests across all
// projects owned by the calling user. Used by the topbar badge / owner
// dashboard. Anyone authenticated may call this; it just scopes to their
// own projects (so non-owners get an empty list).
func (s *Server) listPendingAccessRequestsForOwner(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromCtx(r.Context())
	if user == nil {
		jsonErr(w, fmt.Errorf("authentication required"), 401)
		return
	}
	reqs, err := s.store.ListPendingRequestsForOwner(r.Context(), user.ID)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, reqs)
}

func (s *Server) approveAccessRequest(w http.ResponseWriter, r *http.Request) {
	s.decideAccessRequest(w, r, store.ProjectAccessRequestApproved)
}

func (s *Server) denyAccessRequest(w http.ResponseWriter, r *http.Request) {
	s.decideAccessRequest(w, r, store.ProjectAccessRequestDenied)
}

// decideAccessRequest is the shared body of approve/deny. It looks up the
// request, confirms the caller is the project owner (or a platform admin),
// then transitions the row's status — approval also INSERTs into
// project_access_users so the grant goes live immediately.
func (s *Server) decideAccessRequest(w http.ResponseWriter, r *http.Request, decision store.ProjectAccessRequestStatus) {
	requestID, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	caller := auth.UserFromCtx(r.Context())
	existing, err := s.store.GetAccessRequest(r.Context(), requestID)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	if existing == nil {
		jsonErr(w, nil, 404)
		return
	}
	proj, err := s.store.GetProject(r.Context(), existing.ProjectID)
	if err != nil || proj == nil {
		jsonErr(w, err, 404)
		return
	}
	if caller.Role != store.UserRoleAdmin && proj.OwnerID != caller.ID {
		jsonErr(w, fmt.Errorf("only the project owner or a system admin can decide this request"), 403)
		return
	}
	updated, err := s.store.DecideAccessRequest(r.Context(), requestID, decision, caller.ID)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	if updated == nil {
		jsonErr(w, nil, 404)
		return
	}
	jsonOK(w, updated)
}

const (
	// How long deleteProject waits for the compose-cleanup task to finish
	// tearing down the old stack before it gives up and deletes the project row
	// anyway. Sized well above the agent's ~5s poll interval plus a `docker
	// compose down`.
	projectDeleteCleanupTimeout = 30 * time.Second
	// How often deleteProject polls the cleanup task's status while waiting.
	projectDeleteCleanupPoll = 1 * time.Second
)

// waitForTaskTerminal polls fetch for taskID until it reaches a terminal state
// (completed or failed), the timeout elapses, or ctx is cancelled. It returns
// true only if it actually observed a terminal state. fetch is injected (rather
// than calling s.store.GetTask directly) so the poll/timeout logic is
// unit-testable without a database.
func waitForTaskTerminal(ctx context.Context, taskID uuid.UUID, timeout, interval time.Duration, fetch func(context.Context, uuid.UUID) (*store.Task, error)) bool {
	deadline := time.Now().Add(timeout)
	for {
		if t, err := fetch(ctx, taskID); err == nil && t != nil {
			if t.Status == store.TaskStatusCompleted || t.Status == store.TaskStatusFailed {
				return true
			}
		}
		if !time.Now().Before(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(interval):
		}
	}
}

// deleteCleanupPlan describes how deleteProject should tear down a project's
// running container(s) before the DB row (and its ON DELETE CASCADE task rows)
// disappear. mode is "compose" for compose/image stacks torn down with
// `docker compose down`, or "single" for a lone `docker run` container removed
// with `docker rm -f muvee-<prefix>`.
type deleteCleanupPlan struct {
	mode     string
	nodeID   uuid.UUID
	deployID uuid.UUID
}

// planDeleteCleanup decides whether and how to dispatch a container-cleanup task
// when a project is deleted. It returns ok=false when there is nothing to clean
// up (never deployed, no locatable node, or a domain-only reservation).
//
// The historical gap this closes: only compose/image projects were cleaned up,
// so deleting a `deployment`-type project left its `muvee-<prefix>` container
// running under `--restart unless-stopped`, squatting its host port forever. A
// project later recreated on the same domain_prefix could then never route to
// its own new container. deployment projects do not set PinnedNodeID, so their
// node is located from the most recent deployment that recorded one.
func planDeleteCleanup(proj *store.Project, deployments []*store.Deployment) (deleteCleanupPlan, bool) {
	if proj == nil {
		return deleteCleanupPlan{}, false
	}
	switch proj.ProjectType {
	case store.ProjectTypeCompose, store.ProjectTypeImage:
		if proj.PinnedNodeID != nil && len(deployments) > 0 {
			return deleteCleanupPlan{mode: "compose", nodeID: *proj.PinnedNodeID, deployID: deployments[0].ID}, true
		}
	case store.ProjectTypeDeployment:
		// deployments is newest-first (ListDeployments ORDER BY created_at DESC);
		// the live `muvee-<prefix>` container is on the newest deployment that
		// recorded a node.
		for _, d := range deployments {
			if d.NodeID != nil {
				return deleteCleanupPlan{mode: "single", nodeID: *d.NodeID, deployID: d.ID}, true
			}
		}
	}
	return deleteCleanupPlan{}, false
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 403)
		return
	}
	proj, _ := s.store.GetProject(r.Context(), id)
	// Tear down the project's container(s) BEFORE deleting the project row, and
	// wait for the teardown to finish. This ordering is load-bearing:
	//   1. tasks.deployment_id is ON DELETE CASCADE onto deployments, which are
	//      ON DELETE CASCADE onto projects. Deleting the project first would
	//      cascade-delete the cleanup task we just dispatched before the agent
	//      (which polls every ~5s) ever claims it, orphaning the old container.
	//      It keeps binding its host port, so a project later recreated with the
	//      same domain_prefix can never route to its new container.
	//   2. Cleanup runs `docker compose -p muvee-<domain_prefix> down` (compose/
	//      image) or `docker rm -f muvee-<domain_prefix>` (single container),
	//      whose name collides with any same-prefix deploy afterwards. Running it
	//      late/async could tear down that *new* container; finishing it before we
	//      return closes the collision window.
	// planDeleteCleanup covers deployment-type projects too — historically they
	// fell through this guard and their container was orphaned forever.
	// Best-effort: if the node is offline we time out and delete anyway.
	if proj != nil {
		if deployments, err := s.store.ListDeployments(r.Context(), proj.ID); err == nil {
			if plan, ok := planDeleteCleanup(proj, deployments); ok {
				// Detach from the request context so a client-side timeout can't
				// abort the teardown midway and re-orphan the container.
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), projectDeleteCleanupTimeout)
				var taskID uuid.UUID
				var derr error
				if plan.mode == "compose" {
					taskID, derr = s.sched.DispatchComposeCleanup(cleanupCtx, proj, plan.deployID)
				} else {
					taskID, derr = s.sched.DispatchCleanup(cleanupCtx, plan.nodeID, &store.Deployment{ID: plan.deployID}, proj.DomainPrefix)
				}
				if derr == nil && taskID != uuid.Nil {
					waitForTaskTerminal(cleanupCtx, taskID, projectDeleteCleanupTimeout, projectDeleteCleanupPoll, s.store.GetTask)
				}
				cancel()
			}
		}
	}
	// Clean up hosted git repo if applicable.
	if proj != nil && s.gitRepoBasePath != "" && proj.GitSource == store.GitSourceHosted {
		_ = gitrepo.DeleteRepo(gitrepo.RepoPath(s.gitRepoBasePath, id))
	}
	_ = s.store.DeleteProject(r.Context(), id)
	if proj != nil && proj.ProjectType == store.ProjectTypeDomainOnly {
		s.refreshDomainOnlyCache(r.Context())
	}
	jsonOK(w, map[string]string{"status": "ok"})
}

func (s *Server) getProjectDatasets(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	if !s.requireProjectAccess(w, r, id) {
		return
	}
	pds, err := s.store.GetProjectDatasets(r.Context(), id)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, pds)
}

func (s *Server) setProjectDatasets(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 403)
		return
	}
	var items []store.ProjectDataset
	if err := json.NewDecoder(r.Body).Decode(&items); err != nil {
		jsonErr(w, err, 400)
		return
	}
	// Verify user can access each dataset
	for i := range items {
		items[i].ProjectID = id
		dsOk, _ := s.store.CanAccessDataset(r.Context(), user.ID, items[i].DatasetID, user.Role == store.UserRoleAdmin)
		if !dsOk {
			jsonErr(w, nil, 403)
			return
		}
	}
	if err := s.store.SetProjectDatasets(r.Context(), id, items); err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, items)
}

func (s *Server) triggerDeploy(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 403)
		return
	}
	deployment, err := s.sched.TriggerDeployment(r.Context(), id, "manual")
	if err != nil {
		// Treat missing / domain_only as 4xx; everything else 500.
		msg := err.Error()
		if strings.Contains(msg, "not found") {
			jsonErr(w, err, 404)
			return
		}
		if strings.Contains(msg, "domain_only") {
			jsonErr(w, err, 400)
			return
		}
		if strings.Contains(msg, "is paused") {
			jsonErr(w, err, 409)
			return
		}
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, deployment)
}

// requireProjectAccess writes 404 and returns false unless the caller may
// access the project (same semantics as the other project endpoints).
func (s *Server) requireProjectAccess(w http.ResponseWriter, r *http.Request, id uuid.UUID) bool {
	user := auth.UserFromCtx(r.Context())
	if user == nil {
		jsonErr(w, nil, 401)
		return false
	}
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 404)
		return false
	}
	return true
}

// requireDatasetAccess is the dataset counterpart of requireProjectAccess.
func (s *Server) requireDatasetAccess(w http.ResponseWriter, r *http.Request, id uuid.UUID) bool {
	user := auth.UserFromCtx(r.Context())
	if user == nil {
		jsonErr(w, nil, 401)
		return false
	}
	allowed, _ := s.store.CanAccessDataset(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 404)
		return false
	}
	return true
}

func (s *Server) listDeployments(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	if !s.requireProjectAccess(w, r, id) {
		return
	}
	deployments, err := s.store.ListDeployments(r.Context(), id)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, deployments)
}

// triggerRuntimeLogs dispatches a runtime_logs task to the deploy node where
// the project's current running deployment lives. The agent picks the task up,
// runs `docker logs --tail N --since T` against the container, and writes the
// captured output back into the task's Result field. The CLI then polls
// GET /api/tasks/{id} for completion.
func (s *Server) triggerRuntimeLogs(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 403)
		return
	}

	tail, _ := strconv.Atoi(r.URL.Query().Get("tail"))
	since := strings.TrimSpace(r.URL.Query().Get("since"))

	running, err := s.store.GetRunningDeploymentByProject(r.Context(), id)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	if running == nil {
		jsonErr(w, fmt.Errorf("project has no running deployment"), 409)
		return
	}
	deployment, err := s.store.GetDeployment(r.Context(), running.DeploymentID)
	if err != nil || deployment == nil || deployment.NodeID == nil {
		jsonErr(w, fmt.Errorf("deployment node unknown"), 409)
		return
	}
	taskID, err := s.sched.DispatchRuntimeLogs(r.Context(), *deployment.NodeID, deployment, running.DomainPrefix, tail, since)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]string{"task_id": taskID.String(), "deployment_id": deployment.ID.String()})
}

// triggerRestart dispatches a restart task to the deploy node where the
// project's current running deployment lives. The agent picks the task up and
// runs `docker restart muvee-<domain_prefix>` — no rebuild, no redeploy, just
// a kick. The CLI polls GET /api/tasks/{id} for completion.
func (s *Server) triggerRestart(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 403)
		return
	}
	running, err := s.store.GetRunningDeploymentByProject(r.Context(), id)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	if running == nil {
		jsonErr(w, fmt.Errorf("project has no running deployment"), 409)
		return
	}
	deployment, err := s.store.GetDeployment(r.Context(), running.DeploymentID)
	if err != nil || deployment == nil || deployment.NodeID == nil {
		jsonErr(w, fmt.Errorf("deployment node unknown"), 409)
		return
	}
	taskID, err := s.sched.DispatchRestart(r.Context(), *deployment.NodeID, deployment, running.DomainPrefix)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	projectevents.Push(id, projectevents.TypeRestart, projectevents.SeverityInfo,
		fmt.Sprintf("restart requested by %s", user.Email))
	jsonOK(w, map[string]string{"task_id": taskID.String(), "deployment_id": deployment.ID.String()})
}

// triggerPause soft-pauses a project: it sets the paused flag first (which
// immediately gates every deploy path in scheduler.TriggerDeployment), then
// dispatches a pause task to docker-stop the running container(s). A project
// with no running deployment is still marked paused — that blocks its first
// deploy — and simply has no container to stop.
func (s *Server) triggerPause(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 403)
		return
	}
	// Set the flag before stopping so a concurrent deploy can't slip through.
	if err := s.store.SetProjectPaused(r.Context(), id, true); err != nil {
		jsonErr(w, err, 500)
		return
	}
	// From here on the project is gated against deploys even when an error is
	// returned below: a failed stop leaves the flag set so a retry can finish
	// the job, rather than reporting a clean "paused" over a live container.
	resp := map[string]string{"status": "paused"}
	running, err := s.store.GetRunningDeploymentByProject(r.Context(), id)
	if err != nil {
		jsonErr(w, fmt.Errorf("project marked paused, but its running deployment could not be looked up (container NOT stopped): %w", err), 500)
		return
	}
	if running != nil {
		deployment, err := s.store.GetDeployment(r.Context(), running.DeploymentID)
		if err != nil {
			jsonErr(w, fmt.Errorf("project marked paused, but its deployment could not be loaded (container NOT stopped): %w", err), 500)
			return
		}
		if deployment != nil && deployment.NodeID != nil {
			taskID, err := s.sched.DispatchPause(r.Context(), *deployment.NodeID, deployment, running.DomainPrefix)
			if err != nil {
				jsonErr(w, fmt.Errorf("project marked paused, but the stop task could not be dispatched (container NOT stopped): %w", err), 500)
				return
			}
			resp["task_id"] = taskID.String()
			resp["deployment_id"] = deployment.ID.String()
			if warn := s.nodeOfflineWarning(r.Context(), *deployment.NodeID, "stop"); warn != "" {
				resp["warning"] = warn
			}
		}
	}
	projectevents.Push(id, projectevents.TypePause, projectevents.SeverityInfo,
		fmt.Sprintf("paused by %s", user.Email))
	jsonOK(w, resp)
}

// nodeOfflineWarning returns a human-readable warning when the target node has
// not checked in within the last two minutes (the same cutoff as the agents
// health check). Pause/resume tasks are picked up by the agent's poll loop, so
// on an offline node the dispatched task sits queued and the container state
// does not actually change until the agent reconnects — worth telling the
// caller instead of letting "paused"/"resumed" imply the docker command ran.
func (s *Server) nodeOfflineWarning(ctx context.Context, nodeID uuid.UUID, action string) string {
	node, err := s.store.GetNode(ctx, nodeID)
	if err != nil || node == nil {
		return ""
	}
	since := time.Since(node.LastSeenAt)
	if since <= 2*time.Minute {
		return ""
	}
	return fmt.Sprintf("node %s last seen %s ago — the %s task stays queued until its agent reconnects",
		node.Hostname, since.Round(time.Second), action)
}

// triggerResume lifts a project's pause: it dispatches an unpause task to
// docker-start the stopped container(s), then clears the paused flag so deploys
// are allowed again. The deployment row keeps its running status while paused,
// so the pinned node is still locatable here.
func (s *Server) triggerResume(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 403)
		return
	}
	resp := map[string]string{"status": "resumed"}
	running, err := s.store.GetRunningDeploymentByProject(r.Context(), id)
	if err != nil {
		jsonErr(w, fmt.Errorf("running deployment could not be looked up (project stays paused, container NOT started): %w", err), 500)
		return
	}
	if running != nil {
		deployment, err := s.store.GetDeployment(r.Context(), running.DeploymentID)
		if err != nil {
			jsonErr(w, fmt.Errorf("deployment could not be loaded (project stays paused, container NOT started): %w", err), 500)
			return
		}
		if deployment != nil && deployment.NodeID != nil {
			taskID, err := s.sched.DispatchUnpause(r.Context(), *deployment.NodeID, deployment, running.DomainPrefix)
			if err != nil {
				jsonErr(w, fmt.Errorf("start task could not be dispatched (project stays paused, container NOT started): %w", err), 500)
				return
			}
			resp["task_id"] = taskID.String()
			resp["deployment_id"] = deployment.ID.String()
			if warn := s.nodeOfflineWarning(r.Context(), *deployment.NodeID, "start"); warn != "" {
				resp["warning"] = warn
			}
		}
	}
	if err := s.store.SetProjectPaused(r.Context(), id, false); err != nil {
		jsonErr(w, err, 500)
		return
	}
	projectevents.Push(id, projectevents.TypeResume, projectevents.SeverityInfo,
		fmt.Sprintf("resumed by %s", user.Email))
	jsonOK(w, resp)
}

// triggerEnvInspect dispatches an env task. Reuses the user-task pattern
// (POST to dispatch, GET /api/tasks/{id} to poll); the CLI applies the
// optional `--raw` flag client-side after pulling the result. Secret masking
// happens client-side too — the server returns the raw JSON map from the
// agent, but only project members + admins can reach this endpoint at all.
func (s *Server) triggerEnvInspect(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 403)
		return
	}
	running, err := s.store.GetRunningDeploymentByProject(r.Context(), id)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	if running == nil {
		jsonErr(w, fmt.Errorf("project has no running deployment"), 409)
		return
	}
	deployment, err := s.store.GetDeployment(r.Context(), running.DeploymentID)
	if err != nil || deployment == nil || deployment.NodeID == nil {
		jsonErr(w, fmt.Errorf("deployment node unknown"), 409)
		return
	}
	taskID, err := s.sched.DispatchEnv(r.Context(), *deployment.NodeID, deployment, running.DomainPrefix)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]string{"task_id": taskID.String(), "deployment_id": deployment.ID.String()})
}

// getProjectEvents returns the ring-buffered platform events for a project.
// Query params:
//
//	since: only return events with id > since (use for follow-style polling)
//	limit: cap on the number of events returned (default 200, max 200)
//
// Lost on server restart by design — see internal/projectevents docs.
func (s *Server) getProjectEvents(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 403)
		return
	}
	var since int64
	if v := r.URL.Query().Get("since"); v != "" {
		since, _ = strconv.ParseInt(v, 10, 64)
	}
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	jsonOK(w, map[string]interface{}{"events": projectevents.Since(id, since, limit)})
}

// triggerDescribe dispatches a describe task. Result format matches what the
// agent emits (see cmd/muvee/agent.go runDescribe).
func (s *Server) triggerDescribe(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 403)
		return
	}
	running, err := s.store.GetRunningDeploymentByProject(r.Context(), id)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	if running == nil {
		jsonErr(w, fmt.Errorf("project has no running deployment"), 409)
		return
	}
	deployment, err := s.store.GetDeployment(r.Context(), running.DeploymentID)
	if err != nil || deployment == nil || deployment.NodeID == nil {
		jsonErr(w, fmt.Errorf("deployment node unknown"), 409)
		return
	}
	taskID, err := s.sched.DispatchDescribe(r.Context(), *deployment.NodeID, deployment, running.DomainPrefix)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]string{"task_id": taskID.String(), "deployment_id": deployment.ID.String()})
}

// getTaskStatus is the CLI-side polling endpoint for tasks the user has
// dispatched (runtime_logs, restart, env, describe, pause, unpause). Returns 404 for unknown
// tasks and 403 when the caller doesn't have access to the task's underlying
// project. Only user-dispatched task types are exposed via this endpoint —
// build/deploy/cleanup status is still surfaced through the deployment-centric
// endpoints.
func (s *Server) getTaskStatus(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	task, err := s.store.GetTask(r.Context(), id)
	if err != nil || task == nil {
		jsonErr(w, fmt.Errorf("task not found"), 404)
		return
	}
	switch task.Type {
	case store.TaskTypeRuntimeLogs, store.TaskTypeRestart, store.TaskTypeEnv, store.TaskTypeDescribe,
		store.TaskTypePause, store.TaskTypeUnpause:
		// allowed; muveectl projects pause/resume poll these
	default:
		jsonErr(w, fmt.Errorf("task not accessible"), 403)
		return
	}
	deployment, err := s.store.GetDeployment(r.Context(), task.DeploymentID)
	if err != nil || deployment == nil {
		jsonErr(w, fmt.Errorf("task not found"), 404)
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, deployment.ProjectID, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 403)
		return
	}
	jsonOK(w, map[string]interface{}{
		"id":            task.ID.String(),
		"type":          string(task.Type),
		"status":        string(task.Status),
		"result":        task.Result,
		"deployment_id": task.DeploymentID.String(),
	})
}

// ─── Datasets ────────────────────────────────────────────────────────────────

func (s *Server) listDatasets(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromCtx(r.Context())
	datasets, err := s.store.ListDatasetsForUser(r.Context(), user.ID, user.Role == store.UserRoleAdmin)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, datasets)
}

func (s *Server) createDataset(w http.ResponseWriter, r *http.Request) {
	if s.datasetNFSBasePath == "" {
		jsonErr(w, fmt.Errorf("DATASET_NFS_BASE_PATH is not configured"), 503)
		return
	}
	user := auth.UserFromCtx(r.Context())
	var d store.Dataset
	if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
		jsonErr(w, err, 400)
		return
	}
	if err := store.ValidateDatasetName(d.Name); err != nil {
		jsonErr(w, err, 400)
		return
	}
	subPath, err := validateDatasetSubPath(d.NFSPath)
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	d.NFSPath = subPath
	d.OwnerID = user.ID
	created, err := s.store.CreateDataset(r.Context(), &d)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, created)
}

func (s *Server) getDataset(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessDataset(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 404)
		return
	}
	d, err := s.store.GetDataset(r.Context(), id)
	if err != nil || d == nil {
		jsonErr(w, err, 404)
		return
	}
	jsonOK(w, d)
}

func (s *Server) updateDataset(w http.ResponseWriter, r *http.Request) {
	if s.datasetNFSBasePath == "" {
		jsonErr(w, fmt.Errorf("DATASET_NFS_BASE_PATH is not configured"), 503)
		return
	}
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessDataset(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 403)
		return
	}
	var d store.Dataset
	if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
		jsonErr(w, err, 400)
		return
	}
	if err := store.ValidateDatasetName(d.Name); err != nil {
		jsonErr(w, err, 400)
		return
	}
	subPath, err := validateDatasetSubPath(d.NFSPath)
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	d.NFSPath = subPath
	d.ID = id
	if err := s.store.UpdateDataset(r.Context(), &d); err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, d)
}

func validateDatasetSubPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", fmt.Errorf("nfs_path is required")
	}
	if filepath.IsAbs(p) {
		return "", fmt.Errorf("nfs_path must be a relative sub-path")
	}
	clean := filepath.Clean(p)
	if clean == "." {
		return "", fmt.Errorf("nfs_path is required")
	}
	if clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("nfs_path must be a relative sub-path")
	}
	return clean, nil
}

func (s *Server) deleteDataset(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessDataset(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 403)
		return
	}
	_ = s.store.DeleteDataset(r.Context(), id)
	jsonOK(w, map[string]string{"status": "ok"})
}

func (s *Server) scanDataset(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessDataset(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 403)
		return
	}
	ds, err := s.store.GetDataset(r.Context(), id)
	if err != nil || ds == nil {
		jsonErr(w, err, 404)
		return
	}
	go func() {
		_ = s.monitor.ScanDataset(r.Context(), ds)
	}()
	jsonOK(w, map[string]string{"status": "scanning"})
}

func (s *Server) listSnapshots(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	if !s.requireDatasetAccess(w, r, id) {
		return
	}
	snaps, err := s.store.ListSnapshotsForDataset(r.Context(), id)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, snaps)
}

func (s *Server) listFileHistory(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	if !s.requireDatasetAccess(w, r, id) {
		return
	}
	filePath := r.URL.Query().Get("file")
	history, err := s.store.ListFileHistory(r.Context(), id, filePath, 500)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, history)
}

// ─── Dataset File Operations ────────────────────────────────────────────────

// datasetDir resolves a dataset's NFS directory given its UUID.
func (s *Server) datasetDir(ctx context.Context, datasetID uuid.UUID, userID uuid.UUID, isAdmin bool) (string, error) {
	if s.datasetNFSBasePath == "" {
		return "", fmt.Errorf("DATASET_NFS_BASE_PATH is not configured")
	}
	ok, _ := s.store.CanAccessDataset(ctx, userID, datasetID, isAdmin)
	if !ok {
		return "", fmt.Errorf("not found")
	}
	ds, err := s.store.GetDataset(ctx, datasetID)
	if err != nil || ds == nil {
		return "", fmt.Errorf("dataset not found")
	}
	return filepath.Join(s.datasetNFSBasePath, ds.NFSPath), nil
}

// datasetFileList lists files in a dataset directory.
// GET /api/datasets/{id}/files?path=<subdir>
func (s *Server) datasetFileList(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	base, err := s.datasetDir(r.Context(), id, user.ID, user.Role == store.UserRoleAdmin)
	if err != nil {
		status := 503
		if err.Error() == "not found" || err.Error() == "dataset not found" {
			status = 404
		}
		jsonErr(w, err, status)
		return
	}
	subPath := r.URL.Query().Get("path")
	dir, err := workspaceSafePath(base, subPath)
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		jsonOK(w, []workspaceEntry{})
		return
	}
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	result := make([]workspaceEntry, 0, len(entries))
	for _, e := range entries {
		info, _ := e.Info()
		var size int64
		var modTime int64
		if info != nil {
			size = info.Size()
			modTime = info.ModTime().Unix()
		}
		result = append(result, workspaceEntry{
			Name:    e.Name(),
			Size:    size,
			IsDir:   e.IsDir(),
			ModTime: modTime,
		})
	}
	jsonOK(w, result)
}

// datasetFileDownload streams a single file from a dataset.
// GET /api/datasets/{id}/files/download?path=<file>
func (s *Server) datasetFileDownload(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	base, err := s.datasetDir(r.Context(), id, user.ID, user.Role == store.UserRoleAdmin)
	if err != nil {
		status := 503
		if err.Error() == "not found" || err.Error() == "dataset not found" {
			status = 404
		}
		jsonErr(w, err, status)
		return
	}
	subPath := r.URL.Query().Get("path")
	if subPath == "" {
		jsonErr(w, fmt.Errorf("path is required"), 400)
		return
	}
	filePath, err := workspaceSafePath(base, subPath)
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	f, err := os.Open(filePath)
	if os.IsNotExist(err) {
		jsonErr(w, fmt.Errorf("file not found"), 404)
		return
	}
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	defer f.Close()
	info, _ := f.Stat()
	if info != nil && info.IsDir() {
		jsonErr(w, fmt.Errorf("path is a directory"), 400)
		return
	}
	w.Header().Set("Content-Disposition", "attachment; filename="+filepath.Base(filePath))
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = io.Copy(w, f)
}

// datasetFileUpload saves an uploaded file into a dataset.
// POST /api/datasets/{id}/files/upload?path=<subdir>
func (s *Server) datasetFileUpload(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	base, err := s.datasetDir(r.Context(), id, user.ID, user.Role == store.UserRoleAdmin)
	if err != nil {
		status := 503
		if err.Error() == "not found" || err.Error() == "dataset not found" {
			status = 404
		}
		jsonErr(w, err, status)
		return
	}
	if err := r.ParseMultipartForm(256 << 20); err != nil {
		jsonErr(w, err, 400)
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	defer file.Close()
	subPath := r.URL.Query().Get("path")
	destDir, err := workspaceSafePath(base, subPath)
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	if err := os.MkdirAll(destDir, 0755); err != nil {
		jsonErr(w, err, 500)
		return
	}
	destPath := filepath.Join(destDir, filepath.Base(header.Filename))
	out, err := os.Create(destPath)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	defer out.Close()
	if _, err := io.Copy(out, file); err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]string{"status": "ok", "path": strings.TrimPrefix(destPath, base)})
}

// datasetFileDelete removes a file or directory from a dataset.
// DELETE /api/datasets/{id}/files?path=<path>
func (s *Server) datasetFileDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	base, err := s.datasetDir(r.Context(), id, user.ID, user.Role == store.UserRoleAdmin)
	if err != nil {
		status := 503
		if err.Error() == "not found" || err.Error() == "dataset not found" {
			status = 404
		}
		jsonErr(w, err, status)
		return
	}
	subPath := r.URL.Query().Get("path")
	if subPath == "" {
		jsonErr(w, fmt.Errorf("path is required"), 400)
		return
	}
	target, err := workspaceSafePath(base, subPath)
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	if target == base {
		jsonErr(w, fmt.Errorf("cannot delete the dataset root"), 400)
		return
	}
	if err := os.RemoveAll(target); err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]string{"status": "ok"})
}

// datasetFileMkdir creates a directory inside a dataset.
// POST /api/datasets/{id}/files/mkdir  body: {"path":"subdir/name"}
func (s *Server) datasetFileMkdir(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	base, err := s.datasetDir(r.Context(), id, user.ID, user.Role == store.UserRoleAdmin)
	if err != nil {
		status := 503
		if err.Error() == "not found" || err.Error() == "dataset not found" {
			status = 404
		}
		jsonErr(w, err, status)
		return
	}
	var body struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, err, 400)
		return
	}
	if body.Path == "" {
		jsonErr(w, fmt.Errorf("path is required"), 400)
		return
	}
	target, err := workspaceSafePath(base, body.Path)
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	if err := os.MkdirAll(target, 0755); err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]string{"status": "ok", "path": body.Path})
}

// datasetFileMove moves/renames a file or directory inside a dataset.
// POST /api/datasets/{id}/files/move  body: {"src":"old/path","dst":"new/path"}
func (s *Server) datasetFileMove(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	base, err := s.datasetDir(r.Context(), id, user.ID, user.Role == store.UserRoleAdmin)
	if err != nil {
		status := 503
		if err.Error() == "not found" || err.Error() == "dataset not found" {
			status = 404
		}
		jsonErr(w, err, status)
		return
	}
	var body struct {
		Src string `json:"src"`
		Dst string `json:"dst"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, err, 400)
		return
	}
	if body.Src == "" || body.Dst == "" {
		jsonErr(w, fmt.Errorf("src and dst are required"), 400)
		return
	}
	srcPath, err := workspaceSafePath(base, body.Src)
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	dstPath, err := workspaceSafePath(base, body.Dst)
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0755); err != nil {
		jsonErr(w, err, 500)
		return
	}
	if err := os.Rename(srcPath, dstPath); err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]string{"status": "ok"})
}

// datasetFileCopy copies a file inside a dataset.
// POST /api/datasets/{id}/files/copy  body: {"src":"path/a","dst":"path/b"}
func (s *Server) datasetFileCopy(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	base, err := s.datasetDir(r.Context(), id, user.ID, user.Role == store.UserRoleAdmin)
	if err != nil {
		status := 503
		if err.Error() == "not found" || err.Error() == "dataset not found" {
			status = 404
		}
		jsonErr(w, err, status)
		return
	}
	var body struct {
		Src string `json:"src"`
		Dst string `json:"dst"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, err, 400)
		return
	}
	if body.Src == "" || body.Dst == "" {
		jsonErr(w, fmt.Errorf("src and dst are required"), 400)
		return
	}
	srcPath, err := workspaceSafePath(base, body.Src)
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	dstPath, err := workspaceSafePath(base, body.Dst)
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	srcFile, err := os.Open(srcPath)
	if os.IsNotExist(err) {
		jsonErr(w, fmt.Errorf("source file not found"), 404)
		return
	}
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	defer srcFile.Close()
	info, err := srcFile.Stat()
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	if info.IsDir() {
		jsonErr(w, fmt.Errorf("cannot copy a directory; use mkdir + individual file copies"), 400)
		return
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0755); err != nil {
		jsonErr(w, err, 500)
		return
	}
	dstFile, err := os.Create(dstPath)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	defer dstFile.Close()
	if _, err := io.Copy(dstFile, srcFile); err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]string{"status": "ok"})
}

// ─── Nodes & Users ───────────────────────────────────────────────────────────

func (s *Server) listNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := s.store.ListNodes(r.Context())
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, nodes)
}

func (s *Server) deleteNode(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	if err := s.store.DeleteNode(r.Context(), id); err != nil {
		jsonErr(w, err, 500)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// getNodeMetrics returns the latest host-level metric sample for a node.
func (s *Server) getNodeMetrics(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	m, err := s.store.GetLatestNodeMetricByNodeID(r.Context(), id)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	if m == nil {
		jsonOK(w, nil)
		return
	}
	jsonOK(w, map[string]interface{}{
		"node_id":          m.NodeID,
		"collected_at":     m.CollectedAt.Unix(),
		"cpu_percent":      m.CPUPercent,
		"mem_total_bytes":  m.MemTotalBytes,
		"mem_used_bytes":   m.MemUsedBytes,
		"disk_total_bytes": m.DiskTotalBytes,
		"disk_used_bytes":  m.DiskUsedBytes,
		"load1":            m.Load1,
		"load5":            m.Load5,
		"load15":           m.Load15,
	})
}

// listUsers returns the muvee admin plane's user list. By default it shows
// only platform members (?scope=platform); pass ?scope=all to include
// identity-only users (those that signed in only through subdomain
// ForwardAuth). The User.Role / User.Authorized fields are filled from
// platform_members when present, or zeroed for identity-only users.
func (s *Server) listUsers(w http.ResponseWriter, r *http.Request) {
	scope := r.URL.Query().Get("scope")
	if scope != "all" {
		scope = "platform"
	}
	rows, err := s.store.ListPlatformMemberUsers(r.Context(), scope)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	users := make([]*store.User, 0, len(rows))
	for _, pu := range rows {
		u := pu.User
		if pu.PlatformMember != nil {
			u.Role = pu.PlatformMember.Role
			u.Authorized = pu.PlatformMember.Authorized
		} else {
			u.Role = store.UserRoleMember
			u.Authorized = false
		}
		users = append(users, &u)
	}
	jsonOK(w, users)
}

// setUserRole updates a user's platform role. The user is upserted into
// platform_members so calling setUserRole on an identity-only account
// effectively promotes them to a platform member.
func (s *Server) setUserRole(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	var body struct{ Role string }
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, err, 400)
		return
	}
	role := store.UserRole(body.Role)
	if role != store.UserRoleAdmin && role != store.UserRoleMember {
		jsonErr(w, fmt.Errorf("role must be 'admin' or 'member'"), 400)
		return
	}
	if _, _, err := s.store.UpsertPlatformMember(r.Context(), id, role, true); err != nil {
		jsonErr(w, err, 500)
		return
	}
	if err := s.store.SetPlatformMemberRole(r.Context(), id, role); err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]string{"status": "ok"})
}

// ─── Agent Endpoints ─────────────────────────────────────────────────────────

// handleAgentConfig returns runtime configuration that agents should use instead of
// reading from local environment variables. This ensures all agents stay consistent
// with the control plane's own configuration (registry credentials, base domain, etc.).
func (s *Server) handleAgentConfig(w http.ResponseWriter, r *http.Request) {
	jsonOK(w, map[string]string{
		"registry_addr":         s.registryAddr,
		"registry_user":         s.registryUser,
		"registry_password":     s.registryPassword,
		"base_domain":           s.baseDomain,
		"volume_nfs_base_path":  s.volumeNFSBasePath,
		"dataset_nfs_base_path": s.datasetNFSBasePath,
	})
}

// containerStatusReport is one entry in the batch posted by deploy agents to
// /api/agent/container-statuses. host_port is 0 when the agent is older and
// does not report port — in which case the persisted deployment row is left
// alone.
type containerStatusReport struct {
	DomainPrefix string `json:"domain_prefix"`
	RestartCount int    `json:"restart_count"`
	OOMKilled    bool   `json:"oom_killed"`
	HostPort     int    `json:"host_port"`
}

// shouldRefreshHostPort decides whether a status report carries a fresh
// host_port that should overwrite the persisted deployment.host_port. 0 means
// the agent did not include the field (older agent) — we then leave the row
// alone rather than zero it out.
func shouldRefreshHostPort(r containerStatusReport) bool {
	return r.HostPort > 0
}

// statusReportNodeLiveWindow: a deployment on another node that heartbeated
// within this window is never touched by a report (mirrors the scheduler's
// deploy-node liveness window).
const statusReportNodeLiveWindow = 2 * time.Minute

// handleContainerStatuses receives a batch of container runtime statuses from deploy agents
// and updates the restart_count / oom_killed / host_port fields on the currently running
// deployment for each reported container (identified by domain_prefix).
//
// Agents send ?node_id=<their node>; the update is then limited to running
// deployments on that node (or on a node that is not live / unknown), so a
// stale container on a node that came back cannot rewrite the route of the
// deployment that replaced it elsewhere. Agents that predate node_id keep the
// old domain_prefix-only update.
func (s *Server) handleContainerStatuses(w http.ResponseWriter, r *http.Request) {
	var statuses []containerStatusReport
	if err := json.NewDecoder(r.Body).Decode(&statuses); err != nil {
		jsonErr(w, err, 400)
		return
	}
	reporter, scoped := uuid.Nil, false
	if v := r.URL.Query().Get("node_id"); v != "" {
		if id, err := uuid.Parse(v); err == nil {
			reporter, scoped = id, true
		}
	}
	liveSince := time.Now().Add(-statusReportNodeLiveWindow)
	for _, s2 := range statuses {
		if !scoped {
			_ = s.store.UpdateDeploymentRuntimeStatus(r.Context(), s2.DomainPrefix, s2.RestartCount, s2.OOMKilled)
			if shouldRefreshHostPort(s2) {
				_ = s.store.UpdateDeploymentHostPortByDomainPrefix(r.Context(), s2.DomainPrefix, s2.HostPort)
			}
			continue
		}
		_ = s.store.UpdateDeploymentRuntimeStatusFromNode(r.Context(), reporter, liveSince, s2.DomainPrefix, s2.RestartCount, s2.OOMKilled)
		if shouldRefreshHostPort(s2) {
			_ = s.store.UpdateDeploymentHostPortFromNode(r.Context(), reporter, liveSince, s2.DomainPrefix, s2.HostPort)
		}
	}
	jsonOK(w, map[string]string{"status": "ok"})
}

// handleContainerMetrics receives a batch of resource metric samples from deploy agents
// and persists them in the container_metrics table.
func (s *Server) handleContainerMetrics(w http.ResponseWriter, r *http.Request) {
	var reports []struct {
		DomainPrefix    string  `json:"domain_prefix"`
		CPUPercent      float64 `json:"cpu_percent"`
		MemUsageBytes   int64   `json:"mem_usage_bytes"`
		MemLimitBytes   int64   `json:"mem_limit_bytes"`
		NetRxBytes      int64   `json:"net_rx_bytes"`
		NetTxBytes      int64   `json:"net_tx_bytes"`
		BlockReadBytes  int64   `json:"block_read_bytes"`
		BlockWriteBytes int64   `json:"block_write_bytes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&reports); err != nil {
		jsonErr(w, err, 400)
		return
	}
	for _, rep := range reports {
		m := &store.ContainerMetric{
			CPUPercent:      rep.CPUPercent,
			MemUsageBytes:   rep.MemUsageBytes,
			MemLimitBytes:   rep.MemLimitBytes,
			NetRxBytes:      rep.NetRxBytes,
			NetTxBytes:      rep.NetTxBytes,
			BlockReadBytes:  rep.BlockReadBytes,
			BlockWriteBytes: rep.BlockWriteBytes,
		}
		_ = s.store.InsertContainerMetricByDomainPrefix(r.Context(), rep.DomainPrefix, m)
	}
	jsonOK(w, map[string]string{"status": "ok"})
}

// handleNodeMetrics receives a host-level resource metric sample from an agent and persists it.
func (s *Server) handleNodeMetrics(w http.ResponseWriter, r *http.Request) {
	var rep struct {
		NodeID         string  `json:"node_id"`
		CPUPercent     float64 `json:"cpu_percent"`
		MemTotalBytes  int64   `json:"mem_total_bytes"`
		MemUsedBytes   int64   `json:"mem_used_bytes"`
		DiskTotalBytes int64   `json:"disk_total_bytes"`
		DiskUsedBytes  int64   `json:"disk_used_bytes"`
		Load1          float64 `json:"load1"`
		Load5          float64 `json:"load5"`
		Load15         float64 `json:"load15"`
	}
	if err := json.NewDecoder(r.Body).Decode(&rep); err != nil {
		jsonErr(w, err, 400)
		return
	}
	nodeID, err := uuid.Parse(rep.NodeID)
	if err != nil {
		jsonErr(w, fmt.Errorf("invalid node_id"), 400)
		return
	}
	m := &store.NodeMetric{
		NodeID:         nodeID,
		CPUPercent:     rep.CPUPercent,
		MemTotalBytes:  rep.MemTotalBytes,
		MemUsedBytes:   rep.MemUsedBytes,
		DiskTotalBytes: rep.DiskTotalBytes,
		DiskUsedBytes:  rep.DiskUsedBytes,
		Load1:          rep.Load1,
		Load5:          rep.Load5,
		Load15:         rep.Load15,
	}
	_ = s.store.InsertNodeMetric(r.Context(), m)
	jsonOK(w, map[string]string{"status": "ok"})
}

// getProjectMetrics returns recent container metric samples for a project's running deployment.
// Query param: limit (default 60, max 1440).
func (s *Server) getProjectMetrics(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	if !s.requireProjectAccess(w, r, id) {
		return
	}
	limit := 60
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := fmt.Sscanf(v, "%d", &limit); n == 1 && err == nil {
			if limit > 1440 {
				limit = 1440
			}
			if limit < 1 {
				limit = 1
			}
		}
	}
	metrics, err := s.store.GetContainerMetricsForProject(r.Context(), id, limit)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	// Return epoch timestamps for frontend compatibility.
	type metricOut struct {
		DeploymentID    string  `json:"deployment_id"`
		CollectedAt     int64   `json:"collected_at"`
		CPUPercent      float64 `json:"cpu_percent"`
		MemUsageBytes   int64   `json:"mem_usage_bytes"`
		MemLimitBytes   int64   `json:"mem_limit_bytes"`
		NetRxBytes      int64   `json:"net_rx_bytes"`
		NetTxBytes      int64   `json:"net_tx_bytes"`
		BlockReadBytes  int64   `json:"block_read_bytes"`
		BlockWriteBytes int64   `json:"block_write_bytes"`
	}
	out := make([]metricOut, 0, len(metrics))
	for _, m := range metrics {
		out = append(out, metricOut{
			DeploymentID:    m.DeploymentID.String(),
			CollectedAt:     m.CollectedAt.Unix(),
			CPUPercent:      m.CPUPercent,
			MemUsageBytes:   m.MemUsageBytes,
			MemLimitBytes:   m.MemLimitBytes,
			NetRxBytes:      m.NetRxBytes,
			NetTxBytes:      m.NetTxBytes,
			BlockReadBytes:  m.BlockReadBytes,
			BlockWriteBytes: m.BlockWriteBytes,
		})
	}
	jsonOK(w, out)
}

// getProjectTraffic returns the most recent HTTP requests observed by Traefik
// for this project. Query param: limit (default 100, max 1000).
func (s *Server) getProjectTraffic(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	if !s.requireProjectAccess(w, r, id) {
		return
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := fmt.Sscanf(v, "%d", &limit); n == 1 && err == nil {
			if limit > 1000 {
				limit = 1000
			}
			if limit < 1 {
				limit = 1
			}
		}
	}
	entries, err := s.store.GetProjectTraffic(r.Context(), id, limit)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	type trafficOut struct {
		ObservedAt int64  `json:"observed_at"`
		ClientIP   string `json:"client_ip"`
		Host       string `json:"host"`
		Method     string `json:"method"`
		Path       string `json:"path"`
		Status     int    `json:"status"`
		DurationMs int64  `json:"duration_ms"`
		BytesSent  int64  `json:"bytes_sent"`
		UserAgent  string `json:"user_agent"`
		Referer    string `json:"referer"`
	}
	out := make([]trafficOut, 0, len(entries))
	for _, t := range entries {
		out = append(out, trafficOut{
			ObservedAt: t.ObservedAt.Unix(),
			ClientIP:   t.ClientIP,
			Host:       t.Host,
			Method:     t.Method,
			Path:       t.Path,
			Status:     t.Status,
			DurationMs: t.DurationMs,
			BytesSent:  t.BytesSent,
			UserAgent:  t.UserAgent,
			Referer:    t.Referer,
		})
	}
	jsonOK(w, out)
}

func (s *Server) registerNode(w http.ResponseWriter, r *http.Request) {
	var n store.Node
	if err := json.NewDecoder(r.Body).Decode(&n); err != nil {
		jsonErr(w, err, 400)
		return
	}
	registered, err := s.store.UpsertNode(r.Context(), &n)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	// Agents register once per process start, so any build/deploy task this
	// node still has marked running died with the previous agent process.
	s.sched.RecoverAgentRestart(context.WithoutCancel(r.Context()), registered.ID)
	jsonOK(w, registered)
}

func (s *Server) pollTasks(w http.ResponseWriter, r *http.Request) {
	nodeIDStr := r.URL.Query().Get("node_id")
	nodeID, err := uuid.Parse(nodeIDStr)
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	// Update heartbeat so the node stays online.
	if err := s.store.TouchNode(r.Context(), nodeID); err != nil {
		jsonErr(w, err, 500)
		return
	}
	tasks, err := s.store.PollTasksForNode(r.Context(), nodeID)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, tasks)
}

func (s *Server) completeTask(w http.ResponseWriter, r *http.Request) {
	taskID, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	var body struct {
		Status   string `json:"status"`
		Result   string `json:"result"`
		ImageTag string `json:"image_tag"` // build tasks: triggers deploy dispatch
		HostPort int    `json:"host_port"` // deploy tasks: port the container listens on
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, err, 400)
		return
	}
	status := store.TaskStatus(body.Status)
	result := body.Result
	if body.ImageTag != "" {
		if b, err := json.Marshal(map[string]string{"image_tag": body.ImageTag}); err == nil {
			result = string(b)
		}
	}
	if err := s.store.UpdateTaskStatus(r.Context(), taskID, status, result); err != nil {
		jsonErr(w, err, 500)
		return
	}

	if status == store.TaskStatusRunning {
		task, err := s.store.GetTask(r.Context(), taskID)
		if err == nil && task != nil && task.Type == store.TaskTypeBuild {
			_ = s.store.UpdateDeploymentStatus(r.Context(), task.DeploymentID, store.DeploymentStatusBuilding, "")
			if dep, derr := s.store.GetDeployment(r.Context(), task.DeploymentID); derr == nil && dep != nil {
				projectevents.Push(dep.ProjectID, projectevents.TypeDeployStarted, projectevents.SeverityInfo,
					fmt.Sprintf("build started (deployment %s)", task.DeploymentID))
			}
		}
		jsonOK(w, map[string]string{"status": "ok"})
		return
	}

	if status == store.TaskStatusFailed {
		task, err := s.store.GetTask(r.Context(), taskID)
		if err == nil && task != nil {
			errMsg := body.Result
			if errMsg == "" {
				errMsg = "task failed"
			}
			// Only build and deploy failures represent a deployment going wrong.
			// Inspection tasks (describe, env, runtime_logs, restart) failing must
			// not flip a healthy deployment to failed — e.g. a describe task on a
			// compose project previously used the wrong container name and caused
			// false-negative failures.
			if task.Type == store.TaskTypeBuild || task.Type == store.TaskTypeDeploy {
				_ = s.store.UpdateDeploymentStatus(r.Context(), task.DeploymentID, store.DeploymentStatusFailed, errMsg)
				if dep, derr := s.store.GetDeployment(r.Context(), task.DeploymentID); derr == nil && dep != nil {
					projectevents.Push(dep.ProjectID, projectevents.TypeDeployFailed, projectevents.SeverityError,
						fmt.Sprintf("%s task failed: %s", task.Type, errMsg))
				}
				s.sched.AdvanceDeployQueueFor(context.WithoutCancel(r.Context()), task.DeploymentID)
			}
		}
		jsonOK(w, map[string]string{"status": "ok"})
		return
	}

	if status != store.TaskStatusCompleted {
		jsonOK(w, map[string]string{"status": "ok"})
		return
	}

	task, err := s.store.GetTask(r.Context(), taskID)
	if err != nil || task == nil {
		jsonOK(w, map[string]string{"status": "ok"})
		return
	}

	switch task.Type {
	case store.TaskTypeDeploy:
		if body.HostPort > 0 {
			_ = s.store.SetDeploymentHostPort(r.Context(), task.DeploymentID, body.HostPort)
			if dep, derr := s.store.GetDeployment(r.Context(), task.DeploymentID); derr == nil && dep != nil {
				projectevents.Push(dep.ProjectID, projectevents.TypeDeployCompleted, projectevents.SeverityInfo,
					fmt.Sprintf("deployed on host port %d", body.HostPort))
			}
			// Retire previous running deployments for the same project; any
			// that ran on a different node gets a cleanup task there.
			if dep, err := s.store.GetDeployment(r.Context(), task.DeploymentID); err == nil && dep != nil {
				// WithoutCancel: an agent that disconnects mid-request must not
				// leave the old deployment running next to the new one.
				s.sched.RetireReplacedDeployments(context.WithoutCancel(r.Context()), dep, task.NodeID)
			}
		} else {
			_ = s.store.UpdateDeploymentStatus(r.Context(), task.DeploymentID, store.DeploymentStatusFailed, "deploy completed but no host_port reported")
			if dep, derr := s.store.GetDeployment(r.Context(), task.DeploymentID); derr == nil && dep != nil {
				projectevents.Push(dep.ProjectID, projectevents.TypeDeployFailed, projectevents.SeverityError,
					"deploy completed but no host_port reported")
			}
		}
		// The deployment is terminal either way: let the next queued one run.
		s.sched.AdvanceDeployQueueFor(context.WithoutCancel(r.Context()), task.DeploymentID)
	}

	jsonOK(w, map[string]string{"status": "ok"})
}

func (s *Server) appendDeploymentLog(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	var body struct {
		Line string `json:"line"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, err, 400)
		return
	}
	if err := s.store.AppendDeploymentLog(r.Context(), id, body.Line); err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]string{"status": "ok"})
}

// ─── Traefik HTTP Provider ────────────────────────────────────────────────────

// traefikDynamicConfig is the shape Traefik expects from an HTTP provider endpoint.
type traefikDynamicConfig struct {
	// Pointer + omitempty so an empty section is **omitted entirely** rather
	// than serialised as `"http":{}`. Traefik's HTTP provider rejects the whole
	// document on an empty map or an empty section — see pruneEmpty.
	HTTP *traefikHTTP `json:"http,omitempty"`
	// TCP is omitted entirely when no project declares a TCP route, so the
	// config Traefik sees is byte-identical to before this feature existed.
	TCP *traefikTCP `json:"tcp,omitempty"`
}

// TCP routers share the `websecure` entrypoint with the HTTP routers. Traefik
// evaluates TCP routers first and falls through to the HTTP routers when no
// TCP rule matches, so a TCP router only ever captures the exact SNI named in
// its HostSNI rule — which is why that SNI must not collide with any project's
// HTTP host (enforced in validateProject).
type traefikTCP struct {
	Routers  map[string]traefikTCPRouter  `json:"routers,omitempty"`
	Services map[string]traefikTCPService `json:"services,omitempty"`
}

type traefikTCPRouter struct {
	Rule        string   `json:"rule"`
	EntryPoints []string `json:"entryPoints"`
	Service     string   `json:"service"`
	// A TCP router carrying a TLS block **terminates** TLS and hands plaintext
	// to the backend, unless the block says passthrough. Terminating is the
	// default: the backend speaks a TLS-wrapped non-HTTP protocol but should
	// not have to hold the cert (LiveKit calls this external_tls). Passthrough
	// is for a backend that must see the handshake itself (mutual TLS).
	TLS *traefikTLS `json:"tls,omitempty"`
}

type traefikTCPService struct {
	LoadBalancer traefikTCPLB `json:"loadBalancer"`
}

type traefikTCPLB struct {
	Servers []traefikTCPServer `json:"servers"`
}

// Note `address` (host:port), not `url` — TCP services have no scheme.
type traefikTCPServer struct {
	Address string `json:"address"`
}

type traefikHTTP struct {
	Routers     map[string]traefikRouter     `json:"routers,omitempty"`
	Services    map[string]traefikService    `json:"services,omitempty"`
	Middlewares map[string]traefikMiddleware `json:"middlewares,omitempty"`
}

type traefikRouter struct {
	Rule        string      `json:"rule"`
	EntryPoints []string    `json:"entryPoints"`
	Service     string      `json:"service"`
	Middlewares []string    `json:"middlewares,omitempty"`
	TLS         *traefikTLS `json:"tls,omitempty"`
	Priority    int         `json:"priority,omitempty"`
}

type traefikTLS struct {
	CertResolver string             `json:"certResolver,omitempty"`
	Domains      []traefikTLSDomain `json:"domains,omitempty"`
	// Passthrough is valid on TCP routers only, and never together with
	// CertResolver / Domains: Traefik would request certs nobody serves.
	Passthrough bool `json:"passthrough,omitempty"`
}

// Declaring the host here makes Traefik pre-fetch the ACME cert when the
// router is registered, instead of lazily on the first HTTPS request (which
// would otherwise serve the default self-signed cert until the challenge
// completes).
type traefikTLSDomain struct {
	Main string `json:"main"`
}

type traefikService struct {
	LoadBalancer traefikLB `json:"loadBalancer"`
}

type traefikLB struct {
	Servers []traefikServer `json:"servers"`
}

type traefikServer struct {
	URL string `json:"url"`
}

type traefikMiddleware struct {
	ForwardAuth *traefikForwardAuth `json:"forwardAuth,omitempty"`
	// Headers rewrites request headers before the router's service sees them.
	Headers *traefikHeaders `json:"headers,omitempty"`
	// Plugin instantiates a Traefik plugin by its experimental.localPlugins
	// name (traefik/traefik.yml) with the given config.
	Plugin map[string]map[string]any `json:"plugin,omitempty"`
}

// traefikHeaders is the subset of Traefik's headers middleware muvee uses.
// customRequestHeaders overwrite any client-sent value of the same header; an
// empty value deletes the header instead.
type traefikHeaders struct {
	CustomRequestHeaders map[string]string `json:"customRequestHeaders"`
}

type traefikForwardAuth struct {
	Address             string   `json:"address"`
	AuthResponseHeaders []string `json:"authResponseHeaders"`
	TrustForwardHeader  bool     `json:"trustForwardHeader"`
	// AddAuthCookiesToResponse lists cookies Traefik copies from a 2xx auth
	// response onto the proxied response. authservice renews the session
	// cookie there (sliding session); without this Traefik drops it.
	AddAuthCookiesToResponse []string `json:"addAuthCookiesToResponse,omitempty"`
}

// FwdAuthCookieNames lists every authservice cookie that must never reach a
// tenant upstream: the host-only __Host- names (BACKLOG-20261117-007), their
// plain-http dev fallbacks (FWD_INSECURE_DEV_COOKIES drops the prefix) and the
// pre-isolation base-domain names browsers may still hold. Every embed-bridge
// instance the HTTP provider declares gets this list explicitly rather than
// relying on the plugin's built-in default, so an authservice release that
// lands before the traefik image is refreshed cannot leak a new cookie to
// tenants. Mirrors cmd/muvee fwdAllCookieNames (a drift-guard test compares
// the two).
var FwdAuthCookieNames = []string{
	"__Host-muvee_fwd", "__Host-muvee_sso", "__Host-fwd_state", "__Host-fwd_apex_state",
	"__Host-muvee_fwd_signed_out", "__Host-fwd_oauth_redirect", "__Host-fwd_login_hint",
	"muvee_fwd", "muvee_sso", "fwd_state", "fwd_apex_state",
	"muvee_fwd_signed_out", "fwd_oauth_redirect", "fwd_login_hint",
	"muvee_fwd_session", "fwd_oauth_state", "fwd_oauth_host", "muvee_invite_token",
	// Per-sign-in state slots (fwd_state_<hash>, fwd_apex_state_<hash>):
	// a trailing "*" matches every name with that prefix.
	"__Host-fwd_state_*", "fwd_state_*", "__Host-fwd_apex_state_*", "fwd_apex_state_*",
}

// fwdSessionResponseCookies are the subsite session cookies authservice may
// set on a 2xx /verify (sliding renewal) that Traefik must copy onto the
// proxied response: the host-only name, its dev fallback and, while browsers
// still hold it, the legacy base-domain name.
var fwdSessionResponseCookies = []string{"__Host-muvee_fwd", "muvee_fwd", "muvee_fwd_session"}

// projectForwardAuth builds the per-project ForwardAuth middleware pointing
// at verifyURL.
func projectForwardAuth(verifyURL string) *traefikForwardAuth {
	return &traefikForwardAuth{
		Address:                  verifyURL,
		AuthResponseHeaders:      []string{"X-Forwarded-User", "X-Forwarded-User-Name", "X-Forwarded-User-Avatar", "X-Forwarded-User-Provider"},
		TrustForwardHeader:       true,
		AddAuthCookiesToResponse: append([]string(nil), fwdSessionResponseCookies...),
	}
}

// handleTraefikConfig generates a Traefik dynamic configuration for all running deployments.
// Traefik polls this endpoint via its HTTP provider.

// deviceFlowServiceName is the Traefik service name used by all subdomain
// device-flow routers.  It points to the authservice backend.
const deviceFlowServiceName = "muvee-authservice-device"

// addDeviceFlowRouter creates a high-priority router that forwards the whole
// /_oauth namespace on a project subdomain to the authservice, bypassing
// ForwardAuth. This covers the CLI device flow (/_oauth/device/*) as well as
// the client-facing /_oauth/logout and /_oauth/userinfo endpoints documented
// in service-auth-integration.md, so downstream frontends can call them with
// a relative path (same-origin, no CORS) or a full {BASE_DOMAIN} URL.
//
// aud is the audience of the subsite the hosts belong to ("project:<id>", or
// "host:<prefix>" for a project-less tunnel). A per-router headers middleware
// injects it as X-Muvee-Aud, overwriting any client-sent value, so authservice
// knows which project a /_oauth request is for without trusting the request
// (BACKLOG-20261117-007: the code exchange, device flow, request-access and
// userinfo all bind to it).
func addDeviceFlowRouter(cfg *traefikDynamicConfig, routerName string, hosts []string, tls *traefikTLS, aud string) {
	mw := clearAudMiddlewareName
	if aud != "" {
		mw = routerName + "-aud"
		setRequestHeaderMiddleware(cfg, mw, routeAudienceHeader, aud)
	} else {
		ensureClearAudMiddleware(cfg)
	}
	cfg.HTTP.Routers[routerName+"-device-flow"] = traefikRouter{
		Rule:        hostMatchRule(hosts) + " && PathPrefix(`/_oauth`)",
		EntryPoints: []string{"websecure"},
		Service:     deviceFlowServiceName,
		Middlewares: []string{mw},
		TLS:         tls,
		Priority:    200, // higher than bypass (100) and default routers
	}
}

// routeAudienceHeader carries a subsite's audience to authservice on /_oauth
// routes. Must match cmd/muvee routeAudienceHeader.
const routeAudienceHeader = "X-Muvee-Aud"

// clearAudMiddlewareName deletes X-Muvee-Aud on routes to authservice that are
// not a subsite: the central sign-in host and the panel hosts. A client-sent
// value must never reach authservice there.
const clearAudMiddlewareName = "muvee-clear-aud"

func ensureMiddlewares(cfg *traefikDynamicConfig) {
	if cfg.HTTP.Middlewares == nil {
		cfg.HTTP.Middlewares = make(map[string]traefikMiddleware)
	}
}

// setRequestHeaderMiddleware declares a headers middleware that sets (or, for
// an empty value, deletes) one request header.
func setRequestHeaderMiddleware(cfg *traefikDynamicConfig, name, header, value string) {
	ensureMiddlewares(cfg)
	cfg.HTTP.Middlewares[name] = traefikMiddleware{
		Headers: &traefikHeaders{CustomRequestHeaders: map[string]string{header: value}},
	}
}

func ensureClearAudMiddleware(cfg *traefikDynamicConfig) {
	setRequestHeaderMiddleware(cfg, clearAudMiddlewareName, routeAudienceHeader, "")
}

// centralHostRouterName names the /_oauth router of one base domain's central
// sign-in host. Dots are not used in muvee's generated router names.
func centralHostRouterName(base string) string {
	return "muvee-central-oauth-" + strings.ReplaceAll(base, ".", "-")
}

// addCentralOAuthRouters routes /_oauth on every ACME base domain's apex — the
// central sign-in host (FORWARD_AUTH_BASE_URL rebased per base domain; the
// compose templates set it to https://${BASE_DOMAIN}) — to authservice, with
// X-Muvee-Aud cleared. Generated here rather than as compose labels because
// labels cannot be repeated per BASE_DOMAINS entry; for the canonical base it
// overrides the compose label router (same rule, higher priority) so the header
// is cleared there too. Cloudflare Tunnel bases get the equivalent from
// addCFTunnelPanelRouters.
func (s *Server) addCentralOAuthRouters(cfg *traefikDynamicConfig) {
	bases := s.baseDomains
	if len(bases) == 0 && s.baseDomain != "" {
		bases = []string{s.baseDomain}
	}
	added := false
	for _, b := range bases {
		b = domains.NormalizeHost(b)
		if b == "" || s.isCFTunnelHost(b) {
			continue
		}
		cfg.HTTP.Routers[centralHostRouterName(b)] = traefikRouter{
			Rule:        fmt.Sprintf("Host(`%s`) && PathPrefix(`/_oauth`)", b),
			EntryPoints: []string{"websecure"},
			Service:     deviceFlowServiceName,
			Middlewares: []string{clearAudMiddlewareName},
			TLS: &traefikTLS{
				CertResolver: "letsencrypt",
				Domains:      []traefikTLSDomain{{Main: b}},
			},
			Priority: 200,
		}
		added = true
	}
	if added {
		ensureClearAudMiddleware(cfg)
	}
}

// embedBridgeMiddlewareName is the embed-bridge plugin instance declared in
// this HTTP provider (BACKLOG-20261117-007; earlier releases referenced the
// host-mounted embed-bridge@file, whose strip list was the plugin default).
// Appended to every user-facing project router so any HTML page served by a
// muvee-deployed project gets the embed-bridge SDK auto-injected (see
// traefik/plugins-local/.../embed-bridge and docs/embed-bridge.md), and every
// authservice cookie in FwdAuthCookieNames is stripped from the forwarded
// request. Bypass / device-flow / authservice routers are intentionally
// excluded — bypass routers get stripFwdSessionMiddlewareName instead; the
// /_oauth/* device-flow router goes to authservice, which needs the cookies.
const embedBridgeMiddlewareName = "muvee-embed-bridge"

// attachEmbedBridge appends embedBridgeMiddlewareName to the router's
// Middlewares slice unless it's already present, declaring the instance in
// cfg. The slice may be nil when no auth middleware ran (public project), in
// which case we initialise it.
func attachEmbedBridge(cfg *traefikDynamicConfig, router *traefikRouter) {
	ensureMiddlewares(cfg)
	cfg.HTTP.Middlewares[embedBridgeMiddlewareName] = traefikMiddleware{
		Plugin: map[string]map[string]any{"embed-bridge": {
			"scriptPath":   "/_embed-bridge.js",
			"stripCookies": append([]string(nil), FwdAuthCookieNames...),
		}},
	}
	for _, m := range router.Middlewares {
		if m == embedBridgeMiddlewareName {
			return
		}
	}
	router.Middlewares = append(router.Middlewares, embedBridgeMiddlewareName)
}

// stripFwdSessionMiddlewareName is a strip-only embed-bridge instance that
// removes every authservice cookie (FwdAuthCookieNames) from requests before
// they reach a project upstream. Project routers get the same stripping from
// embedBridgeMiddlewareName; bypass routers skip ForwardAuth and the SDK, so
// they get this instance instead. It is declared here in the HTTP provider
// rather than in dynamic.yml because dynamic.yml was host-mounted and not
// refreshed by image upgrades (BACKLOG-20261117-003); it ships in the
// muvee-traefik image since BACKLOG-20261220-001, but stacks not yet migrated
// still mount a host copy.
const stripFwdSessionMiddlewareName = "muvee-strip-fwd-session"

// ensureStripFwdSessionMiddleware declares stripFwdSessionMiddlewareName in cfg.
// Only called when a router references it, so configs without bypass routers
// stay byte-identical.
func ensureStripFwdSessionMiddleware(cfg *traefikDynamicConfig) {
	ensureMiddlewares(cfg)
	cfg.HTTP.Middlewares[stripFwdSessionMiddlewareName] = traefikMiddleware{
		Plugin: map[string]map[string]any{"embed-bridge": {
			"stripOnly":    true,
			"stripCookies": append([]string(nil), FwdAuthCookieNames...),
		}},
	}
}

// stripUserHeadersMiddlewareName is a Traefik headers middleware that deletes
// every X-Forwarded-User* identity header a client sent, plus the other
// request headers a tenant might trust but no hop in front of it writes
// (edgeForgedHeaders, '_' spellings of traefikWrittenHeaders). It runs first
// on every router that reaches a tenant (projects, aliases, bypass paths,
// tunnels, domain-only placeholders):
//
//   - routes without ForwardAuth (bypass paths, public projects) would
//     otherwise forward a client-sent identity verbatim;
//   - ForwardAuth only replaces the headers in its authResponseHeaders, so any
//     other X-Forwarded-User-* name would pass through. On those routes
//     ForwardAuth runs after this middleware and writes the platform values
//     back, which is also what embed-bridge's accountMarkable relies on.
//
// Built-in Traefik middleware declared here in the HTTP provider, not in the
// embed-bridge plugin (host-mounted on some installs and not refreshed by
// releases) or traefik/dynamic.yml (control plane only; host-mounted on
// stacks not yet migrated to the image-shipped copy, BACKLOG-20261220-001).
const stripUserHeadersMiddlewareName = "muvee-strip-user-headers"

// forwardedUserHeaders is the identity header set muvee hands a tenant
// (projectForwardAuth's authResponseHeaders, applyForwardedUserHeaders) plus
// X-Forwarded-User-Id, which earlier authservice releases emitted.
var forwardedUserHeaders = []string{
	"X-Forwarded-User",
	"X-Forwarded-User-Id",
	"X-Forwarded-User-Name",
	"X-Forwarded-User-Avatar",
	"X-Forwarded-User-Provider",
}

// edgeForgedHeaders are request headers a tenant framework may trust that no
// hop in front of a tenant writes on the public entrypoints: muvee sets the
// caller headers only on the mesh gateway (which reaches the container
// directly, not through Traefik), and Traefik neither sets nor strips the
// rest. Any copy arriving at the edge is therefore a client forgery, so every
// '-'/'_' spelling — the canonical one included — is deleted:
//
//   - X-Muvee-Caller-*: the mesh caller identity tenants authorise on
//     (docs/docs/project-mesh.md). X-Muvee-Caller-Id is not emitted by muvee
//     but is the obvious guess for the id header, so it goes too;
//   - Forwarded (RFC 7239): Rack 3, Spring and others take host/proto/for
//     from it;
//   - X-Original-Url / X-Rewrite-Url: IIS and Symfony path overrides;
//   - X-Forwarded-Ssl / -Scheme, X-Url-Scheme, Front-End-Https: Rack/Rails
//     scheme hints.
var edgeForgedHeaders = []string{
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

// traefikWrittenHeaders are set by Traefik itself (entrypoint forwardedHeaders
// or the reverse proxy) before any router middleware runs. Only their '_'
// spellings are client forgeries: deleting the canonical name in a headers
// middleware deletes Traefik's own value, and nothing writes it back (measured
// on muvee-traefik, wiki muvee/auth/forwarded-user-header-spoofing §11.2).
// strip_user_headers_test guards against a canonical name slipping in.
var traefikWrittenHeaders = []string{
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

// headerSpellings expands base into every spelling with each '-' written as
// '-' or '_' (2^dashes names, base itself first). Go and Traefik keep
// X_Forwarded_User as its own key (X_forwarded_user), so deleting the
// canonical name misses it, but WSGI/CGI and Rack fold '-' and '_' into the
// same HTTP_X_FORWARDED_USER and hand the tenant the spoofed value (puma,
// gunicorn < 22, wsgiref, a2wsgi). Letter case needs no expansion: Traefik's
// headers middleware deletes an empty-valued key with req.Header.Del, which
// canonicalises it exactly as the incoming header name was (covered by the
// real-Traefik regression, not by unit tests).
func headerSpellings(base string) []string {
	spellings := []string{""}
	for i, part := range strings.Split(base, "-") {
		if i == 0 {
			spellings[0] = part
			continue
		}
		next := make([]string, 0, 2*len(spellings))
		for _, s := range spellings {
			next = append(next, s+"-"+part, s+"_"+part)
		}
		spellings = next
	}
	return spellings
}

// forwardedUserHeaderSpellings is every '-'/'_' spelling of
// forwardedUserHeaders (36 names).
func forwardedUserHeaderSpellings() []string {
	var out []string
	for _, base := range forwardedUserHeaders {
		out = append(out, headerSpellings(base)...)
	}
	return out
}

// edgeStripHeaders is the key set of stripUserHeadersMiddlewareName: every
// spelling of forwardedUserHeaders and edgeForgedHeaders, and only the
// non-canonical spellings of traefikWrittenHeaders.
func edgeStripHeaders() []string {
	out := forwardedUserHeaderSpellings()
	for _, base := range edgeForgedHeaders {
		out = append(out, headerSpellings(base)...)
	}
	for _, base := range traefikWrittenHeaders {
		out = append(out, headerSpellings(base)[1:]...)
	}
	return out
}

// ensureStripUserHeadersMiddleware declares stripUserHeadersMiddlewareName in
// cfg. An empty customRequestHeaders value deletes the header.
func ensureStripUserHeadersMiddleware(cfg *traefikDynamicConfig) {
	ensureMiddlewares(cfg)
	spellings := edgeStripHeaders()
	hdrs := make(map[string]string, len(spellings))
	for _, h := range spellings {
		hdrs[h] = ""
	}
	cfg.HTTP.Middlewares[stripUserHeadersMiddlewareName] = traefikMiddleware{
		Headers: &traefikHeaders{CustomRequestHeaders: hdrs},
	}
}

// prependStripUserHeaders puts stripUserHeadersMiddlewareName at the front of
// the router's chain (ahead of ForwardAuth and embed-bridge), exactly once,
// declaring the middleware in cfg.
func prependStripUserHeaders(cfg *traefikDynamicConfig, router *traefikRouter) {
	ensureStripUserHeadersMiddleware(cfg)
	chain := []string{stripUserHeadersMiddlewareName}
	for _, m := range router.Middlewares {
		if m != stripUserHeadersMiddlewareName {
			chain = append(chain, m)
		}
	}
	router.Middlewares = chain
}

// addBypassRouters creates higher-priority Traefik routers that skip ForwardAuth
// for the given newline-separated bypass paths. They still strip the muvee
// session cookie so a public path cannot harvest it, and strip client-sent
// X-Forwarded-User* headers since no ForwardAuth runs to replace them.
//
// routerName only prefixes the generated router names; serviceName is the
// backend they route to. They differ for custom-domain aliases, whose routers
// are named "<prefix>-alias-N" but share the project service "<prefix>"
// (BUG-20261117-001: passing the alias router name as the service produced
// routers pointing at a service that does not exist).
func addBypassRouters(cfg *traefikDynamicConfig, routerName, serviceName string, hosts []string, tls *traefikTLS, bypassPaths string) {
	hostRule := hostMatchRule(hosts)
	for i, raw := range strings.Split(bypassPaths, "\n") {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if !validBypassPath(p) {
			// Rows saved before validation existed; never splice them into a rule.
			log.Printf("traefik: skipping invalid auth_bypass_paths entry %q on router %s", p, routerName)
			continue
		}
		var pathRule string
		if strings.HasSuffix(p, "*") {
			pathRule = fmt.Sprintf("PathPrefix(`%s`)", strings.TrimSuffix(p, "*"))
		} else {
			pathRule = fmt.Sprintf("Path(`%s`)", p)
		}
		bypassName := fmt.Sprintf("%s-bypass-%d", routerName, i)
		ensureStripUserHeadersMiddleware(cfg)
		ensureStripFwdSessionMiddleware(cfg)
		cfg.HTTP.Routers[bypassName] = traefikRouter{
			Rule:        hostRule + " && " + pathRule,
			EntryPoints: []string{"websecure"},
			Service:     serviceName,
			Middlewares: []string{stripUserHeadersMiddlewareName, stripFwdSessionMiddlewareName},
			TLS:         tls,
			Priority:    100,
		}
	}
}

// hostsForPrefix returns prefix.<base> for every configured platform base
// domain (canonical first), so a project/tunnel prefix is served under each
// apex muvee runs on. Falls back to the canonical baseDomain when no
// BASE_DOMAINS list is configured, keeping single-domain deployments identical.
func (s *Server) hostsForPrefix(prefix string) []string {
	bases := s.baseDomains
	if len(bases) == 0 {
		bases = []string{s.baseDomain}
	}
	out := make([]string, 0, len(bases))
	for _, b := range bases {
		out = append(out, prefix+"."+b)
	}
	return out
}

// hostMatchRule builds a Traefik host-match expression covering every host.
// One host renders as a bare Host(`a`) (unchanged from the single-domain era);
// several render as a parenthesised OR so the expression still composes with a
// trailing `&& PathPrefix(...)` clause.
func hostMatchRule(hosts []string) string {
	parts := make([]string, len(hosts))
	for i, h := range hosts {
		parts[i] = fmt.Sprintf("Host(`%s`)", h)
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return "(" + strings.Join(parts, " || ") + ")"
}

// pruneEmpty drops sections and maps that are empty.
//
// This is not cosmetic. Traefik's HTTP provider refuses to decode a document
// containing an empty map — `{"http":{"routers":{},"services":{}}}` fails with
// "routers cannot be a standalone element", and it rejects the **whole**
// configuration, not just that section. So one empty map takes every project's
// routing down with it.
//
// Verified against traefik:v3.6.1 on 2026-09-01 by feeding a live instance each
// shape over the HTTP provider: `{}`, an omitted section, and a section with
// only non-empty maps are all accepted; `"http":{}`, `"routers":{}` and
// `"services":{}` are each rejected.
//
// muvee has always emitted both `routers` and `services` unconditionally; the
// bug never fired in practice only because a server with at least one running
// deployment never has empty maps. A brand-new install does.
func (c *traefikDynamicConfig) pruneEmpty() {
	if c.HTTP != nil && len(c.HTTP.Routers) == 0 && len(c.HTTP.Services) == 0 && len(c.HTTP.Middlewares) == 0 {
		c.HTTP = nil
	}
	if c.TCP != nil && len(c.TCP.Routers) == 0 && len(c.TCP.Services) == 0 {
		c.TCP = nil
	}
}

// sniMatchRule is hostMatchRule's TCP counterpart. TCP routers match on the
// TLS SNI rather than the HTTP Host header, so the matcher name differs even
// though the shape is identical.
func sniMatchRule(hosts []string) string {
	parts := make([]string, len(hosts))
	for i, h := range hosts {
		parts[i] = fmt.Sprintf("HostSNI(`%s`)", h)
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return "(" + strings.Join(parts, " || ") + ")"
}

// addTCPRoute registers the SNI-matched TCP router for one deployment: it
// terminates TLS, or forwards the stream untouched when the project asked for
// passthrough. Returns false when the project has no TCP route configured.
//
// The backend port is **not** managed by muvee: the project publishes it in
// its own compose file. So this only fires for a deployment that is already
// running; if the container never published that port the route simply fails
// to connect, which is a far louder failure than silently mis-routing.
func (s *Server) addTCPRoute(cfg *traefikDynamicConfig, dep *store.RunningDeploymentInfo) bool {
	if dep.TCPDomainPrefix == "" || dep.TCPHostPort == nil || *dep.TCPHostPort <= 0 {
		return false
	}
	if cfg.TCP == nil {
		cfg.TCP = &traefikTCP{
			Routers:  make(map[string]traefikTCPRouter),
			Services: make(map[string]traefikTCPService),
		}
	}
	hosts := s.hostsForPrefix(dep.TCPDomainPrefix)
	name := dep.TCPDomainPrefix + "-tcp"
	tls := &traefikTLS{
		CertResolver: "letsencrypt",
		Domains:      tlsDomainsFor(hosts),
	}
	if dep.TCPTLSPassthrough {
		tls = &traefikTLS{Passthrough: true}
	}
	cfg.TCP.Routers[name] = traefikTCPRouter{
		Rule:        sniMatchRule(hosts),
		EntryPoints: []string{"websecure"},
		Service:     name,
		TLS:         tls,
	}
	cfg.TCP.Services[name] = traefikTCPService{
		LoadBalancer: traefikTCPLB{
			Servers: []traefikTCPServer{{
				Address: fmt.Sprintf("%s:%d", dep.HostIP, *dep.TCPHostPort),
			}},
		},
	}
	return true
}

// tlsDomainsFor lists one cert entry per host. There is no wildcard for the
// extra base domains, so every project subdomain gets its own HTTP-01 cert.
func tlsDomainsFor(hosts []string) []traefikTLSDomain {
	out := make([]traefikTLSDomain, len(hosts))
	for i, h := range hosts {
		out[i] = traefikTLSDomain{Main: h}
	}
	return out
}

func (s *Server) handleTraefikConfig(w http.ResponseWriter, r *http.Request) {
	// Refresh the domain_only cache on every Traefik poll so TunnelAwareHandler
	// picks up newly created or deleted reservations without a restart.
	s.refreshDomainOnlyCache(r.Context())

	deployments, err := s.store.GetRunningDeployments(r.Context())
	if err != nil {
		jsonErr(w, err, 500)
		return
	}

	cfg := traefikDynamicConfig{
		HTTP: &traefikHTTP{
			Routers:  make(map[string]traefikRouter),
			Services: make(map[string]traefikService),
		},
	}

	// Shared backend for device-flow routers on project subdomains.
	cfg.HTTP.Services[deviceFlowServiceName] = traefikService{
		LoadBalancer: traefikLB{
			Servers: []traefikServer{{URL: s.authServiceURL}},
		},
	}

	// Pre-fetch every project alias once and group by owning project so each
	// deployment loop iteration can emit its alias routers without an extra DB
	// roundtrip.
	allAliases, err := s.store.ListAllProjectAliases(r.Context())
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	aliasesByProject := make(map[uuid.UUID][]*store.ProjectAlias, len(allAliases))
	for _, a := range allAliases {
		aliasesByProject[a.ProjectID] = append(aliasesByProject[a.ProjectID], a)
	}

	for _, dep := range deployments {
		name := dep.DomainPrefix
		hosts := s.hostsForPrefix(dep.DomainPrefix)
		backendURL := fmt.Sprintf("http://%s:%d", dep.HostIP, dep.HostPort)

		// Optional TCP route on its own hostname (migration 051). Independent
		// of everything below — a project can have both, and the TCP one does
		// not touch the HTTP routers.
		s.addTCPRoute(&cfg, dep)

		// HTTPS router. The web (port 80) entrypoint in traefik.yml already has a
		// global HTTP→HTTPS redirect, so we only need the HTTPS router here.
		// Generating a separate HTTP router that references redirect-to-https@file
		// (a cross-provider middleware) can cause Traefik to reject the entire HTTP
		// provider config when the cross-provider reference can't be resolved.
		// Under multi-domain the single router matches the prefix under every
		// configured base domain and requests one HTTP-01 cert per host.
		httpsRouter := traefikRouter{
			Rule:        hostMatchRule(hosts),
			EntryPoints: []string{"websecure"},
			Service:     name,
			TLS: &traefikTLS{
				CertResolver: "letsencrypt",
				Domains:      tlsDomainsFor(hosts),
			},
		}

		// Per-project ForwardAuth middleware. Required when:
		//   - dep.AuthRequired is set (legacy "any logged-in user" gate), OR
		//   - access_mode == private (per-project allow-list), so authservice
		//     can call back into /api/internal/access/check.
		needsForwardAuth := dep.AuthRequired || dep.AccessMode == store.ProjectAccessModePrivate
		if needsForwardAuth {
			if cfg.HTTP.Middlewares == nil {
				cfg.HTTP.Middlewares = make(map[string]traefikMiddleware)
			}
			mwName := name + "-auth"
			verifyURL := fmt.Sprintf("%s/verify?project_id=%s", s.authServiceURL, dep.ProjectID)
			if dep.AuthAllowedDomains != "" {
				verifyURL += "&domains=" + dep.AuthAllowedDomains
			}
			cfg.HTTP.Middlewares[mwName] = traefikMiddleware{
				ForwardAuth: projectForwardAuth(verifyURL),
			}
			httpsRouter.Middlewares = []string{mwName}

			// Auth bypass paths: create higher-priority routers that skip ForwardAuth.
			if dep.AuthBypassPaths != "" {
				addBypassRouters(&cfg, name, name, hosts, httpsRouter.TLS, dep.AuthBypassPaths)
			}
		}

		// Expose the /_oauth/* namespace on EVERY project subdomain so the
		// @muvee/auth SDK can call /_oauth/providers, /_oauth/login-token,
		// /_oauth/userinfo, etc. relative to the project host. Public projects
		// without ForwardAuth need this just as much — without it Traefik
		// falls through to the project's own backend (e.g. an nginx SPA), the
		// SDK sees HTML instead of JSON, and sign-in is broken.
		projectAud := "project:" + dep.ProjectID.String()
		addDeviceFlowRouter(&cfg, name, hosts, httpsRouter.TLS, projectAud)

		prependStripUserHeaders(&cfg, &httpsRouter)
		attachEmbedBridge(&cfg, &httpsRouter)
		cfg.HTTP.Routers[name] = httpsRouter
		cfg.HTTP.Services[name] = traefikService{
			LoadBalancer: traefikLB{
				Servers: []traefikServer{{URL: backendURL}},
			},
		}

		// Emit one extra router per custom-domain alias attached to this
		// deployment's project. Aliases share the project's backend service
		// (defined above) and forward-auth middleware (mwName, defined inside
		// the needsForwardAuth block — captured here by reading the primary
		// router's Middlewares slice so we apply the same auth chain).
		for i, a := range aliasesByProject[dep.ProjectID] {
			// A base-domain apex is the central sign-in host
			// (BACKLOG-20261117-007) and is never routed to a tenant, even if
			// a legacy row registered it as an alias.
			if s.isBaseDomainApex(a.Host) {
				continue
			}
			aliasName := fmt.Sprintf("%s-alias-%d", name, i)
			aliasTLS := &traefikTLS{
				CertResolver: "letsencrypt",
				Domains:      []traefikTLSDomain{{Main: a.Host}},
			}
			aliasRouter := traefikRouter{
				Rule:        fmt.Sprintf("Host(`%s`)", a.Host),
				EntryPoints: []string{"websecure"},
				Service:     name,
				TLS:         aliasTLS,
				Middlewares: append([]string(nil), httpsRouter.Middlewares...),
			}
			if needsForwardAuth && dep.AuthBypassPaths != "" {
				addBypassRouters(&cfg, aliasName, name, []string{a.Host}, aliasTLS, dep.AuthBypassPaths)
			}
			addDeviceFlowRouter(&cfg, aliasName, []string{a.Host}, aliasTLS, projectAud)
			// httpsRouter already had the user-header strip and embed-bridge
			// attached above; aliasRouter inherited both via the Middlewares
			// copy, so no need to attach again.
			cfg.HTTP.Routers[aliasName] = aliasRouter
		}
	}

	// Append active tunnel routes. Each tunnel domain routes back to this server
	// so that handleTunnelTraffic can forward traffic through the WebSocket.
	if s.tunnelBackendURL != "" {
		// Pre-fetch domain-only projects so we can look up auth settings for
		// project-scoped tunnels and for offline placeholder routes.
		domainOnly, _ := s.store.ListDomainOnlyProjects(r.Context())
		domainOnlyByPrefix := make(map[string]*store.Project, len(domainOnly))
		for _, p := range domainOnly {
			domainOnlyByPrefix[p.DomainPrefix] = p
		}

		for _, t := range s.tunnels.activeTunnels() {
			name := "tunnel-" + t.Domain
			hosts := s.hostsForPrefix(t.Domain)

			router := traefikRouter{
				Rule:        hostMatchRule(hosts),
				EntryPoints: []string{"websecure"},
				Service:     name,
				TLS: &traefikTLS{
					CertResolver: "letsencrypt",
					Domains:      tlsDomainsFor(hosts),
				},
			}

			// Per-tunnel ForwardAuth middleware. Triggered by the bound
			// domain_only project's auth_required OR access_mode=private; falls
			// back to the live tunnel's auth_required when no project is bound.
			proj, hasProj := domainOnlyByPrefix[t.Domain]
			needsForwardAuth := t.AuthRequired || (hasProj && proj.AccessMode == store.ProjectAccessModePrivate)
			if needsForwardAuth {
				if cfg.HTTP.Middlewares == nil {
					cfg.HTTP.Middlewares = make(map[string]traefikMiddleware)
				}
				mwName := name + "-auth"
				verifyURL := fmt.Sprintf("%s/verify", s.authServiceURL)
				if hasProj {
					verifyURL += "?project_id=" + proj.ID.String()
					if proj.AuthAllowedDomains != "" {
						verifyURL += "&domains=" + proj.AuthAllowedDomains
					}
				} else {
					// A project-less tunnel is its own audience
					// (BACKLOG-20261117-007): fixed here, never taken from the
					// client-controlled X-Forwarded-Host.
					verifyURL += "?tunnel_host=" + url.QueryEscape(t.Domain)
				}
				cfg.HTTP.Middlewares[mwName] = traefikMiddleware{
					ForwardAuth: projectForwardAuth(verifyURL),
				}
				router.Middlewares = []string{mwName}

				// Auth bypass paths from the bound domain_only project.
				if hasProj && proj.AuthBypassPaths != "" {
					addBypassRouters(&cfg, name, name, hosts, router.TLS, proj.AuthBypassPaths)
				}
			}

			// /_oauth/* always routes to authservice — applies even to
			// public, no-auth tunnels so the SDK can call /_oauth/providers
			// etc. from a project's frontend.
			tunnelAud := "host:" + t.Domain
			if hasProj {
				tunnelAud = "project:" + proj.ID.String()
			}
			addDeviceFlowRouter(&cfg, name, hosts, router.TLS, tunnelAud)

			prependStripUserHeaders(&cfg, &router)
			attachEmbedBridge(&cfg, &router)
			cfg.HTTP.Routers[name] = router
			cfg.HTTP.Services[name] = traefikService{
				LoadBalancer: traefikLB{
					Servers: []traefikServer{{URL: s.tunnelBackendURL}},
				},
			}
		}

		// Domain-only projects: emit a stable route for every reserved prefix
		// regardless of whether a tunnel is currently connected. Traefik forwards
		// the request to this server, where handleTunnelTraffic either proxies
		// through the live tunnel or renders the offline placeholder.
		for _, p := range domainOnly {
			name := "domain-" + p.DomainPrefix
			// Skip if a deployment or live-tunnel router already owns this prefix
			// (a domain_only prefix cannot collide with a deployment prefix because
			// domain_prefix is globally unique, but an active tunnel_t-* entry
			// would not collide either; this guard is just belt-and-suspenders).
			if _, exists := cfg.HTTP.Routers[p.DomainPrefix]; exists {
				continue
			}
			if _, exists := cfg.HTTP.Routers["tunnel-"+p.DomainPrefix]; exists {
				continue
			}
			hosts := s.hostsForPrefix(p.DomainPrefix)

			domainRouter := traefikRouter{
				Rule:        hostMatchRule(hosts),
				EntryPoints: []string{"websecure"},
				Service:     name,
				TLS: &traefikTLS{
					CertResolver: "letsencrypt",
					Domains:      tlsDomainsFor(hosts),
				},
			}

			// Apply auth + bypass paths for domain-only projects (offline placeholder).
			if p.AuthRequired || p.AccessMode == store.ProjectAccessModePrivate {
				if cfg.HTTP.Middlewares == nil {
					cfg.HTTP.Middlewares = make(map[string]traefikMiddleware)
				}
				mwName := name + "-auth"
				verifyURL := fmt.Sprintf("%s/verify?project_id=%s", s.authServiceURL, p.ID)
				if p.AuthAllowedDomains != "" {
					verifyURL += "&domains=" + p.AuthAllowedDomains
				}
				cfg.HTTP.Middlewares[mwName] = traefikMiddleware{
					ForwardAuth: projectForwardAuth(verifyURL),
				}
				domainRouter.Middlewares = []string{mwName}

				if p.AuthBypassPaths != "" {
					addBypassRouters(&cfg, name, name, hosts, domainRouter.TLS, p.AuthBypassPaths)
				}
			}

			// /_oauth/* always routes to authservice — public domain-only
			// projects with a connected tunnel still need it for SDK calls.
			addDeviceFlowRouter(&cfg, name, hosts, domainRouter.TLS, "project:"+p.ID.String())

			prependStripUserHeaders(&cfg, &domainRouter)
			attachEmbedBridge(&cfg, &domainRouter)
			cfg.HTTP.Routers[name] = domainRouter
			cfg.HTTP.Services[name] = traefikService{
				LoadBalancer: traefikLB{
					Servers: []traefikServer{{URL: s.tunnelBackendURL}},
				},
			}
		}
	}

	// /_oauth on each base domain's central sign-in host (X-Muvee-Aud cleared).
	s.addCentralOAuthRouters(&cfg)

	// Hosts under CF_TUNNEL_DOMAINS move to the cftunnel entrypoint — see cftunnel.go.
	s.applyCFTunnelDomains(&cfg)

	// Empty maps make Traefik reject the entire document — see pruneEmpty.
	cfg.pruneEmpty()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(cfg)
}

// ─── Project Proxy ───────────────────────────────────────────────────────────

// applyForwardedUserHeaders overwrites the full X-Forwarded-User-* header set
// with the authenticated user's identity, mirroring the AuthResponseHeaders that
// Traefik ForwardAuth injects. It must Set/Del every header in the set (not just
// X-Forwarded-User) so a caller cannot smuggle a spoofed name/avatar/provider
// through `projects curl -H`.
// platformCookieNames are cookies the panel sets on its own origin. They must
// never be forwarded to tenant containers (muvee_session is a full platform
// login).
var platformCookieNames = map[string]bool{
	"muvee_session":             true,
	"oauth_state":               true,
	"muvee_invite_token":        true,
	"muvee_post_login_redirect": true,
}

// stripPlatformCookies rewrites the Cookie header without platform cookies,
// keeping any cookies the project itself set under its proxy path.
func stripPlatformCookies(h http.Header) {
	req := &http.Request{Header: h}
	var kept []string
	for _, c := range req.Cookies() {
		if !platformCookieNames[c.Name] {
			kept = append(kept, c.Name+"="+c.Value)
		}
	}
	h.Del("Cookie")
	if len(kept) > 0 {
		h.Set("Cookie", strings.Join(kept, "; "))
	}
}

// cliProxyAnySpelling (canonical form) are deleted on the CLI proxy in every
// '-'/'_' spelling: edgeForgedHeaders, plus the X-Forwarded-* that Traefik
// never writes for a backend (Prefix, Uri, Method), so any copy is a client's.
//
// The rest of traefikWrittenHeaders lose only their '_' spellings: the CLI
// proxy request itself reaches muvee-server through Traefik's websecure (or
// panel_cf) router, whose entrypoint drops client copies and writes its own
// X-Forwarded-Host/Proto/For/Port/Server and X-Real-Ip. Deleting those would
// lose X-Forwarded-Proto: https (force-SSL tenants then redirect) and the real
// client address the ReverseProxy appends to X-Forwarded-For.
var cliProxyAnySpelling = func() map[string]bool {
	m := map[string]bool{}
	for _, h := range append(append([]string(nil), edgeForgedHeaders...), "X-Forwarded-Prefix", "X-Forwarded-Uri", "X-Forwarded-Method") {
		m[http.CanonicalHeaderKey(h)] = true
	}
	return m
}()

var cliProxyUnderscoreOnly = func() map[string]bool {
	m := map[string]bool{}
	for _, h := range traefikWrittenHeaders {
		if c := http.CanonicalHeaderKey(h); !cliProxyAnySpelling[c] {
			m[c] = true
		}
	}
	return m
}()

// stripCLIProxyForgeries deletes, matching '_' as '-' like the mesh gateway's
// stripIdentityHeaders, every X-Forwarded-User* and X-Muvee-Caller-* header,
// every cliProxyAnySpelling header, and the '_' spellings of
// cliProxyUnderscoreOnly.
func stripCLIProxyForgeries(h http.Header) {
	for k := range h {
		ck := http.CanonicalHeaderKey(strings.ReplaceAll(k, "_", "-"))
		if strings.HasPrefix(ck, "X-Forwarded-User") || strings.HasPrefix(ck, "X-Muvee-Caller-") || cliProxyAnySpelling[ck] ||
			(cliProxyUnderscoreOnly[ck] && strings.Contains(k, "_")) {
			delete(h, k)
		}
	}
}

func applyForwardedUserHeaders(h http.Header, user *store.User) {
	// auth.ASCIIHeaderValue, not the raw value: a non-ASCII display name is
	// deprecated obs-text that a strict upstream rejects at the parser, killing
	// the whole request. Same guard as the forward-auth path.
	//
	// Drop every client-sent header muvee owns or a tenant might trust first,
	// in every '-'/'_' spelling: `projects curl -H X_Forwarded_User:…` lands
	// under a key Set never touches, which WSGI/Rack tenants read as the
	// identity (see headerSpellings).
	stripCLIProxyForgeries(h)
	h.Set("X-Forwarded-User", auth.ASCIIHeaderValue(user.Email))
	h.Set("X-Forwarded-User-Name", auth.ASCIIHeaderValue(user.Name))
	h.Set("X-Forwarded-User-Avatar", auth.ASCIIHeaderValue(user.AvatarURL))
	// The CLI proxy authenticates by API token, not an OAuth provider, so there
	// is no provider to forward — delete any client-supplied value.
	h.Del("X-Forwarded-User-Provider")
	// muvee hands tenants no user-id header (Traefik strips it too); a
	// client-supplied one must not reach the container.
	h.Del("X-Forwarded-User-Id")
}

// handleProjectProxy reverse-proxies requests to the running container of a project.
// The authenticated user's email is injected as X-Forwarded-User so the container
// sees the same identity as it would through Traefik ForwardAuth.
// Route: /api/projects/{id}/proxy/*
//
// Only "Bearer " callers (muveectl curl / port-forward) are served. The
// response is tenant content on the console origin: were the session cookie
// accepted, a browser that opened this URL — directly, via a same-site iframe
// or a redirect — would run tenant JavaScript same-origin with the console
// and let it mint tokens as the viewer (BUG-20261123-001).
func (s *Server) handleProjectProxy(w http.ResponseWriter, r *http.Request) {
	if !hasBearer(r) {
		http.Error(w, "project proxy requires a Bearer token (muveectl)", http.StatusUnauthorized)
		return
	}
	projectID, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, projectID, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 404)
		return
	}

	dep, err := s.store.GetRunningDeploymentByProject(r.Context(), projectID)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	if dep == nil {
		jsonErr(w, fmt.Errorf("no running deployment for this project"), 404)
		return
	}

	backendURL, _ := url.Parse(fmt.Sprintf("http://%s:%d", dep.HostIP, dep.HostPort))

	proxy := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			req.URL.Scheme = backendURL.Scheme
			req.URL.Host = backendURL.Host
			// Strip the /api/projects/{id}/proxy prefix to get the path the container expects.
			prefix := "/api/projects/" + chi.URLParam(r, "id") + "/proxy"
			req.URL.Path = strings.TrimPrefix(req.URL.Path, prefix)
			if req.URL.Path == "" {
				req.URL.Path = "/"
			}
			req.URL.RawQuery = r.URL.RawQuery
			req.Host = backendURL.Host
			// Inject authenticated user identity (overwrites any client-supplied
			// X-Forwarded-User-* headers so they cannot be spoofed via curl -H).
			applyForwardedUserHeaders(req.Header, user)
			// Remove Authorization header so the API token is not leaked to the container.
			req.Header.Del("Authorization")
			// The proxy runs on the panel origin, so the browser attaches the
			// panel session cookie; never hand it to tenant code.
			stripPlatformCookies(req.Header)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("proxy error (project %s): %v", projectID, err)
			jsonErr(w, fmt.Errorf("proxy error: %v", err), 502)
		},
	}
	proxy.ServeHTTP(w, r)
}

// TunnelAwareHandler wraps an http.Handler so that requests whose Host header
// matches a registered tunnel domain (t-*.baseDomain) are forwarded through the
// tunnel WebSocket instead of being served by the normal application handler.
func (s *Server) TunnelAwareHandler(inner http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.isTunnelRequest(r) {
			s.handleTunnelTraffic(w, r)
			return
		}
		inner.ServeHTTP(w, r)
	})
}

// ─── Authorization ──────────────────────────────────────────────────────────

// accessMode reads the current AccessMode from system_settings, defaulting to
// Open when unset / unreadable so a misconfigured DB does not lock everyone out.
func (s *Server) accessMode(ctx context.Context) store.AccessMode {
	v, err := s.store.GetSetting(ctx, "access_mode")
	if err != nil || v == "" {
		return store.AccessModeOpen
	}
	switch store.AccessMode(v) {
	case store.AccessModeOpen, store.AccessModeInvite, store.AccessModeRequest:
		return store.AccessMode(v)
	}
	return store.AccessModeOpen
}

// isUserAuthorized checks whether the request's caller is authorized to
// perform write operations on the muvee platform. Platform admins always
// pass. Otherwise the access_mode determines the gate:
//   - open: every platform member is authorized.
//   - invite / request: gated on platform_members.authorized.
//
// Identity-only callers (came in through subdomain auth and never crossed
// over to the muvee admin plane) are never authorized.
func (s *Server) isUserAuthorized(ctx context.Context) bool {
	role := auth.PlatformRoleFromCtx(ctx)
	if role == store.UserRoleAdmin {
		return true
	}
	if role == "" {
		// Identity-only — not a platform member, no platform writes.
		return false
	}
	if s.accessMode(ctx) == store.AccessModeOpen {
		return true
	}
	return auth.PlatformAuthorizedFromCtx(ctx)
}

// requireAuthorized wraps a handler and returns 403 if the user is not authorized.
func (s *Server) requireAuthorized(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isUserAuthorized(r.Context()) {
			jsonErr(w, fmt.Errorf("publishing authorization required"), http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

func (s *Server) handleAuthorizationStatus(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromCtx(r.Context())
	mode := s.accessMode(r.Context())
	platformRole := auth.PlatformRoleFromCtx(r.Context())

	type statusResponse struct {
		AccessMode store.AccessMode            `json:"access_mode"`
		Authorized bool                        `json:"authorized"`
		Request    *store.AuthorizationRequest `json:"request,omitempty"`
	}

	resp := statusResponse{
		AccessMode: mode,
		Authorized: s.isUserAuthorized(r.Context()),
	}

	// Only the request flow has a per-user pending record to surface, and
	// only for non-admin platform members (admins are unconditionally
	// authorized).
	if mode == store.AccessModeRequest && platformRole != store.UserRoleAdmin {
		req, _ := s.store.GetAuthorizationRequestByUser(r.Context(), user.ID)
		resp.Request = req
	}
	jsonOK(w, resp)
}

func (s *Server) handleCreateAuthorizationRequest(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromCtx(r.Context())
	if auth.PlatformRoleFromCtx(r.Context()) == store.UserRoleAdmin {
		jsonErr(w, fmt.Errorf("admins are always authorized"), http.StatusBadRequest)
		return
	}
	if s.accessMode(r.Context()) != store.AccessModeRequest {
		jsonErr(w, fmt.Errorf("requesting access is only available in request mode"), http.StatusBadRequest)
		return
	}
	if auth.PlatformAuthorizedFromCtx(r.Context()) {
		jsonErr(w, fmt.Errorf("already authorized"), http.StatusBadRequest)
		return
	}
	// Check for existing pending request
	existing, _ := s.store.GetAuthorizationRequestByUser(r.Context(), user.ID)
	if existing != nil && existing.Status == store.AuthRequestPending {
		jsonErr(w, fmt.Errorf("request already pending"), http.StatusConflict)
		return
	}
	req, err := s.store.CreateAuthorizationRequest(r.Context(), user.ID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, req)
}

func (s *Server) handleListAuthorizationRequests(w http.ResponseWriter, r *http.Request) {
	requests, err := s.store.ListPendingAuthorizationRequests(r.Context())
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, requests)
}

func (s *Server) handleApproveAuthorizationRequest(w http.ResponseWriter, r *http.Request) {
	reqID, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	admin := auth.UserFromCtx(r.Context())
	if err := s.store.ApproveAuthorizationRequest(r.Context(), reqID, admin.ID); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]string{"status": "approved"})
}

func (s *Server) handleRejectAuthorizationRequest(w http.ResponseWriter, r *http.Request) {
	reqID, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	admin := auth.UserFromCtx(r.Context())
	if err := s.store.RejectAuthorizationRequest(r.Context(), reqID, admin.ID); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]string{"status": "rejected"})
}

// ─── Helpers ─────────────────────────────────────────────────────────────────

func jsonOK(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func jsonErr(w http.ResponseWriter, err error, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	msg := http.StatusText(code)
	if err != nil {
		msg = err.Error()
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func mustParseUUID(s string) uuid.UUID {
	id, _ := uuid.Parse(s)
	return id
}

// parseProjectID validates a UUID from a path parameter and returns the
// parsed UUID or an error suitable for a 400 response. Used to reject
// non-UUID input (e.g. project name) before it silently coerces to the
// zero UUID and confuses downstream lookups.
func parseProjectID(s string) (uuid.UUID, error) {
	if s == "" {
		return uuid.Nil, fmt.Errorf("invalid id: empty")
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, fmt.Errorf("invalid id %q: %v", s, err)
	}
	return id, nil
}

// parsePathUUID extracts a UUID-typed chi path parameter, responding with
// 400 if the value is not a valid UUID. Returns (uuid, true) on success or
// (uuid.Nil, false) after writing the error response.
func parsePathUUID(w http.ResponseWriter, r *http.Request, name string) (uuid.UUID, bool) {
	id, err := parseProjectID(chi.URLParam(r, name))
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return uuid.Nil, false
	}
	return id, true
}

// Suppress unused import
var _ = time.Now

// ─── Secrets ─────────────────────────────────────────────────────────────────

func (s *Server) listSecrets(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromCtx(r.Context())
	secrets, err := s.store.ListSecretsForUser(r.Context(), user.ID)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	type safeSecret struct {
		ID               string `json:"id"`
		Name             string `json:"name"`
		Type             string `json:"type"`
		ValueStatus      string `json:"value_status"`
		ValueLength      int    `json:"value_length"`
		ValuePreview     string `json:"value_preview"`
		RegistryAddr     string `json:"registry_addr"`
		RegistryUsername string `json:"registry_username"`
		CreatedAt        string `json:"created_at"`
		UpdatedAt        string `json:"updated_at"`
	}
	out := make([]safeSecret, 0, len(secrets))
	for _, sec := range secrets {
		status, length, _ := s.store.DescribeSecretValue(sec.Type, sec.EncryptedValue)
		out = append(out, safeSecret{
			ID:               sec.ID.String(),
			Name:             sec.Name,
			Type:             string(sec.Type),
			ValueStatus:      status,
			ValueLength:      length,
			ValuePreview:     sec.ValuePreview,
			RegistryAddr:     sec.RegistryAddr,
			RegistryUsername: sec.RegistryUsername,
			CreatedAt:        sec.CreatedAt.Format(time.RFC3339),
			UpdatedAt:        sec.UpdatedAt.Format(time.RFC3339),
		})
	}
	jsonOK(w, out)
}

func (s *Server) createSecret(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromCtx(r.Context())
	var body struct {
		Name             string `json:"name"`
		Type             string `json:"type"`
		Value            string `json:"value"`
		RegistryAddr     string `json:"registry_addr"`
		RegistryUsername string `json:"registry_username"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, err, 400)
		return
	}
	if body.Name == "" || body.Value == "" {
		jsonErr(w, fmt.Errorf("name and value are required"), 400)
		return
	}
	switch store.SecretType(body.Type) {
	case store.SecretTypePassword, store.SecretTypeSSHKey, store.SecretTypeAPIKey, store.SecretTypeEnvVar:
	case store.SecretTypeRegistry:
		if body.RegistryAddr == "" {
			jsonErr(w, fmt.Errorf("registry_addr is required for type=registry"), 400)
			return
		}
	default:
		jsonErr(w, fmt.Errorf("type must be one of: password, ssh_key, api_key, env_var, registry"), 400)
		return
	}
	// registry_addr/username are only stored for registry secrets.
	if store.SecretType(body.Type) != store.SecretTypeRegistry {
		body.RegistryAddr, body.RegistryUsername = "", ""
	}
	sec, err := s.store.CreateSecret(r.Context(), user.ID, body.Name, store.SecretType(body.Type), body.Value, body.RegistryAddr, body.RegistryUsername)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	status, length, _ := s.store.DescribeSecretValue(sec.Type, sec.EncryptedValue)
	jsonOK(w, map[string]any{
		"id":                sec.ID.String(),
		"name":              sec.Name,
		"type":              string(sec.Type),
		"value_status":      status,
		"value_length":      length,
		"value_preview":     sec.ValuePreview,
		"registry_addr":     sec.RegistryAddr,
		"registry_username": sec.RegistryUsername,
	})
}

func (s *Server) deleteSecret(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	if err := s.store.DeleteSecret(r.Context(), id, user.ID); err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]string{"status": "ok"})
}

// envKeyRe is the allowed shape of a project variable name.
var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// envKeyFromName turns a free-form secret name into a valid variable name.
func envKeyFromName(name string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(name)) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	key := b.String()
	if key != "" && key[0] >= '0' && key[0] <= '9' {
		key = "_" + key
	}
	return key
}

// projectEnvVarJSON is the wire shape of a project variable. value is only
// present for non-sensitive variables; value_status / value_length always say
// whether a value is set.
type projectEnvVarJSON struct {
	ID             string  `json:"id"`
	Key            string  `json:"key"`
	Sensitive      bool    `json:"sensitive"`
	Runtime        bool    `json:"runtime"`
	Build          bool    `json:"build"`
	ValueStatus    string  `json:"value_status"`
	ValueLength    int     `json:"value_length"`
	Value          *string `json:"value,omitempty"`
	SourceSecretID *string `json:"source_secret_id"`
	CreatedAt      string  `json:"created_at"`
	UpdatedAt      string  `json:"updated_at"`
}

func toProjectEnvVarJSON(v *store.ProjectEnvVarView) projectEnvVarJSON {
	out := projectEnvVarJSON{
		ID:          v.ID.String(),
		Key:         v.Key,
		Sensitive:   v.Sensitive,
		Runtime:     v.Runtime,
		Build:       v.Build,
		ValueStatus: v.ValueStatus,
		ValueLength: v.ValueLength,
		CreatedAt:   v.CreatedAt.Format(time.RFC3339),
		UpdatedAt:   v.UpdatedAt.Format(time.RFC3339),
	}
	if !v.Sensitive {
		val := v.Value
		out.Value = &val
	}
	if v.SourceSecretID != nil {
		src := v.SourceSecretID.String()
		out.SourceSecretID = &src
	}
	return out
}

// projectMemberAccess resolves {id} and checks the caller may manage the
// project's variables and credentials (any member, or an admin).
func (s *Server) projectMemberAccess(w http.ResponseWriter, r *http.Request) (uuid.UUID, *store.User, bool) {
	projectID, ok := parsePathUUID(w, r, "id")
	if !ok {
		return uuid.Nil, nil, false
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, projectID, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 404)
		return uuid.Nil, nil, false
	}
	return projectID, user, true
}

func (s *Server) envStoreErr(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrEnvKeyExists) {
		jsonErr(w, err, http.StatusConflict)
		return
	}
	jsonErr(w, err, 500)
}

// respondProjectEnvVar writes the listed view of one variable.
func (s *Server) respondProjectEnvVar(w http.ResponseWriter, r *http.Request, projectID, id uuid.UUID) {
	views, err := s.store.ListProjectEnvVars(r.Context(), projectID)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	for _, v := range views {
		if v.ID == id {
			jsonOK(w, toProjectEnvVarJSON(v))
			return
		}
	}
	jsonErr(w, nil, 404)
}

func (s *Server) listProjectEnvVars(w http.ResponseWriter, r *http.Request) {
	projectID, _, ok := s.projectMemberAccess(w, r)
	if !ok {
		return
	}
	views, err := s.store.ListProjectEnvVars(r.Context(), projectID)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	out := make([]projectEnvVarJSON, 0, len(views))
	for _, v := range views {
		out = append(out, toProjectEnvVarJSON(v))
	}
	jsonOK(w, out)
}

// createProjectEnvVar adds a variable, either with a value given directly or
// by copying one of the caller's personal secrets (from_secret_id).
func (s *Server) createProjectEnvVar(w http.ResponseWriter, r *http.Request) {
	projectID, user, ok := s.projectMemberAccess(w, r)
	if !ok {
		return
	}
	var body struct {
		Key          string `json:"key"`
		Value        string `json:"value"`
		Sensitive    *bool  `json:"sensitive"` // default true
		Runtime      *bool  `json:"runtime"`   // default true
		Build        bool   `json:"build"`
		FromSecretID string `json:"from_secret_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, err, 400)
		return
	}
	v := &store.ProjectEnvVar{
		ProjectID: projectID,
		Key:       strings.TrimSpace(body.Key),
		Sensitive: body.Sensitive == nil || *body.Sensitive,
		Runtime:   body.Runtime == nil || *body.Runtime,
		Build:     body.Build,
	}
	if body.FromSecretID != "" {
		srcID, err := uuid.Parse(body.FromSecretID)
		if err != nil {
			jsonErr(w, fmt.Errorf("invalid from_secret_id"), 400)
			return
		}
		// Only the caller's own personal secrets can be copied — admins included.
		src, err := s.store.GetSecret(r.Context(), srcID, user.ID)
		if err != nil {
			jsonErr(w, fmt.Errorf("personal secret not found"), 404)
			return
		}
		if src.Type == store.SecretTypeRegistry {
			jsonErr(w, fmt.Errorf("registry secrets apply to all of the owner's projects and cannot be copied into a project"), 400)
			return
		}
		if v.Key == "" {
			v.Key = envKeyFromName(src.Name)
		}
		if body.Sensitive == nil {
			v.Sensitive = src.Type != store.SecretTypeEnvVar
		}
		if !envKeyRe.MatchString(v.Key) {
			jsonErr(w, fmt.Errorf("key must match %s", envKeyRe), 400)
			return
		}
		if err := s.store.CopySecretToProjectEnv(r.Context(), v, src); err != nil {
			s.envStoreErr(w, err)
			return
		}
	} else {
		if !envKeyRe.MatchString(v.Key) {
			jsonErr(w, fmt.Errorf("key must match %s", envKeyRe), 400)
			return
		}
		if body.Value == "" {
			jsonErr(w, fmt.Errorf("value is required"), 400)
			return
		}
		if err := s.store.CreateProjectEnvVar(r.Context(), v, body.Value); err != nil {
			s.envStoreErr(w, err)
			return
		}
	}
	s.respondProjectEnvVar(w, r, projectID, v.ID)
}

// updateProjectEnvVar patches a variable. Omitted fields are unchanged; a
// non-empty value replaces the stored value. A sensitive variable cannot be
// made non-sensitive (that would reveal a write-only value to every member).
func (s *Server) updateProjectEnvVar(w http.ResponseWriter, r *http.Request) {
	projectID, _, ok := s.projectMemberAccess(w, r)
	if !ok {
		return
	}
	varID, ok := parsePathUUID(w, r, "varId")
	if !ok {
		return
	}
	var body struct {
		Key       *string `json:"key"`
		Value     *string `json:"value"`
		Sensitive *bool   `json:"sensitive"`
		Runtime   *bool   `json:"runtime"`
		Build     *bool   `json:"build"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, err, 400)
		return
	}
	v, err := s.store.GetProjectEnvVar(r.Context(), projectID, varID)
	if err != nil {
		jsonErr(w, nil, 404)
		return
	}
	if body.Key != nil {
		key := strings.TrimSpace(*body.Key)
		if !envKeyRe.MatchString(key) {
			jsonErr(w, fmt.Errorf("key must match %s", envKeyRe), 400)
			return
		}
		v.Key = key
	}
	if body.Sensitive != nil {
		if v.Sensitive && !*body.Sensitive {
			jsonErr(w, fmt.Errorf("a sensitive variable cannot be made non-sensitive; delete and recreate it instead"), 400)
			return
		}
		v.Sensitive = *body.Sensitive
	}
	if body.Runtime != nil {
		v.Runtime = *body.Runtime
	}
	if body.Build != nil {
		v.Build = *body.Build
	}
	newValue := body.Value
	if newValue != nil && *newValue == "" {
		newValue = nil
	}
	if err := s.store.UpdateProjectEnvVar(r.Context(), v, newValue); err != nil {
		s.envStoreErr(w, err)
		return
	}
	s.respondProjectEnvVar(w, r, projectID, v.ID)
}

func (s *Server) deleteProjectEnvVar(w http.ResponseWriter, r *http.Request) {
	projectID, _, ok := s.projectMemberAccess(w, r)
	if !ok {
		return
	}
	varID, ok := parsePathUUID(w, r, "varId")
	if !ok {
		return
	}
	if err := s.store.DeleteProjectEnvVar(r.Context(), projectID, varID); err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]string{"status": "ok"})
}

// ─── Project git credential ─────────────────────────────────────────────────

func (s *Server) respondGitCredential(w http.ResponseWriter, r *http.Request, projectID uuid.UUID) {
	info, err := s.store.GetProjectGitCredentialInfo(r.Context(), projectID)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]any{
		"type":         info.Type,
		"username":     info.Username,
		"value_status": info.ValueStatus,
		"value_length": info.ValueLength,
	})
}

func (s *Server) getProjectGitCredential(w http.ResponseWriter, r *http.Request) {
	projectID, _, ok := s.projectMemberAccess(w, r)
	if !ok {
		return
	}
	s.respondGitCredential(w, r, projectID)
}

// setProjectGitCredential sets how muvee authenticates when cloning an
// external repo: none, an HTTPS token (with username) or an SSH deploy key.
// An empty value keeps the stored one, which is only allowed when the type is
// unchanged (e.g. editing just the HTTPS username).
func (s *Server) setProjectGitCredential(w http.ResponseWriter, r *http.Request) {
	projectID, user, ok := s.projectMemberAccess(w, r)
	if !ok {
		return
	}
	var body struct {
		Type         string `json:"type"`
		Username     string `json:"username"`
		Value        string `json:"value"`
		FromSecretID string `json:"from_secret_id"` // copy one of the caller's personal secrets
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, err, 400)
		return
	}
	username := strings.TrimSpace(body.Username)
	if body.FromSecretID != "" {
		srcID, err := uuid.Parse(body.FromSecretID)
		if err != nil {
			jsonErr(w, fmt.Errorf("invalid from_secret_id"), 400)
			return
		}
		src, err := s.store.GetSecret(r.Context(), srcID, user.ID)
		if err != nil {
			jsonErr(w, fmt.Errorf("personal secret not found"), 404)
			return
		}
		if src.Type != store.SecretTypePassword && src.Type != store.SecretTypeSSHKey {
			jsonErr(w, fmt.Errorf("only password or ssh_key secrets can be used as a git credential"), 400)
			return
		}
		if username == "" {
			username = "x-access-token"
		}
		if err := s.store.CopySecretToProjectGitCredential(r.Context(), projectID, src, username); err != nil {
			jsonErr(w, err, 500)
			return
		}
		s.respondGitCredential(w, r, projectID)
		return
	}
	switch body.Type {
	case store.GitAuthNone:
		username = ""
	case store.GitAuthHTTPSToken:
		if username == "" {
			username = "x-access-token"
		}
	case store.GitAuthSSHKey:
		username = ""
	default:
		jsonErr(w, fmt.Errorf("type must be one of: none, https_token, ssh_key"), 400)
		return
	}
	var value *string
	if body.Type != store.GitAuthNone {
		if body.Value != "" {
			value = &body.Value
		} else {
			cur, err := s.store.GetProjectGitCredentialInfo(r.Context(), projectID)
			if err != nil {
				jsonErr(w, err, 500)
				return
			}
			if cur.Type != body.Type || cur.ValueStatus != store.SecretValueSet {
				jsonErr(w, fmt.Errorf("value is required"), 400)
				return
			}
		}
	}
	if err := s.store.SetProjectGitCredential(r.Context(), projectID, body.Type, username, value); err != nil {
		jsonErr(w, err, 500)
		return
	}
	s.respondGitCredential(w, r, projectID)
}

// ─── Workspace File Management ────────────────────────────────────────────────

// workspaceDir returns the host-side NFS directory for a project's volume.
// Returns an error if VOLUME_NFS_BASE_PATH is not configured.
func (s *Server) workspaceDir(projectID uuid.UUID) (string, error) {
	if s.volumeNFSBasePath == "" {
		return "", fmt.Errorf("VOLUME_NFS_BASE_PATH is not configured on this server")
	}
	return filepath.Join(s.volumeNFSBasePath, projectID.String()), nil
}

// workspaceSafePath joins base and subPath while preventing path traversal.
func workspaceSafePath(base, subPath string) (string, error) {
	joined := filepath.Join(base, filepath.Clean("/"+subPath))
	if !strings.HasPrefix(joined, base) {
		return "", fmt.Errorf("path traversal detected")
	}
	return joined, nil
}

type workspaceEntry struct {
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	IsDir   bool   `json:"is_dir"`
	ModTime int64  `json:"mod_time"`
}

// workspaceList lists files in a workspace directory.
// GET /api/projects/{id}/workspace?path=<subdir>
func (s *Server) workspaceList(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, projectID, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 404)
		return
	}
	base, err := s.workspaceDir(projectID)
	if err != nil {
		jsonErr(w, err, 503)
		return
	}
	subPath := r.URL.Query().Get("path")
	dir, err := workspaceSafePath(base, subPath)
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		jsonOK(w, []workspaceEntry{})
		return
	}
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	result := make([]workspaceEntry, 0, len(entries))
	for _, e := range entries {
		info, _ := e.Info()
		var size int64
		var modTime int64
		if info != nil {
			size = info.Size()
			modTime = info.ModTime().Unix()
		}
		result = append(result, workspaceEntry{
			Name:    e.Name(),
			Size:    size,
			IsDir:   e.IsDir(),
			ModTime: modTime,
		})
	}
	jsonOK(w, result)
}

// workspaceDownload streams a single file to the client.
// GET /api/projects/{id}/workspace/download?path=<file>
func (s *Server) workspaceDownload(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, projectID, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 404)
		return
	}
	base, err := s.workspaceDir(projectID)
	if err != nil {
		jsonErr(w, err, 503)
		return
	}
	subPath := r.URL.Query().Get("path")
	if subPath == "" {
		jsonErr(w, fmt.Errorf("path is required"), 400)
		return
	}
	filePath, err := workspaceSafePath(base, subPath)
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	f, err := os.Open(filePath)
	if os.IsNotExist(err) {
		jsonErr(w, fmt.Errorf("file not found"), 404)
		return
	}
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	defer f.Close()
	info, _ := f.Stat()
	if info != nil && info.IsDir() {
		jsonErr(w, fmt.Errorf("path is a directory"), 400)
		return
	}
	w.Header().Set("Content-Disposition", "attachment; filename="+filepath.Base(filePath))
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = io.Copy(w, f)
}

// workspaceUpload saves an uploaded file into the workspace.
// POST /api/projects/{id}/workspace/upload?path=<subdir>
func (s *Server) workspaceUpload(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, projectID, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 403)
		return
	}
	base, err := s.workspaceDir(projectID)
	if err != nil {
		jsonErr(w, err, 503)
		return
	}
	if err := r.ParseMultipartForm(256 << 20); err != nil {
		jsonErr(w, err, 400)
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	defer file.Close()
	subPath := r.URL.Query().Get("path")
	destDir, err := workspaceSafePath(base, subPath)
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	if err := os.MkdirAll(destDir, 0755); err != nil {
		jsonErr(w, err, 500)
		return
	}
	destPath := filepath.Join(destDir, filepath.Base(header.Filename))
	out, err := os.Create(destPath)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	defer out.Close()
	if _, err := io.Copy(out, file); err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]string{"status": "ok", "path": strings.TrimPrefix(destPath, base)})
}

// workspaceDelete removes a file or directory from the workspace.
// DELETE /api/projects/{id}/workspace?path=<path>
func (s *Server) workspaceDelete(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parsePathUUID(w, r, "id")
	if !ok {
		return
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, projectID, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 403)
		return
	}
	base, err := s.workspaceDir(projectID)
	if err != nil {
		jsonErr(w, err, 503)
		return
	}
	subPath := r.URL.Query().Get("path")
	if subPath == "" {
		jsonErr(w, fmt.Errorf("path is required"), 400)
		return
	}
	target, err := workspaceSafePath(base, subPath)
	if err != nil {
		jsonErr(w, err, 400)
		return
	}
	if target == base {
		jsonErr(w, fmt.Errorf("cannot delete the workspace root"), 400)
		return
	}
	if err := os.RemoveAll(target); err != nil {
		jsonErr(w, err, 500)
		return
	}
	jsonOK(w, map[string]string{"status": "ok"})
}

// ─── Hosted Git Repository ──────────────────────────────────────────────────

// hostedGitPushURL computes the user-facing push URL for a hosted project.
func (s *Server) hostedGitPushURL(projectID uuid.UUID) string {
	scheme := "https"
	if s.baseDomain == "localhost" || strings.HasPrefix(s.baseDomain, "localhost:") {
		scheme = "http"
	}
	return fmt.Sprintf("%s://%s/git/%s.git", scheme, s.baseDomain, projectID)
}

// gitPostReceive runs after a successful git-receive-pack on a hosted repo.
// When the project has auto_deploy_enabled and the tracked branch advanced,
// it triggers a fresh deployment and records the new commit SHA. Errors are
// logged but never propagated — the push has already succeeded as far as the
// git client is concerned.
func (s *Server) gitPostReceive(ctx context.Context, projectID uuid.UUID, repoPath string) {
	if v, _ := s.store.GetSetting(ctx, "auto_deploy_master_enabled"); v == "false" {
		return
	}
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil || project == nil {
		return
	}
	if !project.AutoDeployEnabled {
		return
	}
	branch := project.GitBranch
	if branch == "" {
		branch = gitrepo.DefaultBranch(repoPath)
	}
	sha := gitrepo.HeadSHA(ctx, repoPath, branch)
	if sha == "" || sha == project.LastTrackedCommitSHA {
		return
	}
	log.Printf("auto-deploy (push): project %q new commit %s (was %q)", project.Name, sha, project.LastTrackedCommitSHA)
	if _, err := s.sched.TriggerDeployment(ctx, projectID, "auto-push"); err != nil {
		log.Printf("auto-deploy (push): trigger failed for %s: %v", project.Name, err)
		return
	}
	if err := s.store.SetProjectLastTrackedCommitSHA(ctx, projectID, sha); err != nil {
		log.Printf("auto-deploy (push): record sha failed for %s: %v", project.Name, err)
	}
}

// gitHTTPAuth authenticates a Git Smart HTTP request using HTTP Basic Auth.
// The password is treated as an mvt_* API token (or the agent secret).
func (s *Server) gitHTTPAuth(r *http.Request, projectID uuid.UUID) error {
	_, password, ok := r.BasicAuth()
	if !ok {
		return fmt.Errorf("basic auth required")
	}

	// Allow agent secret for builder cloning. Constant-time comparison guards
	// against timing-based recovery of the shared secret across many probes.
	if s.agentSecret != "" && subtle.ConstantTimeCompare([]byte(password), []byte(s.agentSecret)) == 1 {
		return nil
	}

	// Validate API token.
	if !strings.HasPrefix(password, "mvt_") {
		return fmt.Errorf("invalid token")
	}
	hash := sha256.Sum256([]byte(password))
	hashHex := hex.EncodeToString(hash[:])
	token, err := s.store.GetAPITokenByHash(r.Context(), hashHex)
	if err != nil || token == nil {
		return fmt.Errorf("invalid token")
	}

	// If the token is project-scoped, it must match the requested project.
	if token.ProjectID != nil && *token.ProjectID != projectID {
		return fmt.Errorf("token not valid for this project")
	}

	// For non-scoped tokens (legacy / CLI), fall back to project membership check.
	if token.ProjectID == nil {
		user, err := s.store.GetUserByID(r.Context(), token.UserID)
		if err != nil || user == nil {
			return fmt.Errorf("user not found")
		}
		canAccess, _ := s.store.CanAccessProject(r.Context(), user.ID, projectID, user.Role == store.UserRoleAdmin)
		if !canAccess {
			return fmt.Errorf("access denied")
		}
	}
	return nil
}

// repoTree lists files in a hosted repo directory.
func (s *Server) repoTree(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireHostedProject(w, r)
	if !ok {
		return
	}
	ref := r.URL.Query().Get("ref")
	path := r.URL.Query().Get("path")
	repoPath := gitrepo.RepoPath(s.gitRepoBasePath, p.ID)
	entries, err := gitrepo.ListTree(repoPath, ref, path)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	if entries == nil {
		entries = []gitrepo.TreeEntry{}
	}
	jsonOK(w, entries)
}

// repoBlob returns the content of a file in a hosted repo.
func (s *Server) repoBlob(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireHostedProject(w, r)
	if !ok {
		return
	}
	ref := r.URL.Query().Get("ref")
	path := r.URL.Query().Get("path")
	if path == "" {
		jsonErr(w, fmt.Errorf("path is required"), 400)
		return
	}
	repoPath := gitrepo.RepoPath(s.gitRepoBasePath, p.ID)
	content, err := gitrepo.ReadBlob(repoPath, ref, path)
	if err != nil {
		jsonErr(w, err, 404)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Write(content)
}

// repoCommits lists recent commits on a branch.
func (s *Server) repoCommits(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireHostedProject(w, r)
	if !ok {
		return
	}
	ref := r.URL.Query().Get("ref")
	limit := 20
	if l := r.URL.Query().Get("limit"); l != "" {
		if n, err := strconv.Atoi(l); err == nil && n > 0 {
			limit = n
		}
	}
	repoPath := gitrepo.RepoPath(s.gitRepoBasePath, p.ID)
	commits, err := gitrepo.ListCommits(repoPath, ref, limit)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	if commits == nil {
		commits = []gitrepo.Commit{}
	}
	jsonOK(w, commits)
}

// repoBranches lists all branches in a hosted repo.
func (s *Server) repoBranches(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireHostedProject(w, r)
	if !ok {
		return
	}
	repoPath := gitrepo.RepoPath(s.gitRepoBasePath, p.ID)
	branches, err := gitrepo.ListBranches(repoPath)
	if err != nil {
		jsonErr(w, err, 500)
		return
	}
	if branches == nil {
		branches = []gitrepo.Branch{}
	}
	jsonOK(w, branches)
}

// requireHostedProject is a helper that extracts and validates the project
// for repo browser endpoints. Returns the project and true, or writes an
// error response and returns false.
func (s *Server) requireHostedProject(w http.ResponseWriter, r *http.Request) (*store.Project, bool) {
	id, ok := parsePathUUID(w, r, "id")
	if !ok {
		return nil, false
	}
	user := auth.UserFromCtx(r.Context())
	allowed, _ := s.store.CanAccessProject(r.Context(), user.ID, id, user.Role == store.UserRoleAdmin)
	if !allowed {
		jsonErr(w, nil, 404)
		return nil, false
	}
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil || p == nil {
		jsonErr(w, err, 404)
		return nil, false
	}
	if p.GitSource != store.GitSourceHosted {
		jsonErr(w, fmt.Errorf("repository browser is only available for hosted repositories"), 400)
		return nil, false
	}
	if s.gitRepoBasePath == "" {
		jsonErr(w, fmt.Errorf("hosted git repositories are not enabled"), 400)
		return nil, false
	}
	return p, true
}
