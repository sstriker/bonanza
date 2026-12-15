package evaluation_test

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

// PROTOTYPE: step 9 of query-design.md §9 and fanout-design-review.md:
// a build over a graph of the synthetic graph generator, evaluated by a
// single RecursiveComputer ("off"), by a coordinator that never
// escalates ("collapsed"), and with every unit delegated ("force"),
// in-process. The graph is converted by
// tools/fanout_step9/graph_to_bin.py. Keys get a type per tier of
// pkg/model/analysis/frontier.go, so that the frontier of this test
// has the tiers and stop sets of the real one.
//
// Run with:
//
//	bazel test //pkg/model/evaluation:evaluation_test \
//	    --test_env=BONANZA_STEP9_GRAPH=/path/to/graph.bin \
//	    --test_env=BONANZA_STEP9_OUT=/path/to/results.json \
//	    --test_arg=-test.run=TestStep9FanOut --test_timeout=7200

// step9Frontier has the tiers and stop sets of pkg/model/analysis. The
// completion tier is merged into the execution tier, as both have the
// same stop sets, and no tier stops at the completion tier.
var step9Frontier = model_evaluation.NewFrontier([]model_evaluation.FrontierTier{
	{
		Name:     "source",
		KeyTypes: []string{"google.protobuf.DoubleValue"},
	},
	{
		Name:         "repo",
		KeyTypes:     []string{"google.protobuf.FloatValue"},
		DeepStopSets: [][]string{{"source"}},
	},
	{
		Name:         "loading",
		KeyTypes:     []string{"google.protobuf.Int64Value"},
		DeepStopSets: [][]string{{"source", "repo"}},
	},
	{
		Name:         "analysis",
		KeyTypes:     []string{"google.protobuf.UInt64Value"},
		DeepStopSets: [][]string{{"source", "repo", "loading"}},
	},
	{
		Name:         "execution",
		KeyTypes:     []string{"google.protobuf.BytesValue"},
		DeepStopSets: [][]string{{"source", "repo", "loading", "analysis", "execution"}},
	},
	{
		Name:     "top",
		KeyTypes: []string{"google.protobuf.Int32Value"},
		DeepStopSets: [][]string{
			{},
			{"source"},
			{"source", "repo"},
			{"source", "repo", "loading"},
			{"source", "repo", "loading", "analysis", "execution"},
		},
	},
})

// step9TierKeyBases contains the base of the key numbers of each tier
// written by graph_to_bin.py, in the order source, repo, loading,
// analysis, execution, completion, top.
var step9TierKeyBases = [...]uint32{
	cacheTestSourceKeyBase,
	cacheTestRepoKeyBase,
	cacheTestFrontierKeyBase,
	cacheTestDeepFrontierKeyBase,
	cacheTestExecutionKeyBase,
	cacheTestExecutionKeyBase,
	cacheTestTopKeyBase,
}

type step9Graph struct {
	tiers      []int8
	overridden []bool
	indptr     []int64
	indices    []int32
}

func loadStep9Graph(t *testing.T, path string) *step9Graph {
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	var header struct {
		Magic [4]byte
		Keys  uint32
		Edges uint64
	}
	require.NoError(t, binary.Read(f, binary.LittleEndian, &header))
	require.Equal(t, "S9G1", string(header.Magic[:]))
	g := &step9Graph{
		tiers:   make([]int8, header.Keys),
		indptr:  make([]int64, header.Keys+1),
		indices: make([]int32, header.Edges),
	}
	require.NoError(t, binary.Read(f, binary.LittleEndian, g.tiers))
	flags := make([]uint8, header.Keys)
	_, err = io.ReadFull(f, flags)
	require.NoError(t, err)
	g.overridden = make([]bool, header.Keys)
	for i, flag := range flags {
		g.overridden[i] = flag&1 != 0
	}
	require.NoError(t, binary.Read(f, binary.LittleEndian, g.indptr))
	require.NoError(t, binary.Read(f, binary.LittleEndian, g.indices))
	return g
}

// keyNumber returns the number of the test key of a key of the graph.
func (g *step9Graph) keyNumber(i int) uint32 {
	if tier := g.tiers[i]; tier >= 0 {
		return step9TierKeyBases[tier] + uint32(i)
	}
	return uint32(i)
}

// functions returns the evaluation functions of the keys of the graph,
// and the overrides. The value of a key is a hash of its index and the
// values of its dependencies.
func (g *step9Graph) functions() (map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool), map[uint32]uint32) {
	functions := make(map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool), len(g.tiers))
	overrides := map[uint32]uint32{}
	for i := range g.tiers {
		n := g.keyNumber(i)
		if g.overridden[i] {
			overrides[n] = uint32(i)*2654435761 + 1
			continue
		}
		dependencies := make([]uint32, 0, g.indptr[i+1]-g.indptr[i])
		for _, j := range g.indices[g.indptr[i]:g.indptr[i+1]] {
			dependencies = append(dependencies, g.keyNumber(int(j)))
		}
		seed := uint32(i)*2654435761 + 7
		functions[n] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := seed, true
			for _, dependency := range dependencies {
				vDependency, okDependency := get(dependency)
				v = v*31 + vDependency
				ok = ok && okDependency
			}
			return v, ok
		}
	}
	return functions, overrides
}

// step9ModeResult contains what was measured for a mode.
type step9ModeResult struct {
	Mode                         string
	WallSeconds                  float64
	Value                        uint32
	CoordinatorKeys              uint64
	TaskKeyStates                uint64
	ComputeCompletions           int
	ComputeCalls                 int
	DuplicationFactor            float64
	Tasks                        uint64
	TaskRuns                     uint64
	UnitRuns                     uint64
	Mismatches                   int
	Missing                      int
	TagResolves                  int
	TagResolvesFound             int
	TagWrites                    int
	StoredTags                   int
	StoredTagsMissing            int
	StoredTagsExtra              int
	StoredTagsDifferent          int
	UncoveredDeepEntryReferences uint64
	MaximumDeepEntryHeight       int
	PeakHeapAboveStartBytes      uint64
	CoordinatorKeyStateShare     float64
	NoOpTagResolvesFound         int
	NoOpTagResolves              int
	NoOpEvaluations              int

	// SCRATCH
	Breakdown            map[string]uint64
	RunsDone             int
	RunsNeeds            int
	SecondsDone          float64
	SecondsNeeds         float64
	KeysCreatedPerRunP50 uint64
	KeysCreatedPerRunMax uint64
	UnitRunsDone         int
	SessionKeys          []uint64
	SessionsDropped      int
	RetainedHeapBytes    uint64
}

// sampleHeap samples the heap until stopped, returning the peak.
func sampleHeap() func() uint64 {
	var stop atomic.Bool
	var peak uint64
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var m runtime.MemStats
		profiled := false
		for !stop.Load() {
			runtime.ReadMemStats(&m)
			peak = max(peak, m.HeapAlloc)
			if path := os.Getenv("BONANZA_STEP9_HEAP_PROFILE"); path != "" && !profiled && m.HeapAlloc > 3<<30 {
				if f, err := os.Create(path); err == nil {
					pprof.WriteHeapProfile(f)
					f.Close()
				}
				profiled = true
			}
			time.Sleep(200 * time.Millisecond)
		}
	}()
	return func() uint64 {
		stop.Store(true)
		wg.Wait()
		return peak
	}
}

func TestStep9FanOut(t *testing.T) {
	path := os.Getenv("BONANZA_STEP9_GRAPH")
	if path == "" {
		t.Skip("BONANZA_STEP9_GRAPH is not set")
	}
	modes := []string{"off", "collapsed", "force"}
	if v := os.Getenv("BONANZA_STEP9_MODES"); v != "" {
		modes = strings.Split(v, ",")
	}
	ctx := context.Background()
	g := loadStep9Graph(t, path)
	functions, overrides := g.functions()
	root := g.keyNumber(0)
	t.Logf("graph: %d keys, %d edges, %d overridden", len(g.tiers), len(g.indices), len(overrides))

	var results []step9ModeResult
	var expected map[object.LocalReference]model_evaluation.StoredResult
	var expectedTags map[[sha256.Size]byte]storedLookupResult
	var single step9ModeResult
	for _, mode := range modes {
		h := newCacheTestHarness(t)
		h.frontier = step9Frontier
		h.probeName = "probe"
		h.mergeStoredResults = true
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		heapAtStart := m.HeapAlloc
		stopSampling := sampleHeap()
		start := time.Now()

		result := step9ModeResult{Mode: mode}
		var outcome fanOutBuildOutcome
		switch mode {
		case "off":
			h.afterUpload = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
				outcome.storedResults = append(outcome.storedResults, rc.GetStoredResults(ctx))
				outcome.keys = rc.GetStatistics().Keys
				outcome.addStatistics(rc.GetDeepEntryStatistics())
				outcome.breakdown = rc.GetKeyStateBreakdown()
			}
			b := h.startBuild(t, functions, overrides, root)
			require.NoError(t, b.evaluate(ctx))
			outcome.value, _ = b.finish(ctx, t)
			h.afterUpload = nil
			for _, count := range b.computer.evaluations {
				outcome.computeCalls += count
			}
			for _, count := range b.computer.completions {
				outcome.computeCompletions += count
			}
		case "collapsed":
			outcome = h.fanOutBuild(ctx, t, functions, overrides, root, model_evaluation.NewEscalatingFanOutRouter(2), 2, 64)
		case "force":
			outcome = h.fanOutBuild(ctx, t, functions, overrides, root, forceRouter(), 2, 64)
		case "escalate", "escalate-reuse":
			// Collapsed at first; escalates after a given time,
			// after which the coordinator keeps one in two
			// units.
			after, err := time.ParseDuration(os.Getenv("BONANZA_STEP9_ESCALATE_AFTER"))
			require.NoError(t, err)
			router := model_evaluation.NewEscalatingFanOutRouter(2)
			timer := time.AfterFunc(after, func() { router.Escalate("test") })
			if mode == "escalate-reuse" {
				h.reuseMode = "any"
			}
			outcome = h.fanOutBuild(ctx, t, functions, overrides, root, router, 2, 64)
			timer.Stop()
		case "reuse-affine", "reuse-any", "reuse-any-cap":
			h.reuseMode = strings.TrimPrefix(strings.TrimSuffix(mode, "-cap"), "reuse-")
			if strings.HasSuffix(mode, "-cap") {
				v, err := strconv.ParseUint(os.Getenv("BONANZA_STEP9_SESSION_KEYS"), 10, 64)
				require.NoError(t, err)
				h.reuseMaximumSessionKeys = v
			}
			outcome = h.fanOutBuild(ctx, t, functions, overrides, root, forceRouter(), 2, 64)
		default:
			t.Fatalf("unknown mode %#v", mode)
		}
		result.WallSeconds = time.Since(start).Seconds()
		if peak := stopSampling(); peak > heapAtStart {
			result.PeakHeapAboveStartBytes = peak - heapAtStart
		}
		result.Value = outcome.value
		result.Breakdown = outcome.breakdown
		result.SessionKeys = outcome.sessionKeys
		result.SessionsDropped = outcome.sessionsDropped
		result.RetainedHeapBytes = outcome.retainedHeapBytes
		{
			var created []uint64
			for _, run := range outcome.runs {
				created = append(created, run.KeysCreated)
				if run.NeededKeys == 0 {
					result.RunsDone++
					result.SecondsDone += run.Seconds
					result.UnitRunsDone += run.Units
				} else {
					result.RunsNeeds++
					result.SecondsNeeds += run.Seconds
				}
			}
			if len(created) > 0 {
				slices.Sort(created)
				result.KeysCreatedPerRunP50 = created[len(created)/2]
				result.KeysCreatedPerRunMax = created[len(created)-1]
			}
		}
		result.CoordinatorKeys = outcome.keys
		result.TaskKeyStates = outcome.taskKeyStates
		result.ComputeCompletions = outcome.computeCompletions
		result.ComputeCalls = outcome.computeCalls
		result.Tasks = outcome.statistics.Tasks
		result.TaskRuns = outcome.statistics.TaskRuns
		result.UnitRuns = outcome.statistics.UnitRuns
		result.UncoveredDeepEntryReferences = outcome.uncoveredDeepEntryReferences
		result.MaximumDeepEntryHeight = outcome.maximumDeepEntryHeight
		result.CoordinatorKeyStateShare = float64(outcome.keys) / float64(outcome.keys+outcome.taskKeyStates)
		result.TagResolves = h.storage.tagResolves
		result.TagResolvesFound = h.storage.tagResolvesFound
		result.TagWrites = len(h.storage.getWrites())

		storedTags := h.getStoredLookupResults(ctx, t, nil)
		result.StoredTags = len(storedTags)
		if expected == nil {
			expected = outcome.storedResults[len(outcome.storedResults)-1]
			expectedTags = storedTags
			single = result
		} else {
			result.Mismatches, result.Missing = countStoredResultMismatches(expected, outcome.storedResults)
			result.Mismatches += outcome.mergeConflicts
			differences := compareStoredLookupResults(expectedTags, storedTags)
			result.StoredTagsMissing = differences.missing
			result.StoredTagsExtra = differences.extra
			result.StoredTagsDifferent = differences.different
			require.Equal(t, single.Value, result.Value)
		}
		result.DuplicationFactor = float64(result.ComputeCompletions) / float64(single.ComputeCompletions)

		if mode == "off" && os.Getenv("BONANZA_STEP9_NOOP") != "0" {
			// Build again: only the whole-build entry of the
			// root is resolved successfully.
			resolves, resolvesFound := h.storage.tagResolves, h.storage.tagResolvesFound
			h.probeName = "probe-noop"
			_, evaluations := h.build(ctx, t, functions, overrides, root)
			result.NoOpTagResolves = h.storage.tagResolves - resolves
			result.NoOpTagResolvesFound = h.storage.tagResolvesFound - resolvesFound
			result.NoOpEvaluations = len(evaluations)
		}

		t.Logf("%+v", result)
		results = append(results, result)
		outcome = fanOutBuildOutcome{}
		storedTags = nil
		h = nil
		runtime.GC()
	}

	if out := os.Getenv("BONANZA_STEP9_OUT"); out != "" {
		data, err := json.MarshalIndent(results, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(out, data, 0o644))
	}
}
