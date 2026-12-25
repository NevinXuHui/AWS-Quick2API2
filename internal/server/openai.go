package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"quick2api/internal/alerts"
	"quick2api/internal/apikeys"
	"quick2api/internal/auth"
	"quick2api/internal/buildinfo"
	"quick2api/internal/config"
	"quick2api/internal/convlog"
	"quick2api/internal/models"
	"quick2api/internal/netproxy"
	"quick2api/internal/quick"
	"quick2api/internal/replycache"
	"quick2api/internal/reqhistory"
	"quick2api/internal/telemetry"
	"quick2api/internal/tokens"
	"quick2api/internal/webui"
)

// Server serves OpenAI-compatible HTTP endpoints backed by Amazon Quick.
type Server struct {
	// cfg is the running configuration; the console swaps it whole
	// (config_admin.go), so a request reads one snapshot via conf().
	cfg       atomic.Pointer[config.Config]
	store     *auth.Store
	manager   *quick.Manager
	metrics   *telemetry.Metrics
	health    *telemetry.HealthWindow // upstream health from recent requests
	keys      *apikeys.Store          // inference key limits and usage
	logs      *telemetry.LogBuffer
	adminAuth *adminAuthManager
	// keyFails locks out addresses that keep presenting invalid /v1 keys.
	keyFails  *keyAuthThrottle
	webLogins *webLogins                    // console sign-ins (oauth_admin.go)
	sem       atomic.Pointer[chan struct{}] // max_concurrent_turns
	mux       *http.ServeMux
	convlog   *convlog.Logger   // nil when conversation logging is off
	history   *reqhistory.Store // nil when the request history is off
	// inflight lists the completion requests being served (inflight.go).
	inflight inflightRegistry
	probeURL string // fixed HTTPS IP echo endpoint (overridable in unit tests)
	// oauthBaseURL and oauthTenantBase point sign-in calls at mocks in tests.
	oauthBaseURL    string
	oauthTenantBase string
	served          servedModels      // model Quick last reported per region and agent mode
	skillOps        busyAccounts      // accounts with a built-in skill action running
	skillSweep      *cloudSkillsQueue // accounts whose built-in skills are to be switched off
	// keepAlive is how often a stream that waits on Quick sends an SSE
	// comment (0: never), maxBody the largest request body and
	// requestTimeout the longest a request below effort max runs (limits.go);
	// tests shorten them.
	keepAlive      time.Duration
	maxBody        int64
	requestTimeout time.Duration
	// connectionWait overrides queueWait for tests; onConnectionWait, when
	// set, runs after the request joins the connection queue.
	connectionWait   time.Duration
	onConnectionWait func()
	// configPath is the file the console edits; configMu serializes edits.
	configPath string
	configMu   sync.Mutex
	// keyPolicyMu serializes key policy edits so exclusivity checks and the
	// write they guard see one consistent set of routing rules.
	keyPolicyMu sync.Mutex
	// usagePath is the file the statistics are saved to (usagestate.go);
	// empty until EnableUsageState. promptCachePath is promptCache's
	// (promptcachestate.go), empty until EnablePromptCacheState.
	usagePath       string
	promptCachePath string
	// update is the console's self-update state (update.go).
	update updateState
	// handoff is set once a successor process takes over (handoff.go).
	handoff handoffState
	// replies answers repeated short requests from memory (replycache.go).
	replies *replycache.Cache
	// counter counts the tokens of what a client sends, and promptCache
	// keeps the prompts each key would have in its API's prompt cache: the
	// gateway's own count of every request, which bills the keys whose
	// billing mode is local (billing.go).
	counter     *tokens.Counter
	promptCache *tokens.Cache
	// responses keeps recent Responses API turns for previous_response_id and
	// GET /v1/responses/{id} (responsestore.go).
	responses *responseStore
	// prom is the Prometheus exposition state (prometheus.go).
	prom *promMetrics
	// alerts is the owner's webhook notifier; nil when alert_webhook_url is
	// empty. alertMu guards alertSamples and the monitor's state.
	alerts         *alerts.Notifier
	alertMu        sync.Mutex
	alertSamples   []alertSample
	alertPoolLow   bool
	alertErrorRate bool
	// batchMu guards batchSuspends, each import batch's aggregated-alert
	// state used to trigger and throttle account_auth_lost_batch (alerts.go,
	// gateway-ban-hardening-plan.md task 2); keyed by the batch's bucket
	// start (Unix seconds).
	batchMu       sync.Mutex
	batchSuspends map[int64]*batchSuspendState
	// proxyMu caches the parsed trusted_proxies; csrfLogMu rate-limits the
	// cross-origin rejection log by client IP.
	proxyMu   sync.Mutex
	proxyKey  string
	proxyNets []netip.Prefix
	csrfLogMu sync.Mutex
	csrfLog   map[string]time.Time
	// shutdownCtx is canceled when the signal grace runs out; guarded
	// requests derive their context from it (shutdown.go).
	shutdownCtx        context.Context
	shutdownCancel     context.CancelFunc
	shutdownCancelling atomic.Bool
}

// New creates a configured HTTP handler.
func New(cfg config.Config, store *auth.Store, manager *quick.Manager) *Server {
	adminPass, _ := cfg.EnsureAdminPassword()
	s := &Server{
		store:       store,
		manager:     manager,
		metrics:     telemetry.NewMetrics(),
		health:      telemetry.NewHealthWindow(),
		keys:        apikeys.NewMemory(),
		logs:        telemetry.NewLogBuffer(1000),
		adminAuth:   newAdminAuthManager(config.AdminUsername, adminPass),
		keyFails:    newKeyAuthThrottle(),
		webLogins:   newWebLogins(),
		mux:         http.NewServeMux(),
		probeURL:    "https://api.ipify.org?format=json",
		skillSweep:  newCloudSkillsQueue(),
		replies:     replycache.New(),
		counter:     tokens.Builtin(),
		promptCache: tokens.NewCache(),
		responses:   newResponseStore(),
		configPath:  "config.yaml",
		prom:        newPromMetrics(),
		keepAlive:   sseKeepAlive,
		maxBody:     maxBodyBytes,

		requestTimeout: requestTimeout,
		batchSuspends:  make(map[int64]*batchSuspendState),
	}
	s.alerts = alerts.New(alerts.Config{
		URL:         cfg.AlertWebhookURL,
		MinInterval: alertMinInterval,
		OnSent:      s.prom.countAlert,
	})
	s.cfg.Store(&cfg)
	models.SetRoutes(cfg.ModelRoutes)
	s.replies.SetConfig(replyCacheConfig)
	s.update.restart = make(chan struct{})
	s.shutdownCtx, s.shutdownCancel = context.WithCancel(context.Background())
	s.setConcurrency(cfg.MaxConcurrentTurn)
	s.setOrphanGrace(cfg.OrphanGraceSec)
	s.setAffinityWait(cfg)
	s.setPriority(cfg)
	store.SetQuotaObserver(s.observeQuota)
	s.served.onMismatch = func(key, message string, details map[string]any) {
		s.alerts.NotifyKeyed(key, "served_model_changed", "warning", message, details)
	}
	uiHandler := webui.Handler()
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/admin/", http.StatusFound)
			return
		}
		http.NotFound(w, r)
	})
	s.mux.HandleFunc("/admin", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/", http.StatusFound)
	})
	s.mux.Handle("/admin/", uiHandler)
	s.mux.HandleFunc("/admin/auth/login", s.handleAdminAuthLogin)
	s.mux.HandleFunc("/admin/auth/logout", s.handleAdminAuthLogout)
	s.mux.HandleFunc("/admin/auth/me", s.handleAdminAuthMe)
	s.mux.HandleFunc("/healthz", s.handleHealth)
	s.mux.HandleFunc("/metrics", s.handleMetrics)
	// A key's daily requests count turns only (serveCompletion).
	s.mux.HandleFunc("/v1/key", s.withKeyAuth(s.handleKeyInfo))
	s.mux.HandleFunc("/v1/models", s.withKeyAuth(s.handleModels))
	s.mux.HandleFunc("/v1/models/", s.withKeyAuth(s.handleModelGet))
	s.mux.HandleFunc("/v1/chat/completions", s.withRequestLog(s.withKeyAuth(s.handleChatCompletions)))
	s.mux.HandleFunc("/v1/messages", s.withRequestLog(s.withKeyAuth(s.handleMessages)))
	s.mux.HandleFunc("/v1/messages/count_tokens", s.withKeyAuth(s.handleCountTokens))
	s.mux.HandleFunc("/v1/responses", s.withRequestLog(s.withKeyAuth(s.handleResponses)))
	s.mux.HandleFunc("/v1/responses/", s.withKeyAuth(s.handleResponseItem))
	s.mux.HandleFunc("/admin/keys/copy", s.withAdminSession(s.handleAdminKeyCopy))
	s.mux.HandleFunc("/admin/status", s.withAdminAuth(s.handleAdminStatus))
	s.mux.HandleFunc("/admin/metrics", s.withAdminAuth(s.handleAdminMetrics))
	s.mux.HandleFunc("/admin/metrics/reset", s.withAdminAuth(s.handleAdminMetricsReset))
	s.mux.HandleFunc("/admin/usage/accounts", s.withAdminAuth(s.handleAdminUsageAccounts))
	s.mux.HandleFunc("/admin/usage/reconcile", s.withAdminAuth(s.handleAdminUsageReconcile))
	s.mux.HandleFunc("/admin/logs", s.withAdminAuth(s.handleAdminLogs))
	s.mux.HandleFunc("/admin/logs/clear", s.withAdminAuth(s.handleAdminLogsClear))
	s.mux.HandleFunc("/admin/logs/export", s.withAdminAuth(s.handleAdminLogsExport))
	s.mux.HandleFunc("/admin/debug/pprof/", s.withAdminAuth(servePprof))
	// The console's playground runs turns without an inference key.
	s.mux.HandleFunc("/admin/playground/models", s.withAdminSession(s.handleModels))
	s.mux.HandleFunc("/admin/playground/chat", s.withRequestLog(s.withAdminSession(s.handleChatCompletions)))
	s.mux.HandleFunc("/admin/requests", s.withAdminAuth(s.handleAdminRequests))
	s.mux.HandleFunc("/admin/requests/inflight", s.withAdminAuth(s.handleAdminRequestsInflight))
	s.mux.HandleFunc("/admin/requests/detail", s.withAdminAuth(s.handleAdminRequestDetail))
	s.mux.HandleFunc("/admin/requests/content", s.withAdminAuth(s.handleAdminRequestContent))
	s.mux.HandleFunc("/admin/requests/search", s.withAdminAuth(s.handleAdminRequestSearch))
	s.mux.HandleFunc("/admin/requests/media", s.withAdminSession(s.handleAdminRequestMedia))
	s.mux.HandleFunc("/admin/update/check", s.withAdminSession(s.handleAdminUpdateCheck))
	s.mux.HandleFunc("/admin/update/apply", s.withAdminSession(s.handleAdminUpdateApply))
	s.mux.HandleFunc("/admin/reload", s.withAdminAuth(s.handleAdminReload))
	s.mux.HandleFunc("/admin/oauth/login", s.withAdminAuth(s.handleAdminOAuthLogin))
	s.mux.HandleFunc("/admin/oauth/paste", s.withAdminAuth(s.handleAdminOAuthPaste))
	s.mux.HandleFunc("/admin/oauth/cancel", s.withAdminAuth(s.handleAdminOAuthCancel))
	s.mux.HandleFunc("/admin/accounts/import", s.withAdminAuth(s.handleAdminAccountImport))
	s.mux.HandleFunc("/admin/accounts/proxy", s.withAdminAuth(s.handleAdminAccountProxy))
	s.mux.HandleFunc("/admin/accounts/probe-proxy", s.withAdminAuth(s.handleAdminProbeProxy))
	s.mux.HandleFunc("/admin/accounts/reset-cooldown", s.withAdminAuth(s.handleAdminResetCooldown))
	s.mux.HandleFunc("/admin/accounts/toggle", s.withAdminAuth(s.handleAdminAccountToggle))
	s.mux.HandleFunc("/admin/accounts/meta", s.withAdminAuth(s.handleAdminAccountMeta))
	s.mux.HandleFunc("/admin/accounts/delete", s.withAdminAuth(s.handleAdminAccountDelete))
	s.mux.HandleFunc("/admin/accounts/cloud-skills", s.withAdminAuth(s.handleAdminCloudSkills))
	s.mux.HandleFunc("/admin/accounts/outposts", s.withAdminAuth(s.handleAdminOutposts))
	s.mux.HandleFunc("/admin/accounts/outposts/clean", s.withAdminAuth(s.handleAdminOutpostsClean))
	s.mux.HandleFunc("/admin/accounts", s.withAdminAuth(s.handleAdminAccountList))
	s.mux.HandleFunc("/admin/accounts/detail", s.withAdminAuth(s.handleAdminAccountDetail))
	s.mux.HandleFunc("/admin/info", s.withAdminAuth(s.handleAdminInfo))
	s.mux.HandleFunc("/admin/accounts/summary", s.withAdminAuth(s.handleAdminAccountSummary))
	s.mux.HandleFunc("/admin/accounts/bulk", s.withAdminAuth(s.handleAdminAccountsBulk))
	s.mux.HandleFunc("/admin/accounts/export", s.withAdminAuth(s.handleAdminAccountsExport))
	s.mux.HandleFunc("/admin/config", s.withAdminAuth(s.handleAdminConfig))
	s.mux.HandleFunc("/admin/config/reload", s.withAdminAuth(s.handleAdminConfigReload))
	s.mux.HandleFunc("/admin/config/retired", s.withAdminAuth(s.handleAdminConfigRetired))
	s.mux.HandleFunc("/admin/config/keys", s.withAdminSession(s.handleAdminConfigKeys))
	s.mux.HandleFunc("/admin/config/key-policy", s.withAdminSession(s.handleAdminKeyPolicy))
	s.mux.HandleFunc("/admin/config/key-routing-options", s.withAdminSession(s.handleAdminKeyRoutingOptions))
	s.mux.HandleFunc("/admin/config/model-routes", s.withAdminSession(s.handleAdminModelRoutes))
	s.mux.HandleFunc("/admin/keys/", s.withAdminAuth(s.handleAdminKeyUsageCSV))
	s.mux.HandleFunc("/admin/config/password", s.withAdminSession(s.handleAdminConfigPassword))
	return s
}

// SetTokenCounter replaces the built-in token calibration with a measured
// one (quick2api calibrate). Call it before serving.
func (s *Server) SetTokenCounter(counter *tokens.Counter) {
	s.counter = counter
}

// SetLogBuffer attaches the shared process log ring buffer to /admin/logs.
func (s *Server) SetLogBuffer(buf *telemetry.LogBuffer) {
	if buf != nil {
		s.logs = buf
	}
}

// Metrics returns the server's in-memory telemetry collector.
func (s *Server) Metrics() *telemetry.Metrics {
	return s.metrics
}

// ReloadAccounts atomically reloads accounts.json and reconciles cached WebSocket connections.
func (s *Server) ReloadAccounts() (auth.ReloadResult, error) {
	res, err := s.store.Reload()
	if err != nil {
		return auth.ReloadResult{}, err
	}
	s.manager.ReconcileReload(res)
	s.queueCloudSkills(res.Added...)
	return res, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" || strings.HasPrefix(r.URL.Path, "/admin") {
		setConsoleSecurityHeaders(w)
	}
	if s.handedOff() {
		// The client's next request goes to the successor: HTTP/1 closes the
		// connection after this response, HTTP/2 sends GOAWAY.
		w.Header().Set("Connection", "close")
		// A console edit would write a file the successor has taken over (key
		// policies, the configuration, accounts): the successor takes it instead.
		if strings.HasPrefix(r.URL.Path, "/admin") &&
			r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			writeRestarting(w, r)
			return
		}
	}
	if !strings.HasPrefix(r.URL.Path, "/admin") {
		// Any browser origin may call the API: it is the API key that
		// authorizes a request, and no cookie does.
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Requested-With, x-api-key, anthropic-version, anthropic-beta, openai-beta")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Expose-Headers", "X-Request-Id, Request-Id")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	if strings.HasPrefix(r.URL.Path, "/v1/") {
		// One id from the first middleware on: auth and body refusals quote it
		// too, and every response carries it in both conventions.
		id := newRequestID(r.URL.Path)
		w.Header().Set("X-Request-Id", id)
		w.Header().Set("Request-Id", id)
		r = r.WithContext(withRequestID(r.Context(), id))
	}
	// While an update waits to restart, API requests already inside finish and
	// new ones are turned away (update.go).
	ok, done := s.admit(r.URL.Path)
	if !ok {
		writeRestarting(w, r)
		return
	}
	defer done()
	if guardedPath(r.URL.Path) {
		// A shutdown that runs out of grace cancels this context, which
		// stops the turn and lets the handler write its error frame.
		ctx, cancel := context.WithCancel(r.Context())
		stop := context.AfterFunc(s.shutdownCtx, cancel)
		defer func() {
			stop()
			cancel()
		}()
		r = r.WithContext(ctx)
	}
	s.mux.ServeHTTP(w, r)
}

func extractBearer(hdr string) string {
	hdr = strings.TrimSpace(hdr)
	if len(hdr) > 7 && strings.EqualFold(hdr[:7], "Bearer ") {
		return strings.TrimSpace(hdr[7:])
	}
	return hdr
}

const serviceName = "quick2api"

// consoleCSP allows the built console's one external module and stylesheet.
// The bundle has no inline scripts (internal/webui/assets/index.html); inline
// style attributes need 'unsafe-inline' in style-src.
const consoleCSP = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; font-src 'self'; connect-src 'self'; object-src 'none'; " +
	"base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// setConsoleSecurityHeaders hardens the console and every /admin response.
func setConsoleSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", consoleCSP)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	enabled := s.store.AccountCount()
	status := http.StatusOK
	label := "ok"
	if enabled == 0 {
		status = http.StatusServiceUnavailable
		label = "degraded"
	}
	upstream := s.health.Report()
	if upstream.Status == "degraded" {
		// Reported, not a 503: the gateway still serves, and a restart
		// would not mend Quick.
		label = "degraded"
	}
	w.Header().Set("X-Service", serviceName)
	w.Header().Set("Cache-Control", "no-store")
	if !s.healthDetailAllowed(r) {
		// Anyone can reach /healthz; the version, the pool size and the
		// upstream error rate are for the operator.
		writeJSON(w, status, map[string]any{"status": label, "service": serviceName})
		return
	}
	writeJSON(w, status, map[string]any{
		"status":             label,
		"version":            buildinfo.Get().Version,
		"service":            serviceName,
		"enabled_accounts":   enabled,
		"active_connections": s.manager.ActiveConnections(),
		"active_sessions":    s.manager.Sessions(),
		"warm_spares":        s.manager.WarmSpares(),
		"upstream":           upstream,
	})
}

// healthDetailAllowed admits the operator to the full /healthz answer: a
// console session, an admin API key, or a caller on this machine that came
// straight in (a container health check). A request a local reverse proxy
// forwarded carries a forwarding header and is not taken for local.
func (s *Server) healthDetailAllowed(r *http.Request) bool {
	if s.isAdminSession(r) || s.hasAdminAPIKey(r) {
		return true
	}
	peer, ok := remoteAddrIP(r.RemoteAddr)
	if !ok || !peer.IsLoopback() {
		return false
	}
	for _, h := range []string{"X-Forwarded-For", "X-Real-IP", "Forwarded", s.conf().ClientIPHeader} {
		if h != "" && r.Header.Get(h) != "" {
			return false
		}
	}
	return true
}

func (s *Server) handleAdminStatus(w http.ResponseWriter, r *http.Request) {
	statuses := s.store.Statuses()
	resp := map[string]any{
		"status":             "ok",
		"version":            buildinfo.Get().Version,
		"commit":             buildinfo.Get().Commit,
		"active_connections": s.manager.ActiveConnections(),
		"active_sessions":    s.manager.Sessions(),
		"warm_spares":        s.manager.WarmSpares(),
		"accounts":           statuses,
		"request_log":        s.convlog != nil,
		// "off", "errors" or "all"; text is readable only with admin_session.
		"request_log_content": s.contentLogMode(),
		"admin_session":       s.isAdminSession(r),
		"upstream":            s.health.Report(),
		"served_models":       s.served.snapshot(),
		"capacity":            s.store.Capacity(time.Now()),
	}
	if r.URL.Query().Get("usage") == "1" {
		usages := map[string]any{}
		for _, st := range statuses {
			if st.Disabled {
				continue
			}
			uctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			acct, err := s.store.EnsureFresh(uctx, st.ID, false)
			if err == nil {
				u, err2 := s.manager.FetchUsage(uctx, acct)
				if err2 == nil {
					usages[st.ID] = u
					if q := quick.ParseQuota(u); q != nil {
						s.store.UpdateQuota(st.ID, q)
					}
					if st.Email == "" {
						idCtx, idCancel := context.WithTimeout(uctx, 6*time.Second)
						_ = s.manager.FetchIdentity(idCtx, acct)
						idCancel()
					}
				} else {
					usages[st.ID] = map[string]string{"error": err2.Error()}
				}
			} else {
				usages[st.ID] = map[string]string{"error": err.Error()}
			}
			cancel()
		}
		resp["usage"] = usages
		resp["accounts"] = s.store.Statuses()
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, resp)
}

// contentLogMode is the effective content logging mode; "off" without a
// request log.
func (s *Server) contentLogMode() string {
	if s.convlog == nil {
		return config.ContentOff
	}
	return s.conf().ContentLogMode()
}

// contentDays is how many days recorded conversation text is kept: the
// fixed retention, or log_retention_days when that is shorter.
func (s *Server) contentDays() int {
	days := config.ContentRetentionDays
	if logDays := s.conf().LogRetentionDays; logDays > 0 && logDays < days {
		days = logDays
	}
	return days
}

func (s *Server) isAdminSession(r *http.Request) bool {
	_, _, ok := s.sessionFromRequest(r)
	return ok
}

// SetRequestHistory enables the persistent request history behind
// /admin/requests; nil disables it. The history dates its day files in the zone
// user_timezone names now, so a change there applies at once.
func (s *Server) SetRequestHistory(h *reqhistory.Store) {
	s.history = h
	h.SetLocation(func() *time.Location { return s.conf().Location() })
}

func (s *Server) handleAdminMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, s.metrics.Snapshot())
}

func (s *Server) handleAdminMetricsReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	s.metrics.Reset()
	log.Printf("[admin] reset in-memory usage metrics")
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *Server) handleAdminLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	q := r.URL.Query()
	var since uint64
	if v := strings.TrimSpace(q.Get("since")); v != "" {
		if n, err := strconv.ParseUint(v, 10, 64); err == nil {
			since = n
		}
	}
	limit := 200
	if v := strings.TrimSpace(q.Get("limit")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	page := s.logs.Query(telemetry.LogQuery{
		Since:  since,
		Level:  q.Get("level"),
		Tag:    q.Get("tag"),
		Search: q.Get("q"),
		Limit:  limit,
	})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleAdminLogsClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	s.logs.Clear()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

// handleAdminRequestDetail returns one request's conversation log lines and
// an outline of its session.
func (s *Server) handleAdminRequestDetail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if s.convlog == nil {
		writeOpenAIError(w, http.StatusNotFound, "request_log_disabled", "invalid_request_error", "The request log is not available.")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeOpenAIError(w, http.StatusBadRequest, "missing_id", "invalid_request_error", "Query parameter id is required.")
		return
	}
	session := strings.TrimSpace(r.URL.Query().Get("session"))
	if session != "" && !convlog.ValidSessionID(session) {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_session", "invalid_request_error", "Query parameter session is not a session id.")
		return
	}
	detail, err := s.convlog.Lookup(id)
	if errors.Is(err, convlog.ErrNotFound) && session != "" {
		// The request index is empty after a restart; the session file is
		// still there.
		detail, err = s.convlog.LookupInSession(id, session)
	}
	if errors.Is(err, convlog.ErrNotFound) {
		writeOpenAIError(w, http.StatusNotFound, "request_not_found", "invalid_request_error",
			"This request is not in the log: it is from before the last restart, or its log has expired.")
		return
	}
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "request_log_unreadable", "api_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, struct {
		*convlog.Detail
		Key *requestKeyView `json:"key,omitempty"`
	}{detail, s.loggedRequestKey(detail.Events)})
}

func decodeStrictJSON(r *http.Request, maxBytes int64, dst any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return errors.New("failed to read request body")
	}
	if int64(len(body)) > maxBytes {
		return errors.New("request body too large")
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return errors.New("invalid JSON request body")
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

func (s *Server) handleAdminReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	res, err := s.ReloadAccounts()
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "reload_failed", "invalid_request_error", err.Error())
		return
	}
	log.Printf("[admin] hot reloaded accounts total=%d enabled=%d added=%v removed=%v disabled=%v proxy_changed=%v",
		res.Total, res.Enabled, res.Added, res.Removed, res.Disabled, res.ProxyChanged)
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"reload": res,
	})
}

func (s *Server) handleAdminAccountProxy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req struct {
		ID       string  `json:"id"`
		ProxyURL *string `json:"proxy_url"`
	}
	if err := decodeStrictJSON(r, 8192, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	if req.ID == "" || req.ProxyURL == nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", "Both `id` and `proxy_url` fields are required (use empty string to clear or \"direct\" to bypass global proxy).")
		return
	}
	changed, status, err := s.store.SetAccountProxy(req.ID, *req.ProxyURL)
	if err != nil {
		code := http.StatusBadRequest
		if strings.Contains(err.Error(), "not found") {
			code = http.StatusNotFound
		}
		writeOpenAIError(w, code, "proxy_update_failed", "invalid_request_error", err.Error())
		return
	}
	if changed {
		s.manager.InvalidateConn(req.ID)
		log.Printf("[admin] updated outbound proxy account=%s proxy=%s", req.ID, netproxy.Redact(*req.ProxyURL))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"changed": changed,
		"account": status,
	})
}

func (s *Server) handleAdminProbeProxy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := decodeStrictJSON(r, 4096, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	acct, ok := s.store.GetAccount(strings.TrimSpace(req.ID))
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "account_not_found", "invalid_request_error", "Account not found.")
		return
	}
	egressIP, latencyMs, err := s.manager.ProbeProxy(r.Context(), acct, s.probeURL)
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "proxy_probe_failed", "api_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "ok",
		"id":         acct.ID,
		"proxy":      netproxy.Redact(s.store.EffectiveProxyURL(acct)),
		"egress_ip":  egressIP,
		"latency_ms": latencyMs,
	})
}

func (s *Server) handleAdminResetCooldown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if r.ContentLength != 0 {
		if err := decodeStrictJSON(r, 4096, &req); err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
			return
		}
	}
	cleared := s.store.ResetCooldown(strings.TrimSpace(req.ID))
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"cleared": cleared,
	})
}

func (s *Server) applyQuotaOrRateCooldown(acct auth.Account, evKind, msg, req string) {
	if evKind == "rate_limited" {
		d := s.store.MarkRateLimited(acct.ID, msg)
		log.Printf("[chat] rate_limited account=%s req=%s cooldown=%s", acct.ID, req, d.Round(time.Second))
		return
	}
	// usage_blocked: set immediate interim session cooldown so concurrent requests rotate away,
	// then query profile/usage (bounded 5s) to distinguish monthly vs session vs trial expiry.
	fallbackKind := auth.CooldownSessionQuota
	fallbackDur := 30 * time.Minute
	if strings.Contains(strings.ToLower(msg), "monthly") {
		fallbackKind = auth.CooldownMonthlyQuota
		fallbackDur = 6 * time.Hour
	}
	s.store.MarkCooldownWithKind(acct.ID, fallbackKind, fallbackDur, msg)

	if acct.TenantURL != "" && acct.AccessToken != "" {
		uctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		raw, err := s.manager.FetchUsage(uctx, acct)
		cancel()
		if err == nil {
			if q := quick.ParseQuota(raw); q != nil {
				if qKind, qDur := s.store.UpdateQuota(acct.ID, q); qKind != "" {
					log.Printf("[chat] usage_blocked classified account=%s req=%s kind=%s cooldown=%s (monthly=%d/%d session=%d/%d)",
						acct.ID, req, qKind, qDur.Round(time.Second), q.MonthlyUsed, q.MonthlyLimit, q.SessionUsed, q.SessionLimit)
					return
				}
			}
		}
	}
	log.Printf("[chat] usage_blocked account=%s req=%s kind=%s cooldown=%s", acct.ID, req, fallbackKind, fallbackDur)
}

func modelCatalogEntry(m models.ModelSpec, created int64) map[string]any {
	return map[string]any{
		"id":                 m.ID,
		"object":             "model",
		"created":            created,
		"owned_by":           m.OwnedBy,
		"context_length":     m.ContextWindow,
		"context_window":     m.ContextWindow,
		"max_output_tokens":  m.MaxOutputTokens,
		"supports_images":    m.SupportsImages,
		"supports_tool_call": m.SupportsToolCall,
		"supports_reasoning": m.SupportsReasoning,
		// The strongest reasoning_effort the tier runs; a higher one is lowered to it.
		"max_reasoning_effort": m.MaxEffort,
	}
}

// anthropicModels reports whether the caller reads the model list in
// Anthropic's shape. Claude clients send anthropic-version on every request,
// including /v1/models, where the two protocols disagree on the object.
func anthropicModels(r *http.Request) bool {
	return strings.TrimSpace(r.Header.Get("anthropic-version")) != ""
}

// anthropicModelCreated is the created_at every catalog model reports. The
// catalog carries no per-model date, and a value that moved per process would
// make clients treat an unchanged list as new.
const anthropicModelCreated = "2025-01-01T00:00:00Z"

// anthropicModelEntry is one model in Anthropic's shape. The tier ID is the
// ID and the display name says which tier it is, because Quick swaps the
// Claude model behind a tier without renaming it.
func anthropicModelEntry(id string) map[string]any {
	return map[string]any{
		"type":         "model",
		"id":           id,
		"display_name": anthropicDisplayName(id),
		"created_at":   anthropicModelCreated,
	}
}

func anthropicDisplayName(id string) string {
	rest, ok := strings.CutPrefix(id, "quick-")
	if !ok || rest == "" {
		return id
	}
	return "Quick " + strings.ToUpper(rest[:1]) + rest[1:]
}

// listedRouteEntries is every model_routes row's own entry on /v1/models,
// besides the three tiers which are always listed: a route both resolves a
// name a client sends and advertises it. A route not naming a valid tier
// (stale state between an edit and its validation) is skipped rather than
// shown broken; duplicate IDs collapse to the first.
func listedRouteEntries(created int64) []map[string]any {
	seen := map[string]bool{}
	var out []map[string]any
	for _, route := range models.Routes() {
		id := strings.TrimSpace(route.Pattern)
		if id == "" || seen[id] {
			continue
		}
		spec, ok := models.LookupCatalog(route.Tier)
		if !ok {
			continue
		}
		seen[id] = true
		entry := modelCatalogEntry(spec, created)
		entry["id"] = id
		out = append(out, entry)
	}
	return out
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	now := time.Now().Unix()
	data := make([]map[string]any, 0, len(models.Catalog))
	for _, m := range models.Catalog {
		data = append(data, modelCatalogEntry(m, now))
	}
	data = append(data, listedRouteEntries(now)...)
	data = s.filterModels(r, data)
	if anthropicModels(r) {
		writeAnthropicModelList(w, data)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   data,
	})
}

// writeAnthropicModelList answers GET /v1/models in Anthropic's shape. The
// filtering already happened on the OpenAI entries, so only the IDs are left
// to convert.
func writeAnthropicModelList(w http.ResponseWriter, data []map[string]any) {
	list := make([]map[string]any, 0, len(data))
	for _, entry := range data {
		id, _ := entry["id"].(string)
		if id == "" {
			continue
		}
		list = append(list, anthropicModelEntry(id))
	}
	var firstID, lastID any
	if len(list) > 0 {
		firstID, lastID = list[0]["id"], list[len(list)-1]["id"]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data":     list,
		"has_more": false,
		"first_id": firstID,
		"last_id":  lastID,
	})
}

func (s *Server) handleModelGet(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/models/")
	resolved, ok := models.Resolve(id, "")
	if !ok || !s.keyAllowsModel(r, id) {
		if anthropicModels(r) {
			// Anthropic names the missing model in the message and uses its
			// own error type, which clients switch on.
			writeAnthropicError(w, http.StatusNotFound, "not_found_error", "model: "+id)
			return
		}
		writeOpenAIError(w, http.StatusNotFound, "model_not_found", "invalid_request_error", fmt.Sprintf("Model %q not found.", id))
		return
	}
	spec, _ := models.LookupCatalog(resolved.CanonicalID)
	if anthropicModels(r) {
		writeJSON(w, http.StatusOK, anthropicModelEntry(spec.ID))
		return
	}
	writeJSON(w, http.StatusOK, modelCatalogEntry(spec, time.Now().Unix()))
}

type retryDirective struct {
	kind      string // "", "stale_conn", "auth_refresh", "rotate_account"
	eventKind string // upstream event kind for stream usage/rate errors, e.g. usage_blocked
	errMsg    string
	// rotateBlocked marks a retryable/rotatable failure that could not be
	// retried or rotated only because the request's rotation cap or pool was
	// exhausted. pumpTurn already answered the client with its normal
	// terminal status and code.
	rotateBlocked bool
	status        string // "ok" or error code
	httpStatus    int
	backoff       time.Duration
	usage         *quick.TurnUsage
	toolCalls     int
	finish        string    // the reply's finish reason when it finished
	firstOut      time.Time // when the first reply output reached the sink; zero when none
	firstText     time.Time // when Quick sent the first reply text, before any filter; zero when none
}

// chatMetrics is one finished request as the metrics feed records it.
type chatMetrics struct {
	id string
	// model is the name the client asked for, kept for display only: a key
	// holder can vary it per request, so it never labels a counter or a map.
	model string
	// catalogModel is the tier the request resolved to, the model label when
	// Quick reported no served model.
	catalogModel string
	account      string
	stream       bool
	started      time.Time
	status       string
	httpStatus   int
	usage        *quick.TurnUsage
	// local is the gateway's own count of the request (billing.go), made
	// for every key; billedLocal says the key is charged it, not usage.
	local       *quick.TurnUsage
	billedLocal bool
	toolCalls   int
	ttft        time.Duration // 0 when no reply output reached the client
	sessionID   string
	sessionNew  bool
	// apiKey is the inference key the request used, "" for the console.
	apiKey string
	// cached marks a request answered from the reply cache.
	cached bool
	// warm marks a request whose answering attempt ran on a spare socket.
	warm bool
	// quotaLoads is what each attempt asked of its account's quota.
	quotaLoads []telemetry.QuotaLoad
}

// modelLabel is the model a turn is recorded under: the served model when
// Quick reported one, else the catalog tier the request resolved to, else
// "unknown". Never the client's string, which a key holder can vary per
// request and so grow every table keyed by model. clientModelName names both
// forms, so one model never splits into two rows.
func (m chatMetrics) modelLabel() string {
	if id := servedModelID(m.usage); id != "" {
		return clientModelName(id)
	}
	if m.catalogModel != "" {
		return clientModelName(m.catalogModel)
	}
	return "unknown"
}

// recordChatMetrics books a finished request, or after BeginHandoff hands it
// to the successor, which books it there (applyChatMetrics).
func (s *Server) recordChatMetrics(m chatMetrics) {
	at := time.Now()
	s.handoff.mu.RLock()
	defer s.handoff.mu.RUnlock()
	if send := s.handoff.send; send != nil {
		tail := newChatTail(m, at)
		send(requestTailKind, requestTail{Chat: &tail})
		return
	}
	s.applyChatMetrics(m, at)
}

// applyChatMetrics books m as finished at at: the statistics, the Prometheus
// counters, the health window, the key's usage.
func (s *Server) applyChatMetrics(m chatMetrics, at time.Time) {
	latency := at.Sub(m.started)
	s.prom.observeTurn(m, latency)
	requestedModel := m.model
	if requestedModel == "" {
		requestedModel = m.catalogModel
	}
	rec := telemetry.RequestRecord{
		ID:             m.id,
		Timestamp:      at.Unix(),
		Model:          m.modelLabel(),
		RequestedModel: requestedModel,
		AccountID:      m.account,
		Stream:         m.stream,
		ToolCalls:      m.toolCalls,
		Status:         m.status,
		HTTPStatus:     m.httpStatus,
		LatencyMs:      latency.Milliseconds(),
		TTFTMs:         m.ttft.Milliseconds(),
		SessionID:      m.sessionID,
		SessionNew:     m.sessionNew,
		Cached:         m.cached,
		Warm:           m.warm,
	}
	if m.ttft > 0 && rec.TTFTMs == 0 {
		// Sub-millisecond output is still output; 0 would read as "none".
		rec.TTFTMs = 1
	}
	if rec.TTFTMs > rec.LatencyMs {
		rec.LatencyMs = rec.TTFTMs
	}
	u := m.usage
	if u != nil {
		rec.InputTokens = u.InputTokens
		rec.OutputTokens = u.OutputTokens
		rec.CacheReadTokens = u.CacheReadTokens
		rec.CacheWriteTokens = u.CacheWriteTokens
		rec.TotalTokens = u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens + u.OutputTokens
		rec.CostUSD = u.CostUSD
		rec.ServedModel = servedModelID(u)
	}
	if l := m.local; l != nil {
		rec.Local = &telemetry.TokenCount{
			InputTokens: l.InputTokens, CacheReadTokens: l.CacheReadTokens, CacheWriteTokens: l.CacheWriteTokens,
			OutputTokens: l.OutputTokens, TotalTokens: l.TotalTokens,
		}
		rec.BilledLocal = m.billedLocal
	}
	s.metrics.Record(rec)
	for _, l := range m.quotaLoads {
		s.metrics.RecordQuotaLoad(l)
	}
	s.history.Add(rec)
	if !m.cached {
		// A hit says nothing about how Quick is doing.
		s.health.Record(m.httpStatus, rec.TTFTMs)
	}
	// The statistics above keep what Quick reported; the key is charged what
	// it is billed.
	charged := u
	if m.billedLocal {
		charged = m.local
	}
	var in, read, write, out int64
	if charged != nil {
		in, read, write, out = int64(charged.InputTokens), int64(charged.CacheReadTokens), int64(charged.CacheWriteTokens), int64(charged.OutputTokens)
	}
	total := in + read + write + out
	s.chargeKey(m.apiKey, total)
	if m.apiKey != "" && (rec.ServedModel != "" || total > 0) {
		s.keys.RecordUsage(m.apiKey, at.UTC().Format("2006-01-02"), m.modelLabel(), in, read, write, out)
	}
}

// ---------------------------------------------------------------------------
// OpenAI Streaming (SSE) & Non-Streaming response builders
// ---------------------------------------------------------------------------

type openAIUsage struct {
	PromptTokens             int                 `json:"prompt_tokens"`
	CompletionTokens         int                 `json:"completion_tokens"`
	TotalTokens              int                 `json:"total_tokens"`
	PromptTokensDetails      *promptTokenDetails `json:"prompt_tokens_details,omitempty"`
	CacheReadInputTokens     int                 `json:"cache_read_input_tokens,omitempty"`
	PromptCacheHitTokens     int                 `json:"prompt_cache_hit_tokens,omitempty"`
	CacheCreationInputTokens int                 `json:"cache_creation_input_tokens,omitempty"`
}

// promptTokenDetails is where OpenAI-format billing (new-api and similar)
// reads the cache split. A cache write reported only at the top level of usage
// is not found there, and its tokens are billed as plain input.
type promptTokenDetails struct {
	CachedTokens             int `json:"cached_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
	// CacheWriteTokens is OpenAI's native cache-write count, next to the
	// cache_creation_input_tokens new-api and similar platforms already read.
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
}

func toOpenAIUsage(u *quick.TurnUsage) *openAIUsage {
	if u == nil {
		return nil
	}
	promptTok := u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens
	if promptTok == 0 && u.TotalTokens > u.OutputTokens {
		promptTok = u.TotalTokens - u.OutputTokens
	}
	out := &openAIUsage{
		PromptTokens:     promptTok,
		CompletionTokens: u.OutputTokens,
		TotalTokens:      promptTok + u.OutputTokens,
	}
	if u.CacheReadTokens > 0 || u.CacheWriteTokens > 0 {
		out.PromptTokensDetails = &promptTokenDetails{
			CachedTokens:             u.CacheReadTokens,
			CacheCreationInputTokens: u.CacheWriteTokens,
			CacheWriteTokens:         u.CacheWriteTokens,
		}
	}
	if u.CacheReadTokens > 0 {
		out.CacheReadInputTokens = u.CacheReadTokens
		out.PromptCacheHitTokens = u.CacheReadTokens
	}
	if u.CacheWriteTokens > 0 {
		out.CacheCreationInputTokens = u.CacheWriteTokens
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeOpenAIError(w http.ResponseWriter, status int, code, errType, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    errType,
			"code":    code,
		},
	})
}

// openAIErrorType names a 400 invalid_request_error, as OpenAI does for a
// request it cannot accept (a context overflow); every other status keeps the
// api_error the sinks reported before.
func openAIErrorType(status int) string {
	if status == http.StatusBadRequest {
		return "invalid_request_error"
	}
	return "api_error"
}
