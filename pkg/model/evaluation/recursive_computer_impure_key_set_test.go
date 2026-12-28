package evaluation

import (
	"fmt"
	"hash/maphash"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

func TestUnionImpureKeySets(t *testing.T) {
	// Claims of impure keys, sorted by key reference.
	claims := make([]*impureClaim[object.LocalReference], 6)
	for i := range claims {
		claims[i] = &impureClaim[object.LocalReference]{
			keyReference: object.MustNewSHA256V1LocalReference(fmt.Sprintf("%02x%062x", i, 0), 100, 0, 0, 0),
		}
	}
	rc := &RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]{
		impureKeySetsSeed: maphash.MakeSeed(),
		impureKeySets:     newWeakMap[uint64, impureKeySet[object.LocalReference]](),
	}
	set := func(indices ...int) *impureKeySet[object.LocalReference] {
		s := &impureKeySet[object.LocalReference]{}
		for _, i := range indices {
			s.claims = append(s.claims, claims[i])
		}
		return s
	}

	t.Run("Empty", func(t *testing.T) {
		require.Nil(t, rc.unionImpureKeySets(nil))
	})

	t.Run("Superset", func(t *testing.T) {
		// If one of the sets contains all others, it is
		// returned as is.
		a := set(0, 2, 4)
		b := set(2)
		c := set(0, 4)
		require.Same(t, a, rc.unionImpureKeySets([]*impureKeySet[object.LocalReference]{b, a, c}))
		require.Same(t, b, rc.unionImpureKeySets([]*impureKeySet[object.LocalReference]{b}))
	})

	t.Run("Merge", func(t *testing.T) {
		// Otherwise the sets are merged in key order, and equal
		// unions are the same set.
		union := rc.unionImpureKeySets([]*impureKeySet[object.LocalReference]{set(1, 3), set(0, 3, 5), set(2)})
		require.Equal(t, set(0, 1, 2, 3, 5).claims, union.claims)
		require.Same(t, union, rc.unionImpureKeySets([]*impureKeySet[object.LocalReference]{set(0, 2, 5), set(1, 2, 3)}))
		require.NotSame(t, union, rc.unionImpureKeySets([]*impureKeySet[object.LocalReference]{set(0, 2, 5), set(1, 4)}))
	})
}
