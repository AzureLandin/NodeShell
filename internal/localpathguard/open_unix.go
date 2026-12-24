//go:build unix

package localpathguard

import "syscall"

// Do not block opening a FIFO swapped in before the handle can be inspected.
const nonblockingRead = syscall.O_NONBLOCK
