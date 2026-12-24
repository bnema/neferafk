package visualproc

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"bnema.dev/neferafk/internal/ports"
	"bnema.dev/zerowrap"
)

// releaseGrace is how long a visual that released its lock has to exit.
const releaseGrace = 2 * time.Second

type live struct {
	session ports.VisualSession
	exited  atomic.Bool
	lockGen atomic.Uint64 // generation the visual was last asked to lock
	// released: the visual reported LockReleased. It gets no further command
	// and its forwarding goroutine owns the session from then on.
	released atomic.Bool
}

// Manager implements ports.Visual over a VisualLauncher. Fade/Lock/Close/Detach
// are called from the policy owner goroutine only; forwarding goroutines touch
// just the atomic flags, the event channel and the session of a released
// visual. The visual is spawned lazily and never asked to unlock: there is no
// such command.
//
// A visual that released its lock is left to exit: it may still be freeing GPU
// objects, which can hang. The next command goes to a new process, nothing more
// of the old one is forwarded, and it is killed after a grace period, or at
// once on Close and Detach.
type Manager struct {
	ctx      context.Context
	cancel   context.CancelFunc
	launcher ports.VisualLauncher
	out      chan<- ports.VisualEvent
	log      zerowrap.Logger
	cur      *live
	grace    time.Duration
	forwards sync.WaitGroup
}

func NewManager(ctx context.Context, launcher ports.VisualLauncher, out chan<- ports.VisualEvent, log zerowrap.Logger) *Manager {
	ctx, cancel := context.WithCancel(ctx)
	return &Manager{ctx: ctx, cancel: cancel, launcher: launcher, out: out, log: log.WithField("component", "visual"), grace: releaseGrace}
}

// current returns the running session or launches one when spawn is true.
func (m *Manager) current(ctx context.Context, spawn bool, sp ports.VisualSpawn) (*live, error) {
	if m.cur != nil && m.cur.released.Load() {
		m.cur = nil // forward closes it
	}
	if m.cur != nil && m.cur.exited.Load() {
		if err := m.cur.session.Close(); err != nil {
			m.log.Warn().Err(err).Msg("closing exited visual session")
		}
		m.cur = nil
	}
	if m.cur != nil || !spawn {
		return m.cur, nil
	}
	s, err := m.launcher.Launch(ctx, sp)
	if err != nil {
		return nil, err
	}
	l := &live{session: s}
	m.cur = l
	m.forwards.Go(func() { m.forward(l) })
	m.log.Info().Msg("visual process spawned")
	return l, nil
}

// forward relays child events. The exited flag is set before the terminal
// event is delivered, so a handler reacting to VisualExited already observes it.
func (m *Manager) forward(l *live) {
	events := l.session.Events()
	for {
		var ev ports.VisualEvent
		var ok bool
		select {
		case ev, ok = <-events:
		case <-m.ctx.Done():
			return
		}
		if !ok {
			l.exited.Store(true)
			return
		}
		switch ev.(type) {
		case ports.VisualExited:
			l.exited.Store(true)
		case ports.LockReleased:
			// Set before the delivery: a lock asked for in response must not
			// reach this process.
			l.released.Store(true)
			m.retire(l, ev)
			return
		}
		select {
		case m.out <- ev:
		case <-m.ctx.Done():
			return
		}
	}
}

// retire delivers the release, then waits for the released visual to exit and
// kills it after the grace period or when the manager ends. Its further events
// are dropped: they are about a lock that is over, whose generation the next
// lock may reuse.
func (m *Manager) retire(l *live, release ports.VisualEvent) {
	defer func() {
		if err := l.session.Close(); err != nil {
			m.log.Warn().Err(err).Msg("closing released visual session")
		}
	}()
	grace := time.NewTimer(m.grace)
	defer grace.Stop()
	out := m.out
	events := l.session.Events()
	for {
		select {
		case out <- release:
			out = nil // delivered once
		case ev, ok := <-events:
			if _, exit := ev.(ports.VisualExited); exit || !ok {
				l.exited.Store(true)
				events = nil
				if out == nil {
					return
				}
			}
		case <-grace.C:
			if !l.exited.Load() {
				m.log.Warn().Dur("grace", m.grace).Msg("released visual still running; killing it")
			}
			if out != nil { // the owner still has to learn of the release
				select {
				case out <- release:
				case <-m.ctx.Done():
				}
			}
			return
		case <-m.ctx.Done():
			return
		}
	}
}

// send retries once on a fresh process when the current one died between the
// liveness check and the write.
func (m *Manager) send(ctx context.Context, spawn bool, sp ports.VisualSpawn, cmd ports.VisualCommand, mark func(*live)) error {
	for attempt := 0; attempt < 2; attempt++ {
		l, err := m.current(ctx, spawn, sp)
		if err != nil || l == nil {
			return err
		}
		if err = l.session.Send(cmd); err == nil {
			if mark != nil {
				mark(l)
			}
			return nil
		}
		l.exited.Store(true)
	}
	return errors.New("visual unreachable")
}

func (m *Manager) Fade(ctx context.Context, req ports.VisualFade) error {
	// Reveal never spawns a process.
	return m.send(ctx, req.Black, req.Spawn, req, nil)
}

func (m *Manager) Lock(ctx context.Context, req ports.VisualLock) error {
	defer clear(req.Auth.EnvPIN)
	if m.cur != nil && !m.cur.exited.Load() && !m.cur.released.Load() && m.cur.lockGen.Load() == uint64(req.Generation) {
		return nil
	}
	return m.send(ctx, true, req.Spawn, req, func(l *live) { l.lockGen.Store(uint64(req.Generation)) })
}

// stop ends the forwarding goroutines: released visuals are dead when it
// returns.
func (m *Manager) stop() {
	m.cancel()
	m.forwards.Wait()
}

func (m *Manager) Close() error {
	defer m.stop()
	if m.cur == nil || m.cur.released.Load() {
		return nil
	}
	err := m.cur.session.Close()
	m.cur = nil
	return err
}

func (m *Manager) Detach() error {
	defer m.stop()
	if m.cur == nil || m.cur.released.Load() {
		return nil
	}
	err := m.cur.session.Detach()
	m.cur = nil
	return err
}

var _ ports.Visual = (*Manager)(nil)
