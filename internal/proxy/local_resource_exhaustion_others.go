//go:build !windows

package proxy

import "syscall"

// divisor's own descriptors, buffers or local ports ran out: no other Backend would connect either.
var localResourceExhaustionErrnos = []syscall.Errno{syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, syscall.EADDRNOTAVAIL}
