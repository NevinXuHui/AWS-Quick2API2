package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"quick2api/internal/apikeys"
	"quick2api/internal/chat"
	"quick2api/internal/config"
	"quick2api/internal/quick"
	"quick2api/internal/telemetry"
	"quick2api/internal/tokens"
)

// quickReportsItsOwnPrompt answers a turn the way Quick reports one: its own
// system prompt and tools read from the cache, a write, and the output.
func quickReportsItsOwnPrompt(ws *websocket.Conn, payload map[string]any) {
	gatewayFrame(ws, "text_delta", map[string]any{"delta": "ok"})
	gatewayFrame(ws, "turn_usage", map[string]any{
		"input_tokens": 4, "cache_read_tokens": 58000, "cache_write_tokens": 1200, "output_tokens": 7,
		"served_model_id": "us.anthropic.claude-opus-5-5",
	})
	gatewayFrame(ws, "message_complete", map[string]any{"text": "ok"})
}

func parseMessages(t *testing.T, body string) chat.Request {
	t.Helper()
	var request anthropicRequest
	if err := json.Unmarshal([]byte(body), &request); err != nil {
		t.Fatal(err)
	}
	converted, err := parseAnthropicRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	return converted
}

func jsonString(s string) string {
	encoded, _ := json.Marshal(s)
	return string(encoded)
}

// cachedSystemTurns are two turns of a /v1/messages conversation whose
// system prompt carries a breakpoint, and that prompt's tokens.
func cachedSystemTurns(t *testing.T, srv *Server) (first, second string, systemTokens int) {
	t.Helper()
	system := `[{"type":"text","text":` + jsonString(strings.Repeat("You are a careful assistant who reads every file before changing it. ", 80)) + `,"cache_control":{"type":"ephemeral"}}]`
	first = `{"model":"quick-opus-5.5","max_tokens":64,"system":` + system + `,"messages":[{"role":"user","content":"read main.go"}]}`
	second = `{"model":"quick-opus-5.5","max_tokens":64,"system":` + system + `,"messages":[
		{"role":"user","content":"read main.go"},{"role":"assistant","content":"ok"},{"role":"user","content":"now rename the handler"}]}`
	systemTokens = srv.counter.Request(chat.Request{System: parseMessages(t, first).System}).Total()
	if systemTokens < minCacheTokens {
		t.Fatalf("the system prompt is %d tokens, too short to cache", systemTokens)
	}
	return first, second, systemTokens
}

// A key billed locally is told, and charged, the client's own prompt as the
// gateway counts it: the system prompt its breakpoint marks is written on
// the first turn and read on the next, the rest is input, and the output is
// Quick's. Cleared, the key is billed what Quick reports again, and the
// gateway's count is still recorded next to it, unbilled.
func TestLocalBillingBillsTheClientsPrompt(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	logLines := requestLogLines(t, srv)
	stub.onUser = quickReportsItsOwnPrompt
	if err := srv.keys.SetPolicy("sk-test", &apikeys.Policy{BillingMode: config.BillingLocal}); err != nil {
		t.Fatal(err)
	}
	first, second, systemTokens := cachedSystemTurns(t, srv)
	firstTokens := srv.counter.Request(parseMessages(t, first)).Total()
	secondTokens := srv.counter.Request(parseMessages(t, second)).Total()

	for _, tc := range []struct {
		body string
		want [4]int // input, cache read, cache write, output
	}{
		{first, [4]int{firstTokens - systemTokens, 0, systemTokens, 7}},
		{second, [4]int{secondTokens - systemTokens, systemTokens, 0, 7}},
	} {
		w := postAPI(srv, "/v1/messages", tc.body)
		if w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		if got := clientUsage(t, "anthropic", false, w.Body.String()); got != tc.want {
			t.Fatalf("usage (input, cache read, cache write, output) = %v, want %v", got, tc.want)
		}
	}
	view := srv.keyLimits("sk-test")
	today := view.Today
	if today.InputTokens != int64(firstTokens+secondTokens-2*systemTokens) || today.CacheReadTokens != int64(systemTokens) ||
		today.CacheWriteTokens != int64(systemTokens) || today.OutputTokens != 14 {
		t.Fatalf("the key's usage today = %+v", today)
	}
	if view.Usage.Tokens != int64(firstTokens+secondTokens+14) {
		t.Fatalf("the key was charged %d tokens, want %d", view.Usage.Tokens, firstTokens+secondTokens+14)
	}

	if err := srv.keys.SetPolicy("sk-test", nil); err != nil {
		t.Fatal(err)
	}
	// Not the first request again: the reply cache would answer it.
	w := postAPI(srv, "/v1/messages", second)
	if got, want := clientUsage(t, "anthropic", false, w.Body.String()), [4]int{4, 58000, 1200, 7}; got != want {
		t.Fatalf("billed upstream: usage = %v, want Quick's %v", got, want)
	}
	if charged := srv.keyLimits("sk-test").Usage.Tokens; charged != int64(firstTokens+secondTokens+14)+4+58000+1200+7 {
		t.Fatalf("billed upstream, the key was charged %d tokens in all", charged)
	}
	recent := srv.metrics.Snapshot().Recent // newest first
	if len(recent) != 3 || !recent[1].BilledLocal || !recent[2].BilledLocal || recent[0].BilledLocal {
		t.Fatalf("recorded requests = %+v, want two billed locally and the last not", recent)
	}
	local := recent[0].Local
	if local == nil || recent[0].TotalTokens != 4+58000+1200+7 ||
		*local != (telemetry.TokenCount{InputTokens: secondTokens - systemTokens, CacheReadTokens: systemTokens, OutputTokens: 7, TotalTokens: secondTokens + 7}) {
		t.Fatalf("billed upstream, the request recorded Quick's %d tokens and the count %+v", recent[0].TotalTokens, local)
	}
	ends := linesOfType(logLines(), "turn_end")
	if len(ends) != 3 || ends[1]["billed_local"] != true || ends[2]["billed_local"] != nil {
		t.Fatalf("turn_end lines = %v", ends)
	}
	if logged, _ := ends[2]["local"].(map[string]any); logged["cache_read"] != float64(systemTokens) || logged["input"] != float64(secondTokens-systemTokens) {
		t.Fatalf("the last turn_end logged the count %v", ends[2]["local"])
	}
}

// With billing_no_cache the local count takes the client's whole prompt as
// plain input: nothing is cached, read or written, even when the client
// marks breakpoints.
func TestLocalBillingWithoutCacheCountsTheWholePromptAsInput(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	stub.onUser = quickReportsItsOwnPrompt
	cfg := *srv.conf()
	cfg.BillingMode = config.BillingLocal
	cfg.BillingNoCache = true
	srv.cfg.Store(&cfg)
	first, second, _ := cachedSystemTurns(t, srv)
	firstTokens := srv.counter.Request(parseMessages(t, first)).Total()
	secondTokens := srv.counter.Request(parseMessages(t, second)).Total()
	for _, tc := range []struct {
		body string
		want [4]int // input, cache read, cache write, output
	}{
		{first, [4]int{firstTokens, 0, 0, 7}},
		{second, [4]int{secondTokens, 0, 0, 7}},
	} {
		w := postAPI(srv, "/v1/messages", tc.body)
		if w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		if got := clientUsage(t, "anthropic", false, w.Body.String()); got != tc.want {
			t.Fatalf("usage (input, cache read, cache write, output) = %v, want %v", got, tc.want)
		}
	}
	view := srv.keyLimits("sk-test")
	if view.Today.InputTokens != int64(firstTokens+secondTokens) || view.Today.CacheReadTokens != 0 ||
		view.Today.CacheWriteTokens != 0 || view.Today.OutputTokens != 14 {
		t.Fatalf("the key's usage today = %+v", view.Today)
	}
}

// A key's own billing_no_cache overrides the gateway's, both ways: a key can
// skip the prompt cache while the gateway caches for the others, and a key
// can keep the cache while the gateway skips it.
func TestLocalBillingKeyOverridesNoCache(t *testing.T) {
	for _, tc := range []struct {
		name    string
		gateway bool
		key     bool
		caches  bool
	}{
		{"key skips the cache the gateway keeps", false, true, false},
		{"key keeps the cache the gateway skips", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newGatewayStub(t)
			srv := newAccountsServer(t, stub.srv.URL, "a1")
			stub.onUser = quickReportsItsOwnPrompt
			cfg := *srv.conf()
			cfg.BillingMode = config.BillingLocal
			cfg.BillingNoCache = tc.gateway
			srv.cfg.Store(&cfg)
			noCache := tc.key
			if err := srv.keys.SetPolicy("sk-test", &apikeys.Policy{BillingMode: config.BillingLocal, BillingNoCache: &noCache}); err != nil {
				t.Fatal(err)
			}
			first, second, systemTokens := cachedSystemTurns(t, srv)
			firstTokens := srv.counter.Request(parseMessages(t, first)).Total()
			secondTokens := srv.counter.Request(parseMessages(t, second)).Total()
			want := [][4]int{
				{firstTokens, 0, 0, 7},
				{secondTokens, 0, 0, 7},
			}
			if tc.caches {
				want = [][4]int{
					{firstTokens - systemTokens, 0, systemTokens, 7},
					{secondTokens - systemTokens, systemTokens, 0, 7},
				}
			}
			for i, body := range []string{first, second} {
				w := postAPI(srv, "/v1/messages", body)
				if w.Code != http.StatusOK {
					t.Fatalf("%d %s", w.Code, w.Body.String())
				}
				if got := clientUsage(t, "anthropic", false, w.Body.String()); got != want[i] {
					t.Fatalf("turn %d usage (input, cache read, cache write, output) = %v, want %v", i+1, got, want[i])
				}
			}
		})
	}
}

// The thinking a client sends back with an assistant turn is part of the
// prompt it is billed, as Anthropic keeps it (Claude Opus 4.5 and later):
// the next turn's breakpoint writes it with the rest of what the turn added.
func TestLocalBillingCountsTheThinkingSentBack(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	stub.onUser = quickReportsItsOwnPrompt
	if err := srv.keys.SetPolicy("sk-test", &apikeys.Policy{BillingMode: config.BillingLocal}); err != nil {
		t.Fatal(err)
	}
	task := jsonString(strings.Repeat("Read every file under internal/server before changing the handler. ", 80))
	thinking := strings.Repeat("The handler is registered twice, so the rename has to touch both places. ", 40)
	first := `{"model":"quick-opus-5.5","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":` + task + `,"cache_control":{"type":"ephemeral"}}]}]}`
	second := func(reply string) string {
		return `{"model":"quick-opus-5.5","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":` + task + `}]},
			{"role":"assistant","content":[` + reply + `{"type":"text","text":"ok"}]},
			{"role":"user","content":[{"type":"text","text":"now rename the handler","cache_control":{"type":"ephemeral"}}]}]}`
	}
	withThinking := second(`{"type":"thinking","thinking":` + jsonString(thinking) + `,"signature":"c2ln"},`)
	firstTokens := srv.counter.Request(parseMessages(t, first)).Total()
	added := srv.counter.Request(parseMessages(t, second(""))).Total() - firstTokens
	thinkingTokens := srv.counter.Request(chat.Request{System: thinking}).Total()
	if firstTokens < minCacheTokens || thinkingTokens < 300 {
		t.Fatalf("the first turn is %d tokens and the thinking %d, too short to tell", firstTokens, thinkingTokens)
	}

	var got [4]int // input, cache read, cache write, output
	for _, body := range []string{first, withThinking} {
		w := postAPI(srv, "/v1/messages", body)
		if w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		got = clientUsage(t, "anthropic", false, w.Body.String())
	}
	if newTokens := got[0] + got[2]; got[1] != firstTokens || newTokens < added+thinkingTokens-2 || newTokens > added+thinkingTokens+2 || got[3] != 7 {
		t.Fatalf("second turn (input, cache read, cache write, output) = %v, want %d read and the %d tokens it added plus its thinking's %d new",
			got, firstTokens, added, thinkingTokens)
	}
}

// The prompt cache is saved with the server's state and read back by the
// next process: after a restart the conversation's next turn still reads the
// prefix it wrote before, and the file names no API key.
func TestPromptCacheSurvivesARestart(t *testing.T) {
	stub := newGatewayStub(t)
	stub.onUser = quickReportsItsOwnPrompt
	path := filepath.Join(t.TempDir(), "prompt_cache.bin")
	before := newAccountsServer(t, stub.srv.URL, "a1")
	first, second, systemTokens := cachedSystemTurns(t, before)
	if restored, err := before.EnablePromptCacheState(path); restored || err != nil {
		t.Fatalf("no file yet: restored %t, %v", restored, err)
	}
	if w := postAPI(before, "/v1/messages", first); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if err := before.FlushState(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || bytes.Contains(data, []byte("sk-test")) {
		t.Fatalf("the saved cache (%v) must not name the key", err)
	}

	after := newAccountsServer(t, stub.srv.URL, "a1")
	if restored, err := after.EnablePromptCacheState(path); !restored || err != nil {
		t.Fatalf("restored %t, %v", restored, err)
	}
	if w := postAPI(after, "/v1/messages", second); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if local := after.metrics.Snapshot().Recent[0].Local; local == nil || local.CacheReadTokens != systemTokens || local.CacheWriteTokens != 0 {
		t.Fatalf("the turn after the restart was counted %+v, want the system prompt's %d tokens read", local, systemTokens)
	}
}

// A Messages API conversation whose client sends no cache_control
// breakpoint is billed as automatic prefix caching once the caller asks for
// it: the first turn is all input (and writes the prefix), and the next turn
// reads the shared prefix in steps of 128 tokens and writes nothing. Before
// this no Messages API request without a breakpoint cached anything, which
// left most new conversations with no cache at all in the local count.
func TestGatewayLocalBillingCachesUnmarkedAnthropicPrefixes(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	stub.onUser = quickReportsItsOwnPrompt
	cfg := *srv.conf()
	cfg.BillingMode = config.BillingLocal
	srv.cfg.Store(&cfg)
	system := `[{"type":"text","text":` + jsonString(strings.Repeat("You are a careful assistant who reads every file before changing it. ", 80)) + `}]`
	first := `{"model":"quick-opus-5.5","max_tokens":64,"system":` + system + `,"messages":[{"role":"user","content":"read main.go"}]}`
	second := `{"model":"quick-opus-5.5","max_tokens":64,"system":` + system + `,"messages":[
		{"role":"user","content":"read main.go"},
		{"role":"assistant","content":[{"type":"text","text":"ok"}]},
		{"role":"user","content":"now rename the handler"}]}`
	if req := parseMessages(t, first); req.Breakpoints() != 0 {
		t.Fatalf("the unmarked request has %d breakpoints, want 0", req.Breakpoints())
	}
	one := clientUsage(t, "anthropic", false, postAPI(srv, "/v1/messages", first).Body.String())
	if one[0] < minCacheTokens || one[1] != 0 || one[2] != 0 || one[3] != 7 {
		t.Fatalf("first turn usage = %v, want only input and Quick's output", one)
	}
	two := clientUsage(t, "anthropic", false, postAPI(srv, "/v1/messages", second).Body.String())
	read := two[1]
	if read == 0 || read%128 != 0 || read > one[0] || read <= one[0]-128 || two[2] != 0 {
		t.Fatalf("second turn usage = %v, want a share of %d read in steps of 128", two, one[0])
	}
	if local := srv.metrics.Snapshot().Recent[0].Local; local == nil || local.CacheReadTokens != read || local.CacheWriteTokens != 0 {
		t.Fatalf("the second turn was counted %+v, want %d tokens read locally", local, read)
	}
}

// With billing_mode local, a Chat Completions conversation is billed as
// OpenAI caches: nothing on the first turn, and the next one reads the
// prefix it shares with the first in steps of 128 tokens.
func TestGatewayLocalBillingCachesOpenAIPrefixes(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	stub.onUser = quickReportsItsOwnPrompt
	cfg := *srv.conf()
	cfg.BillingMode = config.BillingLocal
	srv.cfg.Store(&cfg)
	system := jsonString(strings.Repeat("Answer in English and cite the file you read. ", 120))
	first := `{"model":"quick-opus-5.5","messages":[{"role":"system","content":` + system + `},{"role":"user","content":"read main.go"}]}`
	second := `{"model":"quick-opus-5.5","messages":[{"role":"system","content":` + system + `},{"role":"user","content":"read main.go"},
		{"role":"assistant","content":"ok"},{"role":"user","content":"now rename the handler"}]}`
	w := postAPI(srv, "/v1/chat/completions", first)
	one := clientUsage(t, "openai", false, w.Body.String())
	if one[0] < minCacheTokens || one[1] != 0 || one[2] != 0 || one[3] != 7 {
		t.Fatalf("first turn usage = %v, want only input and Quick's output", one)
	}
	w = postAPI(srv, "/v1/chat/completions", second)
	two := clientUsage(t, "openai", false, w.Body.String())
	if read := two[1]; read == 0 || read%128 != 0 || read > one[0] || read <= one[0]-128 || two[2] != 0 {
		t.Fatalf("second turn usage = %v after a first turn of %d tokens, want the shared prefix read in steps of 128", two, one[0])
	}
}

// count_tokens counts as the key is billed: the gateway's counter for a key
// billed locally, the byte estimate for any other.
func TestCountTokensFollowsTheKeysBillingMode(t *testing.T) {
	srv := newTestServer(t)
	code := "func (s *Server) handleKeyInfo(w http.ResponseWriter, r *http.Request) {\n\tif r.Method != http.MethodGet {\n\t\tw.Header().Set(\"Allow\", \"GET\")\n\t\treturn\n\t}\n\tkey := requestKey(r.Context())\n\tpolicy, usage := s.keys.Lookup(key)\n}\n"
	body := `{"model":"quick-smart","max_tokens":10,"system":"Review this code.","messages":[{"role":"user","content":` + jsonString(code) + `}]}`
	estimate := estimateInputTokens([]byte(body))
	if got := countTokens(t, srv, body); got != estimate {
		t.Fatalf("billed upstream: %d tokens, want the estimate %d", got, estimate)
	}
	if err := srv.keys.SetPolicy("sk-test-secret", &apikeys.Policy{BillingMode: config.BillingLocal}); err != nil {
		t.Fatal(err)
	}
	counted := srv.counter.Request(parseMessages(t, body)).Total()
	if counted == estimate {
		t.Fatalf("the counter and the estimate agree (%d): the test cannot tell them apart", counted)
	}
	if got := countTokens(t, srv, body); got != counted {
		t.Fatalf("billed locally: %d tokens, want the counter's %d", got, counted)
	}
}

// A local bill leaves out what Quick answered the staged parts of a prompt
// with, and reports an hour's cache write in Anthropic's split.
func TestLocalBillLeavesOutStagedAcknowledgements(t *testing.T) {
	b := &billing{local: true, bill: tokens.Bill{Input: 10, CacheRead: 20, CacheWrite: 30, CacheWrite1h: 5}, commit: func() {}}
	got := b.usage(&quick.TurnUsage{InputTokens: 4, CacheReadTokens: 58000, OutputTokens: 50, StagedOutputTokens: 8, ServedModelID: "m"})
	want := quick.TurnUsage{InputTokens: 10, CacheReadTokens: 20, CacheWriteTokens: 35, CacheWrite1hTokens: 5, OutputTokens: 42, TotalTokens: 107, ServedModelID: "m"}
	if *got != want {
		t.Fatalf("billed %+v, want %+v", *got, want)
	}
	split, _ := anthropicUsage(got)["cache_creation"].(map[string]any)
	if split["ephemeral_5m_input_tokens"] != 30 || split["ephemeral_1h_input_tokens"] != 5 {
		t.Fatalf("cache_creation = %v", split)
	}
}
