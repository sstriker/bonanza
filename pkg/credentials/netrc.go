package credentials

import (
	"encoding/base64"
	"maps"
	"net/http"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Netrc holds the HTTP headers needed to authenticate against hosts,
// as read from a .netrc file. They use HTTP basic authentication with
// the login and password of an entry.
type Netrc struct {
	// Headers for each host for which a machine entry exists.
	Machines map[string]http.Header

	// Headers of the default entry, which apply to hosts for which
	// no machine entry exists. Nil if there is no default entry.
	Default http.Header
}

// GetHeaders returns the HTTP headers needed to authenticate against
// a host. Like Bazel, these are those of the machine entry of the
// host, or otherwise those of the default entry.
func (n *Netrc) GetHeaders(host string) (http.Header, bool) {
	if headers, ok := n.Machines[host]; ok {
		return headers, true
	}
	return n.Default, n.Default != nil
}

// GetHeadersForPolicies returns the HTTP headers that the server hands
// out for each host, as contained in a .netrc file. Unlike Bazel, which
// applies it to any host, the default entry only applies to hosts that
// policies list by name, not to hosts matching a pattern starting with
// "*.", as statements list the hosts for which credentials exist.
func (n *Netrc) GetHeadersForPolicies(policies []HostPolicy) map[string]http.Header {
	headers := maps.Clone(n.Machines)
	for _, policy := range policies {
		for _, host := range policy.Hosts {
			if !strings.HasPrefix(host, "*.") {
				if hostHeaders, ok := n.GetHeaders(host); ok {
					headers[host] = hostHeaders
				}
			}
		}
	}
	return headers
}

// ParseNetrc parses the contents of a .netrc file. Entries without a
// login and password are ignored, meaning the default entry applies to
// their hosts. Macro definitions are skipped, and so are entries for
// host names containing non-ASCII characters, as credentials are never
// handed out for such hosts.
func ParseNetrc(data []byte) (*Netrc, error) {
	type entry struct {
		login, password string
	}
	entries := map[string]*entry{}
	var defaultEntry entry
	var current *entry

	var tokens []string
	inMacro := false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if inMacro {
			// Macro definitions end at the first empty line.
			if line == "" {
				inMacro = false
			}
			continue
		}
		fields := strings.Fields(line)
		if i := slices.Index(fields, "macdef"); i >= 0 {
			fields = fields[:i]
			inMacro = true
		}
		tokens = append(tokens, fields...)
	}

	for i := 0; i < len(tokens); i++ {
		switch tokens[i] {
		case "machine":
			if i+1 >= len(tokens) {
				return nil, status.Error(codes.InvalidArgument, "Keyword \"machine\" is not followed by a host name")
			}
			i++
			// Host names are case insensitive. Unlike Bazel,
			// which accepts them, entries for host names
			// containing non-ASCII characters are ignored.
			host, ok := CanonicalHost(tokens[i])
			if !ok {
				current = nil
				continue
			}
			current = &entry{}
			entries[host] = current
		case "default":
			current = &defaultEntry
		case "login", "password", "account":
			if i+1 >= len(tokens) {
				return nil, status.Errorf(codes.InvalidArgument, "Keyword %#v is not followed by a value", tokens[i])
			}
			i++
			if current != nil {
				switch tokens[i-1] {
				case "login":
					current.login = tokens[i]
				case "password":
					current.password = tokens[i]
				}
			}
		default:
			return nil, status.Errorf(codes.InvalidArgument, "Unknown keyword %#v", tokens[i])
		}
	}

	toHeaders := func(e *entry) http.Header {
		if e.login == "" && e.password == "" {
			return nil
		}
		return http.Header{
			"Authorization": []string{"Basic " + base64.StdEncoding.EncodeToString([]byte(e.login+":"+e.password))},
		}
	}
	netrc := &Netrc{
		Machines: make(map[string]http.Header, len(entries)),
		Default:  toHeaders(&defaultEntry),
	}
	for host, e := range entries {
		if headers := toHeaders(e); headers != nil {
			netrc.Machines[host] = headers
		}
	}
	return netrc, nil
}
