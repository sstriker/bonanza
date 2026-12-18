package evaluation

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// FrontierTier describes a tier of a Frontier: a group of key types
// whose keys sit at a similar depth of the build graph (e.g., loading
// or analysis).
type FrontierTier struct {
	Name     string
	KeyTypes []string

	// The stop sets of the deep entries of keys in this tier,
	// ordered from coarse to fine. Each stop set is a list of names
	// of tiers. The empty stop set yields an entry whose cut
	// consists of all keys for which overrides are present (i.e., an
	// entry for the build as a whole).
	DeepStopSets [][]string
}

// StopSet is a set of tiers of a Frontier at which the cut of a deep
// entry stops. Keys for which overrides are present are part of every
// stop set, meaning that the cut of the empty stop set consists of
// those keys.
type StopSet struct {
	name  string
	tiers uint64
	hash  []byte
}

// isEmpty returns whether the stop set only contains the keys for
// which overrides are present. The cut of a key for such a stop set
// is the set of all keys for which overrides are present, meaning that
// no list of keys needs to be stored.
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

// Frontier is a set of key types, grouped into tiers, whose keys are
// never nested into the graphlets of their parents. Parents depend on
// keys of these types only through their keys and values, as is the
// case for keys that are overridden. Every path from a key to a key
// of the frontier below it therefore passes through the key's hoisted
// dependencies.
//
// As the frontier affects the shape of every graphlet that is written
// to the cache, the set of key types is identified by a hash that is
// part of ActionTagKeyData. Builders using different sets don't share
// cache entries. The names of tiers are not part of this hash, as
// they don't affect the shape of graphlets.
//
// Keys of these types may also have deep entries: cache entries keyed
// by the values of a cut far below the key, as opposed to the values
// of their hoisted dependencies. The cut of a key for a stop set is
// the set of nearest keys below it whose tiers are part of the stop
// set, or that are overridden (see stopsAt()). Stop sets are
// identified in the tag keys of deep entries, not in ActionTagKeyData,
// so that they can be changed without invalidating other entries.
// Which deep entries a key has only depends on its type, so that what
// is stored only depends on the keys and values involved.
//
// Keys of functions that are not pure (e.g., ones that execute
// commands) may have different values in different builds. Their
// types are part of a tier that every non-empty stop set contains,
// which is checked when generating the computer. Cache entries of
// keys depending on them, deep entries included, are therefore keyed
// by their values. Entries derived from different values are thus
// never combined. Deep entries for the empty stop set are the
// exception. They are only permitted for keys that no other key
// depends on, so that nothing else in a build depends on the values
// they embed.
type Frontier struct {
	tiers    []FrontierTier
	keyTypes map[string]int8
	hash     []byte

	// For every tier, the stop sets of the deep entries of keys in
	// that tier, ordered from coarse to fine, or nil if keys in that
	// tier have no deep entries. Stop sets containing the same
	// tiers are represented by the same StopSet.
	tierStopSets [][]*StopSet
}

// maximumFrontierTiers is the maximum number of tiers a Frontier may
// have.
const maximumFrontierTiers = 64

// NewFrontier creates a Frontier, consisting of a list of tiers. Tiers
// are listed from the bottom of the build graph to the top. Nil is
// returned if none of the tiers contain any key types, so that tag
// keys remain identical to the ones of builders without a frontier.
func NewFrontier(tiers []FrontierTier) (*Frontier, error) {
	if len(tiers) > maximumFrontierTiers {
		return nil, fmt.Errorf("frontier has %d tiers, while at most %d are supported", len(tiers), maximumFrontierTiers)
	}
	f := &Frontier{
		tiers:    tiers,
		keyTypes: map[string]int8{},
	}
	tierNames := map[string]struct{}{}
	for i, tier := range tiers {
		if _, ok := tierNames[tier.Name]; ok {
			return nil, fmt.Errorf("multiple tiers are named %#v", tier.Name)
		}
		tierNames[tier.Name] = struct{}{}
		for _, keyType := range tier.KeyTypes {
			if _, ok := f.keyTypes[keyType]; ok {
				return nil, fmt.Errorf("key type %s is part of multiple tiers", keyType)
			}
			f.keyTypes[keyType] = int8(i)
		}
	}
	if len(f.keyTypes) == 0 {
		return nil, nil
	}

	hasher := sha256.New()
	for _, keyType := range slices.Sorted(maps.Keys(f.keyTypes)) {
		hasher.Write([]byte(keyType))
		hasher.Write([]byte{0})
	}
	f.hash = hasher.Sum(nil)

	stopSets := map[uint64]*StopSet{}
	f.tierStopSets = make([][]*StopSet, len(tiers))
	for i, tier := range tiers {
		for _, tierNames := range tier.DeepStopSets {
			s, err := f.newStopSet(tierNames)
			if err != nil {
				return nil, fmt.Errorf("invalid stop set of tier %#v: %w", tier.Name, err)
			}
			if existing, ok := stopSets[s.tiers]; ok {
				s = existing
			} else {
				stopSets[s.tiers] = s
			}
			if n := len(f.tierStopSets[i]); n > 0 && (s == f.tierStopSets[i][n-1] || !f.tierStopSets[i][n-1].isSubsetOf(s)) {
				return nil, fmt.Errorf("stop sets of tier %#v are not ordered from coarse to fine", tier.Name)
			}
			f.tierStopSets[i] = append(f.tierStopSets[i], s)
		}
	}
	return f, nil
}

// newStopSet creates a StopSet, given the names of its tiers.
func (f *Frontier) newStopSet(tierNames []string) (*StopSet, error) {
	s := &StopSet{}
	for _, tierName := range tierNames {
		i := slices.IndexFunc(f.tiers, func(t FrontierTier) bool { return t.Name == tierName })
		if i < 0 {
			return nil, fmt.Errorf("unknown tier %#v", tierName)
		}
		s.tiers |= 1 << i
	}

	// Identify the stop set by the key types it contains, so that
	// its identity does not depend on how tiers are named or
	// numbered.
	var keyTypes []string
	var names []string
	for i, tier := range f.tiers {
		if s.tiers&(1<<i) != 0 {
			keyTypes = append(keyTypes, tier.KeyTypes...)
			names = append(names, tier.Name)
		}
	}
	if len(names) == 0 {
		s.name = "overrides"
	} else {
		s.name = strings.Join(names, "+")
	}
	slices.Sort(keyTypes)
	hasher := sha256.New()
	for _, keyType := range keyTypes {
		hasher.Write([]byte(keyType))
		hasher.Write([]byte{0})
	}
	s.hash = hasher.Sum(nil)
	return s, nil
}

// getStopSets returns the stop sets of the deep entries of keys in a
// given tier, ordered from coarse to fine.
func (f *Frontier) getStopSets(tier int8) []*StopSet {
	if f == nil || tier < 0 {
		return nil
	}
	return f.tierStopSets[tier]
}

// stopsAt returns whether the walk of a cut for a given stop set stops
// at a key of a given tier, meaning that the key is part of the cut.
//
// This is the case if the tier is part of the stop set. It is also the
// case if keys of the tier have deep entries, and the stop set is not
// contained in the coarsest of those. Such a key may have been
// obtained through a deep entry for that coarsest stop set, in which
// case the keys between it and its cut have not been evaluated, and
// the walk cannot continue below it. Stopping at it regardless of how
// its value was obtained makes cuts independent of which entries
// yielded a hit.
func (f *Frontier) stopsAt(stopSet *StopSet, tier int8) bool {
	if tier < 0 {
		return false
	}
	if stopSet.containsTier(tier) {
		return true
	}
	tierStopSets := f.tierStopSets[tier]
	return len(tierStopSets) > 0 && !stopSet.isSubsetOf(tierStopSets[0])
}

// GetFrontierKeyTypesHash returns a hash of the names of the key
// types of the frontier, which needs to be stored in ActionTagKeyData.
// Nil is returned if no frontier is used.
func (f *Frontier) GetFrontierKeyTypesHash() []byte {
	if f == nil {
		return nil
	}
	return f.hash
}

// getTier returns the index of the tier of a key type, or -1 if the
// key type is not part of the frontier.
func (f *Frontier) getTier(keyTypeName string) int8 {
	if f == nil {
		return -1
	}
	if tier, ok := f.keyTypes[keyTypeName]; ok {
		return tier
	}
	return -1
}
