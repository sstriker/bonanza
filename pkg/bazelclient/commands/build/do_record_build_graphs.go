package build

import (
	"context"
	"os"
	"strings"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/bazelclient/commands"
	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/bazelclient/logging"
	"bonanza.build/pkg/model/evaluation/graphanalysis"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// DoRecordBuildGraphs implements the "record-build-graphs" command. It
// stores recordings of the build graphs of previous builds in a Bonanza
// Archive (BAR), so that they can still be analyzed if the results of
// these builds are no longer present in storage. Recordings are created
// by bonanza_graph_analyzer.
//
// Builds are identified by the references of their action and results,
// both of which are printed when performing a build. They can be
// prefixed with a name (e.g., "${commit}=${action}:${results}"), which
// is stored in the archive to identify the recording.
//
// Recordings can be copied from existing archives. This makes it
// possible to extend a series of recordings with those of later builds.
func DoRecordBuildGraphs(args *arguments.RecordBuildGraphsCommand, workspacePath path.Parser) {
	commonFlags := &args.CommonFlags
	logger := logging.NewLoggerFromFlags(commonFlags)
	if len(args.Arguments) < 2 {
		logger.Fatal(formatted.Text("The \"record-build-graphs\" command requires the path of the archive to create, followed by one or more builds in the form \"[name=]action:results\", or paths of existing archives, in the order in which the builds were performed"))
	}
	archivePath := args.Arguments[0]
	if err := recordBuildGraphs(
		context.Background(),
		newOutcomesLoader(logger, commonFlags, commands.NewCredentialHelperProviderFromFlags(logger, commonFlags, workspacePath)),
		archivePath,
		args.Arguments[1:],
	); err != nil {
		logger.Fatal(formatted.Textf("Failed to create archive %#v: %s", archivePath, err))
	}
}

func recordBuildGraphs(ctx context.Context, outcomesLoader *outcomesLoader, archivePath string, inputs []string) error {
	// Other commands would otherwise not recognize it as an archive.
	// This also catches omitting the path of the archive.
	if !strings.HasSuffix(archivePath, recordingArchiveExtension) {
		return status.Errorf(codes.InvalidArgument, "Path of the archive does not end with %#v", recordingArchiveExtension)
	}
	// Refuse to overwrite existing files, as these may be the only
	// copy of the recordings. Check this up front, as loading
	// outcomes may take long.
	if _, err := os.Lstat(archivePath); err == nil {
		return status.Error(codes.AlreadyExists, "File already exists")
	} else if !os.IsNotExist(err) {
		return util.StatusWrap(err, "Failed to check for existence of archive")
	}

	archiveWriter := graphanalysis.NewRecordingArchiveWriter(
		outcomesLoader.referenceFormat,
		outcomesLoader.evaluationEncoder,
		outcomesLoader.chunkingParameters,
	)
	if err := outcomesLoader.load(ctx, inputs, func(name string, outcomes *graphanalysis.Outcomes) error {
		return archiveWriter.Append(ctx, name, outcomes)
	}); err != nil {
		return err
	}

	f, err := os.OpenFile(archivePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
	if err != nil {
		return util.StatusWrap(err, "Failed to create file")
	}
	err = archiveWriter.Write(ctx, f)
	if closeErr := f.Close(); err == nil && closeErr != nil {
		err = util.StatusWrap(closeErr, "Failed to close file")
	}
	if err != nil {
		os.Remove(archivePath)
		return err
	}
	return nil
}
