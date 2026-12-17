package credentials_test

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"testing"
	"time"

	"bonanza.build/pkg/credentials"
	credentials_pb "bonanza.build/pkg/proto/credentials"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// renewingCredentialsClient is a CredentialsClient that only
// implements RenewAuthorization and RevokeGrant.
type renewingCredentialsClient struct {
	credentials_pb.CredentialsClient
	renew   func(request *credentials_pb.RenewAuthorizationRequest) (*credentials_pb.RenewAuthorizationResponse, error)
	revokes *int
}

func (c renewingCredentialsClient) RenewAuthorization(ctx context.Context, request *credentials_pb.RenewAuthorizationRequest, opts ...grpc.CallOption) (*credentials_pb.RenewAuthorizationResponse, error) {
	return c.renew(request)
}

func (c renewingCredentialsClient) RevokeGrant(ctx context.Context, request *credentials_pb.RevokeGrantRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	if string(request.GetGrant()) != "grant" {
		panic("unexpected grant")
	}
	*c.revokes++
	return &emptypb.Empty{}, nil
}

// fakeClock is a mock clock whose time only advances when a timer
// fires.
type fakeClock struct {
	*MockClock
	ctrl *gomock.Controller
	now  time.Time
}

func newFakeClock(ctrl *gomock.Controller, now time.Time) *fakeClock {
	c := &fakeClock{
		MockClock: NewMockClock(ctrl),
		ctrl:      ctrl,
		now:       now,
	}
	c.EXPECT().Now().DoAndReturn(func() time.Time { return c.now }).AnyTimes()
	return c
}

// expectTimer expects a timer to be created with a given duration,
// which fires immediately, advancing the clock to a given time.
func (c *fakeClock) expectTimer(d time.Duration, firesAt time.Time) {
	c.EXPECT().NewTimer(d).DoAndReturn(func(time.Duration) (clock.Timer, <-chan time.Time) {
		c.now = firesAt
		ch := make(chan time.Time, 1)
		ch <- firesAt
		return NewMockTimer(c.ctrl), ch
	})
}

// expectBlockingTimer expects a timer to be created with a given
// duration, which never fires. Instead, the provided function is
// called.
func (c *fakeClock) expectBlockingTimer(d time.Duration, f func()) {
	c.EXPECT().NewTimer(d).DoAndReturn(func(time.Duration) (clock.Timer, <-chan time.Time) {
		f()
		timer := NewMockTimer(c.ctrl)
		timer.EXPECT().Stop()
		return timer, make(chan time.Time)
	})
}

func TestBuildAuthorization(t *testing.T) {
	signingKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	publicKeys := []ed25519.PublicKey{signingKey.Public().(ed25519.PublicKey)}
	grant := []byte("grant")
	grantSHA256 := sha256.Sum256(grant)
	newStatement := func(hosts []string, expirationTime time.Time, grantSHA256 []byte) []byte {
		return util.Must(proto.Marshal(credentials_pb.Authorization_builder{
			Hosts:          hosts,
			ExpirationTime: timestamppb.New(expirationTime),
			GrantSha256:    grantSHA256,
		}.Build()))
	}
	newResponse := func(hosts []string, expirationTime time.Time) *credentials_pb.RenewAuthorizationResponse {
		authorization := newStatement(hosts, expirationTime, grantSHA256[:])
		return credentials_pb.RenewAuthorizationResponse_builder{
			Authorization:          authorization,
			AuthorizationSignature: ed25519.Sign(signingKey, authorization),
		}.Build()
	}
	// Number of times the grant was revoked.
	var revokes int
	newClient := func(responses ...any) credentials_pb.CredentialsClient {
		revokes = 0
		return renewingCredentialsClient{revokes: &revokes, renew: func(request *credentials_pb.RenewAuthorizationRequest) (*credentials_pb.RenewAuthorizationResponse, error) {
			require.Equal(t, grant, request.GetGrant())
			require.NotEmpty(t, responses, "Statement should not be renewed")
			response := responses[0]
			responses = responses[1:]
			if err, ok := response.(error); ok {
				return nil, err
			}
			return response.(*credentials_pb.RenewAuthorizationResponse), nil
		}}
	}
	// The statement provided by the client, which was obtained at
	// time 1000 and expires at time 1300.
	initial := newStatement([]string{"example.com", "github.com"}, time.Unix(1300, 0), grantSHA256[:])
	initialSignature := ed25519.Sign(signingKey, initial)
	newBuildAuthorization := func(clock *fakeClock, client credentials_pb.CredentialsClient) *credentials.BuildAuthorization {
		buildAuthorization, err := credentials.NewBuildAuthorization(context.Background(), client, grant, publicKeys, clock, initial, initialSignature)
		require.NoError(t, err)
		return buildAuthorization
	}

	t.Run("InvalidStatement", func(t *testing.T) {
		// The statement is validated when the build starts,
		// as results that depend on it are reused based on its
		// bytes alone.
		_, otherKey, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		otherGrantSHA256 := sha256.Sum256([]byte("other grant"))
		otherGrant := newStatement([]string{"github.com"}, time.Unix(1300, 0), otherGrantSHA256[:])
		noHosts := newStatement(nil, time.Unix(1300, 0), grantSHA256[:])
		unknownField := protowire.AppendVarint(protowire.AppendTag(initial, 1000, protowire.VarintType), 1)
		for _, tc := range []struct {
			name          string
			now           time.Time
			authorization []byte
			signature     []byte
			err           string
		}{
			{"Unsigned", time.Unix(1000, 0), initial, nil, "credential authorization is not signed by any of the credential services that the builder trusts"},
			{"WrongKey", time.Unix(1000, 0), initial, ed25519.Sign(otherKey, initial), "credential authorization is not signed by any of the credential services that the builder trusts"},
			{"OtherGrant", time.Unix(1000, 0), otherGrant, ed25519.Sign(signingKey, otherGrant), "credential authorization was not issued for the grant of the build"},
			{"UnknownField", time.Unix(1000, 0), unknownField, ed25519.Sign(signingKey, unknownField), "credential authorization contains fields that are not known"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// The grant is revoked, as the build
				// can't start.
				ctrl := gomock.NewController(t)
				_, err := credentials.NewBuildAuthorization(context.Background(), newClient(), grant, publicKeys, newFakeClock(ctrl, tc.now), tc.authorization, tc.signature)
				testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Invalid credential authorization: "+tc.err), err)
				require.Equal(t, 1, revokes)
			})
		}

		t.Run("NoHosts", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			_, err := credentials.NewBuildAuthorization(context.Background(), newClient(), grant, publicKeys, newFakeClock(ctrl, time.Unix(1000, 0)), noHosts, ed25519.Sign(signingKey, noHosts))
			testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Credential authorization lists no hosts, meaning that the build should not carry a grant"), err)
			require.Equal(t, 1, revokes)
		})
	})

	t.Run("ExpiredAtStart", func(t *testing.T) {
		// The statement may expire while the client uploads
		// its sources, or while the build is queued. It is
		// then renewed before the build starts.
		ctrl := gomock.NewController(t)
		clock := newFakeClock(ctrl, time.Unix(1400, 0))
		buildAuthorization, err := credentials.NewBuildAuthorization(context.Background(), newClient(newResponse([]string{"example.com", "github.com"}, time.Unix(1700, 0))), grant, publicKeys, clock, initial, initialSignature)
		require.NoError(t, err)
		require.NoError(t, buildAuthorization.Err())
		require.Equal(t, 0, revokes)

		// If it can't be renewed, the build doesn't start, and
		// the grant is revoked.
		_, err = credentials.NewBuildAuthorization(context.Background(), newClient(status.Error(codes.NotFound, "Grant is unknown or has expired")), grant, publicKeys, clock, initial, initialSignature)
		testutil.RequireEqualStatus(t, status.Error(codes.NotFound, "Failed to renew the expired credential authorization of the build: Credential service refused to renew the credential authorization of the build: Grant is unknown or has expired"), err)
		require.Equal(t, 1, revokes)
	})

	t.Run("Renewal", func(t *testing.T) {
		// Run() renews the statement halfway its lifetime, also
		// if the build never computes whether it may access a
		// host, as it may still reuse results that depend on
		// it. The next renewal is again halfway the lifetime of
		// the new statement. Stop the build while waiting for
		// it. The grant is revoked when the build ends.
		ctrl := gomock.NewController(t)
		clock := newFakeClock(ctrl, time.Unix(1000, 0))
		buildAuthorization := newBuildAuthorization(clock, newClient(newResponse([]string{"example.com", "github.com"}, time.Unix(1450, 0))))
		ctx, cancel := context.WithCancel(context.Background())
		clock.expectTimer(150*time.Second, time.Unix(1150, 0))
		clock.expectBlockingTimer(150*time.Second, cancel)
		require.NoError(t, buildAuthorization.Run(ctx))
		require.NoError(t, buildAuthorization.Err())
		require.Equal(t, 1, revokes)
	})

	t.Run("Withdrawn", func(t *testing.T) {
		// If a renewed statement no longer lists a host that
		// the initial one did, the build is failed.
		ctrl := gomock.NewController(t)
		clock := newFakeClock(ctrl, time.Unix(1000, 0))
		buildAuthorization := newBuildAuthorization(clock, newClient(newResponse([]string{"github.com"}, time.Unix(1450, 0))))
		clock.expectTimer(150*time.Second, time.Unix(1150, 0))
		errWithdrawn := status.Error(codes.PermissionDenied, "Access of the build to credentials for host \"example.com\" was withdrawn by the credential service")
		testutil.RequireEqualStatus(t, errWithdrawn, buildAuthorization.Run(context.Background()))
		testutil.RequireEqualStatus(t, errWithdrawn, buildAuthorization.Err())
	})

	t.Run("GrantRevoked", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		clock := newFakeClock(ctrl, time.Unix(1000, 0))
		buildAuthorization := newBuildAuthorization(clock, newClient(status.Error(codes.NotFound, "Grant is unknown or has expired")))
		clock.expectTimer(150*time.Second, time.Unix(1150, 0))
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.NotFound, "Credential service refused to renew the credential authorization of the build: Grant is unknown or has expired"),
			buildAuthorization.Run(context.Background()),
		)
	})

	t.Run("Unavailable", func(t *testing.T) {
		// If the service cannot be reached, or the builder
		// can't authenticate, the builder keeps on retrying
		// while the statement is valid.
		ctrl := gomock.NewController(t)
		clock := newFakeClock(ctrl, time.Unix(1000, 0))
		errUnavailable := status.Error(codes.Unavailable, "Connection refused")
		buildAuthorization := newBuildAuthorization(clock, newClient(
			errUnavailable,
			status.Error(codes.Unauthenticated, "Token expired"),
			newResponse([]string{"example.com", "github.com"}, time.Unix(1460, 0)),
			errUnavailable,
			errUnavailable,
		))

		// Retries are performed at most ten seconds apart.
		clock.expectTimer(150*time.Second, time.Unix(1150, 0))
		clock.expectTimer(10*time.Second, time.Unix(1160, 0))
		clock.expectTimer(10*time.Second, time.Unix(1170, 0))

		// After renewing, the build waits for half the lifetime
		// again. Subsequent failures continue until the
		// statement expires, causing the build to fail.
		clock.expectTimer(145*time.Second, time.Unix(1315, 0))
		clock.expectTimer(10*time.Second, time.Unix(1460, 0))
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.Unavailable, "Credential authorization of the build expired at 1970-01-01T00:24:20Z before it could be renewed: Failed to renew the credential authorization of the build: Connection refused"),
			buildAuthorization.Run(context.Background()),
		)
	})
}
