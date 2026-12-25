package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
	"quick2api/internal/models"
	"quick2api/internal/quick"
)

var errBodyTooLarge = errors.New("request body too large")

// readBody reads a request body of at most maxBody bytes. A larger body is
// drained a little further before the error goes out: a server that answers
// and closes while the client is still sending makes most clients see a
// connection reset instead of the 413.
func readBody(w http.ResponseWriter, r *http.Request, maxBody int64) ([]byte, error) {
	if maxBody <= 0 {
		maxBody = 64 << 20
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return nil, errors.New("failed to read request body")
	}
	if int64(len(body)) > maxBody {
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(oversizeDrainTime))
		_, _ = io.CopyN(io.Discard, r.Body, oversizeDrainBytes)
		return nil, fmt.Errorf("%w: exceeds %d MB limit", errBodyTooLarge, maxBody>>20)
	}
	return body, nil
}

// oversizeDrainBytes and oversizeDrainTime bound how much of an oversized body
// is read and discarded before the 413 is sent.
const (
	oversizeDrainBytes = 8 << 20
	oversizeDrainTime  = 2 * time.Second
)

// trailingToolResultIDs names the tool calls the request's last message
// answers.
func trailingToolResultIDs(messages []chat.Message) []string {
	if len(messages) == 0 {
		return nil
	}
	results := messages[len(messages)-1].ResultBlocks()
	ids := make([]string, 0, len(results))
	for _, result := range results {
		ids = append(ids, result.ToolUseID)
	}
	return ids
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, maxBody int64, dst any) error {
	body, err := readBody(w, r, maxBody)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("malformed JSON request body: %w", err)
	}
	return nil
}

func writeBodyError(w http.ResponseWriter, err error) {
	if errors.Is(err, errBodyTooLarge) {
		writeOpenAIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "invalid_request_error", err.Error())
		return
	}
	writeOpenAIError(w, http.StatusBadRequest, "invalid_json", "invalid_request_error", err.Error())
}

// startTurn picks the conversation's account and opens or resumes its session.
// A recently used account for the same history prefix is preferred while it
// remains available. On failure it returns the account that failed, so the
// caller can rotate away from it. retryRefusal lets the turn fail retryably
// on a reply that only refuses the client tools (quick.TurnRequest). The
// returned drainSelected is true only when the soft picker actually chose a
// drain-pool account (including a warm spare allowed by that same policy);
// sticky/pending routes and off/observe always return false. commitHysteresis
// is true only for a request's first selection attempt.
func (s *Server) startTurn(ctx context.Context, target models.ResolvedTarget, request chat.Request, exclude, allowed map[string]bool, retryRefusal, simple, avoidDrain, commitHysteresis bool, onlyAccount string, rl *requestLog) (auth.Account, <-chan quick.StreamEvent, bool, error) {
	selector := s.keyAccountSelectorFromContext(ctx, target.RequestedModel, target.CanonicalID)
	prefix := request.Messages
	if len(prefix) > 0 {
		prefix = prefix[:len(prefix)-1]
	}
	if len(prefix) > 0 {
		stickyKey := chat.Key("", target.AgentMode, request.System, prefix)
		if accountID := s.manager.StickyAccount(stickyKey); accountID != "" && selector.Permits(accountID) && !exclude[accountID] && (allowed == nil || allowed[accountID]) && (onlyAccount == "" || accountID == onlyAccount) {
			if acct, err := s.store.EnsureAvailable(ctx, accountID); err == nil {
				s.notePriorityRoute(accountID, "sticky", simple, false, rl)
				acct, events, err := s.turnWithRefresh(ctx, acct, target, request, true, retryRefusal, false, rl)
				return acct, events, false, err
			}
		}
	}

	// A request carrying tool results answers calls a session is waiting for,
	// and that session is found by its calls (quick.Manager.takePending): the
	// request has to reach the account holding it, or another account imports
	// the history instead and the session waits out its retire time (240 s).
	if ids := trailingToolResultIDs(request.Messages); len(ids) > 0 {
		if id := s.manager.PendingAccount(ids); id != "" && selector.Permits(id) && !exclude[id] && (allowed == nil || allowed[id]) && (onlyAccount == "" || id == onlyAccount) {
			if acct, err := s.store.EnsureAvailable(ctx, id); err == nil {
				if s.conf().Debug {
					log.Printf("[chat] waiting for these tool results: account=%s req=%s", id, requestID(ctx))
				}
				s.notePriorityRoute(id, "pending", simple, false, rl)
				acct, events, err := s.turnWithRefresh(ctx, acct, target, request, false, retryRefusal, false, rl)
				return acct, events, false, err
			}
		}
	}

	// A spare socket was dialed on an account drawn the way the pick below
	// draws one, so a new conversation sent there skips the dial and spreads
	// over the accounts as before. An account that cannot serve is passed over.
	// Under soft priority policy a spare is used only when that same policy
	// would pick its account for this request (so a simple drain request does
	// not bypass the drain pool, and a normal request does not land on a
	// low-balance account).
	baseOpts := auth.PickOptions{Exclude: exclude, Allowed: allowed, Selector: selector, Load: s.manager.ConnectionLoad, Simple: simple && !avoidDrain, CommitHysteresis: commitHysteresis, AutoRelease: true, OnlyAccount: onlyAccount}
	spares := s.manager.WarmSpareAccounts()
	if len(spares) == 0 {
		s.prom.countPriorityEvent("warm_spare_empty")
	}
	for _, id := range spares {
		if !selector.Permits(id) || exclude[id] || (allowed != nil && !allowed[id]) || (onlyAccount != "" && id != onlyAccount) {
			s.prom.countPriorityEvent("warm_spare_skipped")
			continue
		}
		ok, drainSelected := s.store.AccountAllowedForNewTurn(id, baseOpts)
		if !ok {
			s.prom.countPriorityEvent("warm_spare_skipped")
			continue
		}
		if acct, err := s.store.EnsureAvailable(ctx, id); err == nil {
			s.notePriorityRoute(id, "warm_spare", simple, drainSelected, rl)
			acct, events, err := s.turnWithRefresh(ctx, acct, target, request, false, retryRefusal, s.simpleOneShotNoSticky(simple, drainSelected), rl)
			return acct, events, drainSelected, err
		} else {
			s.prom.countPriorityEvent("warm_spare_unavailable")
		}
	}

	// Prefer an account with a free connection; fall back to the plain pick so
	// a full pool still rotates and queues. Among the candidates the store
	// draws by quota left, free connections and recent health. Saturation is
	// separate from request-level exclude: a normal request queues for a
	// saturated non-drain stock account instead of falling back to drain.
	saturated := make(map[string]bool)
	for _, status := range s.store.Statuses() {
		if selector.Permits(status.ID) && !exclude[status.ID] && (allowed == nil || allowed[status.ID]) && s.manager.Saturated(status.ID) {
			saturated[status.ID] = true
		}
	}
	pickOpts := baseOpts
	pickOpts.Saturated = saturated
	res, err := s.store.PickAccountPolicy(ctx, pickOpts)
	if err != nil && len(saturated) > 0 {
		// Only saturated accounts are left. Dialing one costs a user-info
		// round trip and ends in the same connection limit, so the request
		// queues for a free connection instead of trying each account.
		retryOpts := pickOpts
		retryOpts.Saturated = nil
		retryOpts.CommitHysteresis = false
		if _, err = s.store.PickAccountPolicy(ctx, retryOpts); err == nil {
			return auth.Account{}, nil, false, quick.PoolSaturated()
		}
	}
	if err != nil {
		if errors.Is(err, auth.ErrAllCoolingDown) && (selector == nil || selector.Allowed == nil) {
			s.notePoolExhausted(s.store.AccountCountForSelector(selector))
		}
		return auth.Account{}, nil, false, err
	}
	s.notePriorityPick(res, "pick", rl)
	acct, events, err := s.turnWithRefresh(ctx, res.Account, target, request, false, retryRefusal, s.simpleOneShotNoSticky(simple, res.DrainSelected), rl)
	return acct, events, res.DrainSelected, err
}

// turnWithRefresh retries once after a rejected token.
func (s *Server) turnWithRefresh(ctx context.Context, acct auth.Account, target models.ResolvedTarget, request chat.Request, sticky, retryRefusal, noSticky bool, rl *requestLog) (auth.Account, <-chan quick.StreamEvent, error) {
	req := requestID(ctx)
	for range 2 {
		events, route, err := s.manager.Turn(ctx, acct, quick.TurnRequest{
			RequestID:       req,
			Customer:        requestKeyHash(ctx),
			AgentMode:       target.AgentMode,
			ThinkingEffort:  target.ThinkingEffort,
			UserLocale:      s.conf().UserLocale,
			UserTimezone:    s.conf().UserTimezone,
			System:          request.System,
			Directive:       request.Directive,
			ClaudeIdentity:  true,
			RedactIdentity:  true,
			RetryRefusal:    retryRefusal,
			NoSticky:        noSticky,
			Recap:           sessionRecap(request),
			Messages:        request.Messages,
			Tools:           request.Tools,
			NoParallelTools: request.NoParallelTools,
			Images:          request.Images,
		})
		rl.attempt(acct.ID, sticky, route)
		if err == nil {
			s.store.NoteFirstUse(acct.ID)
			return acct, events, nil
		}
		rl.attemptFailed(err)
		var authErr *quick.AuthError
		if errors.As(err, &authErr) {
			log.Printf("[chat] auth error on account=%s req=%s; forcing refresh", acct.ID, req)
			s.manager.InvalidateConn(acct.ID)
			refreshed, refreshErr := s.store.RefreshRejected(ctx, acct.ID, acct.AccessToken)
			if refreshErr != nil {
				rl.refreshRejected(acct.ID, refreshErr)
				s.store.MarkCooldown(acct.ID, 2*time.Minute, refreshErr.Error())
				return acct, nil, refreshErr
			}
			acct = refreshed
			continue
		}
		return acct, nil, err
	}
	s.store.NoteAuthRejected(acct.ID)
	return acct, nil, &quick.AuthError{Status: http.StatusUnauthorized, Msg: "Quick cloud rejected the refreshed token"}
}

// rotatable reports a session-setup failure tied to the account or its
// connection, which another account may not hit. Caller mistakes and a
// departed client are not.
func rotatable(err error) bool {
	var invalid *quick.InvalidRequestError
	var overflow *quick.ContextOverflowError
	return !errors.As(err, &invalid) && !errors.As(err, &overflow) &&
		!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

// transient reports a session-setup failure worth one more try on the same
// account.
func transient(err error) bool {
	var upstream *quick.UpstreamError
	return errors.As(err, &upstream) && upstream.Retryable
}

// accountFault reports an attempt that failed on the account's connection,
// not on the request, a quota or Quick's connection limit: the account gets
// fewer new conversations until the failures decay.
func accountFault(code string) bool {
	switch strings.ToLower(code) {
	case "connect_failed", "connect_timeout", "stream_closed", "stream_idle_timeout",
		"delivery_failure", "service_overloaded", "service_error", "empty_stream":
		return true
	}
	return false
}

// sameErrorExempt reports a code whose failure may simply be this account's
// connection or session state — a connection failure, its connection limit,
// an auth refresh, a stale or stalled stream, or a tool registration refusal
// — which another account can resolve on its own. These keep their original
// limited retry/rotation handling and never trip the same-error fast stop
// (same_error_stop_count, docs/internal/gateway-ban-hardening-plan.md task 1):
// that check is for a request-level/system error such as service_error,
// which repeating on several different accounts means the request itself is
// the cause, not any one of them.
func sameErrorExempt(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "connect_failed", "connect_timeout", "connection_limit", "rate_limit_exceeded",
		"auth_error", "auth_refresh",
		"stream_closed", "session_stale", "delivery_failure", "internalfailure", "branch_failed",
		"skill_preload_missing", "stream_idle_timeout", "request_timeout",
		"soft_refusal", "tools_rejected",
		"rate_limited", "usage_blocked", "usage_limit", "empty_reply", "empty_stream", "frame_too_large",
		// Raw Quick codes classifyErrorFrame leaves as their own code:
		// connection/session/refresh/stall/tool-write transients that a
		// different account or fresh session can resolve. System-level raw
		// codes (service_error, service_overloaded,
		// internalserverexception, serviceunavailableexception) stay tracked.
		"timeout", "stream_interrupted", "buffered_stream_exhausted", "permissionwritefailure",
		"client_gone", "server_restarting",
		// Client mistakes and guardrail decisions are not cross-account
		// system errors either.
		"context_length_exceeded", "context_overflow", "invalid_request", "request_too_large",
		"content_filter", "content_filtered", "guardrail_blocked":
		return true
	}
	return false
}

// upstreamCode is a session-setup failure's normalized Quick code, "" when
// the failure is not Quick's.
func upstreamCode(err error) string {
	var upstream *quick.UpstreamError
	if errors.As(err, &upstream) {
		return upstream.Code
	}
	return ""
}

// isUsageBlockedError reports whether err is Quick refusing a turn for quota
// usage, whichever raw code classified it as that kind.
func isUsageBlockedError(err error) bool {
	var upstream *quick.UpstreamError
	if errors.As(err, &upstream) {
		return upstream.Kind == "usage_blocked" ||
			strings.EqualFold(upstream.Code, "usage_blocked") ||
			strings.EqualFold(upstream.Code, "usage_limit")
	}
	return false
}

// coolDownAfter applies the account cooldown a rate-limit or quota failure
// calls for, so concurrent requests stop picking the account.
func (s *Server) coolDownAfter(acct auth.Account, err error, req string) {
	var upstream *quick.UpstreamError
	if errors.As(err, &upstream) && (upstream.Kind == "rate_limited" || upstream.Kind == "usage_blocked") {
		s.applyQuotaOrRateCooldown(acct, upstream.Kind, upstream.Msg, req)
	}
}

// cooledDown reports a failure that waiting out an account cooldown resolves.
// A connection-limit failure is not one: the request already queued for a
// free connection, and no cooldown tells when the next one frees up.
func cooledDown(err error) bool {
	var upstream *quick.UpstreamError
	return errors.Is(err, auth.ErrAllCoolingDown) ||
		!quick.IsConnectionLimit(err) && errors.As(err, &upstream) && (upstream.Kind == "rate_limited" || upstream.Kind == "usage_blocked")
}

// maxRetryAfter caps the retry hint: a monthly cooldown can last days, and a
// client told to wait that long would miss an administrator resetting it.
const maxRetryAfter = time.Hour

// retryAfterSeconds is the wait until the earliest account cooldown ends,
// rounded up to whole seconds within [1s, maxRetryAfter].
func (s *Server) retryAfterSeconds() int {
	wait := time.Second
	if at, ok := s.store.NextAvailable(); ok {
		wait = max(wait, time.Until(at))
	}
	wait = min(wait, maxRetryAfter)
	return int((wait + time.Second - 1) / time.Second)
}

// announceRetryAfter tells a throttled client when an account frees up: a
// Retry-After header while the response status can still change, else a hint
// in the error message of the already committed stream.
func (s *Server) announceRetryAfter(out *sseWriter, message string) string {
	secs := s.retryAfterSeconds()
	if !out.started {
		out.w.Header().Set("Retry-After", strconv.Itoa(secs))
		return message
	}
	return fmt.Sprintf("%s (retry after %ds)", message, secs)
}

type requestIDKey struct{}

// withRequestID carries the gateway's request ID to the turn, so runtime log
// lines can name the request they belong to.
func withRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

func requestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// classifyStartError maps a session-setup failure to the HTTP status and
// error code returned to the client.
func classifyStartError(err error) (int, string) {
	var overflow *quick.ContextOverflowError
	var invalid *quick.InvalidRequestError
	var authErr *quick.AuthError
	var upstream *quick.UpstreamError
	switch {
	case errors.As(err, &overflow):
		return http.StatusBadRequest, "context_length_exceeded"
	case errors.As(err, &invalid), quick.IsToolsRejected(err):
		return http.StatusBadRequest, "invalid_request"
	case errors.As(err, &authErr):
		// The client's key is fine; Quick rejected the account's token.
		return http.StatusBadGateway, "upstream_auth_error"
	case quick.IsConnectionLimit(err):
		return http.StatusTooManyRequests, "rate_limit_exceeded"
	case errors.As(err, &upstream) && (upstream.Kind == "rate_limited" || upstream.Kind == "usage_blocked"):
		return http.StatusTooManyRequests, "rate_limit_exceeded"
	case errors.As(err, &upstream) && upstream.Code == "stream_idle_timeout":
		return http.StatusGatewayTimeout, "stream_idle_timeout"
	case errors.As(err, &upstream) && upstream.Code == "request_timeout",
		errors.Is(err, context.DeadlineExceeded):
		// Setup outlived the request: its own deadline, not a stalled stream.
		return http.StatusGatewayTimeout, "request_timeout"
	case errors.Is(err, auth.ErrAllCoolingDown), errors.Is(err, auth.ErrNoRoutedAccount):
		return http.StatusTooManyRequests, "rate_limit_exceeded"
	}
	return http.StatusBadGateway, "upstream_error"
}
