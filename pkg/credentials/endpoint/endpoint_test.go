package endpoint_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"bonanza.build/pkg/credentials/endpoint"
	"bonanza.build/pkg/credentials/helper"
	credentials_pb "bonanza.build/pkg/proto/credentials"

	runner_pb "github.com/buildbarn/bb-remote-execution/pkg/proto/runner"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// fakeCredentialsClient is a client of the credential service that
// records the requests it receives.
type fakeCredentialsClient struct {
	credentials_pb.CredentialsClient

	lock     sync.Mutex
	requests []*credentials_pb.GetCredentialsRequest
	response *credentials_pb.GetCredentialsResponse
	err      error
}

func (c *fakeCredentialsClient) GetCredentials(ctx context.Context, request *credentials_pb.GetCredentialsRequest, opts ...grpc.CallOption) (*credentials_pb.GetCredentialsResponse, error) {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.requests = append(c.requests, request)
	return c.response, c.err
}

// helperPath is the path of bonanza_credential_helper that is
// provided to the factory, and helperExtension is the extension that
// the names under which it is offered to commands should have. The
// helper doesn't need to exist.
var helperPath, helperExtension = "/usr/bin/bonanza_credential_helper", ""

func init() {
	if runtime.GOOS == "windows" {
		helperPath, helperExtension = `C:\bonanza\bonanza_credential_helper.exe`, ".exe"
	}
}

// newFactory creates a Factory whose build directories are located at
// the provided path.
func newFactory(t *testing.T, client credentials_pb.CredentialsClient, buildDirectoriesPath string) endpoint.Factory {
	buildDirectories, scopeWalker := path.EmptyBuilder.Join(path.VoidScopeWalker)
	require.NoError(t, path.Resolve(path.LocalFormat.NewParser(buildDirectoriesPath), scopeWalker))
	return endpoint.NewFactory(client, buildDirectories, path.LocalFormat.NewParser(helperPath))
}

// newBuildDirectories creates a directory that takes the place of the
// one in which the worker exposes the build directories of commands,
// containing a single build directory. Paths of UNIX sockets are
// limited in length, so the directory provided by the test framework
// can't be used. Like the tests of package net, use a directory in
// the temporary directory with a name that is as short as possible.
func newBuildDirectories(t *testing.T) (string, string) {
	buildDirectoriesPath, err := os.MkdirTemp("", "")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(buildDirectoriesPath) })
	buildDirectoryPath := filepath.Join(buildDirectoriesPath, "build")
	require.NoError(t, os.Mkdir(buildDirectoryPath, 0o777))
	require.NoError(t, os.Mkdir(filepath.Join(buildDirectoryPath, "root"), 0o777))
	return buildDirectoriesPath, buildDirectoryPath
}

func TestFactoryWithoutGrant(t *testing.T) {
	// Commands of builds that don't carry a grant should not be
	// offered any credentials. Nothing should be created in their
	// build directories, and their environment variables should be
	// left alone.
	buildDirectoriesPath, buildDirectoryPath := newBuildDirectories(t)
	for _, factory := range []endpoint.Factory{
		newFactory(t, &fakeCredentialsClient{}, buildDirectoriesPath),
		endpoint.UnavailableFactory,
	} {
		e, err := factory.Start(path.MustNewComponent("build"), nil, nil)
		require.NoError(t, err)
		environmentVariables := map[string]*runner_pb.StringTemplate{}
		e.AddEnvironmentVariables(environmentVariables)
		require.Empty(t, environmentVariables)
		require.NoError(t, e.Close())
	}

	entries, err := os.ReadDir(buildDirectoryPath)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "root", entries[0].Name())
}

func TestFactoryWithGrant(t *testing.T) {
	buildDirectoriesPath, buildDirectoryPath := newBuildDirectories(t)
	expires := time.Unix(1800000000, 0)
	client := &fakeCredentialsClient{
		response: credentials_pb.GetCredentialsResponse_builder{
			Headers: []*credentials_pb.Header{
				credentials_pb.Header_builder{
					Name:   "Authorization",
					Values: []string{"Basic YWxhZGRpbjpvcGVuOnNlc2FtZQ=="},
				}.Build(),
			},
			Expires: timestamppb.New(expires),
		}.Build(),
	}
	factory := newFactory(t, client, buildDirectoriesPath)

	e, err := factory.Start(path.MustNewComponent("build"), []byte("grant"), []string{"example.com", "localhost"})
	require.NoError(t, err)

	// While the command runs, the socket should exist next to the
	// input root, together with the helper under the names that
	// tools expect, and a configuration file for Docker that
	// doesn't contain any credentials.
	credentialsPath := filepath.Join(buildDirectoryPath, "credentials")
	credentialsInfo, err := os.Lstat(credentialsPath)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		// Windows doesn't have POSIX file permissions.
		require.Equal(t, os.FileMode(0o700), credentialsInfo.Mode().Perm())
	}
	socketPath := filepath.Join(credentialsPath, "socket")
	socketInfo, err := os.Lstat(socketPath)
	require.NoError(t, err)
	require.Equal(t, os.ModeSocket, socketInfo.Mode().Type())
	for _, name := range []string{"bonanza_credential_helper", "docker-credential-bonanza"} {
		target, err := os.Readlink(filepath.Join(credentialsPath, "bin", name+helperExtension))
		require.NoError(t, err)
		require.Equal(t, helperPath, target)
	}
	dockerConfig, err := os.ReadFile(filepath.Join(credentialsPath, "docker", "config.json"))
	require.NoError(t, err)
	require.JSONEq(t, `{"credsStore": "bonanza"}`, string(dockerConfig))
	entries, err := os.ReadDir(filepath.Join(buildDirectoryPath, "root"))
	require.NoError(t, err)
	require.Empty(t, entries)

	// Requests for hosts that the command may obtain credentials
	// for should be forwarded to the credential service, with the
	// grant of the build attached.
	getCredentials, err := helper.NewSocketCredentialsGetter(socketPath)
	require.NoError(t, err)
	ctx := context.Background()
	headers, gotExpires, err := getCredentials(ctx, "https://example.com/some/repo.git")
	require.NoError(t, err)
	require.Equal(t, http.Header{"Authorization": []string{"Basic YWxhZGRpbjpvcGVuOnNlc2FtZQ=="}}, headers)
	require.True(t, expires.Equal(gotExpires))
	require.Len(t, client.requests, 1)
	testutil.RequireEqualProto(t, credentials_pb.GetCredentialsRequest_builder{
		Grant: []byte("grant"),
		Uri:   "https://example.com/",
	}.Build(), client.requests[0])

	// The port number is not part of the host.
	_, _, err = getCredentials(ctx, "https://localhost:8080/")
	require.NoError(t, err)
	require.Len(t, client.requests, 2)

	// Host names are case insensitive, both in the list of hosts
	// of the action and in requests.
	_, _, err = getCredentials(ctx, "https://EXAMPLE.COM/")
	require.NoError(t, err)
	_, _, err = getCredentials(ctx, "https://LocalHost/")
	require.NoError(t, err)
	require.Len(t, client.requests, 4)

	// Requests for other hosts should be refused without
	// contacting the credential service. Hosts are matched
	// exactly.
	_, _, err = getCredentials(ctx, "https://sub.example.com/")
	testutil.RequireEqualStatus(t, status.Error(codes.PermissionDenied, "Command is not permitted to obtain credentials for host \"sub.example.com\""), err)
	_, _, err = getCredentials(ctx, "https://Example.ORG/")
	testutil.RequireEqualStatus(t, status.Error(codes.PermissionDenied, "Command is not permitted to obtain credentials for host \"example.org\""), err)
	// HTTP clients map non-ASCII host names through IDNA, which
	// may yield another host than lower-casing does.
	_, _, err = getCredentials(ctx, "https://ex\u00e4mple.com/")
	testutil.RequireEqualStatus(t, status.Error(codes.PermissionDenied, "Credentials are not provided for URI \"https://ex\u00e4mple.com/\", as its host name contains non-ASCII characters"), err)
	_, _, err = getCredentials(ctx, "example.com")
	testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "URI \"example.com\" has no host"), err)

	// Credentials are never sent in plain text.
	_, _, err = getCredentials(ctx, "http://example.com/")
	testutil.RequireEqualStatus(t, status.Error(codes.PermissionDenied, "Credentials are only provided for HTTPS, while URI \"http://example.com/\" uses scheme \"http\""), err)
	require.Len(t, client.requests, 4)

	// Refusals don't invalidate the result of the command.
	require.NoError(t, e.Close())
}

func TestFactoryForwardingFailure(t *testing.T) {
	// If credentials that the command may obtain can't be obtained
	// from the credential service, the command may continue
	// without them. Its result is then not the one it yields with
	// credentials, so Close() should report the first failure.
	buildDirectoriesPath, buildDirectoryPath := newBuildDirectories(t)
	client := &fakeCredentialsClient{}
	factory := newFactory(t, client, buildDirectoriesPath)
	e, err := factory.Start(path.MustNewComponent("build"), []byte("grant"), []string{"example.com"})
	require.NoError(t, err)
	socketPath := filepath.Join(buildDirectoryPath, "credentials", "socket")
	getCredentials, err := helper.NewSocketCredentialsGetter(socketPath)
	require.NoError(t, err)
	ctx := context.Background()

	// Errors of the credential service, such as the grant having
	// expired, should be passed on.
	client.lock.Lock()
	client.response = nil
	client.err = status.Error(codes.NotFound, "Grant is unknown or has expired")
	client.lock.Unlock()
	_, _, err = getCredentials(ctx, "https://example.com/")
	testutil.RequireEqualStatus(t, status.Error(codes.NotFound, "Failed to obtain credentials for host \"example.com\" from the credential service: Grant is unknown or has expired"), err)

	client.lock.Lock()
	client.err = status.Error(codes.Unavailable, "Server offline")
	client.lock.Unlock()
	_, _, err = getCredentials(ctx, "https://example.com/")
	testutil.RequireEqualStatus(t, status.Error(codes.Unavailable, "Failed to obtain credentials for host \"example.com\" from the credential service: Server offline"), err)

	// After the command has finished, the socket and all other
	// files should be gone.
	testutil.RequireEqualStatus(t, status.Error(codes.NotFound, "Failed to obtain credentials for host \"example.com\" from the credential service: Grant is unknown or has expired"), e.Close())
	_, err = os.Lstat(socketPath)
	require.True(t, os.IsNotExist(err))
	entries, err := os.ReadDir(buildDirectoryPath)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "root", entries[0].Name())
}

func TestFactoryStartFailure(t *testing.T) {
	// If the endpoint can't be created, nothing should be left
	// behind.
	buildDirectoriesPath, buildDirectoryPath := newBuildDirectories(t)
	factory := newFactory(t, &fakeCredentialsClient{}, buildDirectoriesPath)

	_, err := factory.Start(path.MustNewComponent("nonexistent"), []byte("grant"), nil)
	require.Error(t, err)

	// Hosts that are not each listed once in lower case indicate a
	// bug in the client, and are rejected before anything is
	// created.
	_, err = factory.Start(path.MustNewComponent("build"), []byte("grant"), []string{"Example.com"})
	testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Invalid credential hosts: Host \"Example.com\" is not a lower case ASCII host name"), err)

	// A path that exceeds the maximum length of UNIX socket paths.
	longName := "a_very_long_name_of_a_build_directory_that_exceeds_the_maximum_length_of_paths_of_unix_sockets_on_any_operating_system"
	longBuildDirectoryPath := filepath.Join(buildDirectoriesPath, longName)
	require.NoError(t, os.Mkdir(longBuildDirectoryPath, 0o777))
	_, err = factory.Start(path.MustNewComponent(longName), []byte("grant"), nil)
	require.ErrorContains(t, err, "Failed to create credentials socket")
	entries, err := os.ReadDir(longBuildDirectoryPath)
	require.NoError(t, err)
	require.Empty(t, entries)

	entries, err = os.ReadDir(buildDirectoryPath)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func TestUnavailableFactoryWithGrant(t *testing.T) {
	// Workers that are not configured to offer credentials should
	// reject commands of builds that carry a grant, as running them
	// without credentials would produce a result that is cached
	// under the keys of builds that have access.
	_, err := endpoint.UnavailableFactory.Start(path.MustNewComponent("build"), []byte("grant"), []string{"example.com"})
	testutil.RequireEqualStatus(t, status.Error(codes.FailedPrecondition, "This worker cannot offer credentials to commands, as it is not configured with a credential service and credential helper"), err)
}
