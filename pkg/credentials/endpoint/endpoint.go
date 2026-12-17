package endpoint

import (
	"context"
	"net"
	"net/url"
	"runtime"
	"sync"

	"bonanza.build/pkg/credentials"
	credentials_pb "bonanza.build/pkg/proto/credentials"

	runner_pb "github.com/buildbarn/bb-remote-execution/pkg/proto/runner"
	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	// DirectoryName is the name of the directory that is created
	// inside the build directory of a command that is offered
	// credentials. It is a sibling of the input root directory,
	// meaning that it is never captured as an output of the
	// command.
	DirectoryName = path.MustNewComponent("credentials")

	// SocketName is the name of the UNIX socket inside the
	// directory on which the CommandCredentials service is served.
	SocketName = path.MustNewComponent("socket")

	// HelperDirectoryName is the name of the directory inside the
	// directory that needs to be added to PATH. It contains
	// bonanza_credential_helper under the names HelperName and
	// DockerHelperName.
	HelperDirectoryName = path.MustNewComponent("bin")

	// DockerConfigDirectoryName is the name of the directory inside
	// the directory to which DOCKER_CONFIG can be pointed. It
	// contains a config.json that makes Docker clients use
	// DockerHelperName for all registries.
	DockerConfigDirectoryName = path.MustNewComponent("docker")

	dockerConfigName = path.MustNewComponent("config.json")
)

const (
	// HelperName is the name under which bonanza_credential_helper
	// acts as a credential helper for Bazel and Git.
	HelperName = "bonanza_credential_helper"

	// DockerHelperName is the name under which
	// bonanza_credential_helper acts as a credential helper for
	// Docker. Docker runs the credential helper named "bonanza"
	// as "docker-credential-bonanza".
	DockerHelperName = "docker-credential-bonanza"

	dockerConfig = "{\"credsStore\": \"bonanza\"}\n"
)

// Factory of endpoints through which commands can obtain credentials.
type Factory interface {
	// Start offering credentials to a command whose build
	// directory has the provided name. The command may only obtain
	// credentials for the provided hosts, on behalf of the build
	// that was issued the grant. Commands of builds that don't
	// carry a grant are not offered any credentials.
	Start(buildDirectoryName path.Component, grant []byte, hosts []string) (Endpoint, error)
}

// Endpoint through which a single command can obtain credentials.
type Endpoint interface {
	// AddEnvironmentVariables adds the environment variables to
	// those of the command that let it, and the tools that it
	// runs, obtain credentials from the endpoint.
	AddEnvironmentVariables(environmentVariables map[string]*runner_pb.StringTemplate)

	// Close the endpoint. It must be called exactly once, after the
	// command has finished. An error is returned if credentials that
	// the command was permitted to obtain could not be obtained.
	// The command may then have continued without them, meaning
	// that its result is not the one it yields with credentials.
	// Such a result must not be returned, as it would be cached
	// under the keys of builds that have access.
	Close() error
}

type noCredentialsEndpoint struct{}

func (noCredentialsEndpoint) AddEnvironmentVariables(environmentVariables map[string]*runner_pb.StringTemplate) {
}

func (noCredentialsEndpoint) Close() error {
	return nil
}

type unavailableFactory struct{}

// UnavailableFactory is a Factory for workers that are not configured
// with a credential service and credential helper. It rejects commands
// of builds that carry a grant, as running them without credentials
// would produce a result that is cached under keys of builds that have
// access.
var UnavailableFactory Factory = unavailableFactory{}

func (unavailableFactory) Start(buildDirectoryName path.Component, grant []byte, hosts []string) (Endpoint, error) {
	if len(grant) == 0 {
		return noCredentialsEndpoint{}, nil
	}
	return nil, status.Error(codes.FailedPrecondition, "This worker cannot offer credentials to commands, as it is not configured with a credential service and credential helper")
}

type socketFactory struct {
	client               credentials_pb.CredentialsClient
	buildDirectoriesPath *path.Builder
	helperPath           path.Parser
}

// NewFactory creates a Factory of endpoints through which commands can
// obtain credentials from a credential service.
//
// The path at which the worker can access the build directories of
// commands needs to be provided, as UNIX sockets can only be created
// through the operating system. helperPath is the path at which
// commands can access the bonanza_credential_helper executable.
//
// For commands of builds that carry a grant, the factory creates a
// directory inside the build directory, containing a UNIX socket on
// which credentials are served.
//
// The endpoint is only as private as the build directory of the
// command. Any process that can reach the socket can obtain the
// credentials that the command may obtain. If the runner runs all
// commands as the same user, without placing them in separate
// namespaces, a command can find the build directories of commands
// that run concurrently on the same worker (e.g., through /proc), and
// connect to their sockets. Handing the command a secret to present
// would not prevent this, as such a process can read it from
// /proc/<pid>/environ just the same. Endpoints should therefore only
// be enabled on workers that isolate commands from each other, and
// the host policies of the credential service should only let those
// workers receive credentials.
//
// TODO: Verify the peer of each connection using SO_PEERCRED against
// the process tree of the command, so that other processes are
// refused even if they can reach the socket.
func NewFactory(client credentials_pb.CredentialsClient, buildDirectoriesPath *path.Builder, helperPath path.Parser) Factory {
	return &socketFactory{
		client:               client,
		buildDirectoriesPath: buildDirectoriesPath,
		helperPath:           helperPath,
	}
}

func (f *socketFactory) Start(buildDirectoryName path.Component, grant []byte, hosts []string) (Endpoint, error) {
	if len(grant) == 0 {
		return noCredentialsEndpoint{}, nil
	}
	permittedHosts, err := credentials.NewHostSet(hosts)
	if err != nil {
		return nil, util.StatusWrap(err, "Invalid credential hosts")
	}

	socketPath, scopeWalker := f.buildDirectoriesPath.Join(path.VoidScopeWalker)
	if err := path.Resolve(path.ComponentPath{buildDirectoryName, DirectoryName, SocketName}, scopeWalker); err != nil {
		return nil, util.StatusWrap(err, "Failed to resolve path of credentials socket")
	}
	socketPathString, err := path.LocalFormat.GetString(socketPath)
	if err != nil {
		return nil, util.StatusWrap(err, "Failed to stringify path of credentials socket")
	}

	buildDirectories, err := filesystem.NewLocalDirectory(f.buildDirectoriesPath)
	if err != nil {
		return nil, util.StatusWrap(err, "Failed to open build directories")
	}
	buildDirectory, err := buildDirectories.EnterDirectory(buildDirectoryName)
	buildDirectories.Close()
	if err != nil {
		return nil, util.StatusWrap(err, "Failed to open build directory")
	}

	// Request permissions that only grant access to the owner. The
	// virtual file system in which build directories reside does
	// not store permissions: it reports all files as being owned
	// by the user that the worker is configured to use for build
	// directories, which is the one the runner runs commands as,
	// and as being accessible to anyone. Permissions therefore
	// don't get in the way of runners that run commands as
	// another user than the worker's, but they don't keep other
	// users out either. What does is that the mount as a whole is
	// only accessible to other users if the worker is configured
	// to permit it, and that the directory containing the build
	// directories cannot be listed.
	if err := buildDirectory.Mkdir(DirectoryName, 0o700); err != nil {
		buildDirectory.Close()
		return nil, util.StatusWrap(err, "Failed to create credentials directory")
	}
	e := &socketEndpoint{
		buildDirectory:     buildDirectory,
		buildDirectoryName: buildDirectoryName,
		client:             f.client,
		grant:              grant,
		permittedHosts:     permittedHosts,
	}
	if err := e.start(f.helperPath, socketPathString); err != nil {
		buildDirectory.RemoveAll(DirectoryName)
		buildDirectory.Close()
		return nil, err
	}
	return e, nil
}

type socketEndpoint struct {
	credentials_pb.UnimplementedCommandCredentialsServer

	buildDirectory     filesystem.DirectoryCloser
	buildDirectoryName path.Component
	client             credentials_pb.CredentialsClient
	grant              []byte
	permittedHosts     map[string]struct{}
	server             *grpc.Server

	lock          sync.Mutex
	errForwarding error
}

// helperExtension is the extension of the names under which
// bonanza_credential_helper is offered. On Windows, files are only
// found in PATH if their names have an extension listed in PATHEXT.
// bonanza_credential_helper is built with Go, which gives executables
// the extension ".exe" there.
//
// TODO: Derive the extension from the name of the helper that the
// worker is configured with, so that wrappers having another
// extension can be used.
func helperExtension() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

func (e *socketEndpoint) start(helperPath path.Parser, socketPath string) error {
	directory, err := e.buildDirectory.EnterDirectory(DirectoryName)
	if err != nil {
		return util.StatusWrap(err, "Failed to open credentials directory")
	}
	defer directory.Close()

	// Let the helper be found in PATH under the names that Bazel,
	// Git and Docker expect.
	if err := directory.Mkdir(HelperDirectoryName, 0o700); err != nil {
		return util.StatusWrap(err, "Failed to create credential helper directory")
	}
	helperDirectory, err := directory.EnterDirectory(HelperDirectoryName)
	if err != nil {
		return util.StatusWrap(err, "Failed to open credential helper directory")
	}
	defer helperDirectory.Close()
	for _, name := range []string{HelperName, DockerHelperName} {
		if err := helperDirectory.Symlink(helperPath, path.MustNewComponent(name+helperExtension())); err != nil {
			return util.StatusWrapf(err, "Failed to create symbolic link for credential helper %#v", name)
		}
	}

	// Configuration that makes Docker clients use the helper. It
	// does not contain any credentials.
	if err := directory.Mkdir(DockerConfigDirectoryName, 0o700); err != nil {
		return util.StatusWrap(err, "Failed to create Docker configuration directory")
	}
	dockerConfigDirectory, err := directory.EnterDirectory(DockerConfigDirectoryName)
	if err != nil {
		return util.StatusWrap(err, "Failed to open Docker configuration directory")
	}
	defer dockerConfigDirectory.Close()
	dockerConfigFile, err := dockerConfigDirectory.OpenWrite(dockerConfigName, filesystem.CreateExcl(0o600))
	if err != nil {
		return util.StatusWrap(err, "Failed to create Docker configuration file")
	}
	_, errWrite := dockerConfigFile.WriteAt([]byte(dockerConfig), 0)
	errClose := dockerConfigFile.Close()
	if errWrite != nil {
		return util.StatusWrap(errWrite, "Failed to write Docker configuration file")
	}
	if errClose != nil {
		return util.StatusWrap(errClose, "Failed to close Docker configuration file")
	}

	// UNIX sockets can only be created through a path.
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return util.StatusWrap(err, "Failed to create credentials socket")
	}
	// Let Close() wait for requests in flight, so that it reports
	// failures to forward them.
	e.server = grpc.NewServer(grpc.WaitForHandlers(true))
	credentials_pb.RegisterCommandCredentialsServer(e.server, e)
	go e.server.Serve(listener)
	return nil
}

func (e *socketEndpoint) AddEnvironmentVariables(environmentVariables map[string]*runner_pb.StringTemplate) {
	addEnvironmentVariables(environmentVariables, e.buildDirectoryName)
}

// Close the endpoint, removing the UNIX socket and all other files
// that were created in the build directory of the command.
func (e *socketEndpoint) Close() error {
	// This also removes the socket from the file system.
	e.server.Stop()
	e.buildDirectory.RemoveAll(DirectoryName)
	e.buildDirectory.Close()

	e.lock.Lock()
	defer e.lock.Unlock()
	return e.errForwarding
}

// GetCredentials is called by bonanza_credential_helper to obtain the
// credentials that the command needs to access a URI.
func (e *socketEndpoint) GetCredentials(ctx context.Context, request *credentials_pb.GetCommandCredentialsRequest) (*credentials_pb.GetCredentialsResponse, error) {
	uri, err := url.Parse(request.GetUri())
	if err != nil {
		return nil, util.StatusWrapWithCode(err, codes.InvalidArgument, "Invalid URI")
	}
	host, ok := credentials.CanonicalHost(uri.Hostname())
	if !ok {
		// PermissionDenied lets Docker fall back to anonymous pulls.
		return nil, status.Errorf(codes.PermissionDenied, "Credentials are not provided for URI %#v, as its host name contains non-ASCII characters", request.GetUri())
	}
	if host == "" {
		return nil, status.Errorf(codes.InvalidArgument, "URI %#v has no host", request.GetUri())
	}

	// Refusals only depend on the hosts the action lists, which
	// are those the build may access, and on which the result of
	// the command is keyed. They don't invalidate the result.
	// Don't let the credential service know about hosts for which
	// the command may not obtain credentials, and never let
	// credentials be sent in plain text.
	if uri.Scheme != "https" {
		return nil, status.Errorf(codes.PermissionDenied, "Credentials are only provided for HTTPS, while URI %#v uses scheme %#v", request.GetUri(), uri.Scheme)
	}
	if _, ok := e.permittedHosts[host]; !ok {
		return nil, status.Errorf(codes.PermissionDenied, "Command is not permitted to obtain credentials for host %#v", host)
	}

	// Only send the scheme and host, as the path and any user
	// information are of no concern to the credential service.
	response, err := e.client.GetCredentials(ctx, credentials_pb.GetCredentialsRequest_builder{
		Grant: e.grant,
		Uri:   (&url.URL{Scheme: "https", Host: host, Path: "/"}).String(),
	}.Build())
	if err != nil {
		err = util.StatusWrapf(err, "Failed to obtain credentials for host %#v from the credential service", host)
		e.lock.Lock()
		if e.errForwarding == nil {
			e.errForwarding = err
		}
		e.lock.Unlock()
		return nil, err
	}
	return response, nil
}
