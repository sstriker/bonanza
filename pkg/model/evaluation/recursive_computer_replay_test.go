package evaluation_test

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// replayGraphKey is a key in a build graph that was recorded by
// setting BONANZA_GRAPH_DUMP_DIR on bonanza_builder.
type replayGraphKey struct {
	typeName     string
	isLookup     bool
	isOverride   bool
	fingerprint  uint32
	shape        object.LocalReference
	dependencies []string
}

func readReplayGraph(t *testing.T, path string) map[string]*replayGraphKey {
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	graph := map[string]*replayGraphKey{}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(nil, 64<<20)
	for scanner.Scan() {
		fields := strings.Split(scanner.Text(), " ")
		require.Len(t, fields, 6)
		fingerprint, err := hex.DecodeString(fields[4])
		require.NoError(t, err)
		shape, err := object.SHA256V1ReferenceFormat.NewLocalReference(fingerprint)
		require.NoError(t, err)
		k := &replayGraphKey{
			shape:       shape,
			typeName:    fields[1],
			isLookup:    fields[2] == "1",
			isOverride:  fields[3] == "1",
			fingerprint: binary.BigEndian.Uint32(fingerprint[:4]),
		}
		if fields[5] != "" {
			k.dependencies = strings.Split(fields[5], ",")
		}
		graph[fields[0]] = k
	}
	require.NoError(t, scanner.Err())
	return graph
}

// replayComputer replays a recorded build graph. Keys are identified
// by UInt32Values. It reports the type names and lookup flags of the
// recorded keys, and lets nesting decisions be based on the original
// key references, so that graphlets have the same shape as they had in
// the recorded build.
type replayComputer struct {
	*cacheTestComputer
	info map[object.LocalReference]replayKeyInfo
}

type replayKeyInfo struct {
	typeName string
	shape    *object.LocalReference
}

func (c *replayComputer) PrototypeKeyInfo(keyReference object.LocalReference) (string, *object.LocalReference, bool) {
	info, ok := c.info[keyReference]
	return info.typeName, info.shape, ok
}

// TestRecursiveComputerReplay replays recorded build graphs against
// the in-memory cache, for a number of graphlet strategies. Set
// BONANZA_REPLAY_GRAPHS to a comma separated list of graph dumps. The
// first is built cold, the others are built in sequence as edits, and
// the last one is built once more as a no-op build.
func TestRecursiveComputerReplay(t *testing.T) {
	paths := os.Getenv("BONANZA_REPLAY_GRAPHS")
	if paths == "" {
		t.Skip("BONANZA_REPLAY_GRAPHS not set")
	}
	var graphs []map[string]*replayGraphKey
	for _, path := range strings.Split(paths, ",") {
		graphs = append(graphs, readReplayGraph(t, path))
	}

	// Assign a number to every key that occurs in any of the graphs.
	indices := map[string]uint32{}
	var infos []map[object.LocalReference]replayKeyInfo
	for _, graph := range graphs {
		// The shape of a value differs between builds, so keep
		// separate information for every graph.
		info := map[object.LocalReference]replayKeyInfo{}
		infos = append(infos, info)
		for reference := range graph {
			if _, ok := indices[reference]; !ok {
				indices[reference] = uint32(len(indices) + 1)
			}
		}
		for reference, k := range graph {
			info[cacheTestKeyReference(indices[reference])] = replayKeyInfo{
				typeName: k.typeName,
				shape:    &k.shape,
			}
		}
	}
	for _, graph := range graphs[:0] {
		for reference, k := range graph {
			if _, ok := indices[reference]; ok {
				continue
			}
			index := uint32(len(indices) + 1)
			indices[reference] = index
			orderingKey, err := hex.DecodeString(reference)
			require.NoError(t, err)
			_, _, _ = index, orderingKey, k
		}
	}
	const rootIndex = 0

	type scenario struct {
		functions map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool)
		overrides map[uint32]uint32
	}
	var scenarios []scenario
	for _, graph := range graphs {
		sc := scenario{
			functions: map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){},
			overrides: map[uint32]uint32{},
		}
		hasParent := map[string]bool{}
		for _, k := range graph {
			for _, dep := range k.dependencies {
				hasParent[dep] = true
			}
		}
		var roots []uint32
		for reference, k := range graph {
			if k.isOverride {
				sc.overrides[indices[reference]] = k.fingerprint
				continue
			}
			var dependencies []uint32
			for _, dep := range k.dependencies {
				if _, ok := graph[dep]; ok {
					dependencies = append(dependencies, indices[dep])
				}
			}
			fingerprint := k.fingerprint
			sc.functions[indices[reference]] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
				ok := true
				for _, dep := range dependencies {
					if _, okDep := get(dep); !okDep {
						ok = false
					}
				}
				return fingerprint, ok
			}
			if !hasParent[reference] {
				roots = append(roots, indices[reference])
			}
		}
		// Let a synthetic root depend on all keys that have no
		// parents, so that a single key can be requested.
		sc.functions[rootIndex] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			sum, ok := uint32(0), true
			for _, root := range roots {
				v, okV := get(root)
				sum += v
				ok = ok && okV
			}
			return sum, ok
		}
		scenarios = append(scenarios, sc)
	}

	steps := []struct {
		name     string
		scenario int
	}{{"cold", 0}}
	for i := 1; i < len(scenarios); i++ {
		steps = append(steps, struct {
			name     string
			scenario int
		}{fmt.Sprintf("edit%d", i), i})
	}
	steps = append(steps, struct {
		name     string
		scenario int
	}{"noop", len(scenarios) - 1})

	variants := []struct {
		name                            string
		maximumHoistedDependenciesCount int
		maximumNestedClosureSize        int
		alwaysHoistTypes                []string
	}{
		{name: "H-max64-c1", maximumHoistedDependenciesCount: 64, maximumNestedClosureSize: 1},
		{name: "H-max64-c2", maximumHoistedDependenciesCount: 64, maximumNestedClosureSize: 2},
		{name: "H-max64-c4", maximumHoistedDependenciesCount: 64, maximumNestedClosureSize: 4},
		{name: "H-max64-c16", maximumHoistedDependenciesCount: 64, maximumNestedClosureSize: 16},
		{name: "H-max64-noPackage", maximumHoistedDependenciesCount: 64, alwaysHoistTypes: []string{"bonanza.model.analysis.Package.Key"}},
		{name: "H-max0", maximumHoistedDependenciesCount: 0},
		{name: "H-max1", maximumHoistedDependenciesCount: 1},
		{name: "H-max4", maximumHoistedDependenciesCount: 4},
		{name: "H-max16", maximumHoistedDependenciesCount: 16},
		{name: "H-max64", maximumHoistedDependenciesCount: 64},
		{name: "H-max256", maximumHoistedDependenciesCount: 256},
		{name: "H-max1024", maximumHoistedDependenciesCount: 1024},
		{name: "H-maxinf", maximumHoistedDependenciesCount: math.MaxInt},
	}
	if only := os.Getenv("BONANZA_REPLAY_VARIANTS"); only != "" {
		filtered := variants[:0]
		for _, v := range variants {
			if strings.Contains(","+only+",", ","+v.name+",") {
				filtered = append(filtered, v)
			}
		}
		variants = filtered
	}

	ctx := context.Background()
	for _, variant := range variants {
		h := newCacheTestHarness(t)
		h.maximumHoistedDependenciesCount = variant.maximumHoistedDependenciesCount
		model_evaluation.SetPrototypeNesting(variant.maximumNestedClosureSize, variant.alwaysHoistTypes)
		for _, step := range steps {
			sc := scenarios[step.scenario]
			s := h.storage
			s.lock.Lock()
			s.capturedObjects, s.capturedBytes, s.newObjects, s.newBytes, s.tagUpdates = 0, 0, 0, 0, 0
			s.objectReads, s.objectReadBytes, s.tagResolves = 0, 0, 0
			s.lock.Unlock()

			start := time.Now()
			computer := &replayComputer{
				cacheTestComputer: &cacheTestComputer{
					functions:   sc.functions,
					root:        rootIndex,
					evaluations: map[uint32]int{},
				},
				info: infos[step.scenario],
			}
			total := h.buildReplay(ctx, t, computer, sc.overrides)
			elapsed := time.Since(start)

			if os.Getenv("BONANZA_REPLAY_PERTYPE") != "" {
				perType, _ := recursiveComputerStatistics(h)
				t.Log(perType)
			}
			s.lock.Lock()
			t.Logf("REPLAY %-16s %-6s time=%6.1fs %s | reads=%d read_bytes=%d new_objects=%d new_bytes=%d",
				variant.name, step.name, elapsed.Seconds(), total, s.objectReads, s.objectReadBytes, s.newObjects, s.newBytes)
			s.lock.Unlock()
		}
	}
}

// buildReplay is like build(), but uses a replayComputer, and returns
// the totals of the statistics gathered by RecursiveComputer.
func (h *cacheTestHarness) buildReplay(ctx context.Context, t *testing.T, computer *replayComputer, overrides map[uint32]uint32) string {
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
	require.NoError(t, program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		queues.ProcessAllEvaluatableKeys(dependenciesGroup, recursiveComputer)
		return recursiveComputer.WaitForEvaluation(ctx, probeKeyState)
	}))
	recursiveComputer.GracefullyStopUploading()
	for {
		shouldContinue, err := recursiveComputer.ProcessNextUploadableKey(ctx)
		require.NoError(t, err)
		if !shouldContinue {
			break
		}
	}
	perType, total := recursiveComputer.PrototypeStatistics()
	h.lastPerType = perType
	return total
}

func recursiveComputerStatistics(h *cacheTestHarness) (string, string) {
	return h.lastPerType, ""
}
