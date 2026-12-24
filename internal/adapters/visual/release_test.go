package visual

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"bnema.dev/neferafk/internal/adapters/visualproc"
	"bnema.dev/neferafk/internal/ports"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// lockHarness is a session with an authenticated lock. It collects every event.
type lockHarness struct {
	*harness
	got chan ports.VisualEvent
}

// authenticated starts a lock whose RunLock is body and has the worker accept
// the secret.
func authenticated(t *testing.T, body func(context.Context, lockConfig) error) *lockHarness {
	t.Helper()
	cfgs := make(chan lockConfig, 1)
	h := &lockHarness{harness: newHarnessRun(t, func(ctx context.Context, cfg lockConfig) error {
		cfgs <- cfg
		return body(ctx, cfg)
	}), got: make(chan ports.VisualEvent, 8)}
	go func() {
		for {
			ev, err := visualproc.ReadEvent(h.events)
			if err != nil {
				return
			}
			h.got <- ev
		}
	}()
	w := expectWorker(t, h.l)
	h.sendLock(t)
	cfg := <-cfgs
	w.bootstrap(t)
	w.ready(t)
	cfg.OnSubmit([]byte("good"))
	f := w.attempt(t)
	w.result(t, f.Attempt, ports.AuthSuccess)
	return h
}

// received returns what the daemon got so far.
func (h *lockHarness) received() []ports.VisualEvent {
	synctest.Wait()
	var out []ports.VisualEvent
	for len(h.got) > 0 {
		out = append(out, <-h.got)
	}
	return out
}

var confirmedThenReleased = []ports.VisualEvent{ports.LockConfirmed{Generation: gen}, ports.LockReleased{Generation: gen}}

func TestReleaseIsReportedWhileTheCleanupHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hang := make(chan struct{})
		h := authenticated(t, func(_ context.Context, cfg lockConfig) error {
			cfg.OnLocked()
			<-cfg.Unlock
			cfg.OnUnlocked()
			<-hang // the GPU never finishes
			return nil
		})

		require.Equal(t, confirmedThenReleased, h.received())

		close(hang)
		require.NoError(t, <-h.done)
		require.Empty(t, h.received(), "reported once")
	})
}

// A cleanup error after the unlock does not turn it into a failed lock.
func TestCleanupErrorAfterTheReleaseChangesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := authenticated(t, func(_ context.Context, cfg lockConfig) error {
			cfg.OnLocked()
			<-cfg.Unlock
			cfg.OnUnlocked()
			return errors.New("close: broken pipe")
		})

		require.NoError(t, <-h.done)
		require.Equal(t, confirmedThenReleased, h.received())
	})
}

// The daemon ignores the release of a lock it does not know as confirmed. The
// session loop is held on an event write until the confirmation, the unlock and
// the end of the run are all pending: it could pick any of them first.
func TestConfirmationIsReportedBeforeTheRelease(t *testing.T) {
	for range 40 {
		synctest.Test(t, func(t *testing.T) {
			cfgs, unlocked := make(chan lockConfig, 1), make(chan struct{})
			h := newHarnessRun(t, func(_ context.Context, cfg lockConfig) error {
				cfgs <- cfg
				<-unlocked
				cfg.OnLocked()
				cfg.OnUnlocked()
				return nil
			})
			w := expectWorker(t, h.l)
			h.sendLock(t)
			cfg := <-cfgs
			w.bootstrap(t)
			w.ready(t)
			cfg.OnSubmit([]byte("good"))
			f := w.attempt(t)
			w.result(t, f.Attempt, ports.AuthSuccess)
			cfg.OnPower(ports.PowerSuspend)
			synctest.Wait() // nobody reads the events: the loop is writing
			close(unlocked)
			synctest.Wait()

			var got []ports.VisualEvent
			for range 3 {
				ev, err := visualproc.ReadEvent(h.events)
				require.NoError(t, err)
				got = append(got, ev)
			}

			require.Equal(t, append([]ports.VisualEvent{ports.PowerRequested{Generation: gen, Action: ports.PowerSuspend}}, confirmedThenReleased...), got)
			require.NoError(t, <-h.done)
		})
	}
}

func TestFailedUnlockNeverReportsARelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failed := errors.New("unlock: broken pipe")
		h := authenticated(t, func(_ context.Context, cfg lockConfig) error {
			cfg.OnLocked()
			<-cfg.Unlock
			return failed
		})

		require.ErrorIs(t, <-h.done, failed)
		require.Equal(t, confirmedThenReleased[:1], h.received())
	})
}

func TestUnlockWithoutAuthenticationIsNeverReported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hang := make(chan struct{})
		cfgs := make(chan lockConfig, 1)
		h := newHarnessRun(t, func(_ context.Context, cfg lockConfig) error {
			cfgs <- cfg
			cfg.OnUnlocked()
			<-hang
			return nil
		})
		got := make(chan ports.VisualEvent, 1)
		go func() {
			if ev, err := visualproc.ReadEvent(h.events); err == nil {
				got <- ev
			}
		}()
		w := expectWorker(t, h.l)
		h.sendLock(t)
		<-cfgs
		w.bootstrap(t)
		synctest.Wait()
		require.Empty(t, got)

		close(hang)
		require.ErrorIs(t, <-h.done, errLockWithoutAuth)
		require.Empty(t, got)
	})
}

// A visual whose cleanup never ends after the release leaves by itself, also
// when the daemon is gone.
func TestReleasedVisualExitsAlthoughItsCleanupHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hang := make(chan struct{})
		defer close(hang)
		h := authenticated(t, func(_ context.Context, cfg lockConfig) error {
			cfg.OnLocked()
			<-cfg.Unlock
			cfg.OnUnlocked()
			<-hang
			return nil
		})
		require.Equal(t, confirmedThenReleased, h.received())
		require.NoError(t, h.cmdW.Close()) // the daemon is gone

		start := time.Now()
		require.NoError(t, <-h.done)
		require.Equal(t, 2*time.Second, time.Since(start))
	})
}

// The fade that preceded the lock never finishes its cleanup: the lock is still
// confirmed, released and reported.
func TestHungFadeCleanupDoesNotHideTheRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hang := make(chan struct{})
		defer close(hang)
		cfgs := make(chan lockConfig, 1)
		h := &lockHarness{harness: newHarnessRun(t, func(_ context.Context, cfg lockConfig) error {
			cfgs <- cfg
			cfg.OnLocked()
			<-cfg.Unlock
			cfg.OnUnlocked()
			return nil
		}), got: make(chan ports.VisualEvent, 8)}
		h.fade.EXPECT().RunFade(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, *fadeModel) error {
			<-hang // ignores the cancellation
			return nil
		}).Once()
		go func() {
			for {
				ev, err := visualproc.ReadEvent(h.events)
				if err != nil {
					return
				}
				h.got <- ev
			}
		}()
		w := expectWorker(t, h.l)
		require.NoError(t, visualproc.WriteCommand(h.cmdW, ports.VisualFade{Black: true}))
		h.sendLock(t)
		cfg := <-cfgs
		w.bootstrap(t)
		w.ready(t)
		cfg.OnSubmit([]byte("good"))
		f := w.attempt(t)
		w.result(t, f.Attempt, ports.AuthSuccess)

		require.Equal(t, confirmedThenReleased, h.received())
		require.NoError(t, <-h.done)
	})
}

// hungAfterRelease is a released lock whose lock and fade cleanups both hang.
func hungAfterRelease(t *testing.T, hang chan struct{}) *lockHarness {
	t.Helper()
	cfgs, fading := make(chan lockConfig, 1), make(chan struct{})
	h := &lockHarness{harness: newHarnessRun(t, func(_ context.Context, cfg lockConfig) error {
		cfgs <- cfg
		<-cfg.Unlock
		cfg.OnUnlocked()
		<-hang
		return nil
	}), got: make(chan ports.VisualEvent, 8)}
	h.fade.EXPECT().RunFade(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, *fadeModel) error {
		close(fading)
		<-hang
		return nil
	}).Once()
	go func() {
		for {
			ev, err := visualproc.ReadEvent(h.events)
			if err != nil {
				return
			}
			h.got <- ev
		}
	}()
	w := expectWorker(t, h.l)
	require.NoError(t, visualproc.WriteCommand(h.cmdW, ports.VisualFade{Black: true}))
	<-fading
	h.sendLock(t)
	cfg := <-cfgs
	w.bootstrap(t)
	w.ready(t)
	cfg.OnLocked()
	cfg.OnSubmit([]byte("good"))
	f := w.attempt(t)
	w.result(t, f.Attempt, ports.AuthSuccess)
	require.Equal(t, confirmedThenReleased, h.received())
	return h
}

// One deadline from the release covers both cleanups.
func TestBothCleanupsHangingEndAtTheSameDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hang := make(chan struct{})
		defer close(hang)
		h := hungAfterRelease(t, hang)

		start := time.Now()
		require.NoError(t, <-h.done)
		require.Equal(t, 2*time.Second, time.Since(start))
	})
}

// A daemon that does not know about the release sends its next lock here: the
// process exits at once, so that the daemon starts another.
func TestLockRequestAfterTheReleaseEndsTheProcess(t *testing.T) {
	for name, next := range map[string]ports.Generation{"same generation": gen, "new generation": gen + 1} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hang := make(chan struct{})
				defer close(hang)
				h := hungAfterRelease(t, hang)
				auth := boot()
				auth.Generation = uint64(next)

				start := time.Now()
				require.NoError(t, visualproc.WriteCommand(h.cmdW, ports.VisualLock{Generation: next, Auth: auth}))

				require.NoError(t, <-h.done)
				require.Zero(t, time.Since(start))
				require.Empty(t, h.received())
			})
		})
	}
}

// Before the release, a repeated request changes nothing: the lock screen stays
// up and still unlocks.
func TestLockRequestDuringAHeldLockKeepsIt(t *testing.T) {
	for name, next := range map[string]ports.Generation{"same generation": gen, "new generation": gen + 1} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfgs := make(chan lockConfig, 1)
				h := newHarnessRun(t, func(_ context.Context, cfg lockConfig) error {
					cfgs <- cfg
					<-cfg.Unlock
					cfg.OnUnlocked()
					return nil
				})
				w := expectWorker(t, h.l)
				h.sendLock(t)
				cfg := <-cfgs
				w.bootstrap(t)
				w.ready(t)
				cfg.OnLocked()
				require.Equal(t, ports.LockConfirmed{Generation: gen}, h.event(t))

				auth := boot()
				auth.Generation = uint64(next)
				require.NoError(t, visualproc.WriteCommand(h.cmdW, ports.VisualLock{Generation: next, Auth: auth}))
				synctest.Wait()
				select {
				case err := <-h.done:
					t.Fatalf("the lock screen ended: %v", err)
				default:
				}

				cfg.OnSubmit([]byte("good"))
				attempt := w.attempt(t)
				w.result(t, attempt.Attempt, ports.AuthSuccess)
				require.Equal(t, ports.LockReleased{Generation: gen}, h.event(t))
				require.NoError(t, <-h.done)
			})
		})
	}
}

// The lock surfaces cover the screen: the fade is cancelled once confirmed.
func TestConfirmationCancelsTheFade(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfgs, faded := make(chan lockConfig, 1), make(chan struct{})
		h := newHarnessRun(t, func(_ context.Context, cfg lockConfig) error {
			cfgs <- cfg
			<-cfg.Unlock
			cfg.OnUnlocked()
			return nil
		})
		h.fade.EXPECT().RunFade(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, _ *fadeModel) error {
			<-ctx.Done()
			close(faded)
			return nil
		}).Once()
		w := expectWorker(t, h.l)
		require.NoError(t, visualproc.WriteCommand(h.cmdW, ports.VisualFade{Black: true}))
		h.sendLock(t)
		cfg := <-cfgs
		w.bootstrap(t)
		w.ready(t)
		synctest.Wait()
		require.False(t, isClosed(faded), "cancelled before the lock was confirmed")

		cfg.OnLocked()
		require.Equal(t, ports.LockConfirmed{Generation: gen}, h.event(t))
		synctest.Wait()
		require.True(t, isClosed(faded), "still fading under the lock")

		cfg.OnSubmit([]byte("good"))
		f := w.attempt(t)
		w.result(t, f.Attempt, ports.AuthSuccess)
		require.Equal(t, ports.LockReleased{Generation: gen}, h.event(t))
		require.NoError(t, <-h.done)
	})
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func TestEndingALockRunWipesThePIN(t *testing.T) {
	pin := []byte("123456")
	done := make(chan struct{})
	close(done)
	lk := &lockRun{boot: ports.AuthBootstrap{EnvPIN: pin}, cancel: func() {}, authDone: done,
		ctl: newAuthController(testLog(), nil, boot(), workerTimeout)}

	lk.end()

	require.Equal(t, make([]byte, 6), pin)
}
