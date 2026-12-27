package graphanalysis

import (
	"maps"
	"slices"

	model_evaluation "bonanza.build/pkg/model/evaluation"
)

// BuildReplayer determines which keys need to be looked up to perform a
// build, if the cache only contains the results of a previous build that
// were stored using a given set of hoisted keys. This makes it possible
// to determine how well such a set performs, without performing any
// actual builds.
//
// Keys without any dependencies are not counted, as these are provided
// as part of the build, or have a constant value. Dependencies on keys
// having constant values are not part of recordings, even though these
// need to be looked up as well. This means that results are too low, but
// they can be compared with each other.
//
// Replaying terminates if graphs contain cycles due to references
// colliding, though results may be slightly inaccurate.
type BuildReplayer struct {
	oldOutcomes *Outcomes

	// For every key, the keys that were hoisted from its graphlet.
	// Reusing the graphlet requires that the values of all of these
	// are unchanged.
	hoistedDependencies map[Key][]Key
	// For every key, the height of its graphlet.
	heights map[Key]uint32
}

// NewBuildReplayer creates a BuildReplayer that assumes that the cache
// contains the provided outcomes. The outcomes may not be modified
// afterwards.
func NewBuildReplayer(oldOutcomes *Outcomes, hoistedKeys *model_evaluation.HoistedKeys) *BuildReplayer {
	br := &BuildReplayer{
		oldOutcomes:         oldOutcomes,
		hoistedDependencies: make(map[Key][]Key, len(oldOutcomes.Keys)),
		heights:             make(map[Key]uint32, len(oldOutcomes.Keys)),
	}

	// Keys that are provided as part of the build are always
	// hoisted.
	isHoisted := func(key Key) bool {
		outcome := oldOutcomes.Keys[key]
		if len(outcome.Dependencies) == 0 {
			return true
		}
		for i, reference := range outcome.KeyReferences {
			if hoistedKeys.Contains(oldOutcomes.KeyReferenceTypes[i], reference) {
				return true
			}
		}
		return false
	}

	heights := br.heights
	visiting := map[Key]struct{}{}
	var visit func(key Key)
	visit = func(key Key) {
		if _, ok := heights[key]; ok {
			return
		}
		visiting[key] = struct{}{}
		layout := model_evaluation.NewGraphletLayout(key, oldOutcomes.Keys[key].Dependencies, &model_evaluation.GraphletLayoutParameters[Key]{
			MustHoist: func(dependency Key) bool {
				// Break cycles by assuming that one of
				// the keys is hoisted.
				_, isCyclic := visiting[dependency]
				return isCyclic || isHoisted(dependency)
			},
			GetHoistedDependencies: func(dependency Key) []Key {
				visit(dependency)
				return br.hoistedDependencies[dependency]
			},
			GetHeight: func(dependency Key) uint32 {
				visit(dependency)
				return heights[dependency]
			},
		})
		br.hoistedDependencies[key] = slices.Sorted(maps.Keys(layout.Hoisted))
		heights[key] = layout.Height
		delete(visiting, key)
	}
	// Process keys in a fixed order, so that cycles are always broken
	// in the same way.
	for _, key := range slices.Sorted(maps.Keys(oldOutcomes.Keys)) {
		visit(key)
	}
	return br
}

// CountLookups returns the number of keys that need to be looked up to
// perform a new build.
//
// To look up a key, the values of the keys that were hoisted from its
// graphlet need to be known. These are therefore looked up as well. If
// any of these changed, the same is done for its direct dependencies, as
// it may still be possible to reuse just the value. If that fails, the
// key is executed, which requires the values of its current
// dependencies.
func (br *BuildReplayer) CountLookups(newOutcomes *Outcomes) int {
	var queue []Key
	queued := map[Key]struct{}{}
	lookUp := func(keys []Key) {
		for _, key := range keys {
			if _, ok := queued[key]; ok {
				continue
			}
			outcome, ok := newOutcomes.Keys[key]
			if !ok {
				outcome = br.oldOutcomes.Keys[key]
			}
			if len(outcome.Dependencies) > 0 {
				queued[key] = struct{}{}
				queue = append(queue, key)
			}
		}
	}

	// Keys may only be part of the old build. As no new value is
	// available for these, they can only be considered to be
	// unchanged if they can be obtained from the cache.
	removedKeysUnchanged := map[Key]bool{}
	var areUnchanged func(keys []Key) bool
	isUnchanged := func(key Key) bool {
		if _, ok := newOutcomes.Keys[key]; ok {
			return isValueUnchanged(br.oldOutcomes, newOutcomes, key)
		}
		oldOutcome := br.oldOutcomes.Keys[key]
		if len(oldOutcome.Dependencies) == 0 {
			return false
		}
		unchanged, ok := removedKeysUnchanged[key]
		if !ok {
			// Prevent infinite recursion in case of cycles.
			removedKeysUnchanged[key] = false
			unchanged = areUnchanged(br.hoistedDependencies[key]) || areUnchanged(oldOutcome.Dependencies)
			removedKeysUnchanged[key] = unchanged
		}
		return unchanged
	}
	areUnchanged = func(keys []Key) bool {
		for _, key := range keys {
			if !isUnchanged(key) {
				return false
			}
		}
		return true
	}

	lookUp(newOutcomes.GetRoots())
	for len(queue) > 0 {
		key := queue[len(queue)-1]
		queue = queue[:len(queue)-1]

		if oldOutcome, ok := br.oldOutcomes.Keys[key]; ok {
			hoistedDependencies := br.hoistedDependencies[key]
			lookUp(hoistedDependencies)
			if areUnchanged(hoistedDependencies) {
				continue
			}
			lookUp(oldOutcome.Dependencies)
			if areUnchanged(oldOutcome.Dependencies) {
				continue
			}
		}
		lookUp(newOutcomes.Keys[key].Dependencies)
	}
	return len(queued)
}

// countMinimumLookups returns the number of keys that need to be looked
// up to perform a new build, regardless of which keys are hoisted. These
// are the keys that were requested, the ones that need to be executed
// again, and the dependencies of the latter, as their values need to be
// known.
func countMinimumLookups(oldOutcomes, newOutcomes *Outcomes) int {
	lookups := map[Key]struct{}{}
	lookUp := func(key Key) {
		if len(newOutcomes.Keys[key].Dependencies) > 0 {
			lookups[key] = struct{}{}
		}
	}
	for _, key := range newOutcomes.GetRoots() {
		lookUp(key)
	}
	for key, newOutcome := range newOutcomes.Keys {
		_, ok := oldOutcomes.Keys[key]
		if !ok || slices.ContainsFunc(newOutcome.Dependencies, func(dependency Key) bool {
			return !isValueUnchanged(oldOutcomes, newOutcomes, dependency)
		}) {
			lookUp(key)
			for _, dependency := range newOutcome.Dependencies {
				lookUp(dependency)
			}
		}
	}
	return len(lookups)
}

// isValueUnchanged returns whether a key that is part of a new build was
// also part of the old one, and had the same value.
func isValueUnchanged(oldOutcomes, newOutcomes *Outcomes, key Key) bool {
	oldOutcome, ok := oldOutcomes.Keys[key]
	return ok && oldOutcome.ValueReference == newOutcomes.Keys[key].ValueReference
}
