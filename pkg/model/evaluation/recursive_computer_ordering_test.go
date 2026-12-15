package evaluation_test

import (
	"context"
	"crypto/sha256"
	"sync"
	"testing"
	"time"

	model_core "bonanza.build/pkg/model/core"
	model_tag "bonanza.build/pkg/model/tag"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

// The tests in this file check the order in which the graphlets and
// values of keys are written when writing results, and that builds
// converge on the same values when the dependencies that keys hoist
// depend on their own values.
//
// Which dependencies a key hoists is controlled through the sizes of
// the values of the keys. Values without any outgoing references are
// ordered by their size, meaning that a dependency whose value is
// smaller than the one of the key is hoisted, while a dependency whose
// value is larger is nested if it can be settled.

// Values of different sizes, when marshaled.
const (
	orderingTinyValue   = 0
	orderingSmallValue  = 7
	orderingMediumValue = 1000
	orderingLargeValue  = 1 << 30
)

// constantFunction returns a function for a key that consumes the
// values of its dependencies, and returns a constant value.
func constantFunction(value uint32, dependencies ...uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
	return func(get func(uint32) (uint32, bool)) (uint32, bool) {
		allOK := true
		for _, dependency := range dependencies {
			_, ok := get(dependency)
			allOK = allOK && ok
		}
		return value, allOK
	}
}

// restoringIntercept returns a function for intercepting writes of
// result tags that restores tags written by an earlier build right
// before answering, as if that build wrote them concurrently.
func restoringIntercept(h *cacheTestHarness, tags map[[sha256.Size]byte]object.LocalReference) func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
	return func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
		if existing, ok := tags[keyHash]; ok {
			h.storage.restoreTag(keyHash, existing)
		}
		answer()
	}
}

// isLookupResultOf returns whether a LookupResult written to storage is
// of a given kind, and contains a given value.
func isLookupResultOf(t *testing.T, h *cacheTestHarness, reference object.LocalReference, kind string, value uint32) bool {
	return getLookupResultCase(t, h, reference) == kind &&
		h.storage.objectReachesObjectContaining(reference, marshaledCacheTestValue(value))
}

// getLookupResultCase returns which kind of LookupResult message is
// stored in an object. Cache entries written by the restart test
// harness are not encrypted, meaning they can be read without
// decoding parameters.
func getLookupResultCase(t *testing.T, h *cacheTestHarness, reference object.LocalReference) string {
	decodableReference, err := model_core.NewDecodable(reference, nil)
	require.NoError(t, err)
	lookupResult, err := h.lookupResultReader.ReadObject(context.Background(), decodableReference)
	require.NoError(t, err)
	return lookupResult.Message.WhichResult().String()
}

// newOrderingTestHarness creates a test harness that reports which
// evaluations are returned at the top level for the root key.
func newOrderingTestHarness() *cacheTestHarness {
	h := newRestartTestHarness()
	h.collectTopLevelKeys = true
	return h
}

// requireTopLevelKeys checks that the evaluations returned for the root
// key of a build at the top level are exactly the ones of the provided
// keys.
func requireTopLevelKeys(t *testing.T, outcome buildOutcome, keys ...uint32) {
	expected := map[object.LocalReference]struct{}{}
	for _, key := range keys {
		expected[cacheTestKeyReference(key)] = struct{}{}
	}
	require.Equal(t, expected, outcome.topLevelKeys)
}

func TestRecursiveComputerOrdering(t *testing.T) {
	ctx := context.Background()

	// O is overridden, and has a small value. A depends on O, and
	// has a tiny value, meaning that it comes before every other
	// key. X depends on O, and B depends on A. Both have a medium
	// value. K depends on X, or on A and B. Whether K hoists X or B
	// depends on the value of K: a small value causes them to be
	// nested, a large value causes them to be hoisted.
	const keyO, keyA, keyX, keyB, keyK, keyP = 1, 2, 3, 4, 5, 6
	overrides := map[uint32]uint32{keyO: orderingSmallValue}
	newFunctions := func(valueK uint32, dependenciesK ...uint32) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyA: constantFunction(orderingTinyValue, keyO),
			keyX: constantFunction(orderingMediumValue, keyO),
			keyB: constantFunction(orderingMediumValue, keyA),
			keyK: constantFunction(valueK, dependenciesK...),
			// P is a parent of K, which is only requested by
			// some of the tests.
			keyP: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				k, ok := get(keyK)
				return k + 1, ok
			},
		}
	}
	const valueNested, valueHoisted = orderingSmallValue + 1, orderingLargeValue

	t.Run("HoistedSetDependsOnValue", func(t *testing.T) {
		// Sanity check of the setup: K nests X if its value
		// is small, and hoists X if its value is large. The
		// evaluations at the top level include the ones that
		// are hoisted by hoisted dependencies (i.e., O).
		h := newOrderingTestHarness()
		requireTopLevelKeys(t, h.runBuild(ctx, newFunctions(valueNested, keyX), overrides, keyK), keyK, keyO)
		h = newOrderingTestHarness()
		requireTopLevelKeys(t, h.runBuild(ctx, newFunctions(valueHoisted, keyX), overrides, keyK), keyK, keyX, keyO)
	})

	t.Run("HoistedEqualsDirect", func(t *testing.T) {
		// Test 4 of the review: one build in which K hoists
		// all of its direct dependencies, and one in which it
		// does not, in both orders. Their graphlets are stored
		// under different tags. As the value entry is always
		// written, they still race for the same tag. Exactly
		// one value survives, and one adoption is counted.
		for _, values := range [][2]uint32{{valueNested, valueHoisted}, {valueHoisted, valueNested}} {
			h := newOrderingTestHarness()
			first := h.runBuild(ctx, newFunctions(values[0], keyX), overrides, keyK)
			require.NoError(t, first.err)
			h.storage.interceptResultTag = restoringIntercept(h, h.storage.hideTags())

			second := h.runBuild(ctx, newFunctions(values[1], keyX), overrides, keyK)
			require.NoError(t, second.err)
			require.Equal(t, values[0], second.rootValue)
			require.NotZero(t, second.restartedKeysCount)
			require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(values[1])))

			// A third build obtains the value of the first
			// build from the cache.
			h.storage.interceptResultTag = nil
			third := h.runBuild(ctx, newFunctions(values[1], keyX), overrides, keyK)
			require.NoError(t, third.err)
			require.Equal(t, values[0], third.rootValue)
			require.Zero(t, third.evaluations[keyK])
		}
	})

	t.Run("NoLosingGraphlet", func(t *testing.T) {
		// Test 5 of the review: the graphlet of K, and the
		// lists of dependencies leading to it, are only
		// written once the cache confirmed that it kept the
		// value of K. A build whose value of K loses never
		// writes them.
		h := newOrderingTestHarness()
		first := h.runBuild(ctx, newFunctions(valueHoisted, keyX), overrides, keyK)
		require.NoError(t, first.err)
		firstTags := h.storage.hideTags()

		var lock sync.Mutex
		valueAnswered := false
		var graphletsBeforeValue, losingGraphlets int
		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			lock.Lock()
			if isLookupResultOf(t, h, reference, model_evaluation_cache_pb.LookupResult_HitGraphlet_case.String(), valueNested) {
				losingGraphlets++
				if !valueAnswered {
					graphletsBeforeValue++
				}
			}
			lock.Unlock()
			if existing, ok := firstTags[keyHash]; ok {
				h.storage.restoreTag(keyHash, existing)
			}
			answer()
			if isLookupResultOf(t, h, reference, model_evaluation_cache_pb.LookupResult_HitValue_case.String(), valueNested) {
				lock.Lock()
				valueAnswered = true
				lock.Unlock()
			}
		}
		writesBefore := len(h.storage.getWrites())
		second := h.runBuild(ctx, newFunctions(valueNested, keyX), overrides, keyK)
		require.NoError(t, second.err)
		require.Equal(t, uint32(valueHoisted), second.rootValue)
		require.Zero(t, graphletsBeforeValue)
		require.Zero(t, losingGraphlets)

		// Apart from the ones that were also written by the
		// first build, the second build may only have written
		// lists of dependencies leading to the value of K, the
		// value of K, and the entries of the probe key.
		for _, keyHash := range h.storage.getWrites()[writesBefore:] {
			h.storage.lock.Lock()
			reference, ok := h.storage.tags[keyHash]
			h.storage.lock.Unlock()
			if ok {
				require.False(t, isLookupResultOf(t, h, reference, model_evaluation_cache_pb.LookupResult_HitGraphlet_case.String(), valueNested))
			}
		}
	})

	t.Run("WinnerWritesGraphletAfterValue", func(t *testing.T) {
		// If the value of K is kept, the graphlet of K is
		// written after the cache answered the write of the
		// value.
		h := newOrderingTestHarness()
		var lock sync.Mutex
		valueAnswered, graphletBeforeValue, graphletWritten := false, false, false
		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			isGraphlet := isLookupResultOf(t, h, reference, model_evaluation_cache_pb.LookupResult_HitGraphlet_case.String(), valueHoisted)
			lock.Lock()
			if isGraphlet {
				graphletWritten = true
				graphletBeforeValue = graphletBeforeValue || !valueAnswered
			}
			lock.Unlock()
			isValue := isLookupResultOf(t, h, reference, model_evaluation_cache_pb.LookupResult_HitValue_case.String(), valueHoisted)
			go func() {
				// Delay the answer, so that writing the
				// graphlet early would be observed.
				time.Sleep(10 * time.Millisecond)
				if isValue {
					// The graphlet may be written
					// while answering.
					lock.Lock()
					valueAnswered = true
					lock.Unlock()
				}
				answer()
			}()
		}
		var pending sync.WaitGroup
		pending.Add(1)
		go func() {
			defer pending.Done()
			require.NoError(t, h.runBuild(ctx, newFunctions(valueHoisted, keyX), overrides, keyK).err)
		}()
		pending.Wait()
		time.Sleep(50 * time.Millisecond)
		lock.Lock()
		defer lock.Unlock()
		require.True(t, graphletWritten)
		require.False(t, graphletBeforeValue)
	})

	t.Run("StoppingAfterLoss", func(t *testing.T) {
		// Test 6 of the review: the build whose value of K
		// loses is cancelled right after the loss is reported.
		// A third build must obtain the value of the first
		// build, and nothing may refer to the losing value.
		h := newOrderingTestHarness()
		first := h.runBuild(ctx, newFunctions(valueHoisted, keyX), overrides, keyK)
		require.NoError(t, first.err)
		firstTags := h.storage.hideTags()

		ctxSecond, cancelSecond := context.WithCancel(ctx)
		defer cancelSecond()
		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			existing, ok := firstTags[keyHash]
			if ok {
				h.storage.restoreTag(keyHash, existing)
			}
			answer()
			if ok && existing != reference {
				cancelSecond()
			}
		}
		require.Error(t, h.runBuild(ctxSecond, newFunctions(valueNested, keyX), overrides, keyK).err)

		h.storage.interceptResultTag = nil
		h.storage.restoreTags(firstTags)
		third := h.runBuild(ctx, newFunctions(valueNested, keyX), overrides, keyK)
		require.NoError(t, third.err)
		require.Equal(t, uint32(valueHoisted), third.rootValue)
		require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(valueNested)))
	})

	t.Run("ReaderInWindow", func(t *testing.T) {
		// Test 7 of the review: while the adoption of the
		// second build is held back, a third build looks up K
		// and writes a parent P that depends on it. Once all
		// builds are done, nothing may refer to the value that
		// lost.
		h := newOrderingTestHarness()
		first := h.runBuild(ctx, newFunctions(valueHoisted, keyX), overrides, keyK)
		require.NoError(t, first.err)
		firstTags := h.storage.hideTags()

		held := make(chan struct{})
		release := make(chan struct{})
		var heldOnce sync.Once
		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			if existing, ok := firstTags[keyHash]; ok && existing != reference {
				// The value of K computed by the second
				// build. Make the entries of the first
				// build visible, and hold back the
				// answer.
				h.storage.restoreTags(firstTags)
				go func() {
					heldOnce.Do(func() { close(held) })
					<-release
					answer()
				}()
				return
			}
			answer()
		}
		var second buildOutcome
		secondDone := make(chan struct{})
		go func() {
			second = h.runBuild(ctx, newFunctions(valueNested, keyX), overrides, keyK)
			close(secondDone)
		}()
		<-held
		third := h.runBuild(ctx, newFunctions(valueNested, keyX), overrides, keyP)
		require.NoError(t, third.err)
		require.Equal(t, uint32(valueHoisted+1), third.rootValue)
		close(release)
		<-secondDone
		require.NoError(t, second.err)
		require.Equal(t, uint32(valueHoisted), second.rootValue)
		require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(valueNested)))
		require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(valueNested+1)))
	})

	t.Run("CoincidingHoistedSets", func(t *testing.T) {
		// Test 8 of the review: the first build stores W. The
		// second and third build compute L and X, whose
		// hoisted sets are the same, as both of them are
		// large. Their answers are delivered in either order.
		// All builds complete with W.
		const valueW, valueL, valueX = valueNested, orderingLargeValue, orderingLargeValue + 1
		for _, delays := range [][2]time.Duration{{0, 20 * time.Millisecond}, {20 * time.Millisecond, 0}} {
			h := newOrderingTestHarness()
			first := h.runBuild(ctx, newFunctions(valueW, keyX), overrides, keyK)
			require.NoError(t, first.err)
			firstTags := h.storage.hideTags()
			var pendingAnswers sync.WaitGroup
			h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
				delay := time.Duration(0)
				if h.storage.objectReachesObjectContaining(reference, marshaledCacheTestValue(valueL)) {
					delay = delays[0]
				} else if h.storage.objectReachesObjectContaining(reference, marshaledCacheTestValue(valueX)) {
					delay = delays[1]
				}
				pendingAnswers.Add(1)
				go func() {
					defer pendingAnswers.Done()
					time.Sleep(delay)
					if existing, ok := firstTags[keyHash]; ok {
						h.storage.restoreTag(keyHash, existing)
					}
					answer()
				}()
			}
			var outcomes [2]buildOutcome
			var builds sync.WaitGroup
			for i, value := range []uint32{valueL, valueX} {
				builds.Add(1)
				go func() {
					defer builds.Done()
					outcomes[i] = h.runBuild(ctx, newFunctions(value, keyX), overrides, keyK)
				}()
			}
			builds.Wait()
			pendingAnswers.Wait()
			for _, outcome := range outcomes {
				require.NoError(t, outcome.err)
				require.Equal(t, uint32(valueW), outcome.rootValue)
			}
			require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(valueL)))
			require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(valueX)))
		}
	})

	t.Run("CrossedRace", func(t *testing.T) {
		// Test 9 of the review: two builds compute different
		// values for K having the same hoisted set, starting
		// with an empty cache. The answers for the values of K
		// are delivered in both orders. As graphlets are only
		// written after the value is confirmed, the builds
		// cannot each win one of the entries of K. Both
		// complete with the value that won.
		const valueY, valueZ = orderingLargeValue, orderingLargeValue + 1
		for _, winner := range []uint32{valueY, valueZ} {
			loser := valueY + valueZ - winner
			h := newOrderingTestHarness()
			winnerAnswered := make(chan struct{})
			var winnerOnce sync.Once
			var pendingAnswers sync.WaitGroup
			h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
				switch {
				case isLookupResultOf(t, h, reference, model_evaluation_cache_pb.LookupResult_HitValue_case.String(), winner):
					answer()
					winnerOnce.Do(func() { close(winnerAnswered) })
				case isLookupResultOf(t, h, reference, model_evaluation_cache_pb.LookupResult_HitValue_case.String(), loser):
					pendingAnswers.Add(1)
					go func() {
						defer pendingAnswers.Done()
						<-winnerAnswered
						answer()
					}()
				default:
					answer()
				}
			}
			var outcomes [2]buildOutcome
			var builds sync.WaitGroup
			for i, value := range []uint32{valueY, valueZ} {
				builds.Add(1)
				go func() {
					defer builds.Done()
					outcomes[i] = h.runBuild(ctx, newFunctions(value, keyX), overrides, keyK)
				}()
			}
			builds.Wait()
			pendingAnswers.Wait()
			for _, outcome := range outcomes {
				require.NoError(t, outcome.err)
				require.Equal(t, winner, outcome.rootValue)
			}
			require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(loser)))
		}
	})

	t.Run("Subset", func(t *testing.T) {
		// Test 1 of the review: K depends on A and B, and B
		// depends on A. With a large value K hoists both, with
		// a small value it nests B. After both builds, a third
		// build must obtain the value of the first build, and
		// its results must contain B, either as a hoisted
		// dependency, or nested into the graphlet of K.
		for _, values := range [][2]uint32{{valueHoisted, valueNested}, {valueNested, valueHoisted}} {
			h := newOrderingTestHarness()
			first := h.runBuild(ctx, newFunctions(values[0], keyA, keyB), overrides, keyK)
			require.NoError(t, first.err)
			h.storage.interceptResultTag = restoringIntercept(h, h.storage.hideTags())
			second := h.runBuild(ctx, newFunctions(values[1], keyA, keyB), overrides, keyK)
			require.NoError(t, second.err)
			require.Equal(t, values[0], second.rootValue)

			h.storage.interceptResultTag = nil
			third := h.runBuild(ctx, newFunctions(values[1], keyA, keyB), overrides, keyK)
			require.NoError(t, third.err)
			require.Equal(t, values[0], third.rootValue)
			require.Zero(t, third.evaluations[keyK])
			// The third build reaches the graphlet of the
			// build whose value won, whose shape corresponds
			// to its hoisted dependencies. A graphlet built
			// for another set of hoisted dependencies would
			// yield a different set of evaluations at the top
			// level.
			require.Equal(t, first.topLevelKeys, third.topLevelKeys)
			require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(values[1])))
		}
	})

	t.Run("ChainDirection", func(t *testing.T) {
		// Test 3 of the review: the first build stores K with
		// one set of hoisted dependencies, the second build
		// computes a different value with another set, and
		// loses. A third build must reach the graphlet of the
		// first build, or one having the same shape.
		for _, values := range [][2]uint32{{valueHoisted, valueNested}, {valueNested, valueHoisted}} {
			h := newOrderingTestHarness()
			first := h.runBuild(ctx, newFunctions(values[0], keyX), overrides, keyK)
			require.NoError(t, first.err)
			h.storage.interceptResultTag = restoringIntercept(h, h.storage.hideTags())
			second := h.runBuild(ctx, newFunctions(values[1], keyX), overrides, keyK)
			require.NoError(t, second.err)

			h.storage.interceptResultTag = nil
			third := h.runBuild(ctx, newFunctions(values[1], keyX), overrides, keyK)
			require.NoError(t, third.err)
			require.Equal(t, values[0], third.rootValue)
			require.Zero(t, third.evaluations[keyK])
			require.Equal(t, first.topLevelKeys, third.topLevelKeys)
		}
	})

	t.Run("ParentRestarts", func(t *testing.T) {
		// Test 11 of the review: K adopts a value that moves
		// it to the other side of its parent P. P is computed
		// again, and the entries it writes must be the ones
		// that the first build wrote for the same values.
		h := newOrderingTestHarness()
		first := h.runBuild(ctx, newFunctions(valueHoisted, keyX), overrides, keyP)
		require.NoError(t, first.err)
		firstTags := h.storage.hideTags()
		var lock sync.Mutex
		differentEntries := 0
		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			if existing, ok := firstTags[keyHash]; ok {
				h.storage.restoreTag(keyHash, existing)
				if existing != reference {
					lock.Lock()
					differentEntries++
					lock.Unlock()
				}
			}
			answer()
		}
		second := h.runBuild(ctx, newFunctions(valueNested, keyX), overrides, keyP)
		require.NoError(t, second.err)
		require.Equal(t, uint32(valueHoisted+1), second.rootValue)
		// Only the value entry of K differs.
		require.Equal(t, 1, differentEntries)
		require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(valueNested)))
	})

	t.Run("ExpiredValueEntry", func(t *testing.T) {
		// Test 13 of the review: the value entry of K expires,
		// while its graphlet and the lists leading to it
		// remain. A build that misses the graphlet computes a
		// different value. Its value entry is stored, and as
		// that entry is authoritative, the graphlet of the
		// first build is replaced. Later builds obtain the new
		// value, consistently through both entries.
		h := newOrderingTestHarness()
		first := h.runBuild(ctx, newFunctions(valueHoisted, keyX), overrides, keyK)
		require.NoError(t, first.err)
		firstTags := h.storage.hideTags()

		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			// Only the graphlet of the first build is still
			// present.
			if existing, ok := firstTags[keyHash]; ok && getLookupResultCase(t, h, existing) == model_evaluation_cache_pb.LookupResult_HitGraphlet_case.String() {
				h.storage.restoreTag(keyHash, existing)
			}
			answer()
		}
		second := h.runBuild(ctx, newFunctions(valueHoisted+1, keyX), overrides, keyK)
		require.NoError(t, second.err)
		require.Equal(t, uint32(valueHoisted+1), second.rootValue)
		require.Zero(t, second.restartedKeysCount)
		// The graphlet of the first build was replaced.
		require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(valueHoisted)))
		require.True(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(valueHoisted+1)))

		h.storage.interceptResultTag = nil
		third := h.runBuild(ctx, newFunctions(valueNested, keyX), overrides, keyK)
		require.NoError(t, third.err)
		require.Equal(t, uint32(valueHoisted+1), third.rootValue)
	})

	t.Run("MixedBuilders", func(t *testing.T) {
		// Test 15 of the review: one builder writes results,
		// the other writes values of which the last one is
		// kept. Values written by the latter replace results.
		// The builder writing results does not adopt them, as
		// it is not informed of them until it writes again.
		h := newOrderingTestHarness()
		resultBuild := h.runBuild(ctx, newFunctions(valueHoisted, keyX), overrides, keyK)
		require.NoError(t, resultBuild.err)
		h.storage.hideTags()

		h.resultTagMode = model_tag.ResultTagModeMutable
		mutableBuild := h.runBuild(ctx, newFunctions(valueNested, keyX), overrides, keyK)
		require.NoError(t, mutableBuild.err)
		require.Equal(t, uint32(valueNested), mutableBuild.rootValue)

		// A subsequent build writing results obtains the value
		// written last.
		h.resultTagMode = model_tag.ResultTagModeResult
		third := h.runBuild(ctx, newFunctions(valueHoisted, keyX), overrides, keyK)
		require.NoError(t, third.err)
		require.Equal(t, uint32(valueNested), third.rootValue)
	})
}
