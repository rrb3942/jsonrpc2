//go:build windows

package jsonrpc2

import (
	"errors"
	"syscall"
)

// errWSAEMSGSIZE is Winsock's WSAEMSGSIZE, which syscall does not export.
const errWSAEMSGSIZE = syscall.Errno(10040)

// WSARecvFrom reports a datagram larger than the buffer as WSAEMSGSIZE instead of
// truncating it (see net.TestUDPReadSizeError), so the server maps it to ErrJSONTooLarge.
func isMsgSizeError(err error) bool {
	return errors.Is(err, errWSAEMSGSIZE)
}
