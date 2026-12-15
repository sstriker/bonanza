package evaluation_test

import (
	"context"
	"crypto/sha256"
	"sync"
	"testing"
	"time"

	model_tag "bonanza.build/pkg/model/tag"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

// cacheTestImpureKeyType is the key type of keys numbered from
// cacheTestSourceKeyBase, which the tests in this file declare as
// belonging to a function that is not pure.
const cacheTestImpureKeyType = "google.protobuf.DoubleValue"

// newResultTestHarness creates a harness whose builds write results,
// in which only keys numbered from cacheTestSourceKeyBase belong to a
// function that is not pure.
func newResultTestHarness() *cacheTestHarness {
	h := newRestartTestHarness()
	h.impureKeyTypes = []string{cacheTestImpureKeyType}
	return h
}

// countStoredLookupResults returns the number of tags in storage that
// refer to a LookupResult of a given kind.
func countStoredLookupResults(ctx context.Context, t *testing.T, h *cacheTestHarness, kind int) int {
	count := 0
	for _, stored := range h.getStoredLookupResults(ctx, t, nil) {
		if stored.kind == kind {
			count++
		}
	}
	return count
}

// holdFirstAnswer returns a function for cacheTestStorage's
// interceptResultTag that delays the answer for the first result tag
// that matches, and sends it on the returned channel. All other result
// tags are answered immediately.
func holdFirstAnswer(matches func(keyHash [sha256.Size]byte, reference object.LocalReference) bool) (func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])), <-chan func()) {
	var lock sync.Mutex
	held := false
	answers := make(chan func(), 1)
	return func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
		lock.Lock()
		hold := !held && matches(keyHash, reference)
		if hold {
			held = true
		}
		lock.Unlock()
		if hold {
			answers <- answer
		} else {
			answer()
		}
	}, answers
}

// TestRecursiveComputerResultArbitration checks which cache entries
// decide between builds that computed different values for a key.
// These are the values of keys of functions that are not pure, and the
// graphlets of all other keys.
func TestRecursiveComputerResultArbitration(t *testing.T) {
	ctx := context.Background()

	t.Run("ValuesOnlyForImpureKeys", func(t *testing.T) {
		// R -> A -> S -> O, where S is not pure. Only S has
		// an entry containing its value. Lookups of A and R
		// don't fall back to looking up their values.
		const keyO, keyA, keyR = 1, 2, 3
		const keyS = cacheTestSourceKeyBase + 1
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyS: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				o, ok := get(keyO)
				return o + 0x100, ok
			},
			keyA: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				s, ok := get(keyS)
				return s + 0x200, ok
			},
			keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				a, ok := get(keyA)
				return a + 0x300, ok
			},
		}
		h := newResultTestHarness()
		rootValue, _, restartedKeysCount, err := h.buildConcurrently(ctx, functions, map[uint32]uint32{keyO: 1}, keyR)
		require.NoError(t, err)
		require.Equal(t, uint32(0x601), rootValue)
		require.Zero(t, restartedKeysCount)
		require.Equal(t, 1, countStoredLookupResults(ctx, t, h, int(model_evaluation_cache_pb.LookupResult_HitValue_case)))

		// A subsequent build obtains R from its graphlet.
		_, evaluations, _, err := h.buildConcurrently(ctx, functions, map[uint32]uint32{keyO: 1}, keyR)
		require.NoError(t, err)
		require.Zero(t, evaluations[keyR])
	})

	t.Run("PureKeyAdoptsGraphlet", func(t *testing.T) {
		// R -> A -> O. A is pure, but yields a different
		// value in the second build, as a function that is not
		// deterministic would. The graphlet of A is stored
		// under the same tag in both builds, as its hoisted
		// dependencies don't depend on its value. The second
		// build must adopt the graphlet of the first.
		const keyO, keyA, keyR = 1, 2, 3
		newFunctions := func(aValue uint32) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
				keyA: func(get func(uint32) (uint32, bool)) (uint32, bool) {
					_, ok := get(keyO)
					return aValue, ok
				},
				keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
					a, ok := get(keyA)
					return a + 0x300, ok
				},
			}
		}
		const firstAValue, secondAValue = 0x41000001, 0x42000001
		h := newResultTestHarness()
		firstRootValue, firstEvaluations, _, err := h.buildConcurrently(ctx, newFunctions(firstAValue), map[uint32]uint32{keyO: 1}, keyR)
		require.NoError(t, err)
		require.Zero(t, countStoredLookupResults(ctx, t, h, int(model_evaluation_cache_pb.LookupResult_HitValue_case)))
		firstTags := h.storage.hideTags()

		h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
			if existing, ok := firstTags[keyHash]; ok && existing != reference {
				// The graphlet of A. Let the first build
				// have written all of its entries first.
				h.storage.restoreTags(firstTags)
			}
			answer()
		}
		rootValue, evaluations, restartedKeysCount, err := h.buildConcurrently(ctx, newFunctions(secondAValue), map[uint32]uint32{keyO: 1}, keyR)
		require.NoError(t, err)
		require.Equal(t, firstRootValue, rootValue)
		require.Equal(t, firstEvaluations[keyA], evaluations[keyA])
		require.NotZero(t, restartedKeysCount)
		require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(secondAValue)))
	})
}

// TestRecursiveComputerResultNeverCached checks that keys whose types
// are never cached settle once the keys whose values they consumed
// settle, and are computed again if any of those keys adopts the value
// of another build.
func TestRecursiveComputerResultNeverCached(t *testing.T) {
	ctx := context.Background()

	// R -> N -> S -> O, where N is never cached, and S is not
	// pure.
	const keyO, keyR = 1, 2
	const keyS = cacheTestSourceKeyBase + 1
	const keyN = cacheTestNeverCachedKeyBase + 1
	newFunctions := func(sValue uint32, nComputed func(s uint32)) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyS: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				_, ok := get(keyO)
				return sValue, ok
			},
			keyN: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				s, ok := get(keyS)
				if ok && nComputed != nil {
					nComputed(s)
				}
				return s + 0x200, ok
			},
			keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				n, ok := get(keyN)
				return n + 0x300, ok
			},
		}
	}
	const firstSourceValue, secondSourceValue = 0x51000001, 0x52000001
	newHarness := func(t *testing.T) *cacheTestHarness {
		h := newResultTestHarness()
		h.neverCached = newCacheTestNeverCachedKeyTypes(t)
		return h
	}

	t.Run("SettlesWithDependencies", func(t *testing.T) {
		// The answer for S is delayed until N has been
		// computed and uploaded. N has no tags, and must settle
		// once S does, for R and the build to complete.
		h := newHarness(t)
		nComputed := make(chan struct{})
		var nComputedOnce sync.Once
		var answers <-chan func()
		h.storage.interceptResultTag, answers = holdFirstAnswer(func(keyHash [sha256.Size]byte, reference object.LocalReference) bool {
			return h.storage.objectReachesObjectContaining(reference, marshaledCacheTestValue(firstSourceValue))
		})
		var rootValue uint32
		var errBuild error
		buildDone := make(chan struct{})
		go func() {
			rootValue, _, _, errBuild = h.buildConcurrently(ctx, newFunctions(firstSourceValue, func(uint32) {
				nComputedOnce.Do(func() { close(nComputed) })
			}), map[uint32]uint32{keyO: 1}, keyR)
			close(buildDone)
		}()

		answerS := <-answers
		<-nComputed
		time.Sleep(100 * time.Millisecond)
		select {
		case <-buildDone:
			t.Fatal("Build completed before the write of S was answered")
		default:
		}
		answerS()
		<-buildDone
		require.NoError(t, errBuild)
		require.Equal(t, uint32(firstSourceValue+0x500), rootValue)
	})

	t.Run("RecomputedAfterLoss", func(t *testing.T) {
		// The second build computes a different value for S,
		// and computes N from it, before the cache answers that
		// it kept the value of the first build. N must be
		// computed again from the value of the first build.
		h := newHarness(t)
		firstRootValue, firstEvaluations, _, err := h.buildConcurrently(ctx, newFunctions(firstSourceValue, nil), map[uint32]uint32{keyO: 1}, keyR)
		require.NoError(t, err)
		firstTags := h.storage.hideTags()

		nComputed := make(chan struct{})
		var nComputedOnce sync.Once
		var answers <-chan func()
		h.storage.interceptResultTag, answers = holdFirstAnswer(func(keyHash [sha256.Size]byte, reference object.LocalReference) bool {
			existing, ok := firstTags[keyHash]
			return ok && existing != reference
		})
		var nInputs []uint32
		var nInputsLock sync.Mutex
		var rootValue uint32
		var evaluations map[uint32]int
		var restartedKeysCount uint64
		var errBuild error
		buildDone := make(chan struct{})
		go func() {
			rootValue, evaluations, restartedKeysCount, errBuild = h.buildConcurrently(ctx, newFunctions(secondSourceValue, func(s uint32) {
				nInputsLock.Lock()
				nInputs = append(nInputs, s)
				nInputsLock.Unlock()
				nComputedOnce.Do(func() { close(nComputed) })
			}), map[uint32]uint32{keyO: 1}, keyR)
			close(buildDone)
		}()

		answerS := <-answers
		<-nComputed
		h.storage.restoreTags(firstTags)
		answerS()
		<-buildDone
		require.NoError(t, errBuild)
		require.Equal(t, firstRootValue, rootValue)
		require.NotZero(t, restartedKeysCount)
		// N was computed from both values of S. As N is never
		// cached, it was computed and not looked up.
		require.Equal(t, []uint32{secondSourceValue, firstSourceValue}, nInputs)
		require.Equal(t, firstEvaluations[keyS], evaluations[keyS])
		require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(secondSourceValue)))
	})
}

// TestRecursiveComputerResultDeepEntries checks that deep entries are
// only written once the key to which they belong is settled, and that a
// hit on a deep entry is only settled once the keys in its cut are.
func TestRecursiveComputerResultDeepEntries(t *testing.T) {
	ctx := context.Background()

	// R -> H -> X -> L -> O, where H is part of the "high" tier,
	// whose deep entries stop at the "low" tier, to which L
	// belongs. All functions are pure.
	const keyO, keyX, keyR = 1, 2, 3
	const keyL = cacheTestFrontierKeyBase + 1
	const keyH = cacheTestDeepFrontierKeyBase + 1
	const lValue, xValue, hValue = 0x61000001, 0x62000001, 0x63000001
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyL: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			_, ok := get(keyO)
			return lValue, ok
		},
		keyX: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			_, ok := get(keyL)
			return xValue, ok
		},
		keyH: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			_, ok := get(keyX)
			return hValue, ok
		},
		keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			h, ok := get(keyH)
			return h + 0x300, ok
		},
	}
	newHarness := func() *cacheTestHarness {
		h := newResultTestHarness()
		h.frontier = cacheTestDeepFrontier
		return h
	}
	deepKind := int(model_evaluation_cache_pb.LookupResult_HitDeep_case)

	t.Run("WrittenOnceSettled", func(t *testing.T) {
		// The answer for the graphlet of H is delayed. Its deep
		// entry refers to that graphlet, and may only be
		// written once the cache has confirmed that it kept it.
		h := newHarness()
		var answers <-chan func()
		h.storage.interceptResultTag, answers = holdFirstAnswer(func(keyHash [sha256.Size]byte, reference object.LocalReference) bool {
			return h.storage.objectReachesObjectContaining(reference, marshaledCacheTestValue(hValue))
		})
		var errBuild error
		buildDone := make(chan struct{})
		go func() {
			_, _, _, errBuild = h.buildConcurrently(ctx, functions, map[uint32]uint32{keyO: 1}, keyR)
			close(buildDone)
		}()

		answerH := <-answers
		time.Sleep(100 * time.Millisecond)
		require.Zero(t, countStoredLookupResults(ctx, t, h, deepKind))
		answerH()
		<-buildDone
		require.NoError(t, errBuild)
		require.Equal(t, 1, countStoredLookupResults(ctx, t, h, deepKind))
	})

	t.Run("HitSettlesWithCut", func(t *testing.T) {
		// The second build misses on L, and computes the same
		// value for it. H obtains a hit on its deep entry, but
		// remains unsettled until the cache answers for L.
		h := newHarness()
		firstRootValue, _, _, err := h.buildConcurrently(ctx, functions, map[uint32]uint32{keyO: 1}, keyR)
		require.NoError(t, err)
		firstTags := h.storage.hideTags()
		for keyHash, reference := range firstTags {
			if !h.storage.objectReachesObjectContaining(reference, marshaledCacheTestValue(lValue)) {
				h.storage.restoreTag(keyHash, reference)
			}
		}
		known := newHiddenTagsSet(firstTags)
		writesBefore := len(h.storage.getWrites())

		var answers <-chan func()
		h.storage.interceptResultTag, answers = holdFirstAnswer(func(keyHash [sha256.Size]byte, reference object.LocalReference) bool {
			return h.storage.objectReachesObjectContaining(reference, marshaledCacheTestValue(lValue))
		})
		var rootValue uint32
		var evaluations map[uint32]int
		var errBuild error
		buildDone := make(chan struct{})
		go func() {
			rootValue, evaluations, _, errBuild = h.buildConcurrently(ctx, functions, map[uint32]uint32{keyO: 1}, keyR)
			close(buildDone)
		}()

		answerL := <-answers
		time.Sleep(100 * time.Millisecond)
		select {
		case <-buildDone:
			t.Fatal("Build completed before the write of L was answered")
		default:
		}
		// Only tags of L may have been written. Tags of keys
		// above it, such as the probe, are held.
		require.Zero(t, countNewWrites(h.storage.getWrites(), writesBefore, known))
		answerL()
		<-buildDone
		require.NoError(t, errBuild)
		require.Equal(t, firstRootValue, rootValue)
		require.NotZero(t, evaluations[keyL])
		require.Zero(t, evaluations[keyH])
		require.Zero(t, evaluations[keyX])
	})
}
