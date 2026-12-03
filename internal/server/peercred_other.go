//go:build !linux

package server

import (
	"net"
	"os"
)

func inspectUnixPeerAllowed(_ *net.UnixConn) bool {
	return true
}

// ConfigureUnixSocketPermissions sets fallback permissions on non-Linux hosts.
func ConfigureUnixSocketPermissions(socketPath string) {
	_ = os.Chmod(socketPath, 0666)
}
