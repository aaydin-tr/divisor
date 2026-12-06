//go:build !windows

package proxy

import (
	"errors"
	"syscall"
)

// EPIPE is a write to a connection the Backend already reset.
func isConnectionReset(err error) bool {
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE)
}
