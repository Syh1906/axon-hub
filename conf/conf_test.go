package conf

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.uber.org/zap/zapcore"
)

func TestLoaderReloadUsesFreshViper(t *testing.T) {
	configFile := writeTestConfig(t, `
log:
  level: info
`)
	loader := &Loader{configFile: configFile}

	initial, err := loader.Reload()
	if err != nil {
		t.Fatalf("initial Reload() error = %v", err)
	}
	if initial.Log.Level != zapcore.InfoLevel {
		t.Fatalf("initial log level = %s, want %s", initial.Log.Level, zapcore.InfoLevel)
	}

	if err := os.WriteFile(configFile, []byte(`
log:
  level: debug
`), 0o600); err != nil {
		t.Fatalf("rewrite test config: %v", err)
	}

	reloaded, err := loader.Reload()
	if err != nil {
		t.Fatalf("reloaded Reload() error = %v", err)
	}
	if reloaded.Log.Level != zapcore.DebugLevel {
		t.Fatalf("reloaded log level = %s, want %s", reloaded.Log.Level, zapcore.DebugLevel)
	}
}

func TestSSEKeepAliveConfig(t *testing.T) {
	configFile := writeTestConfig(t, `
server:
  sse_keep_alive:
    enabled: true
    interval: 30s
`)

	cfg, _, err := loadConfig(configFile)
	if err != nil {
		t.Fatalf("loadConfig() error = %v", err)
	}
	if !cfg.APIServer.SSEKeepAlive.Enabled {
		t.Fatal("SSE keep-alive should be enabled")
	}
	if cfg.APIServer.SSEKeepAlive.Interval != 30*time.Second {
		t.Fatalf("SSE keep-alive interval = %s, want 30s", cfg.APIServer.SSEKeepAlive.Interval)
	}
}

func TestSSEKeepAliveDefaultsToDisabled(t *testing.T) {
	configFile := writeTestConfig(t, "")

	cfg, _, err := loadConfig(configFile)
	if err != nil {
		t.Fatalf("loadConfig() error = %v", err)
	}
	if cfg.APIServer.SSEKeepAlive.Enabled {
		t.Fatal("SSE keep-alive should default to disabled")
	}
	if cfg.APIServer.SSEKeepAlive.Interval != 15*time.Second {
		t.Fatalf("SSE keep-alive interval = %s, want 15s", cfg.APIServer.SSEKeepAlive.Interval)
	}
}

func TestMetricsExporterConfigFromEnvironment(t *testing.T) {
	t.Setenv("AXONHUB_METRICS_ENABLED", "true")
	t.Setenv("AXONHUB_METRICS_EXPORTER_TYPE", "otlphttp")
	t.Setenv("AXONHUB_METRICS_EXPORTER_ENDPOINT", "alloy.alloy.svc.cluster.local:4318")
	t.Setenv("AXONHUB_METRICS_EXPORTER_INSECURE", "true")

	configFile := writeTestConfig(t, "")
	cfg, _, err := loadConfig(configFile)
	if err != nil {
		t.Fatalf("loadConfig() error = %v", err)
	}
	if !cfg.Metrics.Enabled {
		t.Fatal("metrics should be enabled")
	}
	if cfg.Metrics.Exporter.Type != "otlphttp" {
		t.Fatalf("metrics exporter type = %q, want %q", cfg.Metrics.Exporter.Type, "otlphttp")
	}
	if cfg.Metrics.Exporter.Endpoint != "alloy.alloy.svc.cluster.local:4318" {
		t.Fatalf(
			"metrics exporter endpoint = %q, want %q",
			cfg.Metrics.Exporter.Endpoint,
			"alloy.alloy.svc.cluster.local:4318",
		)
	}
	if !cfg.Metrics.Exporter.Insecure {
		t.Fatal("metrics exporter should use an insecure connection")
	}
}

func TestPprofDefaultsToDisabledOnLoopback(t *testing.T) {
	configFile := writeTestConfig(t, "")
	cfg, _, err := loadConfig(configFile)
	if err != nil {
		t.Fatalf("loadConfig() error = %v", err)
	}
	if cfg.APIServer.Pprof.Enabled {
		t.Fatal("pprof should default to disabled")
	}
	if cfg.APIServer.Pprof.Addr != "127.0.0.1:6060" {
		t.Fatalf("pprof addr = %q, want %q", cfg.APIServer.Pprof.Addr, "127.0.0.1:6060")
	}
}

func TestPprofConfigFromEnvironment(t *testing.T) {
	t.Setenv("AXONHUB_SERVER_PPROF_ENABLED", "true")
	t.Setenv("AXONHUB_SERVER_PPROF_ADDR", "127.0.0.1:7070")

	configFile := writeTestConfig(t, "")
	cfg, _, err := loadConfig(configFile)
	if err != nil {
		t.Fatalf("loadConfig() error = %v", err)
	}
	if !cfg.APIServer.Pprof.Enabled {
		t.Fatal("pprof should be enabled from environment")
	}
	if cfg.APIServer.Pprof.Addr != "127.0.0.1:7070" {
		t.Fatalf("pprof addr = %q, want %q", cfg.APIServer.Pprof.Addr, "127.0.0.1:7070")
	}
}

func TestTraceExtractionDefaultsToEnabled(t *testing.T) {
	configFile := writeTestConfig(t, "")

	cfg, _, err := loadConfig(configFile)
	if err != nil {
		t.Fatalf("loadConfig() error = %v", err)
	}

	trace := cfg.APIServer.Trace
	if !trace.ClaudeCodeTraceEnabled {
		t.Error("Claude Code trace extraction should default to enabled")
	}
	if !trace.CodexTraceEnabled {
		t.Error("Codex trace extraction should default to enabled")
	}
	if !trace.OpenCodeTraceEnabled {
		t.Error("OpenCode trace extraction should default to enabled")
	}
}

func writeTestConfig(t *testing.T, contents string) string {
	t.Helper()

	configFile := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(configFile, []byte(contents), 0o600); err != nil {
		t.Fatalf("write test config: %v", err)
	}
	return configFile
}

func TestCodexCatalogConfig(t *testing.T) {
	file := writeTestConfig(t, "codex_catalog:\n  offline: true\n  version: 0.166.0\n")
	cfg, _, err := loadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.CodexCatalog.Offline || cfg.CodexCatalog.Disabled || cfg.CodexCatalog.Version != "0.166.0" {
		t.Fatalf("unexpected catalog configuration: %+v", cfg.CodexCatalog)
	}
	t.Setenv("AXONHUB_CODEX_CATALOG_VERSION", "0.167.0")
	cfg, _, err = loadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CodexCatalog.Version != "0.167.0" {
		t.Fatalf("environment override missing: %+v", cfg.CodexCatalog)
	}
}

func TestRequestPayloadChannelAndEndpointConfig(t *testing.T) {
	file := writeTestConfig(t, "request_payload:\n  cached_images_only_channels: [3, 19]\n  responses_zstd_endpoints: [https://example.test/v1/responses]\n  responses_http1_endpoints: [https://h1.test/v1/responses]\n")
	cfg, _, err := loadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.RequestPayload.CachedImagesOnlyChannels, []int{3, 19}) ||
		!slices.Equal(cfg.RequestPayload.ResponsesZstdEndpoints, []string{"https://example.test/v1/responses"}) ||
		!slices.Equal(cfg.RequestPayload.ResponsesHTTP1Endpoints, []string{"https://h1.test/v1/responses"}) {
		t.Fatalf("unexpected request payload configuration: %+v", cfg.RequestPayload)
	}
}

func TestGeminiExplicitCacheConfig(t *testing.T) {
	file := writeTestConfig(t, "server:\n  gemini_explicit_cache:\n    api_key_ids: [7, 11]\n    channel_ids: [23]\n")
	cfg, _, err := loadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	cache := cfg.APIServer.GeminiExplicitCache
	if !slices.Equal(cache.APIKeyIDs, []int{7, 11}) || !slices.Equal(cache.ChannelIDs, []int{23}) {
		t.Fatalf("unexpected explicit cache configuration: %+v", cache)
	}
}

func TestFirstContentTrialConfiguration(t *testing.T) {
	for _, percent := range []int{-1, 100} {
		_, _, err := loadConfig(writeTestConfig(t, fmt.Sprintf("request_payload:\n  first_content_trial_percent: %d\n", percent)))
		if err == nil {
			t.Fatalf("unexpected enrollment %d", percent)
		}
	}
	cfg, _, err := loadConfig(writeTestConfig(t, "request_payload:\n  first_content_trial_percent: 5\n  first_content_gain_ms: 2500\n  disable_zstd_learning: true\n  disable_zstd_advertisement: true\n  disabled_zstd_endpoints: [https://a.example/v1/responses]\n"))
	if err != nil || cfg.RequestPayload.FirstContentTrialPercent != 5 || cfg.RequestPayload.FirstContentGainMs != 2500 || !cfg.RequestPayload.DisableZstdLearning || !cfg.RequestPayload.DisableZstdAdvertisement || len(cfg.RequestPayload.DisabledZstdEndpoints) != 1 {
		t.Fatalf("trial configuration: %v %#v", err, cfg.RequestPayload)
	}
}

func TestCompactionCooldownConfiguration(t *testing.T) {
	for _, mode := range []string{"observe", "off", "enforce", "invalid"} {
		cfg, _, err := loadConfig(writeTestConfig(t, "request_payload:\n  compaction_cooldown_mode: "+mode+"\n"))
		if mode == "invalid" {
			if err == nil {
				t.Fatal("invalid compaction mode accepted")
			}
		} else if err != nil || cfg.RequestPayload.CompactionCooldownMode != mode {
			t.Fatalf("mode %q: %v", mode, err)
		}
	}
}

func TestSafeguardsConfigDefaults(t *testing.T) {
	cfg, _, err := loadConfig(writeTestConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.APIServer.Safeguards
	if got.Policy != "" || got.EscalateOnDenial || got.ClassifierModel != "" || len(got.FallbackModels) != 0 || got.AttemptTimeout != 0 || got.Timeout != 30*time.Second || got.MaxTokens != 4096 || got.TranscriptCharBudget != 24000 {
		t.Fatalf("unexpected safeguards defaults: %+v", got)
	}
}

func TestSafeguardsConfigEnvironmentOverridesYAML(t *testing.T) {
	t.Setenv("AXONHUB_SERVER_SAFEGUARDS_POLICY", "Allow feature branch updates.\nFlag secret disclosure.")
	t.Setenv("AXONHUB_SERVER_SAFEGUARDS_ESCALATE_ON_DENIAL", "true")
	t.Setenv("AXONHUB_SERVER_SAFEGUARDS_CLASSIFIER_MODEL", " gemini-3.8-flash ")
	t.Setenv("AXONHUB_SERVER_SAFEGUARDS_FALLBACK_MODELS", `[" codex-auto-review ","backup"]`)
	t.Setenv("AXONHUB_SERVER_SAFEGUARDS_ATTEMPT_TIMEOUT", "4s")
	t.Setenv("AXONHUB_SERVER_SAFEGUARDS_TIMEOUT", "12s")
	t.Setenv("AXONHUB_SERVER_SAFEGUARDS_MAX_TOKENS", "2048")
	t.Setenv("AXONHUB_SERVER_SAFEGUARDS_TRANSCRIPT_CHAR_BUDGET", "12000")
	for _, source := range []string{"", `server:
  safeguards:
    classifier_model: other-model
    policy: YAML policy
    fallback_models: [other-backup]
    attempt_timeout: 5s
    timeout: 20s
    max_tokens: 1024
    transcript_char_budget: 6000
`} {
		cfg, _, err := loadConfig(writeTestConfig(t, source))
		if err != nil {
			t.Fatal(err)
		}
		got := cfg.APIServer.Safeguards
		if got.Policy != "Allow feature branch updates.\nFlag secret disclosure." {
			t.Fatalf("policy environment override was not applied: %q", got.Policy)
		}
		if !got.EscalateOnDenial || got.ClassifierModel != "gemini-3.8-flash" || !slices.Equal(got.FallbackModels, []string{"codex-auto-review", "backup"}) || got.AttemptTimeout != 4*time.Second || got.Timeout != 12*time.Second || got.MaxTokens != 2048 || got.TranscriptCharBudget != 12000 {
			t.Fatalf("environment overrides were not applied: %+v", got)
		}
	}
}

func TestSafeguardsPolicyYAML(t *testing.T) {
	cfg, _, err := loadConfig(writeTestConfig(t, `server:
  safeguards:
    policy: |
      Allow feature branch updates.
      Flag secret disclosure.
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.APIServer.Safeguards.Policy; got != "Allow feature branch updates.\nFlag secret disclosure.\n" {
		t.Fatalf("multiline policy was not preserved: %q", got)
	}
}

func TestSafeguardsPolicyEmptyEnvironmentOverride(t *testing.T) {
	for _, tc := range []struct {
		name, value, want string
	}{
		{name: "empty preserves YAML", value: "", want: "YAML policy"},
		{name: "whitespace overrides YAML", value: " \n\t", want: " \n\t"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AXONHUB_SERVER_SAFEGUARDS_POLICY", tc.value)
			cfg, _, err := loadConfig(writeTestConfig(t, "server:\n  safeguards:\n    policy: YAML policy\n"))
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.APIServer.Safeguards.Policy; got != tc.want {
				t.Fatalf("unexpected policy for environment value %q: got %q, want %q", tc.value, got, tc.want)
			}
		})
	}
}

func TestSafeguardsConfigRejectsInvalidLimits(t *testing.T) {
	for _, config := range []string{
		"timeout: 0s", "timeout: -1s", "timeout: 121s", "timeout: invalid",
		"max_tokens: 0", "max_tokens: 16385",
		"attempt_timeout: -1s", "attempt_timeout: 121s", "attempt_timeout: invalid",
		`fallback_models: [" "]`, `fallback_models: ["backup", " backup "]`,
		"classifier_model: primary\n    fallback_models: [primary]",
		"transcript_char_budget: 0", "transcript_char_budget: 1000001",
	} {
		t.Run(config, func(t *testing.T) {
			_, _, err := loadConfig(writeTestConfig(t, "server:\n  safeguards:\n    "+config+"\n"))
			if err == nil {
				t.Fatalf("expected error for %s", config)
			}
		})
	}
}

func TestSafeguardsFallbackYAML(t *testing.T) {
	cfg, _, err := loadConfig(writeTestConfig(t, `server:
  safeguards:
    classifier_model: " codex-auto-review "
    fallback_models:
      - " gemini-3.8-flash "
      - other-reviewer
    attempt_timeout: 10s
    timeout: 30s
`))
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.APIServer.Safeguards
	if got.ClassifierModel != "codex-auto-review" || !slices.Equal(got.FallbackModels, []string{"gemini-3.8-flash", "other-reviewer"}) || got.AttemptTimeout != 10*time.Second || got.Timeout != 30*time.Second {
		t.Fatalf("unexpected fallback configuration: %+v", got)
	}
}

func TestSafeguardsEscalationYAML(t *testing.T) {
	cfg, _, err := loadConfig(writeTestConfig(t, "server:\n  safeguards:\n    escalate_on_denial: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.APIServer.Safeguards.EscalateOnDenial {
		t.Fatal("YAML escalation toggle ignored")
	}
}

func TestGatewayMemoryConfiguration(t *testing.T) {
	cfg, _, err := loadConfig(writeTestConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RequestPayload.MaxInflightBodyMiB != 256 || cfg.RequestPayload.AcceptPeerDictionary || len(cfg.RequestPayload.PeerDictionaryEndpoints) != 0 {
		t.Fatal("unexpected gateway memory defaults")
	}
	cfg, _, err = loadConfig(writeTestConfig(t, "request_payload:\n  max_inflight_body_mib: 0\n  accept_peer_dictionary: true\n  peer_dictionary_endpoints: [https://gateway.example/v1/responses]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RequestPayload.MaxInflightBodyMiB != 0 || !cfg.RequestPayload.AcceptPeerDictionary || len(cfg.RequestPayload.PeerDictionaryEndpoints) != 1 {
		t.Fatal("gateway memory overrides not loaded")
	}
	_, _, err = loadConfig(writeTestConfig(t, "request_payload:\n  max_inflight_body_mib: -1\n"))
	if err == nil {
		t.Fatal("negative capacity accepted")
	}
}

func TestConsumptionReadRolloutConfiguration(t *testing.T) {
	cfg, _, err := loadConfig(writeTestConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Consumption.AllTimeReads.SiteChannels || cfg.Consumption.AllTimeReads.ProjectUsage || cfg.Consumption.AllTimeReads.OtherLeaderboards || cfg.Consumption.PauseRollupMaintenance {
		t.Fatal("consumption must default to daily reads while background preparation remains enabled")
	}
	file := writeTestConfig(t, `
consumption:
  all_time_reads:
    site_channels: true
    project_usage: false
    other_leaderboards: true
  pause_rollup_maintenance: false
`)
	t.Setenv("AXONHUB_CONSUMPTION_ALL_TIME_READS_PROJECT_USAGE", "true")
	t.Setenv("AXONHUB_CONSUMPTION_ALL_TIME_READS_OTHER_LEADERBOARDS", "false")
	t.Setenv("AXONHUB_CONSUMPTION_PAUSE_ROLLUP_MAINTENANCE", "true")
	cfg, _, err = loadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Consumption.AllTimeReads.SiteChannels || !cfg.Consumption.AllTimeReads.ProjectUsage || cfg.Consumption.AllTimeReads.OtherLeaderboards || !cfg.Consumption.PauseRollupMaintenance {
		t.Fatalf("consumption read overrides not loaded independently: %+v", cfg.Consumption)
	}
}
