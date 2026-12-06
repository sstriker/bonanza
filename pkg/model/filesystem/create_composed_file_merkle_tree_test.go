package filesystem_test

import (
	"bytes"
	"context"
	"io"
	"math/rand/v2"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	model_chunking_pb "bonanza.build/pkg/proto/model/chunking"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem"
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

func (s *composedFileObjectStore) CaptureChunk(ctx context.Context, contents *object.Contents) (model_core.NoopReferenceMetadata, error) {
	s.objects[contents.GetLocalReference()] = contents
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
	fileReader := model_filesystem.NewFileReader(
		model_parser.NewParsedObjectReader(
			store,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](fileCreationParameters.GetFileContentsListEncoder()),
				model_filesystem.NewFileContentsListObjectParser[object.LocalReference](),
			),
		),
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
		r, err := model_filesystem.NewSegmentListReader(bytes.NewReader(segments))
		if err != nil {
			return model_core.Message[model_filesystem_pb.FileContentsView, object.LocalReference]{}, err
		}
		fileContents, err := model_filesystem.CreateComposedFileMerkleTree(ctx, fileCreationParameters, r, sources, store)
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

		fileContents, err := compose(b.build(3), sources)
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
		fileContents, err := compose((&segmentListBuilder{}).inline(data).fill(0x41, 300000).slice(1, 5, 10).build(3), sources)
		require.NoError(t, err)
		requireContents(t, append(append(append([]byte(nil), data...), bytes.Repeat([]byte{0x41}, 300000)...), source1Data[5:15]...), fileContents)
	})

	t.Run("InlineNullBytes", func(t *testing.T) {
		// Inline data consisting of null bytes should be
		// stored as a hole, as opposed to a chunk.
		fileContents, err := compose((&segmentListBuilder{}).inline(make([]byte, 100)).build(3), sources)
		require.NoError(t, err)
		require.Equal(t, model_filesystem_pb.FilePart_Hole_case, requireLeaf(t, fileContents).WhichKind())
		require.Equal(t, uint64(100), model_filesystem.GetFileContentsStats(fileContents.Message).GetTotalSizeBytes())
	})

	t.Run("SingleSliceOfEntireSource", func(t *testing.T) {
		// A file consisting of a single slice covering an entire
		// source file is identical to the source file.
		fileContents, err := compose((&segmentListBuilder{}).slice(1, 0, uint64(len(source1Data))).build(3), sources)
		require.NoError(t, err)
		protorecordtest.RequireEqual(t, sources[1].Message, fileContents.Message)
		require.Equal(t, sources[1].OutgoingReferences, fileContents.OutgoingReferences)
		requireContents(t, source1Data, fileContents)
	})

	t.Run("SingleSliceOfPartOfSource", func(t *testing.T) {
		// Slices may not be stored at the root of a file's
		// B-tree. A single slice should thus be split up.
		fileContents, err := compose((&segmentListBuilder{}).slice(0, 7, 1000).build(3), sources)
		require.NoError(t, err)
		require.Equal(t, model_core_btree_pb.Node_Parent_case, fileContents.Message.WhichLevel())
		requireContents(t, source0Data[7:1007], fileContents)

		fileContents, err = compose((&segmentListBuilder{}).slice(0, 7, 1000).inline([]byte("Hello")).build(3), sources)
		require.NoError(t, err)
		require.Equal(t, model_core_btree_pb.Node_Parent_case, fileContents.Message.WhichLevel())
		requireContents(t, append(append([]byte(nil), source0Data[7:1007]...), "Hello"...), fileContents)
	})

	t.Run("SingleInline", func(t *testing.T) {
		fileContents, err := compose((&segmentListBuilder{}).inline([]byte("Hello")).build(3), sources)
		require.NoError(t, err)
		require.Equal(t, model_filesystem_pb.FilePart_ChunkReference_case, requireLeaf(t, fileContents).WhichKind())
		requireContents(t, []byte("Hello"), fileContents)
	})

	t.Run("OnlyNullBytes", func(t *testing.T) {
		fileContents, err := compose((&segmentListBuilder{}).fill(0, 10).slice(2, 0, 100).build(3), sources)
		require.NoError(t, err)
		require.Equal(t, model_filesystem_pb.FilePart_Hole_case, requireLeaf(t, fileContents).WhichKind())
		require.Equal(t, uint64(110), model_filesystem.GetFileContentsStats(fileContents.Message).GetTotalSizeBytes())
	})

	t.Run("Empty", func(t *testing.T) {
		r := util.Must(model_filesystem.NewSegmentListReader(bytes.NewReader((&segmentListBuilder{}).build(3))))
		fileContents, err := model_filesystem.CreateComposedFileMerkleTree(ctx, fileCreationParameters, r, sources, store)
		require.NoError(t, err)
		require.False(t, fileContents.Message.IsSet())
	})

	t.Run("SliceOutOfBounds", func(t *testing.T) {
		_, err := compose((&segmentListBuilder{}).slice(0, 99990, 11).build(3), sources)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("WrongNumberOfSources", func(t *testing.T) {
		_, err := compose((&segmentListBuilder{}).slice(0, 0, 1).build(2), sources)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("SliceOfComposedFile", func(t *testing.T) {
		// Slices may not refer to files that contain slices
		// themselves. This is detected when reading.
		composed, err := compose((&segmentListBuilder{}).slice(0, 0, 3000).inline([]byte("x")).slice(1, 0, 3000).build(3), sources)
		require.NoError(t, err)
		fileContents, err := compose((&segmentListBuilder{}).slice(0, 0, 10).slice(1, 0, 6001).build(2), []model_core.Message[model_filesystem_pb.FileContentsView, object.LocalReference]{sources[0], composed})
		require.NoError(t, err)
		entry := util.Must(model_filesystem.NewFileContentsEntry(fileContents))
		_, err = fileReader.FileReadAll(ctx, entry, 1<<20)
		require.Equal(t, codes.InvalidArgument, status.Code(err), err)
	})

	t.Run("SliceAtTopLevel", func(t *testing.T) {
		// Slices may only be stored in lists.
		_, err := model_filesystem.NewFileContentsEntry(
			model_core.NewMessage(
				model_core.MustBuildView[model_filesystem_pb.FileContentsView](
					(&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).
						SetSlice((&model_filesystem_pb.FilePart_SliceBuilder{}).
							SetSuffix([]byte("Hello")).
							Build()).
						SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(5).Build()).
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
		fileContents, err := compose(b.build(3), sources)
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
