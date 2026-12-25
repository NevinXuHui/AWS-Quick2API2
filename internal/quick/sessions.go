package quick

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
	"quick2api/internal/models"
	"quick2api/internal/prompts"
	"quick2api/internal/tokens"
)

type sessionEntry struct {
	conv      *conversation
	accountID string
	// wait is what a session waiting for tool results waits for; nil for an
	// idle one.
	wait *toolWait
	// oneShot marks a fresh session that served a single turn without tool
	// calls; it is retired first and never kept dormant.
	oneShot  bool
	lastUsed time.Time
}

// toolWait is what a session waiting for tool results waits for: calls is the
// pendingSignature of its calls; customer is the TurnRequest.Customer that
// made them; asked is the length of the history they were made for, and base
// and replied are that history's account-free chat.Chain keys without its
// last message and with the reply that made the calls (retireOrphans).
// deferred is set once retireOrphans kept the session within its grace, so
// the log says so once, not on every request that shows the same thing; it
// is guarded by Manager.sessionsMu.
type toolWait struct {
	calls         string
	ids           []string
	customer      string
	asked         int
	base, replied string
	deferred      bool
}

// waiting reports a session waiting for tool results.
func (e *sessionEntry) waiting() bool { return e.wait != nil }

// compactedBy reports a request answering the calls that changed the history
// they were made for (chain is the request's account-free chat.Chain): fewer
// messages than the session holds, or other ones before the message that
// asked for the calls. That is how clients compact, whatever their format: a
// summary in place of the oldest messages (pi), old tool results cleared in
// place between two tool calls (Kilo, production 12-13), a window that drops
// the oldest. A history that only drifted keeps them. Of the 24 tool_ids
// reuses in 44 minutes of production on 12-13, 7 were pi compacting; the 16
// of claude-cli and the Claude Agent SDK whose next request was found changed
// only the reply they echoed (they drop the `cd <dir> && ` a Bash command
// starts with) and, twice, the message that asked, which retireOrphans lets
// change too.
func (w *toolWait) compactedBy(messages []chat.Message, chain []string) bool {
	return len(messages) < w.asked+2 || chain[w.asked-1] != w.base
}

// answeredBy reports that a request of the customer, named by the
// account-free chat.Chain of its history, carries the reply that made the
// calls and goes on past it: the results went to another session or account,
// and this session will never get them (retireOrphans). Another customer's
// history says nothing about this conversation, however alike they are.
func (w *toolWait) answeredBy(customer string, chain []string) bool {
	return customer == w.customer && len(chain)-1 > w.asked && chain[w.asked+1] == w.replied
}

// divergedBy reports that a request of the customer repeats or replaces the
// message the calls were made for, after the same earlier history. That is a
// resent or edited message, whose old branch never gets its results, but also
// a parallel sibling of this conversation, whose results are still on their
// way: the request cannot tell them apart, so retireOrphans gives the session
// its grace before it retires it.
func (w *toolWait) divergedBy(customer string, chain []string) bool {
	return customer == w.customer && w.asked > 1 && len(chain)-1 >= w.asked && chain[w.asked-1] == w.base
}

// canonicalToolIDs names tool ids as chat.ToolID does, sorted: the same calls
// in any order sign the same session.
func canonicalToolIDs(ids []string) []string {
	calls := make([]string, 0, len(ids))
	for _, id := range ids {
		calls = append(calls, chat.ToolID(id))
	}
	slices.Sort(calls)
	return calls
}

// pendingSignature names a session waiting for tool results by the account,
// mode, system prompt and tools of the turn that made the calls, and by the
// calls themselves (chat.ToolID), so that a client whose history drifted from
// the session's still finds it by the results it sends (production
// 12-10..12: 747 a day kept their ids but changed something else). Quick's
// call ids are UUIDs, so no two conversations share one.
func pendingSignature(identity string, req TurnRequest, tools string, calls []string) string {
	hash := sha256.New()
	for _, part := range append([]string{identity, req.AgentMode, req.System, tools}, calls...) {
		hash.Write([]byte(part))
		hash.Write([]byte{0})
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// resumable reports a pooled session worth keeping without its socket. A
// one-shot session is not worth it; Quick cannot route pending tool results
// through a new socket; a branch is never reattached, as deleting it would
// leave its root behind.
func (e *sessionEntry) resumable() bool {
	return !e.waiting() && !e.oneShot && e.conv.thread != "" && !e.conv.branched()
}

// defaultOrphanGrace is how long a session waiting for tool results is kept
// after a request shows its conversation went on without them. Parallel
// sub-agents of one client send requests with one history, and each one's
// next request, carrying its own tool results, looks like that to the
// sessions of the others (production 2026-12-14: one conversation re-imported
// 534k tokens of history nine times in nine minutes, four of them after
// siblings retired each other's sessions). A session whose results never
// come is retired once the grace passes, at the next such request.
const defaultOrphanGrace = 90 * time.Second

// SetOrphanGrace sets how long a session waiting for tool results survives a
// request showing its conversation went on without them; <= 0 retires it at
// once.
func (m *Manager) SetOrphanGrace(grace time.Duration) {
	m.orphanGrace.Store(int64(max(grace, 0)))
}

// OrphanGrace reports how long a waiting session survives such a request.
func (m *Manager) OrphanGrace() time.Duration {
	return time.Duration(m.orphanGrace.Load())
}

// SetSessionTTL configures how long an idle cloud conversation is kept for
// reuse. Expired conversations are closed and their virtual device removed.
func (m *Manager) SetSessionTTL(ttl time.Duration) {
	m.mu.Lock()
	m.sessionTTL = ttl
	m.mu.Unlock()
}

// SetMaxSessionsPerAccount bounds concurrent cloud conversations per account.
func (m *Manager) SetMaxSessionsPerAccount(limit int) {
	m.mu.Lock()
	m.maxSessions = limit
	m.mu.Unlock()
}

// Sessions reports the number of reusable conversations currently pooled.
func (m *Manager) Sessions() int {
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	return len(m.sessions)
}

func accountIdentity(acct auth.Account) string {
	return acct.ID + "|" + acct.TenantURL
}

// Route describes how a turn reached its cloud session.
type Route struct {
	// Path is "reuse" (a pooled session), "reattach" (a dormant session on a
	// new socket), "branch" (a branch of a pooled session, made by editing
	// the user message where the histories part), "recap" (Quick's recap of
	// the session holding the history, Imported counting the messages
	// imported for it), "import" (a fresh session seeded with the caller's
	// history) or "new" (a fresh session, no history).
	Path string
	// Reason says why no pooled session was reused: "hit" on reuse
	// ("tool_ids" when found by its pending tool calls), "dormant" on
	// reattach, otherwise "new", "unknown_parent", "account_changed",
	// "in_use", "forked", "expired", "evicted", "invalidated", "missed",
	// "closed", "reattach_failed", "directive" (a tool-result turn carrying
	// per-turn options, which only a fresh session's prompt can deliver),
	// "oversized_turn" (a new message too large to stage on the session that
	// held the history, Detail saying why) or
	// "compacted" (a tool-result turn that changed the history its calls
	// were made for, toolWait.compactedBy).
	Reason string
	// Detail qualifies Reason: the close reason for "closed" and "dormant",
	// the previous account for "account_changed", why the dormant session was
	// unusable for "reattach_failed", both histories' lengths for
	// "compacted".
	Detail string
	// Warm reports that the turn ran on a spare socket dialed ahead of time,
	// so it skipped the dial; SpareAge is how long that socket had waited.
	Warm     bool
	SpareAge time.Duration
	// Imported is the number of history messages imported.
	Imported int
	// HistoryParts is the number of leading parts of the new user message
	// imported as history instead of staged (splitTurnText).
	HistoryParts int
	// Thread is the cloud session the turn runs on; "" when none opened.
	Thread string
}

// Turn runs one conversation turn. When the caller's history prefix matches a
// pooled conversation, only the new turn is sent; otherwise a fresh cloud
// session is created and the prior history is imported once. The route is
// reported even when the turn fails to start.
func (m *Manager) Turn(ctx context.Context, acct auth.Account, req TurnRequest) (<-chan StreamEvent, Route, error) {
	messages := chat.Normalize(req.Messages)
	if len(messages) == 0 {
		return nil, Route{}, invalidRequest("conversation has no messages")
	}
	if req.UserLocale == "" {
		req.UserLocale = DefaultUserLocale
	}
	if req.UserTimezone == "" {
		req.UserTimezone = DefaultUserTimezone
	}
	last := messages[len(messages)-1]
	if err := checkTurnSize(last); err != nil {
		return nil, Route{}, err
	}
	prefix := messages[:len(messages)-1]
	identity := accountIdentity(acct)
	key := chat.Key(identity, req.AgentMode, req.System, prefix)
	stickKey := ""
	if len(prefix) > 0 && !req.NoSticky {
		stickKey = chat.Key("", req.AgentMode, req.System, prefix)
	}

	m.cleanupSessions()

	if req.Recap {
		if events, route, ok, err := m.recapTurn(ctx, acct, req, key, stickKey, messages, last); ok {
			return events, route, err
		}
	}

	conv, route, err := m.resumeConversation(ctx, acct, req, key, stickKey, messages, last)
	if err != nil {
		return nil, route, err
	}
	if route.Path == "reuse" || route.Path == "reattach" {
		if overflow := conv.stagingOverflows(req, last); overflow != nil {
			// Only a fresh session can take most of the message as history.
			log.Printf("[quick-ws] %s cannot stage the new message (%s); importing the conversation into a fresh session", conv.logTag(), overflow.Msg)
			conv.close("oversized_turn")
			if conv, route, err = m.importConversation(ctx, acct, req, stickKey, messages, last, "oversized_turn", overflow.Msg, true); err != nil {
				return nil, route, err
			}
		}
	}

	events := make(chan StreamEvent, 64)
	m.turns.Go(func() {
		defer close(events)
		conv.turnMu.Lock()
		defer conv.turnMu.Unlock()
		conv.runTurn(ctx, req, identity, messages, last, events)
	})
	return events, route, nil
}

func (m *Manager) resumeConversation(ctx context.Context, acct auth.Account, req TurnRequest, key, stickKey string, messages []chat.Message, last chat.Message) (*conversation, Route, error) {
	// A directive reaches the model only through a user_message's
	// custom_prompt; resuming with tool_result frames would drop it. Such a
	// turn imports into a fresh session, whose continuation message carries it.
	if req.Directive != "" && len(last.ResultBlocks()) > 0 {
		if entry := m.takeSession(key, acct.ID); entry != nil {
			entry.conv.close("directive")
		}
		if rec := m.takeDormant(key, acct.ID); rec != nil {
			m.endDormant(rec)
		}
		m.retireOrphans(req, messages)
		return m.importConversation(ctx, acct, req, stickKey, messages, last, "directive", "", true)
	}
	var found *sessionEntry
	var route Route
	fallback, fallbackDetail := "", ""
	if entry := m.takeSession(key, acct.ID); entry != nil {
		found, route = entry, Route{Path: "reuse", Reason: "hit", Thread: entry.conv.thread}
	} else if results := last.ResultBlocks(); len(results) > 0 {
		if entry := m.takePending(accountIdentity(acct), acct.ID, req, results); entry != nil {
			if chain := chat.Chain("", req.AgentMode, req.System, messages); entry.wait.compactedBy(messages, chain) {
				// Quick would go on reading what the client dropped or
				// cleared and report it as the context's size: the client
				// sees no smaller context after compacting and compacts
				// again on every reply (production 12-13: one pi
				// conversation compacted eight times in eleven minutes,
				// every reply on its session reporting 186k-206k prompt
				// tokens). The client's history is imported instead.
				held := entry.wait.asked + 1
				log.Printf("[quick-ws] retiring %s: the request answering its tool calls changed the history they were made for (%d messages before the results, the session %d); the client compacted it",
					entry.conv.logTag(), len(messages)-1, held)
				m.retire(entry, "", "compacted")
				fallback = "compacted"
				fallbackDetail = fmt.Sprintf("the history the tool calls were made for changed: %d messages before the results, the session %d", len(messages)-1, held)
			} else {
				// The turn keys the session by the client's history from now
				// on, so the next turn finds it by that.
				entry.conv.chainLen = -1
				log.Printf("[quick-ws] session %s found by its pending tool calls; the request's history differs from the session's", entry.conv.logTag())
				found, route = entry, Route{Path: "reuse", Reason: "tool_ids",
					Detail: "the history differs from the session's; its pending tool calls match", Thread: entry.conv.thread}
			}
		}
	}
	// Before a dial, which may need an orphan's connection.
	m.retireOrphans(req, messages)
	if found != nil {
		return m.reuseSession(ctx, found, req, stickKey, route)
	}

	// A dormant session needs a connection of its account to resume. For a
	// long history the request waits a few seconds for one rather than move
	// to another account and import everything again.
	if waitRoute, err := m.awaitAffinitySlot(ctx, acct, req, key, messages); err != nil {
		return nil, waitRoute, err
	}

	if rec := m.takeDormant(key, acct.ID); rec != nil {
		conv, route, err := m.reattach(ctx, acct, req, rec, stickKey)
		if err == nil {
			conv.req.Store(req.RequestID)
			return conv, route, nil
		}
		var stale *staleDormantError
		if !errors.As(err, &stale) {
			// The account could not be reached; the session is still good.
			m.restoreDormant(rec)
			return nil, route, err
		}
		fallback, fallbackDetail = "reattach_failed", stale.Error()
	}

	if conv, route, ok, err := m.branchConversation(ctx, acct, req, stickKey, messages, last); ok {
		return conv, route, err
	}
	return m.importConversation(ctx, acct, req, stickKey, messages, last, fallback, fallbackDetail, true)
}

// checkTurnSize refuses a new user message longer than the context window the
// models report: Quick would take its parts as history but read only a
// summary of them.
func checkTurnSize(last chat.Message) error {
	text := last.Text()
	// No token is shorter than a byte.
	if len(text) <= models.ContextWindow {
		return nil
	}
	n := tokens.Builtin().Text(text)
	if n <= models.ContextWindow {
		return nil
	}
	return &ContextOverflowError{Msg: fmt.Sprintf("the new message is about %d tokens, over the %d-token context window", n, models.ContextWindow),
		Tokens: n, Limit: models.ContextWindow}
}

// reuseSession resumes a pooled session for the turn found on route.
func (m *Manager) reuseSession(ctx context.Context, entry *sessionEntry, req TurnRequest, stickKey string, route Route) (*conversation, Route, error) {
	conv := entry.conv
	conv.req.Store(req.RequestID)
	m.markStick(stickKey, conv, stickInUse)
	// The caller may have changed its toolset between turns; re-register
	// the capability on the same virtual device.
	registry, err := newToolRegistry(req.Tools)
	if err != nil {
		conv.close("invalid_tools")
		return nil, route, err
	}
	conv.registry = registry
	if err := conv.register(ctx); err != nil {
		conv.close("register_failed")
		return nil, route, err
	}
	return conv, route, nil
}

// importConversation opens a fresh cloud session and imports the history that
// precedes the new turn. reason overrides the miss reason when set. When
// runTurn sends the new message (sendsTurn), the leading parts of one it would
// have to stage are imported too (splitTurnText).
func (m *Manager) importConversation(ctx context.Context, acct auth.Account, req TurnRequest, stickKey string, messages []chat.Message, last chat.Message, reason, detail string, sendsTurn bool) (*conversation, Route, error) {
	imported := importableHistory(messages, last)
	route := Route{Path: "import", Imported: len(imported)}
	if len(imported) == 0 {
		route.Path = "new"
	}
	route.Reason, route.Detail = m.missReason(stickKey, acct.ID)
	if reason != "" {
		route.Reason, route.Detail = reason, detail
	}
	// Reject an unimportable history before it costs a connection: a dial
	// failure first would surface as an account error and rotate accounts
	// for a request that every account must refuse.
	if err := validateHistory(imported); err != nil {
		return nil, route, err
	}
	// A spare socket of the account, dialed ahead of time, replaces the dial.
	conv := m.takeSpare(ctx, acct, req)
	if conv != nil {
		markWarm(&route, conv)
	} else {
		var err error
		if conv, err = m.dial(ctx, acct, req, dialOptions{}); err != nil {
			return nil, route, err
		}
	}
	m.noteArrival()
	conv.origin = route.Path
	route.Thread = conv.thread
	conv.stickKey.Store(stickKey)
	m.claimStick(stickKey, conv, stickInUse)
	importedResults := len(last.ResultBlocks()) > 0 && len(imported) == len(messages)
	history := imported
	if sendsTurn && len(last.ResultBlocks()) == 0 {
		text, _ := turnText(req, last, false)
		parts, tail, err := splitTurnText(conv.turnFrame(req, text, nil), surfaceType, MaxInnerUserMessageBytes)
		if err != nil {
			conv.close("import_failed")
			return nil, route, err
		}
		if len(parts) > 0 {
			history = append(imported[:len(imported):len(imported)], partMessages(parts)...)
			conv.splitTail = prompts.FinalPartHeader(len(parts)+1, len(parts)+1) + tail
			route.HistoryParts = len(parts)
			log.Printf("[quick-ws] %s imports %d bytes of the new message as %d history parts and sends the last %d bytes",
				conv.logTag(), len(text)-len(tail), len(parts), len(tail))
		}
	}
	if err := conv.importHistory(ctx, history); err != nil {
		conv.close("import_failed")
		return nil, route, err
	}
	keys := chat.Chain(accountIdentity(acct), req.AgentMode, req.System, imported)
	m.importForks(conv, imported, keys)
	conv.chain, conv.chainLen = keys[len(imported)], len(imported)
	conv.importedResults = importedResults
	if err := conv.attachSession(); err != nil {
		conv.close("attach_failed")
		return nil, route, err
	}
	return conv, route, nil
}

// partMessages is the history the leading parts of a split user message make:
// each part, headed as staging heads it, and the acknowledgement staging
// would have drawn from the model. The tail is the final part.
func partMessages(parts []string) []chat.Message {
	total := len(parts) + 1
	out := make([]chat.Message, 0, 2*len(parts))
	for i, part := range parts {
		out = append(out,
			chat.Message{Role: "user", Blocks: []chat.Block{{Type: "text", Text: prompts.StagedPartHeader(i+1, total, prompts.PartLabel("conversation")) + part}}},
			chat.Message{Role: "assistant", Blocks: []chat.Block{{Type: "text", Text: prompts.StagedPartAck}}})
	}
	return out
}

// importableHistory is the part of the caller's history that must be replayed
// into a fresh cloud session. Tool results the caller already supplied can be
// imported directly; a trailing user text turn is sent as the new turn instead.
func importableHistory(messages []chat.Message, last chat.Message) []chat.Message {
	if len(last.ResultBlocks()) > 0 {
		return messages
	}
	if len(messages) <= 1 {
		return nil
	}
	return messages[:len(messages)-1]
}

// retireOrphans retires the sessions waiting for tool results that a request
// shows will never get them, the request having found none of them: of the
// same customer, under the same mode and system prompt, on any account, its
// history holds the reply that made the calls but goes on without answering
// them (on another session or account; production 12-10..12: 23 a day
// changed account), or it repeats or replaces the message the calls were
// made for after the same earlier history (198 resends and 35 branches a
// day). A repeated first message alone says nothing: other conversations
// start the same way, and so may another customer's whole short history.
// Recaps are side requests and never call it.
//
// A session whose calls the request answers elsewhere (answeredBy) is retired
// at once: its results are gone. One the request only diverges from
// (divergedBy) is retired once it has waited longer than the orphan grace
// (SetOrphanGrace). Sub-agents of one client run in parallel on one history,
// and the request carrying one's results looks, to the sessions of the
// others, like their conversation going on without them; within the grace
// they stay, and their own results find them (takePending, takeSession).
func (m *Manager) retireOrphans(req TurnRequest, messages []chat.Message) {
	if req.Recap {
		return
	}
	m.sessionsMu.Lock()
	waiting := false
	for _, entry := range m.sessions {
		if entry.waiting() && entry.wait.customer == req.Customer && entry.wait.asked <= len(messages) {
			waiting = true
			break
		}
	}
	m.sessionsMu.Unlock()
	if !waiting {
		return
	}
	// Hashed outside the lock: a long history takes a while.
	chain := chat.Chain("", req.AgentMode, req.System, messages)
	type orphan struct {
		key    string
		entry  *sessionEntry
		waited time.Duration
	}
	var orphans, kept []orphan
	grace := m.OrphanGrace()
	m.sessionsMu.Lock()
	now := time.Now()
	for key, entry := range m.sessions {
		if !entry.waiting() {
			continue
		}
		answered := entry.wait.answeredBy(req.Customer, chain)
		if !answered && !entry.wait.divergedBy(req.Customer, chain) {
			continue
		}
		waited := now.Sub(entry.lastUsed)
		if !answered && waited < grace {
			if !entry.wait.deferred {
				entry.wait.deferred = true
				kept = append(kept, orphan{key, entry, waited})
			}
			continue
		}
		delete(m.sessions, key)
		orphans = append(orphans, orphan{key, entry, waited})
	}
	if len(orphans) > 0 {
		m.kickState()
	}
	m.sessionsMu.Unlock()
	for _, o := range kept {
		log.Printf("[quick-ws] keeping %s: its conversation went on without its tool results, but it has waited %s of the %s grace",
			o.entry.conv.logTag(), o.waited.Round(time.Millisecond), grace)
	}
	for _, o := range orphans {
		log.Printf("[quick-ws] retiring %s: its conversation went on without its tool results (waited %s)",
			o.entry.conv.logTag(), o.waited.Round(time.Millisecond))
		m.retire(o.entry, o.key, "moved_on")
	}
}

// takePending removes and returns the account's session waiting for exactly
// the calls the results answer, made under req's mode, system prompt and
// tools.
func (m *Manager) takePending(identity, accountID string, req TurnRequest, results []chat.Block) *sessionEntry {
	registry, err := newToolRegistry(req.Tools)
	if err != nil {
		return nil
	}
	ids := make([]string, 0, len(results))
	for _, result := range results {
		ids = append(ids, result.ToolUseID)
	}
	calls := canonicalToolIDs(ids)
	signature := pendingSignature(identity, req, registry.fingerprint(), calls)
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	for key, entry := range m.sessions {
		if !entry.waiting() || entry.wait.calls != signature || entry.accountID != accountID {
			continue
		}
		delete(m.sessions, key)
		m.forgetPendingLocked(entry)
		m.kickState()
		if entry.conv.closed.Load() {
			return nil
		}
		return entry
	}
	return nil
}

// forgetPendingLocked drops a waiting session's calls from the index: the
// session is taken, retired or closed, so nothing waits for them any more.
// The caller holds sessionsMu.
func (m *Manager) forgetPendingLocked(entry *sessionEntry) {
	if entry == nil || entry.wait == nil {
		return
	}
	for _, id := range entry.wait.ids {
		delete(m.pendingTools, id)
	}
}

// forgetPendingLocked's counterpart for an entry already out of the pool.
func (m *Manager) forgetPending(entry *sessionEntry) {
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	m.forgetPendingLocked(entry)
}

// PendingAccount names the account holding the session that waits for these
// tool calls, "" when no session does. The session is taken by its calls, so
// the request carrying them has to reach that account.
func (m *Manager) PendingAccount(ids []string) string {
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	for _, id := range ids {
		if accountID := m.pendingTools[chat.ToolID(id)]; accountID != "" {
			return accountID
		}
	}
	return ""
}

func (m *Manager) takeSession(key, accountID string) *sessionEntry {
	m.sessionsMu.Lock()
	entry, ok := m.sessions[key]
	if !ok {
		m.sessionsMu.Unlock()
		return nil
	}
	delete(m.sessions, key)
	m.forgetPendingLocked(entry)
	// A session serving a turn must not be resumed after a crash: Quick may
	// already hold a user message the gateway never recorded.
	m.kickState()
	m.sessionsMu.Unlock()
	switch {
	case entry.conv.closed.Load():
		entry.conv.close("stale")
		return nil
	case entry.accountID != accountID:
		// The conversation goes on with another account: its session here
		// would otherwise hold a connection, out of the pool, until Quick
		// drops the socket.
		m.retire(entry, key, "account_changed")
		return nil
	}
	return entry
}

// publishSession puts a completed conversation back into the pool under the
// key of the history it now represents; wait is what a session waiting for
// tool results waits for. A full pool retires its least valuable session,
// and the account keeps slotHeadroom free connections.
func (c *conversation) publishSession(key string, wait *toolWait, oneShot bool) {
	m := c.mgr
	var superseded *conversation
	m.sessionsMu.Lock()
	if m.handoff.Load() != nil {
		// A handing-off process pools nothing: its listeners are closed, so
		// no request would find the session. Resumable ones go to the
		// successor as dormant before this turn's reply can end for the
		// client; the rest are closed and deleted.
		m.sessionsMu.Unlock()
		m.retire(&sessionEntry{conv: c, accountID: c.acct.ID, wait: wait, oneShot: oneShot, lastUsed: time.Now()}, key, reasonHandoff)
		return
	}
	if previous, ok := m.sessions[key]; ok && previous.conv != c {
		delete(m.sessions, key)
		m.forgetPendingLocked(previous)
		superseded = previous.conv
	}
	m.sessions[key] = &sessionEntry{
		conv:      c,
		accountID: c.acct.ID,
		wait:      wait,
		oneShot:   oneShot,
		lastUsed:  time.Now(),
	}
	if wait != nil {
		for _, id := range wait.ids {
			m.pendingTools[id] = c.acct.ID
		}
	}
	m.mu.Lock()
	limit := m.maxSessions
	m.mu.Unlock()
	count := 0
	for _, entry := range m.sessions {
		if entry.accountID == c.acct.ID {
			count++
		}
	}
	m.sessionsMu.Unlock()
	m.kickState()
	if superseded != nil {
		superseded.close("superseded")
	}
	if limit > 0 && count > limit {
		m.retireIdle(c.acct.ID, "capacity")
	}
	m.ensureHeadroom(c.acct.ID)
	m.topUpSpares()
}

// cleanupSessions retires conversations that outlived the idle TTL: their
// sockets close and resumable ones go dormant.
func (m *Manager) cleanupSessions() {
	m.mu.Lock()
	ttl := m.sessionTTL
	m.mu.Unlock()
	if ttl <= 0 {
		return
	}
	cutoff := time.Now().Add(-ttl)
	type retired struct {
		key   string
		entry *sessionEntry
	}
	var expired []retired
	m.sessionsMu.Lock()
	for key, entry := range m.sessions {
		if entry.lastUsed.Before(cutoff) {
			expired = append(expired, retired{key, entry})
			delete(m.sessions, key)
		}
	}
	m.sessionsMu.Unlock()
	for _, item := range expired {
		// Record the fate now: the turn that triggered this cleanup explains
		// its own miss, or reattaches, before the asynchronous close finishes.
		m.markStick(item.entry.conv.currentStickKey(), item.entry.conv, "idle_expired")
		m.retire(item.entry, item.key, "idle_expired")
	}
}

// closeSessions closes every pooled conversation and waits, bounded, for their
// temporary devices to be removed so a restart leaves nothing registered.
// With the session state file, resumable pooled sessions go dormant and every
// dormant session is saved for the next process; everything else is deleted,
// over its own socket, a pooled one or, briefly, a fresh one per account.
// Deletes that do not go out within the bound are saved too.
func (m *Manager) closeSessions() {
	persist := m.stateEnabled() && m.dormancyTTL() > 0
	m.forksMu.Lock()
	settling := make([]*conversation, 0, len(m.settlingConvs))
	for c := range m.settlingConvs {
		settling = append(settling, c)
	}
	m.forksMu.Unlock()
	for _, c := range settling {
		c.close("shutdown")
	}
	if !persist {
		m.dormantMu.Lock()
		dormant := m.dormant
		m.dormant = make(map[string]*dormantSession)
		m.dormantMu.Unlock()
		for _, rec := range dormant {
			m.endDormant(rec)
		}
	}
	// Sessions that cannot be resumed leave the pool first and delete
	// themselves; the kept ones stay pooled so their sockets can carry the
	// queued deletes.
	var closing []*sessionEntry
	m.sessionsMu.Lock()
	for key, entry := range m.sessions {
		if !persist || !entry.resumable() || entry.conv.closed.Load() {
			closing = append(closing, entry)
			delete(m.sessions, key)
			m.forgetPendingLocked(entry)
		}
	}
	m.sessionsMu.Unlock()
	for _, entry := range closing {
		m.drainDeletes(entry.accountID, entry.conv)
		entry.conv.close("shutdown")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	m.flushDeletes(ctx, 0)
	cancel()
	m.sessionsMu.Lock()
	kept := m.sessions
	m.sessions = make(map[string]*sessionEntry)
	m.sessionsMu.Unlock()
	for key, entry := range kept {
		m.recordDormant(entry.conv, key, "shutdown")
		entry.conv.closeKeep("shutdown")
	}
	if !m.cleanup.Close(6 * time.Second) {
		log.Printf("[quick-ws] shutdown: temporary device cleanup still running")
	}
	m.dormantMu.Lock()
	left := 0
	for _, list := range m.pendingDeletes {
		left += len(list)
	}
	m.dormantMu.Unlock()
	if m.stateEnabled() {
		m.SaveSessionState()
		log.Printf("[quick-ws] shutdown: saved %d dormant sessions and %d pending deletes for the next start", m.DormantSessions(), left)
	} else if left > 0 {
		log.Printf("[quick-ws] shutdown: %d cloud sessions could not be deleted without a live socket", left)
	}
}

// runTurn drives one request against the conversation's socket.
func (c *conversation) runTurn(ctx context.Context, req TurnRequest, identity string, messages []chat.Message, last chat.Message, out chan<- StreamEvent) {
	send := func(event StreamEvent) bool {
		select {
		case out <- event:
			return true
		case <-ctx.Done():
			return false
		}
	}
	fail := func(err error) {
		if c.branchPending && ctx.Err() == nil {
			// Quick refused the edit or never named the branch: the retry
			// imports the history instead.
			err = branchFailed(err)
		}
		send(errorEvent(err))
		c.close("turn_failed")
	}

	c.beginTrail()
	c.usage = usageTotal{}
	edit := c.edit
	c.edit = nil
	results := last.ResultBlocks()
	resuming := len(c.pending) > 0
	importedResults := c.importedResults
	c.importedResults = false
	// forkKey names the history before the user message this turn sends:
	// editing that message later branches the session there.
	forkKey := ""
	if !resuming && !importedResults && len(messages) >= 2 && forkableMessage(last) {
		forkKey = c.prefixChain(identity, req, messages)
	}
	frames := 1
	if resuming {
		if err := c.toolResults(ctx, results, last.Text(), req.Images); err != nil {
			fail(err)
			return
		}
	} else {
		if len(results) > 0 && !importedResults {
			fail(invalidRequest("Quick cloud has no pending tool calls for these results"))
			return
		}
		text, images := turnText(req, last, importedResults)
		if c.splitTail != "" {
			// The rest of the message went in as history parts: editing
			// this one later would keep them.
			text, c.splitTail, forkKey = c.splitTail, "", ""
		}
		attachments, failed, err := c.uploadImages(ctx, images)
		if err != nil {
			fail(err)
			return
		}
		if len(failed) > 0 {
			// Some attachments went through: the turn runs, and the model is
			// told what it cannot see so it does not guess at the rest.
			log.Printf("[quick-ws] attachment warning %s: %s", c.logTag(), strings.Join(failed, "; "))
			text += prompts.AttachmentsNotDelivered(failed)
		}
		c.startPreloadWatch()
		sent, err := c.sendTurn(ctx, req, text, attachments, edit)
		if err != nil {
			fail(err)
			return
		}
		frames = sent
		if sent != 1 {
			// A staged prompt is several user messages; editing the last one
			// would keep the others.
			forkKey = ""
		}
		c.branchPending = edit != nil
	}
	// A disconnected client is noticed by the select below.
	send(StreamEvent{Kind: "sent", Frames: frames})
	if c.usage.frames > 0 {
		// The staged parts were model calls of their own. Reported now, they
		// count even if the reply is cut short before Quick reports its own.
		send(c.usage.event())
	}

	translator := newReplyTranslator(req.AgentMode, c.textPrefix, c.registry, c.identityRedactor(req), c.ownsThread)
	if req.RetryRefusal && !c.registry.empty() {
		translator.refusal = &refusalCheck{}
	}
	noteRefusal := func() {
		r := translator.refusal
		if r == nil || r.pattern == "" {
			return
		}
		log.Printf("[quick-ws] soft refusal %s chars=%d retried=%v pattern=%s", c.logTag(), r.chars, r.failed, truncate(r.pattern, 160))
		send(StreamEvent{Kind: "diagnostic", Diag: c.refusalDiag(r)})
	}
	// The reply may run as long as the request does (its request timeout);
	// a stall is the idle watchdog's to catch. The turn ends a moment before
	// the request's deadline so its failure still reaches the client.
	turnLimit := defaultTurnLimit
	if deadline, ok := ctx.Deadline(); ok {
		turnLimit = time.Until(deadline) - turnDeadlineMargin
	}
	hardDeadline := time.NewTimer(turnLimit)
	defer hardDeadline.Stop()
	idleAfter := c.mgr.getIdleTimeout()
	var idleTimer *time.Timer
	var idleCh <-chan time.Time
	if idleAfter > 0 {
		idleTimer = time.NewTimer(idleAfter)
		idleCh = idleTimer.C
		defer idleTimer.Stop()
	}
	var activity turnActivity
	defer func() {
		if activity.quickTools > 0 {
			// One of Quick's own tools may have written agent files,
			// which every client of the account could read (isolation.go).
			c.mgr.noteQuickTools(c.acct.ID)
		}
	}()
	resetIdle := func() {
		if idleTimer == nil {
			return
		}
		if !idleTimer.Stop() {
			select {
			case <-idleTimer.C:
			default:
			}
		}
		if activity.toolRunning() {
			// Quick's own tool runs silently; the request deadline bounds it.
			return
		}
		idleTimer.Reset(idleAfter)
	}
	// haveCalls is set by the reply's first client tool call; from then the
	// reply ends once the step's calls have all come (toolstep.go), or
	// toolSettle after the last of them when one never does. A client that
	// asked for one call per reply gets the reply ended at the first.
	haveCalls := false
	var firstCall time.Time
	var settleTimer *time.Timer
	var settleCh <-chan time.Time
	defer func() {
		if settleTimer != nil {
			settleTimer.Stop()
		}
	}()
	armSettle := func() {
		if settleTimer == nil {
			settleTimer = time.NewTimer(toolSettle)
			settleCh = settleTimer.C
			return
		}
		if !settleTimer.Stop() {
			select {
			case <-settleTimer.C:
			default:
			}
		}
		settleTimer.Reset(toolSettle)
	}
	finished := false
	for !finished {
		select {
		case <-ctx.Done():
			send(errorEvent(ctx.Err()))
			c.leave(forkKey)
			return
		case <-settleCh:
			// The step announced a call Quick has not dispatched: the reply
			// ends with the calls it has, and a late one comes with the next.
			missing := c.step.waiting()
			log.Printf("[quick-ws] tool step settled %s calls=%d missing=%d", c.logTag(), len(c.pending), missing)
			send(StreamEvent{Kind: "diagnostic", Diag: c.toolStepDiag(firstCall, missing)})
			c.step = toolStep{}
			translator.finishTools()
			finished = true
		case <-hardDeadline.C:
			// Closing the socket does not end the reply: Quick runs it to the
			// end and bills it (a probe saw 3.3 min of usage captured, 5 billed).
			c.stopGeneration()
			fail(requestTimedOut("Quick cloud reply did not finish within the request timeout"))
			return
		case <-idleCh:
			log.Printf("[quick-ws] reply stalled %s idle=%s trail=%s", c.logTag(), idleAfter, strings.Join(c.trailText(), ","))
			// A stalled reply may still be running in Quick: stop it so it
			// does not go on against the account's quota.
			c.stopGeneration()
			fail(timedOut(fmt.Sprintf("Quick cloud stalled with no events for %s", idleAfter)))
			return
		case batch, ok := <-c.batches:
			if !ok {
				fail(connectionLost("Quick cloud connection closed before the reply completed"))
				return
			}
			if activity.observe(batch, c.clientToolNames()) {
				resetIdle()
			}
			called := false
			stepEvent := false
			for _, event := range batch {
				c.noteInbound(event.kind)
				if c.noteToolStep(event) {
					stepEvent = true
				}
				if err := c.checkPreload(event); err != nil {
					fail(err)
					return
				}
				switch event.kind {
				case "tree_delta", "tree_sync":
					// The edit made a branch; the conversation continues there.
					if c.branchPending {
						if id := branchSession(event.payload); id != "" {
							c.setThread(id)
							c.branchPending = false
						}
					}
					continue
				case "permission_request":
					diag, err := c.permission(event)
					send(StreamEvent{Kind: "diagnostic", Diag: diag})
					if err != nil {
						fail(err)
						return
					}
					continue
				case "error":
					send(StreamEvent{Kind: "diagnostic", Diag: c.errorDiag(event)})
				}
				if event.kind == "message_start" && event.messageID != "" {
					c.current = event.messageID
				}
				events, done, err := translator.ingest(event)
				if err != nil {
					noteRefusal()
					fail(err)
					return
				}
				for _, translated := range events {
					if translated.Kind == "turn_usage" {
						c.addUsage(*translated.Usage)
						translated = c.usage.event()
					}
					if translated.Kind == "tool_use" {
						if containsString(c.pending, translated.Tool.ID) {
							fail(errors.New("Quick cloud repeated a pending tool call"))
							return
						}
						called = true
						c.step.dispatched()
						if !haveCalls {
							haveCalls, firstCall = true, time.Now()
						}
						c.pending = append(c.pending, translated.Tool.ID)
					}
					if !send(translated) {
						// The client is gone; stop the reply instead of letting
						// Quick keep generating into a socket nobody reads.
						c.leave(forkKey)
						return
					}
				}
				if done {
					finished = true
				}
			}
			if haveCalls && !finished {
				if req.NoParallelTools || c.step.complete() {
					if len(c.pending) > 1 {
						send(StreamEvent{Kind: "diagnostic", Diag: c.toolStepDiag(firstCall, 0)})
					}
					c.step = toolStep{}
					translator.finishTools()
					finished = true
				} else if called || stepEvent || settleCh == nil {
					armSettle()
				}
			}
		}
	}

	noteRefusal()
	assistant := chat.Message{Role: "assistant", Blocks: translator.blocks()}
	if len(assistant.Blocks) == 0 {
		if translator.sawThinking {
			// A reasoning-only reply is still a successful response; it is not
			// replayable as history, so the session is not pooled.
			c.close("thinking_only")
			send(StreamEvent{Kind: "complete"})
			return
		}
		fail(emptyReply())
		return
	}
	if c.branchPending {
		// The reply came without Quick naming the branch it made, so the
		// session the next turn would go to is unknown.
		c.close("branch_unnamed")
		send(StreamEvent{Kind: "complete", Reply: &assistant})
		return
	}
	if forkKey != "" {
		c.mgr.addFork(c, forkKey, c.lastUserID, c.thread)
	}
	c.advanceChain(identity, req, messages, assistant)
	history := make([]chat.Message, 0, len(messages)+1)
	history = append(history, messages...)
	history = append(history, assistant)
	key := chat.Key(identity, req.AgentMode, req.System, history)
	stickKey := chat.Key("", req.AgentMode, req.System, history)
	if !req.NoSticky {
		c.mgr.markStick(c.currentStickKey(), c, stickAdvanced)
		c.stickKey.Store(stickKey)
		c.mgr.claimStick(stickKey, c, stickPooled)
	}
	if len(c.pending) == 0 {
		c.textPrefix = ""
	} else {
		c.textPrefix = translator.textSeen()
	}
	c.turns++
	oneShot := c.turns == 1 && c.origin == "new" && !hasToolUse(assistant)
	var wait *toolWait
	if len(c.pending) > 0 {
		chain := chat.Chain("", req.AgentMode, req.System, history)
		calls := canonicalToolIDs(c.pending)
		wait = &toolWait{
			calls: pendingSignature(identity, req, c.registry.fingerprint(), calls), ids: calls, customer: req.Customer,
			asked: len(messages), base: chain[len(messages)-1], replied: chain[len(messages)+1],
		}
	}
	c.publishSession(key, wait, oneShot)
	if len(c.pending) == 0 {
		c.current = ""
	}
	send(StreamEvent{Kind: "complete", Reply: &assistant, Pooled: true})
}

func hasToolUse(message chat.Message) bool {
	for _, block := range message.Blocks {
		if block.Type == "tool_use" {
			return true
		}
	}
	return false
}

// idleNoise names frames Quick sends whatever the turn is doing, many of them
// about other sessions of the account: a keepalive about every 10 s, run and
// task lists, titles. They are no sign the reply progresses; while they fed
// the idle watchdog it never fired (none of 37 production timeouts).
var idleNoise = map[string]bool{
	"keepalive": true, "status": true, "runs_updated": true, "task_list_update": true,
	"title_generated": true, "selected_spaces_list": true, "federate_auth_status": true,
	"connected": true, "session_established": true, "feed_state_changed": true,
	"marketplace_refresh_tick": true, "session_summary_updated": true, "session_sync": true,
	"run_artifacts_saved": true, "usage_update": true,
	// _transport_setup_ok is the transport layer's own acknowledgement, sent
	// right after the socket connects and before any conversation exists. It
	// carries no reply, but it used to disqualify every warm spare: the spare
	// socket had it queued by the time takeSpare asked whether anything but
	// noise had arrived, so each spare was closed (spare_unexpected_frame)
	// and the request dialled cold anyway.
	"_transport_setup_ok": true,
}

// allIdleNoise reports a batch made only of idleNoise frames.
func allIdleNoise(batch []inbound) bool {
	for _, event := range batch {
		if !idleNoise[event.kind] {
			return false
		}
	}
	return true
}

// turnActivity is what one turn's idle watchdog counts as progress.
type turnActivity struct {
	// tools counts Quick's own tools started and not yet finished, by
	// tool_id. Such a tool sends nothing while it runs (a 150 s script ran
	// 165–188 s between frames), so the watchdog pauses while one does.
	tools map[string]int
	// quickTools counts the starts of Quick's own tools in the turn.
	quickTools int
}

// observe records a batch of frames and reports whether any shows the reply
// progressing. client names the conversation's own tools: their tool_start
// announces a call the client runs, which the watchdog keeps timing.
func (a *turnActivity) observe(batch []inbound, client map[string]bool) bool {
	progress := false
	for _, event := range batch {
		if idleNoise[event.kind] {
			continue
		}
		progress = true
		id, _ := event.payload["tool_id"].(string)
		switch event.kind {
		case "tool_start":
			if name, _ := event.payload["tool_name"].(string); client[name] {
				continue
			}
			a.quickTools++
			if a.tools == nil {
				a.tools = make(map[string]int)
			}
			a.tools[id]++
		case "tool_result":
			// A client tool's result arrives without its tool_start.
			if a.tools[id] > 1 {
				a.tools[id]--
			} else {
				delete(a.tools, id)
			}
		}
	}
	return progress
}

func (a *turnActivity) toolRunning() bool { return len(a.tools) > 0 }

// turnText is the text of the user message a turn sends for last, and the
// images it carries: the request's own and, after imported tool results,
// theirs, which history import cannot carry.
func turnText(req TurnRequest, last chat.Message, importedResults bool) (string, []chat.Image) {
	text := last.Text()
	images := req.Images
	var resultImages []chat.Image
	if importedResults {
		resultImages = last.ResultImages()
		images = append(append([]chat.Image(nil), images...), resultImages...)
	}
	if strings.TrimSpace(text) == "" {
		switch {
		case importedResults && len(resultImages) > 0:
			text = prompts.ContinueAfterToolResultImages
		case importedResults:
			text = prompts.ContinueAfterToolResults
		default:
			text = prompts.Continue
		}
	}
	return text, images
}

// planTurn splits the turn's user message into the parts that each fit in one
// frame (PlanTurnFrames).
func (c *conversation) planTurn(req TurnRequest, text string, attachments []Attachment) ([]stagedTurn, error) {
	turns, _, err := PlanTurnFrames(c.turnFrame(req, text, attachments), surfaceType, MaxInnerUserMessageBytes)
	return turns, err
}

// stagingOverflows reports the error planTurn would fail last's message with
// for being too large to stage.
func (c *conversation) stagingOverflows(req TurnRequest, last chat.Message) *ContextOverflowError {
	if len(last.ResultBlocks()) > 0 {
		return nil
	}
	text, _ := turnText(req, last, false)
	var overflow *ContextOverflowError
	if _, err := c.planTurn(req, text, nil); errors.As(err, &overflow) {
		return overflow
	}
	return nil
}

// turnFrame is the frame request PlanTurnFrames plans the turn's user message
// from.
func (c *conversation) turnFrame(req TurnRequest, text string, attachments []Attachment) TurnRequest {
	prompts := c.promptSet(req)
	return TurnRequest{
		Text:                   text,
		CustomPrompt:           prompts.custom,
		CompactCustomPrompt:    prompts.compact,
		ToolInlineCustomPrompt: prompts.custom,
		StageableSystemBody:    req.System,
		StageableCustomBody:    req.System,
		AgentMode:              req.AgentMode,
		ThinkingEffort:         req.ThinkingEffort,
		UserLocale:             req.UserLocale,
		Attachments:            attachments,
	}
}

// sendTurn sends the new user turn, staging it across several frames only when
// a single frame would exceed Quick's size limit. With edit the turn replaces
// that user message, branching the session (branch.go). It returns the number
// of parts.
func (c *conversation) sendTurn(ctx context.Context, req TurnRequest, text string, attachments []Attachment, edit *forkPoint) (int, error) {
	turns, err := c.planTurn(req, text, attachments)
	if err != nil {
		return 0, err
	}
	if edit != nil && len(turns) > 1 {
		return 0, branchFailed(errors.New("an edited message cannot be staged across several messages"))
	}
	for index, turn := range turns {
		var editOf *forkPoint
		if index == 0 {
			editOf = edit
		}
		if err := c.userMessage(turn.Text, turn.CustomPrompt, req.UserLocale, req.UserTimezone, req.AgentMode, turn.ThinkingEffort, editOf, turn.Attachments); err != nil {
			return index, err
		}
		if index+1 < len(turns) {
			if err := c.waitTurnComplete(ctx); err != nil {
				return index + 1, err
			}
		}
	}
	return len(turns), nil
}

// waitTurnComplete consumes a staging turn's acknowledgement, adding its
// usage to c.usage.
func (c *conversation) waitTurnComplete(ctx context.Context) error {
	reply := newReplyTranslator("", "", nil, nil, nil)
	timer := time.NewTimer(stagingTurnTimeout)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return timedOut("Quick cloud staging turn timed out")
		case batch, ok := <-c.batches:
			if !ok {
				return connectionLost("Quick cloud connection closed while staging")
			}
			for _, event := range batch {
				if err := c.checkPreload(event); err != nil {
					return err
				}
				switch event.kind {
				case "message_start", "text_delta", "text_complete", "message_complete", "turn_usage", "usage_blocked", "rate_limited", "guardrail_blocked", "error",
					"turn_ended", "turn_completed", "chat_complete",
					"turn_aborted", "stream_truncated", "turn_failed", "session_error", "stream_error":
					events, done, err := reply.ingest(event)
					for _, ev := range events {
						if ev.Kind == "turn_usage" {
							c.addUsage(*ev.Usage)
						}
					}
					if done {
						// The next part, or the reply, is another message.
						c.usage.endMessage()
					}
					if err != nil || done {
						return err
					}
				case "tool_call":
					return errors.New("Quick cloud called a client tool while staging a large prompt")
				case "permission_request":
					if _, err := c.permission(event); err != nil {
						return err
					}
				}
			}
		}
	}
}

// addUsage counts one turn_usage frame of the attempt. With debug logging, a
// frame after its message's first is logged with how it was taken; the
// request log's usage_mode records it either way.
func (c *conversation) addUsage(u TurnUsage) {
	how := c.usage.add(u)
	if (how == "summed" || how == "cumulative") && c.mgr.debug.Load() {
		m := c.usage.message
		log.Printf("[quick-ws] usage frame %d %s %s: in=%d cr=%d cw=%d out=%d cost=%g, message now in=%d cr=%d cw=%d out=%d cost=%g",
			c.usage.frames, c.logTag(), how, u.InputTokens, u.CacheReadTokens, u.CacheWriteTokens, u.OutputTokens, u.CostUSD,
			m.InputTokens, m.CacheReadTokens, m.CacheWriteTokens, m.OutputTokens, m.CostUSD)
	}
}

type promptSet struct {
	custom  string
	compact string
}

func (c *conversation) promptSet(req TurnRequest) promptSet {
	presentation := prompts.ClientPresentation
	if req.ClaudeIdentity {
		presentation += prompts.ClaudeIdentity
	}
	custom := presentation + req.System
	if req.Directive != "" {
		// Per-turn options ride on this turn's prompt only; the session key
		// is computed from System alone.
		custom += "\n\n" + req.Directive
	}
	if routing := c.registry.routingInstructions(c.outpost, c.deviceName); routing != "" {
		custom += routing
	}
	compact := presentation + prompts.StagingCompact
	return promptSet{custom: strings.TrimSpace(custom), compact: compact}
}

// uploadImages attaches this turn's images and files to the conversation. It
// returns the delivered attachments and a "name: reason" line for each one that
// was not. It fails the turn when Quick rejected the account token, and when
// none of the attachments could be delivered: a reply that never saw what the
// caller sent would answer a different question. That failure is the caller's
// (a 400) when every attachment was refused for what it is, and the first
// service error otherwise.
func (c *conversation) uploadImages(ctx context.Context, images []chat.Image) ([]Attachment, []string, error) {
	if len(images) == 0 {
		return nil, nil, nil
	}
	out := make([]Attachment, 0, len(images))
	seen := make(map[string]bool, len(images))
	names := make(map[string]bool, len(images))
	var failed []string
	var serviceErr error
	for _, image := range images {
		label := image.Name
		if label == "" {
			label = "attachment"
		}
		data, mimeType, err := c.imageBytes(ctx, image)
		if err != nil {
			if ctx.Err() != nil {
				return out, failed, ctx.Err()
			}
			failed = append(failed, label+": "+err.Error())
			continue
		}
		digest := sha256.Sum256(data)
		key := hex.EncodeToString(digest[:])
		if seen[key] {
			continue
		}
		seen[key] = true
		name := image.Name
		switch {
		case name != "" && !image.File:
			// The bytes may have been re-encoded; keep the name's extension in step.
			name = strings.TrimSuffix(name, path.Ext(name)) + imageExtension(mimeType)
		case image.File:
			// Two files of one name would share a path in the session.
			for names[name] {
				name = key[:6] + "-" + name
			}
			names[name] = true
		}
		attachment, err := c.mgr.UploadAndDeliverAttachment(ctx, c.acct, c.thread, name, mimeType, data)
		if err != nil {
			var authErr *AuthError
			if errors.As(err, &authErr) {
				return out, failed, err
			}
			if ctx.Err() != nil {
				return out, failed, ctx.Err()
			}
			var rejected *AttachmentRejectedError
			if !errors.As(err, &rejected) && serviceErr == nil {
				serviceErr = err
			}
			failed = append(failed, label+": "+err.Error())
			continue
		}
		out = append(out, attachment)
	}
	if len(out) == 0 && len(failed) > 0 {
		if serviceErr != nil {
			return nil, failed, serviceErr
		}
		return nil, failed, invalidRequest("none of the attachments could be delivered to Quick: " + strings.Join(failed, "; "))
	}
	return out, failed, nil
}

// imageBytes returns an image's bytes and MIME type in a form Quick accepts,
// downloading remote URLs.
func (c *conversation) imageBytes(ctx context.Context, image chat.Image) ([]byte, string, error) {
	if len(image.Data) > 0 {
		return uploadableAttachment(image, image.Data, image.MimeType)
	}
	if image.URL == "" {
		return nil, "", errors.New("image has no data")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, image.URL, nil)
	if err != nil {
		return nil, "", err
	}
	response, err := c.mgr.imageClient().Do(request)
	if err != nil {
		return nil, "", err
	}
	body, readErr := io.ReadAll(io.LimitReader(response.Body, 10<<20))
	response.Body.Close()
	if readErr != nil || response.StatusCode < 200 || response.StatusCode >= 300 || len(body) == 0 {
		return nil, "", fmt.Errorf("image download failed (%d)", response.StatusCode)
	}
	mimeType := image.MimeType
	if mimeType == "" {
		mimeType = response.Header.Get("Content-Type")
	}
	return uploadableAttachment(image, body, mimeType)
}

// uploadableAttachment prepares one attachment for upload. A picture is
// converted to a type Quick accepts; a document goes up as it is, and Quick's
// own list of file types decides.
func uploadableAttachment(image chat.Image, data []byte, mimeType string) ([]byte, string, error) {
	if !image.File {
		return uploadableImage(data, mimeType)
	}
	if len(data) == 0 {
		return nil, "", errors.New("file is empty")
	}
	return data, chat.NewFile(0, "", mimeType, data, "").MimeType, nil
}
