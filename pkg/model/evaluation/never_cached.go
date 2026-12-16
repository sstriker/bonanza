package evaluation

import (
	"crypto/sha256"
	"fmt"
	"slices"
)

// NeverCachedPlacement determines how keys whose types are never
// cached are placed in the graphlets of the keys that depend on them.
type NeverCachedPlacement int

const (
	// NeverCachedDisabled causes all keys to be cached, regardless
	// of whether their types are declared to be never cached.
	NeverCachedDisabled NeverCachedPlacement = iota
	// NeverCachedHoisted causes keys that are never cached to be
	// hoisted by their parents, like keys of the frontier. Cache
	// lookups of parents use their values, meaning that they are
	// recomputed whenever a parent is looked up.
	NeverCachedHoisted
	// NeverCachedNested causes keys that are never cached to
	// always be nested into the graphlets of their parents. Their
	// settled dependencies are hoisted instead, meaning that cache
	// lookups of parents don't need their values.
	NeverCachedNested
)

func (p NeverCachedPlacement) String() string {
	switch p {
	case NeverCachedDisabled:
		return "disabled"
	case NeverCachedHoisted:
		return "hoisted"
	case NeverCachedNested:
		return "nested"
	default:
		return fmt.Sprintf("NeverCachedPlacement(%d)", int(p))
	}
}

// NeverCachedKeyTypes is a set of key types whose values are never
// stored in the evaluation cache. Keys of these types are computed on
// demand: no tags are resolved or written for them, and no lookup
// results are created for them. Their values only end up in storage
// as part of the graphlets of their parents, if those nest them.
//
// Only key types of pure functions may be part of the set: functions
// whose values only depend on their keys and the values of their
// dependencies. Functions that execute commands, fetch files, or
// read anything else may yield different values when they are
// recomputed.
//
// As the set and its placement affect the shape of graphlets and
// which keys have cache entries at all, they are identified by a hash
// that is part of ActionTagKeyData. Builders using different sets
// don't share cache entries.
type NeverCachedKeyTypes struct {
	keyTypes  map[string]struct{}
	placement NeverCachedPlacement
	hash      [sha256.Size]byte
}

// NewNeverCachedKeyTypes creates a set of key types that are never
// cached. impureKeyTypes contains the key types of functions that are
// not pure, and the reason why. An error is returned if any of the
// key types is impure. Nil is returned if the placement is
// NeverCachedDisabled or no key types are provided, so that the tag
// keys remain identical to the ones of builders that cache all keys.
func NewNeverCachedKeyTypes(keyTypes []string, impureKeyTypes map[string]string, placement NeverCachedPlacement) (*NeverCachedKeyTypes, error) {
	switch placement {
	case NeverCachedDisabled:
		return nil, nil
	case NeverCachedHoisted, NeverCachedNested:
	default:
		return nil, fmt.Errorf("invalid placement %d", int(placement))
	}
	for _, keyType := range keyTypes {
		if reason, ok := impureKeyTypes[keyType]; ok {
			return nil, fmt.Errorf("key type %s cannot be never cached, as its function is not pure: %s", keyType, reason)
		}
	}
	if len(keyTypes) == 0 {
		return nil, nil
	}

	n := &NeverCachedKeyTypes{
		keyTypes:  make(map[string]struct{}, len(keyTypes)),
		placement: placement,
	}
	for _, keyType := range keyTypes {
		n.keyTypes[keyType] = struct{}{}
	}
	sortedKeyTypes := slices.Sorted(func(yield func(string) bool) {
		for keyType := range n.keyTypes {
			if !yield(keyType) {
				return
			}
		}
	})
	hasher := sha256.New()
	hasher.Write([]byte("never cached key types\x00"))
	hasher.Write([]byte(placement.String()))
	hasher.Write([]byte{0})
	for _, keyType := range sortedKeyTypes {
		hasher.Write([]byte(keyType))
		hasher.Write([]byte{0})
	}
	copy(n.hash[:], hasher.Sum(nil))
	return n, nil
}

// GetHash returns a hash of the key types and their placement. This
// needs to be part of ActionTagKeyData. Nil is returned if no key
// types are never cached.
func (n *NeverCachedKeyTypes) GetHash() []byte {
	if n == nil {
		return nil
	}
	return n.hash[:]
}

// GetKeyTypes returns the key types that are never cached, sorted by
// name.
func (n *NeverCachedKeyTypes) GetKeyTypes() []string {
	if n == nil {
		return nil
	}
	keyTypes := make([]string, 0, len(n.keyTypes))
	for keyType := range n.keyTypes {
		keyTypes = append(keyTypes, keyType)
	}
	slices.Sort(keyTypes)
	return keyTypes
}

// getPlacement returns how keys of a given type are placed, or
// NeverCachedDisabled if keys of the type are cached.
func (n *NeverCachedKeyTypes) getPlacement(keyTypeName string) NeverCachedPlacement {
	if n == nil {
		return NeverCachedDisabled
	}
	if _, ok := n.keyTypes[keyTypeName]; ok {
		return n.placement
	}
	return NeverCachedDisabled
}

// NeverCachedKeyTypesProvider may be implemented by a ComputerFactory
// to declare the key types of its functions that are never cached,
// and the key types of its functions that are not pure.
type NeverCachedKeyTypesProvider interface {
	GetNeverCachedKeyTypes() (neverCachedKeyTypes []string, impureKeyTypes map[string]string)
}

// WithoutKeyTypes returns a copy of the frontier from which a set of
// key types has been removed. Keys that are never cached have no
// cache entries, meaning that they cannot have deep entries either.
func (f *Frontier) WithoutKeyTypes(keyTypes []string) *Frontier {
	if f == nil {
		return nil
	}
	removed := false
	tiers := make([]FrontierTier, 0, len(f.tiers))
	for _, tier := range f.tiers {
		tier.KeyTypes = slices.DeleteFunc(slices.Clone(tier.KeyTypes), func(keyType string) bool {
			if slices.Contains(keyTypes, keyType) {
				removed = true
				return true
			}
			return false
		})
		tiers = append(tiers, tier)
	}
	if !removed {
		return f
	}
	return NewFrontierWithRepoCut(tiers, f.repoCut)
}

// SetNeverCachedKeyTypes sets the key types that are never cached by
// the RecursiveComputer. It must be called before any keys are
// created, and after the frontier is set. Key types may not be part
// of both.
func (rc *RecursiveComputer[TReference, TMetadata]) SetNeverCachedKeyTypes(neverCached *NeverCachedKeyTypes) {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	if len(rc.keys) > 0 {
		panic("never cached key types must be set before keys are created")
	}
	for keyType := range neverCached.getKeyTypesSeq() {
		if rc.frontier.getTier(keyType) >= 0 {
			panic("key type " + keyType + " is both part of the frontier and never cached")
		}
	}
	rc.neverCached = neverCached
}

func (n *NeverCachedKeyTypes) getKeyTypesSeq() func(yield func(string) bool) {
	return func(yield func(string) bool) {
		if n == nil {
			return
		}
		for keyType := range n.keyTypes {
			if !yield(keyType) {
				return
			}
		}
	}
}

// isNeverCached returns whether the key's type is never cached.
func (ks *KeyState[TReference, TMetadata]) isNeverCached() bool {
	return ks.neverCachedPlacement != NeverCachedDisabled
}

// isAlwaysHoisted returns whether the key must never be nested into
// the graphlets of its parents, either because it is part of the
// frontier, or because it is never cached and placed hoisted.
func (ks *KeyState[TReference, TMetadata]) isAlwaysHoisted() bool {
	return ks.isNeverNested() || ks.neverCachedPlacement == NeverCachedHoisted
}

// isAlwaysNested returns whether the key is never cached and must
// always be nested into the graphlets of its parents.
func (ks *KeyState[TReference, TMetadata]) isAlwaysNested() bool {
	return ks.neverCachedPlacement == NeverCachedNested
}
