package credentials

import (
	"strings"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

// NewHostSet converts the names of the hosts for which an action may
// obtain credentials to a set. Actions are expected to list each host
// once, in the form returned by CanonicalHost, in any order. Other
// lists are rejected, as they indicate a bug in the client.
func NewHostSet(hosts []string) (map[string]struct{}, error) {
	set := make(map[string]struct{}, len(hosts))
	for _, host := range hosts {
		if canonicalHost, ok := CanonicalHost(host); !ok || host == "" || canonicalHost != host {
			return nil, status.Errorf(codes.InvalidArgument, "Host %#v is not a lower case ASCII host name", host)
		}
		if _, ok := set[host]; ok {
			return nil, status.Errorf(codes.InvalidArgument, "Host %#v is listed multiple times", host)
		}
		set[host] = struct{}{}
	}
	return set, nil
}
