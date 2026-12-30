package main

import (
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// TestKubeAPIRateLimitClient verifies accepted limits can construct the startup client without a server.
func TestKubeAPIRateLimitClient(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		config       Config
		initialBurst int
		wantQPS      float32
		wantBurst    int
	}{
		{name: "unset preserves disabled limit", wantQPS: -1},
		{name: "QPS only uses default burst", config: Config{KubeAPIQPS: 50}, wantQPS: 50, wantBurst: rest.DefaultBurst},
		{name: "both configured", config: Config{KubeAPIQPS: 50, KubeAPIBurst: 100}, wantQPS: 50, wantBurst: 100},
		{name: "burst only leaves limit disabled", config: Config{KubeAPIBurst: 100}, wantQPS: -1, wantBurst: 100},
		{name: "QPS preserves existing burst", config: Config{KubeAPIQPS: 50}, initialBurst: 25, wantQPS: 50, wantBurst: 25},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Client construction validates rate limits but makes no network request.
			cfg := &rest.Config{Host: "https://127.0.0.1:1", QPS: -1, Burst: tc.initialBurst}
			tc.config.applyKubeAPIRateLimit(cfg)
			_, err := kubernetes.NewForConfig(cfg)
			if err != nil {
				t.Fatalf("accepted configuration cannot construct client: %v", err)
			}
			if cfg.QPS != tc.wantQPS || cfg.Burst != tc.wantBurst {
				t.Fatalf("got QPS=%v Burst=%d, want QPS=%v Burst=%d", cfg.QPS, cfg.Burst, tc.wantQPS, tc.wantBurst)
			}
		})
	}
}

// TestLoadFromEnv populates configuration fields from environment variables.
func TestLoadFromEnv(t *testing.T) {
	t.Setenv("KH_LISTEN_ADDRESS", "127.0.0.1:9000")
	t.Setenv("KH_LOG_LEVEL", "debug")
	t.Setenv("KH_MAX_JOB_AGE", "30m")
	t.Setenv("KH_MAX_CHECK_POD_AGE", "15m")
	t.Setenv("KH_MAX_COMPLETED_POD_COUNT", "5")
	t.Setenv("KH_MAX_ERROR_POD_COUNT", "2")
	t.Setenv("KH_ERROR_POD_RETENTION_TIME", "36h")
	t.Setenv("KH_PROM_SUPPRESS_ERROR_LABEL", "true")
	t.Setenv("KH_PROM_ERROR_LABEL_MAX_LENGTH", "20")
	t.Setenv("KH_PROM_LABEL_ALLOWLIST", "severity,category,run_uuid")
	t.Setenv("KH_PROM_LABEL_DENYLIST", "category")
	t.Setenv("KH_PROM_LABEL_VALUE_MAX_LENGTH", "64")
	t.Setenv("KH_PROM_NAMESPACED_CHECK_LABEL", "true")
	t.Setenv("KH_TARGET_NAMESPACE", "testing")
	t.Setenv("KH_DEFAULT_RUN_INTERVAL", "3m")
	t.Setenv("KH_CHECK_REPORT_URL", "http://example.com:9000")
	t.Setenv("KH_TERMINATION_GRACE_PERIOD", "30s")
	t.Setenv("KH_DEFAULT_CHECK_TIMEOUT", "1m")
	t.Setenv("KH_DEFAULT_NAMESPACE", "fallback")
	t.Setenv("KH_LEADER_ELECTION_ENABLED", "false")
	t.Setenv("POD_NAMESPACE", "podns")

	cfg := New()
	err := cfg.LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv returned error: %v", err)
	}

	if cfg.ListenAddress != "127.0.0.1:9000" {
		t.Errorf("ListenAddress parsed incorrectly: %s", cfg.ListenAddress)
	}
	if cfg.LogLevel != "debug" {
		t.Errorf("LogLevel parsed incorrectly: %s", cfg.LogLevel)
	}
	if cfg.MaxKHJobAge != 30*time.Minute {
		t.Errorf("MaxKHJobAge parsed incorrectly: %v", cfg.MaxKHJobAge)
	}
	if cfg.MaxCheckPodAge != 15*time.Minute {
		t.Errorf("MaxCheckPodAge parsed incorrectly: %v", cfg.MaxCheckPodAge)
	}
	if cfg.MaxCompletedPodCount != 5 {
		t.Errorf("MaxCompletedPodCount parsed incorrectly: %d", cfg.MaxCompletedPodCount)
	}
	if cfg.MaxErrorPodCount != 2 {
		t.Errorf("MaxErrorPodCount parsed incorrectly: %d", cfg.MaxErrorPodCount)
	}
	if cfg.ErrorPodRetentionTime != 36*time.Hour {
		t.Errorf("ErrorPodRetentionTime parsed incorrectly: %v", cfg.ErrorPodRetentionTime)
	}
	if !cfg.PromMetricsConfig.SuppressErrorLabel {
		t.Errorf("PromMetricsConfig.SuppressErrorLabel parsed incorrectly")
	}
	if cfg.PromMetricsConfig.ErrorLabelMaxLength != 20 {
		t.Errorf("PromMetricsConfig.ErrorLabelMaxLength parsed incorrectly: %d", cfg.PromMetricsConfig.ErrorLabelMaxLength)
	}
	if len(cfg.PromMetricsConfig.LabelAllowlist) != 3 {
		t.Errorf("PromMetricsConfig.LabelAllowlist parsed incorrectly: %v", cfg.PromMetricsConfig.LabelAllowlist)
	}
	if len(cfg.PromMetricsConfig.LabelDenylist) != 1 {
		t.Errorf("PromMetricsConfig.LabelDenylist parsed incorrectly: %v", cfg.PromMetricsConfig.LabelDenylist)
	}
	if cfg.PromMetricsConfig.LabelValueMaxLength != 64 {
		t.Errorf("PromMetricsConfig.LabelValueMaxLength parsed incorrectly: %d", cfg.PromMetricsConfig.LabelValueMaxLength)
	}
	if !cfg.PromMetricsConfig.NamespacedCheckLabel {
		t.Errorf("PromMetricsConfig.NamespacedCheckLabel parsed incorrectly")
	}
	if cfg.TargetNamespace != "testing" {
		t.Errorf("TargetNamespace parsed incorrectly: %s", cfg.TargetNamespace)
	}
	if cfg.DefaultRunInterval != 3*time.Minute {
		t.Errorf("DefaultRunInterval parsed incorrectly: %v", cfg.DefaultRunInterval)
	}
	if cfg.ReportingURL() != "http://example.com:9000/check" {
		t.Errorf("ReportingURL parsed incorrectly: %s", cfg.ReportingURL())
	}
	if cfg.Namespace != "podns" {
		t.Errorf("Namespace parsed incorrectly: %s", cfg.Namespace)
	}
	if cfg.TerminationGracePeriod != 30*time.Second {
		t.Errorf("TerminationGracePeriodSeconds parsed incorrectly: %v", cfg.TerminationGracePeriod)
	}
	if cfg.DefaultCheckTimeout != time.Minute {
		t.Errorf("DefaultCheckTimeout parsed incorrectly: %v", cfg.DefaultCheckTimeout)
	}
	if cfg.DefaultNamespace != "fallback" {
		t.Errorf("DefaultNamespace parsed incorrectly: %s", cfg.DefaultNamespace)
	}
	if cfg.LeaderElectionEnabled {
		t.Errorf("LeaderElectionEnabled parsed incorrectly: expected false")
	}
}

// TestNewEnablesLeaderElectionByDefault ensures multi-replica installs are safe unless explicitly overridden.
func TestNewEnablesLeaderElectionByDefault(t *testing.T) {
	// Create a config without any leader election override.
	cfg := New()

	// Confirm the safe default is enabled.
	if !cfg.LeaderElectionEnabled {
		t.Fatalf("expected LeaderElectionEnabled to default to true")
	}
}

// TestLoadFromEnvInvalid returns an error when a duration environment variable is malformed.
func TestLoadFromEnvInvalid(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping invalid config test in short mode")
	}
	t.Setenv("KH_MAX_JOB_AGE", "not-a-duration")
	cfg := New()
	err := cfg.LoadFromEnv()
	if err == nil {
		t.Fatalf("expected error for invalid duration")
	}
}

// TestReportingURLDefaultsFromNamespace constructs the reporting URL using the pod namespace when unset.
func TestReportingURLDefaultsFromNamespace(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping reporting URL test in short mode")
	}
	t.Setenv("POD_NAMESPACE", "ns1")

	cfg := New()
	err := cfg.LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv returned error: %v", err)
	}

	expected := "http://kuberhealthy.ns1.svc.cluster.local/check"
	if cfg.ReportingURL() != expected {
		t.Errorf("ReportingURL parsed incorrectly: %s", cfg.ReportingURL())
	}
}

// TestReportingURLRejectsCheckSuffix ensures /check is rejected in the base URL.
func TestReportingURLRejectsCheckSuffix(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping reporting URL suffix test in short mode")
	}

	cfg := New()
	t.Setenv("KH_CHECK_REPORT_URL", "https://example.com/check")
	err := cfg.LoadFromEnv()
	if err == nil {
		t.Fatalf("expected error when /check is included in KH_CHECK_REPORT_URL")
	}
}

// TestLoadTLSFiles reads TLS certificate and key paths from environment variables.
func TestLoadTLSFiles(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping TLS file test in short mode")
	}
	t.Setenv("KH_TLS_CERT_FILE", "/cert")
	t.Setenv("KH_TLS_KEY_FILE", "/key")
	cfg := New()
	err := cfg.LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv returned error: %v", err)
	}
	if cfg.TLSCertFile != "/cert" {
		t.Errorf("TLSCertFile parsed incorrectly: %s", cfg.TLSCertFile)
	}
	if cfg.TLSKeyFile != "/key" {
		t.Errorf("TLSKeyFile parsed incorrectly: %s", cfg.TLSKeyFile)
	}
}

// TestTargetNamespaceDefaultsBlank ensures that when KH_TARGET_NAMESPACE is unset the target namespace is empty
func TestTargetNamespaceDefaultsBlank(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping target namespace default test in short mode")
	}
	t.Setenv("POD_NAMESPACE", "podns")
	cfg := New()
	err := cfg.LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv returned error: %v", err)
	}
	if cfg.TargetNamespace != "" {
		t.Errorf("expected blank TargetNamespace, got %s", cfg.TargetNamespace)
	}
}

// TestKubeAPIRateLimitConfig verifies the Kubernetes API rate limit defaults and overrides.
func TestKubeAPIRateLimitConfig(t *testing.T) {
	// no limit is set by default, so the client keeps rate limiting disabled
	cfg := New()
	if cfg.KubeAPIQPS != 0 || cfg.KubeAPIBurst != 0 {
		t.Fatalf("unexpected defaults: qps=%v burst=%d", cfg.KubeAPIQPS, cfg.KubeAPIBurst)
	}

	// overrides are read from the environment
	t.Setenv("KH_KUBE_API_QPS", "50.5")
	t.Setenv("KH_KUBE_API_BURST", "100")
	cfg = New()
	err := cfg.LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv returned error: %v", err)
	}
	if cfg.KubeAPIQPS != 50.5 {
		t.Errorf("KubeAPIQPS parsed incorrectly: %v", cfg.KubeAPIQPS)
	}
	if cfg.KubeAPIBurst != 100 {
		t.Errorf("KubeAPIBurst parsed incorrectly: %d", cfg.KubeAPIBurst)
	}
}

// TestKubeAPIRateLimitConfigInvalid verifies bad rate limit values are rejected.
func TestKubeAPIRateLimitConfigInvalid(t *testing.T) {
	tests := []struct {
		name  string
		key   string
		value string
	}{
		{"qps not a number", "KH_KUBE_API_QPS", "fast"},
		{"qps zero", "KH_KUBE_API_QPS", "0"},
		{"qps negative", "KH_KUBE_API_QPS", "-1"},
		{"qps NaN", "KH_KUBE_API_QPS", "NaN"},
		{"qps positive infinity", "KH_KUBE_API_QPS", "+Inf"},
		{"qps negative infinity", "KH_KUBE_API_QPS", "-Inf"},
		{"burst not a number", "KH_KUBE_API_BURST", "lots"},
		{"burst zero", "KH_KUBE_API_BURST", "0"},
		{"burst negative", "KH_KUBE_API_BURST", "-5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(tt.key, tt.value)
			err := New().LoadFromEnv()
			if err == nil {
				t.Fatalf("expected an error for %s=%s", tt.key, tt.value)
			}
		})
	}
}
