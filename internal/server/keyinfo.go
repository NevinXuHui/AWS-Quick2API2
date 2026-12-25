package server

import (
	"net/http"
	"time"

	"quick2api/internal/apikeys"
)

// keyUsageWindow is one period's use, summed over the models that served it.
type keyUsageWindow struct {
	Requests   int   `json:"requests"`
	Input      int64 `json:"input"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
	Output     int64 `json:"output"`
	Tokens     int64 `json:"tokens"`
}

// handleKeyInfo answers GET /v1/key for the calling key only: the limits it
// was sold and what it has used. The key itself, its hash and every other key
// stay out of the answer.
func (s *Server) handleKeyInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	key := requestKey(r.Context())
	policy, usage := s.keys.Lookup(key)
	days := s.keys.UsageDays(key)

	// A zero limit means unlimited, which a customer reads as null rather
	// than as "0 left".
	var name, models, expires, allowedIPs any
	var dailyLimit, totalLimit, maxConcurrent, rpm any
	if policy != nil {
		if policy.Name != "" {
			name = policy.Name
		}
		if len(policy.Models) > 0 {
			models = policy.Models
		}
		if policy.ExpiresAt > 0 {
			expires = time.Unix(policy.ExpiresAt, 0).UTC().Format(time.RFC3339)
		}
		if policy.DailyRequests > 0 {
			dailyLimit = policy.DailyRequests
		}
		if policy.TotalTokens > 0 {
			totalLimit = policy.TotalTokens
		}
		if policy.MaxConcurrent > 0 {
			maxConcurrent = policy.MaxConcurrent
		}
		if policy.RPM > 0 {
			rpm = policy.RPM
		}
		if len(policy.AllowedIPs) > 0 {
			allowedIPs = policy.AllowedIPs
		}
	}

	now := time.Now().UTC()
	writeJSON(w, http.StatusOK, map[string]any{
		"name":       name,
		"models":     models,
		"expires_at": expires,
		"daily_requests": map[string]any{
			"limit":     dailyLimit,
			"used":      usage.DayRequests,
			"resets_at": s.keys.NextDay().Format(time.RFC3339),
		},
		"total_tokens": map[string]any{
			"limit": totalLimit,
			"used":  usage.Tokens,
		},
		"max_concurrent":   maxConcurrent,
		"rpm":              rpm,
		"allowed_ips":      allowedIPs,
		"billing_mode":     s.billingMode(key),
		"billing_no_cache": s.billingNoCache(key),
		"usage": map[string]any{
			"today": keyUsageFor(days, now.Format("2006-01-02")),
			"month": keyUsageFor(days, now.Format("2006-01")),
		},
	})
}

// keyUsageFor sums the days that start with prefix: one date for today, or a
// month for the month. A period with no recorded use is zero, not null.
func keyUsageFor(days []apikeys.DayUse, prefix string) keyUsageWindow {
	var window keyUsageWindow
	for _, day := range days {
		if len(day.Day) < len(prefix) || day.Day[:len(prefix)] != prefix {
			continue
		}
		for _, use := range day.Models {
			if use == nil {
				continue
			}
			window.Requests += use.Requests
			window.Input += use.Input
			window.CacheRead += use.CacheRead
			window.CacheWrite += use.CacheWrite
			window.Output += use.Output
		}
	}
	window.Tokens = window.Input + window.CacheRead + window.CacheWrite + window.Output
	return window
}
