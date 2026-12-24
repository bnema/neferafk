package visual

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"bnema.dev/libnefer/gui"
	"bnema.dev/neferafk/internal/adapters/visualproc"
	"bnema.dev/neferafk/internal/ports"
	"bnema.dev/zerowrap"
)

// cleanupGrace is how long the process outlives a released lock while its
// surfaces and GPU objects are freed.
const cleanupGrace = 2 * time.Second

var errLockWithoutAuth = errors.New("session lock ended without authentication success")

// lockRunner is the session-lock seam over guiLocker.
type lockRunner interface {
	RunLock(ctx context.Context, cfg lockConfig) error
}

// Config wires the visual process: fd 3 commands in, fd 4 events out.
type Config struct {
	Commands   io.Reader
	Events     io.Writer
	Executable string // neferafk binary that hosts `auth-worker`
	Log        zerowrap.Logger
}

// Run serves the daemon until the lock was released, a reveal finished, or the
// command pipe closed with nothing held. It returns nil for those exits.
func Run(ctx context.Context, cfg Config) error {
	s := &session{
		log: cfg.Log.WithField("component", "visual"), cmds: cfg.Commands, events: cfg.Events,
		locker: guiLocker{}, fader: guiFader{log: cfg.Log.WithField("component", "visual-fade")}, launcher: execLauncher{exe: cfg.Executable},
	}
	return s.run(ctx)
}

// ExecutablePath is the running binary, for spawning the auth worker.
func ExecutablePath() (string, error) { return os.Executable() }

type session struct {
	log      zerowrap.Logger
	cmds     io.Reader
	events   io.Writer
	locker   lockRunner
	fader    fadeRunner
	launcher workerLauncher
}

type cmdMsg struct {
	cmd ports.VisualCommand
	err error
}

type fadeRun struct {
	m      *fadeModel
	cancel context.CancelFunc
	done   chan error
}

type lockRun struct {
	gen      ports.Generation
	boot     ports.AuthBootstrap
	ctl      *authController
	cancel   context.CancelFunc
	done     chan error    // RunLock result
	authDone chan struct{} // auth controller stopped and worker killed
	locked   chan struct{}
	power    chan ports.PowerAction // OnPower requests, written out by run
	released chan struct{}          // the compositor processed the unlock
	reported bool                   // LockReleased was written
}

func (s *session) readCommands(ctx context.Context, out chan<- cmdMsg) {
	for {
		c, err := visualproc.ReadCommand(s.cmds)
		select {
		case out <- cmdMsg{cmd: c, err: err}:
		case <-ctx.Done():
			wipeCommand(c)
			return
		}
		if err != nil {
			return
		}
	}
}

func wipeCommand(c ports.VisualCommand) {
	if l, ok := c.(ports.VisualLock); ok {
		clear(l.Auth.EnvPIN)
	}
}

// run is the owner loop: it alone holds the fade and lock state.
func (s *session) run(ctx context.Context) error {
	rctx, stop := context.WithCancel(ctx)
	defer stop()
	cmdCh := make(chan cmdMsg)
	go s.readCommands(rctx, cmdCh)
	cmdC := (<-chan cmdMsg)(cmdCh)
	var fd *fadeRun
	var lk *lockRun
	// The fade frees GPU objects when it ends, which can hang: exiting waits
	// for it, but not for ever. Once released, exitBy bounds everything.
	var exitBy time.Time
	defer func() {
		if fd == nil {
			return
		}
		fd.cancel()
		wait := cleanupGrace
		if !exitBy.IsZero() {
			wait = time.Until(exitBy)
		}
		select {
		case <-fd.done:
		case <-time.After(wait):
		}
	}()
	// confirm writes LockConfirmed. The fade only gets cancelled: waiting for
	// it here would hold up the report of the release.
	confirm := func() {
		lk.locked = nil
		if err := visualproc.WriteEvent(s.events, ports.LockConfirmed{Generation: lk.gen}); err != nil {
			s.log.Warn().Err(err).Msg("lock confirmation not delivered")
		}
		if fd != nil {
			fd.cancel()
		}
	}
	var expired <-chan time.Time // ends the cleanup after a release
	// report writes LockReleased, once, for an unlock that the authentication
	// worker's success allowed, and starts the exit deadline.
	report := func() {
		if lk.reported || !lk.ctl.succeeded.Load() {
			return
		}
		// The daemon ignores the release of a lock it did not see confirmed.
		select {
		case <-lk.locked:
			confirm()
		default:
		}
		lk.reported = true
		exitBy, expired = time.Now().Add(cleanupGrace), time.After(cleanupGrace)
		if err := visualproc.WriteEvent(s.events, ports.LockReleased{Generation: lk.gen}); err != nil {
			s.log.Warn().Err(err).Msg("lock release not delivered")
		}
	}
	for {
		var lockDone <-chan error
		var lockedC <-chan struct{}
		var fadeDone <-chan error
		var powerC <-chan ports.PowerAction
		var releasedC <-chan struct{}
		sig := ctx.Done()
		if lk != nil {
			// A held lock ignores termination requests: only unlock ends it.
			lockDone, lockedC, powerC, releasedC, sig = lk.done, lk.locked, lk.power, lk.released, nil
		}
		if fd != nil {
			fadeDone = fd.done
		}
		select {
		case <-sig:
			return nil
		case m := <-cmdC:
			if m.err != nil {
				cmdC = nil
				s.log.Info().Msg("daemon command pipe closed")
				if lk == nil {
					return nil // fade-only: nothing left to protect
				}
				continue // daemon gone: the lock and its auth UI stay up
			}
			switch c := m.cmd.(type) {
			case ports.VisualFade:
				switch {
				case fd != nil:
					if !c.Black || lk == nil {
						fd.m.send(fadeCmd{black: c.Black, dur: c.Duration})
					}
				case lk != nil:
					// lock surfaces already cover (or will cover) the screen
				case !c.Black:
					return nil // nothing to reveal
				default:
					fd = s.startFade(ctx)
					fd.m.send(fadeCmd{black: true, dur: c.Duration})
				}
			case ports.VisualLock:
				if lk != nil && lk.reported {
					// A daemon that missed the release, such as an older
					// one: only a new process can lock again.
					clear(c.Auth.EnvPIN)
					s.log.Warn().Msg("lock requested after the release; exiting")
					lk.end()
					exitBy = time.Now()
					return nil
				}
				if lk != nil {
					if lk.gen != c.Generation {
						s.log.Warn().Msg("lock for another generation ignored")
					}
					clear(c.Auth.EnvPIN)
					continue
				}
				lk = s.startLock(ctx, c)
			}
		case <-lockedC:
			confirm()
		case <-releasedC:
			report()
		case <-expired:
			// The session is open and the daemon knows it. Exiting frees what
			// the cleanup could not.
			s.log.Warn().Dur("grace", cleanupGrace).Msg("cleanup after the unlock did not finish; exiting")
			lk.end()
			return nil
		case a := <-powerC:
			if err := visualproc.WriteEvent(s.events, ports.PowerRequested{Generation: lk.gen, Action: a}); err != nil {
				s.log.Warn().Err(err).Msg("power request not delivered")
			}
		case err := <-fadeDone:
			fd = nil
			if err != nil && !errors.Is(err, context.Canceled) {
				s.log.Error().Err(err).Msg("fade failed")
				if lk == nil {
					return err
				}
				continue
			}
			if lk == nil {
				return nil // reveal finished
			}
		case err := <-lockDone:
			select {
			case <-releasedC: // unlocked, and RunLock already returned
				report()
			default:
			}
			lk.end()
			released := lk.reported
			lk = nil
			if released {
				if err != nil {
					s.log.Warn().Err(err).Msg("cleanup after the unlock failed")
				}
				return nil
			}
			if err != nil {
				s.log.Error().Err(err).Msg("session lock ended without unlock")
				return err
			}
			// RunLock returning nil is not an authorization: only an unlock
			// after the worker's AuthSuccess releases the lock.
			s.log.Error().Msg("session lock ended without authentication success")
			return errLockWithoutAuth
		}
	}
}

// end stops the authentication and wipes what it held.
func (lk *lockRun) end() {
	lk.cancel()
	<-lk.authDone
	// The UI may have queued a submission after the controller left.
	lk.ctl.drainSubmits()
	clear(lk.boot.EnvPIN)
}

func (s *session) startFade(ctx context.Context) *fadeRun {
	fctx, cancel := context.WithCancel(ctx)
	f := &fadeRun{m: newFadeModel(), cancel: cancel, done: make(chan error, 1)}
	go func() { f.done <- s.fader.RunFade(fctx, f.m) }()
	return f
}

// startLock runs the session lock with the lock view and a private auth controller. The
// lock context is detached from process signals: it ends only with RunLock.
func (s *session) startLock(ctx context.Context, c ports.VisualLock) *lockRun {
	lctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	ctl := newAuthController(s.log, s.launcher, c.Auth, workerTimeout)
	l := &lockRun{
		gen: c.Generation, boot: c.Auth, ctl: ctl, cancel: cancel,
		done: make(chan error, 1), authDone: make(chan struct{}), locked: make(chan struct{}, 1),
		power: make(chan ports.PowerAction, 1), released: make(chan struct{}, 1),
	}
	go func() { defer close(l.authDone); ctl.run(lctx) }()
	go clockWake(lctx.Done(), ctl.wake)
	lcfg := newLockConfig(s.log, ctl, l.locked)
	lcfg.Output = c.Output
	lcfg.PowerActions = c.PowerActions
	lcfg.OnUnlocked = func() { l.released <- struct{}{} } // cap 1, sent once
	lcfg.OnPower = func(a ports.PowerAction) {
		select {
		case l.power <- a:
		default: // one request is already pending
		}
	}
	go func() { l.done <- s.locker.RunLock(lctx, lcfg) }()
	return l
}

// newLockConfig wires the lock loop to the auth controller. OnSubmit only
// copies the secret; the controller wipes the copy after writing it.
func newLockConfig(log zerowrap.Logger, ctl *authController, locked chan<- struct{}) lockConfig {
	log = log.WithField("component", "visual-lock")
	return lockConfig{
		View: func(f *gui.Frame, st lockState) {
			lockView(f, st, promptKind(ctl.prompt.Load()), time.Now())
		},
		OnLocked: func() {
			select {
			case locked <- struct{}{}:
			default:
			}
		},
		OnOutputError: func(output string, err error) {
			// A hotplugged output we could not cover; the compositor keeps it
			// black. Only the output name and the error are logged.
			log.Warn().Err(err).Str("output", output).Msg("lock surface not created for output")
		},
		OnError: func(err error) {
			// An event failure that leaves the keyboard usable. Messages
			// come from wayland and never carry typed input.
			log.Warn().Err(err).Msg("lock event failed")
		},
		OnSubmit: ctl.submit,
		Unlock:   ctl.unlock,
		Status:   ctl.status,
		Wake:     ctl.wake,
	}
}
