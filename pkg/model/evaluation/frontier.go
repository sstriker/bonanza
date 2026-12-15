package evaluation

import (
	"crypto/sha256"
	"slices"
)

// PROTOTYPE: the global frontier set ("G" in frontier-set.md).
//
// Frontier is a set of key types, grouped into tiers, that are never
// nested into the graphlets of their parents. Parents depend on keys
// of these types only through their key and value, as is the case for
// keys that are overridden. Every path from a key to a key in the
// frontier below it therefore passes through the key's hoisted
// dependencies.
//
// As this affects the shape of every graphlet that is written to the
// cache, the set is identified by a hash that is part of
// ActionTagKeyData. Builders using different sets don't share cache
// entries.
type Frontier struct {
	tiers    []FrontierTier
	keyTypes map[string]int
	hash     [sha256.Size]byte
}

// FrontierTier describes a tier of a Frontier: a group of key types
// that sit at a similar depth of the build graph (e.g., loading or
// analysis).
type FrontierTier struct {
	Name     string
	KeyTypes []string
}

// NewFrontier creates a Frontier, consisting of a list of tiers.
func NewFrontier(tiers []FrontierTier) *Frontier {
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
	return f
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
}

// frontierKeyState contains the properties of a key that pertain to
// the frontier.
type frontierKeyState struct {
	// The tier of the key's type, or -1 if the key's type is not
	// part of the frontier.
	tier int8
}

// isNeverNested returns whether the key's type is part of the
// frontier, meaning that it must never be nested into the graphlets
// of its parents.
func (fks *frontierKeyState) isNeverNested() bool {
	return fks.tier >= 0
}

// FrontierProvider may be implemented by a ComputerFactory to provide
// the Frontier that is used for computers that it creates.
type FrontierProvider interface {
	GetFrontier() *Frontier
}
