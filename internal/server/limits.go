package server

import (
	"time"

	"quick2api/internal/replycache"
)

// The gateway's fixed request limits and timings (docs/configuration.md「固定行为」).
const (
	// requestTimeout bounds a request's turns, and maxEffortTimeout those at
	// reasoning effort max, whose thinking can run past ten minutes (14 of
	// the 18 request timeouts on 2026-12-11 were max).
	requestTimeout   = 10 * time.Minute
	maxEffortTimeout = 30 * time.Minute
	// queueWait is how long a request waits for a free Quick connection when
	// every account is full before it fails with 429.
	queueWait = time.Minute
	// sseKeepAlive is how often a stream waiting on Quick sends an SSE
	// comment, so proxies and clients see the connection alive.
	sseKeepAlive = 15 * time.Second
	// maxBodyBytes bounds a request body, base64 images included.
	maxBodyBytes = 64 << 20
)

// queueWaitFor is queueWait, shortened by tests through connectionWait.
func (s *Server) queueWaitFor() time.Duration {
	if s.connectionWait > 0 {
		return s.connectionWait
	}
	return queueWait
}

// requestTimeoutFor is the timeout of a request at effort, as
// models.NormalizeReasoningEffort names it.
func (s *Server) requestTimeoutFor(effort string) time.Duration {
	if effort == "max" {
		return max(s.requestTimeout, maxEffortTimeout)
	}
	return s.requestTimeout
}

// replyCacheConfig answers a repeated short request (a greeting, a one-line
// probe) from memory for an hour after Quick last confirmed the reply,
// sending the request to Quick again once that is ten minutes old so an
// outage does not hide behind the cache.
var replyCacheConfig = replycache.Config{TTL: time.Hour, Probe: 10 * time.Minute, Variants: 3, Entries: 512}

// replyCacheMaxChars is the longest request text the reply cache keeps. It
// was 200, the length of a greeting or a one-line probe; requests past that
// were the second most common reason the cache passed a request over, and a
// repeated longer prompt (a shared brief, a fixed extraction task) deserves
// the same answer from memory. The key still holds the whole text, so a
// longer limit only widens what may be cached, never which request matches.
const replyCacheMaxChars = 500
