package evaluation_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_tag "bonanza.build/pkg/model/tag"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// newRestartTestHarness creates a test harness whose cache entries are
// not encrypted, so that tests can inspect which values are reachable
// from tags in storage. Graphlets and values are written as results,
// meaning that the first value that is written is kept.
func newRestartTestHarness() *cacheTestHarness {
	h := newCacheTestHarnessWithEncoders(
		model_encoding.NewChainedDeterministicBinaryEncoder(nil),
		model_encoding.NewChainedKeyedBinaryEncoder(nil),
	)
	h.resultTagMode = model_tag.ResultTagModeResult
	model_evaluation.SetCheckInvariantsForTesting(true)
	return h
}

// buildOutcome contains the results of a build performed by runBuild().
type buildOutcome struct {
	rootValue          uint32
	evaluations        map[uint32]int
	restartedKeysCount uint64
	err                error
	cacheConflicts     []model_evaluation.CacheConflict[object.LocalReference, model_core.ReferenceMetadata]
	flakes             []model_evaluation.Flake[object.LocalReference, model_core.ReferenceMetadata]
	// If collectTopLevelKeys is set, key references of the
	// evaluations that are returned at the top level for the root
	// key: the root key and the keys that it hoists, as opposed to
	// nesting them into its graphlet.
	topLevelKeys map[object.LocalReference]struct{}
}

// probeCounter is used to give the probe key of every build a unique
// value, so that builds may run concurrently.
var probeCounter atomic.Uint64

// runBuild is similar to build(), except that keys are uploaded while
// evaluation is in progress, and that it only returns once the probe
// key is settled. This is how builds are performed by the executor.
// Multiple builds may be performed against the same harness
// concurrently.
func (h *cacheTestHarness) runBuild(
	ctx context.Context,
	functions map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool),
	overrides map[uint32]uint32,
	root uint32,
) buildOutcome {
	computer := &cacheTestComputer{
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
	)
	if h.valueClassifier != nil {
		recursiveComputer.SetValueClassifier(h.valueClassifier)
	}
	for key, value := range overrides {
		if err := recursiveComputer.OverrideKeyState(cacheTestKeyReference(key), cacheTestValue(value)); err != nil {
			return buildOutcome{err: err}
		}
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
		return buildOutcome{err: err}
	}
	if h.buildStarted != nil {
		h.buildStarted(recursiveComputer, probeKeyState)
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

	outcome := buildOutcome{
		err:            errBuild,
		cacheConflicts: recursiveComputer.GetCacheConflicts(),
		flakes:         recursiveComputer.GetFlakes(),
		topLevelKeys:   map[object.LocalReference]struct{}{},
	}
	progress, err := recursiveComputer.GetProgress(context.Background())
	if err != nil {
		outcome.err = errors.Join(outcome.err, err)
	} else {
		outcome.restartedKeysCount = protorecord.ToView(model_core.BuildPatched(progress).Message).GetRestartedKeysCount()
	}
	if errBuild == nil && h.collectTopLevelKeys {
		if ksRoot, err := recursiveComputer.GetOrCreateKeyState(cacheTestKey(root)); err == nil {
			if evaluations, err := recursiveComputer.GetEvaluations(context.Background(), []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{ksRoot}); err == nil {
				for _, node := range evaluations.Message {
					if keyReference, err := object.SHA256V1ReferenceFormat.NewLocalReference(node.Summary); err == nil {
						outcome.topLevelKeys[keyReference] = struct{}{}
					}
				}
				evaluations.Discard()
			}
		}
	}

	computer.lock.Lock()
	defer computer.lock.Unlock()
	outcome.rootValue = computer.rootValue
	outcome.evaluations = computer.evaluations
	return outcome
}

// buildConcurrently performs a build using runBuild(), and records the
// cache conflicts and flakes of the build in the harness.
func (h *cacheTestHarness) buildConcurrently(
	ctx context.Context,
	functions map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool),
	overrides map[uint32]uint32,
	root uint32,
) (uint32, map[uint32]int, uint64, error) {
	outcome := h.runBuild(ctx, functions, overrides, root)
	h.lastCacheConflicts = outcome.cacheConflicts
	h.lastFlakes = outcome.flakes
	return outcome.rootValue, outcome.evaluations, outcome.restartedKeysCount, outcome.err
}

// marshaledCacheTestValue returns the marshaled form of a value, as it
// is embedded in cache entries.
func marshaledCacheTestValue(v uint32) []byte {
	return marshalTestMessage(&wrapperspb.UInt32Value{Value: v})
}

// newHiddenTagsSet converts a set of hidden tags to a set of hashes.
func newHiddenTagsSet(tags map[[sha256.Size]byte]object.LocalReference) map[[sha256.Size]byte]struct{} {
	hashes := map[[sha256.Size]byte]struct{}{}
	for keyHash := range tags {
		hashes[keyHash] = struct{}{}
	}
	return hashes
}

// countNewWrites returns the number of tags written since a given point
// whose hashes are not part of a set. As the hashes of cache entries
// depend on the values of the keys that were consumed, these are
// cache entries derived from values other than the ones stored by the
// first build.
func countNewWrites(writes [][sha256.Size]byte, since int, known map[[sha256.Size]byte]struct{}) int {
	count := 0
	for _, keyHash := range writes[since:] {
		if _, ok := known[keyHash]; !ok {
			count++
		}
	}
	return count
}

func TestRecursiveComputerRestart(t *testing.T) {
	ctx := context.Background()

	// Keys of the graph used by the tests. O is overridden, S is
	// a source that yields a different value every time it is
	// computed, A, B and R form a chain on top of S, and U does
	// not depend on S. R is requested.
	const keyO, keyS, keyA, keyB, keyR, keyU = 1, 2, 3, 4, 5, 6

	// newFunctions returns the functions of the keys. S yields a
	// different value for every build, which is determined by
	// sourceValues.
	newFunctions := func(sourceValue func() uint32, sourceDependsOnO bool, beforeB func()) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyS: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				if sourceDependsOnO {
					if _, ok := get(keyO); !ok {
						return 0, false
					}
				}
				return sourceValue(), true
			},
			keyA: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				s, okS := get(keyS)
				o, okO := get(keyO)
				return s + o + 0x10000, okS && okO
			},
			keyB: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				a, ok := get(keyA)
				if ok && beforeB != nil {
					beforeB()
				}
				return a + 0x20000, ok
			},
			keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				b, okB := get(keyB)
				u, okU := get(keyU)
				return b + u, okB && okU
			},
			keyU: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				o, ok := get(keyO)
				return o + 0x7000, ok
			},
		}
	}
	overrides := map[uint32]uint32{keyO: 1}
	const firstSourceValue, secondSourceValue = 0x51000001, 0x52000001

	// runFirstBuild performs a build that stores the first source
	// value in the cache, and hides all of the resulting cache
	// entries, so that the next build misses. The number of times
	// each function was called is returned. This includes attempts
	// that were restarted due to missing dependencies.
	runFirstBuild := func(t *testing.T, h *cacheTestHarness, sourceDependsOnO bool) (uint32, map[uint32]int, map[[sha256.Size]byte]object.LocalReference) {
		rootValue, evaluations, restartedKeysCount, err := h.buildConcurrently(ctx, newFunctions(func() uint32 { return firstSourceValue }, sourceDependsOnO, nil), overrides, keyR)
		require.NoError(t, err)
		require.Zero(t, restartedKeysCount)
		require.True(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(firstSourceValue)))
		return rootValue, evaluations, h.storage.hideTags()
	}

	t.Run("LateLoss", func(t *testing.T) {
		// The second build computes S as well, as it doesn't
		// see the entries of the first build. By the time it
		// writes S, the first build has stored all of its
		// entries. The second build must hold A, B and R until
		// the cache answers, and adopt the values of the first
		// build afterwards.
		h := newRestartTestHarness()
		firstRootValue, firstEvaluations, firstTags := runFirstBuild(t, h, true)
		known := newHiddenTagsSet(firstTags)
		writesBefore := len(h.storage.getWrites())

		bEvaluated := make(chan struct{})
		var bEvaluatedOnce sync.Once
		answers := make(chan func(), 10)
		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			if firstTags[keyHash] == reference {
				// Identical to what the first build
				// stored (e.g., U).
				answer()
				return
			}
			if _, ok := firstTags[keyHash]; ok {
				// S. Delay answering until B has been
				// evaluated.
				answers <- func() {
					h.storage.restoreTags(firstTags)
					answer()
				}
				return
			}
			answer()
		}

		var rootValue uint32
		var evaluations map[uint32]int
		var restartedKeysCount uint64
		var errBuild error
		buildDone := make(chan struct{})
		go func() {
			rootValue, evaluations, restartedKeysCount, errBuild = h.buildConcurrently(
				ctx,
				newFunctions(func() uint32 { return secondSourceValue }, true, func() {
					bEvaluatedOnce.Do(func() { close(bEvaluated) })
				}),
				overrides,
				keyR,
			)
			close(buildDone)
		}()

		<-bEvaluated
		answerS := <-answers
		// Give the build the opportunity to upload anything it
		// shouldn't.
		time.Sleep(100 * time.Millisecond)
		select {
		case <-buildDone:
			t.Fatal("Build completed before the write of S was answered")
		default:
		}
		require.Zero(t, countNewWrites(h.storage.getWrites(), writesBefore, known), "Keys that consumed S were uploaded before S was settled")

		answerS()
		<-buildDone
		require.NoError(t, errBuild)

		// The second build must yield the same result as the
		// first one. All keys were evaluated as often as in the
		// first build, and obtained from the cache after S was
		// invalidated. S, A, B, R and the probe were
		// invalidated, but U was not.
		require.Equal(t, firstRootValue, rootValue)
		require.Equal(t, firstEvaluations, evaluations)
		require.Equal(t, uint64(5), restartedKeysCount)

		// S is reported as a conflict. As it consumed the value
		// of O, it is reported as having variable dependencies.
		require.Len(t, h.lastCacheConflicts, 1)
		require.True(t, h.lastCacheConflicts[0].HasVariableDependencies)

		// None of the cache entries may refer to the value of S
		// computed by the second build. Entries written after S
		// was settled (e.g., the ones of the probe key, which
		// is different for every build) are derived from the
		// value stored by the first build.
		require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(secondSourceValue)))
	})

	t.Run("LossDuringEvaluation", func(t *testing.T) {
		// The answer for S arrives while B is being evaluated.
		// The outcome of B must be discarded, and B must be
		// evaluated again.
		h := newRestartTestHarness()
		firstRootValue, firstEvaluations, firstTags := runFirstBuild(t, h, true)

		answers := make(chan func(), 10)
		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			if existing, ok := firstTags[keyHash]; ok && existing != reference {
				answers <- func() {
					h.storage.restoreTags(firstTags)
					answer()
				}
				return
			}
			answer()
		}

		var bEvaluations int
		rootValue, evaluations, _, err := h.buildConcurrently(
			ctx,
			newFunctions(func() uint32 { return secondSourceValue }, true, func() {
				// Deliver the answer for S on the
				// first evaluation of B, and wait for
				// it to be processed.
				bEvaluations++
				if bEvaluations == 1 {
					answerS := <-answers
					answerS()
					time.Sleep(100 * time.Millisecond)
				}
			}),
			overrides,
			keyR,
		)
		require.NoError(t, err)
		require.Equal(t, firstRootValue, rootValue)
		require.Equal(t, firstEvaluations[keyB]+1, evaluations[keyB])
		require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(secondSourceValue)))
	})

	t.Run("ConstantKeyLoses", func(t *testing.T) {
		// S has no variable dependencies. A doesn't record it
		// as a variable dependency, but must still be held on
		// it and invalidated.
		h := newRestartTestHarness()
		firstRootValue, _, firstTags := runFirstBuild(t, h, false)
		known := newHiddenTagsSet(firstTags)
		writesBefore := len(h.storage.getWrites())

		answers := make(chan func(), 10)
		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			if existing, ok := firstTags[keyHash]; ok && existing != reference {
				answers <- func() {
					h.storage.restoreTags(firstTags)
					answer()
				}
				return
			}
			answer()
		}
		bEvaluated := make(chan struct{})
		var bEvaluatedOnce sync.Once
		var rootValue uint32
		var restartedKeysCount uint64
		var errBuild error
		buildDone := make(chan struct{})
		go func() {
			rootValue, _, restartedKeysCount, errBuild = h.buildConcurrently(
				ctx,
				newFunctions(func() uint32 { return secondSourceValue }, false, func() {
					bEvaluatedOnce.Do(func() { close(bEvaluated) })
				}),
				overrides,
				keyR,
			)
			close(buildDone)
		}()
		<-bEvaluated
		answerS := <-answers
		time.Sleep(100 * time.Millisecond)
		require.Zero(t, countNewWrites(h.storage.getWrites(), writesBefore, known))
		answerS()
		<-buildDone
		require.NoError(t, errBuild)
		require.Equal(t, firstRootValue, rootValue)
		require.Equal(t, uint64(5), restartedKeysCount)
		require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(secondSourceValue)))
	})

	t.Run("LostTwice", func(t *testing.T) {
		// If S loses a second time, the build must fail with
		// ABORTED, without storing anything on top of S.
		h := newRestartTestHarness()
		_, _, firstTags := runFirstBuild(t, h, true)
		known := newHiddenTagsSet(firstTags)
		writesBefore := len(h.storage.getWrites())

		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			if existing, ok := firstTags[keyHash]; ok && existing != reference {
				// Report a different value, without
				// making it resolvable. This causes S
				// to be computed again.
				h.storage.lock.Lock()
				h.storage.objects[existing.GetLocalReference()] = h.storage.objects[existing.GetLocalReference()]
				h.storage.lock.Unlock()
				done(model_tag.ResultTagOutcome[object.LocalReference]{
					Kept:     existing,
					Complete: true,
					Reported: true,
				})
				return
			}
			answer()
		}

		sourceValue := uint32(secondSourceValue)
		var sourceLock sync.Mutex
		metricsBefore := model_evaluation.GetMetricsForTesting()
		_, _, _, err := h.buildConcurrently(
			ctx,
			newFunctions(func() uint32 {
				sourceLock.Lock()
				defer sourceLock.Unlock()
				sourceValue++
				return sourceValue
			}, true, nil),
			overrides,
			keyR,
		)
		require.Equal(t, codes.Aborted, status.Code(unwrapNestedErrors(err)))
		require.Zero(t, countNewWrites(h.storage.getWrites(), writesBefore, known))
		metricsDelta := getMetricsDelta(metricsBefore)
		require.Equal(t, 1.0, metricsDelta["adoptions_evaluation_cache"])
		require.Equal(t, 1.0, metricsDelta["restart_aborts_adopted_twice"])
		require.Len(t, h.lastCacheConflicts, 2)
	})

	t.Run("TooManyRestartedKeys", func(t *testing.T) {
		// If the number of invalidated keys exceeds the limit,
		// the build must fail with ABORTED.
		h := newRestartTestHarness()
		_, _, firstTags := runFirstBuild(t, h, true)
		h.maximumRestartedKeysRatio = 0.1
		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			if existing, ok := firstTags[keyHash]; ok && existing != reference {
				h.storage.restoreTags(firstTags)
			}
			answer()
		}
		metricsBefore := model_evaluation.GetMetricsForTesting()
		_, _, _, err := h.buildConcurrently(ctx, newFunctions(func() uint32 { return secondSourceValue }, true, nil), overrides, keyR)
		require.Equal(t, codes.Aborted, status.Code(unwrapNestedErrors(err)))
		require.Equal(t, 1.0, getMetricsDelta(metricsBefore)["restart_aborts_restart_limit"])
	})

	t.Run("CompletionWaitsForAnswers", func(t *testing.T) {
		// If the answer for a key below R is delayed, the build
		// must not complete until it is delivered.
		h := newRestartTestHarness()
		answers := make(chan func(), 100)
		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			answers <- answer
		}
		buildDone := make(chan struct{})
		var rootValue uint32
		var errBuild error
		go func() {
			rootValue, _, _, errBuild = h.buildConcurrently(ctx, newFunctions(func() uint32 { return firstSourceValue }, true, nil), overrides, keyR)
			close(buildDone)
		}()

		// Hold back the first answer, but deliver all others.
		heldAnswer := <-answers
		for {
			select {
			case answer := <-answers:
				answer()
				continue
			case <-buildDone:
				t.Fatal("Build completed before all answers were delivered")
			case <-time.After(200 * time.Millisecond):
			}
			break
		}
		heldAnswer()
		for {
			select {
			case answer := <-answers:
				answer()
				continue
			case <-buildDone:
			}
			break
		}
		require.NoError(t, errBuild)
		require.Equal(t, uint32(firstSourceValue+1+0x10000+0x20000+1+0x7000), rootValue)
	})

	t.Run("AcknowledgedThenDisplaced", func(t *testing.T) {
		// A build whose value was acknowledged completes using
		// its own value, even if another value displaces it
		// afterwards (e.g., because it has an older timestamp).
		// Subsequent builds use the value that displaced it.
		// This test documents that gap.
		h := newRestartTestHarness()
		firstRootValue, _, firstTags := runFirstBuild(t, h, true)
		h.storage.restoreTags(firstTags)

		// Simulate the displacement by letting another build
		// store its value, after hiding the entries above S.
		h.storage.hideTags()
		_, _, _, err := h.buildConcurrently(ctx, newFunctions(func() uint32 { return secondSourceValue }, true, nil), overrides, keyR)
		require.NoError(t, err)
		thirdRootValue, evaluations, _, err := h.buildConcurrently(ctx, newFunctions(func() uint32 { return 0x53000001 }, true, nil), overrides, keyR)
		require.NoError(t, err)
		require.NotEqual(t, firstRootValue, thirdRootValue)
		require.Equal(t, uint32(secondSourceValue+1+0x10000+0x20000+1+0x7000), thirdRootValue)
		require.Empty(t, evaluations)
	})
}

// unwrapNestedErrors removes any NestedErrors from an error, so that
// the underlying status code can be inspected.
func unwrapNestedErrors(err error) error {
	for {
		var nestedErr model_evaluation.NestedError[object.LocalReference, model_core.ReferenceMetadata]
		if !errors.As(err, &nestedErr) {
			return err
		}
		err = nestedErr.Err
	}
}

// TestRecursiveComputerRepeatedInvalidation checks that a key that is
// invalidated multiple times during a build counts as a single key
// that was evaluated again. R consumes the values of S1 and S2, which
// both lose to values stored by another build. The loss of S1 is only
// reported once R and the probe have been evaluated, and the loss of
// S2 once they have been evaluated again after the loss of S1. This
// causes R and the probe to be invalidated twice.
func TestRecursiveComputerRepeatedInvalidation(t *testing.T) {
	ctx := context.Background()
	const keyO, keyS1, keyS2, keyR = 1, 2, 3, 4
	const firstBuild, secondBuild = 0x51, 0x52
	rAdopted := make(chan struct{})
	var rAdoptedOnce sync.Once
	newFunctions := func(build uint32) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyS1: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				_, ok := get(keyO)
				return build<<8 | 1, ok
			},
			keyS2: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				_, ok := get(keyO)
				return build<<8 | 2, ok
			},
			keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				s1, ok1 := get(keyS1)
				s2, ok2 := get(keyS2)
				if ok1 && ok2 && build == secondBuild && s1 == firstBuild<<8|1 {
					// R is evaluated using the value of
					// S1 that the second build adopted.
					rAdoptedOnce.Do(func() { close(rAdopted) })
				}
				return s1 + s2, ok1 && ok2
			},
		}
	}
	overrides := map[uint32]uint32{keyO: 1}

	h := newRestartTestHarness()
	first := h.runBuild(ctx, newFunctions(firstBuild), overrides, keyR)
	require.NoError(t, first.err)
	firstTags := h.storage.hideTags()

	// Wait for the probe to be evaluated, which implies that R has
	// been evaluated as well, and that both have registered
	// themselves as consumers of the keys whose values they
	// consumed. Once the probe has been evaluated, wait for R to be
	// evaluated using the adopted value of S1, and for the probe to
	// be evaluated again.
	probeEvaluated := make(chan struct{})
	probeEvaluatedAgain := make(chan struct{})
	waitCtx, cancelWait := context.WithTimeout(ctx, 30*time.Second)
	defer cancelWait()
	h.buildStarted = func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata], probeKeyState *model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]) {
		go func() {
			if recursiveComputer.WaitForEvaluation(waitCtx, probeKeyState) != nil {
				return
			}
			close(probeEvaluated)
			select {
			case <-rAdopted:
			case <-waitCtx.Done():
				return
			}
			if recursiveComputer.WaitForEvaluation(waitCtx, probeKeyState) != nil {
				return
			}
			close(probeEvaluatedAgain)
		}()
	}

	// Both S1 and S2 lose to the first build. Answers are delayed
	// until the conditions above are met.
	var pendingAnswers sync.WaitGroup
	var timedOut atomic.Bool
	h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
		existing, ok := firstTags[keyHash]
		if !ok || existing == reference {
			answer()
			return
		}
		h.storage.restoreTag(keyHash, existing)
		var wait chan struct{}
		switch {
		case h.storage.objectReachesObjectContaining(reference, marshaledCacheTestValue(secondBuild<<8|1)):
			wait = probeEvaluated
		case h.storage.objectReachesObjectContaining(reference, marshaledCacheTestValue(secondBuild<<8|2)):
			wait = probeEvaluatedAgain
		default:
			answer()
			return
		}
		pendingAnswers.Add(1)
		go func() {
			defer pendingAnswers.Done()
			select {
			case <-wait:
			case <-waitCtx.Done():
				timedOut.Store(true)
			}
			answer()
		}()
	}
	second := h.runBuild(ctx, newFunctions(secondBuild), overrides, keyR)
	pendingAnswers.Wait()
	require.False(t, timedOut.Load(), "Keys were not evaluated in the expected order")
	require.NoError(t, second.err)
	require.Equal(t, first.rootValue, second.rootValue)
	// S1, S2, R and the probe were evaluated again. R and the probe
	// were invalidated twice, but only count once.
	require.Equal(t, uint64(4), second.restartedKeysCount)
}

func TestRecursiveComputerStress(t *testing.T) {
	// Perform builds of a graph of keys, in which some keys yield
	// different values for every build. A second build computes
	// these keys again, while storage answers writes in random
	// order, from many goroutines. Whenever the second build
	// writes a tag that the first build also wrote, the value of
	// the first build is stored first, causing the second build to
	// lose races for all keys whose values differ. The second build
	// must yield the same results as the first build, and none of
	// the cache entries may be derived from the values of the
	// second build. Invariants of publication order and settlement
	// are checked while doing so.
	ctx := context.Background()
	const keyO = 1
	const firstKey = 10
	const keysCount = 300
	const sourceInterval = 25
	for seed := uint64(1); seed <= 5; seed++ {
		for _, laterBuilds := range [][]uint32{{0x52}, {0x52, 0x53}} {
			t.Run(fmt.Sprintf("Seed%dBuilds%d", seed, len(laterBuilds)+1), func(t *testing.T) {
				r := rand.New(rand.NewPCG(seed, 0))
				dependencies := make([][]uint32, keysCount)
				for i := 1; i < keysCount; i++ {
					for range 1 + r.IntN(3) {
						dependencies[i] = append(dependencies[i], firstKey+uint32(r.IntN(i)))
					}
				}
				newFunctions := func(build uint32) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
					functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){}
					for i := range keysCount {
						key := firstKey + uint32(i)
						functions[key] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
							v, ok := get(keyO)
							for _, dependency := range dependencies[i] {
								w, okDependency := get(dependency)
								v += w
								ok = ok && okDependency
							}
							if i%sourceInterval == 0 {
								// Value that differs
								// between builds.
								v = build<<24 | key<<8 | v&0xff
							}
							return v + key, ok
						}
					}
					// Root key depending on all other keys.
					functions[firstKey+keysCount] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
						v, ok := uint32(0), true
						for i := range keysCount {
							w, okDependency := get(firstKey + uint32(i))
							v += w
							ok = ok && okDependency
						}
						return v, ok
					}
					return functions
				}
				root := uint32(firstKey + keysCount)
				overrides := map[uint32]uint32{keyO: 1}

				h := newRestartTestHarness()
				h.maximumRestartedKeysRatio = 100
				firstRootValue, _, _, err := h.buildConcurrently(ctx, newFunctions(0x51), overrides, root)
				require.NoError(t, err)
				firstTags := h.storage.hideTags()

				var randLock sync.Mutex
				// Writes are only applied when answered. Wait for
				// all of them to be answered before inspecting
				// storage, as the executor does by calling
				// FlushTags().
				var pendingAnswers sync.WaitGroup
				h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
					randLock.Lock()
					delay := time.Duration(r.IntN(2000)) * time.Microsecond
					randLock.Unlock()
					pendingAnswers.Add(1)
					go func() {
						defer pendingAnswers.Done()
						time.Sleep(delay)
						if existing, ok := firstTags[keyHash]; ok {
							// The first build stored
							// its value first.
							h.storage.restoreTag(keyHash, existing)
						}
						answer()
					}()
				}
				// Perform the later builds concurrently. Each of
				// them starts slightly after the previous one, so
				// that they may observe each other while adopting
				// the values of the first build.
				outcomes := make([]buildOutcome, len(laterBuilds))
				var builds sync.WaitGroup
				for i, build := range laterBuilds {
					builds.Add(1)
					go func() {
						defer builds.Done()
						time.Sleep(time.Duration(i) * time.Millisecond)
						outcomes[i] = h.runBuild(ctx, newFunctions(build), overrides, root)
					}()
				}
				builds.Wait()
				pendingAnswers.Wait()
				for i, build := range laterBuilds {
					require.NoError(t, outcomes[i].err)
					require.Equal(t, firstRootValue, outcomes[i].rootValue)
					require.NotZero(t, outcomes[i].restartedKeysCount)
					for j := 0; j < keysCount; j += sourceInterval {
						key := firstKey + uint32(j)
						// Values of sources computed by
						// later builds only differ in
						// their highest byte.
						for v := range uint32(256) {
							marker := marshaledCacheTestValue(build<<24 | key<<8 | v + key)
							require.False(t, h.storage.tagsReachObjectContaining(marker), "Value of key %d computed by build %#x is reachable", key, build)
						}
					}
				}
			})
		}
	}
}
