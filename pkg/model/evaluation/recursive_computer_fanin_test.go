package evaluation_test

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestRecursiveComputerFanIn measures how much is uploaded to the cache
// for a fan-in graph that resembles the one in a rule with many
// actions: N per-file keys that each depend on their own input and on
// a shared closure (e.g., the target's ConfiguredTarget), and a root
// that depends on all of them. It only reports statistics, and is
// skipped unless BONANZA_FANIN_N is set.
func TestRecursiveComputerFanIn(t *testing.T) {
	if os.Getenv("BONANZA_FANIN_N") == "" {
		t.Skip("BONANZA_FANIN_N not set")
	}
	n := uint32(0)
	for _, c := range os.Getenv("BONANZA_FANIN_N") {
		n = n*10 + uint32(c-'0')
	}
	const sharedLength = 100
	const (
		keyShared   = 1
		firstInput  = 100000
		firstChain  = 200000
		firstAction = 300000
		firstOutput = 400000
		keyRoot     = 999999
	)

	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){}
	// Shared closure: a chain of keys on top of a shared input.
	for j := uint32(0); j < sharedLength; j++ {
		dependency := uint32(keyShared)
		if j > 0 {
			dependency = firstChain + j - 1
		}
		functions[firstChain+j] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(dependency)
			return v + 1, ok
		}
	}
	for i := uint32(0); i < n; i++ {
		functions[firstAction+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			c, okC := get(firstChain + sharedLength - 1)
			f, okF := get(firstInput + i)
			return c + f, okC && okF
		}
		functions[firstOutput+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			a, ok := get(firstAction + i)
			return a % 7, ok
		}
	}
	functions[keyRoot] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
		sum, ok := uint32(0), true
		for i := uint32(0); i < n; i++ {
			v, okV := get(firstOutput + i)
			sum += v
			ok = ok && okV
		}
		return sum, ok
	}

	overrides := map[uint32]uint32{keyShared: 1}
	for i := uint32(0); i < n; i++ {
		overrides[firstInput+i] = i
	}

	h := newCacheTestHarness(t)
	ctx := context.Background()
	for _, step := range []struct {
		name string
		edit func()
	}{
		{"cold", func() {}},
		{"noop", func() {}},
		{"edit", func() { overrides[firstInput] += 7 }},
		{"noop-after-edit", func() {}},
	} {
		step.edit()
		s := h.storage
		s.lock.Lock()
		s.capturedObjects, s.capturedBytes, s.newObjects, s.newBytes, s.tagUpdates = 0, 0, 0, 0, 0
		s.lock.Unlock()
		start := time.Now()
		_, evaluations := h.build(ctx, t, functions, overrides, keyRoot)
		elapsed := time.Since(start)
		total := 0
		for _, c := range evaluations {
			total += c
		}
		s.lock.Lock()
		t.Logf("%-16s n=%d time=%8.2fs evaluations=%6d objects=%7d (new %7d) bytes=%11d (new %11d) tags=%6d",
			step.name, n, elapsed.Seconds(), total, s.capturedObjects, s.newObjects, s.capturedBytes, s.newBytes, s.tagUpdates)
		s.lock.Unlock()
	}
}
