package main

import (
	"context"
	"encoding/json"
	"os"

	"bonanza.build/pkg/crypto"
	"bonanza.build/pkg/encoding/protorecord/reflection"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/buffered"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_graphanalysis "bonanza.build/pkg/model/evaluation/graphanalysis"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	model_parser "bonanza.build/pkg/model/parser"
	"bonanza.build/pkg/proto/configuration/bonanza_graph_analyzer"
	model_graphanalysis_pb "bonanza.build/pkg/proto/model/evaluation/graphanalysis"
	remoteworker_pb "bonanza.build/pkg/proto/remoteworker"
	dag_pb "bonanza.build/pkg/proto/storage/dag"
	object_pb "bonanza.build/pkg/proto/storage/object"
	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/remoteworker"
	"bonanza.build/pkg/storage/object"
	object_existenceprecondition "bonanza.build/pkg/storage/object/existenceprecondition"
	object_grpc "bonanza.build/pkg/storage/object/grpc"
	object_local "bonanza.build/pkg/storage/object/local"
	object_readcaching "bonanza.build/pkg/storage/object/readcaching"
	tag_grpc "bonanza.build/pkg/storage/tag/grpc"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/global"
	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/buildbarn/bb-storage/pkg/random"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/buildbarn/bb-storage/pkg/x509"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func main() {
	program.RunMain(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		if len(os.Args) != 2 {
			return status.Error(codes.InvalidArgument, "Usage: bonanza_graph_analyzer bonanza_graph_analyzer.jsonnet")
		}
		var configuration bonanza_graph_analyzer.ApplicationConfiguration
		if err := util.UnmarshalConfigurationFromFile(os.Args[1], &configuration); err != nil {
			return util.StatusWrapf(err, "Failed to read configuration from %s", os.Args[1])
		}
		lifecycleState, grpcClientFactory, err := global.ApplyConfiguration(configuration.GetGlobal(), dependenciesGroup)
		if err != nil {
			return util.StatusWrap(err, "Failed to apply global configuration options")
		}

		storageGRPCClient, err := grpcClientFactory.NewClientFromConfiguration(configuration.GetStorageGrpcClient(), dependenciesGroup)
		if err != nil {
			return util.StatusWrap(err, "Failed to create storage gRPC client")
		}
		objectDownloader := object_existenceprecondition.NewDownloader(
			object_grpc.NewDownloader(
				object_pb.NewDownloaderClient(storageGRPCClient),
			),
		)
		if localObjectStoreConfiguration := configuration.GetLocalObjectStore(); localObjectStoreConfiguration != nil {
			localObjectStore, err := object_local.NewStoreFromConfiguration(
				dependenciesGroup,
				localObjectStoreConfiguration,
				/* leaseTracking = */ nil,
			)
			if err != nil {
				return util.StatusWrap(err, "Failed to create local object store")
			}
			objectDownloader = object_readcaching.NewDownloader(
				objectDownloader,
				localObjectStore,
			)
		}

		parsedObjectPool, err := model_parser.NewParsedObjectPoolFromConfiguration(configuration.GetParsedObjectPool())
		if err != nil {
			return util.StatusWrap(err, "Failed to create parsed object pool")
		}

		remoteWorkerConnection, err := grpcClientFactory.NewClientFromConfiguration(configuration.GetRemoteWorkerGrpcClient(), dependenciesGroup)
		if err != nil {
			return util.StatusWrap(err, "Failed to create remote worker RPC client")
		}
		remoteWorkerClient := remoteworker_pb.NewOperationQueueClient(remoteWorkerConnection)

		platformPrivateKeys, err := remoteworker.ParsePlatformPrivateKeys(configuration.GetPlatformPrivateKeys())
		if err != nil {
			return err
		}
		clientCertificateVerifier, err := x509.NewClientCertificateVerifierFromConfiguration(configuration.GetClientCertificateVerifier(), dependenciesGroup)
		if err != nil {
			return err
		}
		workerName, err := json.Marshal(configuration.GetWorkerId())
		if err != nil {
			return util.StatusWrap(err, "Failed to marshal worker ID")
		}

		cacheTagSignaturePrivateKey, err := crypto.ParsePEMWithEd25519PrivateKey([]byte(configuration.GetCacheTagSignaturePrivateKey()))
		if err != nil {
			return util.StatusWrap(err, "Failed to create cache tag signature private key")
		}

		bufferedObjectsLimit := configuration.GetBufferedObjectsLimit()
		if bufferedObjectsLimit == nil {
			return status.Error(codes.InvalidArgument, "No buffered objects limit provided")
		}
		cacheLookupResultIndirectionMaximumAge := configuration.GetCacheLookupResultIndirectionMaximumAge()
		if err := cacheLookupResultIndirectionMaximumAge.CheckValid(); err != nil {
			return util.StatusWrapWithCode(err, codes.InvalidArgument, "Invalid cache lookup result indirection maximum age")
		}
		binaryEncoderFactory := model_encoding.NewBinaryEncoderFactory(configuration.GetPermitUnencryptedBinaryEncoders())

		// Registry of the types of evaluation keys, so that keys
		// can be displayed when leaks of metadata are detected.
		keyRegistry := util.Must(reflection.NewRegistry(model_graphanalysis_pb.GraphanalysisFileDescriptor))

		client, err := remoteworker.NewClient(
			remoteWorkerClient,
			remoteworker.NewProtoExecutor(
				model_executewithstorage.NewExecutor(
					model_evaluation.NewExecutor(
						objectDownloader,
						model_graphanalysis.NewBaseComputerFactory[buffered.Reference, *model_core.LeakCheckingReferenceMetadata[buffered.ReferenceMetadata]](
							binaryEncoderFactory,
						),
						model_evaluation.NewSimpleRecursiveComputerEvaluationQueuesFactory[buffered.Reference, buffered.ReferenceMetadata](configuration.GetEvaluationConcurrency()),
						parsedObjectPool,
						dag_pb.NewUploaderClient(storageGRPCClient),
						object.NewLimit(bufferedObjectsLimit),
						configuration.GetBufferedObjectsCacheReplacementPolicy(),
						tag_grpc.NewResolver(
							tag_pb.NewResolverClient(storageGRPCClient),
							/* leaseValidationContextSource = */ nil,
						),
						cacheTagSignaturePrivateKey,
						configuration.GetUploadConcurrency(),
						/* maximumAwaitingUploadKeys = */ 0,
						/* maximumResidentKeys = */ 0,
						cacheLookupResultIndirectionMaximumAge.AsDuration(),
						configuration.GetMinimumCachedGraphletHeight(),
						binaryEncoderFactory,
						clock.SystemClock,
						keyRegistry,
						configuration.GetCaptureMetadataStackTraces(),
					),
				),
			),
			clock.SystemClock,
			random.CryptoThreadSafeGenerator,
			platformPrivateKeys,
			clientCertificateVerifier,
			configuration.GetWorkerId(),
			/* sizeClass = */ 0,
			/* isLargestSizeClass = */ true,
		)
		if err != nil {
			return util.StatusWrap(err, "Failed to create remote worker client")
		}
		remoteworker.LaunchWorkerThread(siblingsGroup, client.Run, string(workerName))

		lifecycleState.MarkReadyAndWait(siblingsGroup)
		return nil
	})
}
