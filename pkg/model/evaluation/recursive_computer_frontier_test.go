package evaluation_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_tag "bonanza.build/pkg/model/tag"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

// TestRecursiveComputerFrontierKeysNeverNested checks that keys whose
// types are part of the frontier are never nested into the graphlets of
// their parents, even if their key reference would cause them to be.
// Their parents then depend on them only through their key and value.
func TestRecursiveComputerFrontierKeysNeverNested(t *testing.T) {
	ctx := context.Background()
	const keyA, keyD = 1, 100

	// Pick a key of the frontier whose reference sorts before the
	// one of D, meaning that D would nest it without a frontier.
	keyF := uint32(cacheTestFrontierKeyBase)
	for bytes.Compare(cacheTestKeyReference(keyF).GetRawReference(), cacheTestKeyReference(keyD).GetRawReference()) >= 0 {
		keyF++
	}
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyD: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			f, ok := get(keyF)
			return f + 1, ok
		},
		keyF: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			a, ok := get(keyA)
			return a * 2, ok
		},
	}

	// getTopLevelKeys builds D and returns which of D and F are
	// part of the evaluations of D at the top level, as opposed to
	// being nested into the graphlet of D.
	getTopLevelKeys := func(t *testing.T, frontier *model_evaluation.Frontier) []uint32 {
		h := newCacheTestHarness(t)
		h.frontier = frontier
		topLevelKeys := []uint32{}
		h.inspect = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			ksD, err := rc.GetOrCreateKeyState(cacheTestKey(keyD))
			require.NoError(t, err)
			evaluations, err := rc.GetEvaluations(ctx, []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{ksD})
			require.NoError(t, err)
			for _, key := range []uint32{keyD, keyF} {
				for _, node := range evaluations.Message {
					if bytes.Equal(node.Summary, cacheTestKeyReference(key).GetRawReference()) {
						topLevelKeys = append(topLevelKeys, key)
					}
				}
			}
			evaluations.Discard()
		}
		value, _ := h.build(ctx, t, functions, map[uint32]uint32{keyA: 3}, keyD)
		require.Equal(t, uint32(7), value)

		// A subsequent build obtains everything from the cache.
		h.inspect = nil
		value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: 3}, keyD)
		require.Equal(t, uint32(7), value)
		require.Empty(t, evaluations)
		return topLevelKeys
	}

	require.Equal(t, []uint32{keyD}, getTopLevelKeys(t, nil))
	require.Equal(t, []uint32{keyD, keyF}, getTopLevelKeys(t, cacheTestFrontier))
}

// getProbeName returns the name of the probe key of the next build.
func (h *cacheTestHarness) getProbeName() string {
	if h.probeName != "" {
		return h.probeName
	}
	return fmt.Sprintf("probe-%d", h.builds)
}

// recordingKeyedEncoder is a KeyedBinaryEncoder that records the
// decoding parameters of every object it encodes in a
// cacheTestStorage, so that tests can decode the LookupResult messages
// that tags refer to.
type recordingKeyedEncoder struct {
	model_encoding.KeyedBinaryEncoder
	storage *cacheTestStorage
}

func (e recordingKeyedEncoder) EncodeBinary(buf []byte, offset int, parameters []byte) ([]byte, error) {
	encoded, err := e.KeyedBinaryEncoder.EncodeBinary(buf, offset, parameters)
	if err == nil {
		e.storage.lock.Lock()
		e.storage.keyedDecodingParameters[sha256.Sum256(encoded[offset:])] = slices.Clone(parameters)
		e.storage.lock.Unlock()
	}
	return encoded, err
}

// getKeyedDecodingParameters returns the decoding parameters of an
// object that was encoded by the keyed encoder. False is returned if
// the object does not exist, or was encoded by another encoder.
func (s *cacheTestStorage) getKeyedDecodingParameters(reference object.LocalReference) ([]byte, bool) {
	s.lock.Lock()
	defer s.lock.Unlock()
	contents, ok := s.objects[reference]
	if !ok {
		return nil, false
	}
	parameters, ok := s.keyedDecodingParameters[sha256.Sum256(contents.GetPayload())]
	return parameters, ok
}

// collectGarbage simulates the expiration of leases. Objects are
// removed, unless they can be reached from a tag that was resolved or
// written since the previous call. Tags are kept, but may refer to
// objects that no longer exist. The number of objects removed is
// returned.
func (s *cacheTestStorage) collectGarbage() int {
	s.lock.Lock()
	defer s.lock.Unlock()
	reachable := map[object.LocalReference]struct{}{}
	var pending []object.LocalReference
	for keyHash := range s.resolvedTags {
		pending = append(pending, s.tags[keyHash])
	}
	for _, keyHash := range s.writes[s.garbageCollected:] {
		pending = append(pending, s.tags[keyHash])
	}
	for len(pending) > 0 {
		reference := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if _, ok := reachable[reference]; ok {
			continue
		}
		reachable[reference] = struct{}{}
		if contents, ok := s.objects[reference]; ok {
			for i := 0; i < reference.GetDegree(); i++ {
				pending = append(pending, contents.GetOutgoingReference(i))
			}
		}
	}
	removed := 0
	for reference := range s.objects {
		if _, ok := reachable[reference]; !ok {
			delete(s.objects, reference)
			removed++
		}
	}
	s.resolvedTags = nil
	s.garbageCollected = len(s.writes)
	return removed
}

// storedLookupResult describes the object that a tag refers to.
type storedLookupResult struct {
	reference object.LocalReference
	// The result of the LookupResult, as returned by WhichResult().
	kind int
}

// isContentResult returns whether a LookupResult is a function of
// content, as opposed to advice (initial entries and entries returning
// missing dependencies), which is merged with what is stored.
func (r storedLookupResult) isContentResult() bool {
	switch r.kind {
	case int(model_evaluation_cache_pb.LookupResult_HitGraphlet_case),
		int(model_evaluation_cache_pb.LookupResult_HitValue_case),
		int(model_evaluation_cache_pb.LookupResult_HitDeep_case),
		int(model_evaluation_cache_pb.LookupResult_DeepCutKeys_case):
		return true
	default:
		return false
	}
}

// readLookupResult reads the LookupResult message stored in an object.
func (h *cacheTestHarness) readLookupResult(ctx context.Context, t *testing.T, reference object.LocalReference) (model_core.Message[model_evaluation_cache_pb.LookupResultView, object.LocalReference], bool) {
	parameters, ok := h.storage.getKeyedDecodingParameters(reference)
	if !ok {
		return model_core.Message[model_evaluation_cache_pb.LookupResultView, object.LocalReference]{}, false
	}
	decodable, err := model_core.NewDecodable(reference, parameters)
	require.NoError(t, err)
	lookupResult, err := h.lookupResultReader.ReadObject(ctx, decodable)
	require.NoError(t, err)
	return lookupResult, true
}

// getStoredLookupResults returns, for the provided tags, or every tag
// if nil, the object it refers to and the kind of its LookupResult.
func (h *cacheTestHarness) getStoredLookupResults(ctx context.Context, t *testing.T, tags map[[sha256.Size]byte]struct{}) map[[sha256.Size]byte]storedLookupResult {
	h.storage.lock.Lock()
	references := map[[sha256.Size]byte]object.LocalReference{}
	for keyHash, reference := range h.storage.tags {
		if _, ok := tags[keyHash]; ok || tags == nil {
			references[keyHash] = reference
		}
	}
	h.storage.lock.Unlock()

	results := make(map[[sha256.Size]byte]storedLookupResult, len(references))
	for keyHash, reference := range references {
		lookupResult, ok := h.readLookupResult(ctx, t, reference)
		require.True(t, ok, "Tag refers to an object that is not a LookupResult")
		results[keyHash] = storedLookupResult{
			reference: reference,
			kind:      int(lookupResult.Message.WhichResult()),
		}
	}
	return results
}

// getWrittenTagsSince returns the tags that were written since the
// number of writes was the provided value.
func (h *cacheTestHarness) getWrittenTagsSince(writes int) map[[sha256.Size]byte]struct{} {
	written := map[[sha256.Size]byte]struct{}{}
	for _, keyHash := range h.storage.getWrites()[writes:] {
		written[keyHash] = struct{}{}
	}
	return written
}

// storedLookupResultDifferences counts the tags that are in only one
// of two sets, and the tags of content results that refer to different
// objects.
type storedLookupResultDifferences struct {
	missing, extra, different int
}

func compareStoredLookupResults(expected, actual map[[sha256.Size]byte]storedLookupResult) storedLookupResultDifferences {
	var d storedLookupResultDifferences
	for keyHash, expectedResult := range expected {
		actualResult, ok := actual[keyHash]
		if !ok {
			d.missing++
		} else if expectedResult.isContentResult() && actualResult != expectedResult {
			d.different++
		}
	}
	for keyHash := range actual {
		if _, ok := expected[keyHash]; !ok {
			d.extra++
		}
	}
	return d
}

func requireIdenticalStoredLookupResults(t *testing.T, expected, actual map[[sha256.Size]byte]storedLookupResult, format string, args ...any) {
	description := fmt.Sprintf(format, args...)
	d := compareStoredLookupResults(expected, actual)
	t.Logf("%s: %d tags, %d missing, %d extra, %d content results different", description, len(expected), d.missing, d.extra, d.different)
	require.Equal(t, storedLookupResultDifferences{}, d, description)
}

// cacheTestDeepFrontier is a frontier consisting of three tiers. Keys
// in the "high" tier have deep entries that stop at the "low" tier.
// Keys in the "top" tier have a whole-build entry, and deep entries
// that stop at the "low" tier, and at both lower tiers.
var cacheTestDeepFrontier = model_evaluation.NewFrontier(
	[]model_evaluation.FrontierTier{
		{
			Name:     "low",
			KeyTypes: []string{"google.protobuf.Int64Value"},
		},
		{
			Name:         "high",
			KeyTypes:     []string{"google.protobuf.UInt64Value"},
			DeepStopSets: [][]string{{"low"}},
		},
		{
			Name:         "top",
			KeyTypes:     []string{"google.protobuf.Int32Value"},
			DeepStopSets: [][]string{{}, {"low"}, {"low", "high"}},
		},
	},
)

// fanOutTestFrontier is a frontier of four tiers, shaped like the
// global frontier of pkg/model/analysis. Keys in the "source" tier have
// no deep entries. Keys in the "low" tier have deep entries that stop
// at the "source" tier and at their own tier, like the execution tier.
// Keys in the "high" tier have deep entries that stop at the "source"
// and "low" tiers, but not their own, like the analysis tier. Keys in
// the "top" tier have a whole-build entry, and entries for each tier
// below them.
var fanOutTestFrontier = model_evaluation.NewFrontier(
	[]model_evaluation.FrontierTier{
		{
			Name:     "source",
			KeyTypes: []string{"google.protobuf.DoubleValue"},
		},
		{
			Name:         "low",
			KeyTypes:     []string{"google.protobuf.Int64Value"},
			DeepStopSets: [][]string{{"source", "low"}},
		},
		{
			Name:         "high",
			KeyTypes:     []string{"google.protobuf.UInt64Value"},
			DeepStopSets: [][]string{{"source", "low"}},
		},
		{
			Name:     "top",
			KeyTypes: []string{"google.protobuf.Int32Value"},
			DeepStopSets: [][]string{
				{},
				{"source"},
				{"source", "low"},
				{"source", "low", "high"},
			},
		},
	},
)

// Keys of the graph used by tests of edits. Keys 1 and 2 are
// overridden. L1 and L2 are units of the "low" tier, H and H2 of the
// "high" tier, and R of the "top" tier. M is not a unit. Extra units
// are part of the "high" tier, and do not change when the overrides
// change.
const (
	fanOutEditL1    = cacheTestFrontierKeyBase + 1
	fanOutEditL2    = cacheTestFrontierKeyBase + 2
	fanOutEditM     = 50
	fanOutEditH     = cacheTestDeepFrontierKeyBase + 1
	fanOutEditH2    = cacheTestDeepFrontierKeyBase + 2
	fanOutEditExtra = cacheTestDeepFrontierKeyBase + 3
	fanOutEditR     = cacheTestTopKeyBase + 1
)

// fanOutEditGraph returns a graph in which changing override 2 changes
// L2, H and R, but not L1, M, H2 or the extra units:
//
//	R -> H, H2, extra units
//	H -> M, L2
//	H2, extra units -> M
//	M -> L1
//	L1 -> 1
//	L2 -> 2
func fanOutEditGraph(extraUnits int) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
	sum := func(offset uint32, dependencies ...uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := offset, true
			for _, dependency := range dependencies {
				vDependency, okDependency := get(dependency)
				v += vDependency
				ok = ok && okDependency
			}
			return v, ok
		}
	}
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		fanOutEditL1: sum(10, 1),
		fanOutEditL2: sum(20, 2),
		fanOutEditM:  sum(1, fanOutEditL1),
		fanOutEditH:  sum(100, fanOutEditM, fanOutEditL2),
		fanOutEditH2: sum(200, fanOutEditM),
	}
	rootDependencies := []uint32{fanOutEditH, fanOutEditH2}
	for i := uint32(0); i < uint32(extraUnits); i++ {
		functions[fanOutEditExtra+i] = sum(300+i, fanOutEditM)
		rootDependencies = append(rootDependencies, fanOutEditExtra+i)
	}
	functions[fanOutEditR] = sum(1000, rootDependencies...)
	return functions
}

// newDeepEntryTestHarness creates a harness using the fan-out test
// frontier, and a probe key that is identical across builds, so that
// builds of the same inputs store the same tags.
func newDeepEntryTestHarness(t *testing.T) *cacheTestHarness {
	h := newCacheTestHarness(t)
	h.frontier = fanOutTestFrontier
	h.probeName = "probe"
	return h
}

func TestRecursiveComputerCacheDeepEntries(t *testing.T) {
	ctx := context.Background()

	// R is part of the "top" tier and depends on override C and on
	// H, which is part of the "high" tier. H depends on X, which is not part of
	// the frontier and depends on L1 and L2, which are part of the
	// "low" tier. L1 and L2 depend on overrides A and B.
	const keyA, keyB, keyC = 1, 2, 3
	const keyX = 101
	const keyR = cacheTestTopKeyBase + 1
	const keyL1, keyL2 = cacheTestFrontierKeyBase + 1, cacheTestFrontierKeyBase + 2
	const keyH = cacheTestDeepFrontierKeyBase + 1
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			c, okC := get(keyC)
			h, okH := get(keyH)
			return c + h, okC && okH
		},
		keyH: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			x, ok := get(keyX)
			return 10 * x, ok
		},
		keyX: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			l1, okL1 := get(keyL1)
			l2, okL2 := get(keyL2)
			return l1 + l2, okL1 && okL2
		},
		keyL1: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			a, ok := get(keyA)
			return a, ok
		},
		keyL2: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			// L2 only depends on whether B is odd.
			b, ok := get(keyB)
			return b % 2, ok
		},
	}
	h := newCacheTestHarness(t)
	h.frontier = cacheTestDeepFrontier

	// build performs a build, returning the value of R, the keys
	// that were evaluated, and the number of tags that were
	// resolved successfully.
	build := func(a, b, c uint32) (uint32, []uint32, int) {
		before := h.storage.tagResolvesFound
		value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: a, keyB: b, keyC: c}, keyR)
		evaluatedKeys := []uint32{}
		for key := range evaluations {
			evaluatedKeys = append(evaluatedKeys, key)
		}
		slices.Sort(evaluatedKeys)
		return value, evaluatedKeys, h.storage.tagResolvesFound - before
	}

	// The initial build computes everything.
	value, evaluations, _ := build(5, 1, 1000)
	require.Equal(t, uint32(1000+10*(5+1)), value)
	require.Equal(t, []uint32{keyX, keyL1, keyL2, keyH, keyR}, evaluations)

	// Building with identical inputs obtains a hit on the
	// whole-build entry, which is keyed by the values of the
	// overridden keys. That is the only tag that is resolved.
	value, evaluations, resolves := build(5, 1, 1000)
	require.Equal(t, uint32(1000+10*(5+1)), value)
	require.Empty(t, evaluations)
	require.Equal(t, 1, resolves)

	// Changing B in such a way that the value of L2 remains the
	// same causes the whole-build entry to miss. The deep entry
	// of R that stops at the "low" tier yields a hit, meaning that
	// neither H nor X are evaluated.
	value, evaluations, _ = build(5, 3, 1000)
	require.Equal(t, uint32(1000+10*(5+1)), value)
	require.Equal(t, []uint32{keyL2}, evaluations)

	// Changing C causes all deep entries of R to miss, as C is
	// part of every cut. R is recomputed, but H obtains a hit on
	// its own deep entry, meaning that X is not evaluated.
	value, evaluations, _ = build(5, 3, 2000)
	require.Equal(t, uint32(2000+10*(5+1)), value)
	require.Equal(t, []uint32{keyR}, evaluations)

	// Returning to the original inputs yields a hit on the
	// whole-build entry that was written by the first build.
	value, evaluations, resolves = build(5, 1, 1000)
	require.Equal(t, uint32(1000+10*(5+1)), value)
	require.Empty(t, evaluations)
	require.Equal(t, 1, resolves)

	// Changing A changes L1, X and H. Everything above A is
	// recomputed, and results are correct.
	value, evaluations, _ = build(7, 1, 1000)
	require.Equal(t, uint32(1000+10*(7+1)), value)
	require.Equal(t, []uint32{keyX, keyL1, keyH, keyR}, evaluations)
}

// TestRecursiveComputerCacheDeepEntriesStoredTags tests that the tags
// stored by a build do not depend on which deep entries happened to
// yield a hit. For pairs of inputs, it compares the tags written by a
// cold build of the second inputs against a build of the second inputs
// that follows a build of the first inputs, during which some keys
// obtain hits on their deep entries and others don't. No tag of the
// cold build may be missing, and no tag may be written that the cold
// build did not write.
func TestRecursiveComputerCacheDeepEntriesStoredTags(t *testing.T) {
	ctx := context.Background()

	const keyA, keyB, keyC, keyD, keyE, keyF, keyG = 1, 2, 3, 4, 5, 6, 7
	const keyX, keyY = 102, 103
	const keyR = cacheTestTopKeyBase + 1
	const keyL1, keyL2, keyL3, keyL4 = cacheTestFrontierKeyBase + 1, cacheTestFrontierKeyBase + 2, cacheTestFrontierKeyBase + 3, cacheTestFrontierKeyBase + 4
	const keyH1, keyH2, keyH3 = cacheTestDeepFrontierKeyBase + 1, cacheTestDeepFrontierKeyBase + 2, cacheTestDeepFrontierKeyBase + 3
	sum := func(f func(v ...uint32) uint32, dependencies ...uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return func(get func(uint32) (uint32, bool)) (uint32, bool) {
			values := make([]uint32, 0, len(dependencies))
			ok := true
			for _, dependency := range dependencies {
				v, okDependency := get(dependency)
				values = append(values, v)
				ok = ok && okDependency
			}
			return f(values...), ok
		}
	}
	// R, which is part of the "top" tier, depends on Q. Q has a
	// graph containing tiers "low" (L*) and "high" (H*), keys in
	// "low" and "high" depending on keys in the same tier, and keys
	// that are not part of the frontier (X, Y) in between. Q is
	// either part of the "top" tier itself, or not part of the
	// frontier.
	getFunctions := func(keyQ uint32) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyL1: sum(func(v ...uint32) uint32 { return v[0] }, keyA),
			keyL2: sum(func(v ...uint32) uint32 { return v[0] % 2 }, keyB),
			keyL4: sum(func(v ...uint32) uint32 { return v[0] / 2 }, keyD),
			keyL3: sum(func(v ...uint32) uint32 { return v[0] + v[1]%3 }, keyL4, keyC),
			keyX:  sum(func(v ...uint32) uint32 { return v[0] + v[1] }, keyL1, keyL2),
			keyY:  sum(func(v ...uint32) uint32 { return 2 * v[0] }, keyL3),
			keyH1: sum(func(v ...uint32) uint32 { return 10 * v[0] }, keyX),
			keyH2: sum(func(v ...uint32) uint32 { return v[0] + v[1] }, keyH1, keyY),
			keyH3: sum(func(v ...uint32) uint32 { return v[0] + v[1]%2 }, keyY, keyE),
			keyQ:  sum(func(v ...uint32) uint32 { return v[0] + 1000*v[1] + 100000*v[2] }, keyH2, keyH3, keyF),
			keyR:  sum(func(v ...uint32) uint32 { return (v[0] + v[1]) % 7 }, keyQ, keyG),
		}
	}

	type inputs [7]uint32
	overrides := func(in inputs) map[uint32]uint32 {
		m := map[uint32]uint32{}
		for i, v := range in {
			m[uint32(i+1)] = v
		}
		return m
	}
	target := inputs{5, 1, 1, 8, 1, 3, 4}
	priors := map[string]inputs{
		// Every deep entry of the requested key misses, while
		// the keys in the "high" tier hit theirs.
		"OnlyRequestedKeyChanges": {5, 1, 1, 8, 1, 4, 4},
		// The requested key hits its deep entry that stops at
		// the "low" tier.
		"LowTierUnchanged": {5, 3, 1, 8, 1, 3, 4},
		// The requested key hits its deep entry that stops at
		// both tiers, while H1 misses its own.
		"HighTierUnchanged": {6, 0, 1, 8, 1, 3, 4},
		// L3 is unchanged, while C is not.
		"LowChainUnchanged": {5, 1, 4, 8, 1, 3, 4},
		// H3 is unchanged, while E is not.
		"HighKeyUnchanged":      {5, 1, 1, 8, 3, 3, 4},
		"OverrideOfRootChanges": {5, 1, 1, 8, 1, 3, 5},
		"EverythingChanges":     {7, 2, 2, 10, 2, 5, 6},
	}

	for name, keyQ := range map[string]uint32{
		"OneTopKey":     101,
		"NestedTopKeys": cacheTestTopKeyBase + 2,
	} {
		functions := getFunctions(keyQ)
		run := func(prior *inputs) (map[[sha256.Size]byte]struct{}, map[[sha256.Size]byte]struct{}) {
			h := newCacheTestHarness(t)
			h.frontier = cacheTestDeepFrontier
			h.probeName = "probe"
			if prior != nil {
				h.build(ctx, t, functions, overrides(*prior), keyR)
			}
			writesBefore := len(h.storage.getWrites())
			h.build(ctx, t, functions, overrides(target), keyR)
			written := map[[sha256.Size]byte]struct{}{}
			for _, keyHash := range h.storage.getWrites()[writesBefore:] {
				written[keyHash] = struct{}{}
			}
			stored := map[[sha256.Size]byte]struct{}{}
			h.storage.lock.Lock()
			for keyHash := range h.storage.tags {
				stored[keyHash] = struct{}{}
			}
			h.storage.lock.Unlock()
			return written, stored
		}

		t.Run(name, func(t *testing.T) {
			cold, _ := run(nil)
			coldAgain, _ := run(nil)
			require.Equal(t, cold, coldAgain, "Cold builds store different tags")

			for priorName, prior := range priors {
				t.Run(priorName, func(t *testing.T) {
					written, stored := run(&prior)
					missing, extra := 0, 0
					for keyHash := range cold {
						if _, ok := stored[keyHash]; !ok {
							missing++
						}
					}
					for keyHash := range written {
						if _, ok := cold[keyHash]; !ok {
							extra++
						}
					}
					require.Equal(t, 0, missing, "%d of %d tags of a cold build are missing", missing, len(cold))
					require.Equal(t, 0, extra, "%d tags are written that a cold build does not write", extra)
				})
			}
		})
	}
}

// deepEntryChainGraph returns a chain of n units of the "high" tier,
// each depending on the previous one through a key that is not a unit,
// and a root of the "top" tier depending on the last unit.
func deepEntryChainGraph(n int) (map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool), uint32) {
	const firstUnit, firstPrivate = cacheTestDeepFrontierKeyBase + 1, 1000
	root := uint32(cacheTestTopKeyBase + 1)
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){}
	for i := uint32(0); i < uint32(n); i++ {
		previous := uint32(1)
		if i > 0 {
			previous = firstUnit + i - 1
		}
		functions[firstPrivate+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(previous)
			return (v*7 + i) % 1000003, ok
		}
		functions[firstUnit+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(firstPrivate + i)
			return (v + 1) % 1000003, ok
		}
	}
	functions[root] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return get(firstUnit + uint32(n) - 1)
	}
	return functions, root
}

// maximumObjectHeight returns the largest height of an object in
// storage.
func (s *cacheTestStorage) maximumObjectHeight() int {
	s.lock.Lock()
	defer s.lock.Unlock()
	height := 0
	for reference := range s.objects {
		height = max(height, reference.GetHeight())
	}
	return height
}

// TestDeepEntryHeight checks that the height of stored objects is
// bounded on graphs with long chains of units of one tier
// (fanout-design-review.md, D6). Deep entries refer to the entries of
// the units below them only while those are at most 192 high.
func TestDeepEntryHeight(t *testing.T) {
	ctx := context.Background()
	for _, n := range []int{10, 150, 300, 1000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			functions, root := deepEntryChainGraph(n)
			h := newDeepEntryTestHarness(t)
			var statistics model_evaluation.DeepEntryStatistics
			h.afterUpload = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
				statistics = rc.GetDeepEntryStatistics()
			}
			h.build(ctx, t, functions, map[uint32]uint32{1: 1}, root)
			t.Logf("chain of %d units: largest object height %d, largest deep entry %d, uncovered references %d", n, h.storage.maximumObjectHeight(), statistics.MaximumDeepEntryHeight, statistics.UncoveredDeepEntryReferences)
			require.LessOrEqual(t, h.storage.maximumObjectHeight(), 199)
			if n <= 150 {
				require.Zero(t, statistics.UncoveredDeepEntryReferences)
			} else {
				require.NotZero(t, statistics.UncoveredDeepEntryReferences)
			}
		})
	}
}

// TestDeepEntryCoverage checks what deep entries keep alive. After a
// no-op build, which only resolves the whole-build entry of R, every
// object that cannot be reached from a tag that the build resolved or
// wrote is removed, as an expiring lease would. An edit then changes
// L2, H and R. Their deep entries all miss, so they are recomputed, as
// is M, which lies between H and L1. L1 and H2, whose deep entries
// hit, are not recomputed, even though the no-op build skipped them.
//
// As a negative control, the same is done without deep entries
// referring to the deep entries of units below them. L1 and H2 are then
// recomputed as well.
func TestDeepEntryCoverage(t *testing.T) {
	ctx := context.Background()
	functions := fanOutEditGraph(0)
	run := func(t *testing.T) map[uint32]struct{} {
		h := newDeepEntryTestHarness(t)
		h.build(ctx, t, functions, map[uint32]uint32{1: 1, 2: 2}, fanOutEditR)
		h.storage.collectGarbage()

		_, evaluations := h.build(ctx, t, functions, map[uint32]uint32{1: 1, 2: 2}, fanOutEditR)
		require.Empty(t, evaluations)
		require.NotZero(t, h.storage.collectGarbage())

		_, evaluations = h.build(ctx, t, functions, map[uint32]uint32{1: 1, 2: 3}, fanOutEditR)
		recomputed := map[uint32]struct{}{}
		for key := range evaluations {
			recomputed[key] = struct{}{}
		}
		return recomputed
	}

	t.Run("Covered", func(t *testing.T) {
		evaluations := run(t)
		t.Logf("recomputed after expiry: %v", evaluations)
		require.Equal(t, map[uint32]struct{}{
			fanOutEditL2: {},
			fanOutEditH:  {},
			fanOutEditM:  {},
			fanOutEditR:  {},
		}, evaluations)
	})

	t.Run("NegativeControl", func(t *testing.T) {
		previous := model_evaluation.SetCoverDeepEntriesOfUnitsForTesting(false)
		defer model_evaluation.SetCoverDeepEntriesOfUnitsForTesting(previous)
		evaluations := run(t)
		t.Logf("recomputed after expiry, without coverage: %v", evaluations)
		require.Contains(t, evaluations, uint32(fanOutEditL1))
		require.Contains(t, evaluations, uint32(fanOutEditH2))
	})
}

// TestDeepEntryHeaderShape checks that the outgoing references of every
// stored deep entry are limited to what D6 permits: its graphlet entry,
// its list of keys in the cut, deep entries (its next finer one, and
// those of units below it), and the B-tree nodes holding the latter. In
// particular, deep entries never refer to initial entries, entries
// returning missing dependencies, or the graphlet entries of other
// keys.
func TestDeepEntryHeaderShape(t *testing.T) {
	ctx := context.Background()
	h := newDeepEntryTestHarness(t)
	h.build(ctx, t, fanOutEditGraph(40), map[uint32]uint32{1: 1, 2: 2}, fanOutEditR)

	getOutgoingReferences := func(reference object.LocalReference) []object.LocalReference {
		h.storage.lock.Lock()
		defer h.storage.lock.Unlock()
		contents, ok := h.storage.objects[reference]
		require.True(t, ok)
		references := make([]object.LocalReference, 0, reference.GetDegree())
		for i := 0; i < reference.GetDegree(); i++ {
			references = append(references, contents.GetOutgoingReference(i))
		}
		return references
	}

	deepEntries, coveredEntries := 0, 0
	for _, result := range h.getStoredLookupResults(ctx, t, nil) {
		if result.kind != int(model_evaluation_cache_pb.LookupResult_HitDeep_case) {
			continue
		}
		deepEntries++
		counts := map[int]int{}
		pending := getOutgoingReferences(result.reference)
		for len(pending) > 0 {
			reference := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			lookupResult, ok := h.readLookupResult(ctx, t, reference)
			if !ok {
				// A node of the B-tree of covered deep
				// entries. Only covered entries and further
				// nodes may be reached through it.
				pending = append(pending, getOutgoingReferences(reference)...)
				continue
			}
			counts[int(lookupResult.Message.WhichResult())]++
		}
		require.Equal(t, 1, counts[int(model_evaluation_cache_pb.LookupResult_HitGraphlet_case)], "A deep entry must refer to exactly one graphlet entry")
		require.LessOrEqual(t, counts[int(model_evaluation_cache_pb.LookupResult_DeepCutKeys_case)], 1, "A deep entry may only refer to its own list of keys in the cut")
		delete(counts, int(model_evaluation_cache_pb.LookupResult_HitGraphlet_case))
		delete(counts, int(model_evaluation_cache_pb.LookupResult_DeepCutKeys_case))
		coveredEntries += counts[int(model_evaluation_cache_pb.LookupResult_HitDeep_case)]
		delete(counts, int(model_evaluation_cache_pb.LookupResult_HitDeep_case))
		require.Empty(t, counts, "A deep entry refers to advice or values")
	}
	t.Logf("%d deep entries, referring to %d deep entries in total", deepEntries, coveredEntries)
	require.NotZero(t, coveredEntries)
}

// TestDeepEntriesAdoptKeptValues checks that deep entries are derived
// from the values the cache kept. Graphlets and values are written as
// results, meaning that the value written first is kept. A first build
// stores its entries, computing a value of L1 that differs from the
// second build's. The second build does not see those entries until it
// writes L1, at which point the cache reports that it kept the first
// build's value. The second build adopts it, and the keys that consumed
// L1, H and R among them, are evaluated again. Their deep entries are
// written only once the values they consumed are settled, so no entry
// that is reachable from storage holds the second build's value of L1,
// and every content result of the first build is unchanged.
func TestDeepEntriesAdoptKeptValues(t *testing.T) {
	ctx := context.Background()
	const firstValue, secondValue = 0x51000001, 0x52000001
	functions := func(value uint32) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
		f := fanOutEditGraph(0)
		f[fanOutEditL1] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			_, ok := get(1)
			return value, ok
		}
		return f
	}
	overrides := map[uint32]uint32{1: 1, 2: 2}

	h := newRestartTestHarness()
	h.frontier = fanOutTestFrontier
	firstRootValue, _, restartedKeysCount, err := h.buildConcurrently(ctx, functions(firstValue), overrides, fanOutEditR)
	require.NoError(t, err)
	require.Zero(t, restartedKeysCount)
	first := h.getStoredLookupResults(ctx, t, nil)
	firstTags := h.storage.hideTags()

	h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
		if existing, ok := firstTags[keyHash]; ok && existing != reference {
			// L1: the first build stored its entries in
			// the meantime.
			h.storage.restoreTags(firstTags)
		}
		answer()
	}
	rootValue, _, restartedKeysCount, err := h.buildConcurrently(ctx, functions(secondValue), overrides, fanOutEditR)
	require.NoError(t, err)
	require.Equal(t, firstRootValue, rootValue)
	require.NotZero(t, restartedKeysCount)
	require.False(t, h.storage.tagsReachObjectContaining(marshaledCacheTestValue(secondValue)))

	second := h.getStoredLookupResults(ctx, t, nil)
	deepEntries := 0
	for keyHash, result := range first {
		if result.isContentResult() {
			require.Equal(t, result, second[keyHash])
			if result.kind == int(model_evaluation_cache_pb.LookupResult_HitDeep_case) {
				deepEntries++
			}
		}
	}
	require.NotZero(t, deepEntries)
	t.Logf("%d keys evaluated again; %d deep entries of the first build unchanged", restartedKeysCount, deepEntries)
}
