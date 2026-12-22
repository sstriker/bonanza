package buildersim

import (
	"maps"
	"slices"

	"bonanza.build/pkg/model/evaluation/graphanalysis"
)

// FanOutKeyProperties are the properties of a key that determine how a
// builder evaluates it, which recordings don't contain.
type FanOutKeyProperties struct {
	// The CPU time it takes to compute the value of the key, in
	// seconds.
	Cost float64
	// Whether the key may be handed out to other builders
	// (ConfiguredTarget).
	IsCutPoint bool
	// Whether the key is evaluated with the concurrency used for
	// remote calls (RawActionResult, HTTPFileContents), as opposed
	// to occupying one of the builder's evaluation slots.
	IsRemote bool
}

// FanOutGraph contains the keys of a build that is evaluated by
// FanOutSimulation, indexed densely.
type FanOutGraph struct {
	keys                []graphanalysis.Key
	dependencies        [][]int32
	hoistedDependencies [][]int32
	heights             []uint32
	lookups             []bool
	mustHoist           []bool
	properties          []FanOutKeyProperties
	roots               []int32
	usesGraphlets       bool
}

// NewFanOutGraph prepares a build for simulating fan-out of its
// evaluation.
func NewFanOutGraph(build *Build, getProperties func(key graphanalysis.Key) FanOutKeyProperties) *FanOutGraph {
	keys := slices.Sorted(maps.Keys(build.Outcomes.Keys))
	index := make(map[graphanalysis.Key]int32, len(keys))
	for i, key := range keys {
		index[key] = int32(i)
	}
	// Remove duplicate dependencies, using the generation in which
	// keys were last added.
	addedIn := make([]uint32, len(keys))
	generation := uint32(0)
	toIndices := func(keys []graphanalysis.Key) []int32 {
		generation++
		indices := make([]int32, 0, len(keys))
		for _, key := range keys {
			if i, ok := index[key]; ok && addedIn[i] != generation {
				addedIn[i] = generation
				indices = append(indices, i)
			}
		}
		return indices
	}
	g := &FanOutGraph{
		keys:                keys,
		dependencies:        make([][]int32, len(keys)),
		hoistedDependencies: make([][]int32, len(keys)),
		heights:             make([]uint32, len(keys)),
		lookups:             make([]bool, len(keys)),
		mustHoist:           make([]bool, len(keys)),
		properties:          make([]FanOutKeyProperties, len(keys)),
		usesGraphlets:       build.usesGraphlets(),
	}
	for i, key := range keys {
		g.dependencies[i] = toIndices(build.Outcomes.Keys[key].Dependencies)
		g.hoistedDependencies[i] = toIndices(build.hoistedDependencies[key])
		g.heights[i] = build.heights[key]
		_, g.lookups[i] = build.lookups[key]
		g.mustHoist[i] = build.mustHoist(key)
		g.properties[i] = getProperties(key)
	}
	g.roots = toIndices(build.Outcomes.GetRoots())
	return g
}

// Keys returns the keys of the graph, in the order in which
// FanOutResult.ComputeCounts reports them.
func (g *FanOutGraph) Keys() []graphanalysis.Key {
	return g.keys
}

// Cost returns the CPU time it takes to compute the value of the i-th
// key of Keys().
func (g *FanOutGraph) Cost(i int) float64 {
	return g.properties[i].Cost
}
