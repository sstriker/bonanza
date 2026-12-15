package evaluation_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_tag "bonanza.build/pkg/model/tag"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// keepGoingTestGetter is provided to the functions of
// keepGoingTestComputer to obtain the values of other keys.
type keepGoingTestGetter struct {
	e       model_evaluation.Environment[object.LocalReference, model_core.ReferenceMetadata]
	missing bool
}

func keepGoingTestDependencyKey(n uint32) model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], model_core.ReferenceMetadata] {
	return model_core.NewSimplePatchedMessage[model_core.ReferenceMetadata](newTestKey(&wrapperspb.UInt32Value{Value: n}))
}

// get obtains the value of a key. Failures are not tolerated.
func (g *keepGoingTestGetter) get(n uint32) uint32 {
	value := g.e.GetValue(keepGoingTestDependencyKey(n), uint32ValueUnmarshaler)
	if !value.IsSet() {
		g.missing = true
		return 0
	}
	return value.Message.(wellknown.UInt32ValueView).GetValue()
}

// getTolerantly obtains the value of a key, or its failure if it may be
// tolerated.
func (g *keepGoingTestGetter) getTolerantly(n uint32) (uint32, error) {
	value, err := g.e.GetValueTolerantly(keepGoingTestDependencyKey(n), uint32ValueUnmarshaler)
	if err != nil {
		return 0, err
	}
	if !value.IsSet() {
		g.missing = true
		return 0, nil
	}
	return value.Message.(wellknown.UInt32ValueView).GetValue(), nil
}

type keepGoingTestFunction func(g *keepGoingTestGetter) (uint32, error)

// keepGoingTestComputer is similar to cacheTestComputer, except that
// its functions may fail and may tolerate failures.
type keepGoingTestComputer struct {
	functions map[uint32]keepGoingTestFunction
	root      uint32

	lock        sync.Mutex
	evaluations map[uint32]int
	rootValue   uint32
}

func (c *keepGoingTestComputer) ComputeValue(ctx context.Context, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference], e model_evaluation.Environment[object.LocalReference, model_core.ReferenceMetadata]) (model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata], error) {
	g := keepGoingTestGetter{e: e}
	var v uint32
	var err error
	if _, ok := decodeTestKey(key).(*wrapperspb.StringValue); ok {
		v = g.get(c.root)
		c.lock.Lock()
		c.rootValue = v
		c.lock.Unlock()
	} else {
		n := decodeTestKey(key).(*wrapperspb.UInt32Value).Value
		c.lock.Lock()
		c.evaluations[n]++
		c.lock.Unlock()
		v, err = c.functions[n](&g)
	}
	if err != nil {
		return model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata]{}, err
	}
	if g.missing {
		return model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata]{}, model_evaluation.ErrMissingDependency
	}
	return protoValue(&wrapperspb.UInt32Value{Value: v}), nil
}

func (*keepGoingTestComputer) ComputeObject(keyTypeName string, value model_core.TopLevelMessage[[]byte, object.LocalReference]) (any, error) {
	panic("values do not have objects")
}

func (*keepGoingTestComputer) IsLookup(keyTypeName string) bool {
	return false
}

// buildKeepGoing performs a single build against the storage of the
// harness. It returns the value of the root key, or the error with
// which it failed, and the number of times each key was evaluated.
func (h *cacheTestHarness) buildKeepGoing(
	ctx context.Context,
	t *testing.T,
	functions map[uint32]keepGoingTestFunction,
	overrides map[uint32]uint32,
	root uint32,
	keepGoing bool,
) (uint32, error, map[uint32]int) {
	computer := &keepGoingTestComputer{
		functions:   functions,
		root:        root,
		evaluations: map[uint32]int{},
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
		h.maximumHoistedDependenciesCount,
		h.resultTagMode,
		h.maximumRestartedKeysRatio,
		keepGoing,
	)
	for key, value := range overrides {
		require.NoError(t, recursiveComputer.OverrideKeyState(cacheTestKeyReference(key), cacheTestValue(value)))
	}

	h.builds++
	probeKeyState, err := recursiveComputer.GetOrCreateKeyState(
		util.Must(
			marshalTestTopLevelAny(
				model_core.NewSimpleTopLevelMessage[object.LocalReference, proto.Message](
					&wrapperspb.StringValue{Value: fmt.Sprintf("probe-%d", h.builds)},
				),
			),
		),
	)
	require.NoError(t, err)

	// Evaluate and upload concurrently, and wait for the probe to
	// be settled, as the executor does. A timeout causes the build
	// to fail, as opposed to hanging, if the probe never settles.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	errProbe := program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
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
	require.NotErrorIs(t, errProbe, context.DeadlineExceeded, "probe was never settled")

	return computer.rootValue, errProbe, computer.evaluations
}

func TestRecursiveComputerKeepGoing(t *testing.T) {
	ctx := context.Background()

	const keyA, keyB = 1, 2
	const keyBroken, keySibling, keyTolerant, keyRoot = 10, 20, 30, 100

	// keyBroken fails if A is zero. keyTolerant tolerates that.
	// keySibling never fails, and should therefore always be
	// written to the cache.
	functions := map[uint32]keepGoingTestFunction{
		keyBroken: func(g *keepGoingTestGetter) (uint32, error) {
			a := g.get(keyA)
			if !g.missing && a == 0 {
				return 0, errors.New("key 10 is broken")
			}
			return 10 * a, nil
		},
		keySibling: func(g *keepGoingTestGetter) (uint32, error) {
			return g.get(keyA) + g.get(keyB), nil
		},
		keyTolerant: func(g *keepGoingTestGetter) (uint32, error) {
			broken, err := g.getTolerantly(keyBroken)
			if err != nil {
				require.ErrorContains(t, err, "key 10 is broken")
				broken = 1000
			}
			return broken + g.get(keySibling), nil
		},
		keyRoot: func(g *keepGoingTestGetter) (uint32, error) {
			return g.get(keyTolerant) + g.get(keySibling), nil
		},
	}
	failing := map[uint32]uint32{keyA: 0, keyB: 2}
	succeeding := map[uint32]uint32{keyA: 1, keyB: 2}

	t.Run("FailureWithoutKeepGoing", func(t *testing.T) {
		// Without keep_going, the failure is propagated as
		// before.
		h := newCacheTestHarness(t)
		_, err, _ := h.buildKeepGoing(ctx, t, functions, failing, keyRoot, false)
		require.ErrorContains(t, err, "key 10 is broken")
		var nestedErr model_evaluation.NestedError[object.LocalReference, model_core.ReferenceMetadata]
		require.ErrorAs(t, err, &nestedErr)
	})

	t.Run("TaintedKeysAreNotStored", func(t *testing.T) {
		h := newCacheTestHarness(t)

		// With keep_going the failure is tolerated, and the
		// root key yields a partial value.
		value, err, evaluations := h.buildKeepGoing(ctx, t, functions, failing, keyRoot, true)
		require.NoError(t, err)
		require.Equal(t, uint32(1004), value)
		require.NotZero(t, evaluations[keySibling])
		require.NotZero(t, evaluations[keyTolerant])
		require.NotZero(t, evaluations[keyRoot])

		// Repeating the build only reuses the sibling. The
		// tainted keys are evaluated again.
		value, err, evaluations = h.buildKeepGoing(ctx, t, functions, failing, keyRoot, true)
		require.NoError(t, err)
		require.Equal(t, uint32(1004), value)
		require.Zero(t, evaluations[keySibling])
		require.NotZero(t, evaluations[keyBroken])
		require.NotZero(t, evaluations[keyTolerant])
		require.NotZero(t, evaluations[keyRoot])

		// Without keep_going the build fails as before, while
		// still reusing the sibling.
		_, err, evaluations = h.buildKeepGoing(ctx, t, functions, failing, keyRoot, false)
		require.ErrorContains(t, err, "key 10 is broken")
		require.Zero(t, evaluations[keySibling])
	})

	t.Run("Staleness", func(t *testing.T) {
		// Fixing the failure causes the complete results to be
		// computed and stored. Breaking it again yields the
		// partial result, without using any entries of the
		// complete run for tainted keys.
		h := newCacheTestHarness(t)
		_, err, evaluations := h.buildKeepGoing(ctx, t, functions, failing, keyRoot, true)
		require.NoError(t, err)

		_, err, evaluations = h.buildKeepGoing(ctx, t, functions, succeeding, keyRoot, true)
		require.NoError(t, err)
		require.NotZero(t, evaluations[keyTolerant])
		require.NotZero(t, evaluations[keyRoot])

		value, err, evaluations := h.buildKeepGoing(ctx, t, functions, succeeding, keyRoot, false)
		require.NoError(t, err)
		require.Equal(t, uint32(16), value)
		require.Zero(t, evaluations[keyBroken])
		require.Zero(t, evaluations[keyTolerant])
		require.Zero(t, evaluations[keyRoot])

		value, err, evaluations = h.buildKeepGoing(ctx, t, functions, failing, keyRoot, true)
		require.NoError(t, err)
		require.Equal(t, uint32(1004), value)
		require.Zero(t, evaluations[keySibling])
		require.NotZero(t, evaluations[keyBroken])
		require.NotZero(t, evaluations[keyTolerant])
		require.NotZero(t, evaluations[keyRoot])
	})

	t.Run("NoFailuresIdenticalStorage", func(t *testing.T) {
		for _, resultTagMode := range []model_tag.ResultTagMode{model_tag.ResultTagModeMutable, model_tag.ResultTagModeResult} {
			// Without any failures, builds with and without
			// keep_going write the same objects and tags, and
			// evaluate the same keys.
			hWithout := newCacheTestHarness(t)
			hWithout.resultTagMode = resultTagMode
			_, err, evaluationsWithout := hWithout.buildKeepGoing(ctx, t, functions, succeeding, keyRoot, false)
			require.NoError(t, err)
			hWith := newCacheTestHarness(t)
			hWith.resultTagMode = resultTagMode
			_, err, evaluationsWith := hWith.buildKeepGoing(ctx, t, functions, succeeding, keyRoot, true)
			require.NoError(t, err)
			require.Equal(t, evaluationsWithout, evaluationsWith)
			require.True(t, maps.Equal(hWithout.storage.tags, hWith.storage.tags))
			require.Equal(t, len(hWithout.storage.objects), len(hWith.storage.objects))
			for reference := range hWithout.storage.objects {
				require.Contains(t, hWith.storage.objects, reference)
			}

			// Entries are shared between both modes.
			_, err, evaluations := hWithout.buildKeepGoing(ctx, t, functions, succeeding, keyRoot, true)
			require.NoError(t, err)
			require.Zero(t, evaluations[keyRoot])
			_, err, evaluations = hWith.buildKeepGoing(ctx, t, functions, succeeding, keyRoot, false)
			require.NoError(t, err)
			require.Zero(t, evaluations[keyRoot])
		}
	})

	t.Run("InfrastructureFailuresAreNotTolerated", func(t *testing.T) {
		for _, code := range []codes.Code{
			codes.Canceled,
			codes.DeadlineExceeded,
			codes.Unavailable,
			codes.ResourceExhausted,
			codes.Aborted,
			codes.Internal,
			codes.DataLoss,
			codes.Unauthenticated,
			codes.PermissionDenied,
		} {
			require.False(t, model_evaluation.IsToleratedCode(code), code.String())
			h := newCacheTestHarness(t)
			_, err, _ := h.buildKeepGoing(ctx, t, map[uint32]keepGoingTestFunction{
				keyBroken: func(g *keepGoingTestGetter) (uint32, error) {
					return 0, status.Error(code, "Storage is unavailable")
				},
				keyRoot: func(g *keepGoingTestGetter) (uint32, error) {
					v, err := g.getTolerantly(keyBroken)
					require.NoError(t, err)
					return v, nil
				},
			}, nil, keyRoot, true)
			require.ErrorContains(t, err, "Storage is unavailable")
		}

		// Plain errors and errors with other codes are
		// tolerated.
		for _, err := range []error{
			errors.New("Plain error"),
			status.Error(codes.InvalidArgument, "Invalid argument"),
			status.Error(codes.NotFound, "Not found"),
			status.Error(codes.FailedPrecondition, "Failed precondition"),
		} {
			require.True(t, model_evaluation.IsToleratedCode(status.Code(err)) || status.Code(err) == codes.Unknown)
			h := newCacheTestHarness(t)
			_, errBuild, _ := h.buildKeepGoing(ctx, t, map[uint32]keepGoingTestFunction{
				keyBroken: func(g *keepGoingTestGetter) (uint32, error) {
					return 0, err
				},
				keyRoot: func(g *keepGoingTestGetter) (uint32, error) {
					_, errDependency := g.getTolerantly(keyBroken)
					if !g.missing {
						require.Equal(t, err.Error(), errDependency.Error())
					}
					return 7, nil
				},
			}, nil, keyRoot, true)
			require.NoError(t, errBuild)
		}
	})

	t.Run("RestartsAreNotFailures", func(t *testing.T) {
		// A key that restarts once is not reported as failed
		// through a tolerant request, and nothing is tainted.
		h := newCacheTestHarness(t)
		restartingFunctions := map[uint32]keepGoingTestFunction{
			keyBroken: func(g *keepGoingTestGetter) (uint32, error) {
				return g.get(keyA) + g.get(keyB), nil
			},
			keyRoot: func(g *keepGoingTestGetter) (uint32, error) {
				v, err := g.getTolerantly(keyBroken)
				require.NoError(t, err)
				return v, nil
			},
		}
		_, err, evaluations := h.buildKeepGoing(ctx, t, restartingFunctions, succeeding, keyRoot, true)
		require.NoError(t, err)
		require.NotZero(t, evaluations[keyRoot])
		_, err, evaluations = h.buildKeepGoing(ctx, t, restartingFunctions, succeeding, keyRoot, true)
		require.NoError(t, err)
		require.Zero(t, evaluations[keyRoot])
	})

	t.Run("OwnErrors", func(t *testing.T) {
		// Errors that a function reports about its input are
		// tolerated with keep_going, and don't taint the key.
		ownErrorFunctions := map[uint32]keepGoingTestFunction{
			keyTolerant: func(g *keepGoingTestGetter) (uint32, error) {
				a := g.get(keyA)
				if !g.missing && a == 0 {
					if err := g.e.TolerateError(errors.New("A is zero")); err != nil {
						return 0, err
					}
					return 1000, nil
				}
				return a, nil
			},
			keyRoot: func(g *keepGoingTestGetter) (uint32, error) {
				return g.get(keyTolerant), nil
			},
		}

		h := newCacheTestHarness(t)
		_, err, _ := h.buildKeepGoing(ctx, t, ownErrorFunctions, failing, keyRoot, false)
		require.ErrorContains(t, err, "A is zero")

		_, err, evaluations := h.buildKeepGoing(ctx, t, ownErrorFunctions, failing, keyRoot, true)
		require.NoError(t, err)
		require.NotZero(t, evaluations[keyRoot])

		// The value was stored, and is found in both modes.
		for _, keepGoing := range []bool{true, false} {
			_, err, evaluations = h.buildKeepGoing(ctx, t, ownErrorFunctions, failing, keyRoot, keepGoing)
			require.NoError(t, err)
			require.Zero(t, evaluations[keyTolerant])
			require.Zero(t, evaluations[keyRoot])
		}

		// Infrastructure errors are not tolerated.
		h = newCacheTestHarness(t)
		_, err, _ = h.buildKeepGoing(ctx, t, map[uint32]keepGoingTestFunction{
			keyRoot: func(g *keepGoingTestGetter) (uint32, error) {
				return 0, g.e.TolerateError(status.Error(codes.Unavailable, "Storage is unavailable"))
			},
		}, nil, keyRoot, true)
		require.ErrorContains(t, err, "Storage is unavailable")
	})

	t.Run("MissingDependencyCannotBeTolerated", func(t *testing.T) {
		h := newCacheTestHarness(t)
		_, err, _ := h.buildKeepGoing(ctx, t, map[uint32]keepGoingTestFunction{
			keyRoot: func(g *keepGoingTestGetter) (uint32, error) {
				require.Panics(t, func() { g.e.TolerateError(model_evaluation.ErrMissingDependency) })
				require.Panics(t, func() {
					g.e.TolerateError(fmt.Errorf("wrapped: %w", model_evaluation.ErrMissingDependency))
				})
				return 1, nil
			},
		}, nil, keyRoot, true)
		require.NoError(t, err)
	})
	t.Run("ResultTags", func(t *testing.T) {
		// If results are written to the cache such that the
		// value written first is kept, keys are only settled
		// once the cache confirmed their values. Tainted keys
		// are never written, but must still be settled, so that
		// requests for them complete.
		h := newCacheTestHarness(t)
		h.resultTagMode = model_tag.ResultTagModeResult
		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			time.AfterFunc(10*time.Millisecond, answer)
		}
		for range 2 {
			value, err, evaluations := h.buildKeepGoing(ctx, t, functions, failing, keyRoot, true)
			require.NoError(t, err)
			require.Equal(t, uint32(1004), value)
			require.NotZero(t, evaluations[keyRoot])
		}

		// Results of keys without failures were stored.
		_, err, evaluations := h.buildKeepGoing(ctx, t, functions, failing, keyRoot, true)
		require.NoError(t, err)
		require.Zero(t, evaluations[keySibling])
	})

	t.Run("AbortsAreNotTolerated", func(t *testing.T) {
		// Evaluation is aborted if storage does not report which
		// value it kept for a result. This is a failure of the
		// evaluation as a whole, which is never tolerated, even
		// though its status code is not one of the codes that
		// are never tolerated.
		h := newCacheTestHarness(t)
		h.resultTagMode = model_tag.ResultTagModeResult
		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			done(model_tag.ResultTagOutcome[object.LocalReference]{Complete: true})
		}
		_, err, _ := h.buildKeepGoing(ctx, t, functions, failing, keyRoot, true)
		var abortedErr model_evaluation.AbortedError
		require.ErrorAs(t, err, &abortedErr)
		require.Equal(t, codes.FailedPrecondition, status.Code(abortedErr.Err))
	})
}
