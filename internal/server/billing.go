package server

import (
	"quick2api/internal/config"
	"quick2api/internal/quick"
	"quick2api/internal/tokens"
)

// minCacheTokens is the shortest prompt prefix the virtual prompt cache
// keeps: the minimum Anthropic caches for its Sonnet and Opus models, and
// OpenAI for all of its own.
const minCacheTokens = 1024

// billingMode is how the requests of key are billed: the key's own billing
// mode, else the gateway's billing_mode. The console's playground has no key
// and follows the gateway's.
func (s *Server) billingMode(key string) string {
	if key != "" {
		if policy, _ := s.keys.Lookup(key); policy != nil && policy.BillingMode != "" {
			return policy.BillingMode
		}
	}
	return s.conf().BillingMode
}

// billingNoCache is whether the gateway's own count for key skips prompt
// caching: the key's own billing_no_cache, else the gateway's. The console's
// playground has no key and follows the gateway's.
func (s *Server) billingNoCache(key string) bool {
	if key != "" {
		if policy, _ := s.keys.Lookup(key); policy != nil && policy.BillingNoCache != nil {
			return *policy.BillingNoCache
		}
	}
	return s.conf().BillingNoCache
}

// billing is the gateway's own count of one request (billing_mode local),
// made for every key: a key billed locally is told and charged it, and for
// one billed upstream it is recorded next to what Quick reported. Its prompt
// is the client's request, priced by the prompt cache the client's API would
// keep for the key: Anthropic's for /v1/messages, which caches the prefixes
// its cache_control breakpoints mark, OpenAI's for the other endpoints,
// which caches every prefix. Its output is what Quick reported, less the
// acknowledgements of a staged prompt's parts.
type billing struct {
	// local says the key is billed this count rather than what Quick
	// reported.
	local  bool
	bill   tokens.Bill
	commit func()
	// spent is what Quick reported on earlier attempts of this request that
	// failed before the current one. It is added to the upstream usage the
	// client is told and the key charged; a locally billed key's count still
	// prices only the client's one request.
	spent *quick.TurnUsage
}

// newBilling prices the request in the key's prompt cache, which changes
// only when the request is billed (charged).
func (s *Server) newBilling(key string, opts completionOptions) *billing {
	if s.billingNoCache(key) {
		// 不计算缓存：整段客户端请求都按普通输入计，不读也不写提示缓存。
		prompt := s.counter.Prompt(opts.request)
		return &billing{
			local:  s.billingMode(key) == config.BillingLocal,
			bill:   tokens.Bill{Input: prompt.Tokens()},
			commit: func() {},
		}
	}
	// OpenAI-compatible prompts cache every prefix. A Messages API request
	// bills like Anthropic's cache when it carries cache_control
	// breakpoints; one that carries none used to be all plain input, which
	// left every new conversation with no cache at all in the local count
	// (most clients send the first turn of a session without breakpoints).
	// Such a request is billed with automatic prefix caching instead, the
	// same way OpenAI is: prefixes of at least MinTokens are cached, a
	// repeat reads them, and nothing extra is charged for the write.
	automatic := opts.protocol != "anthropic" || opts.request.Breakpoints() == 0
	rules := tokens.Rules{MinTokens: minCacheTokens, Automatic: automatic}
	scope := key + "\x00" + opts.target.CanonicalID + "\x00" + opts.protocol
	bill, commit := s.promptCache.Price(scope, s.counter.Prompt(opts.request), rules)
	return &billing{local: s.billingMode(key) == config.BillingLocal, bill: bill, commit: commit}
}

// combineUsage adds two Quick usage reports of the same request: earlier
// from attempts that failed, later from the attempt that answered. Model
// metadata comes from the later report when it carries it.
func combineUsage(earlier, later *quick.TurnUsage) *quick.TurnUsage {
	switch {
	case earlier == nil && later == nil:
		return nil
	case earlier == nil:
		copied := *later
		return &copied
	case later == nil:
		copied := *earlier
		return &copied
	}
	out := *later
	out.InputTokens += earlier.InputTokens
	out.OutputTokens += earlier.OutputTokens
	out.CacheReadTokens += earlier.CacheReadTokens
	out.CacheWriteTokens += earlier.CacheWriteTokens
	out.TotalTokens += earlier.TotalTokens
	out.CostUSD += earlier.CostUSD
	out.StagedOutputTokens += earlier.StagedOutputTokens
	out.CacheWrite1hTokens += earlier.CacheWrite1hTokens
	if out.Model == "" {
		out.Model = earlier.Model
	}
	if out.ResolvedModelID == "" {
		out.ResolvedModelID = earlier.ResolvedModelID
	}
	if out.ServedModelID == "" {
		out.ServedModelID = earlier.ServedModelID
	}
	if out.ContextWindow == 0 {
		out.ContextWindow = earlier.ContextWindow
	}
	return &out
}

// addSpent records the upstream usage of an attempt that failed and will be
// retried, so the request's total includes what Quick already billed.
func (b *billing) addSpent(u *quick.TurnUsage) {
	if b == nil || u == nil {
		return
	}
	b.spent = combineUsage(b.spent, u)
}

// total is the request's upstream usage: what failed attempts reported plus
// this reply's report, nil when Quick reported nothing.
func (b *billing) total(u *quick.TurnUsage) *quick.TurnUsage {
	if b == nil {
		return u
	}
	return combineUsage(b.spent, u)
}

// usage is what the client is told and its key charged for a reply Quick
// reported u for: the gateway's count when the key is billed locally, and
// otherwise Quick's reports including those of earlier failed attempts. u is
// returned unchanged for a nil *billing (pumpTurn without a count).
func (b *billing) usage(u *quick.TurnUsage) *quick.TurnUsage {
	if b == nil {
		return u
	}
	if !b.local {
		return combineUsage(b.spent, u)
	}
	return b.count(u)
}

// count is the gateway's count of a reply Quick reported u for, nil when it
// reported nothing. The model fields stay Quick's.
func (b *billing) count(u *quick.TurnUsage) *quick.TurnUsage {
	if u == nil {
		return nil
	}
	out := quick.TurnUsage{
		InputTokens:        b.bill.Input,
		CacheReadTokens:    b.bill.CacheRead,
		CacheWriteTokens:   b.bill.CacheWrite + b.bill.CacheWrite1h,
		CacheWrite1hTokens: b.bill.CacheWrite1h,
		OutputTokens:       max(0, u.OutputTokens-u.StagedOutputTokens),
		Model:              u.Model,
		ResolvedModelID:    u.ResolvedModelID,
		ServedModelID:      u.ServedModelID,
		ContextWindow:      u.ContextWindow,
	}
	out.TotalTokens = out.InputTokens + out.CacheReadTokens + out.CacheWriteTokens + out.OutputTokens
	return &out
}

// charged records that the request was billed for a reply Quick reported u
// for: the prompt it sent is in the key's cache from now on, whichever way
// the key is billed.
func (b *billing) charged(u *quick.TurnUsage) {
	if u != nil {
		b.commit()
	}
}
