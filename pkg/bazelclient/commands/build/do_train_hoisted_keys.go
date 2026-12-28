package build

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"text/tabwriter"
	"time"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/bazelclient/commands"
	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/bazelclient/logging"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/reflection"
	"bonanza.build/pkg/model/analysis/keytypes"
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
// builds, and whether builds should use footprints, and writes these to
// the file provided through --remote_hoisted_keys_file. It also prints
// how many lookups each of the builds is expected to perform, and its
// work without and with footprints. Training is performed by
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

// The maximum number of source keys of footprints for which training
// decides whether builds use them. With at most 128 source keys, edits
// to large build graphs looked up the fewest keys in simulations. The
// other limits are the ones that builders apply.
const footprintSourceKeys = 128

func trainHoistedKeys(ctx context.Context, outcomesLoader *outcomesLoader, maximumHoistedKeysCount uint32, outputPath string, archivePaths []string) error {
	// Attach the recordings to the requests, so that any objects not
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
	// evaluate lets the graph analyzer compute the value of a key
	// that refers to the recordings.
	evaluate := func(commandName string, newKey func(recordingReferences protorecord.Built[protorecord.RepeatedMessage[model_core_pb.DecodableReferenceView]]) protorecord.Built[model_core_pb.TopLevelAnyView]) (model_core.Message[model_core_pb.OpaqueView, object.LocalReference], error) {
		evaluation := performEvaluation(ctx, outcomesLoader.logger, commonFlags, &evaluationRequest{
			commandName:                 commandName,
			uploadDescription:           "Uploading recordings",
			workerPKIXPublicKey:         commonFlags.RemoteExecutorGraphAnalyzerPkixPublicKey,
			workerPKIXPublicKeyFlagName: "remote_executor_graph_analyzer_pkix_public_key",
			// The number of recordings is not bounded,
			// meaning that any limit may be insufficient to
			// upload the action.
			maximumUnfinalizedParentsLimit: object.Unlimited,
			remoteCacheClient:              remoteCacheClient,
			credentialHelpers:              outcomesLoader.credentialHelpers,
			referenceFormat:                outcomesLoader.referenceFormat,
			evaluationEncoders:             outcomesLoader.evaluationEncoders,
			evaluationEncoder:              outcomesLoader.evaluationEncoder,
			chunkingParameters:             outcomesLoader.chunkingParameters,
			// Results of the graph analyzer are not
			// partitioned based on a trained set of hoisted
			// keys.
			hoistedKeys: model_evaluation.NewHoistedKeys(nil),
			requestedKeys: []model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], dag.ObjectContentsWalker]{
				model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[dag.ObjectContentsWalker]) protorecord.Built[model_core_pb.TopLevelAnyView] {
					recordingReferenceMessages := make([]protorecord.Built[model_core_pb.DecodableReferenceView], 0, len(recordingReferences))
					for _, recordingReference := range recordingReferences {
						recordingReferenceMessages = append(recordingReferenceMessages, patcher.AddDecodableReference(recordingReference).Build())
					}
					return newKey(protorecord.BuildRepeatedMessage(recordingReferenceMessages...))
				}),
			},
			executionTimeout:   24 * time.Hour,
			keyFileDescriptors: []*reflection.FileDescriptor{model_graphanalysis_pb.GraphanalysisFileDescriptor},
		})
		return evaluation.GetRequestedValue(ctx, 0)
	}

	outcomesLoader.logger.Info(formatted.Textf("Training on recordings of %d builds", len(recordingReferences)))
	opaqueValue, err := evaluate("training of hoisted keys", func(recordingReferences protorecord.Built[protorecord.RepeatedMessage[model_core_pb.DecodableReferenceView]]) protorecord.Built[model_core_pb.TopLevelAnyView] {
		return model_core.NewTopLevelAny(
			(model_graphanalysis_pb.HoistedKeysFromRecordings_KeyView{}).Type(),
			(&model_graphanalysis_pb.HoistedKeysFromRecordings_KeyBuilder{}).
				SetEvaluationEncoders(protorecord.NewEmbedded(outcomesLoader.evaluationEncoders, noLinks)).
				SetRecordingReferences(recordingReferences).
				// Most keys refer to objects that change
				// whenever the source code does. Ignore
				// these references, so that the results
				// remain usable.
				SetKeyReferenceType(model_evaluation_pb.KeyReferenceType_ERASED_KEY).
				SetMaximumHoistedKeysCount(maximumHoistedKeysCount),
		)
	})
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

	// Write the hoisted keys before deciding whether builds use
	// footprints, so that they are kept if replaying the builds
	// with footprints fails. The line enabling footprints is only
	// added if they pay off.
	writeFile := func(file hoistedKeysFile) error {
		// The default path is in a directory that may not
		// exist yet.
		if err := os.MkdirAll(filepath.Dir(outputPath), 0o777); err != nil {
			return util.StatusWrapf(err, "Failed to create directory for hoisted keys %#v", outputPath)
		}
		if err := os.WriteFile(outputPath, []byte(formatHoistedKeysFile(file)), 0o666); err != nil {
			return util.StatusWrapf(err, "Failed to write hoisted keys to %#v", outputPath)
		}
		return nil
	}
	if err := writeFile(hoistedKeysFile{hoistedKeys: hoistedKeys}); err != nil {
		return err
	}
	outcomesLoader.logger.Info(formatted.Textf("Wrote hoisted keys to %#v, without footprints until replaying the builds shows that they pay off", outputPath))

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

	// Recordings only contain the references of the types of keys.
	// Provide those of the keys that play a role in footprints or
	// in what builds write, so that the graph analyzer can decide
	// whether builds should use footprints with the hoisted keys.
	var treeKeyTypeReferences, footprintLeafKeyTypeReferences, lookupKeyTypeReferences, impureKeyTypeReferences []uint64
	for _, keyType := range keytypes.KeyTypes {
		keyTypeReference, err := model_evaluation.NewKeyTypeReference(protorecord.ToView(keyType.Type), outcomesLoader.referenceFormat)
		if err != nil {
			return util.StatusWrapf(err, "Failed to compute reference of type of keys of %s", keyType.Name)
		}
		if keyType.IsTree {
			treeKeyTypeReferences = append(treeKeyTypeReferences, uint64(keyTypeReference))
		}
		if keyType.IsFootprintLeaf {
			footprintLeafKeyTypeReferences = append(footprintLeafKeyTypeReferences, uint64(keyTypeReference))
		}
		if keyType.LookupKind == keytypes.Lookup {
			lookupKeyTypeReferences = append(lookupKeyTypeReferences, uint64(keyTypeReference))
		}
		if keyType.IsImpure {
			impureKeyTypeReferences = append(impureKeyTypeReferences, uint64(keyTypeReference))
		}
	}
	slices.Sort(treeKeyTypeReferences)
	slices.Sort(footprintLeafKeyTypeReferences)
	slices.Sort(lookupKeyTypeReferences)
	slices.Sort(impureKeyTypeReferences)
	outcomesLoader.logger.Info(formatted.Textf("Replaying recordings of %d builds with footprints", len(recordingReferences)))
	opaqueFootprintsValue, err := evaluate("replay of builds with footprints", func(recordingReferences protorecord.Built[protorecord.RepeatedMessage[model_core_pb.DecodableReferenceView]]) protorecord.Built[model_core_pb.TopLevelAnyView] {
		return model_core.NewTopLevelAny(
			(model_graphanalysis_pb.FootprintsFromRecordings_KeyView{}).Type(),
			(&model_graphanalysis_pb.FootprintsFromRecordings_KeyBuilder{}).
				SetEvaluationEncoders(protorecord.NewEmbedded(outcomesLoader.evaluationEncoders, noLinks)).
				SetRecordingReferences(recordingReferences).
				SetHoistedKeys(hoistedKeys.ToBuilder().Build()).
				SetMaximumFootprintSourceKeys(footprintSourceKeys).
				SetTreeKeyTypeReferences(protorecord.BuildRepeatedInt(treeKeyTypeReferences...)).
				SetFootprintLeafKeyTypeReferences(protorecord.BuildRepeatedInt(footprintLeafKeyTypeReferences...)).
				SetLookupKeyTypeReferences(protorecord.BuildRepeatedInt(lookupKeyTypeReferences...)).
				SetImpureKeyTypeReferences(protorecord.BuildRepeatedInt(impureKeyTypeReferences...)),
		)
	})
	if err != nil {
		return util.StatusWrap(err, "Failed to obtain replays with footprints")
	}
	footprintsValue, err := model_core.UnmarshalOpaque(opaqueFootprintsValue, model_core.NewViewUnmarshaler[model_graphanalysis_pb.FootprintsFromRecordings_ValueView]())
	if err != nil {
		return util.StatusWrap(err, "Failed to unmarshal value containing replays with footprints")
	}
	footprintReplays := footprintsValue.Message.GetReplays().ToSlice()
	if len(footprintReplays) != len(names) {
		return status.Errorf(codes.InvalidArgument, "Results contain replays of %d builds with footprints, while %d were expected", len(footprintReplays), len(names))
	}
	if err := writeFootprintReplays(os.Stdout, names, footprintReplays); err != nil {
		return util.StatusWrap(err, "Failed to write replays with footprints")
	}
	if !footprintsValue.Message.GetFootprintsPayOff() {
		outcomesLoader.logger.Info(formatted.Text("Builds don't use footprints, as they don't pay off in the recorded builds"))
		return nil
	}
	outcomesLoader.logger.Info(formatted.Text("Builds use footprints, as they pay off in the recorded builds"))
	return writeFile(hoistedKeysFile{
		hoistedKeys:                hoistedKeys,
		maximumFootprintSourceKeys: footprintSourceKeys,
	})
}

// writeFootprintReplays prints a table containing the work that each of
// the builds is expected to perform without and with footprints. The
// objects read and key states are shown, but don't affect whether
// builds use footprints.
func writeFootprintReplays(w io.Writer, names []string, replays []model_graphanalysis_pb.FootprintsFromRecordings_ReplayView) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "Resolves\tWith footprints\tWritten\tWith footprints\tRounds\tWith footprints\tKB written\tWith footprints\tObjects read\tWith footprints\tKey states\tWith footprints\t  Build")
	for i, replay := range replays {
		without, with := replay.GetWithoutFootprints(), replay.GetWithFootprints()
		fmt.Fprintf(
			tw,
			"%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t  %s\n",
			without.GetTagResolves(),
			with.GetTagResolves(),
			without.GetTagsWritten(),
			with.GetTagsWritten(),
			without.GetRounds(),
			with.GetRounds(),
			without.GetBytesWritten()/1024,
			with.GetBytesWritten()/1024,
			without.GetObjectReads(),
			with.GetObjectReads(),
			without.GetKeyStates(),
			with.GetKeyStates(),
			names[i],
		)
	}
	return tw.Flush()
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
