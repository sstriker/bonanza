package fetch

import (
	"context"
	"net/http"
	"net/url"

	"bonanza.build/pkg/credentials"
	credentials_pb "bonanza.build/pkg/proto/credentials"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

type emptyCredentialSource struct{}

// EmptyCredentialSource is a CredentialSource that provides no
// credentials for any URL. It is used for fetches of builds that don't
// carry a credential grant.
var EmptyCredentialSource CredentialSource = emptyCredentialSource{}

func (emptyCredentialSource) GetCredentials(ctx context.Context, url *url.URL) (http.Header, error) {
	return nil, nil
}

func (emptyCredentialSource) CoversHost(url *url.URL) bool {
	return false
}

// CredentialSourceFactory creates the CredentialSource of a fetch,
// given the credential grant of the build and the hosts for which it
// may be used.
type CredentialSourceFactory interface {
	NewCredentialSource(grant []byte, hosts []string) (CredentialSource, error)
}

type grpcCredentialSourceFactory struct {
	client credentials_pb.CredentialsClient
}

// NewGRPCCredentialSourceFactory creates a CredentialSourceFactory
// whose credential sources obtain credentials from a credential
// service, on behalf of the build that was issued the grant.
// Credentials are only obtained for the provided hosts, being those
// the build may access and whose access the result of the fetch
// depends on. Requests to other hosts, such as the targets of
// redirects, are sent without credentials. Fetches of builds that
// don't carry a grant use EmptyCredentialSource.
func NewGRPCCredentialSourceFactory(client credentials_pb.CredentialsClient) CredentialSourceFactory {
	return grpcCredentialSourceFactory{
		client: client,
	}
}

func (f grpcCredentialSourceFactory) NewCredentialSource(grant []byte, hosts []string) (CredentialSource, error) {
	if len(grant) == 0 {
		return EmptyCredentialSource, nil
	}
	hostSet, err := credentials.NewHostSet(hosts)
	if err != nil {
		return nil, util.StatusWrap(err, "Invalid credential hosts")
	}
	return &grpcCredentialSource{
		client: f.client,
		grant:  grant,
		hosts:  hostSet,
	}, nil
}

type unavailableCredentialSourceFactory struct{}

// UnavailableCredentialSourceFactory is a CredentialSourceFactory for
// fetchers that are not configured with a credential service. It
// rejects fetches of builds that carry a grant, as fetching without
// credentials would produce a result that is cached under keys of
// builds that have access.
var UnavailableCredentialSourceFactory CredentialSourceFactory = unavailableCredentialSourceFactory{}

func (unavailableCredentialSourceFactory) NewCredentialSource(grant []byte, hosts []string) (CredentialSource, error) {
	if len(grant) == 0 {
		return EmptyCredentialSource, nil
	}
	return nil, status.Error(codes.FailedPrecondition, "This fetcher cannot obtain credentials, as it is not configured with a credential service")
}

type grpcCredentialSource struct {
	client credentials_pb.CredentialsClient
	grant  []byte
	hosts  map[string]struct{}
}

func (cs *grpcCredentialSource) CoversHost(u *url.URL) bool {
	host, ok := credentials.CanonicalHost(u.Hostname())
	if !ok {
		return false
	}
	_, ok = cs.hosts[host]
	return ok && u.Scheme == "https"
}

func (cs *grpcCredentialSource) GetCredentials(ctx context.Context, u *url.URL) (http.Header, error) {
	// Requests to hosts whose names contain non-ASCII characters
	// may be sent to another host than the one for which the
	// credentials are obtained, so they are sent without.
	host, ok := credentials.CanonicalHost(u.Hostname())
	if !ok {
		return nil, nil
	}
	if _, ok := cs.hosts[host]; !ok {
		return nil, nil
	}
	// Only send the scheme and host, as the path and any user
	// information are of no concern to the credential service.
	response, err := cs.client.GetCredentials(ctx, credentials_pb.GetCredentialsRequest_builder{
		Grant: cs.grant,
		Uri:   (&url.URL{Scheme: u.Scheme, Host: host, Path: "/"}).String(),
	}.Build())
	if err != nil {
		return nil, err
	}
	return credentials.HeadersFromProto(response.GetHeaders())
}
