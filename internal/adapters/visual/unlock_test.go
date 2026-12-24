package visual

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// The unlock is reported only once the compositor processed it.
func TestUnlockReportsOnlyAProcessedUnlock(t *testing.T) {
	for name, unlockErr := range map[string]error{"processed": nil, "failed": errors.New("broken pipe")} {
		t.Run(name, func(t *testing.T) {
			secret, lock := newMocksecretBuffer(t), newMocksessionLock(t)
			wiped := secret.EXPECT().Wipe().Once()
			unlocked := false
			lock.EXPECT().Unlock().RunAndReturn(func() error { unlocked = true; return unlockErr }).Once().NotBefore(wiped)
			reports := 0
			l := &locker{lock: lock, secret: secret}
			l.cfg.OnUnlocked = func() {
				require.True(t, unlocked, "reported before the unlock")
				reports++
			}

			require.ErrorIs(t, l.release(), unlockErr)

			if unlockErr == nil {
				require.Equal(t, 1, reports)
			} else {
				require.Zero(t, reports)
			}
		})
	}
}
