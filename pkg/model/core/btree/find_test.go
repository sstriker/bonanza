package btree_test

import (
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/model/core/btree"

	"github.com/stretchr/testify/require"
)

// parentOnlySummarizer is a summarizer that does not permit computing
// the summaries of leaves.
type parentOnlySummarizer struct {
	btree.NoSummarizer[wellknown.StringValueView]
}

func (parentOnlySummarizer) LeafFromView(wellknown.StringValueView) (struct{}, error) {
	panic("summaries of leaves should not be computed")
}

func TestFind(t *testing.T) {
	// Computing the summary of a leaf may be expensive. As the
	// summaries of nodes preceding the leaf are not returned, they
	// should not be computed.
	for _, value := range []string{"b", "d", "f", "h", "j"} {
		leaf, err := btree.Find(
			t.Context(),
			nil,
			newStringNodes("b", "d", "f", "h", "j"),
			btree.Summarizer[wellknown.StringValueView, wellknown.EmptyView, struct{}](parentOnlySummarizer{}),
			func(leaf wellknown.StringValueView) int {
				return strings.Compare(value, leaf.GetValue())
			},
			func(struct{}) int {
				panic("B-tree does not contain any parent nodes")
			},
		)
		require.NoError(t, err)
		require.Equal(t, value, leaf.Message.GetValue())
	}
}

func TestFindWithPredecessors(t *testing.T) {
	nodes := newStringNodes("b", "d", "f", "h", "j")
	find := func(value string) (wellknown.StringValueView, int) {
		predecessorsCount := 0
		leaf, err := btree.FindWithPredecessors(
			t.Context(),
			nil,
			nodes,
			btree.Summarizer[wellknown.StringValueView, wellknown.EmptyView, struct{}](btree.NoSummarizer[wellknown.StringValueView]{}),
			func(leaf wellknown.StringValueView) int {
				return strings.Compare(value, leaf.GetValue())
			},
			func(struct{}) int {
				panic("B-tree does not contain any parent nodes")
			},
			func(struct{}) {
				predecessorsCount++
			},
		)
		require.NoError(t, err)
		return leaf.Message, predecessorsCount
	}

	t.Run("Found", func(t *testing.T) {
		for i, value := range []string{"b", "d", "f", "h", "j"} {
			leaf, predecessorsCount := find(value)
			require.Equal(t, value, leaf.GetValue())
			require.Equal(t, i, predecessorsCount, value)
		}
	})

	t.Run("NotFound", func(t *testing.T) {
		// Predecessors should only be reported if a leaf is
		// found.
		for _, value := range []string{"a", "c", "k"} {
			leaf, predecessorsCount := find(value)
			require.False(t, leaf.IsSet())
			require.Zero(t, predecessorsCount, value)
		}
	})
}
