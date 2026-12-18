package credentials

import (
	"strings"
	"unicode/utf8"
)

// CanonicalHost returns the form in which a host name is compared
// against the hosts for which credentials may be obtained, which is
// in lower case. False is returned if the host name contains non-ASCII
// characters. HTTP clients map those through IDNA before connecting,
// which may yield another host than lower-casing does (e.g., "İ"
// lower-cases to "i", but maps to "i̇"), so no credentials may be
// obtained for such hosts.
func CanonicalHost(host string) (string, bool) {
	for i := 0; i < len(host); i++ {
		if host[i] >= utf8.RuneSelf {
			return "", false
		}
	}
	return strings.ToLower(host), true
}
