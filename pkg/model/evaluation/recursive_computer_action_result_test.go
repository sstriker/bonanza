package evaluation_test

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"sync"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_tag "bonanza.build/pkg/model/tag"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// actionResultTestBase implements the analysis functions of
// RawActionResult and ActionResult. RawActionResult consumes the value
// of ActionEncoders, which the test overrides, like real builds
// override BuildSpecification on which ActionEncoders depends. It
// yields a reference to a result object and the exit code of the
// action, as determined by the test, like the real implementation does
// after executing the action. ActionResult copies the exit code from the
// value of RawActionResult. All other functions are left
// unimplemented.
type actionResultTestBase struct {
	model_analysis.Computer[object.LocalReference, model_core.ReferenceMetadata]

	results  map[int64]object.LocalReference
	exitCode int64
}

func (c *actionResultTestBase) ComputeRawActionResultValue(ctx context.Context, key model_core.Message[model_analysis_pb.RawActionResult_KeyView, object.LocalReference], e model_analysis.RawActionResultEnvironment[object.LocalReference, model_core.ReferenceMetadata]) (model_analysis.PatchedRawActionResultValue[model_core.ReferenceMetadata], error) {
	if !e.GetActionEncodersValue(&model_analysis_pb.ActionEncoders_KeyBuilder{}).IsSet() {
		return model_analysis.PatchedRawActionResultValue[model_core.ReferenceMetadata]{}, model_evaluation.ErrMissingDependency
	}
	resultReference := util.Must(model_core.NewDecodable(c.results[c.exitCode], nil))
	return model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) *model_analysis_pb.RawActionResult_ValueBuilder {
		return (&model_analysis_pb.RawActionResult_ValueBuilder{}).
			SetResultReference(patcher.AddDecodableReference(
				model_core.CopyDecodable(resultReference, model_core.CaptureExistingObject(e, resultReference.Value)),
			).Build()).
			SetExitCode(c.exitCode)
	}), nil
}

func (*actionResultTestBase) ComputeActionResultValue(ctx context.Context, key model_core.Message[model_analysis_pb.ActionResult_KeyView, object.LocalReference], e model_analysis.ActionResultEnvironment[object.LocalReference, model_core.ReferenceMetadata]) (model_analysis.PatchedActionResultValue[model_core.ReferenceMetadata], error) {
	rawActionResultValue := e.GetRawActionResultValue(
		model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.ReferenceMetadata]) *model_analysis_pb.RawActionResult_KeyBuilder {
			return (&model_analysis_pb.RawActionResult_KeyBuilder{}).
				SetExecuteRequest(model_core.Patch(e, model_core.Nested(key, key.Message.GetExecuteRequest())).Merge(patcher))
		}),
	)
	if !rawActionResultValue.IsSet() {
		return model_analysis.PatchedActionResultValue[model_core.ReferenceMetadata]{}, model_evaluation.ErrMissingDependency
	}
	return model_core.NewSimplePatchedMessage[model_core.ReferenceMetadata](
		(&model_analysis_pb.ActionResult_ValueBuilder{}).SetExitCode(rawActionResultValue.Message.GetExitCode()),
	), nil
}

// actionResultTestComputer evaluates analysis keys using the generated
// typed computer, and probe keys by requesting the ActionResult key.
type actionResultTestComputer struct {
	typed model_evaluation.Computer[object.LocalReference, model_core.ReferenceMetadata]

	lock     sync.Mutex
	exitCode int64
}

func newActionResultTestKey() *model_analysis_pb.ActionResult_KeyBuilder {
	return (&model_analysis_pb.ActionResult_KeyBuilder{}).SetExecuteRequest(
		(&model_analysis_pb.ExecuteRequestBuilder{}).Build(),
	)
}

var actionResultValueUnmarshaler = model_core.EraseUnmarshaler(model_core.NewViewUnmarshaler[model_analysis_pb.ActionResult_ValueView]())

func (c *actionResultTestComputer) ComputeValue(ctx context.Context, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference], e model_evaluation.Environment[object.LocalReference, model_core.ReferenceMetadata]) (model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata], error) {
	if key.Message.GetType().String() != "google.protobuf.StringValue" {
		return c.typed.ComputeValue(ctx, key, e)
	}
	value := e.GetValue(
		model_core.NewSimplePatchedMessage[model_core.ReferenceMetadata](
			model_core.NewTopLevelAny((model_analysis_pb.ActionResult_KeyView{}).Type(), newActionResultTestKey()),
		),
		actionResultValueUnmarshaler,
	)
	if !value.IsSet() {
		return model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata]{}, model_evaluation.ErrMissingDependency
	}
	exitCode := value.Message.(model_analysis_pb.ActionResult_ValueView).GetExitCode()
	c.lock.Lock()
	c.exitCode = exitCode
	c.lock.Unlock()
	return protoValue(&wrapperspb.UInt32Value{Value: uint32(exitCode)}), nil
}

func (c *actionResultTestComputer) ComputeObject(keyTypeName string, value model_core.TopLevelMessage[[]byte, object.LocalReference]) (any, error) {
	return c.typed.ComputeObject(keyTypeName, value)
}

func (c *actionResultTestComputer) IsLookup(keyTypeName string) bool {
	if keyTypeName == "google.protobuf.StringValue" {
		return false
	}
	return c.typed.IsLookup(keyTypeName)
}

// runActionBuild performs a build in which the action yields the
// provided exit code, returning the exit code that the build observed
// for the ActionResult key.
func (h *cacheTestHarness) runActionBuild(ctx context.Context, results map[int64]object.LocalReference, exitCode int64) (int64, []model_evaluation.Flake[object.LocalReference, model_core.ReferenceMetadata], error) {
	computer := &actionResultTestComputer{
		typed: model_analysis.NewTypedComputer(model_analysis.Computer[object.LocalReference, model_core.ReferenceMetadata](&actionResultTestBase{
			results:  results,
			exitCode: exitCode,
		})),
	}
	queues := model_evaluation.NewSimpleRecursiveComputerEvaluationQueuesFactory[object.LocalReference, model_core.ReferenceMetadata](4).NewQueues()
	recursiveComputer := model_evaluation.NewRecursiveComputer(
		computer,
		queues,
		object.SHA256V1ReferenceFormat,
		testChunkingParameters,
		h.storage,
		h.storage,
		/* actionTagKeyReference = */ object.MustNewSHA256V1LocalReference("9aa6b4ec3b3a1b6c3c4d7b0b07dcb1f3ee5e2e2a59a4b2e5e1f4e0de8d0e5c1a", 100, 0, 0, 0),
		h.graphletReader,
		h.lookupResultReader,
		h.lookupResultInitialReader,
		h.keysReader,
		h.cacheDeterministicEncoder,
		h.cacheKeyedEncoder,
		h.clock,
		cacheTestIndirectionMaximumAge,
		h.resultTagMode,
		h.maximumRestartedKeysRatio,
	)
	recursiveComputer.SetValueClassifier(model_analysis.ClassifyValue[object.LocalReference])
	actionEncodersKeyReference := util.Must(model_core.ComputeTopLevelMessageReference(
		model_core.NewSimpleTopLevelMessage[object.LocalReference](
			model_core.PackAny((model_analysis_pb.ActionEncoders_KeyView{}).Type(), &model_analysis_pb.ActionEncoders_KeyBuilder{}),
		),
		object.SHA256V1ReferenceFormat,
	))
	actionEncodersValue := util.Must(protorecord.Marshal((&model_analysis_pb.ActionEncoders_ValueBuilder{}).Build()))
	if err := recursiveComputer.OverrideKeyState(actionEncodersKeyReference, model_core.NewSimpleTopLevelMessage[object.LocalReference](actionEncodersValue)); err != nil {
		return 0, nil, err
	}
	probeKeyState, err := recursiveComputer.GetOrCreateKeyState(
		util.Must(
			marshalTestTopLevelAny(
				model_core.NewSimpleTopLevelMessage[object.LocalReference, proto.Message](
					&wrapperspb.StringValue{Value: fmt.Sprintf("probe-%d", probeCounter.Add(1))},
				),
			),
		),
	)
	if err != nil {
		return 0, nil, err
	}
	errBuild := program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		for range 4 {
			siblingsGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
				for {
					if shouldContinue, err := recursiveComputer.ProcessNextUploadableKey(ctx); err != nil {
						return err
					} else if !shouldContinue {
						return nil
					}
				}
			})
		}
		return program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
			queues.ProcessAllEvaluatableKeys(dependenciesGroup, recursiveComputer)
			siblingsGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
				return recursiveComputer.WaitForSettled(ctx, probeKeyState)
			})
			dependenciesGroup.Go(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
				<-ctx.Done()
				recursiveComputer.GracefullyStopUploading()
				return nil
			})
			return nil
		})
	})
	computer.lock.Lock()
	defer computer.lock.Unlock()
	return computer.exitCode, recursiveComputer.GetFlakes(), errBuild
}

// TestRecursiveComputerActionResultFailurePolicy checks that a success
// of an action is preferred over a failure that another build stored
// in the cache, using the key types and classifier of the analysis
// computer. The first build observes one exit code, the second build
// another. The first build's cache entries reappear right before the
// second build's writes are answered, as if both builds ran
// concurrently. The builds race for the cache entry of
// RawActionResult, as the cache entries of ActionResult depend on its
// value. RawActionResult hoists its only variable dependency, meaning
// that it does not write a separate value entry, and that the builds
// race for its graphlet.
func TestRecursiveComputerActionResultFailurePolicy(t *testing.T) {
	ctx := context.Background()

	runBuilds := func(t *testing.T, firstExitCode, secondExitCode int64) (int64, []model_evaluation.Flake[object.LocalReference, model_core.ReferenceMetadata], []string) {
		h := newRestartTestHarness()
		results := map[int64]object.LocalReference{}
		for _, exitCode := range []int64{0, 1} {
			var payload [8]byte
			binary.LittleEndian.PutUint64(payload[:], uint64(exitCode))
			contents := util.Must(object.SHA256V1ReferenceFormat.NewContents(nil, payload[:]))
			h.storage.objects[contents.GetLocalReference()] = contents
			results[exitCode] = contents.GetLocalReference()
		}

		exitCode, flakes, err := h.runActionBuild(ctx, results, firstExitCode)
		require.NoError(t, err)
		require.Equal(t, firstExitCode, exitCode)
		require.Empty(t, flakes)
		firstTags := h.storage.hideTags()

		// Record which kinds of entries of the second build
		// collided with the ones of the first build, including
		// replacements.
		var lock sync.Mutex
		var collisions []string
		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			if existing, ok := firstTags[keyHash]; ok {
				h.storage.restoreTag(keyHash, existing)
				if existing != reference {
					lock.Lock()
					collisions = append(collisions, getLookupResultCase(t, h, reference))
					lock.Unlock()
				}
			}
			answer()
		}
		exitCode, flakes, err = h.runActionBuild(ctx, results, secondExitCode)
		require.NoError(t, err)

		// A third build obtains the value from the cache.
		h.storage.interceptResultTag = nil
		thirdExitCode, _, err := h.runActionBuild(ctx, results, firstExitCode)
		require.NoError(t, err)
		require.Equal(t, exitCode, thirdExitCode)
		return exitCode, flakes, collisions
	}

	t.Run("StoredFailureNewSuccess", func(t *testing.T) {
		// The success replaces the failure.
		exitCode, flakes, collisions := runBuilds(t, 1, 0)
		require.Equal(t, int64(0), exitCode)
		require.Len(t, flakes, 1)
		require.True(t, flakes[0].FailureThenSuccess)
		require.Contains(t, collisions, model_evaluation_cache_pb.LookupResult_HitGraphlet_case.String())
	})

	t.Run("StoredSuccessNewFailure", func(t *testing.T) {
		// The build adopts the success.
		exitCode, flakes, collisions := runBuilds(t, 0, 1)
		require.Equal(t, int64(0), exitCode)
		require.Len(t, flakes, 1)
		require.False(t, flakes[0].FailureThenSuccess)
		require.Contains(t, collisions, model_evaluation_cache_pb.LookupResult_HitGraphlet_case.String())
	})
}
