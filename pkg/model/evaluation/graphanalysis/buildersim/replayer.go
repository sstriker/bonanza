package buildersim

import (
	"container/heap"
	"maps"

	"bonanza.build/pkg/model/evaluation/graphanalysis"
)

// Result contains the work that a build performs, as determined by
// Replayer.Replay(). Keys without any dependencies are not counted, as
// these are provided as part of the build, or have a constant value.
// Dependencies on keys having constant values are not part of
// recordings, even though builders need to look these up as well.
type Result struct {
	// Keys for which at least one cache entry is read.
	Lookups int
	// Lookups of keys for which Replayer.IsImpure returns true.
	ImpureLookups int
	// Cache entries read: the initial and subsequent lookups of
	// graphlets and values.
	Resolves int
	// The number of sequential rounds of resolves after which all
	// keys are known. Resolves that don't depend on each other take
	// place in the same round. Computing values takes no time.
	Rounds int
	// Graphlet lookups of keys of the previous build whose graphlet
	// the cache does not contain. These are certain to miss.
	CertainMisses int
	// Keys whose graphlet, respectively value, is obtained from the
	// cache.
	GraphletHits, ValueHits int
	// Keys whose value is computed, and the part of those that are
	// lookups.
	Executed, ExecutedLookups int
	// The number of values and graphlets written into the cache.
	ValuesWritten, GraphletsWritten int
	// Graphlets that are only written because of the feedback
	// mechanism. These are included in GraphletsWritten.
	FeedbackGraphletsWritten int
	// Keys that never become known, because their dependencies form
	// a cycle due to references colliding.
	Stuck int
}

// Replayer replays builds against the contents of a cache, under a
// given cache policy.
type Replayer struct {
	Policy CachePolicy
	// If set, Result.ImpureLookups counts the lookups of keys for
	// which it returns true.
	IsImpure func(outcomes *graphanalysis.Outcomes, key graphanalysis.Key) bool
}

// Replay determines how a builder obtains the values of the keys of a
// build if the cache has the provided contents, and returns the
// contents of the cache after the build.
//
// A builder obtains the value of a key as follows:
//
//  1. If the build uses graphlets, it looks up the graphlet of the key.
//     If the cache contains it, the keys hoisted from it are requested.
//     Once their values are known, the graphlet is reused if all of
//     them are unchanged.
//  2. Otherwise, if the key is a lookup, it is computed (step 4).
//  3. Otherwise, it looks up the value of the key. If the cache
//     contains it, the direct dependencies of the key in the previous
//     build are requested. Once their values are known, the value is
//     reused if all of them are unchanged.
//  4. Otherwise, the direct dependencies of the key in the new build
//     are requested, and the value is computed once these are known.
//     Lookups that are no longer part of the build are computed using
//     their old dependencies, yielding the same value if those are
//     unchanged.
//
// Every initial and subsequent lookup takes one round. Keys are
// requested by the keys depending on them, starting with the keys on
// which no other keys depend.
//
// The cache and the build must use the same set of hoisted keys.
func (r *Replayer) Replay(cache *Cache, newBuild *Build) (Result, *Cache) {
	oldBuild := cache.build
	if oldBuild == nil {
		oldBuild = &Build{
			Outcomes: &graphanalysis.Outcomes{
				KeyReferenceTypes: newBuild.Outcomes.KeyReferenceTypes,
			},
		}
	}
	rs := replayState{
		replayer:             r,
		cache:                cache,
		oldBuild:             oldBuild,
		newBuild:             newBuild,
		keys:                 make(map[graphanalysis.Key]*keyState, len(newBuild.Outcomes.Keys)),
		waiters:              map[graphanalysis.Key][]graphanalysis.Key{},
		removedKeysUnchanged: map[graphanalysis.Key]bool{},
	}
	rs.run()
	feedbackKeys := rs.getFeedbackKeys()
	rs.countWrites(feedbackKeys)
	return rs.result, rs.getNewCache(feedbackKeys)
}

// keyOutcome indicates how the value of a key is obtained.
type keyOutcome int

const (
	keyOutcomeUnknown keyOutcome = iota
	keyOutcomeGraphletHit
	keyOutcomeValueHit
	keyOutcomeExecuted
)

// keyStage is the step at which the replay of a key continues once
// the event of the key is processed.
type keyStage int

const (
	keyStageRequested keyStage = iota
	keyStageGraphletInitialLookupDone
	keyStageGraphletDependenciesKnown
	keyStageValueInitialLookupDone
	keyStageValueDependenciesKnown
	keyStageExecutionDependenciesKnown
)

// keyState is the state of a key that is requested during a replay.
type keyState struct {
	stage    keyStage
	outcome  keyOutcome
	done     bool
	resolves int
	// The dependencies that were used to obtain the value of the key
	// by looking it up or computing it.
	dependencies []graphanalysis.Key

	// The number of dependencies that are not known yet, and the
	// round in which the ones that are known became known.
	pendingDependencies int
	dependenciesKnownAt int
	// The round in which the key became known.
	knownAt int
	// Used to deduplicate dependencies.
	lastWaitID int
}

// event indicates that the replay of a key can continue in a given
// round.
type event struct {
	round    int
	sequence int
	key      graphanalysis.Key
}

// eventQueue is a priority queue of events, ordered by round. Events
// in the same round are processed in the order in which they were
// created, so that results are deterministic.
type eventQueue []event

func (q eventQueue) Len() int { return len(q) }

func (q eventQueue) Less(i, j int) bool {
	if q[i].round != q[j].round {
		return q[i].round < q[j].round
	}
	return q[i].sequence < q[j].sequence
}

func (q eventQueue) Swap(i, j int) { q[i], q[j] = q[j], q[i] }

func (q *eventQueue) Push(x any) { *q = append(*q, x.(event)) }

func (q *eventQueue) Pop() any {
	old := *q
	e := old[len(old)-1]
	*q = old[:len(old)-1]
	return e
}

// replayState contains the state of a single call to Replay().
type replayState struct {
	replayer *Replayer
	cache    *Cache
	oldBuild *Build
	newBuild *Build
	result   Result

	keys          map[graphanalysis.Key]*keyState
	waiters       map[graphanalysis.Key][]graphanalysis.Key
	events        eventQueue
	eventSequence int
	lastWaitID    int

	// Keys may only be part of the old build. As no new value is
	// available for these, they can only be considered to be
	// unchanged if they can be obtained from the cache.
	removedKeysUnchanged map[graphanalysis.Key]bool
}

func (rs *replayState) getOutcome(key graphanalysis.Key) (*graphanalysis.Outcome, *Build) {
	if outcome, ok := rs.newBuild.Outcomes.Keys[key]; ok {
		return &outcome, rs.newBuild
	}
	outcome := rs.oldBuild.Outcomes.Keys[key]
	return &outcome, rs.oldBuild
}

func (rs *replayState) isLookup(key graphanalysis.Key) bool {
	_, build := rs.getOutcome(key)
	return build.isLookup(key, &rs.replayer.Policy)
}

func (rs *replayState) isInOldBuild(key graphanalysis.Key) bool {
	_, ok := rs.oldBuild.Outcomes.Keys[key]
	return ok
}

func (rs *replayState) isUnchanged(key graphanalysis.Key) bool {
	if newOutcome, ok := rs.newBuild.Outcomes.Keys[key]; ok {
		oldOutcome, ok := rs.oldBuild.Outcomes.Keys[key]
		return ok && oldOutcome.ValueReference == newOutcome.ValueReference
	}
	oldOutcome := rs.oldBuild.Outcomes.Keys[key]
	if len(oldOutcome.Dependencies) == 0 {
		return false
	}
	unchanged, ok := rs.removedKeysUnchanged[key]
	if !ok {
		// Prevent infinite recursion in case of cycles.
		rs.removedKeysUnchanged[key] = false
		unchanged = (rs.cache.hasGraphlet(key) && rs.areUnchanged(rs.oldBuild.hoistedDependencies[key])) ||
			rs.areUnchanged(oldOutcome.Dependencies)
		rs.removedKeysUnchanged[key] = unchanged
	}
	return unchanged
}

func (rs *replayState) areUnchanged(keys []graphanalysis.Key) bool {
	for _, key := range keys {
		if !rs.isUnchanged(key) {
			return false
		}
	}
	return true
}

func (rs *replayState) push(round int, key graphanalysis.Key) {
	rs.eventSequence++
	heap.Push(&rs.events, event{round: round, sequence: rs.eventSequence, key: key})
}

// request a key in a given round, if it has not been requested before.
func (rs *replayState) request(round int, key graphanalysis.Key) *keyState {
	ks, ok := rs.keys[key]
	if !ok {
		ks = &keyState{stage: keyStageRequested}
		rs.keys[key] = ks
		rs.push(round, key)
	}
	return ks
}

func (rs *replayState) resolve(ks *keyState) {
	ks.resolves++
	rs.result.Resolves++
}

// waitFor requests dependencies of a key in a given round, and
// continues the replay of the key at the provided stage once all of
// them are known.
func (rs *replayState) waitFor(key graphanalysis.Key, ks *keyState, dependencies []graphanalysis.Key, round int, next keyStage) {
	ks.stage = next
	ks.pendingDependencies = 0
	ks.dependenciesKnownAt = round
	rs.lastWaitID++
	for _, dependency := range dependencies {
		ksDep := rs.request(round, dependency)
		if ksDep.lastWaitID == rs.lastWaitID {
			continue
		}
		ksDep.lastWaitID = rs.lastWaitID
		if ksDep.done {
			ks.dependenciesKnownAt = max(ks.dependenciesKnownAt, ksDep.knownAt)
		} else {
			ks.pendingDependencies++
			rs.waiters[dependency] = append(rs.waiters[dependency], key)
		}
	}
	if ks.pendingDependencies == 0 {
		rs.push(ks.dependenciesKnownAt, key)
	}
}

func (rs *replayState) finish(key graphanalysis.Key, ks *keyState, round int) {
	ks.done = true
	ks.knownAt = round
	rs.result.Rounds = max(rs.result.Rounds, round)
	for _, waiter := range rs.waiters[key] {
		ksWaiter := rs.keys[waiter]
		ksWaiter.pendingDependencies--
		ksWaiter.dependenciesKnownAt = max(ksWaiter.dependenciesKnownAt, round)
		if ksWaiter.pendingDependencies == 0 {
			rs.push(ksWaiter.dependenciesKnownAt, waiter)
		}
	}
	delete(rs.waiters, key)
}

// lookUpValue continues the replay of a key whose graphlet could not be
// obtained from the cache.
func (rs *replayState) lookUpValue(key graphanalysis.Key, ks *keyState, round int) {
	if rs.isLookup(key) {
		rs.execute(key, ks, round)
		return
	}
	rs.resolve(ks)
	if rs.isInOldBuild(key) {
		ks.stage = keyStageValueInitialLookupDone
		rs.push(round+1, key)
	} else {
		rs.execute(key, ks, round+1)
	}
}

// execute continues the replay of a key whose value needs to be
// computed.
func (rs *replayState) execute(key graphanalysis.Key, ks *keyState, round int) {
	ks.outcome = keyOutcomeExecuted
	newOutcome, inNewBuild := rs.newBuild.Outcomes.Keys[key]
	ks.dependencies = newOutcome.Dependencies
	if !inNewBuild {
		if oldOutcome := rs.oldBuild.Outcomes.Keys[key]; rs.oldBuild.isLookup(key, &rs.replayer.Policy) {
			ks.dependencies = oldOutcome.Dependencies
		}
	}
	rs.waitFor(key, ks, ks.dependencies, round, keyStageExecutionDependenciesKnown)
}

func (rs *replayState) run() {
	for _, key := range rs.newBuild.Outcomes.GetRoots() {
		rs.request(0, key)
	}
	usesGraphlets := rs.newBuild.usesGraphlets()
	for rs.events.Len() > 0 {
		e := heap.Pop(&rs.events).(event)
		key, round := e.key, e.round
		ks := rs.keys[key]
		switch ks.stage {
		case keyStageRequested:
			if outcome, _ := rs.getOutcome(key); len(outcome.Dependencies) == 0 {
				rs.finish(key, ks, round)
			} else if !usesGraphlets {
				rs.lookUpValue(key, ks, round)
			} else if rs.cache.hasGraphlet(key) {
				rs.resolve(ks)
				ks.stage = keyStageGraphletInitialLookupDone
				rs.push(round+1, key)
			} else {
				if rs.isInOldBuild(key) {
					rs.result.CertainMisses++
				}
				rs.resolve(ks)
				rs.lookUpValue(key, ks, round+1)
			}
		case keyStageGraphletInitialLookupDone:
			rs.waitFor(key, ks, rs.oldBuild.hoistedDependencies[key], round, keyStageGraphletDependenciesKnown)
		case keyStageGraphletDependenciesKnown:
			rs.resolve(ks)
			if rs.areUnchanged(rs.oldBuild.hoistedDependencies[key]) {
				ks.outcome = keyOutcomeGraphletHit
				rs.finish(key, ks, round+1)
			} else {
				rs.lookUpValue(key, ks, round+1)
			}
		case keyStageValueInitialLookupDone:
			rs.waitFor(key, ks, rs.oldBuild.Outcomes.Keys[key].Dependencies, round, keyStageValueDependenciesKnown)
		case keyStageValueDependenciesKnown:
			rs.resolve(ks)
			if oldDependencies := rs.oldBuild.Outcomes.Keys[key].Dependencies; rs.areUnchanged(oldDependencies) {
				ks.outcome = keyOutcomeValueHit
				ks.dependencies = oldDependencies
				rs.finish(key, ks, round+1)
			} else {
				rs.execute(key, ks, round+1)
			}
		case keyStageExecutionDependenciesKnown:
			rs.finish(key, ks, round)
		}
	}

	isImpure := rs.replayer.IsImpure
	for key, ks := range rs.keys {
		if !ks.done {
			rs.result.Stuck++
		}
		if ks.resolves > 0 {
			rs.result.Lookups++
			if _, build := rs.getOutcome(key); isImpure != nil && isImpure(build.Outcomes, key) {
				rs.result.ImpureLookups++
			}
		}
		switch ks.outcome {
		case keyOutcomeGraphletHit:
			rs.result.GraphletHits++
		case keyOutcomeValueHit:
			rs.result.ValueHits++
		case keyOutcomeExecuted:
			rs.result.Executed++
			if rs.isLookup(key) {
				rs.result.ExecutedLookups++
			}
		}
	}
}

// getHoistedDependencies returns the keys that were hoisted from the
// graphlet of a key in the build in which it was last evaluated.
func (rs *replayState) getHoistedDependencies(key graphanalysis.Key) []graphanalysis.Key {
	_, build := rs.getOutcome(key)
	return build.hoistedDependencies[key]
}

// getFeedbackKeys returns the keys whose graphlets the feedback
// mechanism causes to be written. If the cache contains a graphlet of a
// key, but it could not be reused, the graphlets of the key and the
// dependencies used to obtain its value are written. As graphlets can
// only be reused if the values of their hoisted dependencies are known,
// the same is done for those, transitively.
func (rs *replayState) getFeedbackKeys() map[graphanalysis.Key]struct{} {
	feedbackKeys := map[graphanalysis.Key]struct{}{}
	if !rs.replayer.Policy.Feedback || !rs.newBuild.usesGraphlets() {
		return feedbackKeys
	}
	var add func(key graphanalysis.Key)
	add = func(key graphanalysis.Key) {
		if _, ok := feedbackKeys[key]; !ok {
			feedbackKeys[key] = struct{}{}
			for _, dependency := range rs.getHoistedDependencies(key) {
				add(dependency)
			}
		}
	}
	for key, ks := range rs.keys {
		if (ks.outcome == keyOutcomeValueHit || ks.outcome == keyOutcomeExecuted) && rs.cache.hasGraphlet(key) {
			add(key)
			for _, dependency := range ks.dependencies {
				add(dependency)
			}
		}
	}
	return feedbackKeys
}

// countWrites counts the values and graphlets that the build writes.
// These belong to keys of the new build that were not obtained from
// the cache in their entirety.
func (rs *replayState) countWrites(feedbackKeys map[graphanalysis.Key]struct{}) {
	policy := &rs.replayer.Policy
	for key, ks := range rs.keys {
		if ks.outcome != keyOutcomeValueHit && ks.outcome != keyOutcomeExecuted {
			continue
		}
		if _, ok := rs.newBuild.Outcomes.Keys[key]; !ok {
			continue
		}
		if ks.outcome == keyOutcomeExecuted && !rs.newBuild.isLookup(key, policy) {
			rs.result.ValuesWritten++
		}
		if rs.newBuild.writesGraphletRegardlessOfFeedback(key, policy) {
			rs.result.GraphletsWritten++
		} else if _, ok := feedbackKeys[key]; ok {
			rs.result.GraphletsWritten++
			rs.result.FeedbackGraphletsWritten++
		}
	}
}

// getNewCache returns the contents of the cache after the build.
func (rs *replayState) getNewCache(feedbackKeys map[graphanalysis.Key]struct{}) *Cache {
	newCache := &Cache{
		build:        rs.newBuild,
		graphlets:    map[graphanalysis.Key]struct{}{},
		feedbackKeys: rs.cache.feedbackKeys,
	}
	if len(feedbackKeys) > 0 {
		newCache.feedbackKeys = maps.Clone(rs.cache.feedbackKeys)
		if newCache.feedbackKeys == nil {
			newCache.feedbackKeys = map[graphanalysis.Key]struct{}{}
		}
		for key := range feedbackKeys {
			if _, ok := rs.newBuild.Outcomes.Keys[key]; ok {
				newCache.feedbackKeys[key] = struct{}{}
			}
		}
	}
	if rs.newBuild.usesGraphlets() {
		policy := &rs.replayer.Policy
		for key := range rs.newBuild.Outcomes.Keys {
			if _, ok := newCache.feedbackKeys[key]; ok || rs.newBuild.writesGraphletRegardlessOfFeedback(key, policy) {
				newCache.graphlets[key] = struct{}{}
			}
		}
	}
	return newCache
}
