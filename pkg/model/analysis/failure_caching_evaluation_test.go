package analysis_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/sha256"
	"crypto/x509"
	"fmt"
	"iter"
	"sync"
	"testing"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/model/analysis"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	"bonanza.build/pkg/model/evaluation"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	messagetype_pb "bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/remoteexecution"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// failureCachingTestMetadata is the reference metadata used by
// failureCachingTestStorage.
type failureCachingTestMetadata struct{}

func (failureCachingTestMetadata) Discard() {}

// failureCachingTestStorage is an in-memory object and tag store,
// backing the evaluation cache. It counts the number of tags that are
// updated, so that tests can check which results are written to the
// cache.
type failureCachingTestStorage struct {
	lock    sync.Mutex
	objects map[object.LocalReference]*object.Contents
	tags    map[[sha256.Size]byte]object.LocalReference

	updatedTagsCount int
}

// takeUpdatedTagsCount returns the number of tags updated since the
// previous call, and resets it.
func (s *failureCachingTestStorage) takeUpdatedTagsCount() int {
	s.lock.Lock()
	defer s.lock.Unlock()
	count := s.updatedTagsCount
	s.updatedTagsCount = 0
	return count
}

func (s *failureCachingTestStorage) CaptureCreatedObject(ctx context.Context, createdObject model_core.CreatedObject[model_core.ReferenceMetadata]) (model_core.ReferenceMetadata, error) {
	s.lock.Lock()
	s.objects[createdObject.Contents.GetLocalReference()] = createdObject.Contents
	s.lock.Unlock()
	return failureCachingTestMetadata{}, nil
}

func (*failureCachingTestStorage) CaptureExistingObject(reference object.LocalReference) model_core.ReferenceMetadata {
	return failureCachingTestMetadata{}
}

func (*failureCachingTestStorage) ReferenceObject(capturedObject model_core.MetadataEntry[model_core.ReferenceMetadata]) object.LocalReference {
	return capturedObject.LocalReference
}

func (s *failureCachingTestStorage) ReadObject(ctx context.Context, reference object.LocalReference) (model_core.Message[[]byte, object.LocalReference], error) {
	s.lock.Lock()
	contents, ok := s.objects[reference]
	s.lock.Unlock()
	if !ok {
		return model_core.Message[[]byte, object.LocalReference]{}, status.Error(codes.NotFound, "Object not found")
	}
	return model_core.NewRawMessage(contents), nil
}

func (s *failureCachingTestStorage) ResolveTag(ctx context.Context, keyHash [sha256.Size]byte) (object.LocalReference, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	reference, ok := s.tags[keyHash]
	if !ok {
		return object.LocalReference{}, status.Error(codes.NotFound, "Tag not found")
	}
	return reference, nil
}

func (s *failureCachingTestStorage) UpdateTag(ctx context.Context, keyHash [sha256.Size]byte, reference object.LocalReference) error {
	s.lock.Lock()
	s.tags[keyHash] = reference
	s.updatedTagsCount++
	s.lock.Unlock()
	return nil
}

// ClaimTag keeps the claim that was stored first.
func (s *failureCachingTestStorage) ClaimTag(ctx context.Context, keyHash [sha256.Size]byte, reference object.LocalReference) (object.LocalReference, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if kept, ok := s.tags[keyHash]; ok {
		return kept, nil
	}
	s.tags[keyHash] = reference
	s.updatedTagsCount++
	return reference, nil
}

// failureCachingTestOutcome is the result that failureCachingTestWorker
// yields for an action.
type failureCachingTestOutcome struct {
	// The status of the result. If not OK, the command did not
	// run to completion (e.g., it timed out).
	status   *status.Status
	exitCode int64
}

// failureCachingTestWorker is a fake worker that runs actions by
// returning the outcome that the test configured for the action. It
// counts the number of times each action is run.
type failureCachingTestWorker struct {
	storage *failureCachingTestStorage
	encoder model_encoding.DeterministicBinaryEncoder
	outputs model_core.Decodable[object.LocalReference]

	lock       sync.Mutex
	outcomes   map[object.LocalReference]failureCachingTestOutcome
	executions map[object.LocalReference]int
}

func (w *failureCachingTestWorker) RunAction(
	ctx context.Context,
	platformECDHPublicKey *ecdh.PublicKey,
	action *model_executewithstorage.Action[object.LocalReference],
	actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
	resultReferenceOut **model_core.Decodable[object.LocalReference],
	errOut *error,
) iter.Seq[remoteexecution.ExecutionUpdate[*model_core.Decodable[object.LocalReference]]] {
	return func(yield func(remoteexecution.ExecutionUpdate[*model_core.Decodable[object.LocalReference]]) bool) {
		w.lock.Lock()
		outcome := w.outcomes[action.Reference.Value]
		w.executions[action.Reference.Value]++
		w.lock.Unlock()

		resultReference, err := storeFailureCachingTestObject(ctx, w.storage, w.encoder, func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) protorecord.Built[model_command_pb.ResultView] {
			result := (&model_command_pb.ResultBuilder{}).
				SetExitCode(outcome.exitCode).
				SetOutputsReference(patcher.AddDecodableReference(
					model_core.CopyDecodable(w.outputs, model_core.CaptureExistingObject(w.storage, w.outputs.Value)),
				).Build())
			if outcome.status != nil {
				result.SetStatus(wellknown.NewStatusBuilderFromProto(outcome.status.Proto()).Build())
			}
			return result.Build()
		})
		*resultReferenceOut = &resultReference
		*errOut = err
	}
}

func (w *failureCachingTestWorker) setOutcome(action model_core.Decodable[object.LocalReference], outcome failureCachingTestOutcome) {
	w.lock.Lock()
	w.outcomes[action.Value] = outcome
	w.lock.Unlock()
}

func (w *failureCachingTestWorker) getExecutions(action model_core.Decodable[object.LocalReference]) int {
	w.lock.Lock()
	defer w.lock.Unlock()
	return w.executions[action.Value]
}

// storeFailureCachingTestObject creates an object containing a message,
// and writes it to storage.
func storeFailureCachingTestObject[TView messagetype_pb.TemplateArgument[TView]](ctx context.Context, storage *failureCachingTestStorage, encoder model_encoding.DeterministicBinaryEncoder, build func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) protorecord.Built[TView]) (model_core.Decodable[object.LocalReference], error) {
	createdObject, err := model_core.NewDeterministicMessageObjectCreator[model_core.ReferenceMetadata, TView](
		object.SHA256V1ReferenceFormat,
		encoder,
	).CreateObject(model_core.MustBuildPatchedMessage(build))
	if err != nil {
		return model_core.Decodable[object.LocalReference]{}, err
	}
	capturedObject, err := createdObject.Value.Capture(ctx, storage)
	if err != nil {
		return model_core.Decodable[object.LocalReference]{}, err
	}
	return model_core.CopyDecodable(createdObject, storage.ReferenceObject(capturedObject)), nil
}

// Stand-in keys for the functions that request results of actions.
// These are UInt32Value keys, of which the value divided by
// standInKind determines the kind of requester, and the remainder the
// index of the action.
const (
	standInKind = 1000

	// standInExitCodeIsData stands in for requesters to which the
	// exit code is data, such as repository_ctx.execute() and
	// probes of repositories. It requests ActionResult with failure
	// declaration EXIT_CODE_IS_DATA, and its value is the exit code.
	standInExitCodeIsData = 1 * standInKind
	// standInMustSucceed stands in for requesters that need the
	// action to succeed, such as build actions. It requests
	// SuccessfulActionResult.
	standInMustSucceed = 2 * standInKind
	// standInTest stands in for TestResult. It requests ActionResult
	// with failure declaration TEST. Its value is the exit code, or
	// standInTimedOut if the test timed out.
	standInTest     = 3 * standInKind
	standInTimedOut = 999
)

var (
	uint32ValueKeyTypeName = messagetype_pb.Name(wellknown.UInt32ValueView{}.Type())
	stringValueKeyTypeName = messagetype_pb.Name(wellknown.StringValueView{}.Type())
)

// failureCachingTestComputer evaluates keys of RawActionResult,
// ActionResult, SuccessfulActionResult and ActionEncoders using the
// analysis computer, and the stand-in keys using functions provided by
// the test. It counts the number of times each stand-in key is
// evaluated.
type failureCachingTestComputer struct {
	analysis          evaluation.Computer[object.LocalReference, model_core.ReferenceMetadata]
	actions           []model_core.Decodable[object.LocalReference]
	platformPublicKey []byte
	// The stand-in keys requested by the build.
	requested []uint32

	lock        sync.Mutex
	evaluations map[uint32]int
	// The values of the stand-in keys requested by the build.
	values map[uint32]uint32
}

func newUInt32Key(n uint32) protorecord.Built[model_core_pb.TopLevelAnyView] {
	return model_core.NewTopLevelAny(wellknown.UInt32ValueView{}.Type(), (&wellknown.UInt32ValueBuilder{}).SetValue(n))
}

func newUInt32Value(n uint32) model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata] {
	return model_core.NewSimplePatchedMessage[model_core.ReferenceMetadata](
		protorecord.BuildPayload[protorecord.Message]((&wellknown.UInt32ValueBuilder{}).SetValue(n)),
	)
}

var uint32ValueUnmarshaler = model_core.EraseUnmarshaler(model_core.NewViewUnmarshaler[wellknown.UInt32ValueView]())

func (c *failureCachingTestComputer) ComputeValue(ctx context.Context, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference], e evaluation.Environment[object.LocalReference, model_core.ReferenceMetadata]) (model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata], error) {
	switch key.Message.GetType().String() {
	case stringValueKeyTypeName:
		// The key requested by the build, which differs for
		// every build. It obtains the values of the requested
		// stand-in keys.
		values := map[uint32]uint32{}
		missing := false
		for _, n := range c.requested {
			value := e.GetValue(model_core.NewSimplePatchedMessage[model_core.ReferenceMetadata](newUInt32Key(n)), uint32ValueUnmarshaler)
			if !value.IsSet() {
				missing = true
				continue
			}
			values[n] = value.Message.(wellknown.UInt32ValueView).GetValue()
		}
		if missing {
			return model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata]{}, evaluation.ErrMissingDependency
		}
		c.lock.Lock()
		c.values = values
		c.lock.Unlock()
		return newUInt32Value(uint32(len(values))), nil
	case uint32ValueKeyTypeName:
	default:
		return c.analysis.ComputeValue(ctx, key, e)
	}

	keyView, err := model_core.NewViewUnmarshaler[wellknown.UInt32ValueView]().Unmarshal(key.Message.GetValue(), key.OutgoingReferences.GetDegree())
	if err != nil {
		return model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata]{}, err
	}
	n := keyView.GetValue()
	c.lock.Lock()
	c.evaluations[n]++
	c.lock.Unlock()

	action := c.actions[n%standInKind]
	newExecuteRequest := func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) protorecord.Built[model_analysis_pb.ExecuteRequestView] {
		return (&model_analysis_pb.ExecuteRequestBuilder{}).
			SetPlatformPkixPublicKey(c.platformPublicKey).
			SetActionReference(patcher.AddDecodableReference(
				model_core.CopyDecodable(action, model_core.CaptureExistingObject(e, action.Value)),
			).Build()).
			Build()
	}
	switch kind := n / standInKind * standInKind; kind {
	case standInExitCodeIsData, standInTest:
		failureDeclaration := model_analysis_pb.FailureDeclaration_EXIT_CODE_IS_DATA
		if kind == standInTest {
			failureDeclaration = model_analysis_pb.FailureDeclaration_TEST
		}
		actionResult := e.GetValue(
			model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) protorecord.Built[model_core_pb.TopLevelAnyView] {
				return model_core.NewTopLevelAny(
					model_analysis_pb.ActionResult_KeyView{}.Type(),
					(&model_analysis_pb.ActionResult_KeyBuilder{}).
						SetExecuteRequest(newExecuteRequest(patcher)).
						SetFailureDeclaration(failureDeclaration),
				)
			}),
			model_core.EraseUnmarshaler(model_core.NewViewUnmarshaler[model_analysis_pb.ActionResult_ValueView]()),
		)
		if !actionResult.IsSet() {
			return model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata]{}, evaluation.ErrMissingDependency
		}
		v := actionResult.Message.(model_analysis_pb.ActionResult_ValueView)
		if v.GetTimedOut() {
			return newUInt32Value(standInTimedOut), nil
		}
		return newUInt32Value(uint32(v.GetExitCode())), nil
	case standInMustSucceed:
		successfulActionResult := e.GetValue(
			model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) protorecord.Built[model_core_pb.TopLevelAnyView] {
				return model_core.NewTopLevelAny(
					model_analysis_pb.SuccessfulActionResult_KeyView{}.Type(),
					(&model_analysis_pb.SuccessfulActionResult_KeyBuilder{}).
						SetExecuteRequest(newExecuteRequest(patcher)),
				)
			}),
			model_core.EraseUnmarshaler(model_core.NewViewUnmarshaler[model_analysis_pb.SuccessfulActionResult_ValueView]()),
		)
		if !successfulActionResult.IsSet() {
			return model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata]{}, evaluation.ErrMissingDependency
		}
		return newUInt32Value(0), nil
	default:
		panic("unknown kind of stand-in key")
	}
}

func (c *failureCachingTestComputer) ComputeObject(keyTypeName string, value model_core.TopLevelMessage[[]byte, object.LocalReference]) (any, error) {
	return c.analysis.ComputeObject(keyTypeName, value)
}

func (c *failureCachingTestComputer) GetKeyProperties(key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]) evaluation.KeyProperties {
	switch key.Message.GetType().String() {
	case stringValueKeyTypeName, uint32ValueKeyTypeName:
		// Like the functions they stand in for, stand-in keys
		// compute values that are worth caching.
		return evaluation.KeyProperties{}
	default:
		return c.analysis.GetKeyProperties(key)
	}
}

func (c *failureCachingTestComputer) NarrowedFrom(key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]) (model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference], bool) {
	switch key.Message.GetType().String() {
	case stringValueKeyTypeName, uint32ValueKeyTypeName:
		var badKey model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]
		return badKey, false
	default:
		return c.analysis.NarrowedFrom(key)
	}
}

func (c *failureCachingTestComputer) GetIdentity(ctx context.Context, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference], value model_core.TopLevelMessage[[]byte, object.LocalReference], e evaluation.Environment[object.LocalReference, model_core.ReferenceMetadata]) (evaluation.IdentityKind, model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata], error) {
	return c.analysis.GetIdentity(ctx, key, value, e)
}

// failureCachingTestHarness performs successive builds that share an
// evaluation cache, using the evaluator, the analysis functions that
// run actions, and a fake worker.
type failureCachingTestHarness struct {
	worker  *failureCachingTestWorker
	actions []model_core.Decodable[object.LocalReference]
	build   func(requested ...uint32) failureCachingTestBuildResult
}

// failureCachingTestBuildResult contains the observations of a single
// build performed by failureCachingTestHarness.
type failureCachingTestBuildResult struct {
	// The values of the requested stand-in keys, if the build
	// succeeded.
	values map[uint32]uint32
	// The error with which the build failed, if any.
	err error
	// The number of times each stand-in key was evaluated.
	evaluations map[uint32]int
	// The number of tags updated by the build.
	updatedTagsCount int
}

func newFailureCachingTestHarness(t *testing.T, actionCount int) *failureCachingTestHarness {
	ctx := context.Background()
	storage := &failureCachingTestStorage{
		objects: map[object.LocalReference]*object.Contents{},
		tags:    map[[sha256.Size]byte]object.LocalReference{},
	}
	binaryEncoderFactory := model_encoding.NewBinaryEncoderFactory(true)
	actionEncoders := model_core.MustBuildRepeatedMessage[model_encoding_pb.BinaryEncoderView, *model_encoding_pb.BinaryEncoderBuilder]()
	actionEncoder := util.Must(binaryEncoderFactory.NewDeterministicBinaryEncoder(actionEncoders, uint32(object.SHA256V1ReferenceFormat.GetMaximumObjectSizeBytes())))

	var actions []model_core.Decodable[object.LocalReference]
	for i := 0; i < actionCount; i++ {
		command := util.Must(storeFailureCachingTestObject(ctx, storage, actionEncoder, func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) protorecord.Built[model_command_pb.CommandView] {
			return (&model_command_pb.CommandBuilder{}).SetWorkingDirectory(fmt.Sprintf("action%d", i)).Build()
		}))
		actions = append(actions, util.Must(storeFailureCachingTestObject(ctx, storage, actionEncoder, func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) protorecord.Built[model_command_pb.ActionView] {
			return (&model_command_pb.ActionBuilder{}).
				SetCommandReference(patcher.AddDecodableReference(
					model_core.CopyDecodable(command, model_core.CaptureExistingObject(storage, command.Value)),
				).Build()).
				SetInputRootReference((&model_filesystem_pb.DirectoryReferenceBuilder{}).Build()).
				Build()
		})))
	}
	worker := &failureCachingTestWorker{
		storage: storage,
		encoder: actionEncoder,
		outputs: util.Must(storeFailureCachingTestObject(ctx, storage, actionEncoder, func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) protorecord.Built[model_command_pb.OutputsView] {
			return (&model_command_pb.OutputsBuilder{}).
				SetLogs(protorecord.BuildRepeatedMessage((&model_command_pb.LogBuilder{}).SetName("stdout").Build())).
				Build()
		})),
		outcomes:   map[object.LocalReference]failureCachingTestOutcome{},
		executions: map[object.LocalReference]int{},
	}

	// Use a fixed key, so that keys are the same for every run of the
	// test.
	platformPrivateKey := util.Must(ecdh.P256().NewPrivateKey(bytes.Repeat([]byte{0x44}, 32)))
	platformPublicKey := util.Must(x509.MarshalPKIXPublicKey(platformPrivateKey.PublicKey()))
	cacheDeterministicEncoder := util.Must(model_encoding.NewEncryptingDeterministicBinaryEncoder(bytes.Repeat([]byte{0x42}, 32), nil))
	cacheKeyedEncoder := util.Must(model_encoding.NewEncryptingKeyedBinaryEncoder(bytes.Repeat([]byte{0x43}, 32), nil))
	chunkingParameters := util.Must(chunking.NewParameters(1<<16, 8<<16, object.SHA256V1ReferenceFormat))
	actionEncodersKeyReference := util.Must(model_core.ComputeTopLevelMessageReference(
		model_core.NewSimpleTopLevelMessage[object.LocalReference](model_core.PackAny(
			model_analysis_pb.ActionEncoders_KeyView{}.Type(),
			&model_analysis_pb.ActionEncoders_KeyBuilder{},
		)),
		object.SHA256V1ReferenceFormat,
	))
	actionEncodersValue := model_core.NewSimpleTopLevelMessage[object.LocalReference](util.Must(protorecord.Marshal(
		(&model_analysis_pb.ActionEncoders_ValueBuilder{}).
			SetActionEncoders(protorecord.BuildRepeatedMessage[model_encoding_pb.BinaryEncoderView]()).
			Build(),
	)))

	// If actions fail, their outputs are read to include the output
	// of the command in the error message.
	directoryAccessParametersKeyReference := util.Must(model_core.ComputeTopLevelMessageReference(
		model_core.NewSimpleTopLevelMessage[object.LocalReference](model_core.PackAny(
			model_analysis_pb.DirectoryAccessParameters_KeyView{}.Type(),
			&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{},
		)),
		object.SHA256V1ReferenceFormat,
	))
	directoryAccessParametersValue := model_core.NewSimpleTopLevelMessage[object.LocalReference](util.Must(protorecord.Marshal(
		(&model_analysis_pb.DirectoryAccessParameters_ValueBuilder{}).
			SetDirectoryAccessParameters((&model_filesystem_pb.DirectoryAccessParametersBuilder{}).Build()).
			Build(),
	)))
	fileAccessParametersKeyReference := util.Must(model_core.ComputeTopLevelMessageReference(
		model_core.NewSimpleTopLevelMessage[object.LocalReference](model_core.PackAny(
			model_analysis_pb.FileAccessParameters_KeyView{}.Type(),
			&model_analysis_pb.FileAccessParameters_KeyBuilder{},
		)),
		object.SHA256V1ReferenceFormat,
	))
	fileAccessParametersValue := model_core.NewSimpleTopLevelMessage[object.LocalReference](util.Must(protorecord.Marshal(
		(&model_analysis_pb.FileAccessParameters_ValueBuilder{}).
			SetFileAccessParameters((&model_filesystem_pb.FileAccessParametersBuilder{}).Build()).
			Build(),
	)))

	builds := 0
	build := func(requested ...uint32) failureCachingTestBuildResult {
		storage.takeUpdatedTagsCount()
		computer := &failureCachingTestComputer{
			analysis: analysis.NewTypedComputer(analysis.NewBaseComputer[object.LocalReference, model_core.ReferenceMetadata](
				model_parser.NewParsedObjectPoolIngester[object.LocalReference](nil, storage),
				object.SHA256V1ReferenceFormat,
				chunkingParameters,
				/* filePool = */ nil,
				worker,
				/* bzlFileBuiltins = */ nil,
				/* buildFileBuiltins = */ nil,
				semaphore.NewWeighted(1),
				binaryEncoderFactory,
				/* credentialGrant = */ nil,
				/* buildAuthorization = */ nil,
			)),
			actions:           actions,
			platformPublicKey: platformPublicKey,
			requested:         requested,
			evaluations:       map[uint32]int{},
		}
		queues := evaluation.NewSimpleRecursiveComputerEvaluationQueuesFactory[object.LocalReference, model_core.ReferenceMetadata](4).NewQueues()
		recursiveComputer := evaluation.NewRecursiveComputer(
			computer,
			queues,
			object.SHA256V1ReferenceFormat,
			chunkingParameters,
			storage,
			storage,
			/* valueGranularityTagKeyReference = */ object.MustNewSHA256V1LocalReference("9aa6b4ec3b3a1b6c3c4d7b0b07dcb1f3ee5e2e2a59a4b2e5e1f4e0de8d0e5c1a", 100, 0, 0, 0),
			/* graphletGranularityTagKeyReference = */ object.LocalReference{},
			model_parser.NewParsedObjectReader(
				storage,
				model_parser.NewChainedObjectParser(
					model_parser.NewEncodedObjectParser[object.LocalReference](cacheDeterministicEncoder),
					model_parser.NewProtoObjectParser[object.LocalReference, model_evaluation_pb.GraphletView](),
				),
			),
			model_parser.NewParsedObjectReader(
				storage,
				model_parser.NewChainedObjectParser(
					model_parser.NewEncodedObjectParser[object.LocalReference](cacheKeyedEncoder),
					model_parser.NewProtoObjectParser[object.LocalReference, model_evaluation_cache_pb.LookupResultView](),
				),
			),
			model_parser.NewParsedObjectReader(
				storage,
				model_parser.NewChainedObjectParser(
					model_parser.NewEncodedObjectParser[object.LocalReference](cacheDeterministicEncoder),
					model_parser.NewProtoObjectParser[object.LocalReference, model_evaluation_cache_pb.LookupResult_InitialView](),
				),
			),
			model_parser.NewParsedObjectReader(
				storage,
				model_parser.NewChainedObjectParser(
					model_parser.NewEncodedObjectParser[object.LocalReference](cacheDeterministicEncoder),
					model_parser.NewProtoObjectParser[object.LocalReference, list_pb.ListView[model_evaluation_pb.KeysView]](),
				),
			),
			model_parser.NewParsedObjectReader(
				storage,
				model_parser.NewChainedObjectParser(
					model_parser.NewEncodedObjectParser[object.LocalReference](cacheDeterministicEncoder),
					model_parser.NewProtoObjectParser[object.LocalReference, list_pb.ListView[model_evaluation_cache_pb.LookupResult_ImpureEvaluationsView]](),
				),
			),
			model_parser.NewParsedObjectReader(
				storage,
				model_parser.NewChainedObjectParser(
					model_parser.NewEncodedObjectParser[object.LocalReference](cacheDeterministicEncoder),
					model_parser.NewProtoObjectParser[object.LocalReference, model_evaluation_pb.EvaluationView](),
				),
			),
			/* footprintHitReader = */ nil,
			/* hoistedDependenciesReader = */ nil,
			cacheDeterministicEncoder,
			cacheKeyedEncoder,
			clock.SystemClock,
			time.Hour,
			/* minimumCachedGraphletHeight = */ 0,
			/* maximumAwaitingUploadKeys = */ 0,
			/* maximumResidentKeys = */ 0,
			evaluation.FootprintLimits{},
			/* hoistedKeys = */ evaluation.NewHoistedKeys(nil),
			/* verifyListedClaims = */ false,
		)
		require.NoError(t, recursiveComputer.OverrideKeyState(actionEncodersKeyReference, actionEncodersValue))
		require.NoError(t, recursiveComputer.OverrideKeyState(directoryAccessParametersKeyReference, directoryAccessParametersValue))
		require.NoError(t, recursiveComputer.OverrideKeyState(fileAccessParametersKeyReference, fileAccessParametersValue))

		// Request a key that is different for every build, so
		// that it is always evaluated.
		builds++
		requestedKeyState, err := recursiveComputer.GetOrCreateKeyState(
			model_core.NewSimpleTopLevelMessage[object.LocalReference](model_core.PackAny(
				wellknown.StringValueView{}.Type(),
				(&wellknown.StringValueBuilder{}).SetValue(fmt.Sprintf("build-%d", builds)),
			)),
		)
		require.NoError(t, err)
		errBuild := program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
			queues.ProcessAllEvaluatableKeys(dependenciesGroup, recursiveComputer)
			return recursiveComputer.WaitForEvaluation(ctx, requestedKeyState)
		})

		// Upload the results of all keys that were evaluated,
		// even if the build failed. The executor uploads results
		// concurrently with evaluation, so that keys evaluated
		// before a failure are also written if their upload
		// completes before the build is stopped.
		recursiveComputer.GracefullyStopUploading([]*evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{requestedKeyState})
		for {
			shouldContinue, err := recursiveComputer.ProcessNextUploadableKey(ctx)
			require.NoError(t, err)
			if !shouldContinue {
				break
			}
		}
		result := failureCachingTestBuildResult{
			err:              errBuild,
			evaluations:      computer.evaluations,
			updatedTagsCount: storage.takeUpdatedTagsCount(),
		}
		if errBuild == nil {
			result.values = computer.values
		}
		return result
	}
	return &failureCachingTestHarness{
		worker:  worker,
		actions: actions,
		build:   build,
	}
}

// TestFailureCachingAcrossBuilds performs builds through the evaluator
// with its evaluation cache, and the analysis functions that run
// actions (RawActionResult, ActionResult and SuccessfulActionResult).
// It shows which results of failed actions subsequent builds obtain
// from the cache, as opposed to running the action again.
//
// The functions requesting results of actions (repository rules,
// build actions and TestResult) are replaced by stand-in keys, as the
// real ones need a fully analyzed workspace.
func TestFailureCachingAcrossBuilds(t *testing.T) {
	completed := func(exitCode int64) failureCachingTestOutcome {
		return failureCachingTestOutcome{exitCode: exitCode}
	}
	timedOut := failureCachingTestOutcome{status: status.New(codes.DeadlineExceeded, "Command execution timed out")}
	notStarted := failureCachingTestOutcome{status: status.New(codes.InvalidArgument, "Failed to run command: Executable not found")}

	t.Run("Success", func(t *testing.T) {
		// Results of actions that succeeded are obtained from
		// the cache.
		h := newFailureCachingTestHarness(t, 3)
		for _, action := range h.actions {
			h.worker.setOutcome(action, completed(0))
		}
		for i := 0; i < 2; i++ {
			r := h.build(standInExitCodeIsData+0, standInMustSucceed+1, standInTest+2)
			require.NoError(t, r.err)
			require.Equal(t, map[uint32]uint32{standInExitCodeIsData + 0: 0, standInMustSucceed + 1: 0, standInTest + 2: 0}, r.values)
			for _, action := range h.actions {
				require.Equal(t, 1, h.worker.getExecutions(action))
			}
		}
	})

	t.Run("NonZeroExitCodeIsData", func(t *testing.T) {
		// Requesters to which the exit code is data (e.g.,
		// repository_ctx.execute()) obtain a non-zero exit code
		// from the cache, without running the action again.
		h := newFailureCachingTestHarness(t, 1)
		h.worker.setOutcome(h.actions[0], completed(1))
		for i := 0; i < 2; i++ {
			r := h.build(standInExitCodeIsData)
			require.NoError(t, r.err)
			require.Equal(t, map[uint32]uint32{standInExitCodeIsData: 1}, r.values)
			require.Equal(t, 1, h.worker.getExecutions(h.actions[0]))
		}
	})

	t.Run("FailedActionThatMustSucceed", func(t *testing.T) {
		// A build action that fails is a failure of the build,
		// which may need to be retried. SuccessfulActionResult
		// requests the result with failure declaration
		// FAILURE_IS_ERROR, meaning RawActionResult taints it.
		// Neither it nor anything that depends on it is written
		// to the cache, so that the next build runs the action
		// again.
		h := newFailureCachingTestHarness(t, 1)
		h.worker.setOutcome(h.actions[0], completed(1))
		for i := 0; i < 2; i++ {
			r := h.build(standInMustSucceed)
			require.ErrorContains(t, r.err, "action completed with non-zero exit code 1")
			require.Equal(t, i+1, h.worker.getExecutions(h.actions[0]))
			require.Zero(t, r.updatedTagsCount)
		}

		// Once the action succeeds, its result is written to
		// the cache, and subsequent builds don't run it again.
		h.worker.setOutcome(h.actions[0], completed(0))
		for i := 0; i < 2; i++ {
			r := h.build(standInMustSucceed)
			require.NoError(t, r.err)
			require.Equal(t, 3, h.worker.getExecutions(h.actions[0]))
		}
	})

	t.Run("FailedTest", func(t *testing.T) {
		// A test that failed is reported, but neither it nor
		// anything that depends on it is written to the cache,
		// so that the next build runs it again.
		h := newFailureCachingTestHarness(t, 1)
		h.worker.setOutcome(h.actions[0], completed(1))
		for i := 0; i < 2; i++ {
			r := h.build(standInTest)
			require.NoError(t, r.err)
			require.Equal(t, map[uint32]uint32{standInTest: 1}, r.values)
			require.Equal(t, i+1, h.worker.getExecutions(h.actions[0]))
			require.NotZero(t, r.evaluations[standInTest])
			require.Zero(t, r.updatedTagsCount)
		}

		// Once the test passes, its result is written to the
		// cache, and subsequent builds don't run it again.
		h.worker.setOutcome(h.actions[0], completed(0))
		for i := 0; i < 2; i++ {
			r := h.build(standInTest)
			require.NoError(t, r.err)
			require.Equal(t, map[uint32]uint32{standInTest: 0}, r.values)
			require.Equal(t, 3, h.worker.getExecutions(h.actions[0]))
		}
	})

	t.Run("SameCommandRequestedBothWays", func(t *testing.T) {
		// Requesters of the same action that make different
		// failure declarations request different keys. Each of
		// them runs the action, even if it succeeds.
		h := newFailureCachingTestHarness(t, 1)
		h.worker.setOutcome(h.actions[0], completed(0))
		for i := 0; i < 2; i++ {
			r := h.build(standInExitCodeIsData, standInMustSucceed)
			require.NoError(t, r.err)
			require.Equal(t, map[uint32]uint32{standInExitCodeIsData: 0, standInMustSucceed: 0}, r.values)
			require.Equal(t, 2, h.worker.getExecutions(h.actions[0]))
		}

		// If the action fails, subsequent builds only run it
		// again for the requester that needs it to succeed.
		h = newFailureCachingTestHarness(t, 1)
		h.worker.setOutcome(h.actions[0], completed(1))
		r := h.build(standInExitCodeIsData)
		require.NoError(t, r.err)
		require.Equal(t, map[uint32]uint32{standInExitCodeIsData: 1}, r.values)
		require.Equal(t, 1, h.worker.getExecutions(h.actions[0]))
		for i := 0; i < 2; i++ {
			r := h.build(standInExitCodeIsData, standInMustSucceed)
			require.ErrorContains(t, r.err, "action completed with non-zero exit code 1")
			require.Equal(t, 2+i, h.worker.getExecutions(h.actions[0]))
		}
	})

	t.Run("TestThatTimedOut", func(t *testing.T) {
		// A test that timed out did not run to completion. It
		// is reported, but neither it nor anything that depends
		// on it is written to the cache, so that the next build
		// runs it again.
		h := newFailureCachingTestHarness(t, 1)
		h.worker.setOutcome(h.actions[0], timedOut)
		for i := 0; i < 2; i++ {
			r := h.build(standInTest)
			require.NoError(t, r.err)
			require.Equal(t, map[uint32]uint32{standInTest: standInTimedOut}, r.values)
			require.Equal(t, i+1, h.worker.getExecutions(h.actions[0]))
			require.NotZero(t, r.evaluations[standInTest])
			require.Zero(t, r.updatedTagsCount)
		}

		// Once the test passes, its result is written to the
		// cache, and subsequent builds don't run it again.
		h.worker.setOutcome(h.actions[0], completed(0))
		for i := 0; i < 2; i++ {
			r := h.build(standInTest)
			require.NoError(t, r.err)
			require.Equal(t, map[uint32]uint32{standInTest: 0}, r.values)
			require.Equal(t, 3, h.worker.getExecutions(h.actions[0]))
		}
	})

	t.Run("ActionThatDidNotRunToCompletion", func(t *testing.T) {
		// An action that could not be started yields an error.
		// The result of the worker is not written to the cache,
		// so the next build runs the action again.
		h := newFailureCachingTestHarness(t, 1)
		h.worker.setOutcome(h.actions[0], notStarted)
		for i := 0; i < 2; i++ {
			r := h.build(standInExitCodeIsData)
			require.ErrorContains(t, r.err, "Executable not found")
			require.Equal(t, i+1, h.worker.getExecutions(h.actions[0]))
			require.Zero(t, r.updatedTagsCount)
		}
	})
}
