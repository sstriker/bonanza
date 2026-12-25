package evaluation

import (
	"bytes"
	"hash/maphash"
	"slices"
	"sync"
	"sync/atomic"

	model_core "bonanza.build/pkg/model/core"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
)

// footprintKey is a key that is part of the footprint of other keys:
// a source key or a value leaf. Footprints refer to keys through these,
// instead of through their key states, so that they don't keep key
// states in memory. They are interned by key reference, for as long as
// a set of keys of footprints, a list of keys of footprint entries that
// has been read, or a key narrowed from it refers to it.
type footprintKey[TReference any] struct {
	reference object.LocalReference
	// The message of the key, which lists of footprints that are
	// written to storage contain.
	message model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]
	isTree  bool
	// For tree keys that are narrowed from another key: that key,
	// and the number of keys from which it is narrowed transitively.
	parent *footprintKey[TReference]
	depth  uint32

	// The footprints consisting of just the key, as a source key
	// and as a value leaf, once needed. Protected by the lock of
	// footprintSets.
	sourceKeyFootprint, valueLeafFootprint *footprint[TReference]

	// The reference of the DependenciesHashRecord message of the
	// value of the key in this evaluation, once the key has been
	// evaluated. Footprint entries hash these, so that they can be
	// written after the key state has been forgotten.
	valueRecordReference atomic.Pointer[object.LocalReference]
}

// isNarrowedFrom returns whether a key is one of a set of source keys,
// or is narrowed from one of them. The set must be sorted.
func (k *footprintKey[TReference]) isNarrowedFrom(sourceKeys *footprintKeySet[TReference]) bool {
	for ; k != nil; k = k.parent {
		if sourceKeys.contains(k) {
			return true
		}
	}
	return false
}

// compareFootprintKeys orders keys of footprints by key reference.
func compareFootprintKeys[TReference any](a, b *footprintKey[TReference]) int {
	return bytes.Compare(a.reference.GetRawReference(), b.reference.GetRawReference())
}

// footprintKeySet is a set of keys of footprints, sorted by key
// reference. Sets are immutable. They are interned, so that equal sets
// are usually the same pointer.
type footprintKeySet[TReference any] struct {
	keys []*footprintKey[TReference]

	// The object holding the list of the keys, once it has been
	// written. Lists are written when the first footprint entry
	// referring to them is written.
	listReference atomic.Pointer[model_core.Decodable[TReference]]
}

func (s *footprintKeySet[TReference]) contains(k *footprintKey[TReference]) bool {
	_, ok := slices.BinarySearchFunc(s.keys, k, compareFootprintKeys[TReference])
	return ok
}

// isSubsetOf returns whether all keys of a set are contained in
// another set.
func (s *footprintKeySet[TReference]) isSubsetOf(other *footprintKeySet[TReference]) bool {
	if s == other {
		return true
	}
	for i, j := 0, 0; i < len(s.keys); i++ {
		for j < len(other.keys) && compareFootprintKeys(other.keys[j], s.keys[i]) < 0 {
			j++
		}
		if j == len(other.keys) || other.keys[j] != s.keys[i] {
			return false
		}
	}
	return true
}

// footprint is a cut through everything a key read: the source keys
// that it reads at most, coarsened to directories, and the value leaves
// whose values stand for everything below them. Value leaves are split
// into the ones that are tree keys (e.g., roots of repositories) and
// other ones, so that sets of either are shared by more footprints.
type footprint[TReference any] struct {
	sourceKeys       *footprintKeySet[TReference]
	treeValueLeaves  *footprintKeySet[TReference]
	otherValueLeaves *footprintKeySet[TReference]
}

// determines returns whether a footprint determines the value of a key:
// the key is one of its value leaves, or one of its source keys or
// narrowed from one.
func (fp *footprint[TReference]) determines(k *footprintKey[TReference]) bool {
	return fp.treeValueLeaves.contains(k) || fp.otherValueLeaves.contains(k) || k.isNarrowedFrom(fp.sourceKeys)
}

// isWithin returns whether a footprint lies within another one: all of
// its value leaves are value leaves of the other one, and all of its
// source keys are source keys of the other one or narrowed from them.
func (fp *footprint[TReference]) isWithin(other *footprint[TReference]) bool {
	if fp == other {
		return true
	}
	if !fp.treeValueLeaves.isSubsetOf(other.treeValueLeaves) || !fp.otherValueLeaves.isSubsetOf(other.otherValueLeaves) {
		return false
	}
	for _, k := range fp.sourceKeys.keys {
		if !k.isNarrowedFrom(other.sourceKeys) {
			return false
		}
	}
	return true
}

// keyFootprint describes the role of an evaluated key in the footprints
// of the keys depending on it.
type keyFootprint[TReference any] struct {
	// The footprint of the key itself, from which the footprint
	// entry of the key is written. Nil if the key has none.
	own *footprint[TReference]
	// The footprint that keys depending on this key inherit from
	// it. For value leaves, this consists of the key itself. Nil if
	// keys depending on this key have no footprint.
	inherited *footprint[TReference]
	// Whether the value of the key stands for everything it read.
	isValueLeaf bool

	// The impure keys below the key, down to its value leaves, if
	// there are at most as many as permitted. Value leaves pass
	// none of them to the keys depending on them.
	impureKeysBelow      *impureKeySet[TReference]
	impureKeysBelowKnown bool

	// The FootprintHit object of the key, once it has been written
	// or read.
	hitReference atomic.Pointer[model_core.Decodable[TReference]]
}

// getInheritedImpureKeysBelow returns the impure keys that keys depending
// on this key inherit from it.
func (kf *keyFootprint[TReference]) getInheritedImpureKeysBelow() (*impureKeySet[TReference], bool) {
	if kf.isValueLeaf {
		return nil, true
	}
	return kf.impureKeysBelow, kf.impureKeysBelowKnown
}

// footprintSets interns the keys and sets of which footprints consist.
// They are held through weak pointers, so that keys and sets that no
// footprint refers to anymore, such as those of keys that a build with
// a bound on resident keys has forgotten, are garbage collected.
type footprintSets[TReference object.BasicReference] struct {
	referenceFormat    object.ReferenceFormat
	maximumSourceKeys  int
	maximumValueLeaves int
	narrowedFrom       func(key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) (model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], bool)
	seed               maphash.Seed
	emptySet           *footprintKeySet[TReference]

	lock sync.Mutex
	keys weakMap[object.LocalReference, footprintKey[TReference]]
	// Sets by the hash of the references of their keys. A set
	// whose hash equals that of another set replaces it, as sets
	// are interned to share them, not to compare them.
	sets weakMap[uint64, footprintKeySet[TReference]]
}

func newFootprintSets[TReference object.BasicReference](
	referenceFormat object.ReferenceFormat,
	maximumSourceKeys, maximumValueLeaves int,
	narrowedFrom func(key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) (model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], bool),
) *footprintSets[TReference] {
	return &footprintSets[TReference]{
		referenceFormat:    referenceFormat,
		maximumSourceKeys:  maximumSourceKeys,
		maximumValueLeaves: maximumValueLeaves,
		narrowedFrom:       narrowedFrom,
		seed:               maphash.MakeSeed(),
		emptySet:           &footprintKeySet[TReference]{},
		keys:               newWeakMap[object.LocalReference, footprintKey[TReference]](),
		sets:               newWeakMap[uint64, footprintKeySet[TReference]](),
	}
}

// getKey returns the interned key of footprints for a given key. For
// tree keys, the keys from which it is narrowed are interned as well.
func (fs *footprintSets[TReference]) getKey(reference object.LocalReference, message model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], isTree bool) *footprintKey[TReference] {
	fs.lock.Lock()
	defer fs.lock.Unlock()
	return fs.getKeyLocked(reference, message, isTree)
}

func (fs *footprintSets[TReference]) getKeyLocked(reference object.LocalReference, message model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], isTree bool) *footprintKey[TReference] {
	if k := fs.keys.get(reference); k != nil {
		return k
	}
	k := &footprintKey[TReference]{
		reference: reference,
		message:   message,
		isTree:    isTree,
	}
	if isTree {
		if parentMessage, ok := fs.narrowedFrom(message); ok {
			// The reference of the key could be computed, so
			// the same holds for that of the key it is
			// narrowed from.
			parentReference := util.Must(model_core.ComputeTopLevelMessageReference(parentMessage, fs.referenceFormat))
			k.parent = fs.getKeyLocked(parentReference, parentMessage, true)
			k.depth = k.parent.depth + 1
		}
	}
	fs.keys.store(reference, k)
	return k
}

// lookUpKey returns the interned key of footprints for a given key, if
// the key is part of any footprint.
func (fs *footprintSets[TReference]) lookUpKey(reference object.LocalReference) (*footprintKey[TReference], bool) {
	fs.lock.Lock()
	defer fs.lock.Unlock()
	k := fs.keys.get(reference)
	return k, k != nil
}

// recordValue records the value that a key has in this evaluation in
// its key of footprints, if footprints refer to it.
func (fs *footprintSets[TReference]) recordValue(reference, valueRecordReference object.LocalReference) {
	if k, ok := fs.lookUpKey(reference); ok {
		k.valueRecordReference.Store(&valueRecordReference)
	}
}

// internSet returns the set containing the provided keys, which must be
// sorted by key reference.
func (fs *footprintSets[TReference]) internSet(keys []*footprintKey[TReference]) *footprintKeySet[TReference] {
	if len(keys) == 0 {
		return fs.emptySet
	}
	var hash maphash.Hash
	hash.SetSeed(fs.seed)
	for _, k := range keys {
		hash.Write(k.reference.GetRawReference())
	}
	sum := hash.Sum64()

	fs.lock.Lock()
	defer fs.lock.Unlock()
	if set := fs.sets.get(sum); set != nil && slices.Equal(set.keys, keys) {
		return set
	}
	set := &footprintKeySet[TReference]{keys: keys}
	fs.sets.store(sum, set)
	return set
}

// getSourceKeyFootprint returns the footprint of a source key, which
// consists of just the key itself.
func (fs *footprintSets[TReference]) getSourceKeyFootprint(k *footprintKey[TReference]) *footprint[TReference] {
	set := fs.internSet([]*footprintKey[TReference]{k})
	fs.lock.Lock()
	defer fs.lock.Unlock()
	if k.sourceKeyFootprint == nil {
		k.sourceKeyFootprint = &footprint[TReference]{
			sourceKeys:       set,
			treeValueLeaves:  fs.emptySet,
			otherValueLeaves: fs.emptySet,
		}
	}
	return k.sourceKeyFootprint
}

// getValueLeafFootprint returns the footprint that keys depending on a
// value leaf inherit from it, which consists of just the key itself.
func (fs *footprintSets[TReference]) getValueLeafFootprint(k *footprintKey[TReference]) *footprint[TReference] {
	set := fs.internSet([]*footprintKey[TReference]{k})
	fs.lock.Lock()
	defer fs.lock.Unlock()
	if k.valueLeafFootprint == nil {
		fp := &footprint[TReference]{
			sourceKeys:       fs.emptySet,
			treeValueLeaves:  fs.emptySet,
			otherValueLeaves: fs.emptySet,
		}
		if k.isTree {
			fp.treeValueLeaves = set
		} else {
			fp.otherValueLeaves = set
		}
		k.valueLeafFootprint = fp
	}
	return k.valueLeafFootprint
}

// isSourceKeyFootprint returns whether a footprint is the one of a
// source key, consisting of just that key.
func (fp *footprint[TReference]) isSourceKeyFootprint(reference object.LocalReference) bool {
	return len(fp.sourceKeys.keys) == 1 && fp.sourceKeys.keys[0].reference == reference && len(fp.treeValueLeaves.keys) == 0 && len(fp.otherValueLeaves.keys) == 0
}

// mergeFootprintKeys returns the union of sorted lists of keys. If the
// union is equal to a, a is returned.
func mergeFootprintKeys[TReference any](a, b []*footprintKey[TReference]) []*footprintKey[TReference] {
	extra := 0
	for i, j := 0, 0; j < len(b); {
		if i == len(a) {
			extra += len(b) - j
			break
		}
		if c := compareFootprintKeys(a[i], b[j]); c < 0 {
			i++
		} else if c > 0 {
			extra++
			j++
		} else {
			i++
			j++
		}
	}
	if extra == 0 {
		return a
	}
	union := make([]*footprintKey[TReference], 0, len(a)+extra)
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if c := compareFootprintKeys(a[i], b[j]); c < 0 {
			union = append(union, a[i])
			i++
		} else if c > 0 {
			union = append(union, b[j])
			j++
		} else {
			union = append(union, a[i])
			i++
			j++
		}
	}
	union = append(union, a[i:]...)
	return append(union, b[j:]...)
}

// unionSets returns the union of sets of keys. If the union is equal to
// one of the sets, that set is returned.
func (fs *footprintSets[TReference]) unionSets(sets []*footprintKeySet[TReference]) *footprintKeySet[TReference] {
	largest := fs.emptySet
	for _, set := range sets {
		if len(set.keys) > len(largest.keys) {
			largest = set
		}
	}
	union := largest.keys
	for _, set := range sets {
		if set != largest {
			union = mergeFootprintKeys(union, set.keys)
		}
	}
	if len(union) == len(largest.keys) {
		return largest
	}
	return fs.internSet(union)
}

// coarsen reduces a set of source keys, so that it contains no key that
// is narrowed from another key of the set, and at most the maximum
// number of keys. While there are too many, the key that is narrowed
// from the most other keys (the highest key reference among equals) is
// replaced by the key it is narrowed from, together with all other keys
// narrowed from that key. False is returned if the set can't be reduced
// to the maximum number of keys.
func (fs *footprintSets[TReference]) coarsen(set *footprintKeySet[TReference]) (*footprintKeySet[TReference], bool) {
	members := make(map[*footprintKey[TReference]]struct{}, len(set.keys))
	for _, k := range set.keys {
		members[k] = struct{}{}
	}
	removeNarrowed := func() {
		for k := range members {
			for ancestor := k.parent; ancestor != nil; ancestor = ancestor.parent {
				if _, ok := members[ancestor]; ok {
					delete(members, k)
					break
				}
			}
		}
	}
	removeNarrowed()
	for len(members) > fs.maximumSourceKeys {
		var deepest *footprintKey[TReference]
		for k := range members {
			if deepest == nil || k.depth > deepest.depth || (k.depth == deepest.depth && compareFootprintKeys(k, deepest) > 0) {
				deepest = k
			}
		}
		parent := deepest.parent
		if parent == nil {
			return nil, false
		}
		for k := range members {
			if k.parent == parent {
				delete(members, k)
			}
		}
		members[parent] = struct{}{}
		removeNarrowed()
	}
	if len(members) == len(set.keys) {
		return set, true
	}
	keys := make([]*footprintKey[TReference], 0, len(members))
	for k := range members {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, compareFootprintKeys[TReference])
	return fs.internSet(keys), true
}

// union returns the union of the footprints that keys depending on a
// set of keys inherit from them, with its source keys coarsened. False
// is returned if the union has more value leaves than permitted, or if
// its source keys can't be coarsened to the maximum number.
func (fs *footprintSets[TReference]) union(footprints []*footprint[TReference]) (*footprint[TReference], bool) {
	if len(footprints) == 1 {
		return footprints[0], true
	}
	sourceKeys := make([]*footprintKeySet[TReference], 0, len(footprints))
	treeValueLeaves := make([]*footprintKeySet[TReference], 0, len(footprints))
	otherValueLeaves := make([]*footprintKeySet[TReference], 0, len(footprints))
	for _, fp := range footprints {
		sourceKeys = append(sourceKeys, fp.sourceKeys)
		treeValueLeaves = append(treeValueLeaves, fp.treeValueLeaves)
		otherValueLeaves = append(otherValueLeaves, fp.otherValueLeaves)
	}
	union := &footprint[TReference]{
		treeValueLeaves:  fs.unionSets(treeValueLeaves),
		otherValueLeaves: fs.unionSets(otherValueLeaves),
	}
	if len(union.treeValueLeaves.keys)+len(union.otherValueLeaves.keys) > fs.maximumValueLeaves {
		return nil, false
	}
	var ok bool
	union.sourceKeys, ok = fs.coarsen(fs.unionSets(sourceKeys))
	if !ok {
		return nil, false
	}
	// Reuse a footprint that is equal to the union, so that keys
	// that inherit the footprint of a single dependency don't
	// allocate a new one.
	for _, fp := range footprints {
		if fp.sourceKeys == union.sourceKeys && fp.treeValueLeaves == union.treeValueLeaves && fp.otherValueLeaves == union.otherValueLeaves {
			return fp, true
		}
	}
	return union, true
}
