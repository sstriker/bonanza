package build

import (
	"context"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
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

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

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
	if serviceURL, err := url.Parse(commonFlags.CredentialService); err == nil && serviceURL.Scheme == "grpc" {
		if ip := net.ParseIP(serviceURL.Hostname()); serviceURL.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
			logger.Fatal(formatted.Textf("--credential_service=%#v would send credentials in plain text; use grpcs, unix, or grpc to a loopback address", commonFlags.CredentialService))
		}
	}

	// Host names are case insensitive, and are compared in lower
	// case everywhere.
	credentialHosts := map[string]struct{}{}
	for _, host := range commonFlags.CredentialHost {
		credentialHosts[strings.ToLower(host)] = struct{}{}
	}

	var hostCredentials []*credentials_pb.HostCredentials
	var netrcPath string
	var netrcHeaders map[string]http.Header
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
			if netrcHeaders == nil {
				netrcPath, netrcHeaders = readNetrc(logger)
			}
			var ok bool
			headers, ok = netrcHeaders[host]
			if !ok {
				logger.Fatal(formatted.Textf("No credential helper provides credentials for --credential_host=%#v, and %#v contains no credentials for it", host, netrcPath))
			}
		}
		var headerMessages []*credentials_pb.Header
		for _, name := range slices.Sorted(maps.Keys(headers)) {
			headerMessages = append(headerMessages, credentials_pb.Header_builder{
				Name:   name,
				Values: headers[name],
			}.Build())
		}
		hostCredentials = append(hostCredentials, credentials_pb.HostCredentials_builder{
			Host:    host,
			Headers: headerMessages,
		}.Build())
	}

	credentialServiceConnection, err := commands.NewGRPCClient(commonFlags.CredentialService, credentialHelpers)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to create gRPC client for --credential_service=%#v: %s", commonFlags.CredentialService, err))
	}
	defer credentialServiceConnection.Close()
	response, err := credentials_pb.NewCredentialsClient(credentialServiceConnection).CreateGrant(ctx, credentials_pb.CreateGrantRequest_builder{
		HostCredentials: hostCredentials,
		Lifetime:        durationpb.New(lifetime),
	}.Build())
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to create credential grant: %s", err))
	}

	if len(response.GetAuthorization()) == 0 {
		logger.Fatal(formatted.Text("Credential service returned a grant without a statement of the hosts the build may access"))
	}
	var authorization credentials_pb.Authorization
	if err := proto.Unmarshal(response.GetAuthorization(), &authorization); err != nil {
		logger.Fatal(formatted.Textf("Credential service returned an invalid authorization: %s", err))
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

// revokeCredentialGrant revokes a grant at the credential service, so
// that it can no longer be used to obtain credentials.
func revokeCredentialGrant(ctx context.Context, commonFlags *arguments.CommonFlags, credentialHelpers *credentialhelper.Provider, grant []byte) error {
	credentialServiceConnection, err := commands.NewGRPCClient(commonFlags.CredentialService, credentialHelpers)
	if err != nil {
		return err
	}
	defer credentialServiceConnection.Close()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err = credentials_pb.NewCredentialsClient(credentialServiceConnection).RevokeGrant(ctx, credentials_pb.RevokeGrantRequest_builder{
		Grant: grant,
	}.Build())
	return err
}

// revokeCredentialGrantOnInterrupt revokes the grant of the build if
// the user interrupts the client while the build runs. A client that
// merely disconnects revokes nothing: the builder revokes the grant
// when the build ends. The returned function stops watching for
// interrupts.
func revokeCredentialGrantOnInterrupt(logger logging.Logger, commonFlags *arguments.CommonFlags, credentialHelpers *credentialhelper.Provider, grant []byte) func() {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		select {
		case <-done:
		case <-signals:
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

// readNetrc reads the user's .netrc file, located the same way Bazel
// does, and returns the headers it provides for each host.
func readNetrc(logger logging.Logger) (string, map[string]http.Header) {
	netrcPath := os.Getenv("NETRC")
	if netrcPath == "" {
		homeDirectory, err := os.UserHomeDir()
		if err != nil {
			logger.Fatal(formatted.Textf("Failed to obtain home directory to locate .netrc: %s", err))
		}
		netrcPath = filepath.Join(homeDirectory, ".netrc")
	}
	netrcData, err := os.ReadFile(netrcPath)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to read %#v: %s", netrcPath, err))
	}
	netrcHeaders, err := credentials.ParseNetrc(netrcData)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to parse %#v: %s", netrcPath, err))
	}
	return netrcPath, netrcHeaders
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
