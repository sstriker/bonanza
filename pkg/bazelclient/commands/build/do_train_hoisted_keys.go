package build

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"text/tabwriter"
	"time"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/bazelclient/commands"
	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/bazelclient/logging"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/reflection"
	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_graphanalysis_pb "bonanza.build/pkg/proto/model/evaluation/graphanalysis"
	"bonanza.build/pkg/storage/dag"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// DoTrainHoistedKeys implements the "train-hoisted-keys" command. Given
// archives that were created using the "record-build-graphs" command, it
// determines which keys should be hoisted when storing the results of
// builds, and writes these to the file provided through
// --remote_hoisted_keys_file. It also prints how many lookups each of
// the builds is expected to perform. Training is performed by
// bonanza_graph_analyzer.
//
// Training always starts from scratch. Any keys that are already present
// in the file are discarded.
func DoTrainHoistedKeys(args *arguments.TrainHoistedKeysCommand, workspacePath path.Parser) {
	commonFlags := &args.CommonFlags
	logger := logging.NewLoggerFromFlags(commonFlags)
	if len(args.Arguments) < 1 {
		logger.Fatal(formatted.Text("The \"train-hoisted-keys\" command requires the paths of one or more archives created using \"record-build-graphs\", in the order in which the builds were performed"))
	}
	// The default value of --remote_hoisted_keys_file is relative
	// to the workspace, and thus empty outside of a workspace.
	outputPath := commonFlags.RemoteHoistedKeysFile
	if outputPath == "" {
		logger.Fatal(formatted.Text("The \"train-hoisted-keys\" command requires --remote_hoisted_keys_file to be set to the path of the file to which to write the keys, which by default is only the case inside a workspace"))
	}
	if err := trainHoistedKeys(
		context.Background(),
		newOutcomesLoader(logger, commonFlags, commands.NewCredentialHelperProviderFromFlags(logger, commonFlags, workspacePath)),
		args.TrainHoistedKeysFlags.MaximumHoistedKeys,
		outputPath,
		args.Arguments,
	); err != nil {
		logger.Fatal(formatted.Textf("Failed to train hoisted keys: %s", err))
	}
}

func trainHoistedKeys(ctx context.Context, outcomesLoader *outcomesLoader, maximumHoistedKeysCount uint32, outputPath string, archivePaths []string) error {
	// Attach the recordings to the request, so that any objects not
	// present in storage are uploaded from the archives.
	var names []string
	var recordingReferences []model_core.Decodable[model_core.MetadataEntry[dag.ObjectContentsWalker]]
	for _, archivePath := range archivePaths {
		archive, err := outcomesLoader.openArchive(ctx, archivePath)
		if err != nil {
			return util.StatusWrapf(err, "Archive %#v", archivePath)
		}
		defer archive.Close()
		names = append(names, archive.recordings.GetNames()...)
		for _, recordingReference := range archive.recordings.GetRecordingReferences() {
			recordingReferences = append(recordingReferences, model_core.CopyDecodable(recordingReference, model_core.MetadataEntry[dag.ObjectContentsWalker]{
				LocalReference: recordingReference.Value,
				Metadata:       dag.NewDownloadingObjectContentsWalker(archive.objects, recordingReference.Value),
			}))
		}
	}
	if len(recordingReferences) < 2 {
		return status.Errorf(codes.InvalidArgument, "Training requires recordings of at least two builds, while %d were provided", len(recordingReferences))
	}

	commonFlags := outcomesLoader.commonFlags
	remoteCacheClient, err := outcomesLoader.getRemoteCacheClient()
	if err != nil {
		return util.StatusWrapf(err, "Failed to create gRPC client for --remote_cache=%#v", commonFlags.RemoteCache)
	}
	outcomesLoader.logger.Info(formatted.Textf("Training on recordings of %d builds", len(recordingReferences)))
	evaluation := performEvaluation(ctx, outcomesLoader.logger, commonFlags, &evaluationRequest{
		commandName:                 "training of hoisted keys",
		uploadDescription:           "Uploading recordings",
		workerPKIXPublicKey:         commonFlags.RemoteExecutorGraphAnalyzerPkixPublicKey,
		workerPKIXPublicKeyFlagName: "remote_executor_graph_analyzer_pkix_public_key",
		// The number of recordings is not bounded, meaning that
		// any limit may be insufficient to upload the action.
		maximumUnfinalizedParentsLimit: object.Unlimited,
		remoteCacheClient:              remoteCacheClient,
		credentialHelpers:              outcomesLoader.credentialHelpers,
		referenceFormat:                outcomesLoader.referenceFormat,
		evaluationEncoders:             outcomesLoader.evaluationEncoders,
		evaluationEncoder:              outcomesLoader.evaluationEncoder,
		chunkingParameters:             outcomesLoader.chunkingParameters,
		requestedKeys: []model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], dag.ObjectContentsWalker]{
			model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[dag.ObjectContentsWalker]) protorecord.Built[model_core_pb.TopLevelAnyView] {
				recordingReferenceMessages := make([]protorecord.Built[model_core_pb.DecodableReferenceView], 0, len(recordingReferences))
				for _, recordingReference := range recordingReferences {
					recordingReferenceMessages = append(recordingReferenceMessages, patcher.AddDecodableReference(recordingReference).Build())
				}
				return model_core.NewTopLevelAny(
					(model_graphanalysis_pb.HoistedKeysFromRecordings_KeyView{}).Type(),
					(&model_graphanalysis_pb.HoistedKeysFromRecordings_KeyBuilder{}).
						SetEvaluationEncoders(protorecord.NewEmbedded(outcomesLoader.evaluationEncoders, noLinks)).
						SetRecordingReferences(protorecord.BuildRepeatedMessage(recordingReferenceMessages...)).
						// Most keys refer to objects
						// that change whenever the
						// source code does. Ignore these
						// references, so that the
						// results remain usable.
						SetKeyReferenceType(model_evaluation_pb.KeyReferenceType_ERASED_KEY).
						SetMaximumHoistedKeysCount(maximumHoistedKeysCount),
				)
			}),
		},
		executionTimeout:   24 * time.Hour,
		keyFileDescriptors: []*reflection.FileDescriptor{model_graphanalysis_pb.GraphanalysisFileDescriptor},
	})

	opaqueValue, err := evaluation.GetRequestedValue(ctx, 0)
	if err != nil {
		return util.StatusWrap(err, "Failed to obtain hoisted keys")
	}
	value, err := model_core.UnmarshalOpaque(opaqueValue, model_core.NewViewUnmarshaler[model_graphanalysis_pb.HoistedKeysFromRecordings_ValueView]())
	if err != nil {
		return util.StatusWrap(err, "Failed to unmarshal value containing hoisted keys")
	}
	hoistedKeys, err := model_evaluation.NewHoistedKeysFromView(value.Message.GetHoistedKeys())
	if err != nil {
		return util.StatusWrap(err, "Invalid hoisted keys")
	}
	// The default path is in a directory that may not exist yet.
	if err := os.MkdirAll(filepath.Dir(outputPath), 0o777); err != nil {
		return util.StatusWrapf(err, "Failed to create directory for hoisted keys %#v", outputPath)
	}
	if err := os.WriteFile(outputPath, []byte(formatHoistedKeys(hoistedKeys)), 0o666); err != nil {
		return util.StatusWrapf(err, "Failed to write hoisted keys to %#v", outputPath)
	}

	// The first two builds are not replayed, as these are needed to
	// obtain an initial set of hoisted keys.
	replays := value.Message.GetReplays().ToSlice()
	replayedNames := names[2:]
	if len(replays) != len(replayedNames) {
		return status.Errorf(codes.InvalidArgument, "Results contain replays of %d builds, while %d were expected", len(replays), len(replayedNames))
	}
	if len(replays) > 0 {
		if err := writeReplays(os.Stdout, replayedNames, replays); err != nil {
			return util.StatusWrap(err, "Failed to write replays")
		}
	}
	return nil
}

// writeReplays prints a table containing the number of lookups that each
// of the builds is expected to perform when hoisting keys that were
// selected by training on the builds preceding it.
func writeReplays(w io.Writer, names []string, replays []model_graphanalysis_pb.HoistedKeysFromRecordings_ReplayView) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "Lookups\tMinimum\tIf unchanged\t  Build")
	for i, replay := range replays {
		fmt.Fprintf(
			tw,
			"%d\t%d\t%d\t  %s\n",
			replay.GetLookupsCount(),
			replay.GetMinimumLookupsCount(),
			replay.GetUnchangedLookupsCount(),
			names[i],
		)
	}
	return tw.Flush()
}
