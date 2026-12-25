package config

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	// Embedded zone data so user_timezone validates on hosts without a
	// system zoneinfo database (Windows without Go, minimal containers).
	_ "time/tzdata"

	"go.yaml.in/yaml/v3"

	"quick2api/internal/models"
	"quick2api/internal/netproxy"
	"quick2api/internal/tempfiles"
)

// AdminUsername is the fixed administrator login name for the embedded web console.
const AdminUsername = "root"

// localeRe accepts BCP 47 tags: a 2–8 letter language, then 1–8 character
// subtags ("zh-CN", "zh-Hans-CN", "en-US").
var localeRe = regexp.MustCompile(`^[A-Za-z]{2,8}(-[A-Za-z0-9]{1,8})*$`)

// Config holds runtime settings for quick2api, read from a YAML file. It
// carries what depends on the deployment (addresses, keys, the pool's size,
// what to log) and the few limits that trade prompt-cache writes against
// waiting, whose right value depends on how the clients use the pool
// (orphan_grace_sec, affinity_wait_sec, affinity_wait_min_tokens); how the
// gateway otherwise behaves is fixed, and the keys that used to tune it are
// retired (retired.go).
type Config struct {
	ListenAddrs []string `yaml:"listen_addrs"`
	// TLSCertFile and TLSKeyFile serve every listen address over HTTPS when
	// both are set. Setting only one is an error: a half-configured TLS
	// listener would quietly serve plain HTTP.
	TLSCertFile string `yaml:"tls_cert_file"`
	TLSKeyFile  string `yaml:"tls_key_file"`
	// TrustedProxies lists the IPs and CIDRs whose ClientIPHeader,
	// X-Forwarded-Proto and X-Forwarded-Host headers are believed. Loopback
	// only by default.
	TrustedProxies []string `yaml:"trusted_proxies"`
	// ClientIPHeader names the one forwarding header believed for the client
	// address when the peer is in TrustedProxies. Its hops are read from the
	// right, the ones in TrustedProxies skipped, and the first untrusted hop
	// is the client. No other header is consulted for the address.
	ClientIPHeader string `yaml:"client_ip_header"`
	// DataDir holds what the gateway writes: accounts, the generated API key,
	// key policies, session and usage state and request logs. Relative, it is
	// resolved against the config file's directory (the working directory
	// without one).
	DataDir string `yaml:"data_dir"`
	// APIKeys authorize /v1/*. When empty, the key in APIKeyFile is used,
	// generated on first start.
	APIKeys []string `yaml:"api_keys"`
	// AdminAPIKeys authorize scripted /admin/* calls; api_keys never do.
	AdminAPIKeys  []string `yaml:"admin_api_keys"`
	AdminPassword string   `yaml:"admin_password"`
	ProxyURL      string   `yaml:"proxy_url"`
	// UserLocale is the user_locale reported to Quick, a BCP 47 tag such as
	// "zh-CN": the reply language when no user-written message decides it.
	UserLocale string `yaml:"user_locale"`
	// UserTimezone is the user_timezone reported to Quick, an IANA zone such
	// as "Asia/Tokyo": the model's notion of the user's local date and time.
	UserTimezone string `yaml:"user_timezone"`
	// MaxConcurrentTurn caps the turns running against Quick at once.
	MaxConcurrentTurn int `yaml:"max_concurrent_turns"`
	// MaxAccountRotations caps how many different accounts one request may
	// try before it gives up and returns the last upstream error instead of
	// rotating further; 0 lifts the cap, trying every account in the pool as
	// before. See docs/internal/gateway-ban-hardening-plan.md task 1.
	MaxAccountRotations int `yaml:"max_account_rotations"`
	// SameErrorStopCount stops a request from rotating once this many
	// different accounts have reported the identical request-level error in
	// a row: that error is the request's own content, not any one account's
	// fault, so trying yet another account would not help. Failures another
	// account may resolve on its own — a connection failure, the account's
	// connection limit, an auth refresh, a stale or stalled stream, a tool
	// registration refusal — are excluded and keep their original
	// limited-retry/rotation handling. 0 disables the check.
	SameErrorStopCount int `yaml:"same_error_stop_count"`
	// AccountPriorityMode selects the soft scheduling policy of
	// docs/internal/gateway-ban-hardening-plan.md task 3: "off" keeps the
	// existing weighted draw, "observe" records what the policy would do
	// without changing the draw, and "soft" applies fresh-account reserve
	// and/or simple one-shot drain pools when those switches are on.
	// Normalized case-insensitively with surrounding whitespace trimmed.
	AccountPriorityMode string `yaml:"account_priority_mode"`
	// ReserveFreshEnabled keeps fresh accounts (imported here but not yet
	// used for a turn) out of new-conversation selection while existing
	// stock has enough capacity. Only soft mode changes selection; observe
	// records whether it would block or open them.
	ReserveFreshEnabled bool `yaml:"reserve_fresh_enabled"`
	// FreshReserveMinRunwaySec opens fresh accounts when the monthly runway
	// of the stock candidates (non-fresh and non-drain, using capacity.go's
	// exhausted/trial rules and the observed burn rate) is below this many
	// seconds; 0 disables this trigger. A missing, stale or unknown runway
	// reading falls back to allowing fresh accounts (the conservative choice).
	FreshReserveMinRunwaySec int `yaml:"fresh_reserve_min_runway_sec"`
	// FreshReserveMinFreeConnections opens fresh accounts when the existing
	// stock candidates have fewer free Quick connections than this; 0
	// disables this trigger. An unavailable connection-load reading falls
	// back to allowing fresh accounts.
	FreshReserveMinFreeConnections int `yaml:"fresh_reserve_min_free_connections"`
	// DrainSimpleEnabled lets conservatively classified simple one-shot
	// requests use low-balance proven accounts (drain pool) first, while
	// ordinary requests avoid those accounts as new-conversation choices.
	DrainSimpleEnabled bool `yaml:"drain_simple_enabled"`
	// DrainMaxMonthlyLeft is the monthly quota left (production quota units)
	// at or below which a proven account counts as low-balance/drain
	// eligible; 0 effectively disables the drain pool since only exhausted
	// accounts qualify.
	DrainMaxMonthlyLeft int `yaml:"drain_max_monthly_left"`
	// DrainMinRemainingUnits is the safety margin both monthly and session
	// quota left must meet for an account to enter the drain pool; 0 leaves
	// no extra margin (still requires a fresh reading and a non-exhausted
	// account).
	DrainMinRemainingUnits int `yaml:"drain_min_remaining_units"`
	// DrainMaxInputTokens is the largest estimated input (existing byte and
	// image estimate) a request may have to be classified simple one-shot;
	// 0 disables simple classification.
	DrainMaxInputTokens int `yaml:"drain_max_input_tokens"`
	// DrainMaxOutputTokens is the largest client-supplied output limit a
	// request may have to be classified simple one-shot (a request with no
	// limit is never simple); 0 disables simple classification.
	DrainMaxOutputTokens int `yaml:"drain_max_output_tokens"`
	// PriorityHysteresisSec keeps fresh accounts open for this many seconds
	// after a capacity/connection trigger opened them, so a single recovered
	// pick does not immediately close and reopen them again; 0 disables the
	// hysteresis hold.
	PriorityHysteresisSec int `yaml:"priority_hysteresis_sec"`
	// OrphanGraceSec is how long a session waiting for tool results is kept
	// after another request of the same customer shows its conversation went
	// on without them, in seconds. Parallel sub-agents sharing a history look
	// like that to each other, and retiring a session re-imports its history
	// into a new cloud session (a prompt-cache write of the whole history).
	// 0 retires such a session at once.
	OrphanGraceSec int `yaml:"orphan_grace_sec"`
	// AffinityWaitSec is how long, in seconds, a request whose conversation
	// has a dormant session on an account with no free connection waits for
	// one before moving to another account, which imports the whole history
	// (a prompt-cache write of all of it). It waits only when the history has
	// at least AffinityWaitMinTokens estimated tokens. 0 never waits.
	AffinityWaitSec       int `yaml:"affinity_wait_sec"`
	AffinityWaitMinTokens int `yaml:"affinity_wait_min_tokens"`
	// BillingMode is how a request is billed to its API key and reported to
	// the client: BillingUpstream with the usage Quick reports, BillingLocal
	// with the gateway's own count of what the client sent. A key's policy
	// may set its own.
	BillingMode string `yaml:"billing_mode"`
	// BillingNoCache stops the gateway's own count from splitting a prompt
	// into cache read, cache write and input: every token of the client's
	// request is counted as plain input, and no prompt cache is kept or
	// read for it. It changes only that count (a key billed locally and the
	// local figures recorded next to Quick's usage); what Quick reports is
	// untouched.
	BillingNoCache   bool `yaml:"billing_no_cache"`
	LogRetentionDays int  `yaml:"log_retention_days"`
	// RequestLogContent records conversation text next to the metadata log:
	// "off", "errors" (only failed requests) or "all".
	RequestLogContent string `yaml:"request_log_content"`
	// RequestHistoryDays is how many days of the request history behind the
	// console's Requests page are kept (internal/reqhistory); 0 means 14.
	RequestHistoryDays int `yaml:"request_history_days"`
	// AlertWebhookURL receives the owner's operational alerts; "" turns them
	// off. The message format follows the URL's host (alerts.FormatFor).
	AlertWebhookURL string `yaml:"alert_webhook_url"`
	// ImportBatchBucketSec groups accounts by their automatically recorded
	// import time (internal/auth RuntimeState.ImportedAt) into buckets this
	// many seconds wide, aligned to the Unix epoch, so alerts.go can tell
	// accounts imported together from unrelated ones without any visible
	// batch/source label. An account whose import time is unknown (recorded
	// before this field existed) never joins a batch. <= 0 takes the
	// default. See docs/internal/gateway-ban-hardening-plan.md task 2.
	ImportBatchBucketSec int `yaml:"import_batch_bucket_sec"`
	// BatchSuspendAlertCount is how many accounts of the same import batch
	// must newly turn auth_state=suspended within BatchSuspendAlertWindowSec
	// of each other before alerts.go raises one aggregated
	// account_auth_lost_batch alert for the batch, in addition to the
	// existing per-account account_auth_lost alert. 0 turns the aggregated
	// alert off.
	BatchSuspendAlertCount int `yaml:"batch_suspend_alert_count"`
	// BatchSuspendAlertWindowSec bounds how far apart, in seconds, newly
	// suspended accounts of the same batch may be for BatchSuspendAlertCount
	// to trigger, and throttles repeats of that alert for the same batch:
	// once raised, further suspensions in the batch update it again only
	// after this many seconds. <= 0 takes the default.
	BatchSuspendAlertWindowSec int `yaml:"batch_suspend_alert_window_sec"`
	// SeamlessUpdate runs the gateway as a master process plus a worker so an
	// update hands the listeners to the new version without refusing a request
	// (Linux and macOS; other systems ignore it). On by default.
	SeamlessUpdate bool `yaml:"seamless_update"`
	Debug          bool `yaml:"debug"`
	// ModelRoutes maps the model names a client may send onto the three
	// fixed tiers (internal/models.Catalog), which this cannot add to or
	// replace: each row names an exact pattern, the tier it resolves to, and
	// an optional pinned thinking effort. A row's pattern is also the name
	// it is advertised under on /v1/models. The console edits this through
	// its own endpoint, not the generic settings field editor, so it
	// carries no "yaml,omitempty" default-equality trick: Parse installs
	// models.DefaultRoutes() when this is unset, so an existing config.yaml
	// behaves exactly as before upgrading until an admin opens the editor
	// and changes something.
	ModelRoutes []models.Route `yaml:"model_routes"`

	// The files and directories the gateway keeps in DataDir, set by Parse.
	AccountsDir       string `yaml:"-"`
	APIKeyFile        string `yaml:"-"`
	APIKeyPolicyFile  string `yaml:"-"`
	RequestLogDir     string `yaml:"-"`
	RequestHistoryDir string `yaml:"-"`

	// Retired names the retired keys config.yaml still sets and the retired
	// environment variables still set, in that order: they have no effect.
	Retired []string `yaml:"-"`
}

// DefaultRequestHistoryDays is request_history_days when it is unset or 0.
const DefaultRequestHistoryDays = 14

// ContentRetentionDays is how long recorded conversation text is kept, or
// less when log_retention_days is shorter.
const ContentRetentionDays = 3

// The defaults of orphan_grace_sec, affinity_wait_sec and
// affinity_wait_min_tokens.
const (
	DefaultOrphanGraceSec        = 90
	DefaultAffinityWaitSec       = 5
	DefaultAffinityWaitMinTokens = 50000
)

// The defaults of max_account_rotations and same_error_stop_count.
const (
	DefaultMaxAccountRotations = 4
	DefaultSameErrorStopCount  = 3
)

// The defaults of import_batch_bucket_sec, batch_suspend_alert_count and
// batch_suspend_alert_window_sec (gateway-ban-hardening-plan.md task 2).
const (
	DefaultImportBatchBucketSec       = 300
	DefaultBatchSuspendAlertCount     = 3
	DefaultBatchSuspendAlertWindowSec = 7200
)

// The defaults of account_priority_mode and its switches
// (docs/internal/gateway-ban-hardening-plan.md task 3).
const (
	PriorityModeOff     = "off"
	PriorityModeObserve = "observe"
	PriorityModeSoft    = "soft"
	PriorityModeAuto    = "auto"

	DefaultAccountPriorityMode      = PriorityModeOff
	DefaultFreshReserveMinRunwaySec = 1800
	DefaultFreshReserveMinFreeConns = 1
	DefaultDrainMaxMonthlyLeft      = 150
	DefaultDrainMinRemainingUnits   = 10
	DefaultDrainMaxInputTokens      = 4096
	DefaultDrainMaxOutputTokens     = 1024
	DefaultPriorityHysteresisSec    = 60
)

// NormalizeAccountPriorityMode returns mode as the gateway stores it ("off",
// "observe", "soft" or "auto"), "" for an empty one, or an error naming the
// values it takes.
func NormalizeAccountPriorityMode(mode string) (string, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case "", PriorityModeOff, PriorityModeObserve, PriorityModeSoft, PriorityModeAuto:
		return mode, nil
	}
	return "", fmt.Errorf("account_priority_mode must be %q, %q, %q or %q, got %q", PriorityModeOff, PriorityModeObserve, PriorityModeSoft, PriorityModeAuto, mode)
}

// The billing modes of billing_mode and of a key's policy.
const (
	// BillingUpstream bills the usage Quick reports: its own prompt and
	// tools, and the cache writes of every import, account switch and
	// staged prompt, included.
	BillingUpstream = "upstream"
	// BillingLocal bills the client's request as the gateway counts it
	// (internal/tokens), split by the prompt cache the client's own API
	// would keep, and the output Quick reports.
	BillingLocal = "local"
)

// NormalizeBillingMode returns mode as the gateway stores it, "" for an
// empty one, or an error naming the values it takes.
func NormalizeBillingMode(mode string) (string, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case "", BillingUpstream, BillingLocal:
		return mode, nil
	}
	return "", fmt.Errorf("billing_mode must be %q or %q, got %q", BillingUpstream, BillingLocal, mode)
}

// Default returns safe loopback-only defaults.
func Default() Config {
	return Config{
		ListenAddrs:                    []string{"127.0.0.1:18082"},
		DataDir:                        "data",
		UserLocale:                     "en-US",
		UserTimezone:                   "UTC",
		MaxConcurrentTurn:              200,
		MaxAccountRotations:            DefaultMaxAccountRotations,
		SameErrorStopCount:             DefaultSameErrorStopCount,
		AccountPriorityMode:            DefaultAccountPriorityMode,
		FreshReserveMinRunwaySec:       DefaultFreshReserveMinRunwaySec,
		FreshReserveMinFreeConnections: DefaultFreshReserveMinFreeConns,
		DrainMaxMonthlyLeft:            DefaultDrainMaxMonthlyLeft,
		DrainMinRemainingUnits:         DefaultDrainMinRemainingUnits,
		DrainMaxInputTokens:            DefaultDrainMaxInputTokens,
		DrainMaxOutputTokens:           DefaultDrainMaxOutputTokens,
		PriorityHysteresisSec:          DefaultPriorityHysteresisSec,
		ImportBatchBucketSec:           DefaultImportBatchBucketSec,
		BatchSuspendAlertCount:         DefaultBatchSuspendAlertCount,
		BatchSuspendAlertWindowSec:     DefaultBatchSuspendAlertWindowSec,
		OrphanGraceSec:                 DefaultOrphanGraceSec,
		AffinityWaitSec:                DefaultAffinityWaitSec,
		AffinityWaitMinTokens:          DefaultAffinityWaitMinTokens,
		BillingMode:                    BillingUpstream,
		LogRetentionDays:               14,
		RequestHistoryDays:             DefaultRequestHistoryDays,
		RequestLogContent:              ContentOff,
		TrustedProxies:                 []string{"127.0.0.1/32", "::1/128"},
		ClientIPHeader:                 DefaultClientIPHeader,
		SeamlessUpdate:                 true,
		ModelRoutes:                    models.DefaultRoutes(),
	}
}

// Load reads an optional YAML config file and overlays environment variables.
// Unknown keys are rejected so a misspelled setting fails loudly.
func Load(path string) (Config, error) {
	var data []byte
	if path != "" {
		_, _ = tempfiles.Sweep(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp", tempfiles.StaleAge)
		var err error
		if data, err = os.ReadFile(path); err != nil {
			return Default(), fmt.Errorf("read config %s: %w", path, err)
		}
	}
	return Parse(data, path)
}

// Parse is Load on bytes already read; name labels decode errors. The console
// validates an edit with it before writing the file.
func Parse(data []byte, name string) (Config, error) {
	// The inline map takes every key Config does not have: a retired one is
	// noted, any other is an error.
	file := struct {
		Config `yaml:",inline"`
		Other  map[string]yaml.Node `yaml:",inline"`
	}{Config: Default()}
	if len(data) > 0 {
		if err := yaml.NewDecoder(bytes.NewReader(data)).Decode(&file); err != nil && !errors.Is(err, io.EOF) {
			return file.Config, fmt.Errorf("parse config %s: %w", name, err)
		}
	}
	cfg := file.Config
	uses, err := retiredUses(file.Other)
	if err != nil {
		return cfg, fmt.Errorf("parse config %s: %w", name, err)
	}
	for _, o := range envOverrides {
		if v := strings.TrimSpace(os.Getenv(o.env)); v != "" {
			o.apply(&cfg, v)
		}
	}
	uses = append(uses, retiredEnvUses()...)
	if err := netproxy.Validate(cfg.ProxyURL); err != nil {
		return cfg, fmt.Errorf("proxy_url: %w", err)
	}
	if len(cfg.ListenAddrs) == 0 {
		cfg.ListenAddrs = []string{"127.0.0.1:18082"}
	}
	cfg.UserLocale = strings.TrimSpace(cfg.UserLocale)
	if cfg.UserLocale == "" {
		cfg.UserLocale = "en-US"
	}
	if !localeRe.MatchString(cfg.UserLocale) {
		return cfg, fmt.Errorf("user_locale must be a BCP 47 language tag such as \"zh-CN\" or \"en-US\", got %q", cfg.UserLocale)
	}
	cfg.UserTimezone = strings.TrimSpace(cfg.UserTimezone)
	if cfg.UserTimezone == "" {
		cfg.UserTimezone = "UTC"
	}
	// "Local" names the host zone only inside this process; Quick needs an
	// IANA name.
	if _, err := time.LoadLocation(cfg.UserTimezone); err != nil || cfg.UserTimezone == "Local" {
		return cfg, fmt.Errorf("user_timezone must be an IANA time zone such as \"Asia/Shanghai\" or \"UTC\", got %q", cfg.UserTimezone)
	}
	if cfg.MaxConcurrentTurn <= 0 {
		cfg.MaxConcurrentTurn = 200
	}
	for key, value := range map[string]int{
		"orphan_grace_sec":                   cfg.OrphanGraceSec,
		"affinity_wait_sec":                  cfg.AffinityWaitSec,
		"affinity_wait_min_tokens":           cfg.AffinityWaitMinTokens,
		"max_account_rotations":              cfg.MaxAccountRotations,
		"same_error_stop_count":              cfg.SameErrorStopCount,
		"import_batch_bucket_sec":            cfg.ImportBatchBucketSec,
		"batch_suspend_alert_count":          cfg.BatchSuspendAlertCount,
		"batch_suspend_alert_window_sec":     cfg.BatchSuspendAlertWindowSec,
		"fresh_reserve_min_runway_sec":       cfg.FreshReserveMinRunwaySec,
		"fresh_reserve_min_free_connections": cfg.FreshReserveMinFreeConnections,
		"drain_max_monthly_left":             cfg.DrainMaxMonthlyLeft,
		"drain_min_remaining_units":          cfg.DrainMinRemainingUnits,
		"drain_max_input_tokens":             cfg.DrainMaxInputTokens,
		"drain_max_output_tokens":            cfg.DrainMaxOutputTokens,
		"priority_hysteresis_sec":            cfg.PriorityHysteresisSec,
	} {
		if value < 0 {
			return cfg, fmt.Errorf("%s must be 0 or more, got %d", key, value)
		}
	}
	if cfg.ImportBatchBucketSec == 0 {
		cfg.ImportBatchBucketSec = DefaultImportBatchBucketSec
	}
	if cfg.BatchSuspendAlertWindowSec == 0 {
		cfg.BatchSuspendAlertWindowSec = DefaultBatchSuspendAlertWindowSec
	}
	if cfg.AccountPriorityMode, err = NormalizeAccountPriorityMode(cfg.AccountPriorityMode); err != nil {
		return cfg, err
	}
	if cfg.AccountPriorityMode == "" {
		cfg.AccountPriorityMode = PriorityModeOff
	}
	if cfg.BillingMode, err = NormalizeBillingMode(cfg.BillingMode); err != nil {
		return cfg, err
	}
	if cfg.BillingMode == "" {
		cfg.BillingMode = BillingUpstream
	}
	if cfg.LogRetentionDays == 0 {
		cfg.LogRetentionDays = 14
	}
	if cfg.RequestHistoryDays < 0 {
		return cfg, fmt.Errorf("request_history_days must be 0 or more, got %d", cfg.RequestHistoryDays)
	}
	if cfg.RequestHistoryDays == 0 {
		cfg.RequestHistoryDays = DefaultRequestHistoryDays
	}
	cfg.RequestLogContent = strings.ToLower(strings.TrimSpace(cfg.RequestLogContent))
	switch cfg.RequestLogContent {
	case "":
		cfg.RequestLogContent = ContentOff
	case ContentOff, ContentErrors, ContentAll:
	default:
		return cfg, fmt.Errorf("request_log_content must be %q, %q or %q, got %q", ContentOff, ContentErrors, ContentAll, cfg.RequestLogContent)
	}
	proxies := make([]string, 0, len(cfg.TrustedProxies))
	for _, entry := range cfg.TrustedProxies {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if _, err := ParseProxyPrefix(entry); err != nil {
			return cfg, fmt.Errorf("trusted_proxies: %w", err)
		}
		proxies = append(proxies, entry)
	}
	cfg.TrustedProxies = proxies
	header, err := NormalizeClientIPHeader(cfg.ClientIPHeader)
	if err != nil {
		return cfg, err
	}
	cfg.ClientIPHeader = header
	cfg.AlertWebhookURL = strings.TrimSpace(cfg.AlertWebhookURL)
	cfg.TLSCertFile = strings.TrimSpace(cfg.TLSCertFile)
	cfg.TLSKeyFile = strings.TrimSpace(cfg.TLSKeyFile)
	if (cfg.TLSCertFile == "") != (cfg.TLSKeyFile == "") {
		return cfg, errors.New("tls_cert_file and tls_key_file must both be set")
	}
	if cfg.ModelRoutes == nil {
		cfg.ModelRoutes = models.DefaultRoutes()
	}
	if err := models.ValidateRoutes(cfg.ModelRoutes); err != nil {
		return cfg, fmt.Errorf("model_routes: %w", err)
	}
	cfg.resolvePaths(name)
	for _, use := range uses {
		if err := use.check(cfg); err != nil {
			return cfg, err
		}
		cfg.Retired = append(cfg.Retired, use.name)
	}
	return cfg, nil
}

// resolvePaths places DataDir next to the config file named configPath and
// the gateway's files in DataDir; TLS paths are resolved like DataDir.
func (c *Config) resolvePaths(configPath string) {
	base := "."
	if configPath != "" {
		base = filepath.Dir(configPath)
	}
	c.DataDir = strings.TrimSpace(c.DataDir)
	if c.DataDir == "" {
		c.DataDir = "data"
	}
	if !filepath.IsAbs(c.DataDir) {
		c.DataDir = filepath.Join(base, c.DataDir)
	}
	for _, path := range []*string{&c.TLSCertFile, &c.TLSKeyFile} {
		if *path != "" && !filepath.IsAbs(*path) {
			*path = filepath.Join(base, *path)
		}
	}
	c.AccountsDir = filepath.Join(c.DataDir, "accounts")
	c.APIKeyFile = filepath.Join(c.DataDir, "api_key.txt")
	c.APIKeyPolicyFile = filepath.Join(c.DataDir, "api_key_policies.json")
	c.RequestLogDir = filepath.Join(c.DataDir, "logs")
	c.RequestHistoryDir = filepath.Join(c.DataDir, "requests")
}

// LogRetention is how long idle conversation logs are kept; <= 0 keeps them.
func (c Config) LogRetention() time.Duration {
	return time.Duration(c.LogRetentionDays) * 24 * time.Hour
}

// locations caches loaded zones by name: time.LoadLocation parses the zone
// data on every call.
var locations sync.Map

// Location is the zone user_timezone names, in which the server writes the
// times it formats itself (file names, alert texts); UTC when it is unset.
func (c Config) Location() *time.Location {
	name := c.UserTimezone
	if name == "" || name == "UTC" {
		return time.UTC
	}
	if loc, ok := locations.Load(name); ok {
		return loc.(*time.Location)
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		// Validation refuses such a name; a hand-built Config may still hold one.
		return time.UTC
	}
	locations.Store(name, loc)
	return loc
}

// Request content logging modes.
const (
	ContentOff    = "off"
	ContentErrors = "errors"
	ContentAll    = "all"
)

// ContentLogMode is the effective content logging mode.
func (c Config) ContentLogMode() string {
	if c.RequestLogContent == "" {
		return ContentOff
	}
	return c.RequestLogContent
}

// ContentRetention is how long conversation text is kept; the metadata log
// takes it along when that goes first.
func (c Config) ContentRetention() time.Duration {
	return ContentRetentionDays * 24 * time.Hour
}

// SessionStatePath is the session state file in DataDir, named after the
// first listen address.
func (c Config) SessionStatePath() string {
	return c.statePath("session_state")
}

// UsageStatePath is the usage statistics file in DataDir, named after the
// first listen address.
func (c Config) UsageStatePath() string {
	return c.statePath("usage_state")
}

// statePath is prefix_<first listen address>.json in DataDir. The name
// predates the data directory lock and is kept so a restart finds the state
// an earlier version wrote.
func (c Config) statePath(prefix string) string {
	name := prefix
	if len(c.ListenAddrs) > 0 {
		name += "_" + strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '.' || r == '-' {
				return r
			}
			return '_'
		}, c.ListenAddrs[0])
	}
	return filepath.Join(c.DataDir, name+".json")
}

func splitCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// EnsureAdminPassword guarantees cfg.AdminPassword is non-empty, generating a
// cryptographically random strong password when neither env nor config supplied one.
func (c *Config) EnsureAdminPassword() (password string, generated bool) {
	c.AdminPassword = strings.TrimSpace(c.AdminPassword)
	if c.AdminPassword != "" {
		return c.AdminPassword, false
	}
	c.AdminPassword = GenerateStrongPassword(20)
	return c.AdminPassword, true
}

// GenerateStrongPassword creates a random strong password containing uppercase,
// lowercase, digits, and safe punctuation using crypto/rand.
func GenerateStrongPassword(length int) string {
	if length < 16 {
		length = 16
	}
	const (
		upper   = "ABCDEFGHJKLMNPQRSTUVWXYZ"
		lower   = "abcdefghijkmnopqrstuvwxyz"
		digits  = "23456789"
		symbols = "!@#%+=._-"
		all     = upper + lower + digits + symbols
	)
	pick := func(set string) byte {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(set))))
		if err != nil {
			panic(fmt.Errorf("crypto/rand failed: %w", err))
		}
		return set[n.Int64()]
	}
	buf := make([]byte, length)
	buf[0] = pick(upper)
	buf[1] = pick(lower)
	buf[2] = pick(digits)
	buf[3] = pick(symbols)
	for i := 4; i < length; i++ {
		buf[i] = pick(all)
	}
	for i := length - 1; i > 0; i-- {
		jBig, err := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		if err != nil {
			panic(fmt.Errorf("crypto/rand failed: %w", err))
		}
		j := int(jBig.Int64())
		buf[i], buf[j] = buf[j], buf[i]
	}
	return string(buf)
}
