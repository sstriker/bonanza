package credentials

import (
	"context"
	"crypto/ed25519"
	"sync"
	"time"

	credentials_pb "bonanza.build/pkg/proto/credentials"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// BuildAuthorization keeps track of the statement of the credential
// service that lists the hosts for which a build in flight may obtain
// credentials.
//
// Results that depend on the statement are reused based on the bytes
// of the statement that the client provides, without anything in the
// evaluation graph being computed again. The statement is therefore
// validated when the build starts, outside the graph: it must be
// signed by a trusted credential service, unexpired, and issued for
// the grant of the build. A client thus cannot replay an old statement,
// or one of another build.
//
// The statement is short-lived. For as long as the build runs, the
// builder renews it at half of its lifetime. As it cannot be known
// which hosts the build used, also through cached results, the build
// is failed if a renewed statement no longer lists a host that the
// initial one did, or if the statement cannot be renewed before it
// expires.
type BuildAuthorization struct {
	client     credentials_pb.CredentialsClient
	grant      []byte
	publicKeys []ed25519.PublicKey
	clock      clock.Clock
	hosts      []string

	lock       sync.Mutex
	current    *credentials_pb.Authorization
	obtainedAt time.Time
	failure    error
}

// NewBuildAuthorization validates the statement that the client of a
// build that carries a grant provided, and creates a BuildAuthorization
// for it. The grant is revoked if the build can't start.
func NewBuildAuthorization(ctx context.Context, client credentials_pb.CredentialsClient, grant []byte, publicKeys []ed25519.PublicKey, clock clock.Clock, authorization, signature []byte) (*BuildAuthorization, error) {
	ba := &BuildAuthorization{
		client:     client,
		grant:      grant,
		publicKeys: publicKeys,
		clock:      clock,
	}
	message, err := VerifyBuildAuthorization(authorization, signature, grant, publicKeys)
	if err != nil {
		ba.revokeGrant(ctx)
		return nil, util.StatusWrapWithCode(err, codes.InvalidArgument, "Invalid credential authorization")
	}
	if len(message.GetHosts()) == 0 {
		ba.revokeGrant(ctx)
		return nil, status.Error(codes.InvalidArgument, "Credential authorization lists no hosts, meaning that the build should not carry a grant")
	}
	ba.hosts = message.GetHosts()
	ba.current = message
	ba.obtainedAt = clock.Now()

	// The statement may have expired while the client uploaded
	// its sources, or while the build was queued. Renew it before
	// the build starts, so that the build only starts with access
	// that is still valid.
	if VerifyAuthorizationExpiration(message, ba.obtainedAt) != nil {
		if err := ba.renew(ctx); err != nil {
			ba.revokeGrant(ctx)
			return nil, util.StatusWrap(err, "Failed to renew the expired credential authorization of the build")
		}
	}
	return ba, nil
}

// verify checks that a statement is signed by a trusted credential
// service, was issued for the grant of the build, and has not expired.
func (ba *BuildAuthorization) verify(authorization, signature []byte) (*credentials_pb.Authorization, error) {
	message, err := VerifyBuildAuthorization(authorization, signature, ba.grant, ba.publicKeys)
	if err != nil {
		return nil, err
	}
	if err := VerifyAuthorizationExpiration(message, ba.clock.Now()); err != nil {
		return nil, err
	}
	return message, nil
}

// Err returns the error with which the build is failed, if it can no
// longer use credentials.
func (ba *BuildAuthorization) Err() error {
	ba.lock.Lock()
	defer ba.lock.Unlock()
	return ba.failure
}

func (ba *BuildAuthorization) fail(err error) error {
	ba.lock.Lock()
	defer ba.lock.Unlock()
	if ba.failure == nil {
		ba.failure = err
	}
	return ba.failure
}

// renew obtains a new statement from the credential service. The build
// is failed if the grant is no longer valid, if the builder is not
// permitted to renew it, or if the new statement no longer lists a
// host that the initial one did. Other errors (e.g., the service being
// unavailable) are returned without failing the build, so that the
// caller may retry while the current statement is valid.
func (ba *BuildAuthorization) renew(ctx context.Context) error {
	now := ba.clock.Now()
	response, err := ba.client.RenewAuthorization(ctx, credentials_pb.RenewAuthorizationRequest_builder{
		Grant: ba.grant,
	}.Build())
	if err != nil {
		// The grant being unknown, or the builder not being
		// permitted, is permanent. A failure to authenticate the
		// builder, such as an expired token, may not be.
		switch status.Code(err) {
		case codes.PermissionDenied, codes.InvalidArgument, codes.NotFound, codes.FailedPrecondition:
			return ba.fail(util.StatusWrap(err, "Credential service refused to renew the credential authorization of the build"))
		}
		return util.StatusWrap(err, "Failed to renew the credential authorization of the build")
	}

	message, err := ba.verify(response.GetAuthorization(), response.GetAuthorizationSignature())
	if err != nil {
		return ba.fail(util.StatusWrapWithCode(err, codes.Internal, "Credential service returned an invalid credential authorization"))
	}
	for _, host := range ba.hosts {
		if !AuthorizationListsHost(message, host) {
			return ba.fail(status.Errorf(codes.PermissionDenied, "Access of the build to credentials for host %#v was withdrawn by the credential service", host))
		}
	}

	ba.lock.Lock()
	ba.current = message
	ba.obtainedAt = now
	ba.lock.Unlock()
	return nil
}

// Run renews the statement for as long as the build runs. It returns
// an error if the build needs to be failed, because it can no longer
// use credentials for a host that the initial statement listed.
//
// When the build ends, the grant is revoked, so that it doesn't
// outlive the build.
func (ba *BuildAuthorization) Run(ctx context.Context) error {
	defer ba.revokeGrant(ctx)

	ba.lock.Lock()
	renewalTime := ba.renewalTimeLocked()
	ba.lock.Unlock()
	for {
		if ba.sleepUntil(ctx, renewalTime) != nil {
			return nil
		}

		ba.lock.Lock()
		expirationTime := ba.current.GetExpirationTime().AsTime()
		ba.lock.Unlock()
		if err := ba.renew(ctx); err != nil {
			if failure := ba.Err(); failure != nil {
				return failure
			}
			if ctx.Err() != nil {
				return nil
			}

			// The service may be temporarily unavailable.
			// Retry while the current statement is valid.
			now := ba.clock.Now()
			if !now.Before(expirationTime) {
				return ba.fail(util.StatusWrapf(err, "Credential authorization of the build expired at %s before it could be renewed", expirationTime.Format(time.RFC3339)))
			}
			renewalTime = now.Add(min(10*time.Second, expirationTime.Sub(now)/2))
			continue
		}

		ba.lock.Lock()
		renewalTime = ba.renewalTimeLocked()
		ba.lock.Unlock()
	}
}

// renewalTimeLocked returns the time at which the current statement
// needs to be renewed, being halfway its lifetime.
func (ba *BuildAuthorization) renewalTimeLocked() time.Time {
	expirationTime := ba.current.GetExpirationTime().AsTime()
	return ba.obtainedAt.Add(expirationTime.Sub(ba.obtainedAt) / 2)
}

func (ba *BuildAuthorization) revokeGrant(ctx context.Context) {
	RevokeGrant(ctx, ba.client, ba.grant)
}

// RevokeGrant revokes the grant of a build that ended, or that failed
// to start. Failures are ignored, as the grant expires regardless.
func RevokeGrant(ctx context.Context, client credentials_pb.CredentialsClient, grant []byte) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	client.RevokeGrant(ctx, credentials_pb.RevokeGrantRequest_builder{
		Grant: grant,
	}.Build())
}

func (ba *BuildAuthorization) sleepUntil(ctx context.Context, t time.Time) error {
	d := t.Sub(ba.clock.Now())
	if d <= 0 {
		return nil
	}
	timer, timerChan := ba.clock.NewTimer(d)
	select {
	case <-ctx.Done():
		timer.Stop()
		return ctx.Err()
	case <-timerChan:
		return nil
	}
}
