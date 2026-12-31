package build

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/bazelclient/commands"
	"bonanza.build/pkg/bazelclient/credentialhelper"
	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/bazelclient/logging"
	"bonanza.build/pkg/credentials"
	credentials_pb "bonanza.build/pkg/proto/credentials"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

// credentialServiceTimeout returns the maximum amount of time a call
// to the credential service may take, so that the client does not hang
// if the service is not responding. The credential helper for the
// service runs as part of the call, so the timeout extends the one of
// credential helpers by ten seconds, letting helpers use all of the
// time the user permits.
func credentialServiceTimeout(credentialHelpers *credentialhelper.Provider) time.Duration {
	return credentialHelpers.GetTimeout() + 10*time.Second
}

// createCredentialGrant obtains a grant from the credential service
// that the build carries, so that workers can obtain the credentials
// they need on its behalf. Credentials for the hosts provided through
// --credential_host are obtained from the credential helper configured
// for the host, or otherwise read from the user's .netrc file, and
// handed to the credential service. They are never sent to the
// builder.
//
// The response also contains a statement signed by the credential
// service of which hosts the build may obtain credentials for. It
// contains no secrets, and is provided to the builder as the value of
// CredentialAuthorization.
//
// If no credential service is configured, the credential service is
// not contacted, and no grant is returned. No grant is returned either
// if the statement lists no hosts, as the build cannot obtain any
// credentials. Such builds are then indistinguishable from builds
// without a credential service, meaning they evaluate the same keys.
func createCredentialGrant(ctx context.Context, logger logging.Logger, commonFlags *arguments.CommonFlags, credentialHelpers *credentialhelper.Provider, lifetime time.Duration) *credentials_pb.CreateGrantResponse {
	if commonFlags.CredentialService == "" {
		if len(commonFlags.CredentialHost) > 0 {
			logger.Fatal(formatted.Text("--credential_host requires --credential_service to be set"))
		}
		return &credentials_pb.CreateGrantResponse{}
	}

	// The user's credentials are handed to the credential service,
	// so they may only travel over the network encrypted.
	serviceURL, err := url.Parse(commonFlags.CredentialService)
	if err != nil {
		logger.Fatal(formatted.Textf("Invalid --credential_service=%#v: %s", commonFlags.CredentialService, err))
	}
	if !credentialhelper.IsTransportPrivate(serviceURL) {
		logger.Fatal(formatted.Textf("--credential_service=%#v would send credentials in plain text; use grpcs, unix, or grpc to a loopback address", commonFlags.CredentialService))
	}

	// Host names are case insensitive, and are compared in lower
	// case everywhere.
	credentialHosts := map[string]struct{}{}
	for _, value := range commonFlags.CredentialHost {
		hosts, err := parseCredentialHosts("credential_host", value, value)
		if err != nil {
			logger.Fatal(formatted.Text(err.Error()))
		}
		for _, host := range hosts {
			credentialHosts[host] = struct{}{}
		}
	}

	var hostCredentials []*credentials_pb.HostCredentials
	var netrcPath string
	var netrc *credentials.Netrc
	for _, host := range slices.Sorted(maps.Keys(credentialHosts)) {
		// Like Bazel, prefer credentials returned by a credential
		// helper over those in .netrc. Unlike Bazel, which passes
		// the helper the URL that is downloaded, the helper is
		// passed the root URL of the host, as the credentials are
		// used for any URL on the host.
		//
		// Unlike Bazel, which doesn't consult .netrc for hosts
		// for which a credential helper is configured, .netrc
		// is also used if the helper returns no credentials. A
		// helper without a scope, which is what identifies the
		// build to the credential service, would otherwise have
		// to provide the credentials for all of these hosts.
		//
		// TODO: Let grants expire when credentials returned by a
		// helper do, instead of handing out expired credentials.
		hostURL := &url.URL{Scheme: "https", Host: host, Path: "/"}
		var headers map[string][]string
		if credentialHelpers.HasHelper(hostURL) {
			var err error
			headers, err = credentialHelpers.GetHeaders(ctx, hostURL)
			if err != nil {
				logger.Fatal(formatted.Textf("Failed to obtain credentials for --credential_host=%#v: %s", host, err))
			}
		}
		hasHeaders := false
		for _, values := range headers {
			hasHeaders = hasHeaders || len(values) > 0
		}
		if !hasHeaders {
			if netrc == nil {
				netrcPath, netrc = readNetrc(logger)
			}
			// Like Bazel, the default entry applies to
			// hosts without a machine entry.
			var ok bool
			headers, ok = netrc.GetHeaders(host)
			if !ok {
				logger.Fatal(formatted.Textf("No credential helper provides credentials for --credential_host=%#v, and %#v contains no credentials for it", host, netrcPath))
			}
		}
		hostCredentials = append(hostCredentials, credentials_pb.HostCredentials_builder{
			Host:    host,
			Headers: credentials.HeadersToProto(headers),
		}.Build())
	}

	credentialServiceConnection, err := commands.NewGRPCClient(commonFlags.CredentialService, credentialHelpers)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to create gRPC client for --credential_service=%#v: %s", commonFlags.CredentialService, err))
	}
	defer credentialServiceConnection.Close()
	createCtx, cancel := context.WithTimeout(ctx, credentialServiceTimeout(credentialHelpers))
	defer cancel()
	response, err := credentials_pb.NewCredentialsClient(credentialServiceConnection).CreateGrant(createCtx, credentials_pb.CreateGrantRequest_builder{
		HostCredentials: hostCredentials,
		Lifetime:        durationpb.New(lifetime),
	}.Build())
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to create credential grant: %s", err))
	}

	// The build can't use a grant whose statement is invalid, so
	// don't let it linger. Failures to revoke are ignored, as the
	// grant expires regardless.
	failWithGrant := func(message formatted.Node) {
		revokeCredentialGrant(ctx, commonFlags, credentialHelpers, response.GetGrant())
		logger.Fatal(message)
	}
	if len(response.GetAuthorization()) == 0 {
		failWithGrant(formatted.Text("Credential service returned a grant without a statement of the hosts the build may access"))
	}
	var authorization credentials_pb.Authorization
	if err := proto.Unmarshal(response.GetAuthorization(), &authorization); err != nil {
		failWithGrant(formatted.Textf("Credential service returned an invalid authorization: %s", err))
	}

	// The service leaves out hosts for which the policy doesn't
	// permit this build to obtain credentials. The build continues
	// without them, as it may not need them, such as a build of a
	// pull request that only accesses public hosts.
	for _, host := range slices.Sorted(maps.Keys(credentialHosts)) {
		if !slices.Contains(authorization.GetHosts(), host) {
			logger.Warning(formatted.Textf("The credential service refused credentials for --credential_host=%#v, as its policy does not permit this build to obtain them", host))
		}
	}
	if len(authorization.GetHosts()) == 0 {
		// The grant is of no use, so don't let it linger.
		if err := revokeCredentialGrant(ctx, commonFlags, credentialHelpers, response.GetGrant()); err != nil {
			logger.Error(formatted.Textf("Failed to revoke unused credential grant: %s", err))
		}
		return &credentials_pb.CreateGrantResponse{}
	}
	return response
}

// parseCredentialHosts parses a comma separated list of host names that
// is part of the value of a flag. Host names are case insensitive, and
// are returned in lower case, sorted and unique.
func parseCredentialHosts(flagName, flag, value string) ([]string, error) {
	hosts := map[string]struct{}{}
	for _, host := range strings.Split(value, ",") {
		if host == "" {
			continue
		}
		canonicalHost, ok := credentials.CanonicalHost(host)
		if !ok || strings.ContainsAny(host, "/:@=") {
			return nil, fmt.Errorf("--%s=%s: %#v is not an ASCII host name", flagName, flag, host)
		}
		hosts[canonicalHost] = struct{}{}
	}
	return slices.Sorted(maps.Keys(hosts)), nil
}

// revokeCredentialGrant revokes a grant at the credential service, so
// that it can no longer be used to obtain credentials.
func revokeCredentialGrant(ctx context.Context, commonFlags *arguments.CommonFlags, credentialHelpers *credentialhelper.Provider, grant []byte) error {
	credentialServiceConnection, err := commands.NewGRPCClient(commonFlags.CredentialService, credentialHelpers)
	if err != nil {
		return err
	}
	defer credentialServiceConnection.Close()
	ctx, cancel := context.WithTimeout(ctx, credentialServiceTimeout(credentialHelpers))
	defer cancel()
	_, err = credentials_pb.NewCredentialsClient(credentialServiceConnection).RevokeGrant(ctx, credentials_pb.RevokeGrantRequest_builder{
		Grant: grant,
	}.Build())
	return err
}

// revokeCredentialGrantOnInterrupt revokes the grant of the build if
// the user interrupts the client while the build runs. The returned
// function stops watching for interrupts.
func revokeCredentialGrantOnInterrupt(logger logging.Logger, commonFlags *arguments.CommonFlags, credentialHelpers *credentialhelper.Provider, grant []byte) func() {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		select {
		case <-done:
		case <-signals:
			// Let another interrupt terminate the client
			// right away, without waiting for the grant to
			// be revoked.
			signal.Stop(signals)
			if err := revokeCredentialGrant(context.Background(), commonFlags, credentialHelpers, grant); err != nil {
				logger.Fatal(formatted.Textf("Interrupted, and failed to revoke the credential grant of the build: %s", err))
			}
			logger.Fatal(formatted.Text("Interrupted, and revoked the credential grant of the build"))
		}
	}()
	return func() {
		signal.Stop(signals)
		close(done)
	}
}

var netrcFilename = path.UNIXFormat.NewParser(".netrc")

// readNetrc reads the user's .netrc file, located the same way Bazel
// does, and returns its path and contents.
func readNetrc(logger logging.Logger) (string, *credentials.Netrc) {
	netrcPath := os.Getenv("NETRC")
	if netrcPath == "" {
		homeDirectory, err := os.UserHomeDir()
		if err != nil {
			logger.Fatal(formatted.Textf("Failed to obtain home directory to locate .netrc: %s", err))
		}
		homeNetrcPath, scopeWalker := path.EmptyBuilder.Join(path.VoidScopeWalker)
		if err := path.Resolve(path.LocalFormat.NewParser(homeDirectory), scopeWalker); err != nil {
			logger.Fatal(formatted.Textf("Failed to resolve home directory %#v: %s", homeDirectory, err))
		}
		homeNetrcPath, scopeWalker = homeNetrcPath.Join(path.VoidScopeWalker)
		if err := path.Resolve(netrcFilename, scopeWalker); err != nil {
			logger.Fatal(formatted.Textf("Failed to resolve .netrc in home directory %#v: %s", homeDirectory, err))
		}
		netrcPath, err = path.LocalFormat.GetString(homeNetrcPath)
		if err != nil {
			logger.Fatal(formatted.Textf("Failed to stringify path of .netrc in home directory %#v: %s", homeDirectory, err))
		}
	}
	netrcData, err := os.ReadFile(netrcPath)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to read %#v: %s", netrcPath, err))
	}
	netrc, err := credentials.ParseNetrc(netrcData)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to parse %#v: %s", netrcPath, err))
	}
	return netrcPath, netrc
}

// grantRevokingLogger is a decorator for Logger that revokes the grant
// of the build before exiting with a fatal error, as exiting skips any
// deferred cleanup. A grant that a build never uses would otherwise
// remain valid until it expires.
type grantRevokingLogger struct {
	logging.Logger
	revoke func()
}

func (l grantRevokingLogger) Fatal(message formatted.Node) {
	l.revoke()
	l.Logger.Fatal(message)
}
