package sim

import "errors"

// Op names a MemFS operation that a FaultHook can fail.
type Op int

// The operations a FaultHook is asked about.
const (
	OpWrite Op = iota + 1
	OpSync
)

// FaultHook is asked before every Write and Sync, with n = len(p) for a write and 0
// for a Sync. A nil error lets the operation run. A non-nil error fails it: a Sync
// changes nothing durable (spec R11); a Write stores only the first keep bytes of p,
// clamped to [0, n], and returns (keep, err), a short write (R10). keep is ignored
// for a Sync and when err is nil. The hook runs with MemFS locked, so it must not
// call MemFS.
type FaultHook func(op Op, n int) (keep int, err error)

// ErrInjected is the error that test hooks return, so a test can tell an injected
// fault from a real one with errors.Is.
var ErrInjected = errors.New("sim: injected fault")

// ErrRestartAfterFailedSync is returned by MemFS.Restart after a Sync has failed
// since the last power loss: M1 does not model the clean-but-not-durable pages a
// failed fsync leaves, so only a power loss may follow (spec R9).
var ErrRestartAfterFailedSync = errors.New("sim: restart after a failed sync")

// FailNth returns a hook that fails the nth call of op (1-based, counted from when
// the hook is installed) with ErrInjected and keep = 0, and lets every other call,
// of any op, run.
func FailNth(op Op, n int) FaultHook {
	calls := 0
	return func(got Op, _ int) (int, error) {
		if got != op {
			return 0, nil
		}
		calls++
		if calls == n {
			return 0, ErrInjected
		}
		return 0, nil
	}
}
