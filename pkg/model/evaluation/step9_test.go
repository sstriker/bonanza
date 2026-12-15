package evaluation_test

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"runtime"
	"runtime/metrics"
	"runtime/pprof"
	"slices"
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
	BuilderHeap                  *step9BuilderHeap                         `json:",omitempty"`
	Sessions                     *model_evaluation.FanOutSessionStatistics `json:",omitempty"`
	RestartedKeys                uint64
}

// step9BuilderHeap contains the live heap of each builder of a build,
// as measured by builderHeapRecorder. All sizes are in bytes.
type step9BuilderHeap struct {
	// The live heap at the start of the build, consisting of the
	// graph and the evaluation functions.
	HarnessBaseline uint64
	// The live heap of the coordinator, or of the single builder,
	// when the build completed: the RecursiveComputer and, if
	// evaluation was fanned out, the FanOutCoordinator.
	CoordinatorAtEnd uint64
	// The largest live heap of the coordinator while tasks ran,
	// estimated as the live heap between tasks, minus the harness
	// baseline and the size of the objects in storage at the time.
	CoordinatorPeakEstimate uint64
	// The live heap of the RecursiveComputer of every task when
	// it completed.
	TaskRuns            int
	TaskMaximum         uint64
	TaskMedian          uint64
	TaskP90             uint64
	TaskKeyStatesAtMax  uint64
	TaskKeyStatesMax    uint64
	TaskBytesPerKeyMean float64
	// The size of what the in-memory storage held when the build
	// completed, which a real builder doesn't hold.
	Storage        uint64
	StorageObjects int
	StorageTags    int
	// With sessions: the live heap that was freed when the
	// sessions were closed at the end of the build, the key states
	// they held, and the ratio of both.
	SessionsAtClose         uint64
	SessionKeyStatesAtClose uint64
	SessionBytesPerKey      float64
}

// liveHeap forces a garbage collection, returning the live heap.
func liveHeap() uint64 {
	runtime.GC()
	sample := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	metrics.Read(sample)
	return sample[0].Value.Uint64()
}

// builderHeapRecorder measures the live heap of each builder of a
// build whose evaluation is fanned out in-process, with tasks run one
// at a time. A garbage collection is forced when a task starts, and
// when it completes while its RecursiveComputer is still referenced.
// A RecursiveComputer only releases key states when it is released
// itself, so the live heap of a task is largest when it completes. It
// is the live heap at that point, minus the live heap when the next
// task starts, after the RecursiveComputer of the task is released.
// Objects the task wrote to storage are part of both.
type builderHeapRecorder struct {
	storage *cacheTestStorage
	result  step9BuilderHeap

	lock              sync.Mutex
	pending           bool
	pendingLive       uint64
	pendingKeys       uint64
	coordinatorLive   uint64
	sessionsLive      uint64
	tasks             []uint64
	taskKeys          []uint64
	betweenTasks      []uint64
	betweenTasksCount []int
}

func newBuilderHeapRecorder(storage *cacheTestStorage) *builderHeapRecorder {
	r := &builderHeapRecorder{storage: storage}
	r.result.HarnessBaseline = liveHeap()
	return r
}

func (r *builderHeapRecorder) storageObjects() int {
	r.storage.lock.Lock()
	defer r.storage.lock.Unlock()
	return len(r.storage.objects)
}

func (r *builderHeapRecorder) completePendingLocked(live uint64) {
	if r.pending {
		if r.pendingLive > live {
			r.tasks = append(r.tasks, r.pendingLive-live)
			r.taskKeys = append(r.taskKeys, r.pendingKeys)
		}
		r.pending = false
	}
}

func (r *builderHeapRecorder) taskStarting() {
	r.lock.Lock()
	defer r.lock.Unlock()
	live := liveHeap()
	r.completePendingLocked(live)
	r.betweenTasks = append(r.betweenTasks, live)
	r.betweenTasksCount = append(r.betweenTasksCount, r.storageObjects())
}

func (r *builderHeapRecorder) taskCompleted(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.pendingLive = liveHeap()
	r.pendingKeys = rc.GetStatistics().Keys
	r.pending = true
}

// coordinatorCompleted is called when the build completes, while the
// RecursiveComputer of the coordinator, or of the single builder, is
// still referenced.
func (r *builderHeapRecorder) coordinatorCompleted() {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.coordinatorLive = liveHeap()
	if path := os.Getenv("BONANZA_STEP9_COORDINATOR_HEAP_PROFILE"); path != "" {
		if f, err := os.Create(path); err == nil {
			pprof.WriteHeapProfile(f)
			f.Close()
		}
	}
}

// sessionsClosing is called before the sessions of a build are
// closed, and sessionsClosed afterwards, with the number of key states
// they held.
func (r *builderHeapRecorder) sessionsClosing() {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.sessionsLive = liveHeap()
}

func (r *builderHeapRecorder) sessionsClosed(keyStates uint64) {
	r.lock.Lock()
	defer r.lock.Unlock()
	if live := liveHeap(); r.sessionsLive > live {
		r.result.SessionsAtClose = r.sessionsLive - live
	}
	r.result.SessionKeyStatesAtClose = keyStates
	if keyStates > 0 {
		r.result.SessionBytesPerKey = float64(r.result.SessionsAtClose) / float64(keyStates)
	}
}

// finish is called once the builders are released, but storage is
// still referenced.
func (r *builderHeapRecorder) finish() {
	r.lock.Lock()
	defer r.lock.Unlock()
	live := liveHeap()
	r.completePendingLocked(live)
	if r.coordinatorLive > live {
		r.result.CoordinatorAtEnd = r.coordinatorLive - live
	}
}

// measureStorage releases what storage holds, and computes the
// statistics. It must be called last.
func (r *builderHeapRecorder) measureStorage() *step9BuilderHeap {
	r.storage.lock.Lock()
	r.result.StorageObjects = len(r.storage.objects)
	r.result.StorageTags = len(r.storage.tags)
	r.storage.lock.Unlock()
	before := liveHeap()
	r.storage.lock.Lock()
	r.storage.objects = nil
	r.storage.tags = nil
	r.storage.resultTags = nil
	r.storage.writes = nil
	r.storage.resolvedTags = nil
	r.storage.keyedDecodingParameters = nil
	r.storage.lock.Unlock()
	if after := liveHeap(); before > after {
		r.result.Storage = before - after
	}

	if objects := r.result.StorageObjects; objects > 0 {
		bytesPerObject := float64(r.result.Storage) / float64(objects)
		for i, live := range r.betweenTasks {
			estimate := float64(live) - float64(r.result.HarnessBaseline) - bytesPerObject*float64(r.betweenTasksCount[i])
			if estimate > float64(r.result.CoordinatorPeakEstimate) {
				r.result.CoordinatorPeakEstimate = uint64(estimate)
			}
		}
	}
	r.result.TaskRuns = len(r.tasks)
	if len(r.tasks) > 0 {
		var totalBytes, totalKeys uint64
		for i, bytes := range r.tasks {
			totalBytes += bytes
			totalKeys += r.taskKeys[i]
			if bytes > r.result.TaskMaximum {
				r.result.TaskMaximum = bytes
				r.result.TaskKeyStatesAtMax = r.taskKeys[i]
			}
			r.result.TaskKeyStatesMax = max(r.result.TaskKeyStatesMax, r.taskKeys[i])
		}
		if totalKeys > 0 {
			r.result.TaskBytesPerKeyMean = float64(totalBytes) / float64(totalKeys)
		}
		sorted := slices.Clone(r.tasks)
		slices.Sort(sorted)
		r.result.TaskMedian = sorted[len(sorted)/2]
		r.result.TaskP90 = sorted[len(sorted)*9/10]
	}
	return &r.result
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

		// A mode consists of a base mode, followed by options:
		// "sessions" performs task runs in evaluation sessions,
		// "budget50" limits sessions to half of the keys of the
		// graph, "drop10" drops a session after every tenth run,
		// and "heap" measures the heap of each builder.
		components := strings.Split(mode, "-")
		baseMode, options := components[0], components[1:]
		h.fanOutSessions = slices.Contains(options, "sessions")
		if slices.Contains(options, "budget50") {
			h.maximumSessionKeys = uint64(len(g.tiers)) / 2
		}
		if slices.Contains(options, "drop10") {
			h.dropSessionsEvery = 10
		}
		var heapRecorder *builderHeapRecorder
		if slices.Contains(options, "heap") || (mode == "off" && os.Getenv("BONANZA_STEP9_BUILDER_HEAP") != "") {
			heapRecorder = newBuilderHeapRecorder(h.storage)
			h.builderHeap = heapRecorder
		}
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		heapAtStart := m.HeapAlloc
		stopSampling := sampleHeap()
		start := time.Now()

		result := step9ModeResult{Mode: mode}
		var outcome fanOutBuildOutcome
		switch baseMode {
		case "off":
			h.afterUpload = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
				if heapRecorder != nil {
					heapRecorder.coordinatorCompleted()
				}
				outcome.storedResults = append(outcome.storedResults, rc.GetStoredResults(ctx))
				outcome.keys = rc.GetStatistics().Keys
				outcome.addStatistics(rc.GetDeepEntryStatistics())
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
			concurrency := 2
			if heapRecorder != nil && !h.fanOutSessions {
				// Tasks are run one at a time, so that
				// the heap of each builder can be
				// measured. What builders stored is not
				// compared.
				h.skipStoredResults = true
				concurrency = 1
			}
			outcome = h.fanOutBuild(ctx, t, functions, overrides, root, forceRouter(), concurrency, 64)
		case "escalated5s":
			// Collapsed mode, escalating after five seconds.
			router := model_evaluation.NewEscalatingFanOutRouter(2)
			timer := time.AfterFunc(5*time.Second, func() { router.Escalate("test") })
			outcome = h.fanOutBuild(ctx, t, functions, overrides, root, router, 2, 64)
			timer.Stop()
		default:
			t.Fatalf("unknown mode %#v", mode)
		}
		result.WallSeconds = time.Since(start).Seconds()
		if heapRecorder != nil {
			heapRecorder.finish()
		}
		if peak := stopSampling(); peak > heapAtStart {
			result.PeakHeapAboveStartBytes = peak - heapAtStart
		}
		if h.fanOutSessions {
			sessionStatistics := outcome.sessionStatistics
			result.Sessions = &sessionStatistics
		}
		result.RestartedKeys = outcome.restartedKeys
		result.Value = outcome.value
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
		if h.skipStoredResults {
			require.Equal(t, single.Value, result.Value)
		} else if expected == nil {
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

		if mode == "off" {
			// Build again: only the whole-build entry of the
			// root is resolved successfully.
			resolves, resolvesFound := h.storage.tagResolves, h.storage.tagResolvesFound
			h.probeName = "probe-noop"
			_, evaluations := h.build(ctx, t, functions, overrides, root)
			result.NoOpTagResolves = h.storage.tagResolves - resolves
			result.NoOpTagResolvesFound = h.storage.tagResolvesFound - resolvesFound
			result.NoOpEvaluations = len(evaluations)
		}

		if heapRecorder != nil {
			h.builderHeap = nil
			result.BuilderHeap = heapRecorder.measureStorage()
			t.Logf("builder heap: %+v", *result.BuilderHeap)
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
