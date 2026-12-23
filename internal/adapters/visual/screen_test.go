package visual

import (
	"errors"
	"fmt"
	"testing"

	"bnema.dev/libnefer/wayland"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// keyboardFailure is an event error that wraps wayland.ErrKeyboard and its
// cause, under a message that names neither.
func keyboardFailure(cause error) error {
	return fmt.Errorf("event: %w: %w", wayland.ErrKeyboard, cause)
}

// The errors reach the locker the way Conn.Dispatch delivers them, through
// Handler.Error: a keyboard failure fails the run, anything else is reported.
func TestLockErrorPolicyEndsOnlyOnKeyboardFailures(t *testing.T) {
	tests := []struct {
		name  string
		err   error
		fatal bool
	}{
		{"keyboard", keyboardFailure(unix.EMFILE), true},
		{"wrapped again", fmt.Errorf("dispatch: %w", keyboardFailure(wayland.ErrGlobalNotFound)), true},
		{"joined", errors.Join(errors.New("other"), keyboardFailure(unix.EPIPE)), true},
		{"cursor shape manager", fmt.Errorf("wayland: bind cursor shape manager: %w", wayland.ErrGlobalNotFound), false},
		{"repeat timer", fmt.Errorf("wayland: repeat timer: %w", unix.EINVAL), false},
		// The message alone decides nothing.
		{"keymap message only", errors.New("wayland: keymap: compile failed"), false},
		{"clipboard", wayland.ErrNoClipboard, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var reported []error
			l := &locker{cfg: lockConfig{OnError: func(err error) { reported = append(reported, err) }}, screens: newScreens(nil)}
			l.screens.onError = l.errorPolicy

			l.Error(tt.err)

			if tt.fatal {
				require.ErrorIs(t, l.err, tt.err)
				require.Empty(t, reported)
				return
			}
			require.NoError(t, l.err)
			require.Equal(t, []error{tt.err}, reported)
		})
	}
}
