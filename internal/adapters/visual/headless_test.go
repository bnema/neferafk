package visual

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bnema.dev/libnefer/gui"
	"github.com/stretchr/testify/require"
)

// The headless tests run the real lock and fade loops against a NeferWL
// session of their own, with two virtual outputs and a private runtime
// directory. They are skipped unless NEFERAFK_HEADLESS names the neferwl
// binary (`make e2e`), and they only ever connect to that session:
// WAYLAND_DISPLAY is its absolute socket path and every command passes -s.
// Never point them at a real session.
//
// NeferWL refuses input while locked, so nothing types here: secret entry and
// submission are covered by the unit tests of locker.Key.

var headlessEnvDrop = []string{"DISPLAY=", "WAYLAND_DISPLAY=", "WAYLAND_SOCKET=", "NOTIFY_SOCKET=", "DBUS_SESSION_BUS_ADDRESS=",
	"XDG_RUNTIME_DIR=", "XDG_CONFIG_HOME=", "XDG_DATA_HOME=", "XDG_STATE_HOME=", "XDG_SESSION_", "XDG_VTNR=", "XDG_SEAT=",
	"XDG_CURRENT_DESKTOP=", "NIRI_SOCKET=", "SWAYSOCK=", "HYPRLAND_INSTANCE_SIGNATURE=", "NEFERWL_"}

const headlessTimeout = 20 * time.Second

type headless struct {
	bin, id string
	env     []string
}

// run runs one neferwl command of this session's environment.
func (h *headless) run(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), headlessTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.bin, args...)
	cmd.Env = h.env
	return cmd.Output()
}

type controlReply struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
	Shots []struct {
		Path string `json:"path"`
	} `json:"shots"`
}

// control runs a control command against this session and returns its reply,
// whether the compositor accepted it or not.
func (h *headless) control(t *testing.T, args ...string) controlReply {
	t.Helper()
	out, runErr := h.run(append([]string{"-s", h.id}, args...)...)
	var r controlReply
	require.NoError(t, json.Unmarshal(out, &r), "neferwl %v: %v: %s", args, runErr, out)
	return r
}

// requireUnlocked and requireLocked ask the compositor, not the locker.
func (h *headless) requireUnlocked(t *testing.T) {
	t.Helper()
	r := h.control(t, "do", "none")
	require.True(t, r.OK, "session is not usable: %q", r.Error)
}

func (h *headless) requireLocked(t *testing.T) {
	t.Helper()
	r := h.control(t, "do", "none")
	require.False(t, r.OK)
	require.Equal(t, "locked", r.Error)
}

// startHeadless creates a session, points WAYLAND_DISPLAY at it for this test
// and removes it when the test ends.
func startHeadless(t *testing.T) *headless {
	t.Helper()
	name := os.Getenv("NEFERAFK_HEADLESS")
	if name == "" {
		t.Skip("set NEFERAFK_HEADLESS to a NeferWL binary, or run make e2e")
	}
	bin, err := exec.LookPath(name)
	require.NoError(t, err, "NEFERAFK_HEADLESS")
	bin, err = filepath.Abs(bin)
	require.NoError(t, err)
	// Not t.TempDir: its long path would not fit in a unix socket address.
	root, err := os.MkdirTemp("", "afk-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(root)) })

	h := &headless{bin: bin, id: fmt.Sprintf("afk-%d-%x", os.Getpid(), time.Now().UnixNano()&0xffffff)}
next:
	for _, e := range os.Environ() {
		for _, p := range headlessEnvDrop {
			if strings.HasPrefix(e, p) {
				continue next
			}
		}
		h.env = append(h.env, e)
	}
	for dir, variable := range map[string]string{"run": "XDG_RUNTIME_DIR", "config": "XDG_CONFIG_HOME", "data": "XDG_DATA_HOME", "state": "XDG_STATE_HOME"} {
		require.NoError(t, os.Mkdir(filepath.Join(root, dir), 0o700))
		h.env = append(h.env, variable+"="+filepath.Join(root, dir))
	}
	config := filepath.Join(root, "neferwl.conf")
	require.NoError(t, os.WriteFile(config, []byte("animations = off\n"), 0o600))

	// Registered before the session exists, so that no failure below skips it.
	created := false
	t.Cleanup(func() {
		if out, err := h.run("session", "rm", h.id); err != nil && created {
			t.Errorf("remove session %s: %v: %s", h.id, err, out)
		}
	})
	out, err := h.run("session", "new", "--id", h.id, "--size", "640x480,320x240", "--ttl", "2m", "--config", config,
		"--start-timeout", "15s", // under the limit of run: NeferWL stops a slow start itself
		"--", "--no-terminal", "--no-xwayland")
	require.NoError(t, err, "session new: %s", exitOutput(err))
	created = true
	var ready struct {
		ID      string `json:"id"`
		Wayland string `json:"wayland"`
	}
	require.NoError(t, json.Unmarshal(out, &ready), "readiness: %s", out)
	require.Equal(t, h.id, ready.ID)
	require.NotEmpty(t, ready.Wayland, "session without a Wayland display: %s", out)
	socket := filepath.Join(root, "run", filepath.Base(ready.Wayland))
	info, err := os.Stat(socket)
	require.NoError(t, err, "session display is not in its own runtime directory")
	require.NotZero(t, info.Mode()&os.ModeSocket)
	t.Setenv("WAYLAND_DISPLAY", socket) // absolute: XDG_RUNTIME_DIR is not used
	t.Setenv("WAYLAND_SOCKET", "")
	h.requireUnlocked(t)
	return h
}

func exitOutput(err error) string {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return string(exit.Stderr)
	}
	return ""
}

// headlessLock is one running guiLocker.
type headlessLock struct {
	locked   chan struct{}
	drawn    chan [2]int // logical size of each output, on its first frame
	problems chan string
	unlock   chan struct{}
	unlocked chan struct{}
	done     chan error
	cancel   context.CancelFunc
}

func runHeadlessLock(t *testing.T) *headlessLock {
	t.Helper()
	l := &headlessLock{
		locked: make(chan struct{}, 1), drawn: make(chan [2]int, 8), problems: make(chan string, 8),
		unlock: make(chan struct{}, 1), unlocked: make(chan struct{}, 1), done: make(chan error, 1),
	}
	problem := func(s string) {
		select {
		case l.problems <- s:
		default:
		}
	}
	seen := map[[2]int]bool{} // owner goroutine only
	cfg := lockConfig{
		View: func(f *gui.Frame, st lockState) {
			w, h := f.Size()
			if size := [2]int{int(w), int(h)}; !seen[size] {
				seen[size] = true
				l.drawn <- size
			}
			lockView(f, st, promptPassword, time.Now())
		},
		OnLocked:      func() { l.locked <- struct{}{} },
		OnUnlocked:    func() { l.unlocked <- struct{}{} },
		OnSubmit:      func([]byte) { problem("a secret was submitted") },
		OnOutputError: func(output string, err error) { problem(output + ": " + err.Error()) },
		OnError:       func(err error) { problem(err.Error()) },
		Unlock:        l.unlock,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	l.cancel = cancel
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		l.done <- guiLocker{}.RunLock(ctx, cfg)
	}()
	// Runs before the session is removed (cleanups run in reverse order), so
	// the lock goroutine has returned before the test ends, even on failure.
	t.Cleanup(func() {
		cancel()
		select {
		case <-ended:
		case <-time.After(headlessTimeout):
			t.Error("lock did not return")
		}
	})
	return l
}

// waitDrawn waits for a lock frame on outputs of all these sizes.
func (l *headlessLock) waitDrawn(t *testing.T, sizes ...[2]int) {
	t.Helper()
	want := map[[2]int]bool{}
	for _, s := range sizes {
		want[s] = true
	}
	deadline := time.After(headlessTimeout)
	for len(want) > 0 {
		select {
		case s := <-l.drawn:
			delete(want, s)
		case p := <-l.problems:
			t.Fatalf("lock problem: %s", p)
		case err := <-l.done:
			t.Fatalf("lock ended: %v", err)
		case <-deadline:
			t.Fatalf("no lock frame on %v", want)
		}
	}
}

func (l *headlessLock) requireRunning(t *testing.T) {
	t.Helper()
	select {
	case err := <-l.done:
		t.Fatalf("lock ended: %v", err)
	default:
	}
	require.Empty(t, l.problems)
}

// recvHeadless is recv with the longer deadline of a real compositor.
func recvHeadless[T any](t *testing.T, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(headlessTimeout):
		t.Fatal("timed out")
		panic("unreachable")
	}
}

var headlessOutputs = [][2]int{{640, 480}, {320, 240}}

// TestHeadlessLockConfirmsAndUnlocksOnRequest covers both outputs, is
// confirmed by the compositor and ends only on the Unlock request.
func TestHeadlessLockConfirmsAndUnlocksOnRequest(t *testing.T) {
	h := startHeadless(t)
	l := runHeadlessLock(t)
	recvHeadless(t, l.locked)
	l.waitDrawn(t, headlessOutputs...)
	h.requireLocked(t)
	l.requireRunning(t)

	l.unlock <- struct{}{}

	recvHeadless(t, l.unlocked)
	h.requireUnlocked(t)
	require.NoError(t, recvHeadless(t, l.done))
	require.Empty(t, l.problems)
}

// TestHeadlessFailedLockStaysLocked ends a locker without an unlock: the
// session stays locked until a second locker takes over and unlocks.
func TestHeadlessFailedLockStaysLocked(t *testing.T) {
	h := startHeadless(t)
	first := runHeadlessLock(t)
	recvHeadless(t, first.locked)

	first.cancel()

	require.ErrorIs(t, recvHeadless(t, first.done), context.Canceled)
	h.requireLocked(t)

	// The compositor may not have seen the first client leave yet: it then
	// refuses the lock, and the next attempt is the daemon's retry.
	var second *headlessLock
	for deadline := time.Now().Add(headlessTimeout); second == nil; {
		require.True(t, time.Now().Before(deadline), "no second locker was accepted")
		l := runHeadlessLock(t)
		select {
		case <-l.locked:
			second = l
		case err := <-l.done:
			require.ErrorIs(t, err, errLockFinished)
			h.requireLocked(t)
		case <-time.After(headlessTimeout):
			t.Fatal("second locker neither confirmed nor refused")
		}
	}
	h.requireLocked(t)

	second.unlock <- struct{}{}

	require.NoError(t, recvHeadless(t, second.done))
	h.requireUnlocked(t)
}

// TestHeadlessLockCoversAnAddedOutput plugs an output in under the lock.
func TestHeadlessLockCoversAnAddedOutput(t *testing.T) {
	h := startHeadless(t)
	l := runHeadlessLock(t)
	recvHeadless(t, l.locked)
	l.waitDrawn(t, headlessOutputs...)

	r := h.control(t, "output", "add", "400x300", "--name", "side")

	require.True(t, r.OK, "output add: %q", r.Error)
	l.waitDrawn(t, [2]int{400, 300})
	h.requireLocked(t)
	l.requireRunning(t)

	l.unlock <- struct{}{}
	require.NoError(t, recvHeadless(t, l.done))
	h.requireUnlocked(t)
}

// black reports whether every output shows nothing but black.
func (h *headless) black(t *testing.T) bool {
	t.Helper()
	r := h.control(t, "shot")
	require.True(t, r.OK, "shot: %q", r.Error)
	require.Len(t, r.Shots, len(headlessOutputs))
	for _, shot := range r.Shots {
		f, err := os.Open(shot.Path)
		require.NoError(t, err)
		img, err := png.Decode(f)
		require.NoError(t, errors.Join(err, f.Close()))
		b := img.Bounds()
		if cr, cg, cb, _ := img.At(b.Dx()/2, b.Dy()/2).RGBA(); cr|cg|cb != 0 {
			return false
		}
	}
	return true
}

// TestHeadlessFadeEndsAfterReveal fades every output to black, then back,
// and checks that the run ends by itself once the reveal completed.
func TestHeadlessFadeEndsAfterReveal(t *testing.T) {
	h := startHeadless(t)
	require.False(t, h.black(t), "the session is black before the fade")
	m := newFadeModel()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	done := make(chan error, 1)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		done <- guiFader{log: testLog()}.RunFade(ctx, m)
	}()
	t.Cleanup(func() { // before the session is removed, even on failure
		cancel()
		select {
		case <-ended:
		case <-time.After(headlessTimeout):
			t.Error("fade did not return")
		}
	})

	m.send(fadeCmd{black: true, dur: 100 * time.Millisecond})

	// Each shot waits for a presented frame.
	for deadline := time.Now().Add(headlessTimeout); !h.black(t); {
		require.True(t, time.Now().Before(deadline), "the outputs never turned black")
	}
	select {
	case err := <-done:
		t.Fatalf("fade ended while black: %v", err)
	default:
	}
	m.send(fadeCmd{black: false, dur: 100 * time.Millisecond})
	require.NoError(t, recvHeadless(t, done))
	require.False(t, h.black(t))
}
