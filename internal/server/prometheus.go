package server

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/buildinfo"
)

// promDurationBuckets is the fixed latency ladder for the two histograms.
var promDurationBuckets = []float64{0.5, 1, 2, 5, 10, 20, 30, 60, 120, 300, 600}

const promMaxLabel = 64

// promHistogram counts observations in the fixed buckets; the last bucket is
// everything above the ladder (the +Inf bucket).
type promHistogram struct {
	buckets []int64
	sum     float64
	count   int64
}

func newPromHistogram() *promHistogram {
	return &promHistogram{buckets: make([]int64, len(promDurationBuckets)+1)}
}

func (h *promHistogram) observe(seconds float64) {
	h.sum += seconds
	h.count++
	for i, upper := range promDurationBuckets {
		if seconds <= upper {
			h.buckets[i]++
			return
		}
	}
	h.buckets[len(h.buckets)-1]++
}

type promRequestKey struct{ protocol, status, code, model string }
type promTokenKey struct{ kind, model string }
type promPriorityKey struct{ tier, fallback string }

// promMetrics is the exposition state the server records as turns finish.
// Labels are bounded on the way in: model names are sanitized and capped.
type promMetrics struct {
	mu       sync.Mutex
	requests map[promRequestKey]int64
	duration map[string]*promHistogram
	ttft     map[string]*promHistogram
	tokens   map[promTokenKey]int64
	alerts   map[string]int64
	// rotationStops counts requests by why account rotation stopped
	// (normalizeStopReason), see docs/internal/gateway-ban-hardening-plan.md
	// task 1.
	rotationStops map[string]int64
	// priorityPicks and priorityEvents observe the soft scheduling policy
	// (docs/internal/gateway-ban-hardening-plan.md task 3); both labels are
	// normalized to small fixed sets.
	priorityPicks  map[promPriorityKey]int64
	priorityEvents map[string]int64
	// cacheRejects says why a request was not eligible for the reply cache:
	// tools, images, directive, multi_turn, choice, role, empty, non_text,
	// empty_text, too_long, time_sensitive, url, disabled. It is how you see
	// whether relaxing one rule would catch more repeated requests.
	cacheRejects map[string]int64
}

func newPromMetrics() *promMetrics {
	return &promMetrics{
		requests:       make(map[promRequestKey]int64),
		duration:       make(map[string]*promHistogram),
		ttft:           make(map[string]*promHistogram),
		tokens:         make(map[promTokenKey]int64),
		alerts:         make(map[string]int64),
		rotationStops:  make(map[string]int64),
		priorityPicks:  make(map[promPriorityKey]int64),
		priorityEvents: make(map[string]int64),
		cacheRejects:   make(map[string]int64),
	}
}

// normalizeStopReason keeps the rotation-stop counter's cardinality bounded
// to the categories task 1 asks for; any other terminal reason (an ordinary
// error code unrelated to rotation) is counted as "other" here, though it is
// still recorded in full on the per-request rotation_summary diagnostic.
func normalizeStopReason(reason string) string {
	switch reason {
	case "ok", "rotation_cap", "same_error", "client_gone", "no_account":
		return reason
	}
	return "other"
}

// countRotationStop books one request against the rotation-stop counter.
func (p *promMetrics) countRotationStop(reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rotationStops[normalizeStopReason(reason)]++
}

func normalizePriorityTier(tier string) string {
	switch tier {
	case auth.PriorityTierDrain, auth.PriorityTierProven, auth.PriorityTierFresh, auth.PriorityTierUnknown:
		return tier
	}
	return auth.PriorityTierUnknown
}

func normalizePriorityFallback(fallback string) string {
	switch fallback {
	case auth.PriorityFallbackOff, auth.PriorityFallbackNone, auth.PriorityFallbackDrain,
		auth.PriorityFallbackDrainEmpty, auth.PriorityFallbackDrainFallback,
		auth.PriorityFallbackFreshBlocked, auth.PriorityFallbackNoStockFresh,
		auth.PriorityFallbackFreeFresh, auth.PriorityFallbackCapacityUnknown,
		auth.PriorityFallbackRunwayFresh, auth.PriorityFallbackRunwayUnknown,
		auth.PriorityFallbackTrialFresh, auth.PriorityFallbackHysteresisFresh,
		"sticky", "pending", "warm_spare":
		return fallback
	}
	return "other"
}

func normalizePriorityEvent(event string) string {
	switch event {
	case "classify_simple", "classify_normal", "fresh_reserve_triggered", "fresh_reserve_blocked",
		"drain_selected", "drain_fallback", "drain_usage_blocked", "drain_retry", "drain_failure",
		"warm_spare_empty", "warm_spare_unavailable", "warm_spare_skipped":
		return event
	}
	return "other"
}

func (p *promMetrics) countPriorityPick(tier, fallback string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.priorityPicks[promPriorityKey{tier: normalizePriorityTier(tier), fallback: normalizePriorityFallback(fallback)}]++
}

// countCacheReject counts one request the reply cache passed over, by reason.
func (p *promMetrics) countCacheReject(reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cacheRejects[reason]++
}

func (p *promMetrics) countPriorityEvent(event string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.priorityEvents[normalizePriorityEvent(event)]++
}

// protocolForID reads the protocol from the request id the edge assigned.
func protocolForID(id string) string {
	switch {
	case strings.HasPrefix(id, "chatcmpl-"):
		return "chat"
	case strings.HasPrefix(id, "msg_"):
		return "messages"
	case strings.HasPrefix(id, "resp_"):
		return "responses"
	}
	return "other"
}

// promLabel keeps label values to a safe, bounded alphabet.
func promLabel(value string) string {
	value = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == ':', r == '-':
			return r
		}
		return '_'
	}, value)
	if len(value) > promMaxLabel {
		value = value[:promMaxLabel]
	}
	return value
}

// promEscape escapes a label value for the text exposition format.
func promEscape(value string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(value)
}

// observeTurn records one finished turn: requests, both histograms and the
// token counters. The label model is the served model when Quick reported one,
// else the catalog tier, never the client's string (see chatMetrics.modelLabel).
func (p *promMetrics) observeTurn(m chatMetrics, took time.Duration) {
	if m.id == "" {
		return
	}
	protocol := protocolForID(m.id)
	model := promLabel(m.modelLabel())
	latency := took.Seconds()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests[promRequestKey{protocol: protocol, status: strconv.Itoa(m.httpStatus), code: promLabel(m.status), model: model}]++
	h := p.duration[protocol]
	if h == nil {
		h = newPromHistogram()
		p.duration[protocol] = h
	}
	h.observe(latency)
	if m.ttft > 0 {
		t := p.ttft[protocol]
		if t == nil {
			t = newPromHistogram()
			p.ttft[protocol] = t
		}
		t.observe(m.ttft.Seconds())
	}
	if u := m.usage; u != nil {
		p.tokens[promTokenKey{"input", model}] += int64(u.InputTokens)
		p.tokens[promTokenKey{"cache_read", model}] += int64(u.CacheReadTokens)
		p.tokens[promTokenKey{"cache_write", model}] += int64(u.CacheWriteTokens)
		p.tokens[promTokenKey{"output", model}] += int64(u.OutputTokens)
	}
}

func (p *promMetrics) countAlert(event string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.alerts[event]++
}

// handleMetrics serves GET /metrics to an administrator session or an admin
// key; an inference key never reads it.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	if !s.metricsAuthorized(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="metrics"`)
		writeOpenAIError(w, http.StatusUnauthorized, "metrics_auth_required", "authentication_error",
			"Metrics require an administrator: a console session or an admin API key.")
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	s.writePrometheus(w, time.Now())
}

func (s *Server) metricsAuthorized(r *http.Request) bool {
	if _, _, ok := s.sessionFromRequest(r); ok {
		return true
	}
	return s.hasAdminAPIKey(r)
}

func (s *Server) writePrometheus(w io.Writer, now time.Time) {
	p := s.prom
	p.mu.Lock()
	requests := make(map[promRequestKey]int64, len(p.requests))
	for key, value := range p.requests {
		requests[key] = value
	}
	duration := make(map[string]*promHistogram, len(p.duration))
	for protocol, h := range p.duration {
		duration[protocol] = h.clone()
	}
	ttft := make(map[string]*promHistogram, len(p.ttft))
	for protocol, h := range p.ttft {
		ttft[protocol] = h.clone()
	}
	tokens := make(map[promTokenKey]int64, len(p.tokens))
	for key, value := range p.tokens {
		tokens[key] = value
	}
	alerts := make(map[string]int64, len(p.alerts))
	for event, value := range p.alerts {
		alerts[event] = value
	}
	rotationStops := make(map[string]int64, len(p.rotationStops))
	for reason, value := range p.rotationStops {
		rotationStops[reason] = value
	}
	priorityPicks := make(map[promPriorityKey]int64, len(p.priorityPicks))
	for key, value := range p.priorityPicks {
		priorityPicks[key] = value
	}
	priorityEvents := make(map[string]int64, len(p.priorityEvents))
	for event, value := range p.priorityEvents {
		priorityEvents[event] = value
	}
	cacheRejects := make(map[string]int64, len(p.cacheRejects))
	for reason, value := range p.cacheRejects {
		cacheRejects[reason] = value
	}
	p.mu.Unlock()

	var b strings.Builder
	info := buildinfo.Get()
	fmt.Fprintf(&b, "# HELP quick2api_build_info Build information.\n")
	fmt.Fprintf(&b, "# TYPE quick2api_build_info gauge\n")
	fmt.Fprintf(&b, "quick2api_build_info{commit=%q,version=%q} 1\n", promEscape(info.Commit), promEscape(info.Version))

	fmt.Fprintf(&b, "# HELP quick2api_requests_total API requests by protocol, HTTP status, error code and model.\n")
	fmt.Fprintf(&b, "# TYPE quick2api_requests_total counter\n")
	requestKeys := make([]promRequestKey, 0, len(requests))
	for key := range requests {
		requestKeys = append(requestKeys, key)
	}
	sort.Slice(requestKeys, func(i, j int) bool {
		a, b := requestKeys[i], requestKeys[j]
		if a.protocol != b.protocol {
			return a.protocol < b.protocol
		}
		if a.status != b.status {
			return a.status < b.status
		}
		if a.code != b.code {
			return a.code < b.code
		}
		return a.model < b.model
	})
	for _, key := range requestKeys {
		fmt.Fprintf(&b, "quick2api_requests_total{code=%q,model=%q,protocol=%q,status=%q} %d\n",
			promEscape(key.code), promEscape(key.model), promEscape(key.protocol), promEscape(key.status), requests[key])
	}

	writePromHistograms(&b, "quick2api_request_duration_seconds", "Request latency in seconds.", duration)
	writePromHistograms(&b, "quick2api_ttft_seconds", "Time to first output in seconds.", ttft)

	fmt.Fprintf(&b, "# HELP quick2api_tokens_total Tokens by kind and model.\n")
	fmt.Fprintf(&b, "# TYPE quick2api_tokens_total counter\n")
	tokenKeys := make([]promTokenKey, 0, len(tokens))
	for key := range tokens {
		tokenKeys = append(tokenKeys, key)
	}
	sort.Slice(tokenKeys, func(i, j int) bool {
		if tokenKeys[i].kind != tokenKeys[j].kind {
			return tokenKeys[i].kind < tokenKeys[j].kind
		}
		return tokenKeys[i].model < tokenKeys[j].model
	})
	for _, key := range tokenKeys {
		fmt.Fprintf(&b, "quick2api_tokens_total{kind=%q,model=%q} %d\n",
			promEscape(key.kind), promEscape(key.model), tokens[key])
	}

	fmt.Fprintf(&b, "# HELP quick2api_rotation_stops_total Requests by why account rotation stopped: ok, rotation_cap (max_account_rotations), same_error (same_error_stop_count), client_gone, no_account, or other.\n")
	fmt.Fprintf(&b, "# TYPE quick2api_rotation_stops_total counter\n")
	reasonKeys := make([]string, 0, len(rotationStops))
	for reason := range rotationStops {
		reasonKeys = append(reasonKeys, reason)
	}
	sort.Strings(reasonKeys)
	for _, reason := range reasonKeys {
		fmt.Fprintf(&b, "quick2api_rotation_stops_total{reason=%q} %d\n", promEscape(reason), rotationStops[reason])
	}

	fmt.Fprintf(&b, "# HELP quick2api_priority_picks_total New-conversation account selections by priority tier and fallback reason.\n")
	fmt.Fprintf(&b, "# TYPE quick2api_priority_picks_total counter\n")
	pickKeys := make([]promPriorityKey, 0, len(priorityPicks))
	for key := range priorityPicks {
		pickKeys = append(pickKeys, key)
	}
	sort.Slice(pickKeys, func(i, j int) bool {
		if pickKeys[i].tier != pickKeys[j].tier {
			return pickKeys[i].tier < pickKeys[j].tier
		}
		return pickKeys[i].fallback < pickKeys[j].fallback
	})
	for _, key := range pickKeys {
		fmt.Fprintf(&b, "quick2api_priority_picks_total{tier=%q,fallback=%q} %d\n",
			promEscape(key.tier), promEscape(key.fallback), priorityPicks[key])
	}
	fmt.Fprintf(&b, "# HELP quick2api_priority_events_total Soft scheduling observation events: classify_simple, classify_normal, fresh_reserve_triggered, fresh_reserve_blocked, drain_selected, drain_fallback, drain_usage_blocked, drain_retry, drain_failure, or other.\n")
	fmt.Fprintf(&b, "# TYPE quick2api_priority_events_total counter\n")
	priorityEventKeys := make([]string, 0, len(priorityEvents))
	for event := range priorityEvents {
		priorityEventKeys = append(priorityEventKeys, event)
	}
	sort.Strings(priorityEventKeys)
	for _, event := range priorityEventKeys {
		fmt.Fprintf(&b, "quick2api_priority_events_total{event=%q} %d\n", promEscape(event), priorityEvents[event])
	}

	// The warm-spare pool: how many spares it holds and why a spare was
	// handed back unused. A pool that is not empty but never serves a new
	// conversation shows up here.
	drops := s.manager.SpareDrops()
	dropKeys := make([]string, 0, len(drops))
	for reason := range drops {
		dropKeys = append(dropKeys, reason)
	}
	sort.Strings(dropKeys)
	fmt.Fprintf(&b, "# HELP quick2api_warm_spares Spare sockets held ready for the next new conversation.\n")
	fmt.Fprintf(&b, "# TYPE quick2api_warm_spares gauge\n")
	fmt.Fprintf(&b, "quick2api_warm_spares %d\n", s.manager.WarmSpares())
	fmt.Fprintf(&b, "# HELP quick2api_warm_spare_drops_total Spares handed back unused, by reason.\n")
	fmt.Fprintf(&b, "# TYPE quick2api_warm_spare_drops_total counter\n")
	for _, reason := range dropKeys {
		fmt.Fprintf(&b, "quick2api_warm_spare_drops_total{reason=%q} %d\n", promEscape(reason), drops[reason])
	}

	// Why the reply cache passed a request over. Relaxing a rule without
	// this would be a guess; with it, the biggest bar is the target.
	cacheRejectKeys := make([]string, 0, len(cacheRejects))
	for reason := range cacheRejects {
		cacheRejectKeys = append(cacheRejectKeys, reason)
	}
	sort.Strings(cacheRejectKeys)
	fmt.Fprintf(&b, "# HELP quick2api_reply_cache_rejects_total Requests not eligible for the reply cache, by reason.\n")
	fmt.Fprintf(&b, "# TYPE quick2api_reply_cache_rejects_total counter\n")
	for _, reason := range cacheRejectKeys {
		fmt.Fprintf(&b, "quick2api_reply_cache_rejects_total{reason=%q} %d\n", promEscape(reason), cacheRejects[reason])
	}

	fmt.Fprintf(&b, "# HELP quick2api_alerts_sent_total Alerts delivered to the webhook by event.\n")
	fmt.Fprintf(&b, "# TYPE quick2api_alerts_sent_total counter\n")
	alertKeys := make([]string, 0, len(alerts))
	for event := range alerts {
		alertKeys = append(alertKeys, event)
	}
	sort.Strings(alertKeys)
	for _, event := range alertKeys {
		fmt.Fprintf(&b, "quick2api_alerts_sent_total{event=%q} %d\n", promEscape(promLabel(event)), alerts[event])
	}

	states := map[string]int{"auth_lost": 0, "available": 0, "cooling": 0, "disabled": 0}
	for _, st := range s.store.Statuses() {
		states[accountMetricState(st)]++
	}
	fmt.Fprintf(&b, "# HELP quick2api_accounts Accounts by state.\n")
	fmt.Fprintf(&b, "# TYPE quick2api_accounts gauge\n")
	for _, state := range []string{"auth_lost", "available", "cooling", "disabled"} {
		fmt.Fprintf(&b, "quick2api_accounts{state=%q} %d\n", state, states[state])
	}

	fmt.Fprintf(&b, "# HELP quick2api_connections_active Open Quick connections.\n")
	fmt.Fprintf(&b, "# TYPE quick2api_connections_active gauge\n")
	fmt.Fprintf(&b, "quick2api_connections_active %d\n", s.manager.ActiveConnections())

	capacity := s.store.Capacity(now)
	fmt.Fprintf(&b, "# HELP quick2api_capacity_monthly_units_left Monthly quota units the readings leave.\n")
	fmt.Fprintf(&b, "# TYPE quick2api_capacity_monthly_units_left gauge\n")
	fmt.Fprintf(&b, "quick2api_capacity_monthly_units_left %d\n", capacity.MonthlyUnitsLeft)
	fmt.Fprintf(&b, "# HELP quick2api_capacity_burn_per_hour Observed monthly quota burn per hour.\n")
	fmt.Fprintf(&b, "# TYPE quick2api_capacity_burn_per_hour gauge\n")
	fmt.Fprintf(&b, "quick2api_capacity_burn_per_hour %s\n", promFloat(capacity.BurnPerHour))
	fmt.Fprintf(&b, "# HELP quick2api_capacity_runway_hours Hours until the monthly quota runs out.\n")
	fmt.Fprintf(&b, "# TYPE quick2api_capacity_runway_hours gauge\n")
	if capacity.RunwayHours != nil {
		fmt.Fprintf(&b, "quick2api_capacity_runway_hours %s\n", promFloat(*capacity.RunwayHours))
	}

	_, _ = io.WriteString(w, b.String())
}

func (h *promHistogram) clone() *promHistogram {
	c := *h
	c.buckets = append([]int64(nil), h.buckets...)
	return &c
}

func writePromHistograms(b *strings.Builder, name, help string, histograms map[string]*promHistogram) {
	fmt.Fprintf(b, "# HELP %s %s\n", name, help)
	fmt.Fprintf(b, "# TYPE %s histogram\n", name)
	protocols := make([]string, 0, len(histograms))
	for protocol := range histograms {
		protocols = append(protocols, protocol)
	}
	sort.Strings(protocols)
	for _, protocol := range protocols {
		h := histograms[protocol]
		cumulative := int64(0)
		for i, upper := range promDurationBuckets {
			cumulative += h.buckets[i]
			fmt.Fprintf(b, "%s_bucket{protocol=%q,le=%q} %d\n", name, promEscape(protocol), promFloat(upper), cumulative)
		}
		cumulative += h.buckets[len(promDurationBuckets)]
		fmt.Fprintf(b, "%s_bucket{protocol=%q,le=\"+Inf\"} %d\n", name, promEscape(protocol), cumulative)
		fmt.Fprintf(b, "%s_sum{protocol=%q} %s\n", name, promEscape(protocol), promFloat(h.sum))
		fmt.Fprintf(b, "%s_count{protocol=%q} %d\n", name, promEscape(protocol), h.count)
	}
}

// promFloat formats a sample value without an exponent, which the text format
// accepts; -1 precision keeps the shortest round-tripping form.
func promFloat(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

// accountMetricState maps a status to one of the bounded metric labels.
func accountMetricState(st auth.AccountStatus) string {
	switch {
	case st.Disabled:
		return "disabled"
	case st.AuthState != "":
		return "auth_lost"
	case st.CooldownRemainingSec > 0:
		return "cooling"
	}
	return "available"
}
