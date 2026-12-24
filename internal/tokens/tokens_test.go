package tokens

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"quick2api/internal/chat"
)

// letters is a counter that charges one token per lowercase letter and
// nothing else, so a test sizes a text exactly.
func letters(t *testing.T) *Counter {
	t.Helper()
	c := Calibration{Version: calibrationVersion, Weights: map[string]float64{}}
	for _, name := range featureNames {
		c.Weights[name] = 0
	}
	c.Weights["lower_letters"] = 1
	m, err := c.Counter()
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func pngOf(t *testing.T, width, height int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, width, height))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A request is counted by part, and an image costs what Anthropic charges for
// its size: width × height / 750, scaled to a 1568-pixel side and capped at
// 1600; an image whose bytes the request does not carry costs the cap.
func TestRequestCountsPartsAndImagesBySize(t *testing.T) {
	m := letters(t)
	small := chat.Image{Name: "small.png", MimeType: "image/png", Data: pngOf(t, 100, 100)}
	large := chat.Image{Name: "large.png", MimeType: "image/png", Data: pngOf(t, 3000, 1500)}
	req := chat.Request{
		System: strings.Repeat("a", 10),
		Tools:  []chat.Tool{{Name: "aa", Description: "aaa"}},
		Images: []chat.Image{small},
		Messages: []chat.Message{
			{Role: "user", Blocks: []chat.Block{{Type: "text", Text: "aaaa"}, {Type: "image", Digest: chat.ImageDigest(small)}}},
			{Role: "assistant", Blocks: []chat.Block{{Type: "tool_use", ID: "t1", Name: "bb"}}},
			{Role: "user", Blocks: []chat.Block{
				{Type: "tool_result", ToolUseID: "t1", Content: []chat.Block{{Type: "image", Digest: chat.ImageDigest(large), Image: &large}}},
				{Type: "image", Digest: "sha256:not-in-this-request"},
			}},
		},
	}
	got := m.Request(req)
	want := Count{System: 10, Tools: 5, Messages: 6, Images: 14 + 1600 + 1600}
	if got.System != want.System || got.Tools != want.Tools || got.Messages != want.Messages || got.Images != want.Images || got.Total() != 3235 {
		t.Fatalf("count = %+v total %d, want %+v total 3235", got, got.Total(), want)
	}
	if p := m.Prompt(req); p.Tokens() != got.Total() {
		t.Fatalf("prompt = %d tokens, request = %d", p.Tokens(), got.Total())
	}
}

// remembering is the built-in calibration with a memory of its own, in
// generations of limit blocks.
func remembering(limit int) *Counter {
	m := *Builtin()
	m.memo = newCountMemo(limit)
	return &m
}

// countsAfresh fails unless m counts req as a counter of the same weights
// that remembers nothing counts it: each block's tokens, prefix name and
// breakpoint, and the request's parts.
func countsAfresh(t *testing.T, m *Counter, req chat.Request) {
	t.Helper()
	afresh := *m
	afresh.memo = nil
	got, want := m.Prompt(req).blocks, afresh.Prompt(req).blocks
	if len(got) != len(want) {
		t.Errorf("remembering, the prompt has %d blocks, counted afresh %d", len(got), len(want))
	}
	for i := range min(len(got), len(want)) {
		if got[i] != want[i] {
			t.Errorf("block %d: remembering %+v, counted afresh %+v", i, got[i], want[i])
			break
		}
	}
	if got, want := m.Request(req), afresh.Request(req); got != want {
		t.Errorf("remembering, the request counts %+v, counted afresh %+v", got, want)
	}
}

// interleaved are the requests of four coding agents' conversations as the
// users of one key send them, a turn of each in turn. Each sends the same
// tools and system prompt, then a tool call and its result a turn, its
// thinking, and a breakpoint on its last message. One clears an old tool
// result halfway, as agents do when their context fills. One attaches a
// picture, whose bytes only the turn that attached it carries, and its
// tools return a screenshot and an image whose bytes are gone. Last, a tool
// result spells the screenshot's digest where its sibling sends the
// screenshot.
func interleaved(t *testing.T) []chat.Request {
	t.Helper()
	tools := []chat.Tool{
		{Name: "read_file", Description: "Reads a file of the workspace.", Schema: json.RawMessage(`{"type": "object", "properties": {"path": {"type": "string"}}}`)},
		{Name: "edit_file", Description: "Replaces text in a file.", Schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"old":{"type":"string"},"new":{"type":"string"}}}`), Cache: "5m"},
	}
	agent := func(name string, opening []chat.Block, result func(turn int) []chat.Block, edit func(turn int, req *chat.Request)) []chat.Request {
		messages := []chat.Message{user(opening...)}
		var requests []chat.Request
		for turn := range 12 {
			call := fmt.Sprintf("toolu_%s%02d", name, turn)
			messages = append(messages,
				chat.Message{Role: "assistant", Thinking: fmt.Sprintf("Turn %d: %s registers the handler twice.", turn, name), Blocks: []chat.Block{
					text(fmt.Sprintf("Reading file %d.", turn), ""),
					{Type: "tool_use", ID: call, Name: "read_file", Input: json.RawMessage(fmt.Sprintf(`{"path": "internal/%s/file%d.go"}`, name, turn))},
				}},
				user(chat.Block{Type: "tool_result", ToolUseID: call, Content: result(turn)}),
			)
			req := chat.Request{System: "You are a coding agent. Read before you edit.", SystemCache: "5m", Tools: tools, Messages: slices.Clone(messages)}
			last := &req.Messages[len(req.Messages)-1]
			last.Blocks = slices.Clone(last.Blocks)
			last.Blocks[0].Cache = "5m"
			if edit != nil {
				edit(turn, &req)
			}
			requests = append(requests, req)
		}
		return requests
	}
	source := func(name string) func(int) []chat.Block {
		return func(turn int) []chat.Block {
			return []chat.Block{text(fmt.Sprintf("package %s\n\nfunc Handle%d(w http.ResponseWriter, r *http.Request) {\n\tserve(w, r, %d)\n}\n", name, turn, 7*turn), "")}
		}
	}
	photo := chat.Image{Name: "photo.png", MimeType: "image/png", Data: pngOf(t, 640, 480)}
	screenshot := chat.Image{Name: "shot.png", MimeType: "image/png", Data: pngOf(t, 1200, 800)}
	shown := chat.Block{Type: "image", Digest: chat.ImageDigest(screenshot), Image: &screenshot}
	conversations := [][]chat.Request{
		agent("a", []chat.Block{text("Rename the handler and update its callers.", "")}, source("a"), nil),
		agent("b", []chat.Block{text("Add a test for the handler.", "")}, source("b"), nil),
		agent("c", []chat.Block{text("Find where the handler is registered.", "")}, source("c"), func(turn int, req *chat.Request) {
			if turn >= 6 {
				cleared := &req.Messages[4] // the result of turn 1
				cleared.Blocks = []chat.Block{{Type: "tool_result", ToolUseID: cleared.Blocks[0].ToolUseID, Content: []chat.Block{text("[Old tool result content cleared]", "")}}}
			}
		}),
		agent("d", []chat.Block{text("Why does the page look like this?", ""), {Type: "image", Digest: chat.ImageDigest(photo)}}, func(turn int) []chat.Block {
			switch turn {
			case 1:
				return []chat.Block{text("The page as rendered:", ""), shown}
			case 2:
				return []chat.Block{{Type: "image", Digest: "sha256:no-longer-in-the-request"}}
			}
			return source("d")(turn)
		}, func(turn int, req *chat.Request) {
			if turn == 0 {
				req.Images = []chat.Image{photo}
			}
		}),
	}
	var requests []chat.Request
	for turn := range 12 {
		for _, c := range conversations {
			requests = append(requests, c[turn])
		}
	}
	sibling := func(content chat.Block) chat.Request {
		req := conversations[3][4]
		req.Messages = slices.Clone(req.Messages)
		last := &req.Messages[len(req.Messages)-1]
		last.Blocks = []chat.Block{{Type: "tool_result", ToolUseID: last.Blocks[0].ToolUseID, Content: []chat.Block{content}}}
		return req
	}
	withImage, spelled := sibling(shown), sibling(text(shown.Digest, ""))
	return append(requests, withImage, spelled, withImage, spelled)
}

// A counter remembers the blocks it counted, by the prefix each ends, so a
// conversation's next turn counts only what it added; what it remembers
// never changes a count. Conversations that share their tools and system
// prompt, clear an old tool result, attach images later turns no longer
// carry and spell an image's digest as a tool's text, a turn of each in
// turn, count block by block as a counter that remembers nothing counts
// them: remembered whole, evicted all along, and from several requests at
// once.
func TestRememberedBlocksCountAsCountedAfresh(t *testing.T) {
	requests := interleaved(t)
	t.Run("remembered", func(t *testing.T) {
		m := remembering(countMemoGeneration)
		for _, req := range requests {
			countsAfresh(t, m, req)
		}
	})
	t.Run("evicted", func(t *testing.T) {
		const limit = 8
		m := remembering(limit)
		for _, req := range requests {
			countsAfresh(t, m, req)
			if n := len(m.memo.young) + len(m.memo.old); n > 2*limit {
				t.Fatalf("the counter remembers %d blocks, want at most %d", n, 2*limit)
			}
		}
	})
	t.Run("concurrently", func(t *testing.T) {
		m := remembering(32)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				for _, req := range requests {
					countsAfresh(t, m, req)
				}
			})
		}
		wg.Wait()
	})
}

func uniform(weight float64) Calibration {
	c := Calibration{Version: calibrationVersion, Weights: map[string]float64{}}
	for _, name := range featureNames {
		c.Weights[name] = weight
	}
	return c
}

// A calibration the gateway cannot count with is refused whole, never read
// in part.
func TestCalibrationRefusesWeightsItCannotUse(t *testing.T) {
	for name, edit := range map[string]func(*Calibration){
		"another version":    func(c *Calibration) { c.Version = calibrationVersion + 1 },
		"a missing weight":   func(c *Calibration) { delete(c.Weights, "han") },
		"an unknown weight":  func(c *Calibration) { delete(c.Weights, "han"); c.Weights["emoji"] = 1 },
		"an extra weight":    func(c *Calibration) { c.Weights["emoji"] = 1 },
		"a negative weight":  func(c *Calibration) { c.Weights["han"] = -1 },
		"a weight not a num": func(c *Calibration) { c.Weights["han"] = math.NaN() },
		"an infinite weight": func(c *Calibration) { c.Weights["han"] = math.Inf(1) },
		"a negative base":    func(c *Calibration) { c.Intercept = -1 },
	} {
		c := uniform(0.5)
		edit(&c)
		if _, err := c.Counter(); err == nil {
			t.Errorf("a calibration with %s was accepted", name)
		}
	}
	if _, err := uniform(0.5).Counter(); err != nil {
		t.Fatalf("a valid calibration was refused: %v", err)
	}
}

// What calibrate saves is what the gateway counts with, and without a file
// it counts with the built-in calibration.
func TestSavedCalibrationLoads(t *testing.T) {
	dir := t.TempDir()
	m, err := Load(filepath.Join(dir, CalibrationFile))
	if err != nil || m != Builtin() {
		t.Fatalf("no file: %v, %v; want the built-in counter", m, err)
	}
	c := uniform(0.25)
	c.Weights["han"] = 1.5
	c.Intercept = 2
	path := filepath.Join(dir, CalibrationFile)
	if err := c.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := c.Counter()
	for _, text := range []string{"hello world", "你好，世界", "func main() {\n\treturn\n}"} {
		if loaded.Text(text) != want.Text(text) {
			t.Fatalf("%q: loaded %d, saved %d", text, loaded.Text(text), want.Text(text))
		}
	}
}

// fitTexts are texts of every kind of character, put together at random.
func fitTexts(n int) []string {
	pieces := []string{"the quick brown fox", "HTTPServer", "parseJSON2", "snake_case_name", "1234567", "3.14159",
		"    indented", "\t\ttabbed", "\n\n", "!=", "(){}[];", "网关把请求转发到账号池", "テストは成功しました", "안녕하세요",
		"Привет", "café naïve", "→ ✓ ★", "🚀🔥", "https://example.com/a/b?c=d", "a", "Zebra", "UPPER CASE"}
	rng := rand.New(rand.NewPCG(1, 2))
	texts := make([]string, n)
	for i := range texts {
		var b strings.Builder
		for range 3 + rng.IntN(40) {
			b.WriteString(pieces[rng.IntN(len(pieces))])
			b.WriteString([]string{" ", "", "\n", ", "}[rng.IntN(4)])
		}
		texts[i] = b.String()
	}
	return texts
}

// Measurements a linear counter made exactly are fitted back exactly, and so
// is each held-out text: the fit finds the weights, not a near miss.
func TestFitRecoversTheWeightsOfExactMeasurements(t *testing.T) {
	truth := Builtin()
	var samples []Sample
	for _, text := range fitTexts(160) {
		samples = append(samples, Sample{Text: text, Tokens: truth.estimate(text)})
	}
	fitted, err := Fit(samples).Counter()
	if err != nil {
		t.Fatal(err)
	}
	held := CrossValidate(samples, 5)
	for i, sample := range samples {
		if e := math.Abs(fitted.estimate(sample.Text)/sample.Tokens - 1); e > 1e-4 {
			t.Fatalf("fit is %.4f%% off on %q", 100*e, sample.Text)
		}
		if e := math.Abs(held[i]/sample.Tokens - 1); e > 1e-4 {
			t.Fatalf("held-out prediction is %.4f%% off on %q", 100*e, sample.Text)
		}
	}
	if a := Score(samples, held); a.MaxAbsError > 1e-4 || a.Scored == 0 {
		t.Fatalf("score = %+v", a)
	}
}

// cacheAt is a cache whose clock the test sets.
func cacheAt(clock *time.Time) *Cache {
	c := NewCache()
	c.now = func() time.Time { return *clock }
	return c
}

func text(s string, cache string) chat.Block { return chat.Block{Type: "text", Text: s, Cache: cache} }

// conversation is a system prompt of 2000 tokens, cached with ttl, then the
// messages.
func conversation(ttl string, messages ...chat.Message) chat.Request {
	return chat.Request{System: strings.Repeat("s", 2000), SystemCache: ttl, Messages: messages}
}

func user(blocks ...chat.Block) chat.Message { return chat.Message{Role: "user", Blocks: blocks} }
func assistant(blocks ...chat.Block) chat.Message {
	return chat.Message{Role: "assistant", Blocks: blocks}
}

var anthropic = Rules{MinTokens: 1024}

func price(t *testing.T, c *Cache, m *Counter, req chat.Request, rules Rules, commit bool) Bill {
	t.Helper()
	bill, done := c.Price("key", m.Prompt(req), rules)
	if commit {
		done()
	}
	return bill
}

// Breakpoints bill as Anthropic does: the first request writes every prefix
// a breakpoint marks; the next turn reads the longest one it finds and
// writes only what it added; what follows the last breakpoint is input.
func TestCacheBillsBreakpointsLikeAnthropic(t *testing.T) {
	m := letters(t)
	clock := time.Unix(1_800_000_000, 0)
	c := cacheAt(&clock)
	first := conversation("5m", user(text(strings.Repeat("b", 500), "5m")))
	if got, want := price(t, c, m, first, anthropic, true), (Bill{CacheWrite: 2500}); got != want {
		t.Fatalf("first turn = %+v, want %+v", got, want)
	}
	second := conversation("5m",
		user(text(strings.Repeat("b", 500), "")),
		assistant(text(strings.Repeat("c", 300), "")),
		user(text(strings.Repeat("d", 200), "5m"), text(strings.Repeat("e", 100), "")))
	if got, want := price(t, c, m, second, anthropic, true), (Bill{CacheRead: 2500, CacheWrite: 500, Input: 100}); got != want {
		t.Fatalf("second turn = %+v, want %+v", got, want)
	}
	// A request that is never billed writes nothing.
	clock = clock.Add(time.Second)
	other := NewCache()
	if got, want := price(t, other, m, first, anthropic, false), (Bill{CacheWrite: 2500}); got != want {
		t.Fatalf("uncommitted = %+v, want %+v", got, want)
	}
	if got, want := price(t, other, m, first, anthropic, false), (Bill{CacheWrite: 2500}); got != want {
		t.Fatalf("after an uncommitted request = %+v, want %+v", got, want)
	}
	// Another key shares nothing.
	if bill, _ := c.Price("other key", m.Prompt(first), anthropic); bill != (Bill{CacheWrite: 2500}) {
		t.Fatalf("another scope = %+v", bill)
	}
}

// The reasoning an assistant turn comes back with is prompt like the rest,
// read first in its turn: it is counted, the next breakpoint writes it and
// the turn after reads it, and once a client stops sending it back the turns
// after it no longer match what was cached.
func TestThinkingSentBackIsPartOfThePrompt(t *testing.T) {
	m := letters(t)
	clock := time.Unix(1_800_000_000, 0)
	c := cacheAt(&clock)
	first := conversation("5m", user(text(strings.Repeat("b", 500), "5m")))
	if got, want := price(t, c, m, first, anthropic, true), (Bill{CacheWrite: 2500}); got != want {
		t.Fatalf("first turn = %+v, want %+v", got, want)
	}
	reply := assistant(text(strings.Repeat("c", 100), ""))
	reply.Thinking = strings.Repeat("r", 300)
	history := []chat.Message{user(text(strings.Repeat("b", 500), "")), reply}
	second := conversation("5m", append(history, user(text(strings.Repeat("d", 200), "5m")))...)
	if got := m.Request(second).Total(); got != 2000+500+300+100+200 {
		t.Fatalf("the second turn counts %d tokens, want its thinking's 300 among them", got)
	}
	if got, want := price(t, c, m, second, anthropic, true), (Bill{CacheRead: 2500, CacheWrite: 600}); got != want {
		t.Fatalf("second turn = %+v, want %+v", got, want)
	}
	more := []chat.Message{user(text(strings.Repeat("d", 200), "")), assistant(text(strings.Repeat("e", 50), "")), user(text(strings.Repeat("f", 10), "5m"))}
	third := conversation("5m", append(history, more...)...)
	if got, want := price(t, c, m, third, anthropic, false), (Bill{CacheRead: 3100, CacheWrite: 60}); got != want {
		t.Fatalf("third turn = %+v, want %+v", got, want)
	}
	dropped := third
	dropped.Messages = append([]chat.Message{history[0], assistant(text(strings.Repeat("c", 100), ""))}, more...)
	if got, want := price(t, c, m, dropped, anthropic, false), (Bill{CacheRead: 2500, CacheWrite: 360}); got != want {
		t.Fatalf("third turn without the thinking = %+v, want %+v", got, want)
	}
}

// A prefix lasts five minutes unused, an hour when its breakpoint asks for
// one, and every read keeps it that long again. An hour's write is billed
// apart.
func TestCacheExpiresAndRefreshes(t *testing.T) {
	m := letters(t)
	clock := time.Unix(1_800_000_000, 0)
	c := cacheAt(&clock)
	req := conversation("5m", user(text(strings.Repeat("b", 10), "")))
	price(t, c, m, req, anthropic, true)
	clock = clock.Add(4 * time.Minute)
	if got := price(t, c, m, req, anthropic, true); got.CacheRead != 2000 {
		t.Fatalf("at 4 minutes = %+v, want a read", got)
	}
	clock = clock.Add(4 * time.Minute) // 8 minutes after the write, 4 after the read
	if got := price(t, c, m, req, anthropic, false); got.CacheRead != 2000 {
		t.Fatalf("4 minutes after a read = %+v, want a read", got)
	}
	clock = clock.Add(6 * time.Minute)
	if got := price(t, c, m, req, anthropic, false); got != (Bill{CacheWrite: 2000, Input: 10}) {
		t.Fatalf("6 minutes unused = %+v, want a new write", got)
	}

	hour := conversation("1h", user(text(strings.Repeat("b", 10), "")))
	if got := price(t, c, m, hour, anthropic, true); got != (Bill{CacheWrite1h: 2000, Input: 10}) {
		t.Fatalf("an hour's write = %+v", got)
	}
	clock = clock.Add(50 * time.Minute)
	if got := price(t, c, m, hour, anthropic, false); got.CacheRead != 2000 {
		t.Fatalf("50 minutes after an hour's write = %+v, want a read", got)
	}
}

// A saved cache loads into a new one as the next process reads it: what the
// first would read the second reads, what expired meanwhile is gone, a file
// it cannot read changes nothing, an unchanged cache is not written again,
// and the file holds neither the scope nor the prompt.
func TestCacheSurvivesSaveAndLoad(t *testing.T) {
	m := letters(t)
	clock := time.Unix(1_800_000_000, 0)
	c := cacheAt(&clock)
	const minutes, hour = "sk-q2a-secret\x00m\x00anthropic", "sk-other\x00m\x00anthropic"
	short := conversation("5m", user(text(strings.Repeat("b", 10), "")))
	long := conversation("1h", user(text(strings.Repeat("b", 10), "")))
	for scope, req := range map[string]chat.Request{minutes: short, hour: long} {
		_, commit := c.Price(scope, m.Prompt(req), anthropic)
		commit()
	}
	var saved []byte
	if err := c.Save(func(data []byte) error { saved = data; return nil }); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(saved, []byte("sk-")) || bytes.Contains(saved, []byte("ssss")) {
		t.Fatal("the saved cache holds a scope's name or the prompt")
	}
	if err := c.Save(func([]byte) error { t.Error("an unchanged cache was written again"); return nil }); err != nil {
		t.Fatal(err)
	}
	reads := func(c *Cache, scope string, req chat.Request) bool {
		bill, _ := c.Price(scope, m.Prompt(req), anthropic)
		return bill.CacheRead == 2000
	}

	clock = clock.Add(4 * time.Minute)
	next := cacheAt(&clock)
	if err := next.Load(saved); err != nil {
		t.Fatal(err)
	}
	damaged := bytes.Clone(saved)
	damaged[len(cacheMagic)] ^= 1
	for name, data := range map[string][]byte{"damaged": damaged, "torn": saved[:len(saved)-3], "empty": nil} {
		if err := next.Load(data); err == nil {
			t.Errorf("a %s file loaded", name)
		}
	}
	if !reads(next, minutes, short) || !reads(next, hour, long) {
		t.Fatal("4 minutes after the save, the loaded cache does not read what the saved one wrote")
	}

	clock = clock.Add(2 * time.Minute)
	late := cacheAt(&clock)
	if err := late.Load(saved); err != nil {
		t.Fatal(err)
	}
	if reads(late, minutes, short) || !reads(late, hour, long) {
		t.Fatal("6 minutes after the save, want the five-minute prefix gone and the hour's kept")
	}
}

// Prefix names are the same in every process, so a cache one process saved
// means the same prompts to the next one (Cache.Load): another run of this
// test binary names a prompt exactly as this one does.
func TestPrefixNamesAreTheSameInEveryProcess(t *testing.T) {
	prompt := letters(t).Prompt(conversation("5m", user(text("read main.go", "")), assistant(text("ok", "1h"))))
	names := fmt.Sprintf("names %v", prompt.blocks)
	if os.Getenv("QUICK2API_TEST_PREFIX_NAMES") != "" {
		fmt.Println(names)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestPrefixNamesAreTheSameInEveryProcess$")
	cmd.Env = append(os.Environ(), "QUICK2API_TEST_PREFIX_NAMES=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(string(out), names+"\n") {
		t.Fatalf("another process named the prompt\n%s\nthis one named it\n%s", out, names)
	}
}

// Anthropic looks for a cached prefix at a breakpoint and the 19 blocks
// before it, 20 in all; a prompt shorter than the minimum is never cached.
func TestCacheLooksBackTwentyBlocksAndSkipsShortPrompts(t *testing.T) {
	m := letters(t)
	clock := time.Unix(1_800_000_000, 0)
	// turn puts the breakpoint distance blocks after the end of the cached
	// prefix.
	turn := func(distance int) chat.Request {
		blocks := []chat.Block{text(strings.Repeat("b", 100), "")}
		for range distance - 2 {
			blocks = append(blocks, text("x", ""))
		}
		blocks = append(blocks, text("y", "5m"))
		// The cached prefix ends at the user message, which carries no
		// breakpoint now: only the one at the end can find it.
		return conversation("", user(text(strings.Repeat("a", 100), "")), assistant(blocks...))
	}
	for _, tc := range []struct {
		distance int
		read     bool
	}{{19, true}, {20, false}} {
		c := cacheAt(&clock)
		price(t, c, m, conversation("", user(text(strings.Repeat("a", 100), "5m"))), anthropic, true)
		got := price(t, c, m, turn(tc.distance), anthropic, false)
		if (got.CacheRead == 2100) != tc.read {
			t.Fatalf("breakpoint %d blocks after the cached prefix: %+v, read=%v wanted", tc.distance, got, tc.read)
		}
	}
	short := chat.Request{System: strings.Repeat("s", 1000), SystemCache: "5m"}
	c := cacheAt(&clock)
	price(t, c, m, short, anthropic, true)
	if got := price(t, c, m, short, anthropic, false); got != (Bill{Input: 1000}) {
		t.Fatalf("a 1000-token prompt = %+v, want input only", got)
	}
}

// Without breakpoints OpenAI caches every prefix: the next request reads
// the longest one, in steps of 128 tokens, and writing costs nothing.
func TestCacheBillsAutomaticPrefixesLikeOpenAI(t *testing.T) {
	m := letters(t)
	clock := time.Unix(1_800_000_000, 0)
	c := cacheAt(&clock)
	auto := Rules{Automatic: true, MinTokens: 1024}
	first := conversation("", user(text(strings.Repeat("b", 500), "")))
	if got := price(t, c, m, first, auto, true); got != (Bill{Input: 2500}) {
		t.Fatalf("first = %+v", got)
	}
	second := conversation("", user(text(strings.Repeat("b", 500), "")), assistant(text(strings.Repeat("c", 300), "")), user(text(strings.Repeat("d", 200), "")))
	if got := price(t, c, m, second, auto, true); got != (Bill{CacheRead: 2432, Input: 568}) {
		t.Fatalf("second = %+v, want 2432 read (19 × 128) and the rest input", got)
	}
}

// A Messages API request without any breakpoint bills as automatic prefix
// caching once the caller chooses it: every block from the minimum up is
// written (input only), and the next turn reads the shared prefix in steps
// of 128 tokens.
func TestCacheAutomaticPrefixesWithoutBreakpoints(t *testing.T) {
	m := letters(t)
	clock := time.Unix(1_800_000_000, 0)
	c := cacheAt(&clock)
	auto := Rules{Automatic: true, MinTokens: 1024}
	first := conversation("", user(text(strings.Repeat("b", 500), "")))
	if got := price(t, c, m, first, auto, true); got != (Bill{Input: 2500}) {
		t.Fatalf("first = %+v, want the whole prompt input", got)
	}
	second := conversation("", user(text(strings.Repeat("b", 500), "")), assistant(text(strings.Repeat("c", 300), "")), user(text(strings.Repeat("d", 200), "")))
	if got := price(t, c, m, second, auto, true); got != (Bill{CacheRead: 2432, Input: 568}) {
		t.Fatalf("second = %+v, want 2432 read and the rest input", got)
	}
}

// The Anthropic rules on the same unmarked prompt keep every token input:
// automatic caching is the caller's choice, not something the rules imply.
func TestCacheBreakpointRulesDoNotCacheUnmarkedPrompts(t *testing.T) {
	m := letters(t)
	clock := time.Unix(1_800_000_000, 0)
	c := cacheAt(&clock)
	first := conversation("", user(text(strings.Repeat("b", 500), "")))
	if got := price(t, c, m, first, anthropic, true); got != (Bill{Input: 2500}) {
		t.Fatalf("first = %+v", got)
	}
	if got := price(t, c, m, first, anthropic, true); got != (Bill{Input: 2500}) {
		t.Fatalf("repeat with no breakpoint = %+v, want input only", got)
	}
}

// The built-in calibration parses and counts what it was measured on about
// as Claude does: a sanity bound on the file shipped with the gateway.
func TestBuiltinCalibrationIsAPlausibleCount(t *testing.T) {
	var c Calibration
	if err := json.Unmarshal(builtinJSON, &c); err != nil {
		t.Fatal(err)
	}
	if c.Accuracy.Scored < 100 || math.Abs(c.Accuracy.TotalError) > 0.05 || c.Accuracy.MeanAbsError > 0.1 {
		t.Fatalf("built-in calibration accuracy = %+v", c.Accuracy)
	}
	// English prose runs about four characters a token, Chinese about one.
	english := strings.Repeat("The gateway forwards each request to an account in the pool. ", 20)
	chinese := strings.Repeat("网关把每个请求转发到账号池中的一个账号。", 20)
	if n := Builtin().Text(english); n < len(english)/6 || n > len(english)/3 {
		t.Fatalf("%d tokens for %d characters of English", n, len(english))
	}
	if n, runes := Builtin().Text(chinese), len([]rune(chinese)); n < runes*7/10 || n > runes*13/10 {
		t.Fatalf("%d tokens for %d characters of Chinese", n, runes)
	}
}
