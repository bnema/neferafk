package app

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"bnema.dev/neferafk/internal/ports"
)

// Time is virtual in these tests: a blocking receive advances the clock of the
// synctest bubble, so restart delays are measured exactly.
const (
	retryMin = time.Second
	retryMax = 8 * time.Second // also how long a confirmed visual must stay up
)

type lockBackoff struct {
	*harness
	locks <-chan ports.VisualLock
	gen   ports.Generation
}

// startBackoff starts an owner that holds a lock request.
func startBackoff(t *testing.T) *lockBackoff {
	t.Helper()
	h := newHarness(t, cfgOf(0, 0, 0, 0), func(o *Options) { o.RetryMin, o.RetryMax = retryMin, retryMax })
	b := &lockBackoff{harness: h, locks: h.lockCapture()}
	h.visual.EXPECT().Detach().Return(nil).Maybe()
	h.visual.EXPECT().Close().Return(nil).Maybe()
	h.deadlines()
	b.lock()
	return b
}

// lock asks for a new lock and records its generation.
func (b *lockBackoff) lock() {
	b.t.Helper()
	b.sysEv <- ports.SystemLockRequested{}
	b.gen = lockOf(b.t, b.locks).Generation
}

func (b *lockBackoff) confirm(gen ports.Generation) {
	b.visEv <- ports.LockConfirmed{Generation: gen}
}

// advance lets d pass and the owner handle whatever became due.
func advance(d time.Duration) {
	<-time.After(d)
	synctest.Wait()
}

// exit ends the visual and checks how long the owner waits to restart it.
func (b *lockBackoff) exit(want time.Duration) {
	b.t.Helper()
	start := time.Now()
	b.visEv <- ports.VisualExited{Err: errors.New("crash")}
	select {
	case l := <-b.locks:
		if got := time.Since(start); got != want || l.Generation != b.gen {
			b.t.Fatalf("restarted generation %d after %v, want %d after %v", l.Generation, got, b.gen, want)
		}
	case <-time.After(2 * retryMax):
		b.t.Fatal("no restart")
	}
}

func TestExitsAfterConfirmationBackOffUpToRetryMax(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := startBackoff(t)
		for _, want := range []time.Duration{1, 2, 4, 8, 8} {
			b.confirm(b.gen)
			b.exit(want * time.Second)
		}
		if st := b.status(); !st.Protected {
			t.Fatalf("exits released the lock: %+v", st)
		}
	})
}

func TestStableConfirmedRunRestartsAtRetryMin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := startBackoff(t)
		b.exit(retryMin)
		b.exit(2 * retryMin)
		b.confirm(b.gen)
		advance(retryMax - time.Millisecond) // not yet stable
		b.exit(4 * retryMin)
		b.confirm(b.gen)
		advance(retryMax)
		b.exit(retryMin)
	})
}

func TestUnconfirmedRunIsNeverStable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := startBackoff(t)
		b.exit(retryMin)
		advance(2 * retryMax)
		b.exit(2 * retryMin)
	})
}

func TestRelockStartsAtRetryMin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := startBackoff(t)
		b.exit(retryMin)
		b.exit(2 * retryMin)
		b.confirm(b.gen)
		b.visEv <- ports.LockReleased{Generation: b.gen}
		b.visEv <- ports.VisualExited{}
		b.lock()
		b.exit(retryMin)
	})
}

func TestStabilityOfAnEarlierProcessHasNoEffect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := startBackoff(t)
		b.confirm(b.gen)
		advance(5 * time.Second)
		b.exit(retryMin)         // the next process never confirms
		advance(3 * time.Second) // past the first process's stable period
		b.exit(2 * retryMin)
	})
}

func TestStabilityOfAnEarlierLockHasNoEffect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := startBackoff(t)
		b.confirm(b.gen)
		advance(5 * time.Second)
		b.visEv <- ports.LockReleased{Generation: b.gen}
		b.visEv <- ports.VisualExited{}
		b.lock()
		b.exit(retryMin)
		advance(retryMax) // past the released lock's stable period
		b.exit(2 * retryMin)
	})
}

func TestConfirmationOfAnotherGenerationStartsNoStablePeriod(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := startBackoff(t)
		b.exit(retryMin)
		b.confirm(b.gen + 1)
		advance(2 * retryMax)
		b.exit(2 * retryMin)
	})
}
