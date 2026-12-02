package main

import (
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestWebRunIntervalUsesConfiguredDefault verifies that the status API reports the
// KH_DEFAULT_RUN_INTERVAL setting for checks without spec.runInterval.
func TestWebRunIntervalUsesConfiguredDefault(t *testing.T) {
	origConfig := GlobalConfig
	t.Cleanup(func() {
		GlobalConfig = origConfig
	})

	// configure a default interval that differs from the built-in one
	GlobalConfig = &Config{DefaultRunInterval: time.Minute}
	check := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{}}}

	got := runIntervalForCheck(check)
	if got != time.Minute {
		t.Fatalf("expected the configured interval of 1m, got %s", got)
	}
}

// TestWebRunIntervalWithoutConfig verifies the built-in default is used when no config is loaded.
func TestWebRunIntervalWithoutConfig(t *testing.T) {
	origConfig := GlobalConfig
	t.Cleanup(func() {
		GlobalConfig = origConfig
	})

	// no configuration loaded
	GlobalConfig = nil
	check := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{}}}

	got := runIntervalForCheck(check)
	if got != defaultRunInterval {
		t.Fatalf("expected the built-in interval %s, got %s", defaultRunInterval, got)
	}
}

// TestReportTimeoutUsesConfiguredDefault verifies that report gating uses the
// KH_DEFAULT_CHECK_TIMEOUT setting for checks without spec.timeout.
func TestReportTimeoutUsesConfiguredDefault(t *testing.T) {
	origConfig := GlobalConfig
	t.Cleanup(func() {
		GlobalConfig = origConfig
	})

	// configure a default timeout that differs from the built-in one
	GlobalConfig = &Config{DefaultCheckTimeout: 5 * time.Minute}

	got := configuredReportTimeout()
	if got != 5*time.Minute {
		t.Fatalf("expected the configured timeout of 5m, got %s", got)
	}
}
