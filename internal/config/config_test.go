package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// clearRetiredEnv unsets the retired environment variables, which a
// developer's shell may still export.
func clearRetiredEnv(t *testing.T) {
	t.Helper()
	for env := range retiredEnv {
		t.Setenv(env, "")
	}
}

// orphan_grace_sec defaults to 90, 0 is a real setting (retire at once), and
// a negative one is refused at the start instead of read as something else.
func TestOrphanGraceSec(t *testing.T) {
	t.Setenv("QUICK2API_REQUEST_LOG_CONTENT", "")
	for body, want := range map[string]int{"": 90, "orphan_grace_sec: 0\n": 0, "orphan_grace_sec: 300\n": 300} {
		cfg, err := Parse([]byte(body), "test")
		if err != nil || cfg.OrphanGraceSec != want {
			t.Errorf("%q: orphan_grace_sec = %d, err %v, want %d", body, cfg.OrphanGraceSec, err, want)
		}
	}
	if _, err := Parse([]byte("orphan_grace_sec: -1\n"), "test"); err == nil || !strings.Contains(err.Error(), "orphan_grace_sec") {
		t.Errorf("a negative orphan_grace_sec must be refused, got %v", err)
	}
	if DefaultComment("orphan_grace_sec") == "" {
		t.Error("orphan_grace_sec has no console description")
	}
}

// affinity_wait_sec and affinity_wait_min_tokens default to 5 and 50000, 0 is
// a real setting (never wait; wait for any history), and a negative one is
// refused.
func TestAffinityWaitKeys(t *testing.T) {
	t.Setenv("QUICK2API_REQUEST_LOG_CONTENT", "")
	cfg, err := Parse(nil, "test")
	if err != nil || cfg.AffinityWaitSec != 5 || cfg.AffinityWaitMinTokens != 50000 {
		t.Fatalf("defaults: wait %d, min tokens %d, err %v", cfg.AffinityWaitSec, cfg.AffinityWaitMinTokens, err)
	}
	cfg, err = Parse([]byte("affinity_wait_sec: 0\naffinity_wait_min_tokens: 0\n"), "test")
	if err != nil || cfg.AffinityWaitSec != 0 || cfg.AffinityWaitMinTokens != 0 {
		t.Fatalf("zeros: wait %d, min tokens %d, err %v", cfg.AffinityWaitSec, cfg.AffinityWaitMinTokens, err)
	}
	for _, body := range []string{"affinity_wait_sec: -1\n", "affinity_wait_min_tokens: -1\n"} {
		if _, err := Parse([]byte(body), "test"); err == nil || !strings.Contains(err.Error(), "affinity_wait") {
			t.Errorf("%q must be refused, got %v", body, err)
		}
	}
	for _, key := range []string{"affinity_wait_sec", "affinity_wait_min_tokens"} {
		if DefaultComment(key) == "" {
			t.Errorf("%s has no console description", key)
		}
	}
}

// max_account_rotations and same_error_stop_count default to 4 and 3
// (docs/internal/gateway-ban-hardening-plan.md task 1), 0 is a real setting
// (no cap / check disabled), and a negative one is refused.
func TestMaxAccountRotationsAndSameErrorStopCountKeys(t *testing.T) {
	t.Setenv("QUICK2API_REQUEST_LOG_CONTENT", "")
	cfg, err := Parse(nil, "test")
	if err != nil || cfg.MaxAccountRotations != 4 || cfg.SameErrorStopCount != 3 {
		t.Fatalf("defaults: max_account_rotations %d, same_error_stop_count %d, err %v", cfg.MaxAccountRotations, cfg.SameErrorStopCount, err)
	}
	cfg, err = Parse([]byte("max_account_rotations: 0\nsame_error_stop_count: 0\n"), "test")
	if err != nil || cfg.MaxAccountRotations != 0 || cfg.SameErrorStopCount != 0 {
		t.Fatalf("zeros: max_account_rotations %d, same_error_stop_count %d, err %v", cfg.MaxAccountRotations, cfg.SameErrorStopCount, err)
	}
	cfg, err = Parse([]byte("max_account_rotations: 8\nsame_error_stop_count: 5\n"), "test")
	if err != nil || cfg.MaxAccountRotations != 8 || cfg.SameErrorStopCount != 5 {
		t.Fatalf("custom values: max_account_rotations %d, same_error_stop_count %d, err %v", cfg.MaxAccountRotations, cfg.SameErrorStopCount, err)
	}
	for _, body := range []string{"max_account_rotations: -1\n", "same_error_stop_count: -1\n"} {
		if _, err := Parse([]byte(body), "test"); err == nil || !strings.Contains(err.Error(), "must be 0 or more") {
			t.Errorf("%q must be refused, got %v", body, err)
		}
	}
	for _, key := range []string{"max_account_rotations", "same_error_stop_count"} {
		if DefaultComment(key) == "" {
			t.Errorf("%s has no console description", key)
		}
	}
}

// import_batch_bucket_sec and batch_suspend_alert_window_sec default to 300
// and 7200 and take that default back when set to 0 (a bucket or window of
// 0 means nothing); batch_suspend_alert_count defaults to 3 and 0 is a real
// setting (the aggregated alert off); a negative value of any of the three
// is refused.
func TestImportBatchAndBatchSuspendAlertKeys(t *testing.T) {
	t.Setenv("QUICK2API_REQUEST_LOG_CONTENT", "")
	cfg, err := Parse(nil, "test")
	if err != nil || cfg.ImportBatchBucketSec != 300 || cfg.BatchSuspendAlertCount != 3 || cfg.BatchSuspendAlertWindowSec != 7200 {
		t.Fatalf("defaults: bucket %d, count %d, window %d, err %v",
			cfg.ImportBatchBucketSec, cfg.BatchSuspendAlertCount, cfg.BatchSuspendAlertWindowSec, err)
	}
	cfg, err = Parse([]byte("import_batch_bucket_sec: 0\nbatch_suspend_alert_count: 0\nbatch_suspend_alert_window_sec: 0\n"), "test")
	if err != nil || cfg.ImportBatchBucketSec != 300 || cfg.BatchSuspendAlertCount != 0 || cfg.BatchSuspendAlertWindowSec != 7200 {
		t.Fatalf("zeros: bucket %d, count %d, window %d, err %v (bucket/window must take their default, count must stay 0)",
			cfg.ImportBatchBucketSec, cfg.BatchSuspendAlertCount, cfg.BatchSuspendAlertWindowSec, err)
	}
	cfg, err = Parse([]byte("import_batch_bucket_sec: 60\nbatch_suspend_alert_count: 5\nbatch_suspend_alert_window_sec: 1800\n"), "test")
	if err != nil || cfg.ImportBatchBucketSec != 60 || cfg.BatchSuspendAlertCount != 5 || cfg.BatchSuspendAlertWindowSec != 1800 {
		t.Fatalf("custom values: bucket %d, count %d, window %d, err %v",
			cfg.ImportBatchBucketSec, cfg.BatchSuspendAlertCount, cfg.BatchSuspendAlertWindowSec, err)
	}
	for _, body := range []string{
		"import_batch_bucket_sec: -1\n",
		"batch_suspend_alert_count: -1\n",
		"batch_suspend_alert_window_sec: -1\n",
	} {
		if _, err := Parse([]byte(body), "test"); err == nil || !strings.Contains(err.Error(), "must be 0 or more") {
			t.Errorf("%q must be refused, got %v", body, err)
		}
	}
	for _, key := range []string{"import_batch_bucket_sec", "batch_suspend_alert_count", "batch_suspend_alert_window_sec"} {
		if DefaultComment(key) == "" {
			t.Errorf("%s has no console description", key)
		}
	}
}

// seamless_update is on unless the file or QUICK2API_SEAMLESS_UPDATE turns it
// off, the variable overrides the file both ways, and the console describes it.
func TestSeamlessUpdateKey(t *testing.T) {
	t.Setenv("QUICK2API_REQUEST_LOG_CONTENT", "")
	t.Setenv("QUICK2API_SEAMLESS_UPDATE", "")
	if cfg, err := Parse(nil, "test"); err != nil || !cfg.SeamlessUpdate {
		t.Fatalf("default: seamless_update %t, err %v", cfg.SeamlessUpdate, err)
	}
	if cfg, err := Parse([]byte("seamless_update: false\n"), "test"); err != nil || cfg.SeamlessUpdate {
		t.Fatalf("file: seamless_update %t, err %v", cfg.SeamlessUpdate, err)
	}
	t.Setenv("QUICK2API_SEAMLESS_UPDATE", "0")
	if cfg, err := Parse(nil, "test"); err != nil || cfg.SeamlessUpdate {
		t.Fatalf("env off: seamless_update %t, err %v", cfg.SeamlessUpdate, err)
	}
	t.Setenv("QUICK2API_SEAMLESS_UPDATE", "true")
	if cfg, err := Parse([]byte("seamless_update: false\n"), "test"); err != nil || !cfg.SeamlessUpdate {
		t.Fatalf("env on over the file: seamless_update %t, err %v", cfg.SeamlessUpdate, err)
	}
	// A value the variable does not accept leaves the file's setting.
	t.Setenv("QUICK2API_SEAMLESS_UPDATE", "maybe")
	if cfg, err := Parse([]byte("seamless_update: false\n"), "test"); err != nil || cfg.SeamlessUpdate {
		t.Fatalf("env unrecognised: seamless_update %t, err %v", cfg.SeamlessUpdate, err)
	}
	t.Setenv("QUICK2API_SEAMLESS_UPDATE", "1")
	if EnvLocked()["seamless_update"] != "QUICK2API_SEAMLESS_UPDATE" {
		t.Fatalf("env lock = %q", EnvLocked()["seamless_update"])
	}
	if DefaultComment("seamless_update") == "" {
		t.Error("seamless_update has no console description")
	}
}

func TestLoadYAMLWithComments(t *testing.T) {
	t.Setenv("QUICK2API_REQUEST_LOG_CONTENT", "")
	path := writeConfig(t, `# gateway settings
listen_addrs:
  - 127.0.0.1:18082   # loopback
  - 172.17.0.1:18082
api_keys: [sk-a, sk-b]
max_concurrent_turns: 32
request_log_content: off   # must stay the string "off", not a bool
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ListenAddrs) != 2 || cfg.ListenAddrs[1] != "172.17.0.1:18082" {
		t.Fatalf("listen_addrs = %v", cfg.ListenAddrs)
	}
	if len(cfg.APIKeys) != 2 || cfg.APIKeys[0] != "sk-a" {
		t.Fatalf("api_keys = %v", cfg.APIKeys)
	}
	if cfg.MaxConcurrentTurn != 32 {
		t.Fatalf("max_concurrent_turns = %d", cfg.MaxConcurrentTurn)
	}
	if cfg.RequestLogContent != ContentOff {
		t.Fatalf("request_log_content = %q", cfg.RequestLogContent)
	}
	// Unset keys keep their defaults; the data paths sit in data/ next to
	// the config file.
	if cfg.LogRetentionDays != 14 || cfg.AccountsDir != filepath.Join(filepath.Dir(path), "data", "accounts") {
		t.Fatalf("defaults lost: retention=%d accounts=%q", cfg.LogRetentionDays, cfg.AccountsDir)
	}
}

// The gateway's files sit in data_dir, and a relative data_dir is resolved
// against the config file's directory wherever the process started.
func TestDataPathsSitInDataDir(t *testing.T) {
	t.Setenv("QUICK2API_DATA_DIR", "")
	clearRetiredEnv(t)
	path := writeConfig(t, "data_dir: state\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(filepath.Dir(path), "state")
	for name, got := range map[string][2]string{
		"data_dir":        {cfg.DataDir, data},
		"accounts":        {cfg.AccountsDir, filepath.Join(data, "accounts")},
		"request log":     {cfg.RequestLogDir, filepath.Join(data, "logs")},
		"request history": {cfg.RequestHistoryDir, filepath.Join(data, "requests")},
		"key policies":    {cfg.APIKeyPolicyFile, filepath.Join(data, "api_key_policies.json")},
		"generated key":   {cfg.APIKeyFile, filepath.Join(data, "api_key.txt")},
		"session state":   {cfg.SessionStatePath(), filepath.Join(data, "session_state_127.0.0.1_18082.json")},
		"usage state":     {cfg.UsageStatePath(), filepath.Join(data, "usage_state_127.0.0.1_18082.json")},
	} {
		if got[0] != got[1] {
			t.Errorf("%s = %q, want %q", name, got[0], got[1])
		}
	}

	// Without a config file, data/ is in the working directory.
	elsewhere := t.TempDir()
	t.Setenv("QUICK2API_DATA_DIR", filepath.Join(elsewhere, "env-data"))
	bare, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(elsewhere, "env-data", "usage_state_127.0.0.1_18082.json"); bare.UsageStatePath() != want {
		t.Fatalf("usage state = %q, want %q", bare.UsageStatePath(), want)
	}
	t.Setenv("QUICK2API_DATA_DIR", "")
	if bare, err = Load(""); err != nil || bare.AccountsDir != filepath.Join("data", "accounts") {
		t.Fatalf("accounts without a config file = %q (%v), want data/accounts", bare.AccountsDir, err)
	}
}

// A file written for an older version still starts: the retired keys it
// sets have no effect and are listed, in file order, for the start-up log
// and the console.
func TestRetiredKeysAreListedAndIgnored(t *testing.T) {
	clearRetiredEnv(t)
	cfg, err := Load(writeConfig(t, `listen_addrs: [127.0.0.1:18082]
session_ttl_sec: 600
delete_session: false
accounts_dir: accounts
warm_spare_sec: 60
reply_cache_sec: 3600
cors_allowed_origins:
  - https://app.example.com
quick_system_prompt: "Follow the application instructions."
session_state_file: ""
isolation_sweep_sec: 1800
cloud_skills_auto_disable: true
max_concurrent_turns: 50
`))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"session_ttl_sec", "delete_session", "accounts_dir", "warm_spare_sec", "reply_cache_sec",
		"cors_allowed_origins", "quick_system_prompt", "session_state_file", "isolation_sweep_sec", "cloud_skills_auto_disable"}
	if !slices.Equal(cfg.Retired, want) {
		t.Fatalf("retired = %v, want %v", cfg.Retired, want)
	}
	if cfg.MaxConcurrentTurn != 50 {
		t.Fatalf("max_concurrent_turns = %d beside retired keys", cfg.MaxConcurrentTurn)
	}
	if note := RetiredNote("warm_spare_sec"); note == "" {
		t.Fatal("warm_spare_sec has no note")
	}
}

// A retired path setting is accepted only while it names the path the
// gateway now uses: ignoring another would leave the accounts, keys or
// state it named behind, so the start fails and says where they go.
func TestRetiredPathSettingsMustNameTheFixedPath(t *testing.T) {
	clearRetiredEnv(t)
	t.Setenv("QUICK2API_DATA_DIR", "")
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	write := func(body string) string {
		path := filepath.Join(dir, "config.yaml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, ok := range []string{
		"accounts_dir: accounts\n",
		"accounts_dir: \"\"\n",
		"accounts_dir: " + filepath.ToSlash(filepath.Join(data, "accounts")) + "\n",
		"api_key_file: api_key.txt\napi_key_policy_file: api_key_policies.json\nrequest_log_dir: logs\n",
		"session_state_file: session_state_127.0.0.1_18082.json\nusage_state_file: usage_state_127.0.0.1_18082.json\n",
	} {
		if _, err := Load(write(ok)); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for key, bad := range map[string]string{
		"accounts_dir":        "accounts_dir: /srv/quick/accounts\n",
		"api_key_file":        "api_key_file: ../key.txt\n",
		"api_key_policy_file": "api_key_policy_file: policies.json\n",
		"request_log_dir":     "request_log_dir: /var/log/quick2api\n",
		"session_state_file":  "session_state_file: sessions.json\n",
		"usage_state_file":    "usage_state_file: usage.json\n",
	} {
		if _, err := Load(write(bad)); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s: got %v, want an error naming the key", key, err)
		}
	}
	t.Setenv("QUICK2API_ACCOUNTS_DIR", filepath.Join(dir, "elsewhere"))
	if _, err := Load(write("debug: false\n")); err == nil || !strings.Contains(err.Error(), "QUICK2API_ACCOUNTS_DIR") {
		t.Fatalf("QUICK2API_ACCOUNTS_DIR elsewhere: got %v, want an error naming the variable", err)
	}
}

// isolation_sweep_sec: -1 and cloud_skills_auto_disable: false kept the
// gateway off an account its holder also uses. Both jobs now always run, so
// such a file must not start silently clearing that holder's files.
func TestRetiredSettingsThatSparedOwnAccountsFail(t *testing.T) {
	clearRetiredEnv(t)
	for key, body := range map[string]string{
		"isolation_sweep_sec":       "isolation_sweep_sec: -1\n",
		"cloud_skills_auto_disable": "cloud_skills_auto_disable: false\n",
	} {
		if _, err := Load(writeConfig(t, body)); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s: got %v, want an error naming the key", key, err)
		}
	}
	t.Setenv("QUICK2API_CLOUD_SKILLS_AUTO_DISABLE", "0")
	if _, err := Load(writeConfig(t, "debug: false\n")); err == nil || !strings.Contains(err.Error(), "QUICK2API_CLOUD_SKILLS_AUTO_DISABLE") {
		t.Fatalf("QUICK2API_CLOUD_SKILLS_AUTO_DISABLE=0: got %v", err)
	}
}

func TestRetiredEnvironmentVariablesAreListed(t *testing.T) {
	clearRetiredEnv(t)
	t.Setenv("QUICK2API_SELF_UPDATE", "false")
	t.Setenv("QUICK2API_CLAUDE_IDENTITY", "false")
	cfg, err := Load(writeConfig(t, "delete_session: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"delete_session", "QUICK2API_CLAUDE_IDENTITY", "QUICK2API_SELF_UPDATE"}; !slices.Equal(cfg.Retired, want) {
		t.Fatalf("retired = %v, want %v", cfg.Retired, want)
	}
	if RetiredNote("QUICK2API_SELF_UPDATE") != RetiredNote("self_update") || RetiredNote("debug") != "" {
		t.Fatal("notes of environment variables follow their keys; live keys have none")
	}
}

// Every retired name has a note, and none is still a key: a key both live
// and retired would be read and reported as ignored at once.
func TestRetiredKeysAreNotLiveKeys(t *testing.T) {
	for key, note := range retiredNotes {
		if note == "" {
			t.Errorf("%s has no note", key)
		}
		if _, live := LookupField(key); live {
			t.Errorf("%s is retired and still a key", key)
		}
	}
	for env, key := range retiredEnv {
		if _, ok := retiredNotes[key]; !ok {
			t.Errorf("%s maps to %s, which is not retired", env, key)
		}
	}
}

// billing_mode takes upstream or local in any case and defaults to
// upstream; any other value is refused rather than billed some other way.
func TestBillingMode(t *testing.T) {
	for raw, want := range map[string]string{"": BillingUpstream, "billing_mode: upstream\n": BillingUpstream, "billing_mode: Local\n": BillingLocal} {
		cfg, err := Parse([]byte(raw), "test")
		if err != nil || cfg.BillingMode != want {
			t.Fatalf("%q: billing_mode = %q, %v; want %q", raw, cfg.BillingMode, err, want)
		}
	}
	if _, err := Parse([]byte("billing_mode: free\n"), "test"); err == nil {
		t.Fatal("billing_mode: free was accepted")
	}
}

func TestLoadRejectsUnknownKey(t *testing.T) {
	path := writeConfig(t, "debug: true\nmax_bodymb: 32\n")
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "max_bodymb") || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("expected unknown-key error naming max_bodymb on line 2, got %v", err)
	}
}

func TestLoadUserLocale(t *testing.T) {
	cfg, err := Load(writeConfig(t, "user_locale: zh-CN\n"))
	if err != nil || cfg.UserLocale != "zh-CN" {
		t.Fatalf("user_locale = %q, err %v", cfg.UserLocale, err)
	}
	if cfg, err = Load(writeConfig(t, "# unset\n")); err != nil || cfg.UserLocale != "en-US" {
		t.Fatalf("default user_locale = %q, err %v", cfg.UserLocale, err)
	}
	if _, err = Load(writeConfig(t, "user_locale: \"zh CN\"\n")); err == nil || !strings.Contains(err.Error(), "user_locale") {
		t.Fatalf("expected an invalid user_locale to be rejected, got %v", err)
	}
}

func TestLoadUserTimezone(t *testing.T) {
	cfg, err := Load(writeConfig(t, "user_timezone: Asia/Tokyo\n"))
	if err != nil || cfg.UserTimezone != "Asia/Tokyo" {
		t.Fatalf("user_timezone = %q, err %v", cfg.UserTimezone, err)
	}
	if cfg, err = Load(writeConfig(t, "# unset\n")); err != nil || cfg.UserTimezone != "UTC" {
		t.Fatalf("default user_timezone = %q, err %v", cfg.UserTimezone, err)
	}
	for _, bad := range []string{"Asia/Tokio", "Local", "+09:00", "../etc/passwd"} {
		if _, err = Load(writeConfig(t, "user_timezone: \""+bad+"\"\n")); err == nil || !strings.Contains(err.Error(), "user_timezone") {
			t.Fatalf("expected user_timezone %q to be rejected, got %v", bad, err)
		}
	}
}

func TestLoadEmptyFileUsesDefaults(t *testing.T) {
	clearRetiredEnv(t)
	path := writeConfig(t, "# everything commented out\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxConcurrentTurn != 200 || len(cfg.ListenAddrs) != 1 || len(cfg.Retired) != 0 {
		t.Fatalf("expected defaults, got max_concurrent_turns=%d listen=%v retired=%v", cfg.MaxConcurrentTurn, cfg.ListenAddrs, cfg.Retired)
	}
}

func TestExampleConfigLoads(t *testing.T) {
	t.Setenv("QUICK2API_REQUEST_LOG_CONTENT", "")
	if _, err := Load(filepath.Join("..", "..", "config.example.yaml")); err != nil {
		t.Fatalf("config.example.yaml: %v", err)
	}
}

func TestAdminPasswordEnvAndStrongGeneration(t *testing.T) {
	cfgPath := writeConfig(t, "admin_password: from-file\n")

	t.Setenv("QUICK2API_ADMIN_PASSWORD", "")
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	p, gen := cfg.EnsureAdminPassword()
	if gen || p != "from-file" {
		t.Fatalf("expected from-file password without generation, got p=%q gen=%v", p, gen)
	}

	// Env var overrides config file.
	t.Setenv("QUICK2API_ADMIN_PASSWORD", "from-env-strong")
	cfg2, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	p2, gen2 := cfg2.EnsureAdminPassword()
	if gen2 || p2 != "from-env-strong" {
		t.Fatalf("expected env override, got p=%q gen=%v", p2, gen2)
	}

	// Empty in both file and env -> generates unique strong password.
	t.Setenv("QUICK2API_ADMIN_PASSWORD", "")
	cfg3 := Default()
	p3, gen3 := cfg3.EnsureAdminPassword()
	if !gen3 || len(p3) < 20 {
		t.Fatalf("expected generated >=20 char password, got len=%d gen=%v", len(p3), gen3)
	}
	hasUpper := strings.ContainsAny(p3, "ABCDEFGHJKLMNPQRSTUVWXYZ")
	hasLower := strings.ContainsAny(p3, "abcdefghijkmnopqrstuvwxyz")
	hasDigit := strings.ContainsAny(p3, "23456789")
	hasSym := strings.ContainsAny(p3, "!@#%+=._-")
	if !hasUpper || !hasLower || !hasDigit || !hasSym {
		t.Fatalf("generated password missing required character classes: %q", p3)
	}
	cfg4 := Default()
	p4, _ := cfg4.EnsureAdminPassword()
	if p4 == p3 {
		t.Fatal("two generated passwords collided")
	}
}

func TestClientIPHeaderNormalization(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"", DefaultClientIPHeader},
		{"   ", DefaultClientIPHeader},
		{"  X-Forwarded-For  ", "X-Forwarded-For"},
		{"x-real-ip", "X-Real-Ip"},
		{"CF-Connecting-IP", "Cf-Connecting-Ip"},
	} {
		got, err := NormalizeClientIPHeader(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("NormalizeClientIPHeader(%q) = %q, %v; want %q", tc.raw, got, err, tc.want)
		}
	}
	for _, bad := range []string{
		"X Forwarded For", "X-Forwarded-For, X-Real-IP", "X-Forwarded-For:",
		`"X-Forwarded-For"`, "X-Forwärts",
	} {
		if _, err := NormalizeClientIPHeader(bad); err == nil || !strings.Contains(err.Error(), "client_ip_header") {
			t.Errorf("NormalizeClientIPHeader(%q) = %v, want a client_ip_header error", bad, err)
		}
	}
}

// Parse applies that validation: a hand-edited file and a console save both
// refuse a bad client_ip_header, and the default is read from a file that
// omits it.
func TestClientIPHeaderInConfigFile(t *testing.T) {
	cfg, err := Load(writeConfig(t, "client_ip_header: x-real-ip\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ClientIPHeader != "X-Real-Ip" {
		t.Fatalf("client_ip_header = %q, want X-Real-Ip", cfg.ClientIPHeader)
	}
	plain, err := Load(writeConfig(t, "debug: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if plain.ClientIPHeader != DefaultClientIPHeader {
		t.Fatalf("client_ip_header = %q, want the default %q", plain.ClientIPHeader, DefaultClientIPHeader)
	}
	if _, err := Load(writeConfig(t, "client_ip_header: \"X Forwarded For\"\n")); err == nil || !strings.Contains(err.Error(), "client_ip_header") {
		t.Fatalf("Load accepted a bad client_ip_header: %v", err)
	}
}

// request_history_days defaults to 14, 0 and unset mean 14, a negative one is
// refused, QUICK2API_REQUEST_HISTORY_DAYS overrides the file (a value that is
// not a number leaves it), and the history sits in data_dir/requests.
func TestRequestHistoryDaysKey(t *testing.T) {
	t.Setenv("QUICK2API_REQUEST_LOG_CONTENT", "")
	t.Setenv("QUICK2API_REQUEST_HISTORY_DAYS", "")
	clearRetiredEnv(t)
	for body, want := range map[string]int{"": 14, "request_history_days: 0\n": 14, "request_history_days: 3\n": 3, "request_history_days: 90\n": 90} {
		cfg, err := Parse([]byte(body), "test")
		if err != nil || cfg.RequestHistoryDays != want {
			t.Errorf("%q: request_history_days = %d, err %v, want %d", body, cfg.RequestHistoryDays, err, want)
		}
	}
	if _, err := Parse([]byte("request_history_days: -1\n"), "test"); err == nil || !strings.Contains(err.Error(), "request_history_days") {
		t.Errorf("a negative request_history_days must be refused, got %v", err)
	}

	t.Setenv("QUICK2API_REQUEST_HISTORY_DAYS", "30")
	if cfg, err := Parse([]byte("request_history_days: 3\n"), "test"); err != nil || cfg.RequestHistoryDays != 30 {
		t.Fatalf("env over the file: %d, %v", cfg.RequestHistoryDays, err)
	}
	if EnvLocked()["request_history_days"] != "QUICK2API_REQUEST_HISTORY_DAYS" {
		t.Fatalf("env lock = %q", EnvLocked()["request_history_days"])
	}
	t.Setenv("QUICK2API_REQUEST_HISTORY_DAYS", "-2")
	if _, err := Parse(nil, "test"); err == nil || !strings.Contains(err.Error(), "request_history_days") {
		t.Errorf("a negative env value must be refused, got %v", err)
	}
	t.Setenv("QUICK2API_REQUEST_HISTORY_DAYS", "many")
	if cfg, err := Parse([]byte("request_history_days: 3\n"), "test"); err != nil || cfg.RequestHistoryDays != 3 {
		t.Fatalf("env that is no number: %d, %v", cfg.RequestHistoryDays, err)
	}
	if DefaultComment("request_history_days") == "" {
		t.Error("request_history_days has no console description")
	}
	if _, ok := retiredNotes["request_history_days"]; ok {
		t.Error("request_history_days must not also be a retired key")
	}

	t.Setenv("QUICK2API_REQUEST_HISTORY_DAYS", "")
	t.Setenv("QUICK2API_DATA_DIR", "")
	cfg, err := Parse([]byte("data_dir: state\n"), filepath.Join("conf", "config.yaml"))
	if err != nil || cfg.RequestHistoryDir != filepath.Join("conf", "state", "requests") {
		t.Fatalf("history dir = %q, %v", cfg.RequestHistoryDir, err)
	}
}

// account_priority_mode and its switches default off/conservative, normalize
// mode case and whitespace, accept 0 where the semantics are documented, and
// refuse negative thresholds or an unknown mode
// (docs/internal/gateway-ban-hardening-plan.md task 3).
func TestAccountPriorityKeys(t *testing.T) {
	t.Setenv("QUICK2API_REQUEST_LOG_CONTENT", "")
	cfg, err := Parse(nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AccountPriorityMode != PriorityModeOff || cfg.ReserveFreshEnabled || cfg.DrainSimpleEnabled ||
		cfg.FreshReserveMinRunwaySec != 1800 || cfg.FreshReserveMinFreeConnections != 1 ||
		cfg.DrainMaxMonthlyLeft != 150 || cfg.DrainMinRemainingUnits != 10 ||
		cfg.DrainMaxInputTokens != 4096 || cfg.DrainMaxOutputTokens != 1024 || cfg.PriorityHysteresisSec != 60 {
		t.Fatalf("defaults: %+v", cfg)
	}
	cfg, err = Parse([]byte("account_priority_mode: \"  AUTO  \"\n"), "test")
	if err != nil || cfg.AccountPriorityMode != PriorityModeAuto {
		t.Fatalf("auto mode: %+v, %v", cfg, err)
	}
	cfg, err = Parse([]byte("account_priority_mode: \"  SoFt  \"\nreserve_fresh_enabled: true\ndrain_simple_enabled: true\n"+
		"fresh_reserve_min_runway_sec: 0\nfresh_reserve_min_free_connections: 0\n"+
		"drain_max_monthly_left: 0\ndrain_min_remaining_units: 0\n"+
		"drain_max_input_tokens: 0\ndrain_max_output_tokens: 0\npriority_hysteresis_sec: 0\n"), "test")
	if err != nil || cfg.AccountPriorityMode != PriorityModeSoft || !cfg.ReserveFreshEnabled || !cfg.DrainSimpleEnabled ||
		cfg.FreshReserveMinRunwaySec != 0 || cfg.FreshReserveMinFreeConnections != 0 ||
		cfg.DrainMaxMonthlyLeft != 0 || cfg.DrainMinRemainingUnits != 0 ||
		cfg.DrainMaxInputTokens != 0 || cfg.DrainMaxOutputTokens != 0 || cfg.PriorityHysteresisSec != 0 {
		t.Fatalf("normalized/custom: %+v, %v", cfg, err)
	}
	for _, body := range []string{
		"account_priority_mode: sometimes\n",
		"fresh_reserve_min_runway_sec: -1\n",
		"fresh_reserve_min_free_connections: -1\n",
		"drain_max_monthly_left: -1\n",
		"drain_min_remaining_units: -1\n",
		"drain_max_input_tokens: -1\n",
		"drain_max_output_tokens: -1\n",
		"priority_hysteresis_sec: -1\n",
	} {
		if _, err := Parse([]byte(body), "test"); err == nil {
			t.Errorf("%q must be refused", body)
		}
	}
	for _, key := range []string{
		"account_priority_mode", "reserve_fresh_enabled", "fresh_reserve_min_runway_sec",
		"fresh_reserve_min_free_connections", "drain_simple_enabled", "drain_max_monthly_left",
		"drain_min_remaining_units", "drain_max_input_tokens", "drain_max_output_tokens", "priority_hysteresis_sec",
	} {
		if DefaultComment(key) == "" {
			t.Errorf("%s has no console description", key)
		}
	}
}

// billing_no_cache is off by default, can be turned on in the file, and the
// console describes it.
func TestBillingNoCacheKey(t *testing.T) {
	t.Setenv("QUICK2API_REQUEST_LOG_CONTENT", "")
	if cfg, err := Parse(nil, "test"); err != nil || cfg.BillingNoCache {
		t.Fatalf("default: billing_no_cache %t, err %v", cfg.BillingNoCache, err)
	}
	if cfg, err := Parse([]byte("billing_no_cache: true\n"), "test"); err != nil || !cfg.BillingNoCache {
		t.Fatalf("file: billing_no_cache %t, err %v", cfg.BillingNoCache, err)
	}
	if DefaultComment("billing_no_cache") == "" {
		t.Error("billing_no_cache has no console description")
	}
}
