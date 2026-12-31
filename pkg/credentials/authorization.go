package credentials

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"time"

	credentials_pb "bonanza.build/pkg/proto/credentials"

	"google.golang.org/protobuf/proto"
)

// ParseAuthorization parses a statement of the credential service that
// lists the hosts for which a build may obtain credentials. Statements
// containing fields that are not known are rejected, as these may
// restrict the access that the statement grants. An empty statement
// lists no hosts.
func ParseAuthorization(authorization []byte) (*credentials_pb.Authorization, error) {
	var message credentials_pb.Authorization
	if err := proto.Unmarshal(authorization, &message); err != nil {
		return nil, fmt.Errorf("invalid credential authorization: %w", err)
	}
	if len(message.ProtoReflect().GetUnknown()) > 0 {
		return nil, errors.New("credential authorization contains fields that are not known")
	}
	hosts := message.GetHosts()
	if !slices.IsSorted(hosts) {
		return nil, errors.New("hosts in credential authorization are not sorted")
	}
	for _, host := range hosts {
		if canonicalHost, ok := CanonicalHost(host); !ok || host == "" || canonicalHost != host {
			return nil, fmt.Errorf("host %#v in credential authorization is not a lower case ASCII host name", host)
		}
	}
	return &message, nil
}

// AuthorizationListsHost returns whether a statement of the credential
// service lists a host.
func AuthorizationListsHost(message *credentials_pb.Authorization, host string) bool {
	_, ok := slices.BinarySearch(message.GetHosts(), host)
	return ok
}

// VerifyAuthorizationSignature checks that a statement of the
// credential service is signed by one of the credential services whose
// public keys are provided.
func VerifyAuthorizationSignature(authorization, signature []byte, publicKeys []ed25519.PublicKey) error {
	if !slices.ContainsFunc(publicKeys, func(publicKey ed25519.PublicKey) bool {
		return ed25519.Verify(publicKey, authorization, signature)
	}) {
		return errors.New("credential authorization is not signed by any of the credential services that the builder trusts")
	}
	return nil
}

// VerifyAuthorizationExpiration checks that a statement of the
// credential service has not expired.
func VerifyAuthorizationExpiration(message *credentials_pb.Authorization, now time.Time) error {
	if expirationTime := message.GetExpirationTime().AsTime(); !now.Before(expirationTime) {
		return fmt.Errorf("credential authorization expired at %s", expirationTime.Format(time.RFC3339))
	}
	return nil
}

// VerifyBuildAuthorization checks that a statement of the credential
// service is signed by one of the credential services whose public
// keys are provided, and was issued for the grant of the build. Its
// expiration time is not checked.
func VerifyBuildAuthorization(authorization, signature, grant []byte, publicKeys []ed25519.PublicKey) (*credentials_pb.Authorization, error) {
	message, err := ParseAuthorization(authorization)
	if err != nil {
		return nil, err
	}
	if err := VerifyAuthorizationSignature(authorization, signature, publicKeys); err != nil {
		return nil, err
	}
	if grantSHA256 := sha256.Sum256(grant); !bytes.Equal(message.GetGrantSha256(), grantSHA256[:]) {
		return nil, errors.New("credential authorization was not issued for the grant of the build")
	}
	return message, nil
}
