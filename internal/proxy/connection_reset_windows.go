package proxy

import (
	"errors"
	"syscall"
)

// On Windows a reset surfaces as Winsock's own errno, which syscall.ECONNRESET does not match.
func isConnectionReset(err error) bool {
	return errors.Is(err, syscall.WSAECONNRESET) || errors.Is(err, syscall.WSAECONNABORTED)
}
