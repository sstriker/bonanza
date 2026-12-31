package credentials_test

import (
	"crypto/ed25519"
	"testing"
	"time"

	"bonanza.build/pkg/credentials"
	credentials_pb "bonanza.build/pkg/proto/credentials"

	"github.com/stretchr/testify/require"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func newAuthorization(t *testing.T, hosts []string, expirationTime time.Time) []byte {
	data, err := proto.Marshal(credentials_pb.Authorization_builder{
		Hosts:          hosts,
		ExpirationTime: timestamppb.New(expirationTime),
	}.Build())
	require.NoError(t, err)
	return data
}

func TestParseAuthorization(t *testing.T) {
	t.Run("Empty", func(t *testing.T) {
		// Builds without a grant are authorized for no hosts.
		message, err := credentials.ParseAuthorization(nil)
		require.NoError(t, err)
		require.False(t, credentials.AuthorizationListsHost(message, "github.com"))
	})

	t.Run("Valid", func(t *testing.T) {
		message, err := credentials.ParseAuthorization(newAuthorization(t, []string{"example.com", "github.com"}, time.Unix(1000, 0)))
		require.NoError(t, err)
		require.True(t, credentials.AuthorizationListsHost(message, "github.com"))
		require.False(t, credentials.AuthorizationListsHost(message, "gitlab.com"))
	})

	t.Run("UnknownField", func(t *testing.T) {
		// Fields that the builder doesn't know may restrict
		// the access that the statement grants.
		authorization := protowire.AppendTag(
			newAuthorization(t, []string{"github.com"}, time.Unix(1000, 0)),
			1000,
			protowire.VarintType,
		)
		authorization = protowire.AppendVarint(authorization, 1)
		_, err := credentials.ParseAuthorization(authorization)
		require.EqualError(t, err, "credential authorization contains fields that are not known")
	})

	t.Run("Unsorted", func(t *testing.T) {
		_, err := credentials.ParseAuthorization(newAuthorization(t, []string{"github.com", "example.com"}, time.Unix(1000, 0)))
		require.EqualError(t, err, "hosts in credential authorization are not sorted")
	})

	t.Run("UpperCase", func(t *testing.T) {
		_, err := credentials.ParseAuthorization(newAuthorization(t, []string{"GitHub.com"}, time.Unix(1000, 0)))
		require.EqualError(t, err, "host \"GitHub.com\" in credential authorization is not a lower case ASCII host name")
	})
}

func TestVerifyAuthorization(t *testing.T) {
	signingKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	otherKey := ed25519.NewKeyFromSeed(append(make([]byte, ed25519.SeedSize-1), 1))
	publicKeys := []ed25519.PublicKey{
		otherKey.Public().(ed25519.PublicKey),
		signingKey.Public().(ed25519.PublicKey),
	}
	now := time.Unix(1000, 0)

	t.Run("Valid", func(t *testing.T) {
		authorization := newAuthorization(t, []string{"github.com"}, now.Add(time.Hour))
		require.NoError(t, credentials.VerifyAuthorizationSignature(authorization, ed25519.Sign(signingKey, authorization), publicKeys))
		message, err := credentials.ParseAuthorization(authorization)
		require.NoError(t, err)
		require.NoError(t, credentials.VerifyAuthorizationExpiration(message, now))
	})

	t.Run("UntrustedSignature", func(t *testing.T) {
		authorization := newAuthorization(t, []string{"github.com"}, now.Add(time.Hour))
		require.EqualError(
			t,
			credentials.VerifyAuthorizationSignature(authorization, ed25519.Sign(signingKey, authorization), publicKeys[:1]),
			"credential authorization is not signed by any of the credential services that the builder trusts",
		)
	})

	t.Run("Tampered", func(t *testing.T) {
		authorization := newAuthorization(t, []string{"github.com"}, now.Add(time.Hour))
		signature := ed25519.Sign(signingKey, authorization)
		tampered := newAuthorization(t, []string{"evil.example.com", "github.com"}, now.Add(time.Hour))
		require.EqualError(
			t,
			credentials.VerifyAuthorizationSignature(tampered, signature, publicKeys),
			"credential authorization is not signed by any of the credential services that the builder trusts",
		)
	})

	t.Run("Expired", func(t *testing.T) {
		message, err := credentials.ParseAuthorization(newAuthorization(t, []string{"github.com"}, now))
		require.NoError(t, err)
		require.EqualError(t, credentials.VerifyAuthorizationExpiration(message, now), "credential authorization expired at 1970-01-01T00:16:40Z")
	})
}
