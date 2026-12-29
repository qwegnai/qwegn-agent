package automation

import (
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestComputeNextFireMSIntervalAnchorsOnLastScheduled(t *testing.T) {
	t.Parallel()
	lastMS := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC).UnixMilli()
	sj := store.SchedulerJob{ScheduleSpec: "1h", LastScheduledMS: &lastMS}
	// `after` is 45m past the last scheduled fire (e.g. after sleep).
	after := time.Date(2026, 12, 22, 9, 45, 0, 0, time.UTC)
	nextMS, state, ok := computeNextFireMS(store.TriggerInterval, sj, after)
	if !ok || state != "active" || nextMS == nil {
		t.Fatalf("computeNextFireMS = (%v, %q, %v), want active next", nextMS, state, ok)
	}
	if got := time.UnixMilli(*nextMS).UTC(); !got.Equal(time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("next fire = %v, want 10:00 (anchored on last scheduled 09:00, not after+1h=10:45)", got)
	}
	// Without a last-scheduled anchor, fall back to after+duration.
	sj.LastScheduledMS = nil
	nextMS, _, ok = computeNextFireMS(store.TriggerInterval, sj, after)
	if !ok || time.UnixMilli(*nextMS).UTC() != time.Date(2026, 12, 22, 10, 45, 0, 0, time.UTC) {
		t.Fatalf("unanchored next = %v ok=%v, want 10:45", nextMS, ok)
	}
}
