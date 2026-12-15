package analysis_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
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
	model_executewithstorage_pb "bonanza.build/pkg/proto/model/executewithstorage"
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

// failureCachingTestStorage is an in-memory object and tag store that
// is shared by the evaluation cache and the action cache. It counts the
// number of tags that are written.
type failureCachingTestStorage struct {
	lock        sync.Mutex
	objects     map[object.LocalReference]*object.Contents
	tags        map[[sha256.Size]byte]object.LocalReference
	updatedTags int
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
	s.updatedTags++
	s.lock.Unlock()
	return nil
}

// failureCachingTestWorker is a fake worker that runs actions by
// returning a result with the exit code that the test configured for
// the action. It counts the number of times each action is run.
type failureCachingTestWorker struct {
	storage *failureCachingTestStorage
	encoder model_encoding.DeterministicBinaryEncoder
	outputs model_core.Decodable[object.LocalReference]

	lock       sync.Mutex
	exitCodes  map[object.LocalReference]int64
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
		exitCode := w.exitCodes[action.Reference.Value]
		w.executions[action.Reference.Value]++
		w.lock.Unlock()

		resultReference, err := storeFailureCachingTestObject(ctx, w.storage, w.encoder, func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) protorecord.PayloadBuilder {
			return (&model_command_pb.ResultBuilder{}).
				SetExitCode(exitCode).
				SetOutputsReference(patcher.AddDecodableReference(
					model_core.CopyDecodable(w.outputs, model_core.CaptureExistingObject(w.storage, w.outputs.Value)),
				).Build())
		})
		*resultReferenceOut = &resultReference
		*errOut = err
	}
}

// storeFailureCachingTestObject creates an object containing a message,
// and writes it to storage.
func storeFailureCachingTestObject(ctx context.Context, storage *failureCachingTestStorage, encoder model_encoding.DeterministicBinaryEncoder, build func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) protorecord.PayloadBuilder) (model_core.Decodable[object.LocalReference], error) {
	createdObject, err := model_core.MarshalAndEncodeDeterministic(
		model_core.MustBuildPatchedMessage(build),
		object.SHA256V1ReferenceFormat,
		encoder,
	)
	if err != nil {
		return model_core.Decodable[object.LocalReference]{}, err
	}
	capturedObject, err := createdObject.Value.Capture(ctx, storage)
	if err != nil {
		return model_core.Decodable[object.LocalReference]{}, err
	}
	return model_core.CopyDecodable(createdObject, storage.ReferenceObject(capturedObject)), nil
}

// Stand-in keys for TestResult and TestSummary. These are UInt32Value
// keys, of which the value of the key determines its role.
const (
	// testResultStandInKeyBase+i stands in for TestResult of test
	// i. It requests the result of the test's action with the TEST
	// failure declaration, as TestResult does.
	testResultStandInKeyBase = 1000
	// testSummaryStandInKey stands in for TestSummary. It obtains
	// the values of the stand-ins of TestResult of all tests.
	testSummaryStandInKey = 2000
)

var (
	uint32ValueKeyTypeName = messagetype_pb.Name(wellknown.UInt32ValueView{}.Type())
	stringValueKeyTypeName = messagetype_pb.Name(wellknown.StringValueView{}.Type())
)

// failureCachingTestComputer evaluates keys of RawActionResult and
// ActionEncoders using the analysis computer, and the stand-in keys of
// TestResult and TestSummary using functions provided by the test. It
// counts the number of times each stand-in key is evaluated.
type failureCachingTestComputer struct {
	analysis          evaluation.Computer[object.LocalReference, model_core.ReferenceMetadata]
	testActions       []model_core.Decodable[object.LocalReference]
	platformPublicKey []byte

	lock        sync.Mutex
	evaluations map[uint32]int
	// The value of the key requested by the build.
	requestedValue uint32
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
		// The key requested by the build.
		value := e.GetValue(model_core.NewSimplePatchedMessage[model_core.ReferenceMetadata](newUInt32Key(testSummaryStandInKey)), uint32ValueUnmarshaler)
		if !value.IsSet() {
			return model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata]{}, evaluation.ErrMissingDependency
		}
		v := value.Message.(wellknown.UInt32ValueView).GetValue()
		c.lock.Lock()
		c.requestedValue = v
		c.lock.Unlock()
		return newUInt32Value(v), nil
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

	if n == testSummaryStandInKey {
		// Stand-in for TestSummary: the number of tests that
		// passed.
		passed, missing := uint32(0), false
		for i := range c.testActions {
			value := e.GetValue(model_core.NewSimplePatchedMessage[model_core.ReferenceMetadata](newUInt32Key(testResultStandInKeyBase+uint32(i))), uint32ValueUnmarshaler)
			if !value.IsSet() {
				missing = true
				continue
			}
			passed += value.Message.(wellknown.UInt32ValueView).GetValue()
		}
		if missing {
			return model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata]{}, evaluation.ErrMissingDependency
		}
		return newUInt32Value(passed), nil
	}

	// Stand-in for TestResult: request the result of the test's
	// action, declaring that it runs a test.
	testAction := c.testActions[n-testResultStandInKeyBase]
	rawActionResult := e.GetValue(
		model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) protorecord.Built[model_core_pb.TopLevelAnyView] {
			return model_core.NewTopLevelAny(
				model_analysis_pb.RawActionResult_KeyView{}.Type(),
				(&model_analysis_pb.RawActionResult_KeyBuilder{}).
					SetExecuteRequest((&model_analysis_pb.ExecuteRequestBuilder{}).
						SetPlatformPkixPublicKey(c.platformPublicKey).
						SetActionReference(patcher.AddDecodableReference(
							model_core.CopyDecodable(testAction, model_core.CaptureExistingObject(e, testAction.Value)),
						).Build()).
						Build()).
					SetFailureDeclaration(model_analysis_pb.FailureDeclaration_TEST),
			)
		}),
		model_core.EraseUnmarshaler(model_core.NewViewUnmarshaler[model_analysis_pb.RawActionResult_ValueView]()),
	)
	if !rawActionResult.IsSet() {
		return model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata]{}, evaluation.ErrMissingDependency
	}
	// The value of the stand-in does not depend on the outcome of
	// the test, so that a test that failed and then passed yields
	// the same value for the summary. The outcome is observed by
	// the test through the worker.
	return newUInt32Value(1), nil
}

func (c *failureCachingTestComputer) ComputeObject(keyTypeName string, value model_core.TopLevelMessage[[]byte, object.LocalReference]) (any, error) {
	return c.analysis.ComputeObject(keyTypeName, value)
}

func (c *failureCachingTestComputer) IsLookup(keyTypeName string) bool {
	if keyTypeName == uint32ValueKeyTypeName || keyTypeName == stringValueKeyTypeName {
		return false
	}
	return c.analysis.IsLookup(keyTypeName)
}

// TestFailureCachingAcrossBuilds performs builds that run tests, using
// the evaluator with its evaluation cache, the analysis functions that
// run actions (RawActionResult), and the action cache. It shows that a
// failed test is run again by the next build, while a test that passed
// is not, and that nothing that depends on a failed test is written to
// the evaluation cache.
//
// TestResult and TestSummary are replaced by stand-in keys, as these
// need a fully analyzed workspace (configured targets, file roots,
// query expansion). A harness that evaluates the real TestResult and
// TestSummary is a separate, later task.
func TestFailureCachingAcrossBuilds(t *testing.T) {
	ctx := context.Background()

	newHarness := func(t *testing.T) (*failureCachingTestStorage, *failureCachingTestWorker, []model_core.Decodable[object.LocalReference], func(cachedFailures *model_evaluation_pb.Action_CachedFailuresBuilder) (uint32, map[uint32]int, int)) {
		storage := &failureCachingTestStorage{
			objects: map[object.LocalReference]*object.Contents{},
			tags:    map[[sha256.Size]byte]object.LocalReference{},
		}
		binaryEncoderFactory := model_encoding.NewBinaryEncoderFactory(true)
		actionEncoders := model_core.MustBuildRepeatedMessage[model_encoding_pb.BinaryEncoderView, *model_encoding_pb.BinaryEncoderBuilder]()
		actionEncoder := util.Must(binaryEncoderFactory.NewDeterministicBinaryEncoder(actionEncoders, uint32(object.SHA256V1ReferenceFormat.GetMaximumObjectSizeBytes())))

		// Create two tests: one that is configured to fail,
		// and one that passes.
		var testActions []model_core.Decodable[object.LocalReference]
		for i := 0; i < 2; i++ {
			command := util.Must(storeFailureCachingTestObject(ctx, storage, actionEncoder, func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) protorecord.PayloadBuilder {
				return (&model_command_pb.CommandBuilder{}).SetWorkingDirectory(fmt.Sprintf("test%d", i))
			}))
			testActions = append(testActions, util.Must(storeFailureCachingTestObject(ctx, storage, actionEncoder, func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) protorecord.PayloadBuilder {
				return (&model_command_pb.ActionBuilder{}).
					SetCommandReference(patcher.AddDecodableReference(
						model_core.CopyDecodable(command, model_core.CaptureExistingObject(storage, command.Value)),
					).Build()).
					SetInputRootReference((&model_filesystem_pb.DirectoryReferenceBuilder{}).Build())
			})))
		}
		worker := &failureCachingTestWorker{
			storage: storage,
			encoder: actionEncoder,
			outputs: util.Must(storeFailureCachingTestObject(ctx, storage, actionEncoder, func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) protorecord.PayloadBuilder {
				return (&model_command_pb.OutputsBuilder{}).
					SetLogs(protorecord.BuildRepeatedMessage((&model_command_pb.LogBuilder{}).SetName("stdout").Build()))
			})),
			exitCodes:  map[object.LocalReference]int64{},
			executions: map[object.LocalReference]int{},
		}

		platformPrivateKey := util.Must(ecdh.P256().GenerateKey(rand.Reader))
		platformPublicKey := util.Must(x509.MarshalPKIXPublicKey(platformPrivateKey.PublicKey()))
		cacheDeterministicEncoder := util.Must(model_encoding.NewEncryptingDeterministicBinaryEncoder(bytes.Repeat([]byte{0x42}, 32), nil))
		cacheKeyedEncoder := util.Must(model_encoding.NewEncryptingKeyedBinaryEncoder(bytes.Repeat([]byte{0x43}, 32), nil))
		chunkingParameters := util.Must(chunking.NewParameters(1<<16, 8<<16, object.SHA256V1ReferenceFormat))
		actionCache := model_executewithstorage.NewTagBackedActionCache[object.LocalReference, model_core.ReferenceMetadata](
			storage,
			storage,
			object.SHA256V1ReferenceFormat,
			[]byte("signature public key"),
			actionEncoders,
			cacheKeyedEncoder,
			model_parser.NewParsedObjectReader(
				storage,
				model_parser.NewChainedObjectParser(
					model_parser.NewEncodedObjectParser[object.LocalReference](cacheKeyedEncoder),
					model_parser.NewProtoObjectParser[object.LocalReference, model_executewithstorage_pb.ActionResultCacheEntryView](),
				),
			),
		)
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

		builds := 0
		build := func(cachedFailures *model_evaluation_pb.Action_CachedFailuresBuilder) (uint32, map[uint32]int, int) {
			computer := &failureCachingTestComputer{
				analysis: analysis.NewTypedComputer(analysis.NewBaseComputer[object.LocalReference, model_core.ReferenceMetadata](
					model_parser.NewParsedObjectPoolIngester[object.LocalReference](nil, storage),
					object.SHA256V1ReferenceFormat,
					chunkingParameters,
					/* filePool = */ nil,
					worker,
					actionCache,
					protorecord.ToView(cachedFailures.Build()),
					/* bzlFileBuiltins = */ nil,
					/* buildFileBuiltins = */ nil,
					semaphore.NewWeighted(1),
					binaryEncoderFactory,
				)),
				testActions:       testActions,
				platformPublicKey: platformPublicKey,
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
				/* actionTagKeyReference = */ object.MustNewSHA256V1LocalReference("9aa6b4ec3b3a1b6c3c4d7b0b07dcb1f3ee5e2e2a59a4b2e5e1f4e0de8d0e5c1a", 100, 0, 0, 0),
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
				cacheDeterministicEncoder,
				cacheKeyedEncoder,
				clock.SystemClock,
				time.Hour,
				/* keepGoing = */ false,
			)
			require.NoError(t, recursiveComputer.OverrideKeyState(actionEncodersKeyReference, actionEncodersValue))

			// Request a key that is different for every
			// build, so that it is always evaluated.
			builds++
			requestedKeyState, err := recursiveComputer.GetOrCreateKeyState(
				model_core.NewSimpleTopLevelMessage[object.LocalReference](model_core.PackAny(
					wellknown.StringValueView{}.Type(),
					(&wellknown.StringValueBuilder{}).SetValue(fmt.Sprintf("build-%d", builds)),
				)),
			)
			require.NoError(t, err)
			require.NoError(t, program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
				queues.ProcessAllEvaluatableKeys(dependenciesGroup, recursiveComputer)
				return recursiveComputer.WaitForEvaluation(ctx, requestedKeyState)
			}))
			storage.lock.Lock()
			updatedTagsBefore := storage.updatedTags
			storage.lock.Unlock()
			recursiveComputer.GracefullyStopUploading()
			for {
				shouldContinue, err := recursiveComputer.ProcessNextUploadableKey(ctx)
				require.NoError(t, err)
				if !shouldContinue {
					break
				}
			}
			storage.lock.Lock()
			updatedTags := storage.updatedTags - updatedTagsBefore
			storage.lock.Unlock()

			return computer.requestedValue, computer.evaluations, updatedTags
		}
		return storage, worker, testActions, build
	}

	getExecutions := func(worker *failureCachingTestWorker, testActions []model_core.Decodable[object.LocalReference]) []int {
		worker.lock.Lock()
		defer worker.lock.Unlock()
		var executions []int
		for _, testAction := range testActions {
			executions = append(executions, worker.executions[testAction.Value])
		}
		return executions
	}

	t.Run("FailedTestRunsAgain", func(t *testing.T) {
		_, worker, testActions, build := newHarness(t)
		worker.exitCodes[testActions[0].Value] = 1

		// The first build runs both tests.
		passed, _, _ := build(&model_evaluation_pb.Action_CachedFailuresBuilder{})
		require.Equal(t, uint32(2), passed)
		require.Equal(t, []int{1, 1}, getExecutions(worker, testActions))

		// The next build runs the failed test again, while
		// the test that passed is obtained from the evaluation
		// cache without being evaluated. The stand-ins of the
		// failed test's TestResult and of TestSummary are
		// evaluated again, as they were not stored, and they
		// are not stored by this build either.
		passed, evaluations, updatedTags := build(&model_evaluation_pb.Action_CachedFailuresBuilder{})
		require.Equal(t, uint32(2), passed)
		require.Equal(t, []int{2, 1}, getExecutions(worker, testActions))
		require.NotZero(t, evaluations[testResultStandInKeyBase+0])
		require.Zero(t, evaluations[testResultStandInKeyBase+1])
		require.NotZero(t, evaluations[testSummaryStandInKey])
		require.Zero(t, updatedTags)

		// Once the test passes, its success replaces the
		// failure, and everything is stored.
		worker.lock.Lock()
		worker.exitCodes[testActions[0].Value] = 0
		worker.lock.Unlock()
		build(&model_evaluation_pb.Action_CachedFailuresBuilder{})
		require.Equal(t, []int{3, 1}, getExecutions(worker, testActions))

		// Subsequent builds run no tests, and obtain the
		// summary from the evaluation cache.
		_, evaluations, _ = build(&model_evaluation_pb.Action_CachedFailuresBuilder{})
		require.Equal(t, []int{3, 1}, getExecutions(worker, testActions))
		require.Empty(t, evaluations)
	})

	t.Run("CacheTestResultsYes", func(t *testing.T) {
		// With --cache_test_results=yes, the recorded failure
		// is returned without running the test. Nothing that
		// depends on it is stored in the evaluation cache, so
		// the summary is still evaluated again.
		_, worker, testActions, build := newHarness(t)
		worker.exitCodes[testActions[0].Value] = 1
		accept := func() *model_evaluation_pb.Action_CachedFailuresBuilder {
			return (&model_evaluation_pb.Action_CachedFailuresBuilder{}).SetTests(model_evaluation_pb.Action_CachedFailures_ACCEPT)
		}
		build(accept())
		require.Equal(t, []int{1, 1}, getExecutions(worker, testActions))

		_, evaluations, updatedTags := build(accept())
		require.Equal(t, []int{1, 1}, getExecutions(worker, testActions))
		require.NotZero(t, evaluations[testSummaryStandInKey])
		require.Zero(t, updatedTags)
	})
}
