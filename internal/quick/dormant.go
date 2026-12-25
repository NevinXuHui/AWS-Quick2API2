package quick

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/clientversion"
)

// A dormant session is an idle cloud session whose socket was closed to free a
// connection slot. Quick keeps the session, so a later turn reattaches a new
// socket to it (same thread, same outpost id) and sends only the new turn
// instead of importing the whole history. Sessions waiting for tool results
// never go dormant: Quick cannot route a pending tool result through a new
// socket.
const (
	defaultDormantTTL = 30 * time.Minute
	// maxDormantPerAccount bounds the dormant table; the oldest is deleted.
	maxDormantPerAccount = 32
	// maxPendingDeletes bounds the session_delete backlog per account.
	maxPendingDeletes = 256
	// orphanDialAfter is how long deletes wait for a pooled socket before the
	// janitor opens one just to send them.
	orphanDialAfter = 2 * time.Minute
	janitorInterval = 10 * time.Second
)

type dormantSession struct {
	key       string
	stickKey  string
	accountID string
	thread    string
	outpost   string
	working   string
	// device is the device's display name.
	device string
	// userMsgs is the number of user messages the session holds in Quick;
	// a reattach requires at least that many.
	userMsgs int
	reason   string
	since    time.Time
}

// state is the record as the state file and the handoff tails carry it.
func (rec *dormantSession) state() dormantState {
	return dormantState{
		Key:      rec.key,
		StickKey: rec.stickKey,
		Account:  rec.accountID,
		Thread:   rec.thread,
		Outpost:  rec.outpost,
		Working:  rec.working,
		Device:   rec.device,
		UserMsgs: rec.userMsgs,
		Since:    rec.since,
	}
}

type pendingDelete struct {
	thread string
	since  time.Time
}

// staleDormantError is a dormant session Quick no longer holds intact; the
// turn falls back to a history import.
type staleDormantError struct{ msg string }

func (e *staleDormantError) Error() string { return e.msg }

// SetDormantTTL sets how long a dormant session stays reattachable; <= 0
// disables dormancy, so retired sessions are closed and deleted.
func (m *Manager) SetDormantTTL(ttl time.Duration) {
	m.dormantMu.Lock()
	m.dormantTTL = ttl
	m.dormantMu.Unlock()
}

func (m *Manager) dormancyTTL() time.Duration {
	m.dormantMu.Lock()
	defer m.dormantMu.Unlock()
	return m.dormantTTL
}

// DormantSessions reports the number of reattachable dormant sessions.
func (m *Manager) DormantSessions() int {
	m.dormantMu.Lock()
	defer m.dormantMu.Unlock()
	return len(m.dormant)
}

// retire ends a session taken out of the pool. Sessions worth resuming go
// dormant; one-shot sessions, sessions waiting for tool results and branched
// sessions are closed and deleted. A branch is never reattached: deleting it
// would leave its root behind. A session waiting for tool results is told to
// stop first, then closed and deleted like a failed turn's. The socket closes
// in the background.
func (m *Manager) retire(entry *sessionEntry, key, reason string) {
	m.forgetPending(entry)
	c := entry.conv
	c.slot.markClosing()
	if entry.waiting() {
		go func() {
			c.stopGeneration()
			c.close(reason)
		}()
		return
	}
	if !entry.resumable() || m.dormancyTTL() <= 0 {
		go c.close(reason)
		return
	}
	m.recordDormant(c, key, reason)
	go c.closeKeep(reason)
}

// recordDormant files c as dormant before its socket closes, so a turn racing
// the close already finds it.
func (m *Manager) recordDormant(c *conversation, key, reason string) {
	rec := &dormantSession{
		key:       key,
		stickKey:  c.currentStickKey(),
		accountID: c.acct.ID,
		thread:    c.thread,
		outpost:   c.outpost,
		working:   c.working,
		device:    c.deviceName,
		userMsgs:  c.userMsgs,
		reason:    reason,
		since:     time.Now(),
	}
	var dropped []*dormantSession
	m.dormantMu.Lock()
	if h := m.handoff.Load(); h != nil && h.sealed {
		// The state the successor reads is written: a session that goes
		// dormant now reaches it as a tail.
		m.dormantMu.Unlock()
		h.send(tailDormant, rec.state())
		return
	}
	if previous := m.dormant[key]; previous != nil && previous.thread != rec.thread {
		dropped = append(dropped, previous)
	}
	m.dormant[key] = rec
	count := 0
	var oldest *dormantSession
	for _, d := range m.dormant {
		if d.accountID != rec.accountID {
			continue
		}
		count++
		if oldest == nil || d.since.Before(oldest.since) {
			oldest = d
		}
	}
	if count > maxDormantPerAccount && oldest != nil {
		delete(m.dormant, oldest.key)
		dropped = append(dropped, oldest)
	}
	m.dormantMu.Unlock()
	for _, d := range dropped {
		m.endDormant(d)
	}
	if m.debug.Load() {
		log.Printf("[quick-ws] dormant conversation %s reason=%s", c.logTag(), reason)
	}
}

// endDormant gives up a dormant session: its cloud session is deleted.
func (m *Manager) endDormant(rec *dormantSession) {
	m.queueDelete(rec.accountID, rec.thread)
}

// takeDormant removes and returns the account's dormant session for key.
func (m *Manager) takeDormant(key, accountID string) *dormantSession {
	m.dormantMu.Lock()
	rec := m.dormant[key]
	if rec == nil || rec.accountID != accountID {
		m.dormantMu.Unlock()
		return nil
	}
	delete(m.dormant, key)
	expired := m.dormantTTL <= 0 || time.Since(rec.since) > m.dormantTTL
	m.dormantMu.Unlock()
	if expired {
		m.endDormant(rec)
		return nil
	}
	return rec
}

// restoreDormant puts back a dormant session a reattach could not reach, unless
// a newer one took its key.
func (m *Manager) restoreDormant(rec *dormantSession) {
	m.dormantMu.Lock()
	_, taken := m.dormant[rec.key]
	if !taken {
		m.dormant[rec.key] = rec
	}
	m.dormantMu.Unlock()
	if taken {
		m.endDormant(rec)
	}
}

// expireDormant deletes dormant sessions past their TTL.
func (m *Manager) expireDormant() {
	var expired []*dormantSession
	m.dormantMu.Lock()
	for key, rec := range m.dormant {
		if m.dormantTTL <= 0 || time.Since(rec.since) > m.dormantTTL {
			expired = append(expired, rec)
			delete(m.dormant, key)
		}
	}
	m.dormantMu.Unlock()
	for _, rec := range expired {
		m.endDormant(rec)
	}
}

// dropDormant forgets every dormant session of an account and queues their
// deletion.
func (m *Manager) dropDormant(accountID string) {
	var dropped []*dormantSession
	m.dormantMu.Lock()
	for key, rec := range m.dormant {
		if rec.accountID == accountID {
			dropped = append(dropped, rec)
			delete(m.dormant, key)
		}
	}
	m.dormantMu.Unlock()
	for _, rec := range dropped {
		m.endDormant(rec)
	}
}

// queueDelete schedules a session_delete for a cloud session whose own socket
// could not send it. Only a live socket can delete a session: Quick's REST
// DELETE leaves it in place.
func (m *Manager) queueDelete(accountID, thread string) {
	m.queueDeleteSince(accountID, thread, time.Now())
}

// queueDeleteSince queues a delete that has waited since since; it reports
// whether the delete was queued.
func (m *Manager) queueDeleteSince(accountID, thread string, since time.Time) bool {
	if thread == "" || accountID == "" {
		return false
	}
	m.dormantMu.Lock()
	if h := m.handoff.Load(); h != nil {
		// A handing-off process has no later state file: its successor,
		// which holds the sockets that can delete, gets the delete.
		m.dormantMu.Unlock()
		h.send(tailDelete, deleteState{Account: accountID, Thread: thread, Since: since})
		return true
	}
	list := m.pendingDeletes[accountID]
	if len(list) >= maxPendingDeletes {
		list = list[1:]
	}
	m.pendingDeletes[accountID] = append(list, pendingDelete{thread: thread, since: since})
	m.dormantMu.Unlock()
	return true
}

// drainDeletes sends the account's queued deletes over conv; whatever conv
// cannot send stays queued.
func (m *Manager) drainDeletes(accountID string, conv *conversation) {
	m.dormantMu.Lock()
	list := m.pendingDeletes[accountID]
	delete(m.pendingDeletes, accountID)
	m.dormantMu.Unlock()
	for index, item := range list {
		if conv.closed.Load() || conv.writeDelete(item.thread) != nil {
			m.dormantMu.Lock()
			m.pendingDeletes[accountID] = append(list[index:], m.pendingDeletes[accountID]...)
			m.dormantMu.Unlock()
			return
		}
	}
}

// flushDeletes sends queued deletes over a pooled socket of each account. An
// account without one gets a short-lived socket once its oldest delete waited
// dialAfter; a negative dialAfter never dials.
func (m *Manager) flushDeletes(ctx context.Context, dialAfter time.Duration) {
	m.dormantMu.Lock()
	waiting := make(map[string]time.Time, len(m.pendingDeletes))
	for accountID, list := range m.pendingDeletes {
		if len(list) > 0 {
			waiting[accountID] = list[0].since
		}
	}
	m.dormantMu.Unlock()
	for accountID, oldest := range waiting {
		if conv := m.pooledConversation(accountID); conv != nil {
			m.drainDeletes(accountID, conv)
			continue
		}
		if dialAfter >= 0 && time.Since(oldest) >= dialAfter {
			m.deleteOverFreshSocket(ctx, accountID)
		}
	}
}

func (m *Manager) pooledConversation(accountID string) *conversation {
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	for _, entry := range m.sessions {
		if entry.accountID == accountID && !entry.conv.closed.Load() {
			return entry.conv
		}
	}
	return nil
}

// deleteOverFreshSocket opens a socket on a free slot only to send the
// account's queued deletes.
func (m *Manager) deleteOverFreshSocket(ctx context.Context, accountID string) {
	if m.store == nil {
		return
	}
	acct, ok := m.store.GetAccount(accountID)
	if !ok {
		m.discardDeletes(accountID)
		return
	}
	if acct.Disabled || time.Until(time.Unix(int64(acct.AccessTokenExpiry), 0)) < time.Minute {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conv, err := m.dialConversation(ctx, acct, TurnRequest{RequestID: "cleanup"}, dialOptions{noEvict: true})
	if err != nil {
		if m.debug.Load() {
			log.Printf("[quick-ws] could not open a socket to delete sessions account=%s: %v", accountID, err)
		}
		return
	}
	m.drainDeletes(accountID, conv)
	conv.closeKeep("cleanup")
}

func (m *Manager) discardDeletes(accountID string) {
	m.dormantMu.Lock()
	delete(m.pendingDeletes, accountID)
	m.dormantMu.Unlock()
}

// janitor runs pool maintenance between turns.
func (m *Manager) janitor() {
	ticker := time.NewTicker(janitorInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.janitorStop:
			return
		case <-ticker.C:
			m.maintain()
		}
	}
}

func (m *Manager) maintain() {
	m.cleanupSessions()
	m.expireSpares()
	// Spares are consumed by requests, expired by the sweep above and
	// dropped when an account fills up. Without a periodic refill the pool
	// stays empty until the next arrival, which is exactly the request that
	// wanted a spare.
	m.topUpSpares()
	m.expireDormant()
	for _, accountID := range m.slotAccounts() {
		m.ensureHeadroom(accountID)
	}
	m.flushDeletes(context.Background(), orphanDialAfter)
}

// socketLost handles a pooled conversation whose socket ended without close():
// Quick dropped it (instance drain, idle timeout) or a heartbeat failed. The
// cloud session survives, so the conversation goes dormant. It reports false
// for a conversation that was not pooled.
func (m *Manager) socketLost(c *conversation, reason string) bool {
	m.sessionsMu.Lock()
	var lost *sessionEntry
	lostKey := ""
	for key, entry := range m.sessions {
		if entry.conv == c {
			lost, lostKey = entry, key
			delete(m.sessions, key)
			break
		}
	}
	m.sessionsMu.Unlock()
	if lost == nil {
		return false
	}
	m.retire(lost, lostKey, reason)
	return true
}

// sessionState is what Quick's session store reports about a thread.
type sessionState struct {
	status   int
	messages int
	err      error
}

// problem explains why a reattach to the session must not proceed, or "".
// Quick's session_connect silently creates an empty session for an unknown
// thread, so a session that is gone, empty or shorter than the gateway sent is
// not resumed.
func (s sessionState) problem(want int) string {
	switch {
	case s.status == 404:
		return "the cloud session no longer exists"
	case s.err != nil:
		return "could not verify the cloud session: " + truncate(s.err.Error(), 160)
	case s.messages == 0:
		return "the cloud session is empty"
	case s.messages < want:
		return fmt.Sprintf("the cloud session holds %d of %d user messages", s.messages, want)
	}
	return ""
}

// sessionState reads a thread's metadata from Quick's session store.
func (c *conversation) sessionState(ctx context.Context, thread string) sessionState {
	raw, err := c.api(ctx, "invokeAgent", map[string]any{
		"path":             "store/sessions/" + thread,
		"queryParams":      map[string]string{"_method": "GET", "surfaceType": surfaceType, "appVersion": clientversion.Version},
		"body":             map[string]any{},
		"outpostId":        c.outpost,
		"workingSessionId": c.working,
	})
	if err != nil {
		return sessionState{err: err}
	}
	status := operationStatus(raw)
	if status == 404 {
		return sessionState{status: status}
	}
	if status != 0 && (status < 200 || status >= 300) {
		return sessionState{status: status, err: fmt.Errorf("session lookup failed (%d)", status)}
	}
	var envelope struct {
		Body json.RawMessage `json:"body"`
	}
	_ = json.Unmarshal(raw, &envelope)
	body := []byte(envelope.Body)
	var text string
	if json.Unmarshal(envelope.Body, &text) == nil {
		body = []byte(text)
	}
	var meta struct {
		MessageCount *int `json:"message_count"`
	}
	if err := json.Unmarshal(body, &meta); err != nil || meta.MessageCount == nil {
		return sessionState{status: status, err: errors.New("session lookup returned no message count")}
	}
	return sessionState{status: status, messages: *meta.MessageCount}
}

// reattach resumes a dormant session on a new socket with the session's own
// outpost id: the id is part of the routing prompt, so keeping it keeps Quick's
// prompt cache warm. The session is verified while the socket dials. The
// record is used up when the reattach succeeds or finds the session gone;
// after any other failure the caller may restore it.
func (m *Manager) reattach(ctx context.Context, acct auth.Account, req TurnRequest, rec *dormantSession, stickKey string) (*conversation, Route, error) {
	route := Route{Path: "reattach", Reason: "dormant", Detail: rec.reason, Thread: rec.thread}
	checked := make(chan sessionState, 1)
	go func() {
		probe := &conversation{mgr: m, acct: acct, outpost: rec.outpost, working: rec.working}
		checked <- probe.sessionState(ctx, rec.thread)
	}()
	conv, err := m.dial(ctx, acct, req, dialOptions{resume: rec})
	if err != nil {
		return nil, route, err
	}
	state := <-checked
	if state.err != nil && state.status == 0 {
		// The lookup may need the device online; ask again over the socket.
		state = conv.sessionState(ctx, rec.thread)
	}
	if problem := state.problem(rec.userMsgs); problem != "" {
		conv.close("reattach_invalid")
		return nil, route, &staleDormantError{msg: problem}
	}
	if err := conv.attachSession(); err != nil {
		conv.close("attach_failed")
		return nil, route, err
	}
	conv.userMsgs = state.messages
	conv.origin = "reattach"
	conv.stickKey.Store(stickKey)
	m.claimStick(stickKey, conv, stickInUse)
	return conv, route, nil
}
