//go:build !windows

package jsonrpc2

func isMsgSizeError(_ error) bool {
	return false
}
