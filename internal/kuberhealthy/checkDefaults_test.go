package kuberhealthy

import (
	"context"
	"testing"
	"time"

	khapi "github.com/kuberhealthy/kuberhealthy/v3/pkg/api"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestRunIntervalUsesConfiguredDefault verifies that a check without spec.runInterval is scheduled
// with the interval set through SetCheckDefaults instead of the built-in default.
func TestRunIntervalUsesConfiguredDefault(t *testing.T) {
	kh := New(context.Background(), nil)
	kh.SetCheckDefaults(time.Minute, 5*time.Second)

	// a check object with an empty spec has no runInterval of its own
	check := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{}}}

	require.Equal(t, time.Minute, kh.runIntervalForCheck(check))
}

// TestCheckTimeoutUsesConfiguredDefault verifies that a check without spec.timeout gets the
// timeout set through SetCheckDefaults instead of the built-in default.
func TestCheckTimeoutUsesConfiguredDefault(t *testing.T) {
	kh := New(context.Background(), nil)
	kh.SetCheckDefaults(time.Minute, 5*time.Second)

	// the check has no timeout of its own
	check := &khapi.HealthCheck{}

	require.Equal(t, 5*time.Second, kh.checkTimeoutDuration(check))
}

// TestSetCheckDefaultsIgnoresInvalidValues verifies that zero or negative values keep the
// built-in defaults.
func TestSetCheckDefaultsIgnoresInvalidValues(t *testing.T) {
	kh := New(context.Background(), nil)
	kh.SetCheckDefaults(0, -time.Second)

	// the built-in defaults stay in place
	require.Equal(t, defaultRunInterval, kh.defaultInterval())
	require.Equal(t, defaultRunTimeout, kh.defaultTimeout())
}

// TestCheckDefaultsWithoutNew verifies that an instance built without New still falls back to
// the built-in defaults.
func TestCheckDefaultsWithoutNew(t *testing.T) {
	kh := &Kuberhealthy{}

	// zero values mean nothing was configured
	require.Equal(t, defaultRunInterval, kh.defaultInterval())
	require.Equal(t, defaultRunTimeout, kh.defaultTimeout())
}
