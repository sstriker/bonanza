package filesystem_test

import (
	"bytes"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestNewFileContentsEntryFromView(t *testing.T) {
	outgoingReferences := object.OutgoingReferencesList[object.LocalReference]{
		object.MustNewSHA256V1LocalReference("1111111111111111111111111111111111111111111111111111111111111111", 100, 0, 0, 0),
		object.MustNewSHA256V1LocalReference("2222222222222222222222222222222222222222222222222222222222222222", 200, 1, 1, 0),
	}
	decodableReference := func(index uint32) *model_core_pb.DecodableReferenceBuilder {
		return (&model_core_pb.DecodableReferenceBuilder{}).
			SetReference(new(model_core_pb.Reference(index))).
			SetDecodingParameters([]byte("params"))
	}
	newEntry := func(fileContents *model_filesystem_pb.FileContentsBuilder) (model_filesystem.FileContentsEntry[object.LocalReference], error) {
		var view model_filesystem_pb.FileContentsView
		if fileContents != nil {
			view = model_core.MustBuildView[model_filesystem_pb.FileContentsView](fileContents)
		}
		return model_filesystem.NewFileContentsEntry(model_core.NewMessage(view, outgoingReferences))
	}

	t.Run("Empty", func(t *testing.T) {
		// Files that are empty are not backed by any object.
		entry, err := newEntry(nil)
		require.NoError(t, err)
		require.Equal(t, uint64(0), entry.GetEndBytes())
		require.Nil(t, entry.GetReference())
	})

	t.Run("Chunk", func(t *testing.T) {
		entry, err := newEntry((&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetChunkReference(decodableReference(0).Build()).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(100).SetUtf8Stat(3).Build()).Build()))
		require.NoError(t, err)
		require.Equal(t, uint64(100), entry.GetEndBytes())
		require.Equal(t, uint64(3), uint64(entry.GetUTF8Stat()))
		require.Equal(t, util.Must(model_core.NewDecodable(outgoingReferences[0], []byte("params"))), *entry.GetReference())
	})

	t.Run("List", func(t *testing.T) {
		entry, err := newEntry((&model_filesystem_pb.FileContentsBuilder{}).SetParent((&model_filesystem_pb.FileContents_ParentBuilder{}).SetReference(decodableReference(1).Build()).SetSummary((&model_filesystem_pb.FileSummaryBuilder{}).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(300).Build()).Build()).Build()))
		require.NoError(t, err)
		require.Equal(t, uint64(300), entry.GetEndBytes())
		require.Equal(t, util.Must(model_core.NewDecodable(outgoingReferences[1], []byte("params"))), *entry.GetReference())
	})

	t.Run("Hole", func(t *testing.T) {
		entry, err := newEntry((&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetHole((&wellknown.EmptyBuilder{}).Build()).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(1000).Build()).Build()))
		require.NoError(t, err)
		require.Equal(t, uint64(1000), entry.GetEndBytes())
		require.Nil(t, entry.GetReference())
	})

	t.Run("ListContainingSlices", func(t *testing.T) {
		// Whether a list contains slices must be preserved when
		// converting the entry to its binary representation
		// and back, and when reconstructing file contents.
		entry, err := newEntry((&model_filesystem_pb.FileContentsBuilder{}).SetParent((&model_filesystem_pb.FileContents_ParentBuilder{}).SetReference(decodableReference(1).Build()).SetSummary((&model_filesystem_pb.FileSummaryBuilder{}).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(300).Build()).SetSparse(true).SetContainsSlices(true).Build()).Build()))
		require.NoError(t, err)

		decodedEntry, err := model_filesystem.NewFileContentsEntryFromBinary(
			bytes.NewReader(entry.AppendBinary(nil)),
			func(isFileContentsList bool) int {
				require.True(t, isFileContentsList)
				return len("params")
			},
		)
		require.NoError(t, err)
		require.Equal(t, entry, decodedEntry)

		fileContents, _ := model_core.SortAndSetReferences(model_filesystem.FileContentsEntryToBuilder(&decodedEntry))
		summary := fileContents.Message.GetParent().GetSummary()
		require.True(t, summary.GetSparse())
		require.True(t, summary.GetContainsSlices())
		rebuiltEntry, err := model_filesystem.NewFileContentsEntry(fileContents.Decay())
		require.NoError(t, err)
		require.Equal(t, entry, rebuiltEntry)
	})

	t.Run("SliceOfListContainingSlices", func(t *testing.T) {
		// Reading a byte of a file may require following at
		// most one slice. Slices of files that contain slices
		// themselves must therefore be rejected.
		_, err := model_filesystem.NewFileContentsList(
			model_core.NewMessage(
				model_core.MustBuildRepeatedMessage[model_filesystem_pb.FileContentsView](
					(&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).
						SetSlice((&model_filesystem_pb.FilePart_SliceBuilder{}).
							SetSource((&model_filesystem_pb.FileContentsBuilder{}).SetParent((&model_filesystem_pb.FileContents_ParentBuilder{}).SetReference(decodableReference(1).Build()).SetSummary((&model_filesystem_pb.FileSummaryBuilder{}).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(300).Build()).SetContainsSlices(true).Build()).Build()).Build()).
							SetRanges(protorecord.BuildRepeatedMessage(
								(&model_filesystem_pb.FilePart_Slice_RangeBuilder{}).SetOffsetBytes(0).SetSizeBytes(100).Build(),
							)).Build()).
						SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(100).Build()).Build()),
					(&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetChunkReference(decodableReference(0).Build()).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(100).Build()).Build()),
				),
				outgoingReferences,
			),
		)
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Part at index 0: Slice source contains slices"), err)
	})

	t.Run("Invalid", func(t *testing.T) {
		for name, fileContents := range map[string]*model_filesystem_pb.FileContentsBuilder{
			"NoData":            {},
			"NoLevel":           (&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(100).Build()).Build()),
			"ChunkWithHeight":   (&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetChunkReference(decodableReference(1).Build()).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(100).Build()).Build()),
			"ListWithoutHeight": (&model_filesystem_pb.FileContentsBuilder{}).SetParent((&model_filesystem_pb.FileContents_ParentBuilder{}).SetReference(decodableReference(0).Build()).SetSummary((&model_filesystem_pb.FileSummaryBuilder{}).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(300).Build()).Build()).Build()),
		} {
			t.Run(name, func(t *testing.T) {
				_, err := newEntry(fileContents)
				require.Equal(t, codes.InvalidArgument, status.Code(err), err)
			})
		}
	})
}
