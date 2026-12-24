package visual

import (
	"errors"
	"testing"

	"bnema.dev/libnefer/wayland"
	"bnema.dev/neferafk/internal/ports"
	"github.com/stretchr/testify/require"
)

// keyLocker is a locker with a confirmed (or pending) lock, a secret of which
// only the mock knows the content, and the submissions it makes.
func keyLocker(t *testing.T, locked bool) (*locker, *mocksecretBuffer, *[]string) {
	t.Helper()
	lock := newMocksessionLock(t)
	lock.EXPECT().Locked().Return(locked).Maybe()
	secret := newMocksecretBuffer(t) // strict: an unexpected Wipe or read fails
	var submitted []string
	l := &locker{screens: &screens{}, lock: lock, secret: secret}
	l.cfg.OnSubmit = func(b []byte) { submitted = append(submitted, string(b)) }
	return l, secret, &submitted
}

func keyPress(sym uint32, mods wayland.Modifiers) *wayland.KeyEvent {
	return &wayland.KeyEvent{Keysym: sym, Modifiers: mods, Pressed: true}
}

func TestEnterSubmitsTheSecretOnceThenWipesIt(t *testing.T) {
	for name, sym := range map[string]uint32{"return": keysymReturn, "keypad enter": keysymKPEnter} {
		t.Run(name, func(t *testing.T) {
			l, secret, submitted := keyLocker(t, true)
			typed := []byte("abd")
			length := secret.EXPECT().Len().Return(3).Once()
			read := secret.EXPECT().Bytes().Return(typed).Twice().NotBefore(length)
			secret.EXPECT().Wipe().Once().NotBefore(read)

			l.Key(keyPress(sym, 0))

			require.Equal(t, []string{"abd"}, *submitted)
		})
	}
}

func TestEnterSubmitsNothing(t *testing.T) {
	t.Run("empty secret", func(t *testing.T) {
		l, secret, submitted := keyLocker(t, true)
		secret.EXPECT().Len().Return(0).Once()
		secret.EXPECT().Wipe().Once()

		l.Key(keyPress(keysymReturn, 0))

		require.Empty(t, *submitted)
		require.Zero(t, l.fails)
	})
	t.Run("before locked", func(t *testing.T) {
		l, secret, submitted := keyLocker(t, false)
		secret.EXPECT().Wipe().Once() // Enter only clears

		l.Key(keyPress(keysymReturn, 0))

		require.Empty(t, *submitted)
	})
	t.Run("secret too long for a frame", func(t *testing.T) {
		l, secret, submitted := keyLocker(t, true)
		secret.EXPECT().Len().Return(ports.AuthMaxSecret + 1).Once()
		secret.EXPECT().Bytes().Return(make([]byte, ports.AuthMaxSecret+1)).Once()
		secret.EXPECT().Wipe().Once()

		l.Key(keyPress(keysymReturn, 0))

		require.Empty(t, *submitted)
		require.Equal(t, 1, l.fails)
		require.Equal(t, lockFailed, l.status)
	})
}

func TestEscapeAndCtrlUWipeTheSecret(t *testing.T) {
	for name, ev := range map[string]*wayland.KeyEvent{
		"escape":       keyPress(keysymEscape, 0),
		"ctrl+u":       keyPress(keysymU, wayland.ModCtrl),
		"ctrl+shift+u": keyPress(keysymUpperU, wayland.ModCtrl|wayland.ModShift),
	} {
		t.Run(name, func(t *testing.T) {
			l, secret, submitted := keyLocker(t, true)
			secret.EXPECT().Wipe().Once()

			l.Key(ev)

			require.Empty(t, *submitted)
		})
	}
}

func TestFinishWipesTheSecretBeforeDisconnecting(t *testing.T) {
	l, secret, submitted := keyLocker(t, true) // strict: no Unlock
	wiped := false
	secret.EXPECT().Wipe().Run(func() { wiped = true }).Once()
	lost := errors.New("connection lost")

	err := l.finish(func() error {
		require.True(t, wiped, "disconnected before the secret was wiped")
		return lost
	})

	require.ErrorIs(t, err, lost)
	require.Empty(t, *submitted)
}

func TestOtherKeyEventsLeaveTheSecretAlone(t *testing.T) {
	for name, ev := range map[string]*wayland.KeyEvent{
		"u without ctrl": keyPress(keysymU, 0),
		"release":        {Keysym: keysymReturn},
		"repeat":         {Keysym: keysymReturn, Pressed: true, Repeat: true},
		"secret text":    {Pressed: true, Secret: true},
	} {
		t.Run(name, func(t *testing.T) {
			l, _, submitted := keyLocker(t, true) // strict: no Wipe, no read

			l.Key(ev)

			require.Empty(t, *submitted)
		})
	}
}
