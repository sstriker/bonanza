package main

import (
	"context"
	"net/http"
	"os"
	"time"

	"bonanza.build/pkg/credentials"
	"bonanza.build/pkg/crypto"
	"bonanza.build/pkg/proto/configuration/bonanza_credential_service"
	credentials_pb "bonanza.build/pkg/proto/credentials"

	auth_configuration "github.com/buildbarn/bb-storage/pkg/auth/configuration"
	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/global"
	bb_grpc "github.com/buildbarn/bb-storage/pkg/grpc"
	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func main() {
	program.RunMain(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		if len(os.Args) != 2 {
			return status.Error(codes.InvalidArgument, "Usage: bonanza_credential_service bonanza_credential_service.jsonnet")
		}
		var configuration bonanza_credential_service.ApplicationConfiguration
		if err := util.UnmarshalConfigurationFromFile(os.Args[1], &configuration); err != nil {
			return util.StatusWrapf(err, "Failed to read configuration from %s", os.Args[1])
		}
		lifecycleState, grpcClientFactory, err := global.ApplyConfiguration(configuration.GetGlobal(), dependenciesGroup)
		if err != nil {
			return util.StatusWrap(err, "Failed to apply global configuration options")
		}

		maximumGrantLifetime := configuration.GetMaximumGrantLifetime()
		if err := maximumGrantLifetime.CheckValid(); err != nil {
			return util.StatusWrap(err, "Invalid maximum grant lifetime")
		}
		if maximumGrantLifetime.AsDuration() <= 0 {
			return status.Error(codes.InvalidArgument, "Maximum grant lifetime must be positive")
		}

		authorizationLifetime := 5 * time.Minute
		if d := configuration.GetAuthorizationLifetime(); d != nil {
			if err := d.CheckValid(); err != nil {
				return util.StatusWrap(err, "Invalid authorization lifetime")
			}
			authorizationLifetime = d.AsDuration()
			if authorizationLifetime <= 0 {
				return status.Error(codes.InvalidArgument, "Authorization lifetime must be positive")
			}
		}

		builderAuthorizer, err := auth_configuration.DefaultAuthorizerFactory.NewAuthorizerFromConfiguration(configuration.GetBuilderAuthorizer(), dependenciesGroup, grpcClientFactory)
		if err != nil {
			return util.StatusWrap(err, "Failed to create builder authorizer")
		}

		hostPolicies := make([]credentials.HostPolicy, 0, len(configuration.GetHostPolicies()))
		for i, policyConfiguration := range configuration.GetHostPolicies() {
			buildAuthorizer, err := auth_configuration.DefaultAuthorizerFactory.NewAuthorizerFromConfiguration(policyConfiguration.GetBuildAuthorizer(), dependenciesGroup, grpcClientFactory)
			if err != nil {
				return util.StatusWrapf(err, "Failed to create build authorizer of host policy at index %d", i)
			}
			workerAuthorizer, err := auth_configuration.DefaultAuthorizerFactory.NewAuthorizerFromConfiguration(policyConfiguration.GetWorkerAuthorizer(), dependenciesGroup, grpcClientFactory)
			if err != nil {
				return util.StatusWrapf(err, "Failed to create worker authorizer of host policy at index %d", i)
			}
			hosts, err := credentials.CanonicalHostPatterns(policyConfiguration.GetHosts())
			if err != nil {
				return util.StatusWrapf(err, "Invalid hosts of host policy at index %d", i)
			}
			hostPolicies = append(hostPolicies, credentials.HostPolicy{
				Hosts:            hosts,
				BuildAuthorizer:  buildAuthorizer,
				WorkerAuthorizer: workerAuthorizer,
			})
		}

		serverCredentials := map[string]http.Header{}
		if netrcPath := configuration.GetNetrcPath(); netrcPath != "" {
			netrcData, err := os.ReadFile(netrcPath)
			if err != nil {
				return util.StatusWrapf(err, "Failed to read %#v", netrcPath)
			}
			netrc, err := credentials.ParseNetrc(netrcData)
			if err != nil {
				return util.StatusWrapf(err, "Failed to parse %#v", netrcPath)
			}
			serverCredentials = netrc.GetHeadersForPolicies(hostPolicies)
		}

		// Builds can only use credentials if the service
		// signs statements of the hosts they may access.
		signingKey, err := crypto.ParsePEMWithEd25519PrivateKey([]byte(configuration.GetAuthorizationSigningPrivateKey()))
		if err != nil {
			return util.StatusWrap(err, "Failed to parse authorization signing private key")
		}

		credentialsServer := credentials.NewServer(
			clock.SystemClock,
			maximumGrantLifetime.AsDuration(),
			authorizationLifetime,
			hostPolicies,
			serverCredentials,
			signingKey,
			builderAuthorizer,
		)
		for i, grpcServerConfiguration := range configuration.GetGrpcServers() {
			if err := credentials.CheckServerTransportSecurity(grpcServerConfiguration); err != nil {
				return util.StatusWrapf(err, "Invalid gRPC server at index %d", i)
			}
		}
		if err := bb_grpc.NewServersFromConfigurationAndServe(
			configuration.GetGrpcServers(),
			func(s grpc.ServiceRegistrar) {
				credentials_pb.RegisterCredentialsServer(s, credentialsServer)
			},
			siblingsGroup,
			grpcClientFactory,
		); err != nil {
			return util.StatusWrap(err, "gRPC server failure")
		}

		lifecycleState.MarkReadyAndWait(siblingsGroup)
		return nil
	})
}
