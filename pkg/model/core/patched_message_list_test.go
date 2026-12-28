package core_test

import (
	"testing"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestPatchedMessageList(t *testing.T) {
	ctrl := gomock.NewController(t)

	references := []object.LocalReference{
		object.MustNewSHA256V1LocalReference("2d3fcf0e7bd5fe1e3c1b4a6ed1e6a9b5c1c1d84ae0a6e71fd3b69e14c35c1fb4", 100, 0, 0, 0),
		object.MustNewSHA256V1LocalReference("7c1b5ea9e3f2bc3ad6e36c1b16e2f1d0fa3a7cf1e7e0f8b0a1b6a7a6d1c2e3f4", 100, 0, 0, 0),
		object.MustNewSHA256V1LocalReference("b10e5b0c1a8b4a5d3c9f0e7d6c5b4a392817065f4e3d2c1b0a99887766554433", 100, 0, 0, 0),
	}

	// newList creates a list of messages "a", "b" and "c", each
	// containing a single reference.
	newList := func() (model_core.PatchedMessageList[string, model_core.ReferenceMetadata], []*MockReferenceMetadata) {
		var list model_core.PatchedMessageList[string, model_core.ReferenceMetadata]
		var metadata []*MockReferenceMetadata
		for i, message := range []string{"a", "b", "c"} {
			m := NewMockReferenceMetadata(ctrl)
			metadata = append(metadata, m)
			patcher := model_core.NewReferencePatcher[model_core.ReferenceMetadata]()
			patcher.AddReference(model_core.MetadataEntry[model_core.ReferenceMetadata]{
				LocalReference: references[i],
				Metadata:       m,
			})
			list.Append(model_core.NewPatchedMessage(message, patcher))
		}
		return list, metadata
	}

	t.Run("Merge", func(t *testing.T) {
		list, metadata := newList()
		merged := list.Merge()
		require.Equal(t, []string{"a", "b", "c"}, merged.Message)
		mergedReferences, mergedMetadata := merged.Patcher.SortAndSetReferences()
		require.Equal(t, object.OutgoingReferencesList[object.LocalReference](references), mergedReferences)
		require.Equal(t, []model_core.ReferenceMetadata{metadata[0], metadata[1], metadata[2]}, mergedMetadata)
	})

	t.Run("MoveAndDiscard", func(t *testing.T) {
		// Messages that are moved out of the list are owned by
		// the caller, and should not be discarded.
		list, metadata := newList()
		moved := list.Move(1)
		require.Equal(t, "b", moved.Message)

		metadata[0].EXPECT().Discard()
		metadata[2].EXPECT().Discard()
		list.Discard()

		metadata[1].EXPECT().Discard()
		moved.Discard()
	})

	t.Run("Slice", func(t *testing.T) {
		// Appending to the resulting list should not overwrite
		// messages in the original one.
		list, _ := newList()
		front := list.Slice(0, 1)
		front.Append(model_core.NewSimplePatchedMessage[model_core.ReferenceMetadata]("x"))
		require.Equal(t, []string{"a", "x"}, front.Messages)
		require.Len(t, front.Patchers, 2)
		require.Equal(t, []string{"a", "b", "c"}, list.Messages)
		mergedReferences, _ := list.Slice(1, 3).Merge().Patcher.SortAndSetReferences()
		require.Equal(t, object.OutgoingReferencesList[object.LocalReference](references[1:]), mergedReferences)
	})

	t.Run("DeleteFront", func(t *testing.T) {
		// Messages that are deleted should not be discarded.
		// The storage of the list should be reused.
		list, metadata := newList()
		messagesStorage, patchersStorage := &list.Messages[0], &list.Patchers[0]
		list.DeleteFront(1)
		require.Equal(t, []string{"b", "c"}, list.Messages)
		require.Same(t, messagesStorage, &list.Messages[0])
		require.Same(t, patchersStorage, &list.Patchers[0])

		metadata[1].EXPECT().Discard()
		metadata[2].EXPECT().Discard()
		list.Discard()
	})
}
