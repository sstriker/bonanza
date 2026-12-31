package build

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"testing"
	"time"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/bazelclient/credentialhelper"
	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/bazelclient/logging"
	credentials_pb "bonanza.build/pkg/proto/credentials"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// helperDelayEnvironmentVariable causes the test binary to act as a
// credential helper, which takes the provided amount of time to
// respond to requests for credentials for gRPC services.
const helperDelayEnvironmentVariable = "BONANZA_TEST_CREDENTIAL_HELPER_DELAY"

func TestMain(m *testing.M) {
	if delay := os.Getenv(helperDelayEnvironmentVariable); delay != "" {
		os.Exit(runHelper(delay))
	}
	os.Exit(m.Run())
}

func runHelper(delay string) int {
	duration, err := time.ParseDuration(delay)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	var request struct {
		URI string `json:"uri"`
	}
	if err := json.NewDecoder(os.Stdin).Decode(&request); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	u, err := url.Parse(request.URI)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if u.Scheme == "grpc" {
		time.Sleep(duration)
		fmt.Print(`{"headers":{}}`)
	} else {
		fmt.Print(`{"headers":{"Authorization":["Bearer token"]}}`)
	}
	return 0
}

func TestParseCredentialHosts(t *testing.T) {
	hosts, err := parseCredentialHosts("credential_host", "GitHub.com,example.com,github.com", "GitHub.com,example.com,github.com")
	require.NoError(t, err)
	require.Equal(t, []string{"example.com", "github.com"}, hosts)

	// URLs and host names with ports are rejected early, instead
	// of failing once credentials are requested for them.
	_, err = parseCredentialHosts("credential_host", "https://github.com", "https://github.com")
	require.EqualError(t, err, "--credential_host=https://github.com: \"https://github.com\" is not an ASCII host name")

	// "İ" lower-cases to "i", while HTTP clients map it through
	// IDNA to another host.
	_, err = parseCredentialHosts("credential_host", "g\u0130thub.com", "g\u0130thub.com")
	require.EqualError(t, err, "--credential_host=g\u0130thub.com: \"g\u0130thub.com\" is not an ASCII host name")
}

// fakeCredentialsServer hands out a grant for github.com.
type fakeCredentialsServer struct {
	credentials_pb.UnimplementedCredentialsServer
}

func (fakeCredentialsServer) CreateGrant(ctx context.Context, request *credentials_pb.CreateGrantRequest) (*credentials_pb.CreateGrantResponse, error) {
	authorization, err := proto.Marshal(credentials_pb.Authorization_builder{
		Hosts: []string{"github.com"},
	}.Build())
	if err != nil {
		return nil, err
	}
	return credentials_pb.CreateGrantResponse_builder{
		Grant:         []byte("grant"),
		Authorization: authorization,
	}.Build(), nil
}

func TestCreateCredentialGrantSlowHelper(t *testing.T) {
	// The credential helper for the credential service runs as
	// part of the call to CreateGrant. A helper that takes longer
	// than ten seconds, but stays within the timeout of credential
	// helpers, should still yield a grant.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	credentials_pb.RegisterCredentialsServer(server, fakeCredentialsServer{})
	go server.Serve(listener)
	defer server.Stop()

	helper, err := os.Executable()
	require.NoError(t, err)
	t.Setenv(helperDelayEnvironmentVariable, "11s")
	credentialHelpers, err := credentialhelper.NewProviderFromFlags([]string{helper}, 20*time.Second, 0, nil, clock.SystemClock)
	require.NoError(t, err)

	response := createCredentialGrant(
		context.Background(),
		logging.NewConsoleLogger(os.Stderr, formatted.WritePlainText),
		&arguments.CommonFlags{
			CredentialService: "grpc://" + listener.Addr().String(),
			CredentialHost:    []string{"github.com"},
		},
		credentialHelpers,
		time.Hour,
	)
	require.Equal(t, []byte("grant"), response.GetGrant())
}
