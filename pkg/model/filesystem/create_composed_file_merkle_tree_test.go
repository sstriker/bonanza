package filesystem_test

import (
	"bytes"
	"context"
	"io"
	"math/rand/v2"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_chunking_pb "bonanza.build/pkg/proto/model/chunking"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/buildbarn/go-cdc"
	"github.com/stretchr/testify/require"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// composedFileObjectStore is an in-memory object store that is used to
// test the creation and reading of composed files.
type composedFileObjectStore struct {
	t       *testing.T
	objects map[object.LocalReference]*object.Contents
}

func (s *composedFileObjectStore) CaptureChunk(ctx context.Context, createdObject model_core.CreatedObject[model_core.NoopReferenceMetadata]) (model_core.NoopReferenceMetadata, error) {
	s.objects[createdObject.Contents.GetLocalReference()] = createdObject.Contents
	return model_core.NoopReferenceMetadata{}, nil
}

func (s *composedFileObjectStore) CaptureFileContentsList(ctx context.Context, createdObject model_core.CreatedObject[model_core.NoopReferenceMetadata]) (model_core.NoopReferenceMetadata, error) {
	// File contents lists must always refer to other objects, as
	// they would otherwise be indistinguishable from chunks.
	require.Greater(s.t, createdObject.Contents.GetDegree(), 0)
	s.objects[createdObject.Contents.GetLocalReference()] = createdObject.Contents
	return model_core.NoopReferenceMetadata{}, nil
}

func (*composedFileObjectStore) CaptureExistingObject(object.LocalReference) model_core.NoopReferenceMetadata {
	return model_core.NoopReferenceMetadata{}
}

func (s *composedFileObjectStore) ReadObject(ctx context.Context, reference object.LocalReference) (model_core.Message[[]byte, object.LocalReference], error) {
	contents, ok := s.objects[reference]
	if !ok {
		return model_core.Message[[]byte, object.LocalReference]{}, status.Error(codes.NotFound, "Object not found")
	}
	return model_core.NewRawMessage(contents), nil
}

// cancelingObjectStore cancels a context when a chunk is captured.
type cancelingObjectStore struct {
	*composedFileObjectStore
	cancel context.CancelFunc
}

func (s cancelingObjectStore) CaptureChunk(ctx context.Context, createdObject model_core.CreatedObject[model_core.NoopReferenceMetadata]) (model_core.NoopReferenceMetadata, error) {
	s.cancel()
	return s.composedFileObjectStore.CaptureChunk(ctx, createdObject)
}

func TestCreateComposedFileMerkleTree(t *testing.T) {
	ctx := t.Context()
	fileCreationParameters := util.Must(model_filesystem.NewFileCreationParameters(
		protorecord.ToView(
			(&model_filesystem_pb.FileCreationParametersBuilder{}).
				SetAccess((&model_filesystem_pb.FileAccessParametersBuilder{}).Build()).
				// Use small chunks and lists, so that both
				// source files and composed files span
				// multiple objects.
				SetChunkParameters((&model_chunking_pb.ParametersBuilder{}).
					SetMinimumSizeBytes(1<<10).
					SetHorizonSizeBytes(1<<13).Build()).
				SetFileContentsListParameters((&model_chunking_pb.ParametersBuilder{}).
					SetMinimumSizeBytes(1<<10).
					SetHorizonSizeBytes(1<<13).Build()).
				Build(),
		),
		util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1)),
		model_encoding.NewBinaryEncoderFactory(true),
	))

	store := &composedFileObjectStore{t: t, objects: map[object.LocalReference]*object.Contents{}}
	fileContentsListReader := model_parser.NewParsedObjectReader(
		store,
		model_parser.NewChainedObjectParser(
			model_parser.NewEncodedObjectParser[object.LocalReference](fileCreationParameters.GetFileContentsListEncoder()),
			model_filesystem.NewFileContentsListObjectParser[object.LocalReference](),
		),
	)
	fileReader := model_filesystem.NewFileReader(
		fileContentsListReader,
		model_parser.NewParsedObjectReader(
			store,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](fileCreationParameters.GetChunkEncoder()),
				model_parser.NewBytesValueObjectParser[object.LocalReference](),
			),
		),
		semaphore.NewWeighted(4),
	)

	// createFile writes a file to the store, returning its contents
	// in the form that is stored in file properties.
	createFile := func(t *testing.T, data []byte) model_core.Message[model_filesystem_pb.FileContentsView, object.LocalReference] {
		fileContents, err := model_filesystem.CreateFileMerkleTree(ctx, fileCreationParameters, cdc.NewBytesPeeker(data), store)
		require.NoError(t, err)
		topLevel, _ := model_core.SortAndSetReferences(fileContents)
		return topLevel.Decay()
	}
	compose := func(segments []byte, sources []model_core.Message[model_filesystem_pb.FileContentsView, object.LocalReference]) (model_core.Message[model_filesystem_pb.FileContentsView, object.LocalReference], error) {
		fileContents, err := model_filesystem.CreateComposedFileMerkleTree(ctx, fileCreationParameters, bytes.NewReader(segments), uint64(len(segments)), model_core.Message[model_filesystem_pb.FileContentsView, object.LocalReference]{}, sources, store)
		if err != nil {
			return model_core.Message[model_filesystem_pb.FileContentsView, object.LocalReference]{}, err
		}
		topLevel, _ := model_core.SortAndSetReferences(fileContents)
		return topLevel.Decay(), nil
	}
	requireLeaf := func(t *testing.T, fileContents model_core.Message[model_filesystem_pb.FileContentsView, object.LocalReference]) model_filesystem_pb.FilePartView {
		require.Equal(t, model_core_btree_pb.Node_Leaf_case, fileContents.Message.WhichLevel())
		return fileContents.Message.GetLeaf()
	}
	// requireContents checks that a file can be read back using all
	// of the methods provided by FileReader.
	requireContents := func(t *testing.T, expected []byte, fileContents model_core.Message[model_filesystem_pb.FileContentsView, object.LocalReference]) {
		entry, err := model_filesystem.NewFileContentsEntry(fileContents)
		require.NoError(t, err)
		require.Equal(t, uint64(len(expected)), entry.GetEndBytes())

		actual, err := fileReader.FileReadAll(ctx, entry, 1<<30)
		require.NoError(t, err)
		require.Equal(t, expected, actual)

		sequential, err := io.ReadAll(fileReader.FileOpenRead(ctx, entry, 0))
		require.NoError(t, err)
		require.Equal(t, expected, sequential)

		rng := rand.New(rand.NewPCG(1, 2))
		for range 100 {
			offset := rng.IntN(len(expected))
			p := make([]byte, rng.IntN(len(expected)-offset)+1)
			n, err := fileReader.FileReadAt(ctx, entry, p, uint64(offset))
			require.NoError(t, err)
			require.Equal(t, expected[offset:][:n], p[:n])
		}

		// Seeking to data may only skip null bytes, and
		// seeking to a hole may only end up at a null byte or
		// the end of the file.
		for range 20 {
			offset := uint64(rng.IntN(len(expected)))
			dataOffset, err := fileReader.FileSeek(ctx, entry, offset, filesystem.Data)
			require.NoError(t, err)
			dataEnd := uint64(len(expected))
			if dataOffset != nil {
				dataEnd = *dataOffset
			}
			require.LessOrEqual(t, offset, dataEnd)
			require.Equal(t, make([]byte, dataEnd-offset), expected[offset:dataEnd])

			holeOffset, err := fileReader.FileSeek(ctx, entry, offset, filesystem.Hole)
			require.NoError(t, err)
			require.NotNil(t, holeOffset)
			require.LessOrEqual(t, offset, *holeOffset)
			if *holeOffset < uint64(len(expected)) {
				require.Equal(t, byte(0), expected[*holeOffset])
			}
		}
	}

	// Source files. The first consists of random data, the second
	// is large enough to be split into multiple chunks, and the
	// third consists entirely of null bytes.
	rng := rand.New(rand.NewChaCha8([32]byte{}))
	source0Data := make([]byte, 100000)
	for i := range source0Data {
		source0Data[i] = byte(rng.Uint32())
	}
	source1Data := bytes.Repeat([]byte("The quick brown fox jumps over the lazy dog. "), 2000)
	source2Data := make([]byte, 5000)
	sources := []model_core.Message[model_filesystem_pb.FileContentsView, object.LocalReference]{
		createFile(t, source0Data),
		createFile(t, source1Data),
		createFile(t, source2Data),
	}
	require.Equal(t, model_core_btree_pb.Node_Parent_case, sources[0].Message.WhichLevel())
	require.Equal(t, model_core_btree_pb.Node_Parent_case, sources[1].Message.WhichLevel())
	require.Equal(t, model_filesystem_pb.FilePart_Hole_case, requireLeaf(t, sources[2]).WhichKind())
	sourceSizesBytes := []uint64{uint64(len(source0Data)), uint64(len(source1Data)), uint64(len(source2Data))}

	t.Run("ManySegments", func(t *testing.T) {
		// Compose a file out of many small slices, interleaved
		// with inline data and fills, similar to what a linker
		// would produce.
		var expected []byte
		b := &segmentListBuilder{}
		rng := rand.New(rand.NewPCG(3, 4))
		for range 5000 {
			switch rng.IntN(6) {
			case 0, 1, 2:
				input := rng.IntN(3)
				data := [][]byte{source0Data, source1Data, source2Data}[input]
				offset := rng.IntN(len(data))
				size := rng.IntN(min(len(data)-offset, 200)) + 1
				b.slice(uint64(input), uint64(offset), uint64(size))
				expected = append(expected, data[offset:][:size]...)
			case 3:
				data := make([]byte, rng.IntN(8)+1)
				for i := range data {
					data[i] = byte(rng.Uint32())
				}
				b.inline(data)
				expected = append(expected, data...)
			case 4:
				size := rng.IntN(100) + 1
				b.fill(0, uint64(size))
				expected = append(expected, make([]byte, size)...)
			case 5:
				size := rng.IntN(100) + 1
				b.fill(0x90, uint64(size))
				expected = append(expected, bytes.Repeat([]byte{0x90}, size)...)
			}
		}
		// Contiguous slices of the same source should be merged.
		b.slice(0, 1000, 10).slice(0, 1010, 10)
		expected = append(expected, source0Data[1000:1020]...)

		fileContents, err := compose(b.build(sourceSizesBytes...), sources)
		require.NoError(t, err)
		require.Equal(t, model_core_btree_pb.Node_Parent_case, fileContents.Message.WhichLevel())
		requireContents(t, expected, fileContents)

		// The composed file consists entirely of data, except
		// for the fills of null bytes and slices of the source
		// file consisting of null bytes.
		entry := util.Must(model_filesystem.NewFileContentsEntry(fileContents))
		offset, err := fileReader.FileSeek(ctx, entry, 0, filesystem.Hole)
		require.NoError(t, err)
		require.Less(t, *offset, uint64(len(expected)))
		require.Equal(t, byte(0), expected[*offset])
	})

	t.Run("LargeInline", func(t *testing.T) {
		// Inline data and fills that are too large to be stored
		// as suffixes of slices should be stored as chunks.
		data := bytes.Repeat([]byte("0123456789"), 20000)
		fileContents, err := compose((&segmentListBuilder{}).inline(data).fill(0x41, 300000).slice(1, 5, 10).build(sourceSizesBytes...), sources)
		require.NoError(t, err)
		requireContents(t, append(append(append([]byte(nil), data...), bytes.Repeat([]byte{0x41}, 300000)...), source1Data[5:15]...), fileContents)
	})

	t.Run("LargeInlineInSegmentList", func(t *testing.T) {
		// If the contents of the segment list are provided,
		// inline data that is too large to be stored as a
		// suffix of a slice should be stored as a slice of the
		// segment list, as opposed to copying it into chunks.
		// Small amounts of inline data and fills are still
		// stored as suffixes and chunks.
		data := bytes.Repeat([]byte("0123456789"), 20000)
		segments := (&segmentListBuilder{}).
			slice(1, 5, 10).
			inline([]byte("abcd")).
			inline(data).
			fill(0x41, 300).
			inline(data[:5000]).
			slice(0, 100, 50).
			build(sourceSizesBytes...)
		expected := append([]byte(nil), source1Data[5:15]...)
		expected = append(expected, "abcd"...)
		expected = append(expected, data...)
		expected = append(expected, bytes.Repeat([]byte{0x41}, 300)...)
		expected = append(expected, data[:5000]...)
		expected = append(expected, source0Data[100:150]...)

		segmentsContents := createFile(t, segments)
		objectsCountBefore := len(store.objects)
		patchedFileContents, err := model_filesystem.CreateComposedFileMerkleTree(ctx, fileCreationParameters, bytes.NewReader(segments), uint64(len(segments)), segmentsContents, sources, store)
		require.NoError(t, err)
		topLevel, _ := model_core.SortAndSetReferences(patchedFileContents)
		fileContents := topLevel.Decay()
		requireContents(t, expected, fileContents)

		// Only a couple of file contents lists and the chunk
		// containing the fill should have been created, as
		// opposed to chunks containing 205 kB of inline data.
		require.Less(t, len(store.objects)-objectsCountBefore, 10)

		// Without the contents of the segment list, the inline
		// data is copied.
		withoutSegmentsContents, err := compose(segments, sources)
		require.NoError(t, err)
		requireContents(t, expected, withoutSegmentsContents)

		// Slices may not refer to files that contain slices. If
		// the segment list is a composed file itself, the
		// inline data should also be copied.
		parent := segmentsContents.Message.GetParent()
		segmentsReference := parent.GetReference()
		reference, ok := segmentsReference.GetReference()
		require.True(t, ok)
		segmentsStats := parent.GetSummary().GetStats()
		composedSegmentsContents := model_core.NewMessage(
			model_core.MustBuildView[model_filesystem_pb.FileContentsView]((&model_filesystem_pb.FileContentsBuilder{}).
				SetParent((&model_filesystem_pb.FileContents_ParentBuilder{}).
					SetReference((&model_core_pb.DecodableReferenceBuilder{}).
						SetReference(&reference).
						SetDecodingParameters(segmentsReference.GetDecodingParameters()).
						Build()).
					SetSummary((&model_filesystem_pb.FileSummaryBuilder{}).
						SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).
							SetTotalSizeBytes(segmentsStats.GetTotalSizeBytes()).
							SetUtf8Stat(segmentsStats.GetUtf8Stat()).
							Build()).
						SetContainsSlices(true).
						Build()).
					Build())),
			segmentsContents.OutgoingReferences,
		)
		patchedFileContents, err = model_filesystem.CreateComposedFileMerkleTree(ctx, fileCreationParameters, bytes.NewReader(segments), uint64(len(segments)), composedSegmentsContents, sources, store)
		require.NoError(t, err)
		topLevel, _ = model_core.SortAndSetReferences(patchedFileContents)
		requireContents(t, expected, topLevel.Decay())
	})

	t.Run("SegmentListContentsSizeMismatch", func(t *testing.T) {
		// The contents of the segment list must correspond
		// with the segment list that is provided.
		segments := (&segmentListBuilder{}).slice(1, 5, 10).build(sourceSizesBytes...)
		_, err := model_filesystem.CreateComposedFileMerkleTree(ctx, fileCreationParameters, bytes.NewReader(segments), uint64(len(segments)), createFile(t, segments[:len(segments)-1]), sources, store)
		testutil.RequireEqualStatus(t, status.Errorf(codes.InvalidArgument, "Contents of segment list have a size of %d bytes, while the segment list has a size of %d bytes", len(segments)-1, len(segments)), err)
	})

	t.Run("InlineNullBytes", func(t *testing.T) {
		// Inline data consisting of null bytes should be
		// stored as a hole, as opposed to a chunk, even if it
		// is larger than a single chunk.
		fileContents, err := compose((&segmentListBuilder{}).inline(make([]byte, 100000)).build(sourceSizesBytes...), sources)
		require.NoError(t, err)
		require.Equal(t, model_filesystem_pb.FilePart_Hole_case, requireLeaf(t, fileContents).WhichKind())
		require.Equal(t, uint64(100000), model_filesystem.GetFileContentsStats(fileContents.Message).GetTotalSizeBytes())

		// Adjoining holes must be merged.
		fileContents, err = compose((&segmentListBuilder{}).fill(0, 4096).inline(make([]byte, 8)).fill(0, 4096).slice(2, 0, 10).build(sourceSizesBytes...), sources)
		require.NoError(t, err)
		require.Equal(t, model_filesystem_pb.FilePart_Hole_case, requireLeaf(t, fileContents).WhichKind())
		require.Equal(t, uint64(8210), model_filesystem.GetFileContentsStats(fileContents.Message).GetTotalSizeBytes())

		fileContents, err = compose((&segmentListBuilder{}).inline([]byte("Hello")).fill(0, 4096).inline(make([]byte, 8)).fill(0, 4096).inline([]byte("World")).build(sourceSizesBytes...), sources)
		require.NoError(t, err)
		entry := util.Must(model_filesystem.NewFileContentsEntry(fileContents))
		list, err := fileContentsListReader.ReadObject(ctx, *entry.GetReference())
		require.NoError(t, err)
		require.Len(t, list, 3)
		require.True(t, list[1].IsHole())
		require.Equal(t, uint64(8205), list[1].GetEndBytes())
		requireContents(t, append(append([]byte("Hello"), make([]byte, 8200)...), "World"...), fileContents)
	})

	t.Run("SingleSliceOfEntireSource", func(t *testing.T) {
		// A file consisting of a single slice covering an entire
		// source file is identical to the source file.
		fileContents, err := compose((&segmentListBuilder{}).slice(1, 0, uint64(len(source1Data))).build(sourceSizesBytes...), sources)
		require.NoError(t, err)
		protorecordtest.RequireEqual(t, sources[1].Message, fileContents.Message)
		require.Equal(t, sources[1].OutgoingReferences, fileContents.OutgoingReferences)
		requireContents(t, source1Data, fileContents)
	})

	t.Run("SingleSliceOfPartOfSource", func(t *testing.T) {
		// Slices may not be stored at the root of a file's
		// B-tree. A single slice should thus be split up.
		fileContents, err := compose((&segmentListBuilder{}).slice(0, 7, 1000).build(sourceSizesBytes...), sources)
		require.NoError(t, err)
		require.Equal(t, model_core_btree_pb.Node_Parent_case, fileContents.Message.WhichLevel())
		requireContents(t, source0Data[7:1007], fileContents)

		fileContents, err = compose((&segmentListBuilder{}).slice(0, 7, 1000).inline([]byte("Hello")).build(sourceSizesBytes...), sources)
		require.NoError(t, err)
		require.Equal(t, model_core_btree_pb.Node_Parent_case, fileContents.Message.WhichLevel())
		requireContents(t, append(append([]byte(nil), source0Data[7:1007]...), "Hello"...), fileContents)
	})

	t.Run("RangesOfSameSource", func(t *testing.T) {
		// Linkers copy the code between two relocations from an
		// object file, followed by the relocated address. This
		// results in many small slices of the same source file
		// at ascending offsets. These should be stored as
		// ranges of the same slice, so that the source file is
		// only referenced once.
		var expected []byte
		b := &segmentListBuilder{}
		rng := rand.New(rand.NewPCG(7, 8))
		slicesCount := 0
		for _, source := range []struct {
			input uint64
			data  []byte
		}{{0, source0Data}, {1, source1Data}, {0, source0Data}} {
			for offset := 0; offset+70 < len(source.data); {
				size := rng.IntN(60) + 1
				b.slice(source.input, uint64(offset), uint64(size))
				expected = append(expected, source.data[offset:][:size]...)
				slicesCount++
				offset += size + 4

				literal := []byte{byte(rng.Uint32()), byte(rng.Uint32()), byte(rng.Uint32()), byte(rng.Uint32())}
				b.inline(literal)
				expected = append(expected, literal...)
			}
		}
		// A slice that is too large to be combined with others,
		// and ranges that are not in ascending order.
		b.slice(1, 10, 80000).slice(1, 500, 10).slice(1, 100, 10).slice(1, 100, 10)
		expected = append(expected, source1Data[10:80010]...)
		expected = append(expected, source1Data[500:510]...)
		expected = append(expected, source1Data[100:110]...)
		expected = append(expected, source1Data[100:110]...)

		fileContents, err := compose(b.build(sourceSizesBytes...), sources)
		require.NoError(t, err)
		requireContents(t, expected, fileContents)

		// As multiple ranges are stored per slice, the file
		// should consist of fewer parts than slices. The number
		// of ranges per slice is low in this test, as file
		// contents lists are configured to be small.
		entry := util.Must(model_filesystem.NewFileContentsEntry(fileContents))
		partsCount := 0
		var countParts func(reference model_core.Decodable[object.LocalReference])
		countParts = func(reference model_core.Decodable[object.LocalReference]) {
			list, err := fileContentsListReader.ReadObject(ctx, reference)
			require.NoError(t, err)
			for i := range list {
				if child := list[i].GetReference(); child != nil && child.Value.GetHeight() > 0 {
					countParts(*child)
				} else {
					partsCount++
				}
			}
		}
		countParts(*entry.GetReference())
		require.Greater(t, slicesCount, 5000)
		require.Less(t, partsCount, slicesCount/3)
	})

	t.Run("SingleSliceWithMultipleRanges", func(t *testing.T) {
		// Slices may not be stored at the root of a file's
		// B-tree. A single slice consisting of multiple ranges
		// should thus be split up.
		fileContents, err := compose((&segmentListBuilder{}).slice(0, 7, 100).slice(0, 300, 50).inline([]byte("Hello")).slice(0, 20, 1).build(sourceSizesBytes...), sources)
		require.NoError(t, err)
		require.Equal(t, model_core_btree_pb.Node_Parent_case, fileContents.Message.WhichLevel())
		expected := append([]byte(nil), source0Data[7:107]...)
		expected = append(expected, source0Data[300:350]...)
		expected = append(expected, "Hello"...)
		expected = append(expected, source0Data[20])
		requireContents(t, expected, fileContents)
	})

	t.Run("InvalidRanges", func(t *testing.T) {
		// Lists containing slices whose ranges are empty, lie
		// outside the source file, or don't add up to the size
		// of the part should be rejected.
		for _, testCase := range []struct {
			totalSizeBytes uint64
			ranges         []*model_filesystem_pb.FilePart_Slice_RangeBuilder
		}{
			{10, nil},
			{10, []*model_filesystem_pb.FilePart_Slice_RangeBuilder{
				(&model_filesystem_pb.FilePart_Slice_RangeBuilder{}).SetSuffix([]byte("0123456789")),
			}},
			{10, []*model_filesystem_pb.FilePart_Slice_RangeBuilder{
				(&model_filesystem_pb.FilePart_Slice_RangeBuilder{}).SetOffsetBytes(99995).SetSizeBytes(10),
			}},
			{10, []*model_filesystem_pb.FilePart_Slice_RangeBuilder{
				(&model_filesystem_pb.FilePart_Slice_RangeBuilder{}).SetSizeBytes(5),
				(&model_filesystem_pb.FilePart_Slice_RangeBuilder{}).SetSizeBytes(6),
			}},
			{10, []*model_filesystem_pb.FilePart_Slice_RangeBuilder{
				(&model_filesystem_pb.FilePart_Slice_RangeBuilder{}).SetSizeBytes(5),
				(&model_filesystem_pb.FilePart_Slice_RangeBuilder{}).SetSizeBytes(4),
			}},
		} {
			ranges := make([]protorecord.Built[model_filesystem_pb.FilePart_Slice_RangeView], 0, len(testCase.ranges))
			for _, r := range testCase.ranges {
				ranges = append(ranges, r.Build())
			}
			patchedSource := model_core.Patch(store, sources[0])
			list := model_core.NewPatchedMessage(
				(&list_pb.ListBuilder[model_filesystem_pb.FileContentsView]{}).SetElements(protorecord.BuildRepeatedMessage(
					(&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).
						SetSlice((&model_filesystem_pb.FilePart_SliceBuilder{}).
							SetSource(patchedSource.Message).
							SetRanges(protorecord.BuildRepeatedMessage(ranges...)).
							Build()).
						SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(testCase.totalSizeBytes).Build()).
						Build()).Build(),
					(&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).
						SetHole((&wellknown.EmptyBuilder{}).Build()).
						SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(1).Build()).
						Build()).Build(),
				)).Build(),
				patchedSource.Patcher,
			)
			topLevel, _ := model_core.SortAndSetReferences(list)
			decayed := topLevel.Decay()
			_, err := model_filesystem.NewFileContentsList(model_core.Nested(decayed, decayed.Message.GetElements()))
			require.Equal(t, codes.InvalidArgument, status.Code(err), err)
		}
	})

	t.Run("SingleInline", func(t *testing.T) {
		fileContents, err := compose((&segmentListBuilder{}).inline([]byte("Hello")).build(sourceSizesBytes...), sources)
		require.NoError(t, err)
		require.Equal(t, model_filesystem_pb.FilePart_ChunkReference_case, requireLeaf(t, fileContents).WhichKind())
		requireContents(t, []byte("Hello"), fileContents)
	})

	t.Run("OnlyNullBytes", func(t *testing.T) {
		fileContents, err := compose((&segmentListBuilder{}).fill(0, 10).slice(2, 0, 100).build(sourceSizesBytes...), sources)
		require.NoError(t, err)
		require.Equal(t, model_filesystem_pb.FilePart_Hole_case, requireLeaf(t, fileContents).WhichKind())
		require.Equal(t, uint64(110), model_filesystem.GetFileContentsStats(fileContents.Message).GetTotalSizeBytes())
	})

	t.Run("Empty", func(t *testing.T) {
		segments := (&segmentListBuilder{}).build(sourceSizesBytes...)
		fileContents, err := model_filesystem.CreateComposedFileMerkleTree(ctx, fileCreationParameters, bytes.NewReader(segments), uint64(len(segments)), model_core.Message[model_filesystem_pb.FileContentsView, object.LocalReference]{}, sources, store)
		require.NoError(t, err)
		require.False(t, fileContents.Message.IsSet())
	})

	t.Run("CanceledDuringFill", func(t *testing.T) {
		// Expanding a large run of non-null bytes should stop
		// once the context is canceled.
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		segments := (&segmentListBuilder{}).fill(0x41, 1<<50).build(sourceSizesBytes...)
		_, err := model_filesystem.CreateComposedFileMerkleTree(ctx, fileCreationParameters, bytes.NewReader(segments), uint64(len(segments)), model_core.Message[model_filesystem_pb.FileContentsView, object.LocalReference]{}, sources, cancelingObjectStore{composedFileObjectStore: store, cancel: cancel})
		testutil.RequireEqualStatus(t, status.Error(codes.Canceled, "context canceled"), err)
	})

	t.Run("SliceOutOfBounds", func(t *testing.T) {
		_, err := compose((&segmentListBuilder{}).slice(0, 99990, 11).build(sourceSizesBytes...), sources)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("WrongNumberOfSources", func(t *testing.T) {
		_, err := compose((&segmentListBuilder{}).slice(0, 0, 1).build(sourceSizesBytes[:2]...), sources)
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Segment list has 2 inputs, while 3 were provided"), err)
	})

	t.Run("SourcesInWrongOrder", func(t *testing.T) {
		// Sources whose sizes don't match the ones in the
		// segment list should be rejected.
		_, err := compose(
			(&segmentListBuilder{}).slice(0, 0, 1).build(sourceSizesBytes...),
			[]model_core.Message[model_filesystem_pb.FileContentsView, object.LocalReference]{sources[1], sources[0], sources[2]},
		)
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Input 0 has a size of 90000 bytes, while the segment list expects 100000 bytes"), err)
	})

	t.Run("SliceOfComposedFile", func(t *testing.T) {
		// Slices may not refer to files that contain slices
		// themselves.
		composed, err := compose((&segmentListBuilder{}).slice(0, 0, 3000).inline([]byte("x")).slice(1, 0, 3000).build(sourceSizesBytes...), sources)
		require.NoError(t, err)
		_, err = compose((&segmentListBuilder{}).slice(0, 0, 10).slice(1, 0, 6001).build(sourceSizesBytes[0], 6001), []model_core.Message[model_filesystem_pb.FileContentsView, object.LocalReference]{sources[0], composed})
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Invalid contents of source 1: File contains slices"), err)
	})

	t.Run("SliceAtTopLevel", func(t *testing.T) {
		// Slices may only be stored in lists.
		_, err := model_filesystem.NewFileContentsEntry(
			model_core.NewMessage(
				model_core.MustBuildView[model_filesystem_pb.FileContentsView](
					(&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).
						SetSlice((&model_filesystem_pb.FilePart_SliceBuilder{}).
							SetRanges(protorecord.BuildRepeatedMessage(
								(&model_filesystem_pb.FilePart_Slice_RangeBuilder{}).
									SetSizeBytes(1).
									SetSuffix([]byte("Hello")).
									Build(),
							)).
							Build()).
						SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(6).Build()).
						Build()),
				),
				object.OutgoingReferencesList[object.LocalReference]{},
			),
		)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("LinkerLike", func(t *testing.T) {
		// Compose a file out of a million segments, alternating
		// between slices of tens of bytes and small runs of
		// literal data, which is what a linker emits for large
		// executables. The resulting B-tree spans multiple
		// levels.
		var expected []byte
		b := &segmentListBuilder{}
		rng := rand.New(rand.NewPCG(5, 6))
		for range 500000 {
			input := rng.IntN(2)
			data := [][]byte{source0Data, source1Data}[input]
			size := rng.IntN(50) + 10
			offset := rng.IntN(len(data) - size)
			b.slice(uint64(input), uint64(offset), uint64(size))
			expected = append(expected, data[offset:][:size]...)

			literal := make([]byte, rng.IntN(5)+4)
			for i := range literal {
				literal[i] = byte(rng.Uint32())
			}
			b.inline(literal)
			expected = append(expected, literal...)
		}
		fileContents, err := compose(b.build(sourceSizesBytes...), sources)
		require.NoError(t, err)
		entry := util.Must(model_filesystem.NewFileContentsEntry(fileContents))
		require.GreaterOrEqual(t, entry.GetReference().Value.GetHeight(), 3)

		actual, err := fileReader.FileReadAll(ctx, entry, 1<<30)
		require.NoError(t, err)
		require.Equal(t, expected, actual)

		sequential, err := io.ReadAll(fileReader.FileOpenRead(ctx, entry, 0))
		require.NoError(t, err)
		require.Equal(t, expected, sequential)
	})
}
