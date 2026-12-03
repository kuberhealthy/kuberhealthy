package kuberhealthy

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/kuberhealthy/kuberhealthy/v3/internal/health"
)

// TestRecordCheckExecutionDuration verifies monotonic per-check histogram accumulation and negative clamping.
func TestRecordCheckExecutionDuration(t *testing.T) {
	t.Parallel()

	kh := New(context.Background(), nil)
	kh.RecordCheckExecutionDuration("kuberhealthy", "pod-scheduling", 1200*time.Millisecond)
	kh.RecordCheckExecutionDuration("kuberhealthy", "pod-scheduling", 4500*time.Millisecond)
	kh.RecordCheckExecutionDuration("kuberhealthy", "pod-scheduling", -500*time.Millisecond)

	snap := kh.MetricsSnapshot()
	if len(snap.CheckExecutionDurations) != 1 {
		t.Fatalf("expected 1 histogram entry, got %d", len(snap.CheckExecutionDurations))
	}

	hist := snap.CheckExecutionDurations[0]
	if hist.Namespace != "kuberhealthy" || hist.Check != "pod-scheduling" {
		t.Fatalf("unexpected histogram identity: %+v", hist)
	}
	if hist.Count != 3 {
		t.Fatalf("expected count 3, got %d", hist.Count)
	}
	if math.Abs(hist.Sum-5.7) > 1e-6 {
		t.Fatalf("expected sum 5.7, got %f", hist.Sum)
	}

	for i, upper := range health.CheckExecutionDurationBuckets {
		var want uint64
		if 0 <= upper {
			want++
		}
		if 1.2 <= upper {
			want++
		}
		if 4.5 <= upper {
			want++
		}
		if hist.BucketCounts[i] != want {
			t.Fatalf("bucket le=%g mismatch: got %d want %d", upper, hist.BucketCounts[i], want)
		}
	}
}

// TestDeleteAndPruneCheckExecutionDurations verifies deleted and stale check histograms are removed.
func TestDeleteAndPruneCheckExecutionDurations(t *testing.T) {
	t.Parallel()

	kh := New(context.Background(), nil)
	kh.RecordCheckExecutionDuration("kuberhealthy", "keep-me", 1*time.Second)
	kh.RecordCheckExecutionDuration("kuberhealthy", "delete-me", 2*time.Second)
	kh.RecordCheckExecutionDuration("kuberhealthy", "prune-me", 3*time.Second)

	kh.DeleteCheckExecutionDuration("kuberhealthy", "delete-me")
	kh.PruneCheckExecutionDurations(map[string]struct{}{
		"kuberhealthy/keep-me": {},
	})

	snap := kh.MetricsSnapshot()
	if len(snap.CheckExecutionDurations) != 1 {
		t.Fatalf("expected 1 remaining histogram entry, got %d", len(snap.CheckExecutionDurations))
	}
	if snap.CheckExecutionDurations[0].Check != "keep-me" {
		t.Fatalf("expected keep-me to remain, got %q", snap.CheckExecutionDurations[0].Check)
	}
}
