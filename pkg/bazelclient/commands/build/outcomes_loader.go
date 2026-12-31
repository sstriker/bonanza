package build

import (
	"context"
	"encoding/base64"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/bazelclient/commands"
	"bonanza.build/pkg/bazelclient/credentialhelper"
	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/bazelclient/logging"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/reflection"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
	model_parser "bonanza.build/pkg/model/parser"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_graphanalysis_pb "bonanza.build/pkg/proto/model/evaluation/graphanalysis"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/dag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/object/bar"
	object_grpc "bonanza.build/pkg/storage/object/grpc"
	object_namespacemapping "bonanza.build/pkg/storage/object/namespacemapping"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// recordingArchiveExtension is the extension that files need to have to
// be recognized as archives of recordings. References of build results
// can't end with it, as their decoding parameters have a different size.
const recordingArchiveExtension = ".bar"

// outcomesLoader loads the outcomes of previous builds, for commands
// that analyze them.
type outcomesLoader struct {
	logger             logging.Logger
	commonFlags        *arguments.CommonFlags
	credentialHelpers  *credentialhelper.Provider
	referenceFormat    object.ReferenceFormat
	instanceName       object.InstanceName
	keys               encryptionKeys
	evaluationEncoders protorecord.RepeatedMessage[model_encoding_pb.BinaryEncoderView]
	evaluationEncoder  model_encoding.DeterministicBinaryEncoder
	chunkingParameters chunking.Parameters

	// Only access storage if needed, so that archives can also be
	// processed without having a connection to it.
	getRemoteCacheClient func() (grpc.ClientConnInterface, error)
}

func newOutcomesLoader(logger logging.Logger, commonFlags *arguments.CommonFlags, credentialHelpers *credentialhelper.Provider) *outcomesLoader {
	referenceFormat := util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1))
	instanceName, err := object.NewInstanceName(commonFlags.RemoteInstanceName)
	if err != nil {
		logger.Fatal(formatted.Textf("Invalid --remote_instance_name=%#v: %s", commonFlags.RemoteInstanceName, err))
	}
	encryptionSeed, err := base64.StdEncoding.DecodeString(commonFlags.RemoteEncryptionSeed)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to base64 decode value of --remote_encryption_seed: %s", err))
	}
	keys, err := deriveEncryptionKeys(encryptionSeed)
	if err != nil {
		logger.Fatal(formatted.Textf("Invalid value of --remote_encryption_seed: %s", err))
	}
	evaluationEncoders := newEncryptingEncoders(keys.evaluation)
	evaluationEncoder, err := model_encoding.NewBinaryEncoderFactory(true).NewDeterministicBinaryEncoder(
		evaluationEncoders,
		uint32(referenceFormat.GetMaximumObjectSizeBytes()),
	)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to create evaluation encoder: %s", err))
	}
	return &outcomesLoader{
		logger:             logger,
		commonFlags:        commonFlags,
		credentialHelpers:  credentialHelpers,
		referenceFormat:    referenceFormat,
		instanceName:       instanceName,
		keys:               keys,
		evaluationEncoders: evaluationEncoders,
		evaluationEncoder:  evaluationEncoder,
		chunkingParameters: util.Must(chunking.NewParameters(8*1024, 8*8*1024, referenceFormat)),
		getRemoteCacheClient: sync.OnceValues(func() (grpc.ClientConnInterface, error) {
			return commands.NewGRPCClient(commonFlags.RemoteCache, credentialHelpers)
		}),
	}
}

// storedBuild refers to a build whose action and result are present in
// storage.
type storedBuild struct {
	name            string
	actionReference model_core.Decodable[object.LocalReference]
	resultReference model_core.Decodable[object.LocalReference]
}

// parseStoredBuild parses an argument that refers to a build whose
// action and result are present in storage, having the format
// "${action}:${result}". It may be prefixed with a name by which the
// build should be identified (e.g., the commit that was built), followed
// by an equals sign. If absent, the reference of the result is used as
// the name.
//
// As references never contain an equals sign or colon, names may do so.
func (l *outcomesLoader) parseStoredBuild(argument string) (storedBuild, error) {
	name, references := "", argument
	separator := strings.LastIndexByte(argument, '=')
	if separator == 0 {
		return storedBuild{}, status.Error(codes.InvalidArgument, "Name is empty")
	} else if separator > 0 {
		name, references = argument[:separator], argument[separator+1:]
	}
	action, result, ok := strings.Cut(references, ":")
	if !ok {
		return storedBuild{}, status.Error(codes.InvalidArgument, "Expected references of the action and result of the build, separated by \":\"")
	}
	actionReference, err := model_core.NewDecodableLocalReferenceFromString(l.referenceFormat, action)
	if err != nil {
		return storedBuild{}, util.StatusWrap(err, "Invalid reference of action")
	}
	resultReference, err := model_core.NewDecodableLocalReferenceFromString(l.referenceFormat, result)
	if err != nil {
		return storedBuild{}, util.StatusWrap(err, "Invalid reference of result")
	}
	if name == "" {
		name = result
	}
	return storedBuild{
		name:            name,
		actionReference: actionReference,
		resultReference: resultReference,
	}, nil
}

// load the outcomes of a series of builds. Each argument either refers
// to a build that is present in storage (see parseStoredBuild()), or is
// the path of an archive that was created using the
// "record-build-graphs" command. In case of the latter, the outcomes of
// all builds contained in the archive are loaded, using the names that
// are stored in the archive.
//
// The outcomes are provided to a callback one by one, as those of large
// builds consume a considerable amount of memory.
func (l *outcomesLoader) load(ctx context.Context, arguments []string, callback func(name string, outcomes *graphanalysis.Outcomes) error) error {
	for _, argument := range arguments {
		if strings.HasSuffix(argument, recordingArchiveExtension) {
			if err := l.loadArchive(ctx, argument, callback); err != nil {
				return util.StatusWrapf(err, "Archive %#v", argument)
			}
		} else {
			if err := l.loadFromStorage(ctx, argument, callback); err != nil {
				return util.StatusWrapf(err, "Build %#v", argument)
			}
		}
	}
	return nil
}

// openedRecordingArchive is an archive of recordings that has been opened
// for reading.
type openedRecordingArchive struct {
	io.Closer

	// Provides access to the objects stored in the archive.
	objects *bar.Reader
	// Provides access to the recordings stored in the archive.
	recordings *graphanalysis.RecordingArchiveReader
}

func (l *outcomesLoader) openArchive(ctx context.Context, archivePath string) (*openedRecordingArchive, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, util.StatusWrap(err, "Failed to open archive")
	}
	fileInfo, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, util.StatusWrap(err, "Failed to obtain size of archive")
	}
	objects, err := bar.NewReader(f, fileInfo.Size())
	if err != nil {
		f.Close()
		return nil, util.StatusWrap(err, "Failed to open archive")
	}
	recordings, err := graphanalysis.NewRecordingArchiveReader(ctx, objects, l.evaluationEncoder)
	if err != nil {
		f.Close()
		return nil, err
	}
	return &openedRecordingArchive{
		Closer:     f,
		objects:    objects,
		recordings: recordings,
	}, nil
}

func (l *outcomesLoader) loadArchive(ctx context.Context, archivePath string, callback func(name string, outcomes *graphanalysis.Outcomes) error) error {
	archive, err := l.openArchive(ctx, archivePath)
	if err != nil {
		return err
	}
	defer archive.Close()
	archiveReader := archive.recordings
	for i, name := range archiveReader.GetNames() {
		l.logger.Info(formatted.Textf("Reading recording of build results %s", name))
		outcomes, err := archiveReader.ReadOutcomes(ctx, i)
		if err != nil {
			return util.StatusWrapf(err, "Failed to read recording of build results %#v", name)
		}
		if err := callback(name, outcomes); err != nil {
			return util.StatusWrapf(err, "Build results %#v", name)
		}
	}
	return nil
}

// readStoredMessage downloads the action or result of a build from
// storage.
func readStoredMessage[TMessage model_core.ViewParser[TMessage]](ctx context.Context, l *outcomesLoader, remoteCacheClient grpc.ClientConnInterface, reference model_core.Decodable[object.LocalReference]) (model_core.Message[TMessage, object.LocalReference], error) {
	return model_parser.NewParsedObjectReader(
		model_parser.NewDownloadingObjectReader(
			object_namespacemapping.NewNamespaceAddingDownloader(
				object_grpc.NewDownloader(object_pb.NewDownloaderClient(remoteCacheClient)),
				l.instanceName,
			),
		),
		model_parser.NewChainedObjectParser(
			model_parser.NewEncodedObjectParser[object.LocalReference](l.evaluationEncoder),
			model_parser.NewProtoObjectParser[object.LocalReference, TMessage](),
		),
	).ReadObject(ctx, reference)
}

// getOutcomesReference returns the reference of the outcomes of a build,
// given its result.
func getOutcomesReference(result model_core.Message[model_evaluation_pb.ResultView, object.LocalReference]) (model_core.Decodable[object.LocalReference], error) {
	if !result.Message.GetOutcomesReference().IsSet() {
		return model_core.Decodable[object.LocalReference]{}, status.Error(codes.InvalidArgument, "Result does not contain any outcomes")
	}
	outcomesReference, err := model_core.FlattenDecodableReference(model_core.Nested(result, result.Message.GetOutcomesReference()))
	if err != nil {
		return model_core.Decodable[object.LocalReference]{}, util.StatusWrap(err, "Invalid outcomes reference")
	}
	return outcomesReference, nil
}

// loadFromStorage loads the outcomes of a build that are present in
// storage. Instead of downloading them in their entirety, let
// bonanza_graph_analyzer convert them to a recording, which is a lot
// smaller.
func (l *outcomesLoader) loadFromStorage(ctx context.Context, argument string, callback func(name string, outcomes *graphanalysis.Outcomes) error) error {
	build, err := l.parseStoredBuild(argument)
	if err != nil {
		return err
	}
	remoteCacheClient, err := l.getRemoteCacheClient()
	if err != nil {
		return util.StatusWrapf(err, "Failed to create gRPC client for --remote_cache=%#v", l.commonFlags.RemoteCache)
	}

	l.logger.Info(formatted.Textf("Recording build %s", build.name))
	action, err := readStoredMessage[model_evaluation_pb.ActionView](ctx, l, remoteCacheClient, build.actionReference)
	if err != nil {
		return util.StatusWrap(err, "Failed to read action")
	}
	if action.Message.GetRequestedKeys().Len() == 0 {
		return status.Error(codes.InvalidArgument, "Action does not request any keys")
	}
	// The result states the outcomes, and the minimum height of
	// graphlets that the builder wrote, which the recording
	// contains.
	result, err := readStoredMessage[model_evaluation_pb.ResultView](ctx, l, remoteCacheClient, build.resultReference)
	if err != nil {
		return util.StatusWrap(err, "Failed to read result")
	}
	outcomesReference, err := getOutcomesReference(result)
	if err != nil {
		return err
	}
	evaluation := performEvaluation(ctx, l.logger, l.commonFlags, &evaluationRequest{
		commandName:                 "recording of build graph",
		uploadDescription:           "Uploading recording request",
		workerPKIXPublicKey:         l.commonFlags.RemoteExecutorGraphAnalyzerPkixPublicKey,
		workerPKIXPublicKeyFlagName: "remote_executor_graph_analyzer_pkix_public_key",
		// The key references the outcomes of a build, which may
		// be a large and tall tree of objects. As these already
		// exist in storage, the action is the only object that
		// is uploaded. There is thus no need to restrict the
		// storage server any further than it does by itself.
		maximumUnfinalizedParentsLimit: object.Unlimited,
		remoteCacheClient:              remoteCacheClient,
		credentialHelpers:              l.credentialHelpers,
		referenceFormat:                l.referenceFormat,
		evaluationEncoders:             l.evaluationEncoders,
		evaluationEncoder:              l.evaluationEncoder,
		chunkingParameters:             l.chunkingParameters,
		// Results of the graph analyzer are not partitioned
		// based on a trained set of hoisted keys.
		hoistedKeys: model_evaluation.NewHoistedKeys(nil),
		requestedKeys: []model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], dag.ObjectContentsWalker]{
			model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[dag.ObjectContentsWalker]) protorecord.Built[model_core_pb.TopLevelAnyView] {
				key := (&model_graphanalysis_pb.RecordingFromEvaluations_KeyBuilder{}).
					SetEvaluationEncoders(protorecord.NewEmbedded(l.evaluationEncoders, noLinks)).
					SetRequestedKeys(model_core.EmbedView(
						patcher,
						model_core.Nested(action, action.Message.GetRequestedKeys()),
						func(index int) dag.ObjectContentsWalker { return dag.ExistingObjectContentsWalker },
					)).
					SetOutcomesReference(patcher.AddDecodableReference(model_core.CopyDecodable(outcomesReference, model_core.MetadataEntry[dag.ObjectContentsWalker]{
						LocalReference: outcomesReference.Value,
						Metadata:       dag.ExistingObjectContentsWalker,
					})).Build())
				if result.Message.HasMinimumCachedGraphletHeight() {
					key.SetMinimumCachedGraphletHeight(result.Message.GetMinimumCachedGraphletHeight())
				}
				return model_core.NewTopLevelAny(
					(model_graphanalysis_pb.RecordingFromEvaluations_KeyView{}).Type(),
					key,
				)
			}),
		},
		executionTimeout:   24 * time.Hour,
		keyFileDescriptors: []*reflection.FileDescriptor{model_graphanalysis_pb.GraphanalysisFileDescriptor},
	})

	opaqueValue, err := evaluation.GetRequestedValue(ctx, 0)
	if err != nil {
		return util.StatusWrap(err, "Failed to obtain recording")
	}
	value, err := model_core.UnmarshalOpaque(opaqueValue, model_core.NewViewUnmarshaler[model_graphanalysis_pb.RecordingFromEvaluations_ValueView]())
	if err != nil {
		return util.StatusWrap(err, "Failed to unmarshal value containing recording reference")
	}
	recordingReference, err := model_core.FlattenDecodableReference(model_core.Nested(value.Decay(), value.Message.GetRecordingReference()))
	if err != nil {
		return util.StatusWrap(err, "Invalid recording reference")
	}
	outcomes, err := graphanalysis.NewRecordingReader(evaluation.GetParsedObjectPoolIngester(), l.evaluationEncoder).ReadOutcomes(ctx, recordingReference)
	if err != nil {
		return util.StatusWrap(err, "Failed to read recording")
	}
	return callback(build.name, outcomes)
}
