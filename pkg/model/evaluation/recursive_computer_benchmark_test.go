package evaluation_test

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	model_tag "bonanza.build/pkg/model/tag"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

const (
	benchmarkKeysCount = 1000
	benchmarkKeyO      = 1
	benchmarkFirstKey  = 10
)

// newBenchmarkFunctions returns the functions of a graph of keys that
// all depend on an overridden key. Every key depends on the key at half
// its distance from the first key. If chained is set, every key also
// depends on the previous key, yielding a graph whose longest chain
// contains all keys. Otherwise, the longest chain is logarithmic in the
// number of keys.
func newBenchmarkFunctions(keysCount uint32, chained bool) (map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool), uint32) {
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){}
	for i := range keysCount {
		key := benchmarkFirstKey + i
		functions[key] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(benchmarkKeyO)
			if i > 0 {
				half, okHalf := get(benchmarkFirstKey + (i-1)/2)
				v += half
				ok = ok && okHalf
			}
			if i > 0 && chained {
				previous, okPrevious := get(key - 1)
				v += previous
				ok = ok && okPrevious
			}
			return v + key, ok
		}
	}
	if chained {
		return functions, benchmarkFirstKey + keysCount - 1
	}

	// Add a root key that depends on all leaves of the tree.
	root := benchmarkFirstKey + keysCount
	functions[root] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
		v, ok := uint32(0), true
		for i := keysCount / 2; i < keysCount; i++ {
			leaf, okLeaf := get(benchmarkFirstKey + i)
			v += leaf
			ok = ok && okLeaf
		}
		return v, ok
	}
	return functions, root
}

// BenchmarkRecursiveComputer measures the time and allocations needed
// to perform a build of a graph of keys. Results are reported per
// build of benchmarkKeysCount keys.
func BenchmarkRecursiveComputer(b *testing.B) {
	ctx := context.Background()
	functions, root := newBenchmarkFunctions(benchmarkKeysCount, true)
	wideFunctions, wideRoot := newBenchmarkFunctions(benchmarkKeysCount, false)

	b.Run("Warm", func(b *testing.B) {
		// All keys are obtained from the cache.
		h := newCacheTestHarness(nil)
		_, _, _, err := h.buildConcurrently(ctx, functions, map[uint32]uint32{benchmarkKeyO: 1}, root)
		require.NoError(b, err)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			_, evaluations, _, err := h.buildConcurrently(ctx, functions, map[uint32]uint32{benchmarkKeyO: 1}, root)
			if err != nil {
				b.Fatal(err)
			}
			if len(evaluations) != 0 {
				b.Fatal("Build did not yield cache hits")
			}
		}
	})

	b.Run("Cold", func(b *testing.B) {
		// All keys are computed, as the overridden key has a
		// different value for every build. The cache answers
		// writes immediately.
		h := newCacheTestHarness(nil)
		b.ReportAllocs()
		b.ResetTimer()
		for i := range b.N {
			_, _, _, err := h.buildConcurrently(ctx, functions, map[uint32]uint32{benchmarkKeyO: uint32(i)}, root)
			if err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("ColdWide", func(b *testing.B) {
		// Similar to Cold, except that the longest chain of
		// keys is short.
		h := newCacheTestHarness(nil)
		b.ReportAllocs()
		b.ResetTimer()
		for i := range b.N {
			_, _, _, err := h.buildConcurrently(ctx, wideFunctions, map[uint32]uint32{benchmarkKeyO: uint32(i)}, wideRoot)
			if err != nil {
				b.Fatal(err)
			}
		}
	})
}

// TestRecursiveComputerPublicationLatency checks that holding keys until
// the keys they consumed are settled delays builds by at most the
// latency of answering a write for every key on the longest chain.
func TestRecursiveComputerPublicationLatency(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	ctx := context.Background()
	const chainLength = 20
	const answerDelay = 10 * time.Millisecond
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){}
	for i := range uint32(chainLength) {
		key := benchmarkFirstKey + i
		functions[key] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			if i == 0 {
				return get(benchmarkKeyO)
			}
			return get(key - 1)
		}
	}
	root := uint32(benchmarkFirstKey + chainLength - 1)

	h := newCacheTestHarness(t)
	h.resultTagMode = model_tag.ResultTagModeResult
	h.storage.interceptResultTag = func(keyHash [sha256.Size]byte, reference object.LocalReference, answer func(), done func(model_tag.ResultTagOutcome[object.LocalReference])) {
		time.AfterFunc(answerDelay, answer)
	}
	start := time.Now()
	_, _, _, err := h.buildConcurrently(ctx, functions, map[uint32]uint32{benchmarkKeyO: 1}, root)
	require.NoError(t, err)
	elapsed := time.Since(start)

	// The chain consists of the keys and the probe. Writes of
	// keys on the chain are answered one level after the other.
	require.GreaterOrEqual(t, elapsed, chainLength*answerDelay)
	require.Less(t, elapsed, (chainLength+1)*answerDelay+time.Second)
	t.Logf("Build of a chain of %d keys with writes answered after %s took %s", chainLength, answerDelay, elapsed)
}
