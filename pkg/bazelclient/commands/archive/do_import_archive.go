package archive

import (
	"context"
	"os"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/bazelclient/logging"
	model_archive "bonanza.build/pkg/model/archive"
	dag_pb "bonanza.build/pkg/proto/storage/dag"
	dag_grpc "bonanza.build/pkg/storage/dag/grpc"
	dag_namespacemapping "bonanza.build/pkg/storage/dag/namespacemapping"
	"bonanza.build/pkg/storage/object/bar"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"

	"golang.org/x/sync/semaphore"
)

// maximumConcurrentDAGs is the maximum number of DAGs to upload in
// parallel. Storage applies maximumParentsLimit to each of these
// separately.
const maximumConcurrentDAGs = 10

// DoImportArchive implements the "bazel import-archive" command, which
// copies all DAGs and tags contained in a Bonanza Archive (BAR) that was
// created using "bazel export-archive" to storage.
func DoImportArchive(args *arguments.ImportArchiveCommand, workspacePath path.Parser) {
	logger := logging.NewLoggerFromFlags(&args.CommonFlags)
	if len(args.Arguments) != 1 {
		logger.Fatal(formatted.Text("The \"import-archive\" command requires the path of the archive to import as its only argument"))
	}
	archivePath := args.Arguments[0]
	if err := importArchive(
		newInterruptibleContext(),
		newStorageClientFromFlags(logger, &args.CommonFlags, workspacePath),
		archivePath,
	); err != nil {
		logger.Fatal(formatted.Textf("Failed to import archive %#v: %s", archivePath, err))
	}
}

func importArchive(ctx context.Context, sc *storageClient, archivePath string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return util.StatusWrap(err, "Failed to open archive")
	}
	defer f.Close()
	fileInfo, err := f.Stat()
	if err != nil {
		return util.StatusWrap(err, "Failed to obtain size of archive")
	}
	reader, err := bar.NewReader(f, fileInfo.Size())
	if err != nil {
		return util.StatusWrap(err, "Failed to open archive")
	}
	return model_archive.Import(
		ctx,
		reader,
		dag_namespacemapping.NewNamespaceAddingUploader(
			dag_grpc.NewUploader(
				dag_pb.NewUploaderClient(sc.grpcClient),
				semaphore.NewWeighted(objectStoreConcurrency),
				maximumParentsLimit,
			),
			sc.namespace.InstanceName,
		),
		maximumConcurrentDAGs,
	)
}
