package app

import (
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"bnema.dev/neferafk/internal/adapters/visualproc"
	portsmocks "bnema.dev/neferafk/internal/mocks/ports"
	"bnema.dev/neferafk/internal/ports"
	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type visualRig struct {
	session *portsmocks.MockVisualSession
	events  chan ports.VisualEvent
	sent    chan ports.VisualCommand
	closed  chan struct{}
}

func newVisualRig(t *testing.T) *visualRig {
	r := &visualRig{session: portsmocks.NewMockVisualSession(t), events: make(chan ports.VisualEvent, 4),
		sent: make(chan ports.VisualCommand, 4), closed: make(chan struct{}, 4)}
	r.session.EXPECT().Events().Return((<-chan ports.VisualEvent)(r.events)).Maybe()
	r.session.EXPECT().Send(mock.Anything).RunAndReturn(func(c ports.VisualCommand) error { r.sent <- c; return nil }).Maybe()
	r.session.EXPECT().Close().RunAndReturn(func() error { r.closed <- struct{}{}; return nil }).Maybe()
	r.session.EXPECT().Detach().Return(nil).Maybe()
	return r
}

// The visual released its lock, then hangs in its cleanup for ever. The daemon
// locks again before sleeping, with a new process.
func TestSleepLocksAgainWhileTheReleasedVisualHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, next := newVisualRig(t), newVisualRig(t)
		launcher := portsmocks.NewMockVisualLauncher(t)
		launcher.EXPECT().Launch(mock.Anything, mock.Anything).Return(old.session, nil).Once()
		launcher.EXPECT().Launch(mock.Anything, mock.Anything).Return(next.session, nil).Once()
		visEvents := make(chan ports.VisualEvent, 8)
		manager := visualproc.NewManager(context.Background(), launcher, visEvents, zerowrap.New(zerowrap.Config{Output: io.Discard}))

		h := newHarness(t, cfgOf(time.Hour, 0, 0, 0), func(o *Options) { o.Visual = manager })
		// The owner reads the manager's events.
		go func() {
			for {
				select {
				case ev := <-visEvents:
					h.visEv <- ev
				case <-t.Context().Done():
					return
				}
			}
		}()
		h.deadlines()
		h.sysEv <- ports.SystemLockRequested{}
		lock := (<-old.sent).(ports.VisualLock)
		old.events <- ports.LockConfirmed{Generation: lock.Generation}
		old.events <- ports.LockReleased{Generation: lock.Generation}
		synctest.Wait()
		require.False(t, h.status().Protected, "the daemon learns of the release")

		h.sysEv <- ports.SleepPreparation{Cycle: 7, Preparing: true}
		synctest.Wait()
		require.Len(t, next.sent, 1, "a new process locks")
		require.Empty(t, old.sent, "nothing more for the old one")
		for len(h.sysCmd) > 0 {
			require.NotEqual(t, ports.SystemSleepReady{Cycle: 7}, <-h.sysCmd, "sleep before the lock")
		}

		lock = (<-next.sent).(ports.VisualLock)
		next.events <- ports.LockConfirmed{Generation: lock.Generation}
		synctest.Wait()
		var ready bool
		for len(h.sysCmd) > 0 {
			ready = ready || <-h.sysCmd == ports.SystemCommand(ports.SystemSleepReady{Cycle: 7})
		}
		require.True(t, ready)

		time.Sleep(time.Minute) // past the old grace and any restart delay
		require.Len(t, old.closed, 1, "the hung process is killed once")
		old.events <- ports.VisualExited{}
		synctest.Wait()
		require.True(t, h.status().Protected)
		require.Empty(t, next.sent, "one locker for one lock")
		require.Empty(t, next.closed)
	})
}
