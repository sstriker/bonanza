package credentials

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	credentials_pb "bonanza.build/pkg/proto/credentials"

	"github.com/buildbarn/bb-storage/pkg/auth"
	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/digest"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// grantKey is the key under which grants are stored. Grants are
// stored by their hash, so that the grants themselves aren't retained
// by the server.
type grantKey [sha256.Size]byte

type grant struct {
	creatorAuthenticationMetadata *auth.AuthenticationMetadata
	hostCredentials               map[string]http.Header
	expirationTime                time.Time
}

type server struct {
	clock                 clock.Clock
	maximumGrantLifetime  time.Duration
	authorizationLifetime time.Duration
	hostPolicies          []HostPolicy
	serverCredentials     map[string]http.Header
	signingKey            ed25519.PrivateKey
	builderAuthorizer     auth.Authorizer

	lock   sync.Mutex
	grants map[grantKey]*grant
}

// NewServer creates a gRPC server for the Credentials service. It
// stores grants in memory, meaning that they are lost when the
// process restarts.
//
// Credentials provided by clients as part of grants take precedence
// over serverCredentials, which the server hands out on behalf of any
// build that the policy of the host permits.
//
// Grants are accompanied by a statement signed with signingKey of the
// hosts for which the build may obtain credentials, which builders use
// to decide whether cached results obtained using credentials may be
// used by the build. Statements remain valid for
// authorizationLifetime, and may be renewed by callers that
// builderAuthorizer permits. If builderAuthorizer is nil, statements
// cannot be renewed.
func NewServer(clock clock.Clock, maximumGrantLifetime, authorizationLifetime time.Duration, hostPolicies []HostPolicy, serverCredentials map[string]http.Header, signingKey ed25519.PrivateKey, builderAuthorizer auth.Authorizer) credentials_pb.CredentialsServer {
	return &server{
		clock:                 clock,
		maximumGrantLifetime:  maximumGrantLifetime,
		authorizationLifetime: authorizationLifetime,
		hostPolicies:          hostPolicies,
		serverCredentials:     serverCredentials,
		signingKey:            signingKey,
		builderAuthorizer:     builderAuthorizer,
		grants:                map[grantKey]*grant{},
	}
}

// getHostPolicy returns the first policy that applies to a host, or
// nil if no policy applies to it.
func (s *server) getHostPolicy(host string) *HostPolicy {
	for i := range s.hostPolicies {
		if s.hostPolicies[i].matches(host) {
			return &s.hostPolicies[i]
		}
	}
	return nil
}

// isBuildAuthorized returns whether a build whose grant was created by
// a client having the provided authentication metadata may obtain
// credentials for a host.
func (*server) isBuildAuthorized(ctx context.Context, creatorAuthenticationMetadata *auth.AuthenticationMetadata, policy *HostPolicy) error {
	return auth.AuthorizeSingleInstanceName(
		auth.NewContextWithAuthenticationMetadata(ctx, creatorAuthenticationMetadata),
		policy.BuildAuthorizer,
		digest.EmptyInstanceName,
	)
}

func (s *server) CreateGrant(ctx context.Context, request *credentials_pb.CreateGrantRequest) (*credentials_pb.CreateGrantResponse, error) {
	lifetime := s.maximumGrantLifetime
	if requestedLifetime := request.GetLifetime(); requestedLifetime != nil {
		if err := requestedLifetime.CheckValid(); err != nil {
			return nil, util.StatusWrapWithCode(err, codes.InvalidArgument, "Invalid lifetime")
		}
		if d := requestedLifetime.AsDuration(); d > 0 && d < lifetime {
			lifetime = d
		}
	}

	hostCredentials := map[string]http.Header{}
	for _, hc := range request.GetHostCredentials() {
		// Host names are case insensitive, and are compared in
		// lower case everywhere.
		host := strings.ToLower(hc.GetHost())
		if host == "" || strings.ContainsAny(host, "/:@") {
			return nil, status.Errorf(codes.InvalidArgument, "Invalid host name %#v", host)
		}
		if _, ok := hostCredentials[host]; ok {
			return nil, status.Errorf(codes.InvalidArgument, "Multiple credentials provided for host %#v", host)
		}
		headers := http.Header{}
		for _, header := range hc.GetHeaders() {
			for _, value := range header.GetValues() {
				headers.Add(header.GetName(), value)
			}
		}
		hostCredentials[host] = headers
	}

	var grantValue [32]byte
	rand.Read(grantValue[:])
	now := s.clock.Now()
	expirationTime := now.Add(lifetime)

	s.lock.Lock()
	// Remove grants that have expired, so that their credentials
	// aren't retained any longer than necessary.
	for key, g := range s.grants {
		if !now.Before(g.expirationTime) {
			delete(s.grants, key)
		}
	}
	creatorAuthenticationMetadata := auth.AuthenticationMetadataFromContext(ctx)
	s.grants[sha256.Sum256(grantValue[:])] = &grant{
		creatorAuthenticationMetadata: creatorAuthenticationMetadata,
		hostCredentials:               hostCredentials,
		expirationTime:                expirationTime,
	}
	s.lock.Unlock()

	authorization, signature, err := s.signAuthorization(ctx, sha256.Sum256(grantValue[:]), creatorAuthenticationMetadata, hostCredentials, now, expirationTime)
	if err != nil {
		return nil, err
	}
	return credentials_pb.CreateGrantResponse_builder{
		Grant:                  grantValue[:],
		ExpirationTime:         timestamppb.New(expirationTime),
		Authorization:          authorization,
		AuthorizationSignature: signature,
	}.Build(), nil
}

// signAuthorization creates a signed statement that lists the hosts
// for which credentials exist, either provided by the client or held
// by the server, and that the policy lets the build obtain. The
// statement expires after the authorization lifetime, or when the
// grant does, whichever comes first.
func (s *server) signAuthorization(ctx context.Context, key grantKey, creatorAuthenticationMetadata *auth.AuthenticationMetadata, hostCredentials map[string]http.Header, now, grantExpirationTime time.Time) ([]byte, []byte, error) {
	var authorizedHosts []string
	for _, host := range slices.Sorted(maps.Keys(hostCredentials)) {
		if policy := s.getHostPolicy(host); policy != nil && s.isBuildAuthorized(ctx, creatorAuthenticationMetadata, policy) == nil {
			authorizedHosts = append(authorizedHosts, host)
		}
	}
	for _, host := range slices.Sorted(maps.Keys(s.serverCredentials)) {
		if _, ok := hostCredentials[host]; !ok {
			if policy := s.getHostPolicy(host); policy != nil && s.isBuildAuthorized(ctx, creatorAuthenticationMetadata, policy) == nil {
				authorizedHosts = append(authorizedHosts, host)
			}
		}
	}
	slices.Sort(authorizedHosts)

	expirationTime := now.Add(s.authorizationLifetime)
	if grantExpirationTime.Before(expirationTime) {
		expirationTime = grantExpirationTime
	}
	authorization, err := proto.Marshal(credentials_pb.Authorization_builder{
		Hosts:          authorizedHosts,
		ExpirationTime: timestamppb.New(expirationTime),
		GrantSha256:    key[:],
	}.Build())
	if err != nil {
		return nil, nil, util.StatusWrapWithCode(err, codes.Internal, "Failed to marshal authorization")
	}
	return authorization, ed25519.Sign(s.signingKey, authorization), nil
}

func (s *server) RevokeGrant(ctx context.Context, request *credentials_pb.RevokeGrantRequest) (*emptypb.Empty, error) {
	// Anyone holding the grant may revoke it, as anyone holding it
	// could also use it to stop the build in other ways.
	s.lock.Lock()
	delete(s.grants, sha256.Sum256(request.GetGrant()))
	s.lock.Unlock()
	return &emptypb.Empty{}, nil
}

func (s *server) RenewAuthorization(ctx context.Context, request *credentials_pb.RenewAuthorizationRequest) (*credentials_pb.RenewAuthorizationResponse, error) {
	if s.builderAuthorizer == nil {
		return nil, status.Error(codes.PermissionDenied, "No builder authorizer is configured, meaning that credential authorizations cannot be renewed")
	}
	if err := auth.AuthorizeSingleInstanceName(ctx, s.builderAuthorizer, digest.EmptyInstanceName); err != nil {
		return nil, util.StatusWrapWithCode(err, codes.PermissionDenied, "Caller is not permitted to renew credential authorizations")
	}
	g, ok := s.getGrant(request.GetGrant())
	if !ok {
		return nil, status.Error(codes.NotFound, "Grant is unknown or has expired")
	}

	// Evaluate the policies again for the creator of the grant, so
	// that access to hosts that was withdrawn in the meantime is no
	// longer listed.
	authorization, signature, err := s.signAuthorization(ctx, sha256.Sum256(request.GetGrant()), g.creatorAuthenticationMetadata, g.hostCredentials, s.clock.Now(), g.expirationTime)
	if err != nil {
		return nil, err
	}
	return credentials_pb.RenewAuthorizationResponse_builder{
		Authorization:          authorization,
		AuthorizationSignature: signature,
	}.Build(), nil
}

func (s *server) getGrant(grantValue []byte) (*grant, bool) {
	s.lock.Lock()
	defer s.lock.Unlock()
	g, ok := s.grants[sha256.Sum256(grantValue)]
	if !ok {
		return nil, false
	}
	if !s.clock.Now().Before(g.expirationTime) {
		delete(s.grants, sha256.Sum256(grantValue))
		return nil, false
	}
	return g, true
}

func (s *server) GetCredentials(ctx context.Context, request *credentials_pb.GetCredentialsRequest) (*credentials_pb.GetCredentialsResponse, error) {
	g, ok := s.getGrant(request.GetGrant())
	if !ok {
		return nil, status.Error(codes.NotFound, "Grant is unknown or has expired")
	}
	expires := timestamppb.New(g.expirationTime)

	uri, err := url.Parse(request.GetUri())
	if err != nil {
		return nil, util.StatusWrapWithCode(err, codes.InvalidArgument, "Invalid URI")
	}
	host := strings.ToLower(uri.Hostname())
	if host == "" {
		return nil, status.Errorf(codes.InvalidArgument, "URI %#v has no host", request.GetUri())
	}
	// Credentials are never handed out to be sent in plain text.
	if uri.Scheme != "https" {
		return nil, status.Errorf(codes.InvalidArgument, "Credentials are only provided for HTTPS, while URI %#v uses scheme %#v", request.GetUri(), uri.Scheme)
	}

	// Determine which credentials exist for the host. If none
	// exist, the URI can be accessed without them.
	headers, ok := g.hostCredentials[host]
	if !ok {
		headers, ok = s.serverCredentials[host]
		if !ok {
			return credentials_pb.GetCredentialsResponse_builder{
				Expires: expires,
			}.Build(), nil
		}
	}

	// Credentials for hosts that no policy lists are never handed
	// out, even if the client provided them.
	policy := s.getHostPolicy(host)
	if policy == nil {
		return nil, status.Errorf(codes.PermissionDenied, "No policy permits handing out credentials for host %#v", host)
	}
	if err := s.isBuildAuthorized(ctx, g.creatorAuthenticationMetadata, policy); err != nil {
		return nil, util.StatusWrapfWithCode(err, codes.PermissionDenied, "Build is not permitted to obtain credentials for host %#v", host)
	}
	if err := auth.AuthorizeSingleInstanceName(ctx, policy.WorkerAuthorizer, digest.EmptyInstanceName); err != nil {
		return nil, util.StatusWrapfWithCode(err, codes.PermissionDenied, "Worker is not permitted to receive credentials for host %#v", host)
	}

	responseHeaders := make([]*credentials_pb.Header, 0, len(headers))
	for _, name := range slices.Sorted(maps.Keys(headers)) {
		responseHeaders = append(responseHeaders, credentials_pb.Header_builder{
			Name:   name,
			Values: headers[name],
		}.Build())
	}
	return credentials_pb.GetCredentialsResponse_builder{
		Headers: responseHeaders,
		Expires: expires,
	}.Build(), nil
}
