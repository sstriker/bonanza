package evaluation

import (
	"crypto/sha256"
	"math/bits"
	"slices"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"
)

// PROTOTYPE: the global frontier set ("G" in frontier-set.md).
//
// Frontier is a set of key types, grouped into tiers, that are never
// nested into the graphlets of their parents, and through which the
// graphlets of their parents are never settled. Parents depend on keys
// of these types only through their key and value, as is the case for
// keys that are overridden.
//
// As this affects the shape of every graphlet that is written to the
// cache, the set is identified by a hash that is part of
// ActionTagKeyData. Builders using different sets don't share cache
// entries.
//
// Keys of these types, and the requested keys, may also have deep
// entries: cache entries keyed by the values of a cut far below the
// key, as opposed to the values of their hoisted dependencies. The cut
// of a key for a stop set is the set of nearest keys below it whose
// tiers are part of the stop set, or that are overridden. Stop sets are
// identified in the tag keys of deep entries, not in ActionTagKeyData,
// so that they can be changed without invalidating other entries.
type Frontier struct {
	tiers    []FrontierTier
	keyTypes map[string]int
	hash     [sha256.Size]byte

	// For every tier, the stop sets of the deep entries of keys in
	// that tier, ordered from coarse to fine, or nil if keys in
	// that tier have no deep entries.
	tierStopSets [][]*StopSet
	// Stop sets of the deep entries of requested keys, ordered
	// from coarse to fine.
	requestedKeyStopSets []*StopSet

	// PROTOTYPE: the empty stop set, whose cut consists of the
	// overridden keys. A deep entry for it is a whole-input entry
	// (fanout-design.md §3.2).
	wholeInputStopSet *StopSet
	// PROTOTYPE: the distinct non-empty stop sets of all deep
	// entries, ordered from coarse to fine. Whole-input entries of
	// keys in the frontier carry the key's cut for each of them
	// that does not contain the key's tier.
	summaryStopSets []*StopSet
	// PROTOTYPE: whether every key in the frontier has a
	// whole-input entry, and outcomes stop at keys in the
	// frontier. Keys in the frontier are then the units of
	// fan-out.
	wholeInputEntries bool
}

// FrontierTier describes a tier of a Frontier: a group of key types
// that sit at a similar depth of the build graph (e.g., loading or
// analysis).
type FrontierTier struct {
	Name     string
	KeyTypes []string

	// If set, keys of this tier have a deep entry whose cut stops
	// at keys belonging to the tiers with these names.
	DeepStopSet []string
}

// StopSet is a set of tiers of a Frontier at which the cut of a deep
// entry stops. Overridden keys are part of every stop set, so the
// empty stop set yields the overridden keys.
type StopSet struct {
	name  string
	tiers uint64
	hash  [sha256.Size]byte
}

// isEmpty returns whether the stop set only contains the overridden
// keys. The cut of a key for this stop set is then approximated by the
// set of all overridden keys, so that no list of keys needs to be
// stored.
func (s *StopSet) isEmpty() bool {
	return s.tiers == 0
}

// containsTier returns whether keys of a given tier are part of the
// stop set.
func (s *StopSet) containsTier(tier int8) bool {
	return tier >= 0 && s.tiers&(1<<tier) != 0
}

// isSubsetOf returns whether all tiers in the stop set are also part
// of another stop set.
func (s *StopSet) isSubsetOf(other *StopSet) bool {
	return s.tiers&^other.tiers == 0
}

// NewFrontier creates a Frontier, consisting of a list of tiers.
// requestedKeyStopSets contains the stop sets of the deep entries of
// requested keys, ordered from coarse to fine. Each stop set is a list
// of tier names.
func NewFrontier(tiers []FrontierTier, requestedKeyStopSets [][]string) *Frontier {
	f := &Frontier{
		tiers:    tiers,
		keyTypes: map[string]int{},
	}
	if len(tiers) > 64 {
		panic("too many tiers")
	}

	// Identify the set of key types that are never nested. Tiers
	// are not part of this, as they don't affect the shape of
	// graphlets.
	var allKeyTypes []string
	for i, tier := range tiers {
		for _, keyType := range tier.KeyTypes {
			if _, ok := f.keyTypes[keyType]; ok {
				panic("key type " + keyType + " is part of multiple tiers")
			}
			f.keyTypes[keyType] = i
			allKeyTypes = append(allKeyTypes, keyType)
		}
	}
	slices.Sort(allKeyTypes)
	hasher := sha256.New()
	hasher.Write([]byte("never nested key types\x00"))
	for _, keyType := range allKeyTypes {
		hasher.Write([]byte(keyType))
		hasher.Write([]byte{0})
	}
	copy(f.hash[:], hasher.Sum(nil))

	f.wholeInputStopSet = f.newStopSet(nil)
	f.tierStopSets = make([][]*StopSet, len(tiers))
	for i, tier := range tiers {
		if tier.DeepStopSet != nil {
			f.tierStopSets[i] = []*StopSet{f.newStopSet(tier.DeepStopSet)}
		}
	}
	for _, stopSet := range requestedKeyStopSets {
		if len(stopSet) == 0 {
			f.requestedKeyStopSets = append(f.requestedKeyStopSets, f.wholeInputStopSet)
		} else {
			f.requestedKeyStopSets = append(f.requestedKeyStopSets, f.newStopSet(stopSet))
		}
	}

	seenStopSets := map[uint64]struct{}{}
	for _, stopSets := range append(slices.Clone(f.tierStopSets), f.requestedKeyStopSets) {
		for _, stopSet := range stopSets {
			if _, ok := seenStopSets[stopSet.tiers]; !ok && !stopSet.isEmpty() {
				seenStopSets[stopSet.tiers] = struct{}{}
				f.summaryStopSets = append(f.summaryStopSets, stopSet)
			}
		}
	}
	slices.SortFunc(f.summaryStopSets, func(a, b *StopSet) int {
		return bits.OnesCount64(a.tiers) - bits.OnesCount64(b.tiers)
	})
	return f
}

// WithWholeInputEntries gives every key in the frontier a whole-input
// entry: a deep entry whose cut consists of the overridden keys, so
// that a key that was evaluated with the same inputs before can be
// obtained with a single lookup. It also causes outcomes of builds to
// stop at keys in the frontier. This makes keys in the frontier the
// units of fan-out (fanout-design.md §3.2, items 2 and 4).
//
// Whole-input entries are written for every key in the frontier,
// regardless of whether the key was evaluated by another builder, so
// that what is stored does not depend on scheduling.
func (f *Frontier) WithWholeInputEntries() *Frontier {
	f.wholeInputEntries = true
	for i := range f.tierStopSets {
		f.tierStopSets[i] = append([]*StopSet{f.wholeInputStopSet}, f.tierStopSets[i]...)
	}
	return f
}

// hasWholeInputEntries returns whether keys in the frontier have
// whole-input entries, making them units of fan-out.
func (f *Frontier) hasWholeInputEntries() bool {
	return f != nil && f.wholeInputEntries
}

func (f *Frontier) newStopSet(tierNames []string) *StopSet {
	s := &StopSet{}
	for _, tierName := range tierNames {
		i := slices.IndexFunc(f.tiers, func(t FrontierTier) bool { return t.Name == tierName })
		if i < 0 {
			panic("unknown tier " + tierName)
		}
		s.tiers |= 1 << i
	}

	// Identify the stop set by the key types it contains, so that
	// its identity does not depend on how tiers are named or
	// numbered.
	var keyTypes []string
	for i, tier := range f.tiers {
		if s.tiers&(1<<i) != 0 {
			keyTypes = append(keyTypes, tier.KeyTypes...)
			if s.name != "" {
				s.name += "+"
			}
			s.name += tier.Name
		}
	}
	if s.name == "" {
		s.name = "overrides"
	}
	slices.Sort(keyTypes)
	hasher := sha256.New()
	hasher.Write([]byte("stop set\x00"))
	for _, keyType := range keyTypes {
		hasher.Write([]byte(keyType))
		hasher.Write([]byte{0})
	}
	copy(s.hash[:], hasher.Sum(nil))
	return s
}

// GetNeverNestedKeyTypesHash returns a hash of the key types that are
// never nested. This needs to be part of ActionTagKeyData, as it
// affects the shape of graphlets. Nil is returned if no frontier is
// used, so that the tag keys remain identical to the ones of builders
// without a frontier.
func (f *Frontier) GetNeverNestedKeyTypesHash() []byte {
	if f == nil {
		return nil
	}
	return f.hash[:]
}

// getTier returns the tier of a key type, or -1 if keys of the type
// are not part of the frontier.
func (f *Frontier) getTier(keyTypeName string) int8 {
	if f == nil {
		return -1
	}
	if tier, ok := f.keyTypes[keyTypeName]; ok {
		return int8(tier)
	}
	return -1
}

// SetFrontier sets the frontier that is used by the RecursiveComputer.
// It must be called before any keys are created.
func (rc *RecursiveComputer[TReference, TMetadata]) SetFrontier(frontier *Frontier) {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	if len(rc.keys) > 0 {
		panic("frontier must be set before keys are created")
	}
	rc.frontier = frontier
	if frontier != nil {
		registerFrontierMetrics()
	}
}

// frontierKeyState contains the properties of a key that pertain to
// the frontier.
type frontierKeyState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	// Deep entries of the key, per stop set, that have been
	// written or obtained through a hit. These are used to compute
	// cuts of parents more efficiently, and to let deep entries of
	// parents refer to them. Protected by the RecursiveComputer's
	// lock.
	deepEntries map[*StopSet]deepEntry[TReference, TMetadata]

	// Cuts of the key that have been computed, per stop set. Only
	// kept for keys in the frontier, so that walks of parents that
	// pass through the key for a stop set that does not contain its
	// tier do not need to visit the keys below it again. Protected
	// by the RecursiveComputer's lock.
	computedCuts map[*StopSet]computedCut[TReference, TMetadata]

	// The tier of the key's type, or -1 if the key's type is not
	// part of the frontier.
	tier int8

	// Whether the key is requested, meaning that it has the deep
	// entries of requested keys.
	isRequested bool
}

// isNeverNested returns whether the key's type is part of the
// frontier, meaning that it must never be nested into the graphlets
// of its parents.
func (fks *frontierKeyState[TReference, TMetadata]) isNeverNested() bool {
	return fks.tier >= 0
}

// FrontierProvider may be implemented by a ComputerFactory to provide
// the Frontier that is used for computers that it creates.
type FrontierProvider interface {
	GetFrontier() *Frontier
}
