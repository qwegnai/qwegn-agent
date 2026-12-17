package policy

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestApprovalBroker_ResolveAndExpiry(t *testing.T) {
	t.Parallel()

	t.Run("resolve before ttl wakes waiter and stops timer", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			b := NewApprovalBroker(5 * time.Second)
			ch, err := b.Register("ap-1", "sess-1", 5*time.Second)
			if err != nil {
				t.Fatalf("Register: %v", err)
			}
			if b.PendingCount() != 1 {
				t.Fatalf("PendingCount = %d, want 1", b.PendingCount())
			}

			now := time.Now().UTC()
			if err := b.Resolve("ap-1", ApprovalOutcome{Resolution: ResolutionApproveOnce, ResolvedAt: now}); err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if err := b.Resolve("ap-1", ApprovalOutcome{Resolution: ResolutionDeny, ResolvedAt: now}); !errors.Is(err, ErrApprovalNotPending) {
				t.Fatalf("second Resolve err = %v, want ErrApprovalNotPending", err)
			}

			got := <-ch
			if got.Resolution != ResolutionApproveOnce {
				t.Fatalf("Resolution = %v, want ResolutionApproveOnce", got.Resolution)
			}
			synctest.Sleep(10 * time.Second)
			if b.PendingCount() != 0 {
				t.Fatalf("PendingCount = %d, want 0", b.PendingCount())
			}
		})
	})

	t.Run("ttl expiry delivers ResolutionExpired deterministically", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			b := NewApprovalBroker(5 * time.Second)
			ch, err := b.Register("ap-2", "sess-1", 3*time.Second)
			if err != nil {
				t.Fatalf("Register: %v", err)
			}

			synctest.Sleep(3 * time.Second)
			got := <-ch
			if got.Resolution != ResolutionExpired {
				t.Fatalf("Resolution = %v, want ResolutionExpired", got.Resolution)
			}
			if b.PendingCount() != 0 {
				t.Fatalf("PendingCount = %d, want 0", b.PendingCount())
			}
		})
	})

	t.Run("cancel session unblocks only matching session", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			b := NewApprovalBroker(5 * time.Second)
			ch1, err := b.Register("ap-s1", "sess-1", 10*time.Second)
			if err != nil {
				t.Fatalf("Register s1: %v", err)
			}
			ch2, err := b.Register("ap-s2", "sess-2", 10*time.Second)
			if err != nil {
				t.Fatalf("Register s2: %v", err)
			}

			b.CancelSession("sess-1")
			got1 := <-ch1
			if got1.Resolution != ResolutionExpired {
				t.Fatalf("sess-1 Resolution = %v, want ResolutionExpired", got1.Resolution)
			}
			if b.PendingCount() != 1 {
				t.Fatalf("PendingCount = %d, want 1", b.PendingCount())
			}

			if err := b.Resolve("ap-s2", ApprovalOutcome{Resolution: ResolutionDeny, ResolvedAt: time.Now().UTC()}); err != nil {
				t.Fatalf("Resolve s2: %v", err)
			}
			if got2 := <-ch2; got2.Resolution != ResolutionDeny {
				t.Fatalf("sess-2 Resolution = %v, want ResolutionDeny", got2.Resolution)
			}
		})
	})
}
