package visualproc

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	portsmocks "bnema.dev/neferafk/internal/mocks/ports"
	"bnema.dev/neferafk/internal/ports"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// A relock can reuse the generation of the released lock.
var relock = ports.VisualLock{Generation: 1, Auth: ports.AuthBootstrap{Generation: 1}}

type released struct {
	*rig
	old    *portsmocks.MockVisualSession
	events chan ports.VisualEvent
	killed chan struct{} // closed by the first Close of old
}

// releaseLock locks, then has the visual report the release without exiting.
func releaseLock(t *testing.T) *released {
	t.Helper()
	r := &released{rig: newRig(t), killed: make(chan struct{})}
	r.old, r.events = newSession(t)
	r.launcher.EXPECT().Launch(mock.Anything, mock.Anything).Return(r.old, nil).Once()
	r.old.EXPECT().Send(mock.Anything).Return(nil).Once() // only the first lock
	r.old.EXPECT().Close().RunAndReturn(func() error { close(r.killed); return nil }).Once()
	require.NoError(t, r.m.Lock(context.Background(), relock))
	r.events <- ports.LockReleased{Generation: 1}
	require.Equal(t, ports.LockReleased{Generation: 1}, <-r.out)
	return r
}

func (r *released) requireAlive(t *testing.T) {
	t.Helper()
	synctest.Wait()
	select {
	case <-r.killed:
		t.Fatal("killed")
	default:
	}
}

func (r *released) requireKilled(t *testing.T) {
	t.Helper()
	select {
	case <-r.killed:
	default:
		t.Fatal("released visual still running")
	}
}

// replace expects one new visual that receives one command.
func (r *released) replace(t *testing.T) (*portsmocks.MockVisualSession, chan ports.VisualEvent) {
	s, ev := newSession(t)
	r.launcher.EXPECT().Launch(mock.Anything, mock.Anything).Return(s, nil).Once()
	s.EXPECT().Send(mock.Anything).Return(nil).Once()
	return s, ev
}

func TestReleasedVisualGetsAGraceThenIsKilled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := releaseLock(t)
		time.Sleep(2*time.Second - time.Millisecond)
		r.requireAlive(t)
		time.Sleep(time.Millisecond)
		synctest.Wait()
		r.requireKilled(t)
		require.NoError(t, r.m.Close())
	})
}

func TestLockDuringTheGraceGoesToANewVisual(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := releaseLock(t)
		s, ev := r.replace(t)
		s.EXPECT().Close().Return(nil).Once()

		require.NoError(t, r.m.Lock(context.Background(), relock))
		require.NoError(t, r.m.Lock(context.Background(), relock)) // one locker per lock

		// The old process says more: none of it reaches the new lock.
		for _, late := range []ports.VisualEvent{
			ports.LockConfirmed{Generation: 1},
			ports.PowerRequested{Generation: 1, Action: ports.PowerOff},
			ports.LockReleased{Generation: 1},
			ports.VisualExited{Err: errors.New("crash")},
		} {
			r.events <- late
		}
		synctest.Wait()
		require.Empty(t, r.out)
		r.requireKilled(t) // it exited: cleaned up without waiting for the grace

		ev <- ports.LockConfirmed{Generation: 1}
		require.Equal(t, ports.LockConfirmed{Generation: 1}, <-r.out)
		time.Sleep(2 * releaseGrace) // the old grace must not touch the new visual
		require.NoError(t, r.m.Lock(context.Background(), relock))
		require.NoError(t, r.m.Close())
	})
}

func TestFadeAfterAReleaseNeverReachesTheOldVisual(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := releaseLock(t)
		require.NoError(t, r.m.Fade(context.Background(), ports.VisualFade{})) // reveal: nothing spawns
		s, _ := r.replace(t)
		s.EXPECT().Close().Return(nil).Once()
		require.NoError(t, r.m.Fade(context.Background(), ports.VisualFade{Black: true}))
		require.NoError(t, r.m.Close())
	})
}

// A daemon that stops during the grace leaves no released visual behind,
// whether it closes or detaches.
func TestShutdownDuringTheGraceKillsTheReleasedVisual(t *testing.T) {
	for name, stop := range map[string]func(*Manager) error{"close": (*Manager).Close, "detach": (*Manager).Detach} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := releaseLock(t)
				start := time.Now()
				require.NoError(t, stop(r.m))
				require.Zero(t, time.Since(start), "waited for the grace")
				r.requireKilled(t) // before stop returned
			})
		})
	}
}

func TestDetachDuringTheGraceLeavesTheNewLockRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := releaseLock(t)
		s, _ := r.replace(t)
		s.EXPECT().Detach().Return(nil).Once() // strict: never Close
		require.NoError(t, r.m.Lock(context.Background(), relock))
		require.NoError(t, r.m.Detach())
		r.requireKilled(t)
	})
}

// A real child that reports the release, then ignores SIGTERM and the closing
// of its command pipe.
func TestReleasedVisualThatWillNotStopIsKilled(t *testing.T) {
	var child ports.VisualSession
	l := portsmocks.NewMockVisualLauncher(t)
	l.EXPECT().Launch(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, sp ports.VisualSpawn) (ports.VisualSession, error) {
		s, err := launcher("stubborn").Launch(ctx, sp)
		child = s
		return s, err
	}).Once()
	r := newRig(t)
	r.m = NewManager(context.Background(), l, r.out, testLogger())
	r.m.grace = 50 * time.Millisecond
	require.NoError(t, r.m.Lock(context.Background(), relock))
	require.Equal(t, ports.LockReleased{Generation: 1}, <-r.out)
	pid := child.(*session).cmd.Process.Pid
	select {
	case <-child.(*session).exited:
	case <-time.After(10 * time.Second):
		_ = child.Close()
		t.Fatalf("visual %d was not killed", pid)
	}
	require.NoError(t, r.m.Close())
}
