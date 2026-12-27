// Package filelock takes exclusive advisory locks on open files, on every
// platform the CLI is built for.
package filelock

import "errors"

// ErrHeld is what TryLock returns while another holder owns the lock. The lock
// belongs to the open file description, so two goroutines of one process
// exclude each other as two processes do, and the OS drops it with its holder.
var ErrHeld = errors.New("lock held")
