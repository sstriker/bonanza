package evaluation

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWeakMap(t *testing.T) {
	// Values contain a pointer, so that they are not allocated
	// together with other values (see weak.Make()).
	type value struct{ next *value }
	m := newWeakMap[int, value]()
	for i := range 1000 {
		m.store(i, &value{})
	}
	live := &value{}
	m.store(-1, live)
	runtime.GC()

	// Values that have been garbage collected should no longer be
	// returned, while values that are referenced should.
	require.Nil(t, m.get(1))
	require.Same(t, live, m.get(-1))

	// Once the number of entries has doubled since the last sweep,
	// only the entries of values that are referenced should remain.
	for i := 1000; ; i++ {
		m.store(i, live)
		if len(m.entries) == m.liveEntriesAtSweep {
			break
		}
	}
	require.Len(t, m.entries, m.liveEntriesAtSweep)
	for _, v := range m.entries {
		require.Same(t, live, v.Value())
	}
	runtime.KeepAlive(live)
}
