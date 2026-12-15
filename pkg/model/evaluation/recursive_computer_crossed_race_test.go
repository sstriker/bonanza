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

// TestRecursiveComputerCrossedRace checks what happens if two builds
// compute different values for keys that write both a graphlet and a
// value, and each build wins one of the two tags. Starting with an
// empty cache, storage keeps the graphlet of the first build and the
// value of the second build. Both builds therefore lose one tag, and
// adopt the value of the other build. Replacements are held until both
// builds have written theirs, so that both builds look up the key
// before either replacement lands.
//
// As graphlets are only written once the cache confirmed that it kept
// the value of the key, a build whose value lost never writes its
// graphlet, meaning that builds cannot each win one of the tags.
//
// Both builds must complete with the same value, and the cache entries
// of every key must not contain the values of both builds.
func TestRecursiveComputerCrossedRace(t *testing.T) {
	ctx := context.Background()

	// The same keys as TestRecursiveComputerReplacement.
	const keyO, firstSource, sourcesCount, firstIntermediate = 1, 10, 20, 40
	const root = firstSource + sourcesCount
	sourceValue := func(build, i uint32) uint32 {
		return build<<24 | (firstSource+i)<<8 | (2 + i)
	}
	newFunctions := func(build uint32) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){}
		for i := uint32(0); i < sourcesCount; i++ {
			functions[firstIntermediate+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
				o, ok := get(keyO)
				return o + 1 + i, ok
			}
			functions[firstSource+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
				v, ok := get(firstIntermediate + i)
				return build<<24 | (firstSource+i)<<8 | (v & 0xff), ok
			}
		}
		functions[root] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := uint32(0), true
			for i := uint32(0); i < sourcesCount; i++ {
				w, okSource := get(firstSource + i)
				v += w
				ok = ok && okSource
			}
			return v, ok
		}
		return functions
	}
	overrides := map[uint32]uint32{keyO: 1}
	builds := [2]uint32{0x51, 0x52}

	h := newRestartTestHarness()

	// classify returns which build and which source a cache entry
	// belongs to, based on the value of the source it contains.
	classify := func(reference object.LocalReference) (int, uint32, bool) {
		build, source, matches := 0, uint32(0), 0
		for b, buildValue := range builds {
			for i := uint32(0); i < sourcesCount; i++ {
				if h.storage.objectReachesObjectContaining(reference, marshaledCacheTestValue(sourceValue(buildValue, i))) {
					build, source = b, i
					matches++
				}
			}
		}
		return build, source, matches == 1
	}

	// The build whose result is answered first: graphlets of the
	// first build, and values of the second build.
	leaderOfKind := map[string]int{
		model_evaluation_cache_pb.LookupResult_HitGraphlet_case.String(): 0,
		model_evaluation_cache_pb.LookupResult_HitValue_case.String():    1,
	}
	const timeout = 5 * time.Second
	var lock sync.Mutex
	leaderAnswered := map[string]chan struct{}{}
	getLeaderAnswered := func(kind string, source uint32) chan struct{} {
		lock.Lock()
		defer lock.Unlock()
		key := kind + string(rune('a'+source))
		c, ok := leaderAnswered[key]
		if !ok {
			c = make(chan struct{})
			leaderAnswered[key] = c
		}
		return c
	}
	heldReplacements := map[uint32][]func(){}
	crossedSources := map[uint32]struct{}{}
	var pendingAnswers sync.WaitGroup

	h.storage.interceptResultTagWithMode = func(keyHash [sha256.Size]byte, reference object.LocalReference, mode model_tag.ResultTagMode, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
		kind := getLookupResultCase(t, h, reference)
		leader, isCrossedKind := leaderOfKind[kind]
		build, source, ok := classify(reference)
		if !isCrossedKind || !ok {
			answer()
			return
		}
		if mode == model_tag.ResultTagModeReplacement {
			// Hold replacements until both builds have
			// written theirs for the same source.
			lock.Lock()
			held := append(heldReplacements[source], answer)
			heldReplacements[source] = held
			crossedSources[source] = struct{}{}
			lock.Unlock()
			if len(held) == 2 {
				for _, a := range held {
					a()
				}
				return
			}
			pendingAnswers.Add(1)
			go func() {
				defer pendingAnswers.Done()
				time.Sleep(timeout)
				lock.Lock()
				held := heldReplacements[source]
				heldReplacements[source] = nil
				lock.Unlock()
				for _, a := range held {
					a()
				}
			}()
			return
		}
		c := getLeaderAnswered(kind, source)
		if build == leader {
			answer()
			lock.Lock()
			select {
			case <-c:
			default:
				close(c)
			}
			lock.Unlock()
			return
		}
		pendingAnswers.Add(1)
		go func() {
			defer pendingAnswers.Done()
			select {
			case <-c:
			case <-time.After(timeout):
			}
			answer()
		}()
	}

	var outcomes [2]buildOutcome
	var wg sync.WaitGroup
	for b, buildValue := range builds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			outcomes[b] = h.runBuild(ctx, newFunctions(buildValue), overrides, root)
		}()
	}
	wg.Wait()
	pendingAnswers.Wait()
	h.storage.interceptResultTagWithMode = nil

	lock.Lock()
	t.Logf("Sources for which replacements were written: %d", len(crossedSources))
	lock.Unlock()

	require.NoError(t, outcomes[0].err)
	require.NoError(t, outcomes[1].err)
	require.Equal(t, outcomes[0].rootValue, outcomes[1].rootValue, "Builds completed with different values")
	for i := uint32(0); i < sourcesCount; i++ {
		require.False(
			t,
			h.storage.tagsReachObjectContaining(marshaledCacheTestValue(sourceValue(builds[0], i))) &&
				h.storage.tagsReachObjectContaining(marshaledCacheTestValue(sourceValue(builds[1], i))),
			"Cache entries contain values of key %d computed by both builds",
			firstSource+i,
		)
	}

	// A third build must obtain the same value from the cache.
	third := h.runBuild(ctx, newFunctions(0x53), overrides, root)
	require.NoError(t, third.err)
	require.Equal(t, outcomes[0].rootValue, third.rootValue)
}
