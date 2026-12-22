// Package buildersim replays recordings of builds against a model of
// the cache behaviour of bonanza_builder. Unlike
// graphanalysis.BuildReplayer, which deliberately assumes that every
// key of the previous build has cache entries for both its graphlet and
// its value, it follows the policy that builders use to decide which
// entries to write. This makes it possible to estimate how changes to
// that policy, or to the set of hoisted keys, affect the number of
// lookups, the number of sequential lookup rounds and the number of
// entries written, without running a cluster.
//
// FanOutGraph.Simulate() uses the same model of lookups and writes to
// simulate a pool of builders that hand out keys of a cold build to
// each other, measuring time and CPU.
//
// The results are estimates for our own analysis. Training sets of
// hoisted keys does not use this package, as sets should not depend on
// how a cluster configures its builders.
package buildersim

import (
	"maps"
	"slices"

	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
)

// Build contains the outcomes of a build, together with the properties
// of its keys that determine how builders cache them: the layouts of
// their graphlets under a set of hoisted keys, and whether they are
// lookups. A Build may be replayed under any number of cache policies.
type Build struct {
	Outcomes    *graphanalysis.Outcomes
	hoistedKeys *model_evaluation.HoistedKeys

	// For every key, the keys that were hoisted from its graphlet.
	hoistedDependencies map[graphanalysis.Key][]graphanalysis.Key
	// For every key, the height of its graphlet.
	heights map[graphanalysis.Key]uint32
	// Keys at the top level of the results: the requested keys,
	// keys that must be hoisted, and the keys hoisted from their
	// graphlets, transitively.
	topLevel map[graphanalysis.Key]struct{}
	// Keys for which computing the value is trivial.
	lookups map[graphanalysis.Key]struct{}
}

// NewBuild computes the layouts of the graphlets of all keys of a build
// in the same way as builders do. If no set of hoisted keys is provided,
// all dependencies are hoisted, and builders only cache values. isLookup
// decides whether computing the value of a key is trivial; it may be
// nil if no keys are. The outcomes may not be modified afterwards.
func NewBuild(outcomes *graphanalysis.Outcomes, hoistedKeys *model_evaluation.HoistedKeys, isLookup func(outcomes *graphanalysis.Outcomes, key graphanalysis.Key) bool) *Build {
	b := &Build{
		Outcomes:            outcomes,
		hoistedKeys:         hoistedKeys,
		hoistedDependencies: make(map[graphanalysis.Key][]graphanalysis.Key, len(outcomes.Keys)),
		heights:             make(map[graphanalysis.Key]uint32, len(outcomes.Keys)),
		topLevel:            map[graphanalysis.Key]struct{}{},
		lookups:             map[graphanalysis.Key]struct{}{},
	}

	visiting := map[graphanalysis.Key]struct{}{}
	var visit func(key graphanalysis.Key)
	visit = func(key graphanalysis.Key) {
		if _, ok := b.heights[key]; ok {
			return
		}
		visiting[key] = struct{}{}
		layout := model_evaluation.NewGraphletLayout(key, outcomes.Keys[key].Dependencies, &model_evaluation.GraphletLayoutParameters[graphanalysis.Key]{
			MustHoist: func(dependency graphanalysis.Key) bool {
				// Break cycles by assuming that one of
				// the keys is hoisted.
				_, isCyclic := visiting[dependency]
				return isCyclic || b.mustHoist(dependency)
			},
			GetHoistedDependencies: func(dependency graphanalysis.Key) []graphanalysis.Key {
				visit(dependency)
				return b.hoistedDependencies[dependency]
			},
			GetHeight: func(dependency graphanalysis.Key) uint32 {
				visit(dependency)
				return b.heights[dependency]
			},
		})
		b.hoistedDependencies[key] = slices.Sorted(maps.Keys(layout.Hoisted))
		b.heights[key] = layout.Height
		delete(visiting, key)
	}
	// Process keys in a fixed order, so that cycles are always broken
	// in the same way.
	keys := slices.Sorted(maps.Keys(outcomes.Keys))
	for _, key := range keys {
		visit(key)
	}

	if hoistedKeys != nil {
		var addTopLevel func(key graphanalysis.Key)
		addTopLevel = func(key graphanalysis.Key) {
			if _, ok := b.topLevel[key]; !ok {
				b.topLevel[key] = struct{}{}
				for _, dependency := range b.hoistedDependencies[key] {
					addTopLevel(dependency)
				}
			}
		}
		for _, key := range outcomes.GetRoots() {
			addTopLevel(key)
		}
		for _, key := range keys {
			if b.mustHoist(key) {
				addTopLevel(key)
			}
		}
	}

	if isLookup != nil {
		for _, key := range keys {
			if isLookup(outcomes, key) {
				b.lookups[key] = struct{}{}
			}
		}
	}
	return b
}

// WithValues returns a copy of the build in which keys have different
// values. The outcomes must contain the same keys, having the same
// references and dependencies, as the layouts of graphlets and the set
// of lookups are not recomputed.
func (b *Build) WithValues(outcomes *graphanalysis.Outcomes) *Build {
	newBuild := *b
	newBuild.Outcomes = outcomes
	return &newBuild
}

// mustHoist returns whether keys depending on a given key hoist it.
// Keys without any dependencies are provided as part of the build, and
// are always hoisted.
func (b *Build) mustHoist(key graphanalysis.Key) bool {
	outcome := b.Outcomes.Keys[key]
	if len(outcome.Dependencies) == 0 || b.hoistedKeys == nil {
		return true
	}
	for i, reference := range outcome.KeyReferences {
		if b.hoistedKeys.Contains(b.Outcomes.KeyReferenceTypes[i], reference) {
			return true
		}
	}
	return false
}

// usesGraphlets returns whether builders write and look up graphlets,
// which is the case if a set of hoisted keys is provided.
func (b *Build) usesGraphlets() bool {
	return b.hoistedKeys != nil
}

// writesGraphletRegardlessOfFeedback returns whether builders write the
// graphlet of a key of the build if they evaluate it, without having
// observed that the graphlet is needed.
func (b *Build) writesGraphletRegardlessOfFeedback(key graphanalysis.Key, policy *CachePolicy) bool {
	if !b.usesGraphlets() {
		return false
	}
	if _, ok := b.topLevel[key]; ok {
		return true
	}
	return b.heights[key] >= policy.MinimumGraphletHeight
}

// isLookup returns whether builders neither write nor look up the value
// of a key of the build.
func (b *Build) isLookup(key graphanalysis.Key, policy *CachePolicy) bool {
	if !policy.Lookups {
		return false
	}
	_, ok := b.lookups[key]
	return ok
}
