package fetch

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	credentials_pb "bonanza.build/pkg/proto/credentials"
)

// CredentialSource provides the HTTP headers containing credentials
// that are needed to access a URL. Credentials are requested for every
// URL that is accessed, including mirrors and the targets of
// redirects, so that each host only receives its own credentials.
type CredentialSource interface {
	GetCredentials(ctx context.Context, url *url.URL) (http.Header, error)

	// CoversHost returns true if credentials may be obtained for
	// the host of a URL that is accessed over HTTPS.
	CoversHost(url *url.URL) bool
}

type grpcCredentialSource struct {
	client credentials_pb.CredentialsClient
	grant  []byte
	hosts  map[string]struct{}
}

// NewGRPCCredentialSource creates a CredentialSource that obtains
// credentials from a credential service, on behalf of the build that
// was issued a given grant. Credentials are only obtained for the
// provided hosts, being those the build may access and whose access
// the result of the fetch depends on. Requests to other hosts, such as
// the targets of redirects, are sent without credentials.
func NewGRPCCredentialSource(client credentials_pb.CredentialsClient, grant []byte, hosts []string) CredentialSource {
	cs := &grpcCredentialSource{
		client: client,
		grant:  grant,
		hosts:  make(map[string]struct{}, len(hosts)),
	}
	for _, host := range hosts {
		// Host names are case insensitive.
		cs.hosts[strings.ToLower(host)] = struct{}{}
	}
	return cs
}

func (cs *grpcCredentialSource) CoversHost(url *url.URL) bool {
	_, ok := cs.hosts[strings.ToLower(url.Hostname())]
	return ok && url.Scheme == "https"
}

func (cs *grpcCredentialSource) GetCredentials(ctx context.Context, url *url.URL) (http.Header, error) {
	host := strings.ToLower(url.Hostname())
	if _, ok := cs.hosts[host]; !ok {
		return nil, nil
	}
	// Only send the scheme and host, as the path and any user
	// information are of no concern to the credential service.
	response, err := cs.client.GetCredentials(ctx, credentials_pb.GetCredentialsRequest_builder{
		Grant: cs.grant,
		Uri:   url.Scheme + "://" + host + "/",
	}.Build())
	if err != nil {
		return nil, err
	}
	headers := http.Header{}
	for _, header := range response.GetHeaders() {
		for _, value := range header.GetValues() {
			headers.Add(header.GetName(), value)
		}
	}
	return headers, nil
}
