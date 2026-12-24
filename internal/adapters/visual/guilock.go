package visual

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode/utf8"

	"bnema.dev/libnefer/gui"
	"bnema.dev/libnefer/wayland"
	"bnema.dev/neferafk/internal/ports"
)

// errLockFinished reports that the compositor refused the session lock or
// ended it (ext_session_lock_v1.finished). The lock never unlocks in response.
var errLockFinished = errors.New("session lock finished by the compositor")

// lockStatus is the authentication state shown under the input.
type lockStatus uint8

const (
	lockIdle   lockStatus = iota // ready for input
	lockBusy                     // an attempt is being verified
	lockFailed                   // the last attempt was rejected
)

// lockState is what the lock view may know: never the secret itself.
type lockState struct {
	Mask   int        // typed code points, for a mask of that many dots
	Status lockStatus // latest value received on lockConfig.Status
	Caps   bool       // Caps Lock is on
	Hold   float64    // hold-to-confirm progress in (0,1]; 0 when not held

	Failures int       // rejected submissions since this lock started
	LockedAt time.Time // when the compositor confirmed the lock; zero before

	Ctrl      bool // Ctrl alone is held once locked: LockedAt replaces the date
	PowerHelp bool // Ctrl is set and the power shortcuts are on
}

// lockConfig wires the session lock to its caller. Every callback runs on the
// lock's owner goroutine.
type lockConfig struct {
	// View builds the lock content. It shows on every output, or only on
	// Output while that output is covered; other outputs then show black.
	View func(*gui.Frame, lockState)
	// Output binds the lock content to one output name; empty for all.
	Output string
	// OnLocked runs once when the compositor confirms the lock.
	OnLocked func()
	// OnOutputError reports an output added after the lock was acquired that
	// could not be covered; the compositor keeps it black.
	OnOutputError func(output string, err error)
	// OnError reports an event failure that does not end the lock (cursor,
	// key repeat, one bad format entry...). Keyboard setup failures end the
	// run instead: the caller starts a new lock connection while the session
	// stays locked.
	OnError func(err error)
	// OnSubmit runs when Enter is pressed after locked with a non-empty
	// secret. It must not block. secret is wiped right after it returns.
	OnSubmit func(secret []byte)
	// OnUnlocked runs once the compositor has processed the unlock, before
	// anything is freed. It must not block.
	OnUnlocked func()
	// Unlock, when it receives a value, unlocks the session once locked. It
	// is the only unlock path. Closing it is not a request.
	Unlock <-chan struct{}
	// Status delivers the state shown as lockState.Status.
	Status <-chan lockStatus
	// Wake requests a redraw.
	Wake <-chan struct{}
	// PowerActions enables the power shortcuts once locked: Ctrl+F1
	// suspends, a 1s hold of Ctrl+F2 reboots, of Ctrl+F3 powers off.
	PowerActions bool
	// OnPower requests a power action. It must not block.
	OnPower func(ports.PowerAction)
}

// Keys handled outside the secret buffer (xkb keysyms).
const (
	keysymReturn  = 0xff0d
	keysymKPEnter = 0xff8d
	keysymEscape  = 0xff1b
	keysymU       = 0x75
	keysymUpperU  = 0x55 // with Shift or Caps Lock
)

// lockSecretMax bounds the typed secret in code points. The buffer drops a
// key whose text would pass its capacity; the margin over a frame (one key
// yields at most a few code points) means a secret that fits a frame never
// lost a key. Enter refuses a secret whose UTF-8 bytes do not fit a frame.
const lockSecretMax = ports.AuthMaxSecret + utf8.UTFMax

// guiLocker runs ext-session-lock on its own Wayland connection with
// wayland and draws with one gui renderer per output.
type guiLocker struct{}

// RunLock covers every output until an unlock requested on cfg.Unlock and
// returns nil. It returns errLockFinished (wrapped) when the compositor
// refuses or ends the lock, or the first failure. It never unlocks on failure
// or cancellation: closing the connection keeps the session locked.
func (guiLocker) RunLock(ctx context.Context, cfg lockConfig) (err error) {
	if cfg.View == nil {
		return errors.New("lock needs a view")
	}
	conn, err := wayland.Connect(ctx, "")
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	typed := wayland.NewSecretBuffer(lockSecretMax)
	l := &locker{cfg: cfg, secret: typed, initial: map[uint32]bool{}}
	l.screens = newScreens(conn)
	l.screens.onSetup = l.setupPolicy
	l.screens.onError = l.errorPolicy
	l.screens.onForget = l.screenGone
	if cfg.PowerActions {
		l.power.fire = cfg.OnPower
	}
	defer l.power.cancel()
	defer func() { err = errors.Join(err, l.finish(conn.Close)) }()
	// Lock at once, even with no output yet: outputs that appear later are
	// covered by OutputAdded, and the session is locked meanwhile.
	lock, err := conn.Lock()
	if err != nil {
		return fmt.Errorf("lock: %w", err)
	}
	l.lock = lock
	outputs := conn.Outputs()
	// A stable order keeps the first reported setup failure deterministic.
	slices.SortFunc(outputs, func(a, b wayland.Output) int { return cmp.Compare(a.Global, b.Global) })
	for _, o := range outputs {
		if err = l.cover(o); err != nil {
			return err
		}
		l.initial[o.Global] = true
	}
	l.seat = conn.Seat()
	l.seat.SetSecret(typed)
	defer l.seat.SetSecret(nil)
	var retry <-chan time.Time
	for {
		if err = l.wait(ctx, retry); err != nil {
			return err
		}
		if l.unlock && l.lock.Locked() {
			return l.release()
		}
		pending, err := l.screens.drawAll()
		if err != nil {
			return err
		}
		retry = nil
		if pending {
			retry = time.After(gpuRetry)
		}
	}
}

// release unlocks the session and reports it before anything is freed: the
// cleanup that follows waits on the GPU without a deadline.
func (l *locker) release() error {
	l.secret.Wipe()
	if err := l.lock.Unlock(); err != nil { // roundtrips: the compositor processed it
		return err
	}
	if l.cfg.OnUnlocked != nil {
		l.cfg.OnUnlocked()
	}
	return nil
}

// finish ends a run, whatever its outcome: it wipes the typed secret first,
// then disconnects and frees the screens. It never unlocks.
func (l *locker) finish(disconnect func() error) error {
	l.secret.Wipe()
	return errors.Join(disconnect(), l.screens.closeAll())
}

// sessionLock is the part of *wayland.Lock the locker drives.
type sessionLock interface {
	Locked() bool
	NewSurface(output uint32) (*wayland.Surface, error)
	Unlock() error
	Close() error
}

// secretBuffer is what the locker does with the typed secret; the seat fills
// the *wayland.SecretBuffer behind it.
type secretBuffer interface {
	Len() int
	Bytes() []byte
	Wipe()
}

type locker struct {
	*screens

	cfg       lockConfig
	lock      sessionLock
	seat      *wayland.Seat
	secret    secretBuffer
	bound     bool            // Output is covered: only it shows the lock content
	initial   map[uint32]bool // outputs present at acquisition: their failures abort
	status    lockStatus
	fails     int       // rejected submissions shown as lockState.Failures
	attempted bool      // a submission awaits its result
	at        time.Time // lock confirmation, shown as lockState.LockedAt
	unlock    bool      // requested; honoured once locked
	power     powerHold // Ctrl+F power shortcuts
	caps      bool      // Caps Lock is on, shown as lockState.Caps
	ctrl      bool      // Ctrl alone is held, for lockState.Ctrl
}

// wait blocks for one event and applies it.
func (l *locker) wait(ctx context.Context, retry <-chan time.Time) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-l.conn.Wake():
		if err := l.conn.Dispatch(l); err != nil {
			return fmt.Errorf("dispatch: %w", err)
		}
	case _, ok := <-l.cfg.Unlock:
		if ok {
			l.unlock = true
		} else {
			l.cfg.Unlock = nil // closing is not a request
		}
	case st, ok := <-l.cfg.Status:
		if ok {
			l.setStatus(st)
			l.invalidateContent()
		} else {
			l.cfg.Status = nil
		}
	case <-l.cfg.Wake:
		l.invalidateContent()
	case <-l.power.tick():
		l.power.advance(time.Now())
		l.invalidateContent()
	case <-retry:
	}
	return l.err
}

// cover creates the lock surface of an output.
func (l *locker) cover(o wayland.Output) error {
	surf, err := l.lock.NewSurface(o.Global)
	if err != nil {
		return fmt.Errorf("lock surface for output %s: %w", o.Name, err)
	}
	s := newScreen(l.conn, surf, o, false)
	s.view = func(f *gui.Frame) { l.view(f, s) }
	l.add(s)
	l.rebind()
	return nil
}

// rebind recomputes whether the configured output is covered and redraws
// every output when that changes.
func (l *locker) rebind() {
	bound := false
	if l.cfg.Output != "" {
		for _, s := range l.byID {
			bound = bound || s.name == l.cfg.Output
		}
	}
	if bound != l.bound {
		l.bound = bound
		l.invalidateAll()
	}
}

// view shows the lock content on every output, or only on the configured
// output while it is covered; the others show plain black.
func (l *locker) view(f *gui.Frame, s *screen) {
	if !l.shows(s) {
		f.Root(gui.Inline(cssBlack))
		return
	}
	l.cfg.View(f, l.state(time.Now()))
}

// state is what the view may show at now: never the secret itself.
func (l *locker) state(now time.Time) lockState {
	return lockState{Mask: l.secret.Len(), Status: l.status, Failures: l.fails, LockedAt: l.at,
		Caps: l.caps, Hold: l.power.progress(now), Ctrl: l.ctrlShown(), PowerHelp: l.powerHelp()}
}

// setStatus applies st and counts the first failure after a submission. The
// status channel drops its oldest value when full, and the lock may read
// lockFailed before it sees lockBusy: the submission itself marks the
// attempt. A failure without a submission
// (worker loss, launch failure) is not counted.
func (l *locker) setStatus(st lockStatus) {
	switch st {
	case lockFailed:
		if l.attempted {
			l.fails++
		}
		l.attempted = false
	case lockIdle:
		l.attempted = false
	}
	l.status = st
}

// shows reports whether s shows the lock content.
func (l *locker) shows(s *screen) bool { return !l.bound || s.name == l.cfg.Output }

// invalidateContent redraws the outputs that show the lock content; black
// outputs never change.
func (l *locker) invalidateContent() {
	for _, s := range l.byID {
		if l.shows(s) {
			s.invalidate()
		}
	}
}

const cssBlack = "width:100%;height:100%;background-color:#000000"

// setupPolicy: the first renderer failure on an output present at acquisition
// aborts the lock. A failure on a hotplugged output, or a rebuild after a
// feedback change, is reported and that output dropped (the compositor keeps
// it black); the lock stays.
func (l *locker) setupPolicy(s *screen, rebuild bool, err error) error {
	err = fmt.Errorf("lock render path for output %s: %w", s.name, err)
	if l.initial[s.output] && !rebuild {
		return err
	}
	if l.cfg.OnOutputError != nil {
		l.cfg.OnOutputError(s.name, err)
	}
	return nil
}

// errorPolicy ends the run when the keyboard cannot work, as nobody could
// type the secret; other event failures are reported and the lock goes on.
func (l *locker) errorPolicy(err error) error {
	if errors.Is(err, wayland.ErrKeyboard) {
		return err
	}
	if l.cfg.OnError != nil {
		l.cfg.OnError(err)
	}
	return nil
}

// Configure, FeedbackDone and OutputRemoved may drop a screen.
func (l *locker) Configure(id wayland.SurfaceID, w, h int32) {
	l.screens.Configure(id, w, h)
	l.rebind()
}

func (l *locker) FeedbackDone(id wayland.SurfaceID) {
	l.screens.FeedbackDone(id)
	l.rebind()
}

func (l *locker) OutputRemoved(global uint32) {
	l.screens.OutputRemoved(global)
	delete(l.initial, global)
	l.rebind()
}

// OutputAdded covers an output that appeared after the lock was requested.
func (l *locker) OutputAdded(o *wayland.Output) {
	if l.lock == nil || l.err != nil || l.covers(o.Global) {
		return
	}
	if err := l.cover(*o); err != nil && l.cfg.OnOutputError != nil {
		l.cfg.OnOutputError(o.Name, err)
	}
}

// Locked confirms the lock, unless the run already failed in the same batch
// of events: it is about to return that error.
func (l *locker) Locked() {
	if l.err != nil {
		return
	}
	l.at = time.Now()
	l.invalidateContent()
	if l.cfg.OnLocked != nil {
		l.cfg.OnLocked()
	}
}

func (l *locker) LockFinished() {
	l.power.cancel()
	l.fail(errors.Join(errLockFinished, l.lock.Close()))
}

// SecretChanged redraws the mask. The secret buffer belongs to the seat, so
// typing works whichever lock surface has keyboard focus.
func (l *locker) SecretChanged(int) { l.invalidateContent() }

// Key first lets the power shortcuts see every event (presses, releases,
// repeats and secret keys) so a hold can be cancelled. Then it handles the
// keys that are not secret text: Enter submits, Escape and Ctrl+U clear.
// Before locked, Enter only clears.
func (l *locker) Key(ev *wayland.KeyEvent) {
	if l.lock != nil && l.power.keyEvent(ev, l.lock.Locked()) {
		l.invalidateContent()
	}
	if ev.Secret || !ev.Pressed || ev.Repeat || l.lock == nil {
		return
	}
	switch {
	case ev.Keysym == keysymReturn || ev.Keysym == keysymKPEnter:
		defer l.clearSecret() // even if OnSubmit panics
		switch {
		case !l.lock.Locked() || l.cfg.OnSubmit == nil || l.secret.Len() == 0:
		case len(l.secret.Bytes()) > ports.AuthMaxSecret:
			l.refuseOversized()
		default:
			l.submit()
		}
	case ev.Keysym == keysymEscape, (ev.Keysym == keysymU || ev.Keysym == keysymUpperU) && ev.Modifiers&wayland.ModCtrl != 0:
		l.clearSecret()
	}
}

// ctrlShown reports whether Ctrl alone is held once the lock is confirmed.
func (l *locker) ctrlShown() bool { return l.ctrl && !l.at.IsZero() }

// powerHelp reports whether the hint shows the power shortcuts.
func (l *locker) powerHelp() bool { return l.ctrlShown() && l.cfg.PowerActions }

// ModifiersChanged tracks Caps Lock for the indicator bar and Ctrl for the
// lock time and power shortcut help, and cancels a power hold once Ctrl is
// no longer held.
func (l *locker) ModifiersChanged(mods wayland.Modifiers) {
	redraw := false
	if caps := mods&wayland.ModCapsLock != 0; caps != l.caps {
		l.caps = caps
		redraw = true
	}
	held := ctrlAlone(mods)
	if held != l.ctrl {
		l.ctrl = held
		redraw = redraw || !l.at.IsZero()
	}
	// Ctrl held when the lock gained focus yields no Control release event.
	if mods&wayland.ModCtrl == 0 && l.power.cancel() {
		redraw = true
	}
	if redraw {
		l.invalidateContent()
	}
}

// screenGone cancels a power hold when a lock surface closes: wayland
// then drops the held keys without a release or focus event, so the held
// F key would otherwise fire at the end of the hold.
func (l *locker) screenGone() {
	if l.power.cancel() {
		l.invalidateContent()
	}
}

// KeyboardFocus cancels a power hold when the lock loses the keyboard.
func (l *locker) KeyboardFocus(_ wayland.SurfaceID, focused bool) {
	if !focused && l.power.cancel() {
		l.invalidateContent()
	}
}

// refuseOversized refuses a secret too long to verify like a wrong one. A
// running or pending attempt keeps its status and is counted when it fails.
func (l *locker) refuseOversized() {
	if l.status != lockBusy && !l.attempted {
		l.fails++
		l.status = lockFailed
	}
}

// submit hands the secret to OnSubmit and marks an attempt for the
// failure counter.
func (l *locker) submit() {
	l.attempted = true
	l.cfg.OnSubmit(l.secret.Bytes())
}

func (l *locker) clearSecret() {
	l.secret.Wipe()
	l.invalidateContent()
}
