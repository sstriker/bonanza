package graphanalysis

import (
	"cmp"
	"context"
	"maps"
	"math/bits"
	"slices"

	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// minimumScore is the number of lookups that hoisting a key needs to
// save during every build on average. As every key that is hoisted causes
// builds to perform an additional lookup, there is little benefit to
// hoisting ones that save fewer. The value was determined experimentally.
// It is less than one, as failing to hoist a single key may prevent many
// others from being reused.
const minimumScore = 0.5

// minimumPredictedScore is the score that keys need to have to be
// hoisted, if they have not been observed to absorb any changes. Their
// scores assume that no other keys need to be hoisted to obtain the
// benefits, and are therefore too optimistic. Most
// keys that depend on ones that change never absorb any of them. Without
// a minimum, these would take up all of the available space.
const minimumPredictedScore = 100

// maximumSavedLookupsRounds is the number of times getSavedLookups()
// divides lookups among the keys that absorbed a change. Each round
// visits every distinct set of absorbers once, which costs no more than
// the single round that visits every key. Rounds beyond the second only
// matter if keys start saving sufficient lookups due to ones that were
// found during the round before it, which is rare. Limiting the number
// of rounds ensures a change can't take arbitrarily long to observe.
const maximumSavedLookupsRounds = 4

// trainedClassCounts keeps track of what happened to the keys belonging
// to an equivalence class when one of their dependencies changed.
type trainedClassCounts struct {
	// The number of builds during which one or more keys were
	// executed again.
	executedBuilds int

	// The number of times keys were executed again, or yielded a
	// different value when doing so. Compared to the counters above,
	// multiple keys may be counted during the same build.
	executedKeys int
	changedKeys  int
}

// HoistedKeysTrainer determines which keys should be hoisted, based on
// the outcomes of a series of successive builds.
//
// If a dependency of a key changes, the key needs to be executed again.
// If this yields the same value as before, the key absorbed the change.
// It is worth hoisting such keys. If they were nested, the graphlets of
// all keys that transitively depend on them could not be reused, even
// though none of those are affected by the change.
//
// Keys that absorbed changes before are likely to do so again. As keys
// may also absorb a change for the first time, ones that depend on keys
// that changed before are considered as well.
//
// The trainer has no knowledge of what keys represent. All it has access
// to is the shape of the build graph, whether values are the same, and
// which keys belong to the same equivalence classes.
type HoistedKeysTrainer struct {
	keyReferenceType model_evaluation_pb.KeyReferenceType

	// The most recent outcomes that were observed. Only these need to
	// be retained, as builds are only compared with the one
	// preceding them.
	lastOutcomes *Outcomes

	// The index in Outcome.KeyReferences that corresponds to
	// keyReferenceType.
	classIndex int
	// The number of pairs of builds that were compared.
	changesCount int
	// Counts of classes at classIndex, and all of the ones that are
	// coarser. The latter are used to make predictions about classes
	// for which few observations are available.
	classes []map[uint64]*trainedClassCounts
	// For classes at classIndex containing keys that absorbed
	// changes, the total number of lookups that would have been
	// saved if they had been hoisted.
	savedLookups map[uint64]float64
}

// NewHoistedKeysTrainer creates a trainer that has not observed any
// builds. The type determines which references are used to identify the
// keys that should be hoisted. Using one that is not affected by changes
// to the source code causes results to remain usable for longer.
func NewHoistedKeysTrainer(keyReferenceType model_evaluation_pb.KeyReferenceType) *HoistedKeysTrainer {
	return &HoistedKeysTrainer{
		keyReferenceType: keyReferenceType,
		savedLookups:     map[uint64]float64{},
	}
}

// Observe the outcomes of a build. Builds need to be provided in the
// order in which they were performed. The outcomes may not be modified
// afterwards.
func (t *HoistedKeysTrainer) Observe(newOutcomes *Outcomes) error {
	oldOutcomes := t.lastOutcomes
	if oldOutcomes == nil {
		t.classIndex = slices.Index(newOutcomes.KeyReferenceTypes, t.keyReferenceType)
		if t.classIndex < 0 {
			return status.Errorf(codes.InvalidArgument, "Outcomes do not contain key references of type %s", t.keyReferenceType)
		}
		for range newOutcomes.KeyReferenceTypes[t.classIndex:] {
			t.classes = append(t.classes, map[uint64]*trainedClassCounts{})
		}
		t.lastOutcomes = newOutcomes
		return nil
	}
	if !slices.Equal(oldOutcomes.KeyReferenceTypes, newOutcomes.KeyReferenceTypes) {
		return status.Errorf(codes.InvalidArgument, "Outcomes contain key references of types %s, while those of preceding builds contain types %s", newOutcomes.KeyReferenceTypes, oldOutcomes.KeyReferenceTypes)
	}

	isUnchanged := func(key Key) bool {
		return isValueUnchanged(oldOutcomes, newOutcomes, key)
	}
	executedClasses := map[uint64]struct{}{}
	executedKeys := map[Key]struct{}{}
	var absorbers []Key
	for key, newOutcome := range newOutcomes.Keys {
		// Keys without dependencies are provided as part of the
		// build, or have a constant value. Keys that were not
		// part of the previous build could not have been
		// obtained from the cache, regardless of what is
		// hoisted.
		if _, ok := oldOutcomes.Keys[key]; !ok || len(newOutcome.Dependencies) == 0 {
			continue
		}
		// Also consider keys to be executed if just their value
		// changed. This happens if it is not reproducible.
		changed := !isUnchanged(key)
		if !changed && !slices.ContainsFunc(newOutcome.Dependencies, func(dependency Key) bool {
			return !isUnchanged(dependency)
		}) {
			continue
		}

		for i, reference := range newOutcome.KeyReferences[t.classIndex:] {
			counts, ok := t.classes[i][reference]
			if !ok {
				counts = &trainedClassCounts{}
				t.classes[i][reference] = counts
			}
			counts.executedKeys++
			if changed {
				counts.changedKeys++
			}
		}
		executedClasses[newOutcome.KeyReferences[t.classIndex]] = struct{}{}
		executedKeys[key] = struct{}{}
		if !changed {
			absorbers = append(absorbers, key)
		}
	}
	for reference := range executedClasses {
		t.classes[0][reference].executedBuilds++
	}
	slices.Sort(absorbers)
	for i, savedLookups := range getSavedLookups(oldOutcomes, newOutcomes, executedKeys, absorbers) {
		t.savedLookups[newOutcomes.Keys[absorbers[i]].KeyReferences[t.classIndex]] += savedLookups
	}
	t.changesCount++
	t.lastOutcomes = newOutcomes
	return nil
}

// getSavedLookups returns for each of the keys that absorbed a change how
// many lookups would have been saved if it had been hoisted.
//
// The graphlet of a key that is not affected by a change can only be
// reused if all keys below it that absorbed the change are hoisted.
// Hoisting just some of them yields no benefit. The lookup that is saved
// by being able to reuse the graphlet is therefore divided evenly among
// them. Without this, changes that are absorbed by many keys would cause
// all of those to be preferred over the few keys that are needed to deal
// with another change.
//
// Dividing evenly undervalues keys that share the graphlets above them
// with keys that are worth hoisting regardless. For example, every
// source file of a package may be absorbed by a key of its own, while
// the actions that consume these files also depend on a handful of keys
// belonging to the toolchain that absorb the same change. The latter
// save many lookups each, as all actions depend on them. The former
// only receive a small fraction of the lookups of their own actions,
// even though hoisting them is all that is still needed to reuse those.
//
// Lookups are therefore divided in rounds. Keys that save at least
// minimumScore lookups keep what they were given, and are assumed to be
// hoisted. The lookups of graphlets that could then be reused are
// divided among the keys that remain. This is repeated until a round
// yields no further keys, up to maximumSavedLookupsRounds times.
func getSavedLookups(oldOutcomes, newOutcomes *Outcomes, executedKeys map[Key]struct{}, absorbers []Key) []float64 {
	absorberIndices := make(map[Key]int, len(absorbers))
	for i, key := range absorbers {
		absorberIndices[key] = i
	}

	// Compute the sets of absorbers that prevent graphlets from being
	// reused, stored as bitmaps. Absorbers that are only reachable
	// through other ones are not included, as hoisting the latter
	// suffices. Only keys that are not affected by the change need to
	// be considered, as these never depend on ones that changed.
	blockingAbsorbers := map[Key][]uint64{}
	var getBlockingAbsorbers func(key Key) []uint64
	getBlockingAbsorbers = func(key Key) []uint64 {
		if bitmap, ok := blockingAbsorbers[key]; ok {
			return bitmap
		}
		// Prevent infinite recursion in case of cycles.
		blockingAbsorbers[key] = nil

		// Many keys have the same set as one of their
		// dependencies. Only create a new one if needed.
		var bitmap []uint64
		isShared := false
		makeUnshared := func() {
			if bitmap == nil {
				bitmap = make([]uint64, (len(absorbers)+63)/64)
			} else if isShared {
				bitmap = slices.Clone(bitmap)
			}
			isShared = false
		}
		for _, dependency := range newOutcomes.Keys[key].Dependencies {
			if i, ok := absorberIndices[dependency]; ok {
				makeUnshared()
				bitmap[i/64] |= 1 << (i % 64)
			} else if dependencyBitmap := getBlockingAbsorbers(dependency); dependencyBitmap != nil {
				if bitmap == nil {
					bitmap = dependencyBitmap
					isShared = true
				} else if &bitmap[0] != &dependencyBitmap[0] {
					makeUnshared()
					for i, word := range dependencyBitmap {
						bitmap[i] |= word
					}
				}
			}
		}
		blockingAbsorbers[key] = bitmap
		return bitmap
	}

	// Gather the sets of all keys that are not affected by the
	// change. As many of them are shared, only store each of them
	// once, together with the number of keys using it. Process keys in
	// a fixed order, so that rounding errors don't cause results to
	// differ.
	type blockedGraphlets struct {
		absorbers []uint64
		count     float64
	}
	var blocked []blockedGraphlets
	blockedIndices := map[*uint64]int{}
	for _, key := range slices.Sorted(maps.Keys(newOutcomes.Keys)) {
		if _, ok := oldOutcomes.Keys[key]; !ok {
			continue
		}
		if _, ok := executedKeys[key]; ok {
			continue
		}
		bitmap := getBlockingAbsorbers(key)
		if bitmap == nil {
			continue
		}
		if index, ok := blockedIndices[&bitmap[0]]; ok {
			blocked[index].count++
		} else {
			blockedIndices[&bitmap[0]] = len(blocked)
			blocked = append(blocked, blockedGraphlets{
				absorbers: bitmap,
				count:     1,
			})
		}
	}

	savedLookups := make([]float64, len(absorbers))
	roundSavedLookups := make([]float64, len(absorbers))
	assumedHoisted := make([]uint64, (len(absorbers)+63)/64)
	for round := 1; ; round++ {
		// Divide the lookups among absorbers that are not
		// assumed to be hoisted.
		clear(roundSavedLookups)
		for _, b := range blocked {
			count := 0
			for i, word := range b.absorbers {
				count += bits.OnesCount64(word &^ assumedHoisted[i])
			}
			for i, word := range b.absorbers {
				for word &^= assumedHoisted[i]; word != 0; word &= word - 1 {
					roundSavedLookups[i*64+bits.TrailingZeros64(word)] += b.count / float64(count)
				}
			}
		}

		// Absorbers that save sufficient lookups keep them. All
		// others may still save more during the next round.
		progress := false
		for i, roundSavedLookup := range roundSavedLookups {
			if assumedHoisted[i/64]&(1<<(i%64)) == 0 {
				savedLookups[i] = roundSavedLookup
				if roundSavedLookup >= minimumScore {
					assumedHoisted[i/64] |= 1 << (i % 64)
					progress = true
				}
			}
		}
		if !progress || round == maximumSavedLookupsRounds {
			return savedLookups
		}
	}
}

// getChangeProbability estimates the probability that a key yields a
// different value if it is executed again. The fewer observations are
// available for the class to which the key belongs, the more it is based
// on those of coarser classes. If there are none at all, false is
// returned.
func (t *HoistedKeysTrainer) getChangeProbability(outcome *Outcome) (float64, bool) {
	probability, weight := 0.0, 0.0
	for i := len(t.classes) - 1; i >= 0; i-- {
		if counts, ok := t.classes[i][outcome.KeyReferences[t.classIndex+i]]; ok {
			probability = (float64(counts.changedKeys) + probability*weight) / (float64(counts.executedKeys) + weight)
			weight = 1
		}
	}
	return probability, weight > 0
}

// hoistingCandidate is an equivalence class of keys that may be hoisted.
type hoistingCandidate struct {
	reference uint64
	// The number of keys belonging to the class.
	keysCount int
	// The number of lookups that hoisting is expected to save during
	// every build, divided by the number of keys that are hoisted.
	score float64
}

// GetHoistedKeys returns the keys that should be hoisted during
// subsequent builds.
//
// Every key that is hoisted needs to be looked up, even by builds
// without any changes. Keys are therefore only returned if the number of
// lookups that is saved by hoisting them is sufficiently high. For keys
// that absorbed changes before, this is the average across all builds.
// For other keys, it is the probability of the key absorbing a change
// during a build, multiplied by the number of keys that transitively
// depend on it.
//
// The number of keys is also limited, in which case the ones that save
// the most lookups are preferred. The limit applies to the number of keys
// that would be hoisted in the last build that was observed, as opposed
// to the number of references that are returned. Keys that are not part
// of the last build are not returned.
func (t *HoistedKeysTrainer) GetHoistedKeys(ctx context.Context, maximumHoistedKeysCount int) (*model_evaluation.HoistedKeys, error) {
	if t.changesCount == 0 {
		return nil, status.Error(codes.InvalidArgument, "The outcomes of at least two builds need to be observed")
	}

	graph, err := newDependentsGraph(t.lastOutcomes)
	if err != nil {
		return nil, err
	}

	// Keys that are part of the last build by class. Don't include
	// ones without any dependencies, as those are always hoisted, or
	// have a constant value.
	classIndices := map[uint64][]int{}
	for index, key := range graph.keys {
		if outcome := t.lastOutcomes.Keys[key]; len(outcome.Dependencies) > 0 {
			reference := outcome.KeyReferences[t.classIndex]
			classIndices[reference] = append(classIndices[reference], index)
		}
	}

	// Determine the probability of keys being executed, due to one
	// of their direct dependencies changing. Changes to dependencies
	// tend to have a common cause. Use the one that is most likely to
	// change, as opposed to assuming they change independently.
	classExecuted := map[uint64]float64{}
	for index, key := range graph.keys {
		outcome := t.lastOutcomes.Keys[key]
		counts, ok := t.classes[0][outcome.KeyReferences[t.classIndex]]
		if !ok {
			continue
		}
		changeProbability, _ := t.getChangeProbability(&outcome)
		probability := float64(counts.executedBuilds) / float64(t.changesCount) * changeProbability
		for _, dependent := range graph.dependents[index] {
			reference := t.lastOutcomes.Keys[graph.keys[dependent]].KeyReferences[t.classIndex]
			classExecuted[reference] = max(classExecuted[reference], probability)
		}
	}

	var candidates []hoistingCandidate
	for reference, indices := range classIndices {
		if err := util.StatusFromContext(ctx); err != nil {
			return nil, err
		}
		candidate := hoistingCandidate{
			reference: reference,
			keysCount: len(indices),
		}
		if savedLookups, ok := t.savedLookups[reference]; ok {
			candidate.score = savedLookups / float64(t.changesCount) / float64(len(indices))
			if candidate.score < minimumScore {
				continue
			}
		} else {
			outcome := t.lastOutcomes.Keys[graph.keys[indices[0]]]
			changeProbability, ok := t.getChangeProbability(&outcome)
			if !ok {
				continue
			}
			candidate.score = classExecuted[reference] * (1 - changeProbability) / float64(len(indices))
			if candidate.score*float64(len(graph.keys)) < minimumPredictedScore {
				// Can't reach the minimum, even if all
				// other keys depend on it. Skip it, as
				// counting dependents is costly.
				continue
			}
			candidate.score *= float64(graph.countTransitiveDependents(indices))
			if candidate.score < minimumPredictedScore {
				continue
			}
		}
		candidates = append(candidates, candidate)
	}
	slices.SortFunc(candidates, func(a, b hoistingCandidate) int {
		return cmp.Or(
			cmp.Compare(b.score, a.score),
			cmp.Compare(a.reference, b.reference),
		)
	})

	var references []uint64
	remainingKeysCount := maximumHoistedKeysCount
	for _, candidate := range candidates {
		// Continue if a class is too large, as smaller ones may
		// still fit.
		if candidate.keysCount <= remainingKeysCount {
			remainingKeysCount -= candidate.keysCount
			references = append(references, candidate.reference)
		}
	}
	return model_evaluation.NewHoistedKeys(map[model_evaluation_pb.KeyReferenceType][]uint64{
		t.keyReferenceType: references,
	}), nil
}

// Replay contains the number of keys that need to be looked up to
// perform a build, given that the cache contains the results of the
// build before it.
type Replay struct {
	// The number of lookups if the keys returned by GetHoistedKeys()
	// are hoisted.
	LookupsCount int
	// The number of lookups if the same keys are hoisted, but the
	// build would have been identical to the one before it.
	UnchangedLookupsCount int
	// The number of lookups that are needed, regardless of which
	// keys are hoisted.
	MinimumLookupsCount int
}

// Replay a build that has not been observed yet. Because the keys to
// hoist are only based on the builds preceding it, the results indicate
// how well these keys perform in practice.
func (t *HoistedKeysTrainer) Replay(ctx context.Context, newOutcomes *Outcomes, maximumHoistedKeysCount int) (Replay, error) {
	hoistedKeys, err := t.GetHoistedKeys(ctx, maximumHoistedKeysCount)
	if err != nil {
		return Replay{}, err
	}
	replayer := NewBuildReplayer(t.lastOutcomes, hoistedKeys)
	return Replay{
		LookupsCount:          replayer.CountLookups(newOutcomes),
		UnchangedLookupsCount: replayer.CountLookups(t.lastOutcomes),
		MinimumLookupsCount:   countMinimumLookups(t.lastOutcomes, newOutcomes),
	}, nil
}

// dependentsGraph is a copy of the dependencies between the keys of a
// build that can be traversed in reverse. As this is done many times,
// keys are identified by index.
type dependentsGraph struct {
	keys       []Key
	dependents [][]int

	// State of countTransitiveDependents(), which is retained to
	// prevent repeated allocation. Keys have been visited by the
	// current traversal if their entry is equal to its number.
	lastVisited []int
	traversal   int
	stack       []int
}

func newDependentsGraph(outcomes *Outcomes) (*dependentsGraph, error) {
	keys := make([]Key, 0, len(outcomes.Keys))
	for key := range outcomes.Keys {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	indices := make(map[Key]int, len(keys))
	for index, key := range keys {
		indices[key] = index
	}

	dependents := make([][]int, len(keys))
	for index, key := range keys {
		for _, dependency := range outcomes.Keys[key].Dependencies {
			dependencyIndex, ok := indices[dependency]
			if !ok {
				return nil, status.Errorf(codes.InvalidArgument, "Key %016x depends on key %016x, for which no outcome is available", uint64(key), uint64(dependency))
			}
			dependents[dependencyIndex] = append(dependents[dependencyIndex], index)
		}
	}
	return &dependentsGraph{
		keys:        keys,
		dependents:  dependents,
		lastVisited: make([]int, len(keys)),
	}, nil
}

// countTransitiveDependents returns the number of keys that transitively
// depend on one or more of the provided keys, not including the provided
// keys themselves.
func (g *dependentsGraph) countTransitiveDependents(indices []int) int {
	g.traversal++
	for _, index := range indices {
		g.lastVisited[index] = g.traversal
	}
	g.stack = append(g.stack[:0], indices...)
	count := 0
	for len(g.stack) > 0 {
		index := g.stack[len(g.stack)-1]
		g.stack = g.stack[:len(g.stack)-1]
		for _, dependent := range g.dependents[index] {
			if g.lastVisited[dependent] != g.traversal {
				g.lastVisited[dependent] = g.traversal
				g.stack = append(g.stack, dependent)
				count++
			}
		}
	}
	return count
}
