package archive

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/bazelclient/commands"
	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/bazelclient/logging"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc"
)

// objectStoreConcurrency is the maximum number of objects to download
// from storage or to read from the archive in parallel.
const objectStoreConcurrency = 100

// maximumParentsLimit is the maximum number of parent objects and their
// combined size to hold in memory while traversing DAGs. When importing,
// storage may apply a lower limit.
var maximumParentsLimit = object.NewLimit(object_pb.Limit_builder{
	Count:     10000,
	SizeBytes: 1 << 26,
}.Build())

// storageClient holds the options for accessing storage that are shared
// by commands for exporting and importing archives.
type storageClient struct {
	grpcClient grpc.ClientConnInterface
	namespace  object.Namespace
}

func newStorageClientFromFlags(logger logging.Logger, commonFlags *arguments.CommonFlags, workspacePath path.Parser) *storageClient {
	credentialHelpers := commands.NewCredentialHelperProviderFromFlags(logger, commonFlags, workspacePath)
	grpcClient, err := commands.NewGRPCClient(commonFlags.RemoteCache, credentialHelpers)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to create gRPC client for --remote_cache=%#v: %s", commonFlags.RemoteCache, err))
	}
	instanceName, err := object.NewInstanceName(commonFlags.RemoteInstanceName)
	if err != nil {
		logger.Fatal(formatted.Textf("Invalid --remote_instance_name=%#v: %s", commonFlags.RemoteInstanceName, err))
	}
	return &storageClient{
		grpcClient: grpcClient,
		namespace: object.Namespace{
			InstanceName:    instanceName,
			ReferenceFormat: util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1)),
		},
	}
}

// newInterruptibleContext returns a context that is canceled when the
// user interrupts the process, so that incomplete files can be removed.
// Interrupting the process once more terminates it immediately.
func newInterruptibleContext() context.Context {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)
	return ctx
}
