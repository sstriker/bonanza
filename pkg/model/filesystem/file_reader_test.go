package filesystem_test

import (
	"bytes"
	"io"
	"math"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.uber.org/mock/gomock"
)

func TestFileReader(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)

	fileContentsListReader := NewMockFileContentsListReaderForTesting(ctrl)
	chunkReader := NewMockFileChunkReaderForTesting(ctrl)
	fileReader := model_filesystem.NewFileReader(
		fileContentsListReader,
		chunkReader,
		semaphore.NewWeighted(1),
	)

	t.Run("ChunkReadFailure", func(t *testing.T) {
		chunkReader.EXPECT().ReadObject(
			gomock.Any(),
			util.Must(
				model_core.NewDecodable(
					object.MustNewSHA256V1LocalReference("629db2c2c2a8ae9445ffed22cbf2f3b5a89d7062a7eb4cbdf369217b10e99838", 1337, 0, 0, 0),
					[]byte{0x15, 0x0d, 0x94, 0xec, 0x02, 0xee, 0x19, 0xbd},
				),
			),
		).Return(nil, status.Error(codes.Internal, "Server offline"))

		_, err := fileReader.FileReadAll(
			ctx,
			util.Must(
				model_filesystem.NewFileContentsEntry(
					model_core.NewMessage(
						model_core.MustBuildView[model_filesystem_pb.FileContentsView]((&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetChunkReference((&model_core_pb.DecodableReferenceBuilder{}).
							SetReference(new(model_core_pb.Reference(0))).
							SetDecodingParameters([]byte{0x15, 0x0d, 0x94, 0xec, 0x02, 0xee, 0x19, 0xbd}).Build()).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(1337).Build()).Build())),
						object.OutgoingReferencesList[object.LocalReference]{
							object.MustNewSHA256V1LocalReference("629db2c2c2a8ae9445ffed22cbf2f3b5a89d7062a7eb4cbdf369217b10e99838", 1337, 0, 0, 0),
						},
					),
				),
			),
		)
		testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Failed to read chunk with reference Yp2ywsKorpRF_-0iy_LztaidcGKn60y982khexDpmDg5BQAAAAAAAA.FQ2U7ALuGb0: Server offline"), err)
	})

	t.Run("ChunkSizeMismatch", func(t *testing.T) {
		// File contents messages contain the size of the
		// decoded chunk they reference. This information is
		// needed to perform random access. We should fail if
		// the size in the file contents message does not match
		// reality.
		chunkReader.EXPECT().ReadObject(
			gomock.Any(),
			util.Must(
				model_core.NewDecodable(
					object.MustNewSHA256V1LocalReference("2b6082b00a6f0bfc5f766b1a94dcb7f1597d0e101ac45ad4500f1e7afa8c2b2c", 100, 0, 0, 0),
					[]byte{0x8e, 0x4f, 0xe8, 0x3a, 0x40, 0xc3, 0xd6, 0x14},
				),
			),
		).Return([]byte("This text is not 100 bytes long"), nil)

		_, err := fileReader.FileReadAll(
			ctx,
			util.Must(
				model_filesystem.NewFileContentsEntry(
					model_core.NewMessage(
						model_core.MustBuildView[model_filesystem_pb.FileContentsView]((&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetChunkReference((&model_core_pb.DecodableReferenceBuilder{}).
							SetReference(new(model_core_pb.Reference(0))).
							SetDecodingParameters([]byte{0x8e, 0x4f, 0xe8, 0x3a, 0x40, 0xc3, 0xd6, 0x14}).Build()).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(100).Build()).Build())),
						object.OutgoingReferencesList[object.LocalReference]{
							object.MustNewSHA256V1LocalReference("2b6082b00a6f0bfc5f766b1a94dcb7f1597d0e101ac45ad4500f1e7afa8c2b2c", 100, 0, 0, 0),
						},
					),
				),
			),
		)
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Chunk with reference K2CCsApvC_xfdmsalNy38Vl9DhAaxFrUUA8eevqMKyxkAAAAAAAAAA.jk_oOkDD1hQ is 31 bytes in size, while 100 bytes were expected"), err)
	})

	t.Run("ChunkSuccess", func(t *testing.T) {
		chunkReader.EXPECT().ReadObject(
			gomock.Any(),
			util.Must(
				model_core.NewDecodable(
					object.MustNewSHA256V1LocalReference("820a668d28c9d9180aee73b05cdc29241aa7693da205826186fd9c6f01de9c4c", 20, 0, 0, 0),
					[]byte{0xd3, 0x87, 0xbe, 0x10, 0x4d, 0x70, 0x1d, 0x76},
				),
			),
		).Return([]byte("Hello world"), nil)

		data, err := fileReader.FileReadAll(
			ctx,
			util.Must(
				model_filesystem.NewFileContentsEntry(
					model_core.NewMessage(
						model_core.MustBuildView[model_filesystem_pb.FileContentsView]((&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetChunkReference((&model_core_pb.DecodableReferenceBuilder{}).
							SetReference(new(model_core_pb.Reference(0))).
							SetDecodingParameters([]byte{0xd3, 0x87, 0xbe, 0x10, 0x4d, 0x70, 0x1d, 0x76}).Build()).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(11).Build()).Build())),
						object.OutgoingReferencesList[object.LocalReference]{
							object.MustNewSHA256V1LocalReference("820a668d28c9d9180aee73b05cdc29241aa7693da205826186fd9c6f01de9c4c", 20, 0, 0, 0),
						},
					),
				),
			),
		)
		require.NoError(t, err)
		require.Equal(t, []byte("Hello world"), data)
	})

	t.Run("FileContentsListReadFailure", func(t *testing.T) {
		fileContentsListReader.EXPECT().ReadObject(
			gomock.Any(),
			util.Must(
				model_core.NewDecodable(
					object.MustNewSHA256V1LocalReference("c7b9eaba808f3583711c385e0cf959b11e78a6e076bbe3b292e4e118aca4c2e0", 2000, 1, 2, 0),
					[]byte{0x8c, 0xf5, 0x2b, 0x6e, 0x9b, 0xaf, 0xa7, 0x86},
				),
			),
		).Return(nil, status.Error(codes.Internal, "Server offline"))

		_, err := fileReader.FileReadAll(
			ctx,
			util.Must(
				model_filesystem.NewFileContentsEntry(
					model_core.NewMessage(
						model_core.MustBuildView[model_filesystem_pb.FileContentsView]((&model_filesystem_pb.FileContentsBuilder{}).SetParent((&model_filesystem_pb.FileContents_ParentBuilder{}).SetReference((&model_core_pb.DecodableReferenceBuilder{}).
							SetReference(new(model_core_pb.Reference(0))).
							SetDecodingParameters([]byte{0x8c, 0xf5, 0x2b, 0x6e, 0x9b, 0xaf, 0xa7, 0x86}).Build()).SetSummary((&model_filesystem_pb.FileSummaryBuilder{}).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(2000).Build()).Build()).Build())),
						object.OutgoingReferencesList[object.LocalReference]{
							object.MustNewSHA256V1LocalReference("c7b9eaba808f3583711c385e0cf959b11e78a6e076bbe3b292e4e118aca4c2e0", 2000, 1, 2, 0),
						},
					),
				),
			),
		)
		testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Failed to read file contents list with reference x7nquoCPNYNxHDheDPlZsR54puB2u-OykuThGKykwuDQBwABAgAAAA.jPUrbpuvp4Y: Server offline"), err)
	})

	t.Run("Slice", func(t *testing.T) {
		// A file consisting of a chunk, followed by a slice of
		// two ranges of another file, the first followed by a
		// suffix, and a hole. As the ranges are close together,
		// the chunk of the source file should only be read
		// once.
		listReference := object.MustNewSHA256V1LocalReference("3a1f5c7e9b2d4f6a8c0e1d3b5f7a9c2e4d6f8b0a1c3e5d7f9b2a4c6e8d0f1a3b", 300, 1, 2, 0)
		chunkReference := object.MustNewSHA256V1LocalReference("5e7a9c1b3d5f7e9a2c4e6b8d0f1a3c5e7b9d2f4a6c8e0b1d3f5a7c9e2b4d6f8a", 5, 0, 0, 0)
		sourceReference := object.MustNewSHA256V1LocalReference("9c2e4a6b8d0f1c3e5a7b9d2f4e6a8c0b1d3f5e7a9c2b4d6f8e0a1c3b5d7f9e2a", 10, 0, 0, 0)
		newStats := func(sizeBytes uint64) *model_filesystem_pb.FileContentsStatsBuilder {
			return (&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(sizeBytes)
		}
		newChunkReference := func(index uint32) *model_core_pb.DecodableReferenceBuilder {
			return (&model_core_pb.DecodableReferenceBuilder{}).SetReference(new(model_core_pb.Reference(index)))
		}
		fileContentsListReader.EXPECT().ReadObject(gomock.Any(), util.Must(model_core.NewDecodable(listReference, nil))).Return(
			util.Must(model_filesystem.NewFileContentsList(
				model_core.NewMessage(
					model_core.MustBuildRepeatedMessage[model_filesystem_pb.FileContentsView](
						(&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).
							SetChunkReference(newChunkReference(0).Build()).
							SetStats(newStats(5).Build()).Build()),
						(&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).
							SetSlice((&model_filesystem_pb.FilePart_SliceBuilder{}).
								SetSource((&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).
									SetChunkReference(newChunkReference(1).Build()).
									SetStats(newStats(10).Build()).Build()).Build()).
								SetRanges(protorecord.BuildRepeatedMessage(
									(&model_filesystem_pb.FilePart_Slice_RangeBuilder{}).SetOffsetBytes(2).SetSizeBytes(3).SetSuffix([]byte("X")).Build(),
									(&model_filesystem_pb.FilePart_Slice_RangeBuilder{}).SetOffsetBytes(7).SetSizeBytes(2).Build(),
								)).Build()).
							SetStats(newStats(6).Build()).Build()),
						(&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).
							SetHole((&wellknown.EmptyBuilder{}).Build()).
							SetStats(newStats(4).Build()).Build()),
					),
					object.OutgoingReferencesList[object.LocalReference]{chunkReference, sourceReference},
				),
			)), nil,
		).Times(3)
		chunkReader.EXPECT().ReadObject(gomock.Any(), util.Must(model_core.NewDecodable(chunkReference, nil))).Return([]byte("12345"), nil)
		chunkReader.EXPECT().ReadObject(gomock.Any(), util.Must(model_core.NewDecodable(sourceReference, nil))).Return([]byte("abcdefghij"), nil)

		file := util.Must(model_filesystem.NewFileContentsEntry(
			model_core.NewMessage(
				model_core.MustBuildView[model_filesystem_pb.FileContentsView]((&model_filesystem_pb.FileContentsBuilder{}).SetParent((&model_filesystem_pb.FileContents_ParentBuilder{}).
					SetReference(newChunkReference(0).Build()).
					SetSummary((&model_filesystem_pb.FileSummaryBuilder{}).SetStats(newStats(15).Build()).SetSparse(true).SetContainsSlices(true).Build()).Build())),
				object.OutgoingReferencesList[object.LocalReference]{listReference},
			),
		))
		data, err := fileReader.FileReadAll(ctx, file)
		require.NoError(t, err)
		require.Equal(t, []byte("12345cdeXhi\x00\x00\x00\x00"), data)

		// Slices are considered to consist of data.
		offsetBytes, err := fileReader.FileSeek(ctx, file, 7, filesystem.Data)
		require.NoError(t, err)
		require.Equal(t, ptr(7), offsetBytes)

		offsetBytes, err = fileReader.FileSeek(ctx, file, 7, filesystem.Hole)
		require.NoError(t, err)
		require.Equal(t, ptr(11), offsetBytes)
	})

	t.Run("TooLargeForByteSlice", func(t *testing.T) {
		// Holes take up no space in storage, meaning a file
		// may claim to be larger than any byte slice. Sizes
		// that can't be represented as an int should be
		// reported as an error.
		_, err := fileReader.FileReadAll(
			ctx,
			util.Must(
				model_filesystem.NewFileContentsEntry(
					model_core.NewSimpleMessage[object.LocalReference](
						model_core.MustBuildView[model_filesystem_pb.FileContentsView]((&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetHole((&wellknown.EmptyBuilder{}).Build()).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(math.MaxUint64).Build()).Build())),
					),
				),
			),
		)
		testutil.RequireEqualStatus(t, status.Errorf(codes.InvalidArgument, "File is 18446744073709551615 bytes in size, which exceeds the maximum size of a byte slice of %d bytes", math.MaxInt), err)
	})

	// TODO: Add more testing coverage.
}

func TestFileReaderFileSeek(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)

	fileContentsListReader := NewMockFileContentsListReaderForTesting(ctrl)
	chunkReader := NewMockFileChunkReaderForTesting(ctrl)
	fileReader := model_filesystem.NewFileReader(
		fileContentsListReader,
		chunkReader,
		semaphore.NewWeighted(1),
	)

	// Helpers for constructing FileContents messages.
	newChunk := func(sizeBytes uint64) *model_filesystem_pb.FileContentsBuilder {
		return (&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetChunkReference((&model_core_pb.DecodableReferenceBuilder{}).
			SetReference(new(model_core_pb.Reference(0))).Build()).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(sizeBytes).Build()).Build())
	}
	newHole := func(sizeBytes uint64) *model_filesystem_pb.FileContentsBuilder {
		return (&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetHole((&wellknown.EmptyBuilder{}).Build()).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(sizeBytes).Build()).Build())
	}
	newList := func(sizeBytes uint64, index uint32, sparse bool) *model_filesystem_pb.FileContentsBuilder {
		return (&model_filesystem_pb.FileContentsBuilder{}).SetParent((&model_filesystem_pb.FileContents_ParentBuilder{}).SetReference((&model_core_pb.DecodableReferenceBuilder{}).
			SetReference(new(model_core_pb.Reference(index))).Build()).SetSummary((&model_filesystem_pb.FileSummaryBuilder{}).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(sizeBytes).Build()).SetSparse(sparse).Build()).Build())
	}
	chunkReference := object.MustNewSHA256V1LocalReference("8e2c2ef4fd0f1d5e1bd7ad5d65c4f6e2a6c3a3e9b4f4e9d2b5f0e1f7a3c2d1b0", 10, 0, 0, 0)
	sparseListReference := object.MustNewSHA256V1LocalReference("1b5d7c8a3e2f4d6b9a0c1e3f5d7b9a2c4e6f8a0b2d4f6a8c0e2a4c6e8a0c2e4f", 200, 1, 3, 0)
	nonSparseListReference := object.MustNewSHA256V1LocalReference("7f3e1d9b5c2a8e4f6d0b3a9c7e5f1d2b8a4c6e0f9d3b7a5c1e8f2d6b4a0c9e3f", 200, 1, 2, 0)
	nestedSparseListReference := object.MustNewSHA256V1LocalReference("c4a2e8f6d1b3a9c5e7f0d2b4a6c8e1f3d5b7a9c0e2f4d6b8a1c3e5f7d9b0a2c4", 200, 1, 1, 0)
	newEntry := func(fileContents *model_filesystem_pb.FileContentsBuilder, reference object.LocalReference) model_filesystem.FileContentsEntry[object.LocalReference] {
		return util.Must(model_filesystem.NewFileContentsEntry(
			model_core.NewMessage(
				model_core.MustBuildView[model_filesystem_pb.FileContentsView](fileContents),
				object.OutgoingReferencesList[object.LocalReference]{reference},
			),
		))
	}
	newDecodable := func(reference object.LocalReference) model_core.Decodable[object.LocalReference] {
		return util.Must(model_core.NewDecodable(reference, nil))
	}

	// A 100 byte file with the following layout:
	//
	//     [0, 10)    Chunk
	//     [10, 30)   Hole
	//     [30, 40)   Chunk
	//     [40, 70)   File contents list without any holes
	//     [70, 100)  File contents list containing:
	//                [70, 75)   Chunk
	//                [75, 100)  Hole
	sparseFile := newEntry(newList(100, 0, true), sparseListReference)
	sparseList := util.Must(model_filesystem.NewFileContentsList(
		model_core.NewMessage(
			model_core.MustBuildRepeatedMessage[model_filesystem_pb.FileContentsView](newChunk(10),
				newHole(20),
				newChunk(10),
				newList(30, 1, false),
				newList(30, 2, true),
			),
			object.OutgoingReferencesList[object.LocalReference]{
				chunkReference,
				nonSparseListReference,
				nestedSparseListReference,
			},
		),
	))
	nestedSparseList := util.Must(model_filesystem.NewFileContentsList(
		model_core.NewMessage(
			model_core.MustBuildRepeatedMessage[model_filesystem_pb.FileContentsView](newChunk(5),
				newHole(25),
			),
			object.OutgoingReferencesList[object.LocalReference]{
				chunkReference,
			},
		),
	))

	for _, tc := range []struct {
		name                string
		offsetBytes         uint64
		regionType          filesystem.RegionType
		readsNestedList     bool
		expectedOffsetBytes *uint64
	}{
		// Seeking for holes. The list without any holes may
		// never be read, as it is not sparse.
		{name: "HoleInChunk", offsetBytes: 0, regionType: filesystem.Hole, expectedOffsetBytes: ptr(10)},
		{name: "HoleInHole", offsetBytes: 15, regionType: filesystem.Hole, expectedOffsetBytes: ptr(15)},
		{name: "HoleSkippingNonSparseList", offsetBytes: 30, regionType: filesystem.Hole, readsNestedList: true, expectedOffsetBytes: ptr(75)},
		{name: "HoleInNonSparseList", offsetBytes: 45, regionType: filesystem.Hole, readsNestedList: true, expectedOffsetBytes: ptr(75)},
		{name: "HoleInNestedList", offsetBytes: 99, regionType: filesystem.Hole, readsNestedList: true, expectedOffsetBytes: ptr(99)},

		// Seeking for data.
		{name: "DataInChunk", offsetBytes: 5, regionType: filesystem.Data, expectedOffsetBytes: ptr(5)},
		{name: "DataAfterHole", offsetBytes: 15, regionType: filesystem.Data, expectedOffsetBytes: ptr(30)},
		{name: "DataInNonSparseList", offsetBytes: 45, regionType: filesystem.Data, expectedOffsetBytes: ptr(45)},
		{name: "DataInNestedList", offsetBytes: 72, regionType: filesystem.Data, readsNestedList: true, expectedOffsetBytes: ptr(72)},
		// The file ends with a hole, meaning there is no more
		// data to be found.
		{name: "DataInTrailingHole", offsetBytes: 80, regionType: filesystem.Data, readsNestedList: true, expectedOffsetBytes: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fileContentsListReader.EXPECT().ReadObject(gomock.Any(), newDecodable(sparseListReference)).Return(sparseList, nil)
			if tc.readsNestedList {
				fileContentsListReader.EXPECT().ReadObject(gomock.Any(), newDecodable(nestedSparseListReference)).Return(nestedSparseList, nil)
			}

			offsetBytes, err := fileReader.FileSeek(ctx, sparseFile, tc.offsetBytes, tc.regionType)
			require.NoError(t, err)
			require.Equal(t, tc.expectedOffsetBytes, offsetBytes)
		})
	}

	t.Run("Chunk", func(t *testing.T) {
		// Files consisting of a single chunk only have a hole
		// at the end.
		file := newEntry(newChunk(10), chunkReference)

		offsetBytes, err := fileReader.FileSeek(ctx, file, 3, filesystem.Data)
		require.NoError(t, err)
		require.Equal(t, ptr(3), offsetBytes)

		offsetBytes, err = fileReader.FileSeek(ctx, file, 3, filesystem.Hole)
		require.NoError(t, err)
		require.Equal(t, ptr(10), offsetBytes)
	})

	t.Run("Hole", func(t *testing.T) {
		// Files consisting entirely of a hole don't have any
		// data.
		file := util.Must(model_filesystem.NewFileContentsEntry(
			model_core.NewSimpleMessage[object.LocalReference](
				model_core.MustBuildView[model_filesystem_pb.FileContentsView](newHole(10)),
			),
		))

		offsetBytes, err := fileReader.FileSeek(ctx, file, 3, filesystem.Data)
		require.NoError(t, err)
		require.Nil(t, offsetBytes)

		offsetBytes, err = fileReader.FileSeek(ctx, file, 3, filesystem.Hole)
		require.NoError(t, err)
		require.Equal(t, ptr(3), offsetBytes)
	})

	t.Run("NonSparseList", func(t *testing.T) {
		// Lists that are not sparse don't need to be read, as
		// they consist entirely of data.
		file := newEntry(newList(30, 0, false), nonSparseListReference)

		offsetBytes, err := fileReader.FileSeek(ctx, file, 12, filesystem.Data)
		require.NoError(t, err)
		require.Equal(t, ptr(12), offsetBytes)

		offsetBytes, err = fileReader.FileSeek(ctx, file, 12, filesystem.Hole)
		require.NoError(t, err)
		require.Equal(t, ptr(30), offsetBytes)
	})

	t.Run("ListReadFailure", func(t *testing.T) {
		fileContentsListReader.EXPECT().ReadObject(gomock.Any(), newDecodable(sparseListReference)).
			Return(nil, status.Error(codes.Internal, "Server offline"))

		_, err := fileReader.FileSeek(ctx, sparseFile, 0, filesystem.Hole)
		testutil.RequireEqualStatus(t, status.Error(codes.Internal, "Failed to read file contents list with reference "+model_core.DecodableLocalReferenceToString(newDecodable(sparseListReference))+": Server offline"), err)
	})

	t.Run("ListSizeMismatch", func(t *testing.T) {
		// The sizes of the parts in a file contents list must
		// add up to the size of the list.
		fileContentsListReader.EXPECT().ReadObject(gomock.Any(), newDecodable(sparseListReference)).Return(nestedSparseList, nil)

		_, err := fileReader.FileSeek(ctx, sparseFile, 0, filesystem.Hole)
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Parts in the file contents list with reference "+model_core.DecodableLocalReferenceToString(newDecodable(sparseListReference))+" have a total size of 30 bytes, while 100 bytes were expected"), err)
	})
}

func ptr(v uint64) *uint64 {
	return &v
}

func TestSequentialFileReaderSlice(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)

	fileContentsListReader := NewMockFileContentsListReaderForTesting(ctrl)
	chunkReader := NewMockFileChunkReaderForTesting(ctrl)
	fileReader := model_filesystem.NewFileReader(
		fileContentsListReader,
		chunkReader,
		semaphore.NewWeighted(1),
	)

	// A file consisting of a slice covering the entirety of a
	// source file of three chunks of 1 MiB, followed by a chunk.
	const sourceChunkSizeBytes = 1 << 20
	newStats := func(sizeBytes uint64) *model_filesystem_pb.FileContentsStatsBuilder {
		return (&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(sizeBytes)
	}
	newReference := func(index uint32) *model_core_pb.DecodableReferenceBuilder {
		return (&model_core_pb.DecodableReferenceBuilder{}).SetReference(new(model_core_pb.Reference(index)))
	}
	sourceChunkReferences := object.OutgoingReferencesList[object.LocalReference]{
		object.MustNewSHA256V1LocalReference("1111111111111111111111111111111111111111111111111111111111111111", sourceChunkSizeBytes, 0, 0, 0),
		object.MustNewSHA256V1LocalReference("2222222222222222222222222222222222222222222222222222222222222222", sourceChunkSizeBytes, 0, 0, 0),
		object.MustNewSHA256V1LocalReference("3333333333333333333333333333333333333333333333333333333333333333", sourceChunkSizeBytes, 0, 0, 0),
	}
	sourceListReference := object.MustNewSHA256V1LocalReference("4444444444444444444444444444444444444444444444444444444444444444", 300, 1, 3, 0)
	chunkReference := object.MustNewSHA256V1LocalReference("5555555555555555555555555555555555555555555555555555555555555555", 5, 0, 0, 0)
	listReference := object.MustNewSHA256V1LocalReference("6666666666666666666666666666666666666666666666666666666666666666", 300, 2, 2, 300)

	sourceList := util.Must(model_filesystem.NewFileContentsList(
		model_core.NewMessage(
			model_core.MustBuildRepeatedMessage[model_filesystem_pb.FileContentsView](
				(&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetChunkReference(newReference(0).Build()).SetStats(newStats(sourceChunkSizeBytes).Build()).Build()),
				(&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetChunkReference(newReference(1).Build()).SetStats(newStats(sourceChunkSizeBytes).Build()).Build()),
				(&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetChunkReference(newReference(2).Build()).SetStats(newStats(sourceChunkSizeBytes).Build()).Build()),
			),
			sourceChunkReferences,
		),
	))
	list := util.Must(model_filesystem.NewFileContentsList(
		model_core.NewMessage(
			model_core.MustBuildRepeatedMessage[model_filesystem_pb.FileContentsView](
				(&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).
					SetSlice((&model_filesystem_pb.FilePart_SliceBuilder{}).
						SetSource((&model_filesystem_pb.FileContentsBuilder{}).SetParent((&model_filesystem_pb.FileContents_ParentBuilder{}).
							SetReference(newReference(0).Build()).
							SetSummary((&model_filesystem_pb.FileSummaryBuilder{}).SetStats(newStats(3*sourceChunkSizeBytes).Build()).Build()).Build()).Build()).
						SetRanges(protorecord.BuildRepeatedMessage(
							(&model_filesystem_pb.FilePart_Slice_RangeBuilder{}).SetOffsetBytes(0).SetSizeBytes(3*sourceChunkSizeBytes).Build(),
						)).Build()).
					SetStats(newStats(3*sourceChunkSizeBytes).Build()).Build()),
				(&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).
					SetChunkReference(newReference(1).Build()).
					SetStats(newStats(5).Build()).Build()),
			),
			object.OutgoingReferencesList[object.LocalReference]{sourceListReference, chunkReference},
		),
	))
	file := util.Must(model_filesystem.NewFileContentsEntry(
		model_core.NewMessage(
			model_core.MustBuildView[model_filesystem_pb.FileContentsView]((&model_filesystem_pb.FileContentsBuilder{}).SetParent((&model_filesystem_pb.FileContents_ParentBuilder{}).
				SetReference(newReference(0).Build()).
				SetSummary((&model_filesystem_pb.FileSummaryBuilder{}).SetStats(newStats(3*sourceChunkSizeBytes+5).Build()).SetContainsSlices(true).Build()).Build())),
			object.OutgoingReferencesList[object.LocalReference]{listReference},
		),
	))
	sourceChunks := [][]byte{
		bytes.Repeat([]byte{'a'}, sourceChunkSizeBytes),
		bytes.Repeat([]byte{'b'}, sourceChunkSizeBytes),
		bytes.Repeat([]byte{'c'}, sourceChunkSizeBytes),
	}

	// Reading the start of the file should only cause the first
	// chunk of the source file to be read, as opposed to reading
	// the slice in its entirety.
	fileContentsListReader.EXPECT().ReadObject(gomock.Any(), util.Must(model_core.NewDecodable(listReference, nil))).Return(list, nil)
	fileContentsListReader.EXPECT().ReadObject(gomock.Any(), util.Must(model_core.NewDecodable(sourceListReference, nil))).Return(sourceList, nil)
	chunkReader.EXPECT().ReadObject(gomock.Any(), util.Must(model_core.NewDecodable(sourceChunkReferences[0], nil))).Return(sourceChunks[0], nil)

	r := fileReader.FileOpenRead(ctx, file, 0)
	data := make([]byte, 10)
	_, err := io.ReadFull(r, data)
	require.NoError(t, err)
	require.Equal(t, []byte("aaaaaaaaaa"), data)

	// Reading the remainder of the file should read the remaining
	// chunks of the source file, and the final chunk.
	fileContentsListReader.EXPECT().ReadObject(gomock.Any(), util.Must(model_core.NewDecodable(sourceListReference, nil))).Return(sourceList, nil).Times(2)
	chunkReader.EXPECT().ReadObject(gomock.Any(), util.Must(model_core.NewDecodable(sourceChunkReferences[1], nil))).Return(sourceChunks[1], nil)
	chunkReader.EXPECT().ReadObject(gomock.Any(), util.Must(model_core.NewDecodable(sourceChunkReferences[2], nil))).Return(sourceChunks[2], nil)
	chunkReader.EXPECT().ReadObject(gomock.Any(), util.Must(model_core.NewDecodable(chunkReference, nil))).Return([]byte("12345"), nil)

	remainder, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, append(append(append(sourceChunks[0][10:], sourceChunks[1]...), sourceChunks[2]...), "12345"...), remainder)
}
