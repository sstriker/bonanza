package evaluation

import (
	"weak"
)

// weakMap maps keys to values that it refers to through weak pointers,
// so that it does not keep them in memory. Entries of values that have
// been garbage collected are removed once the number of entries has
// doubled since the last sweep. The cost of sweeping is thus amortized
// constant per value that is stored.
type weakMap[TKey comparable, TValue any] struct {
	entries map[TKey]weak.Pointer[TValue]
	// The number of entries after the last sweep.
	liveEntriesAtSweep int
}

func newWeakMap[TKey comparable, TValue any]() weakMap[TKey, TValue] {
	return weakMap[TKey, TValue]{
		entries: map[TKey]weak.Pointer[TValue]{},
	}
}

// get returns the value of a key, or nil if there is none or it has
// been garbage collected.
func (m *weakMap[TKey, TValue]) get(key TKey) *TValue {
	return m.entries[key].Value()
}

// store sets the value of a key. It returns true if it removed the
// entries of values that have been garbage collected, so that callers
// can remove what they keep for these entries.
func (m *weakMap[TKey, TValue]) store(key TKey, value *TValue) bool {
	m.entries[key] = weak.Make(value)
	if len(m.entries) <= 2*m.liveEntriesAtSweep {
		return false
	}
	for key, value := range m.entries {
		if value.Value() == nil {
			delete(m.entries, key)
		}
	}
	m.liveEntriesAtSweep = len(m.entries)
	return true
}
