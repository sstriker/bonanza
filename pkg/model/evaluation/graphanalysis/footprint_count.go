package graphanalysis

import (
	"crypto/sha256"
	"encoding/binary"
	"maps"
	"slices"

	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
)

// Estimated sizes of the objects that builds write, used to compare the
// number of bytes written with and without footprints. Recordings don't
// contain the sizes of objects. The sizes are fitted to the total number
// of bytes that builders with a minimum_cached_graphlet_height of 6
// wrote on a cluster, building abseil-cpp cold and after four edits
// without and with footprints of at most 128 source keys, against what
// this count yields for the same builds at that height. They thus assume
// that tags are counted at the height of the builders that performed the
// recorded builds. As the cold build accounts for most of these bytes,
// and the tags that this count yields for an edit can differ greatly
// from what builders write, estimates for incremental builds are rough.
const (
	// Size of the objects written for a tag (e.g., a lookup result
	// and the graphlet or value it refers to).
	estimatedTagObjectSizeBytes = 10000
	// Size of a footprint entry and the FootprintHit object it refers
	// to, excluding the hoisted dependencies of the graphlet.
	estimatedFootprintEntrySizeBytes = 170
	// Size of a hoisted dependency in a FootprintHit object.
	estimatedHoistedDependencySizeBytes = 67
	// Size of a key in a list of keys of footprints.
	estimatedFootprintListKeySizeBytes = 10
)

// FootprintKeyTypes contains the references of the types of keys
// (KeyReferenceType_KEY_TYPE) that play a role in footprints, or in what
// builds write.
type FootprintKeyTypes struct {
	// Types of keys that are paths in trees (see
	// evaluation.KeyProperties.IsTree).
	Tree map[uint64]struct{}
	// Types of keys whose values summarize everything they read (see
	// evaluation.KeyProperties.IsFootprintLeaf).
	FootprintLeaf map[uint64]struct{}
	// Types of keys that are lookups (see
	// evaluation.KeyProperties.IsLookup), whose values builds neither
	// look up nor write. Tree keys that are narrowed from other
	// keys are lookups as well.
	Lookup map[uint64]struct{}
	// Types of keys that are impure (see
	// evaluation.KeyProperties.IsImpure), whose graphlets builds don't
	// write.
	Impure map[uint64]struct{}
}

// FootprintCountParameters contains the parameters of builders on which
// the work of builds depends.
type FootprintCountParameters struct {
	// The maximum number of source keys and value leaves of a
	// footprint, and the maximum number of impure keys below a key
	// that has a footprint entry.
	MaximumSourceKeys  int
	MaximumValueLeaves int
	MaximumImpureKeys  int
	// The height from which builders write the graphlets of keys
	// that no build requires them to write
	// (minimum_cached_graphlet_height).
	MinimumCachedGraphletHeight uint32
}

// BuildCost contains the work that a build performs, as counted by
// FootprintCounter.
type BuildCost struct {
	// The number of tags that are resolved.
	TagResolves int
	// The number of tags that are written.
	TagsWritten int
	// The number of sequential rounds of tag resolves after which
	// all keys are known.
	Rounds int
	// The estimated number of bytes written.
	BytesWritten int64
	// The number of objects read to obtain the values of keys: the
	// lookup result to which every resolved tag refers, the
	// graphlet of every key whose graphlet is obtained, and with
	// footprints the lists of keys of footprints, and the
	// FootprintHit object, lookup result and graphlet of every key
	// obtained by its footprint.
	ObjectReads int
	// The number of keys that have a key state in the build.
	KeyStates int
}

// footprintCountEntry is the footprint entry of a key, as written by
// the build that last computed the key.
type footprintCountEntry struct {
	sourceKeys, valueLeaves []Key
	// The values that the source keys, value leaves and pinned
	// hoisted dependencies had when the entry was written.
	values map[Key]uint64
	// The hoisted dependencies of the graphlet that are not
	// overridden: those whose values the footprint determines, and
	// whether they had a footprint hit of their own, and the other
	// ones.
	pinnedHoistedDependencies   map[Key]bool
	unpinnedHoistedDependencies []Key
	// The impure keys below the key, down to its value leaves.
	impureKeysBelow []Key
}

// FootprintCounter counts the tag resolves, tags written, rounds of
// lookups, bytes written, objects read and key states of a series of
// recorded builds, with and without footprint entries. Builds need to
// be provided in the order in which they were performed. As
// BuildReplayer does, the cache is assumed to contain the graphlets and
// values of all keys of the previous build, laid out as BuildReplayer
// lays them out, and the footprint entries that the series has written.
// Tags written are counted as builders write them.
//
// Recordings contain the types of keys, but no paths. A tree key that
// depends on exactly one other tree key is assumed to be narrowed from
// it. A tree key that depends on a key that is overridden is the root
// of a module whose source the client uploads.
//
// Claims of impure keys are not modelled. In the first attempt of a
// build, keys obtained by their graphlets or footprints accept the
// claims they list without resolving tags, so the claims change no
// count while the builders that wrote them agree. Builds are only
// superseded where they don't, which takes builders that race, and
// which a recording of a single builder does not show.
type FootprintCounter struct {
	hoistedKeys *model_evaluation.HoistedKeys
	keyTypes    FootprintKeyTypes
	parameters  FootprintCountParameters

	lastOutcomes *Outcomes
	entries      map[Key]*footprintCountEntry
	writtenLists map[footprintListKey]struct{}
}

// NewFootprintCounter creates a FootprintCounter that has not observed
// any builds.
func NewFootprintCounter(hoistedKeys *model_evaluation.HoistedKeys, keyTypes FootprintKeyTypes, parameters FootprintCountParameters) *FootprintCounter {
	return &FootprintCounter{
		hoistedKeys:  hoistedKeys,
		keyTypes:     keyTypes,
		parameters:   parameters,
		entries:      map[Key]*footprintCountEntry{},
		writtenLists: map[footprintListKey]struct{}{},
	}
}

// Count the work of a build, given that the cache contains the results
// of the builds observed before. The outcomes may not be modified
// afterwards.
func (c *FootprintCounter) Count(newOutcomes *Outcomes) (withoutFootprints, withFootprints BuildCost) {
	oldOutcomes := c.lastOutcomes
	if oldOutcomes == nil {
		oldOutcomes = &Outcomes{KeyReferenceTypes: newOutcomes.KeyReferenceTypes, Keys: map[Key]Outcome{}}
	}
	oldLayout := NewBuildReplayer(oldOutcomes, c.hoistedKeys)
	newLayout := NewBuildReplayer(newOutcomes, c.hoistedKeys)
	withoutFootprints = c.newFootprintCount(oldOutcomes, newOutcomes, oldLayout, newLayout, false).run()
	count := c.newFootprintCount(oldOutcomes, newOutcomes, oldLayout, newLayout, true)
	withFootprints = count.run()
	for _, key := range count.removedEntries {
		delete(c.entries, key)
	}
	maps.Copy(c.entries, count.newEntries)
	c.lastOutcomes = newOutcomes
	return withoutFootprints, withFootprints
}

// countedFootprint is the footprint of a key in a build, or what keys
// depending on it inherit from it.
type countedFootprint struct {
	sourceKeys, valueLeaves []Key
}

// obtainedBy describes how a key obtained its value in a counted build,
// which decides what uploading it writes.
type obtainedBy uint8

const (
	// The key is overridden. It writes nothing.
	obtainedByOverride obtainedBy = iota
	// The graphlet of the key was obtained, by the values of its
	// hoisted dependencies or by its footprint. It writes nothing.
	obtainedByGraphlet
	// The value of the key was obtained by the values of its direct
	// dependencies. Its graphlet is built and may be written.
	obtainedByValue
	// The key was computed.
	obtainedByComputation
)

// countedKey is the state of a key in a counted build.
type countedKey struct {
	// The round at which the value of the key is known.
	round int
	// How the key obtained its value, and whether the build found
	// graphlets of the key in the cache that it couldn't use, which
	// causes the graphlets of the key and its direct dependencies to
	// be written.
	obtainedBy   obtainedBy
	hadGraphlets bool
	// The footprint of the key, and what keys depending on it
	// inherit. Nil if there is none.
	own, inherited *countedFootprint
	isValueLeaf    bool
	// The impure keys below the key, down to its value leaves, if
	// there are at most as many as permitted.
	impureKeysBelow      []Key
	impureKeysBelowKnown bool
	// The footprint entry of the key, if it was obtained by it.
	footprintHit *footprintCountEntry
}

// footprintCount is the state of counting a single build.
type footprintCount struct {
	counter                *FootprintCounter
	oldOutcomes            *Outcomes
	newOutcomes            *Outcomes
	oldLayout, newLayout   *BuildReplayer
	useFootprints          bool
	keyTypeIndex           int
	keys                   map[Key]*countedKey
	obtainedKeys           []Key
	resultKeys             map[Key]struct{}
	listsRead              map[footprintListKey]struct{}
	cost                   BuildCost
	newEntries             map[Key]*footprintCountEntry
	removedEntries         []Key
	pendingWrittenListKeys map[footprintListKey]int
}

func (c *FootprintCounter) newFootprintCount(oldOutcomes, newOutcomes *Outcomes, oldLayout, newLayout *BuildReplayer, useFootprints bool) *footprintCount {
	fc := &footprintCount{
		counter:                c,
		oldOutcomes:            oldOutcomes,
		newOutcomes:            newOutcomes,
		oldLayout:              oldLayout,
		newLayout:              newLayout,
		useFootprints:          useFootprints,
		keyTypeIndex:           slices.Index(newOutcomes.KeyReferenceTypes, model_evaluation_pb.KeyReferenceType_KEY_TYPE),
		keys:                   map[Key]*countedKey{},
		resultKeys:             map[Key]struct{}{},
		listsRead:              map[footprintListKey]struct{}{},
		newEntries:             map[Key]*footprintCountEntry{},
		pendingWrittenListKeys: map[footprintListKey]int{},
	}
	// The keys of the result are the requested keys and the keys
	// hoisted from their graphlets, transitively. They are looked up
	// without footprints.
	var addResultKey func(key Key)
	addResultKey = func(key Key) {
		if _, ok := fc.resultKeys[key]; !ok {
			fc.resultKeys[key] = struct{}{}
			for _, dependency := range oldLayout.hoistedDependencies[key] {
				addResultKey(dependency)
			}
		}
	}
	for _, key := range newOutcomes.GetRoots() {
		addResultKey(key)
	}
	return fc
}

// run counts the work of the build.
func (fc *footprintCount) run() BuildCost {
	for _, key := range fc.newOutcomes.GetRoots() {
		fc.cost.Rounds = max(fc.cost.Rounds, fc.obtain(key, 0))
	}
	fc.upload()
	for _, size := range fc.pendingWrittenListKeys {
		fc.cost.BytesWritten += int64(size) * estimatedFootprintListKeySizeBytes
	}
	fc.cost.BytesWritten += int64(fc.cost.TagsWritten) * estimatedTagObjectSizeBytes
	fc.cost.KeyStates = len(fc.keys)
	return fc.cost
}

// resolveTags counts the resolves of tags, and the reads of the lookup
// results to which they refer.
func (fc *footprintCount) resolveTags(count int) {
	fc.cost.TagResolves += count
	fc.cost.ObjectReads += count
}

func (fc *footprintCount) hasKeyType(key Key, types map[uint64]struct{}) bool {
	outcome, ok := fc.newOutcomes.Keys[key]
	if !ok || fc.keyTypeIndex < 0 || fc.keyTypeIndex >= len(outcome.KeyReferences) {
		return false
	}
	_, ok = types[outcome.KeyReferences[fc.keyTypeIndex]]
	return ok
}

// getNarrowedFrom returns the key from which a tree key is narrowed: its
// one dependency that is a tree key.
func (fc *footprintCount) getNarrowedFrom(key Key) (Key, bool) {
	var parent Key
	count := 0
	for _, dependency := range fc.newOutcomes.Keys[key].Dependencies {
		if fc.hasKeyType(dependency, fc.counter.keyTypes.Tree) {
			parent = dependency
			count++
		}
	}
	return parent, count == 1
}

func (fc *footprintCount) isOverridden(key Key) bool {
	outcome, ok := fc.newOutcomes.Keys[key]
	return ok && len(outcome.Dependencies) == 0
}

// isLookup returns whether a key is a lookup, whose value builds
// neither look up nor write.
func (fc *footprintCount) isLookup(key Key) bool {
	if fc.hasKeyType(key, fc.counter.keyTypes.Lookup) {
		return true
	}
	_, isNarrowed := fc.getNarrowedFrom(key)
	return isNarrowed && fc.hasKeyType(key, fc.counter.keyTypes.Tree)
}

// isHoistedKey returns whether a key is part of the set of hoisted
// keys, whose graphlets builds always write.
func (fc *footprintCount) isHoistedKey(key Key) bool {
	for i, reference := range fc.newOutcomes.Keys[key].KeyReferences {
		if fc.counter.hoistedKeys.Contains(fc.newOutcomes.KeyReferenceTypes[i], reference) {
			return true
		}
	}
	return false
}

// isUnchanged returns whether a key has the value in the new build that
// it had in the previous one.
func (fc *footprintCount) isUnchanged(key Key) bool {
	newOutcome, okNew := fc.newOutcomes.Keys[key]
	oldOutcome, okOld := fc.oldOutcomes.Keys[key]
	return okNew && okOld && newOutcome.ValueReference == oldOutcome.ValueReference
}

func (fc *footprintCount) areUnchanged(keys []Key) bool {
	for _, key := range keys {
		if !fc.isUnchanged(key) {
			return false
		}
	}
	return true
}

// obtainAll obtains the values of a set of keys that are requested at a
// given round, and returns the round at which all of them are known.
func (fc *footprintCount) obtainAll(keys []Key, round int) int {
	done := round
	for _, key := range keys {
		done = max(done, fc.obtain(key, round))
	}
	return done
}

// obtain obtains the value of a key that is requested at a given round,
// and returns the round at which it is known.
func (fc *footprintCount) obtain(key Key, round int) int {
	if ck, ok := fc.keys[key]; ok {
		return max(round, ck.round)
	}
	ck := &countedKey{round: round}
	// Guard against cycles caused by colliding references.
	fc.keys[key] = ck
	if fc.isOverridden(key) {
		return round
	}
	ck.round = fc.lookUp(key, ck, round)
	fc.obtainedKeys = append(fc.obtainedKeys, key)
	return ck.round
}

// obtainNarrowed obtains the value of a source key of a footprint. If
// it is narrowed from another key, it is computed from it without a
// lookup, and so is that key.
func (fc *footprintCount) obtainNarrowed(key Key, round int) int {
	if ck, ok := fc.keys[key]; ok {
		return max(round, ck.round)
	}
	parent, ok := fc.getNarrowedFrom(key)
	if !ok {
		return fc.obtain(key, round)
	}
	ck := &countedKey{round: round, obtainedBy: obtainedByComputation}
	fc.keys[key] = ck
	ck.round = fc.obtainNarrowed(parent, round)
	fc.computeFootprint(key, ck, fc.newOutcomes.Keys[key].Dependencies)
	fc.obtainedKeys = append(fc.obtainedKeys, key)
	return ck.round
}

// isSourceKey returns whether a key that has been obtained is a source
// key: a tree key whose footprint consists of just itself.
func (fc *footprintCount) isSourceKey(key Key) bool {
	ck, ok := fc.keys[key]
	return ok && ck.own != nil && slices.Equal(ck.own.sourceKeys, []Key{key}) && len(ck.own.valueLeaves) == 0
}

// lookUp obtains the value of a key from the cache, falling back to
// computing it.
func (fc *footprintCount) lookUp(key Key, ck *countedKey, round int) int {
	oldOutcome, inOldBuild := fc.oldOutcomes.Keys[key]
	if fc.hasKeyType(key, fc.counter.keyTypes.Impure) {
		// Graphlets of impure keys are never written, so only
		// their values are looked up.
		fc.resolveTags(1)
		round++
		if !inOldBuild {
			return fc.compute(key, ck, round)
		}
		done := fc.obtainAll(oldOutcome.Dependencies, round)
		fc.resolveTags(1)
		if fc.areUnchanged(oldOutcome.Dependencies) {
			ck.obtainedBy = obtainedByValue
			fc.computeFootprint(key, ck, oldOutcome.Dependencies)
			return done + 1
		}
		return fc.compute(key, ck, done+1)
	}

	// The initial lookup of the graphlet.
	fc.resolveTags(1)
	round++
	isLookup := fc.isLookup(key)
	if !inOldBuild {
		if isLookup {
			return fc.compute(key, ck, round)
		}
		// The value is looked up, and misses as well.
		fc.resolveTags(1)
		return fc.compute(key, ck, round+1)
	}
	ck.hadGraphlets = true

	if fc.useFootprints {
		if _, isResultKey := fc.resultKeys[key]; !isResultKey {
			if entry, ok := fc.counter.entries[key]; ok {
				done, isHit := fc.lookUpByFootprint(key, ck, entry, round)
				if isHit {
					return done
				}
				// The lookup continues as it would
				// without footprints, once the parts of
				// the footprint that it waited for are
				// known.
				round = done
			}
		}
	}

	// Look up the graphlet by the values of its hoisted dependencies.
	hoistedDependencies := fc.oldLayout.hoistedDependencies[key]
	done := fc.obtainAll(hoistedDependencies, round)
	fc.resolveTags(1)
	if fc.areUnchanged(hoistedDependencies) {
		ck.obtainedBy = obtainedByGraphlet
		fc.cost.ObjectReads++
		fc.setValueLeaf(key, ck)
		return done + 1
	}
	if isLookup {
		return fc.compute(key, ck, done+1)
	}
	// Look up the value by the values of its direct dependencies.
	fc.resolveTags(1)
	done = fc.obtainAll(oldOutcome.Dependencies, done+2)
	fc.resolveTags(1)
	if fc.areUnchanged(oldOutcome.Dependencies) {
		ck.obtainedBy = obtainedByValue
		fc.computeFootprint(key, ck, oldOutcome.Dependencies)
		return done + 1
	}
	return fc.compute(key, ck, done+1)
}

// readList counts the read of a list of keys of footprints, which
// builds read once.
func (fc *footprintCount) readList(keys []Key) {
	listKey := getFootprintListKey(keys)
	if _, ok := fc.listsRead[listKey]; !ok {
		fc.listsRead[listKey] = struct{}{}
		fc.cost.ObjectReads++
	}
}

// lookUpByFootprint obtains the graphlet of a key by its footprint
// entry, if the source keys, value leaves and pinned hoisted
// dependencies of the entry have the values they had. If they don't,
// the round is returned at which the build knows, and from which it
// looks up the key as it would without footprints.
func (fc *footprintCount) lookUpByFootprint(key Key, ck *countedKey, entry *footprintCountEntry, round int) (int, bool) {
	done := round
	if len(entry.sourceKeys) > 0 {
		fc.readList(entry.sourceKeys)
	}
	for _, sourceKey := range entry.sourceKeys {
		done = max(done, fc.obtainNarrowed(sourceKey, round))
	}
	if !fc.haveEntryValues(entry, entry.sourceKeys) {
		return done, false
	}
	if len(entry.valueLeaves) > 0 {
		fc.readList(entry.valueLeaves)
	}
	done = fc.obtainAll(entry.valueLeaves, done)
	if !fc.haveEntryValues(entry, entry.valueLeaves) {
		return done, false
	}
	done, ok := fc.obtainHit(entry, done)
	if !ok {
		return done, false
	}
	ck.obtainedBy = obtainedByGraphlet
	ck.footprintHit = entry
	ck.own = &countedFootprint{sourceKeys: entry.sourceKeys, valueLeaves: entry.valueLeaves}
	ck.impureKeysBelow, ck.impureKeysBelowKnown = entry.impureKeysBelow, true
	fc.classify(key, ck)
	return done, true
}

// obtainHit obtains the hoisted dependencies of the graphlet of a
// footprint hit, after reading its FootprintHit object, the lookup
// result it refers to and the graphlet. Pinned dependencies with a
// footprint hit of their own are obtained through it, without a
// lookup.
func (fc *footprintCount) obtainHit(entry *footprintCountEntry, round int) (int, bool) {
	fc.cost.ObjectReads += 3
	done := fc.obtainAll(entry.unpinnedHoistedDependencies, round)
	for _, dependency := range slices.Sorted(maps.Keys(entry.pinnedHoistedDependencies)) {
		if ck, ok := fc.keys[dependency]; ok {
			done = max(done, ck.round)
			continue
		}
		dependencyEntry, ok := fc.counter.entries[dependency]
		if !ok || !entry.pinnedHoistedDependencies[dependency] {
			done = max(done, fc.obtain(dependency, round))
			continue
		}
		ck := &countedKey{round: round, obtainedBy: obtainedByGraphlet}
		fc.keys[dependency] = ck
		dependencyDone, ok := fc.obtainHit(dependencyEntry, round)
		if !ok {
			delete(fc.keys, dependency)
			dependencyDone = fc.obtain(dependency, round)
		} else {
			ck.round = dependencyDone
			ck.footprintHit = dependencyEntry
			ck.impureKeysBelow, ck.impureKeysBelowKnown = dependencyEntry.impureKeysBelow, true
			fc.setValueLeaf(dependency, ck)
			fc.obtainedKeys = append(fc.obtainedKeys, dependency)
		}
		done = max(done, dependencyDone)
	}
	return done, fc.haveEntryValues(entry, slices.Collect(maps.Keys(entry.values)))
}

// haveEntryValues returns whether keys have the values in the new build
// that they had when a footprint entry was written.
func (fc *footprintCount) haveEntryValues(entry *footprintCountEntry, keys []Key) bool {
	for _, key := range keys {
		outcome, ok := fc.newOutcomes.Keys[key]
		if !ok || outcome.ValueReference != entry.values[key] {
			return false
		}
	}
	return true
}

// compute counts the computation of a key, once its dependencies are
// known.
func (fc *footprintCount) compute(key Key, ck *countedKey, round int) int {
	ck.obtainedBy = obtainedByComputation
	dependencies := fc.newOutcomes.Keys[key].Dependencies
	done := fc.obtainAll(dependencies, round)
	fc.computeFootprint(key, ck, dependencies)
	return done
}

// getHoistedDependencies returns the hoisted dependencies of the
// graphlet of a key that has been obtained.
func (fc *footprintCount) getHoistedDependencies(key Key, ck *countedKey) []Key {
	if ck.obtainedBy == obtainedByGraphlet {
		return fc.oldLayout.hoistedDependencies[key]
	}
	return fc.newLayout.hoistedDependencies[key]
}

// upload counts the tags that the build writes once all keys are known:
// the values of keys that are not lookups and weren't obtained from the
// cache, and the graphlets of keys whose graphlets were not obtained
// from the cache, if they are tall enough or if the build requires them
// to be written. With footprints, the initial lookup results of
// graphlets hold footprint entries.
func (fc *footprintCount) upload() {
	// Determine which graphlets the build requires to be written:
	// those of hoisted keys, of keys whose graphlets in the cache
	// could not be used, of their direct dependencies, and of
	// computed value leaves, and those of the hoisted dependencies
	// of all of these.
	mustUploadGraphlet := map[Key]struct{}{}
	var requireGraphletUpload func(key Key)
	requireGraphletUpload = func(key Key) {
		ck, ok := fc.keys[key]
		if !ok {
			return
		}
		if _, ok := mustUploadGraphlet[key]; ok {
			return
		}
		mustUploadGraphlet[key] = struct{}{}
		for _, dependency := range fc.getHoistedDependencies(key, ck) {
			requireGraphletUpload(dependency)
		}
	}
	for _, key := range fc.obtainedKeys {
		ck := fc.keys[key]
		if fc.isHoistedKey(key) {
			requireGraphletUpload(key)
		}
		if ck.obtainedBy != obtainedByGraphlet {
			if ck.hadGraphlets {
				requireGraphletUpload(key)
				for _, dependency := range fc.newOutcomes.Keys[key].Dependencies {
					requireGraphletUpload(dependency)
				}
			}
			if fc.useFootprints && ck.isValueLeaf {
				requireGraphletUpload(key)
			}
		}
	}

	for _, key := range fc.obtainedKeys {
		ck := fc.keys[key]
		if ck.obtainedBy == obtainedByGraphlet {
			continue
		}
		newOutcome := fc.newOutcomes.Keys[key]
		oldOutcome, inOldBuild := fc.oldOutcomes.Keys[key]
		isImpure := fc.hasKeyType(key, fc.counter.keyTypes.Impure)
		if ck.obtainedBy == obtainedByComputation && (isImpure || !fc.isLookup(key)) {
			fc.cost.TagsWritten++
			if !inOldBuild || !slices.Equal(newOutcome.Dependencies, oldOutcome.Dependencies) {
				fc.cost.TagsWritten++
			}
		}
		if isImpure {
			continue
		}
		if _, ok := mustUploadGraphlet[key]; !ok && fc.newLayout.heights[key] < fc.counter.parameters.MinimumCachedGraphletHeight {
			continue
		}
		fc.cost.TagsWritten++
		newHoisted := fc.newLayout.hoistedDependencies[key]
		rootIsWritten := !inOldBuild || !slices.Equal(newHoisted, fc.oldLayout.hoistedDependencies[key])
		if fc.useFootprints && fc.writeEntry(key, ck, newHoisted) {
			rootIsWritten = true
		} else if rootIsWritten {
			// The initial lookup result is replaced by one
			// without a footprint entry.
			fc.removedEntries = append(fc.removedEntries, key)
		}
		if rootIsWritten {
			fc.cost.TagsWritten++
		}
	}
}

// footprintListKey identifies a list of keys of footprints: the SHA-256
// hash of the keys, in the order of the list.
type footprintListKey [sha256.Size]byte

func getFootprintListKey(keys []Key) footprintListKey {
	data := make([]byte, 0, 8*len(keys))
	for _, k := range keys {
		data = binary.LittleEndian.AppendUint64(data, uint64(k))
	}
	return sha256.Sum256(data)
}

// writeEntry counts the footprint entry that a key whose graphlet is
// written stores in its initial lookup result, if it has one.
func (fc *footprintCount) writeEntry(key Key, ck *countedKey, hoistedDependencies []Key) bool {
	if ck.own == nil || slices.Contains(ck.own.sourceKeys, key) || slices.Contains(ck.own.valueLeaves, key) || !ck.impureKeysBelowKnown {
		return false
	}
	entry := &footprintCountEntry{
		sourceKeys:                ck.own.sourceKeys,
		valueLeaves:               ck.own.valueLeaves,
		values:                    map[Key]uint64{},
		pinnedHoistedDependencies: map[Key]bool{},
		impureKeysBelow:           ck.impureKeysBelow,
	}
	for _, k := range append(slices.Clone(ck.own.sourceKeys), ck.own.valueLeaves...) {
		entry.values[k] = fc.newOutcomes.Keys[k].ValueReference
	}
	sourceKeys := map[Key]struct{}{}
	for _, k := range ck.own.sourceKeys {
		sourceKeys[k] = struct{}{}
	}
	for _, dependency := range hoistedDependencies {
		if fc.isOverridden(dependency) {
			continue
		}
		if fc.isDeterminedBy(dependency, ck, sourceKeys) {
			entry.values[dependency] = fc.newOutcomes.Keys[dependency].ValueReference
			_, hasEntry := fc.newEntries[dependency]
			ckDependency := fc.keys[dependency]
			entry.pinnedHoistedDependencies[dependency] = hasEntry || (ckDependency != nil && ckDependency.footprintHit != nil)
		} else {
			entry.unpinnedHoistedDependencies = append(entry.unpinnedHoistedDependencies, dependency)
		}
	}
	fc.newEntries[key] = entry
	fc.cost.BytesWritten += estimatedFootprintEntrySizeBytes + int64(len(hoistedDependencies))*estimatedHoistedDependencySizeBytes
	for _, list := range [][]Key{ck.own.sourceKeys, ck.own.valueLeaves} {
		if len(list) == 0 {
			continue
		}
		listKey := getFootprintListKey(list)
		if _, ok := fc.counter.writtenLists[listKey]; !ok {
			fc.counter.writtenLists[listKey] = struct{}{}
			fc.pendingWrittenListKeys[listKey] = len(list)
		}
	}
	return true
}

// isDeterminedBy returns whether the footprint of a key determines the
// value of one of its hoisted dependencies.
func (fc *footprintCount) isDeterminedBy(dependency Key, ck *countedKey, sourceKeys map[Key]struct{}) bool {
	fp := ck.own
	if slices.Contains(fp.valueLeaves, dependency) || fc.isNarrowedFromAny(dependency, sourceKeys) {
		return true
	}
	ckDependency, ok := fc.keys[dependency]
	if !ok || ckDependency.own == nil || !ckDependency.impureKeysBelowKnown || !isSubset(ckDependency.impureKeysBelow, ck.impureKeysBelow) {
		return false
	}
	for _, valueLeaf := range ckDependency.own.valueLeaves {
		if !slices.Contains(fp.valueLeaves, valueLeaf) {
			return false
		}
	}
	for _, sourceKey := range ckDependency.own.sourceKeys {
		if !fc.isNarrowedFromAny(sourceKey, sourceKeys) {
			return false
		}
	}
	return true
}

// isSubset returns whether all keys of a sorted list are contained in
// another sorted list.
func isSubset(a, b []Key) bool {
	for _, key := range a {
		if _, ok := slices.BinarySearch(b, key); !ok {
			return false
		}
	}
	return true
}

// isNarrowedFromAny returns whether a key is one of a set of source
// keys, or is narrowed from one of them.
func (fc *footprintCount) isNarrowedFromAny(key Key, sourceKeys map[Key]struct{}) bool {
	for range len(fc.newOutcomes.Keys) {
		if _, ok := sourceKeys[key]; ok {
			return true
		}
		parent, ok := fc.getNarrowedFrom(key)
		if !ok {
			return false
		}
		key = parent
	}
	return false
}

// setValueLeaf marks a key as a value leaf of the keys depending on it.
// Keys whose graphlets were obtained by the values of their hoisted
// dependencies are value leaves as well.
func (*footprintCount) setValueLeaf(key Key, ck *countedKey) {
	ck.isValueLeaf = true
	ck.inherited = &countedFootprint{valueLeaves: []Key{key}}
}

// computeFootprint computes the footprint of a key, and the impure keys
// below it, from those of its direct dependencies.
func (fc *footprintCount) computeFootprint(key Key, ck *countedKey, dependencies []Key) {
	if !fc.useFootprints {
		return
	}
	fc.computeImpureKeysBelow(key, ck, dependencies)
	isTree := fc.hasKeyType(key, fc.counter.keyTypes.Tree)
	readsOverridden := slices.ContainsFunc(dependencies, fc.isOverridden)
	if isTree && readsOverridden {
		ck.own = &countedFootprint{sourceKeys: []Key{key}}
		ck.inherited = ck.own
		return
	}
	if parent, ok := fc.getNarrowedFrom(key); isTree && ok {
		if fc.isSourceKey(parent) {
			ck.own = &countedFootprint{sourceKeys: []Key{key}}
		} else if ckParent := fc.keys[parent]; ckParent != nil {
			ck.own = ckParent.inherited
		}
		ck.inherited = ck.own
		return
	}

	if !readsOverridden {
		var sourceKeys, valueLeaves []Key
		hasFootprint := true
		for _, dependency := range dependencies {
			ckDependency, ok := fc.keys[dependency]
			if !ok || ckDependency.inherited == nil {
				hasFootprint = false
				break
			}
			sourceKeys = append(sourceKeys, ckDependency.inherited.sourceKeys...)
			valueLeaves = append(valueLeaves, ckDependency.inherited.valueLeaves...)
		}
		if hasFootprint {
			slices.Sort(valueLeaves)
			valueLeaves = slices.Compact(valueLeaves)
			if sourceKeys, ok := fc.coarsen(sourceKeys); ok && len(valueLeaves) <= fc.counter.parameters.MaximumValueLeaves {
				ck.own = &countedFootprint{sourceKeys: sourceKeys, valueLeaves: valueLeaves}
			}
		}
	}
	if _, isNarrowed := fc.getNarrowedFrom(key); (isTree && !isNarrowed) || (!isTree && readsOverridden) {
		fc.setValueLeaf(key, ck)
		return
	}
	fc.classify(key, ck)
}

// computeImpureKeysBelow computes the impure keys below a key, down to
// its value leaves: those below its direct dependencies, and the key
// itself if it is impure.
func (fc *footprintCount) computeImpureKeysBelow(key Key, ck *countedKey, dependencies []Key) {
	var impureKeysBelow []Key
	for _, dependency := range dependencies {
		if fc.isOverridden(dependency) {
			continue
		}
		ckDependency, ok := fc.keys[dependency]
		if !ok {
			return
		}
		if ckDependency.isValueLeaf {
			// Value leaves pass none of their impure
			// keys to the keys depending on them.
			continue
		}
		if !ckDependency.impureKeysBelowKnown {
			return
		}
		impureKeysBelow = append(impureKeysBelow, ckDependency.impureKeysBelow...)
	}
	if fc.hasKeyType(key, fc.counter.keyTypes.Impure) {
		impureKeysBelow = append(impureKeysBelow, key)
	}
	slices.Sort(impureKeysBelow)
	impureKeysBelow = slices.Compact(impureKeysBelow)
	if len(impureKeysBelow) <= fc.counter.parameters.MaximumImpureKeys {
		ck.impureKeysBelow, ck.impureKeysBelowKnown = impureKeysBelow, true
	}
}

// classify sets what keys depending on a key that has a footprint
// inherit from it.
func (fc *footprintCount) classify(key Key, ck *countedKey) {
	if ck.own != nil && fc.hasKeyType(key, fc.counter.keyTypes.FootprintLeaf) && len(ck.own.sourceKeys) > 0 {
		fc.setValueLeaf(key, ck)
		return
	}
	ck.inherited = ck.own
}

// coarsen reduces a set of source keys in the same way as builders do.
func (fc *footprintCount) coarsen(keys []Key) ([]Key, bool) {
	members := map[Key]struct{}{}
	for _, key := range keys {
		members[key] = struct{}{}
	}
	removeNarrowed := func() {
		for key := range members {
			parent, ok := fc.getNarrowedFrom(key)
			for range len(fc.newOutcomes.Keys) {
				if !ok {
					break
				}
				if _, isMember := members[parent]; isMember {
					delete(members, key)
					break
				}
				parent, ok = fc.getNarrowedFrom(parent)
			}
		}
	}
	removeNarrowed()
	for len(members) > fc.counter.parameters.MaximumSourceKeys {
		deepest, deepestDepth := Key(0), -1
		for key := range members {
			// The number of keys from which the key is
			// narrowed transitively.
			depth := 0
			for parent, ok := fc.getNarrowedFrom(key); ok && depth < len(fc.newOutcomes.Keys); parent, ok = fc.getNarrowedFrom(parent) {
				depth++
			}
			if depth > deepestDepth || (depth == deepestDepth && key > deepest) {
				deepest, deepestDepth = key, depth
			}
		}
		parent, ok := fc.getNarrowedFrom(deepest)
		if !ok {
			return nil, false
		}
		for key := range members {
			if keyParent, ok := fc.getNarrowedFrom(key); ok && keyParent == parent {
				delete(members, key)
			}
		}
		members[parent] = struct{}{}
		removeNarrowed()
	}
	return slices.Sorted(maps.Keys(members)), true
}

// FootprintReplay contains the work of a build without and with
// footprints, as counted by FootprintCounter.
type FootprintReplay struct {
	WithoutFootprints, WithFootprints BuildCost
}

// Thresholds of FootprintsPayOff(), as integer ratios.
const (
	// The tag resolves that footprints need to save for every tag
	// they write in addition, both summed over all builds, the
	// first one included.
	footprintSavedTagResolvesPerAdditionalTag = 2
	// The bytes that builds may write with footprints, in percent
	// of the bytes they write without them.
	footprintMaximumBytesWrittenPercent = 120
)

// FootprintsPayOff decides whether builds should use footprints, given
// the work of a series of builds without and with them, in the order in
// which they were performed. Footprints pay off if no build after the
// first resolves more tags or takes more rounds with them, if they save
// enough tag resolves for the tags they write in addition, and if they
// don't write many more bytes. The first build is a cold build, which
// only pays for footprints.
func FootprintsPayOff(replays []FootprintReplay) bool {
	if len(replays) < 2 {
		return false
	}
	additionalTagsWritten, savedTagResolves := 0, 0
	var bytesWrittenWithout, bytesWrittenWith int64
	for i, replay := range replays {
		without, with := replay.WithoutFootprints, replay.WithFootprints
		if i > 0 && (with.TagResolves > without.TagResolves || with.Rounds > without.Rounds) {
			return false
		}
		additionalTagsWritten += with.TagsWritten - without.TagsWritten
		savedTagResolves += without.TagResolves - with.TagResolves
		bytesWrittenWithout += without.BytesWritten
		bytesWrittenWith += with.BytesWritten
	}
	return footprintSavedTagResolvesPerAdditionalTag*additionalTagsWritten <= savedTagResolves &&
		100*bytesWrittenWith <= footprintMaximumBytesWrittenPercent*bytesWrittenWithout
}
