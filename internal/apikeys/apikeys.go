// Package apikeys keeps per-key limits for the gateway's inference keys and
// the usage they are checked against: which models a key may call, when it
// expires, how many requests it may make a day and how many tokens in total.
//
// Keys themselves stay in config.yaml (api_keys); this store holds only their
// limits and usage, keyed by a hash of the key, so its file never contains a
// key. A key without a policy is unlimited.
package apikeys

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"quick2api/internal/config"
	"quick2api/internal/tempfiles"
)

// Account routing modes.
const (
	AccountRouteFixed    = "fixed"
	AccountRouteWeighted = "weighted"
)

// AccountRouting restricts a key to a set of accounts and optionally biases
// the weighted draw inside that set. By default the selected accounts are
// exclusive to the key and leave the global pool; Shared marks the selection
// as an allowlist only, so other keys and the global pool keep using them.
type AccountRouting struct {
	Mode     string         `json:"mode"`
	Accounts []string       `json:"accounts"`
	Weights  map[string]int `json:"weights,omitempty"`
	Shared   bool           `json:"shared,omitempty"`
}

// ModelAccountRouting pins a model name or wildcard pattern (path.Match
// syntax) to its own account pool. It uses the same routing fields as
// AccountRouting and overrides the key's default routing for matching
// requests.
type ModelAccountRouting struct {
	Model string `json:"model"`
	AccountRouting
}

// CleanModelAccountRouting validates model routing rules and returns a
// normalized copy. An empty input is treated as no model-specific routing.
func CleanModelAccountRouting(rules []ModelAccountRouting) ([]ModelAccountRouting, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(rules))
	out := make([]ModelAccountRouting, 0, len(rules))
	for i, rule := range rules {
		model := strings.TrimSpace(rule.Model)
		if model == "" {
			return nil, fmt.Errorf("model_account_routing[%d].model must not be empty", i)
		}
		if _, err := path.Match(strings.ToLower(model), ""); err != nil {
			return nil, fmt.Errorf("model_account_routing[%d].model %q is not a valid pattern", i, model)
		}
		key := strings.ToLower(model)
		if seen[key] {
			return nil, fmt.Errorf("model_account_routing lists model %q more than once", model)
		}
		seen[key] = true
		routing, err := CleanAccountRouting(&rule.AccountRouting)
		if err != nil {
			return nil, fmt.Errorf("model_account_routing %q: %w", model, err)
		}
		out = append(out, ModelAccountRouting{Model: model, AccountRouting: *routing})
	}
	return out, nil
}

// ModelRoutingFor returns the account routing of the first model rule that
// matches requested or canonical. Exact names take precedence over wildcard
// patterns; within each group rules keep policy order. A nil result means
// the key's default account routing (if any) applies.
func ModelRoutingFor(rules []ModelAccountRouting, requested, canonical string) *AccountRouting {
	if len(rules) == 0 {
		return nil
	}
	names := make([]string, 0, 2)
	for _, raw := range []string{requested, canonical} {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		dup := false
		for _, n := range names {
			if n == name {
				dup = true
				break
			}
		}
		if !dup {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	for i := range rules {
		pat := strings.ToLower(strings.TrimSpace(rules[i].Model))
		for _, name := range names {
			if pat == name {
				return &rules[i].AccountRouting
			}
		}
	}
	for i := range rules {
		pat := strings.ToLower(strings.TrimSpace(rules[i].Model))
		for _, name := range names {
			if ok, err := path.Match(pat, name); err == nil && ok {
				return &rules[i].AccountRouting
			}
		}
	}
	return nil
}

// CleanAccountRouting validates r and returns a normalized copy, or nil for
// nil. Account IDs are trimmed and deduplicated checks are done on the clean
// values.
func CleanAccountRouting(r *AccountRouting) (*AccountRouting, error) {
	if r == nil {
		return nil, nil
	}
	mode := strings.ToLower(strings.TrimSpace(r.Mode))
	if mode != AccountRouteFixed && mode != AccountRouteWeighted {
		return nil, errors.New("account_routing.mode must be fixed or weighted")
	}
	seen := make(map[string]bool, len(r.Accounts))
	accounts := make([]string, 0, len(r.Accounts))
	for _, raw := range r.Accounts {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, errors.New("account_routing.accounts entries must not be empty")
		}
		if seen[id] {
			return nil, fmt.Errorf("account_routing.accounts lists %q more than once", id)
		}
		seen[id] = true
		accounts = append(accounts, id)
	}
	if mode == AccountRouteFixed && len(accounts) == 0 {
		return nil, errors.New("fixed account routing needs at least one account")
	}
	if mode == AccountRouteWeighted && len(accounts) == 0 {
		return nil, errors.New("weighted account routing needs at least one account")
	}
	weights := make(map[string]int, len(r.Weights))
	for rawID, weight := range r.Weights {
		id := strings.TrimSpace(rawID)
		if weight <= 0 {
			return nil, fmt.Errorf("account_routing weight for %q must be positive", id)
		}
		if !seen[id] {
			return nil, fmt.Errorf("account_routing weight names %q, which is not in accounts", id)
		}
		if _, dup := weights[id]; dup {
			return nil, fmt.Errorf("account_routing weights list %q more than once", id)
		}
		weights[id] = weight
	}
	if mode == AccountRouteFixed && len(weights) > 0 {
		return nil, errors.New("fixed account routing does not take weights")
	}
	return &AccountRouting{
		Mode:     mode,
		Accounts: accounts,
		Weights:  weights,
		Shared:   r.Shared,
	}, nil
}

// Policy limits one key. A zero field sets no limit.
type Policy struct {
	// Name labels the key for the operator.
	Name string `json:"name,omitempty"`
	// Models lists the model IDs the key may call; a pattern may use * and ?
	// (quick-opus-*). Empty allows every model.
	Models []string `json:"models,omitempty"`
	// ExpiresAt is when the key stops working, in unix seconds.
	ExpiresAt int64 `json:"expires_at,omitempty"`
	// DailyRequests caps requests per UTC day.
	DailyRequests int `json:"daily_requests,omitempty"`
	// TotalTokens caps the tokens the key may consume in all.
	TotalTokens int64 `json:"total_tokens,omitempty"`
	// MaxConcurrent caps the turns this key may have in flight at once.
	MaxConcurrent int `json:"max_concurrent,omitempty"`
	// RPM caps requests in a rolling 60 seconds.
	RPM int `json:"rpm,omitempty"`
	// AllowedIPs limits where the key may be used: IPs or CIDRs, each entry
	// checked against the trusted-proxy-aware client address. Empty allows
	// any address.
	AllowedIPs []string `json:"allowed_ips,omitempty"`
	// BillingMode bills the key's requests one way whatever the gateway's
	// billing_mode says: config.BillingUpstream or config.BillingLocal.
	// Empty follows the gateway's.
	BillingMode string `json:"billing_mode,omitempty"`
	// BillingNoCache sets whether the gateway's own count for this key's
	// requests splits the prompt into cache reads and writes: true counts
	// the whole prompt as plain input and keeps no prompt cache, false
	// keeps the cache. Nil follows the gateway's billing_no_cache.
	BillingNoCache *bool `json:"billing_no_cache,omitempty"`
	// AccountRouting restricts and biases which accounts this key may use.
	// Nil keeps the historical global pool.
	AccountRouting *AccountRouting `json:"account_routing,omitempty"`
	// ModelAccountRouting overrides AccountRouting for matching model names
	// or patterns. Models without a matching rule use AccountRouting.
	ModelAccountRouting []ModelAccountRouting `json:"model_account_routing,omitempty"`
}

// Usage is what a key has consumed.
type Usage struct {
	// Day is the UTC date DayRequests counts, as YYYY-MM-DD.
	Day         string `json:"day,omitempty"`
	DayRequests int    `json:"day_requests"`
	Requests    int64  `json:"requests"`
	Tokens      int64  `json:"tokens"`
	LastUsedAt  int64  `json:"last_used_at,omitempty"`
}

// Limit errors returned by Admit.
var (
	ErrExpired         = errors.New("this API key has expired")
	ErrDailyLimit      = errors.New("this API key has used its requests for today")
	ErrTokenQuota      = errors.New("this API key has used its token quota")
	ErrConcurrentLimit = errors.New("this API key has too many requests in flight")
	ErrRateLimit       = errors.New("this API key is sending requests too fast")
	errUnknownFile     = errors.New("unrecognized API key policy file")
)

// LimitError is a per-key limit that clears on its own; RetryAfter says when.
type LimitError struct {
	Err        error
	RetryAfter time.Duration
}

func (e *LimitError) Error() string { return e.Err.Error() }

func (e *LimitError) Unwrap() error { return e.Err }

// ModelUse is one day's requests and tokens for one served model.
type ModelUse struct {
	Requests   int   `json:"requests"`
	Input      int64 `json:"input"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
	Output     int64 `json:"output"`
}

// DayUse is one UTC day's use by served model, kept for the direct-sale
// reports. Days are plain dates so the file stays readable.
type DayUse struct {
	Day    string               `json:"day"`
	Models map[string]*ModelUse `json:"models"`
}

const (
	// maxUsageDays is the reporting window: today and the 30 days before it.
	maxUsageDays = 31
	// maxUsageModelsPerDay bounds a day's model names, so a client sending
	// made-up names cannot grow the file without limit.
	maxUsageModelsPerDay = 32
	otherUsageModel      = "(other)"
)

type entry struct {
	Policy *Policy `json:"policy,omitempty"`
	Usage  Usage   `json:"usage"`
	// Days keeps the per-model usage of the reporting window, oldest first.
	Days []DayUse `json:"days,omitempty"`
}

type fileFormat struct {
	Keys map[string]*entry `json:"keys"`
}

// runtime is what a key is doing right now: its turns in flight and the
// request times of the last rolling minute. Neither is saved: a restart starts
// the window and the slots empty, which is what a fresh process can serve.
type runtime struct {
	inflight int
	recent   []time.Time
}

// Store holds the limits and usage of every key. The zero value is not
// usable; use Open or NewMemory.
type Store struct {
	path string // "" keeps everything in memory
	// flushMu serializes saves, taken before mu: a save's snapshot and its
	// write happen together, so an older snapshot cannot reach the disk after
	// a newer one, and a save that finds nothing dirty returns only once the
	// save that took the snapshot has written it.
	flushMu sync.Mutex
	mu      sync.Mutex
	entries map[string]*entry
	runtime map[string]*runtime
	dirty   bool
	now     func() time.Time
}

// ID identifies a key in the store without revealing it.
func ID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:16])
}

// NewMemory returns a store that keeps nothing on disk.
func NewMemory() *Store {
	return &Store{entries: map[string]*entry{}, runtime: map[string]*runtime{}, now: time.Now}
}

// Open loads the store kept at file, which need not exist yet. A file that
// exists but cannot be read is an error: starting without it would lift
// every limit it sets.
func Open(file string) (*Store, error) {
	_, _ = tempfiles.Sweep(filepath.Dir(file), filepath.Base(file)+".*.tmp", tempfiles.StaleAge)
	s := NewMemory()
	s.path = file
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read API key policies %s: %w", file, err)
	}
	var doc fileFormat
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse API key policies %s: %w", file, err)
	}
	if doc.Keys == nil {
		return nil, fmt.Errorf("%w: %s has no \"keys\" object", errUnknownFile, file)
	}
	for id, e := range doc.Keys {
		if e != nil {
			s.entries[id] = e
		}
	}
	return s, nil
}

// Path is the file the store is kept in, "" for a memory store.
func (s *Store) Path() string { return s.path }

func today(t time.Time) string { return t.UTC().Format("2006-01-02") }

// NextDay is when the daily request count of a key starts over.
func (s *Store) NextDay() time.Time {
	now := s.now().UTC()
	return time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
}

// Admit checks key against its policy before a request it would count
// toward. With count, an admitted request is counted.
func (s *Store) Admit(key string, count bool) error {
	id := ID(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[id]
	now := s.now()
	if err := checkPolicy(e, now); err != nil {
		return err
	}
	if !count {
		return nil
	}
	if e == nil {
		e = &entry{}
		s.entries[id] = e
	}
	if day := today(now); e.Usage.Day != day {
		e.Usage.Day, e.Usage.DayRequests = day, 0
	}
	e.Usage.DayRequests++
	e.Usage.Requests++
	e.Usage.LastUsedAt = now.Unix()
	s.dirty = true
	return nil
}

// checkPolicy applies the limits a policy puts on a request, without counting
// it.
func checkPolicy(e *entry, now time.Time) error {
	if e == nil || e.Policy == nil {
		return nil
	}
	p := e.Policy
	if p.ExpiresAt > 0 && now.Unix() >= p.ExpiresAt {
		return ErrExpired
	}
	if p.TotalTokens > 0 && e.Usage.Tokens >= p.TotalTokens {
		return ErrTokenQuota
	}
	if p.DailyRequests > 0 && e.Usage.Day == today(now) && e.Usage.DayRequests >= p.DailyRequests {
		return ErrDailyLimit
	}
	return nil
}

// BeginTurn admits one counted request for key: it checks the policy, counts
// the request, records it in the rolling minute and takes a concurrency slot.
// release must run exactly once on every exit path, including a panic.
func (s *Store) BeginTurn(key string) (release func(), err error) {
	id := ID(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	e := s.entries[id]
	if err := checkPolicy(e, now); err != nil {
		return nil, err
	}
	rt := s.runtime[id]
	if rt == nil {
		rt = &runtime{}
		s.runtime[id] = rt
	}
	cutoff := now.Add(-time.Minute)
	recent := rt.recent[:0]
	for _, at := range rt.recent {
		if at.After(cutoff) {
			recent = append(recent, at)
		}
	}
	rt.recent = recent
	var p *Policy
	if e != nil {
		p = e.Policy
	}
	if p != nil && p.RPM > 0 && len(rt.recent) >= p.RPM {
		retry := time.Minute - now.Sub(rt.recent[0])
		if retry < time.Second {
			retry = time.Second
		}
		return nil, &LimitError{Err: ErrRateLimit, RetryAfter: retry}
	}
	if p != nil && p.MaxConcurrent > 0 && rt.inflight >= p.MaxConcurrent {
		return nil, &LimitError{Err: ErrConcurrentLimit, RetryAfter: time.Second}
	}
	if e == nil {
		e = &entry{}
		s.entries[id] = e
	}
	if day := today(now); e.Usage.Day != day {
		e.Usage.Day, e.Usage.DayRequests = day, 0
	}
	e.Usage.DayRequests++
	e.Usage.Requests++
	e.Usage.LastUsedAt = now.Unix()
	s.dirty = true
	rt.recent = append(rt.recent, now)
	rt.inflight++
	return func() {
		s.mu.Lock()
		if rt.inflight > 0 {
			rt.inflight--
		}
		s.mu.Unlock()
	}, nil
}

// AllowsModel reports whether key may call model.
func (s *Store) AllowsModel(key, model string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[ID(key)]
	if e == nil || e.Policy == nil || len(e.Policy.Models) == 0 {
		return true
	}
	return matchModel(e.Policy.Models, model)
}

func matchModel(patterns []string, model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	for _, p := range patterns {
		if ok, err := path.Match(strings.ToLower(p), model); err == nil && ok {
			return true
		}
	}
	return false
}

// RecordUsage adds one finished request's tokens to key's day and served
// model. It only touches memory; the store's usual flush saves it. model is
// the served model as a client names it.
func (s *Store) RecordUsage(key, day, model string, input, cacheRead, cacheWrite, output int64) {
	if key == "" || day == "" {
		return
	}
	if strings.TrimSpace(model) == "" {
		model = "unknown"
	}
	id := ID(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[id]
	if e == nil {
		e = &entry{}
		s.entries[id] = e
	}
	if when, err := time.Parse("2006-01-02", day); err == nil {
		cutoff := when.AddDate(0, 0, -(maxUsageDays - 1)).Format("2006-01-02")
		keep := e.Days[:0]
		for _, d := range e.Days {
			if d.Day >= cutoff {
				keep = append(keep, d)
			}
		}
		e.Days = keep
	}
	var dayUse *DayUse
	for i := range e.Days {
		if e.Days[i].Day == day {
			dayUse = &e.Days[i]
			break
		}
	}
	if dayUse == nil {
		e.Days = append(e.Days, DayUse{Day: day, Models: map[string]*ModelUse{}})
		sort.Slice(e.Days, func(i, j int) bool { return e.Days[i].Day < e.Days[j].Day })
		for i := range e.Days {
			if e.Days[i].Day == day {
				dayUse = &e.Days[i]
				break
			}
		}
	}
	if dayUse.Models == nil {
		dayUse.Models = map[string]*ModelUse{}
	}
	m := dayUse.Models[model]
	if m == nil && len(dayUse.Models) >= maxUsageModelsPerDay {
		model = otherUsageModel
		m = dayUse.Models[model]
	}
	if m == nil {
		m = &ModelUse{}
		dayUse.Models[model] = m
	}
	m.Requests++
	m.Input += input
	m.CacheRead += cacheRead
	m.CacheWrite += cacheWrite
	m.Output += output
	s.dirty = true
}

// UsageDays returns a key's daily per-model use for the reporting window,
// oldest day first.
func (s *Store) UsageDays(key string) []DayUse {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[ID(key)]
	if e == nil {
		return nil
	}
	out := make([]DayUse, len(e.Days))
	for i, d := range e.Days {
		models := make(map[string]*ModelUse, len(d.Models))
		for name, use := range d.Models {
			if use == nil {
				continue
			}
			copied := *use
			models[name] = &copied
		}
		out[i] = DayUse{Day: d.Day, Models: models}
	}
	return out
}

// AddTokens charges tokens a request of key consumed.
func (s *Store) AddTokens(key string, tokens int64) {
	if tokens <= 0 {
		return
	}
	id := ID(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[id]
	if e == nil {
		e = &entry{}
		s.entries[id] = e
	}
	e.Usage.Tokens += tokens
	s.dirty = true
}

// Lookup returns key's policy (nil when it has none) and usage.
func (s *Store) Lookup(key string) (*Policy, Usage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[ID(key)]
	if e == nil {
		return nil, Usage{}
	}
	usage := e.Usage
	if usage.Day != today(s.now()) {
		usage.DayRequests = 0
	}
	if e.Policy == nil {
		return nil, usage
	}
	p := *e.Policy
	p.Models = append([]string(nil), p.Models...)
	p.AllowedIPs = append([]string(nil), p.AllowedIPs...)
	if e.Policy.BillingNoCache != nil {
		v := *e.Policy.BillingNoCache
		p.BillingNoCache = &v
	}
	if e.Policy.AccountRouting != nil {
		r := *e.Policy.AccountRouting
		r.Accounts = append([]string(nil), e.Policy.AccountRouting.Accounts...)
		if len(e.Policy.AccountRouting.Weights) > 0 {
			r.Weights = make(map[string]int, len(e.Policy.AccountRouting.Weights))
			for id, w := range e.Policy.AccountRouting.Weights {
				r.Weights[id] = w
			}
		} else {
			r.Weights = nil
		}
		p.AccountRouting = &r
	}
	if len(e.Policy.ModelAccountRouting) > 0 {
		rules := make([]ModelAccountRouting, 0, len(e.Policy.ModelAccountRouting))
		for _, rule := range e.Policy.ModelAccountRouting {
			routing := rule.AccountRouting
			routing.Accounts = append([]string(nil), rule.AccountRouting.Accounts...)
			if len(rule.AccountRouting.Weights) > 0 {
				routing.Weights = make(map[string]int, len(rule.AccountRouting.Weights))
				for id, w := range rule.AccountRouting.Weights {
					routing.Weights[id] = w
				}
			} else {
				routing.Weights = nil
			}
			rules = append(rules, ModelAccountRouting{Model: rule.Model, AccountRouting: routing})
		}
		p.ModelAccountRouting = rules
	}
	return &p, usage
}

// Validate rejects a policy that could not work as written.
func (p Policy) Validate() error {
	if p.DailyRequests < 0 || p.TotalTokens < 0 || p.ExpiresAt < 0 || p.MaxConcurrent < 0 || p.RPM < 0 {
		return errors.New("limits must not be negative")
	}
	if _, err := config.NormalizeBillingMode(p.BillingMode); err != nil {
		return err
	}
	if _, err := CleanAccountRouting(p.AccountRouting); err != nil {
		return err
	}
	if _, err := CleanModelAccountRouting(p.ModelAccountRouting); err != nil {
		return err
	}
	for _, m := range p.Models {
		if strings.TrimSpace(m) == "" {
			return errors.New("model patterns must not be empty")
		}
		if _, err := path.Match(m, ""); err != nil {
			return fmt.Errorf("model pattern %q is invalid", m)
		}
	}
	for _, entry := range p.AllowedIPs {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return errors.New("allowed_ips entries must not be empty")
		}
		if strings.Contains(entry, "/") {
			if _, err := netip.ParsePrefix(entry); err != nil {
				return fmt.Errorf("allowed_ips entry %q is not an IP or CIDR", entry)
			}
			continue
		}
		if _, err := netip.ParseAddr(entry); err != nil {
			return fmt.Errorf("allowed_ips entry %q is not an IP or CIDR", entry)
		}
	}
	return nil
}

// SetPolicy sets key's policy, or removes it when p is nil; its usage is
// kept. The change is saved at once.
func (s *Store) SetPolicy(key string, p *Policy) error {
	if p != nil {
		if err := p.Validate(); err != nil {
			return err
		}
		clean := *p
		clean.Name = strings.TrimSpace(clean.Name)
		clean.Models = nil
		for _, m := range p.Models {
			clean.Models = append(clean.Models, strings.TrimSpace(m))
		}
		clean.AllowedIPs = nil
		for _, entry := range p.AllowedIPs {
			clean.AllowedIPs = append(clean.AllowedIPs, strings.TrimSpace(entry))
		}
		clean.BillingMode, _ = config.NormalizeBillingMode(p.BillingMode)
		if p.BillingNoCache != nil {
			v := *p.BillingNoCache
			clean.BillingNoCache = &v
		}
		clean.AccountRouting, _ = CleanAccountRouting(p.AccountRouting)
		clean.ModelAccountRouting, _ = CleanModelAccountRouting(p.ModelAccountRouting)
		p = &clean
	}
	id := ID(key)
	s.mu.Lock()
	e := s.entries[id]
	if e == nil {
		e = &entry{}
		s.entries[id] = e
	}
	prev := e.Policy
	e.Policy = p
	s.dirty = true
	s.mu.Unlock()
	if err := s.Flush(); err != nil {
		// Not saved, so not in effect: the caller is told it failed. Usage
		// stays dirty and is written by the next save.
		s.mu.Lock()
		if e.Policy == p {
			e.Policy = prev
		}
		s.mu.Unlock()
		return err
	}
	return nil
}

// ResetUsage clears what key has consumed. The change is saved at once.
func (s *Store) ResetUsage(key string) error {
	s.mu.Lock()
	if e := s.entries[ID(key)]; e != nil {
		e.Usage = Usage{}
		e.Days = nil
		s.dirty = true
	}
	s.mu.Unlock()
	return s.Flush()
}

// Flush writes the store to its file if it changed.
func (s *Store) Flush() error {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	s.mu.Lock()
	if s.path == "" || !s.dirty {
		s.mu.Unlock()
		return nil
	}
	data, err := json.MarshalIndent(fileFormat{Keys: s.entries}, "", "  ")
	s.dirty = false
	s.mu.Unlock()
	if err == nil {
		err = writeFile(s.path, append(data, '\n'))
	}
	if err != nil {
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
		return fmt.Errorf("save API key policies %s: %w", s.path, err)
	}
	return nil
}

// writeFile saves the store's file; a variable so tests can hold a write.
var writeFile = writeFileAtomic

func writeFileAtomic(file string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(file), filepath.Base(file)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), file)
}
