package credentials

import (
	"net"
)

// IsLoopbackHost returns true if a host name refers to the local
// machine, meaning that traffic to it never leaves it.
func IsLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
