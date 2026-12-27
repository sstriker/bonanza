package filesystem_test

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"math/rand/v2"
	"strconv"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/encoding/utf8stat"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	"bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	model_chunking_pb "bonanza.build/pkg/proto/model/chunking"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/dag"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/buildbarn/go-cdc"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"

	"golang.org/x/sync/errgroup"
)

func TestCreateFileMerkleTree(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	fileCreationParameters, err := model_filesystem.NewFileCreationParameters(
		protorecord.ToView(
			(&model_filesystem_pb.FileCreationParametersBuilder{}).
				SetAccess((&model_filesystem_pb.FileAccessParametersBuilder{}).Build()).
				SetChunkParameters((&model_chunking_pb.ParametersBuilder{}).
					SetMinimumSizeBytes(1<<16).
					SetHorizonSizeBytes(1<<19).Build()).
				SetFileContentsListParameters((&model_chunking_pb.ParametersBuilder{}).
					SetMinimumSizeBytes(1<<12).
					SetHorizonSizeBytes(8<<12).Build()).
				Build(),
		),
		util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1)),
		model_encoding.NewBinaryEncoderFactory(true),
	)
	require.NoError(t, err)

	t.Run("EmptyFile", func(t *testing.T) {
		// Empty files should be represented by leaving the
		// resulting FileContents set to nil. There shouldn't
		// be any objects that need to be written to storage.
		capturer := NewMockFileMerkleTreeCapturerForTesting(ctrl)

		rootFileContents, err := model_filesystem.CreateFileMerkleTreeFromReader(
			ctx,
			fileCreationParameters,
			bytes.NewBuffer(nil),
			capturer,
		)
		require.NoError(t, err)
		require.True(t, rootFileContents.IsSet())
		require.False(t, rootFileContents.Message.IsSet())
	})

	t.Run("Hello", func(t *testing.T) {
		// Small files should be represented as single objects.
		// There should be no FileContents list, as those are
		// only used to join multiple objects together.
		capturer := NewMockFileMerkleTreeCapturerForTesting(ctrl)
		metadata1 := NewMockReferenceMetadata(ctrl)
		capturer.EXPECT().CaptureChunk(gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, createdObject model_core.CreatedObject[model_core.ReferenceMetadata]) (model_core.ReferenceMetadata, error) {
				require.Equal(t, object.MustNewSHA256V1LocalReference("7d27b804bcf8980229bfab2ec517d6730610a2302c9ae3c194b5159cc4aeae59", 6, 0, 0, 0), createdObject.GetLocalReference())
				return metadata1, nil
			})

		rootFileContents, err := model_filesystem.CreateFileMerkleTreeFromReader(
			ctx,
			fileCreationParameters,
			bytes.NewBufferString("Hello"),
			capturer,
		)
		require.NoError(t, err)

		references, metadata := rootFileContents.Patcher.SortAndSetReferences()
		protorecordtest.RequireEqualBuilders(t, (&model_filesystem_pb.FileContentsBuilder{}).SetLeaf((&model_filesystem_pb.FilePartBuilder{}).SetChunkReference((&model_core_pb.DecodableReferenceBuilder{}).
			SetReference(new(model_core_pb.Reference(0))).Build()).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(5).SetUtf8Stat(1).Build()).Build()), rootFileContents.Message)
		require.Equal(t, object.OutgoingReferencesList[object.LocalReference]{
			object.MustNewSHA256V1LocalReference("7d27b804bcf8980229bfab2ec517d6730610a2302c9ae3c194b5159cc4aeae59", 6, 0, 0, 0),
		}, references)
		require.Equal(t, []model_core.ReferenceMetadata{metadata1}, metadata)
	})

	t.Run("ReusedReader", func(t *testing.T) {
		// CreateFileMerkleTreeFromReader() reuses buffered
		// readers across files. Reusing a single reader for
		// multiple files by calling Reset() should yield the
		// same results as providing the files from memory
		// through a BytesPeeker, regardless of the sizes of the
		// files. The reader is reused explicitly, as sync.Pool
		// does not guarantee that readers are reused.
		rng := rand.NewChaCha8([32]byte{})
		var files [][]byte
		for _, sizeBytes := range []int{3 << 20, 5, 0, 1 << 20, 100} {
			data := make([]byte, sizeBytes)
			rng.Read(data)
			files = append(files, data)
		}

		var capturedObjects []*object.Contents
		capturer := model_core.CreatedObjectCapturerFunc[model_core.NoopReferenceMetadata](
			func(ctx context.Context, createdObject model_core.CreatedObject[model_core.NoopReferenceMetadata]) (model_core.NoopReferenceMetadata, error) {
				capturedObjects = append(capturedObjects, createdObject.Contents)
				return model_core.NoopReferenceMetadata{}, nil
			},
		)
		createFileMerkleTree := func(f cdc.Peeker) (protorecord.Built[model_filesystem_pb.FileContentsView], object.OutgoingReferencesList[object.LocalReference]) {
			fileContents, err := model_filesystem.CreateFileMerkleTree(
				ctx,
				fileCreationParameters,
				f,
				model_filesystem.NewSimpleFileMerkleTreeCapturer(capturer),
			)
			require.NoError(t, err)
			references, _ := fileContents.Patcher.SortAndSetReferences()
			return fileContents.Message, references
		}

		reusedReader := bufio.NewReaderSize(nil, 2<<20)
		for _, data := range files {
			expectedMessage, expectedReferences := createFileMerkleTree(cdc.NewBytesPeeker(data))
			reusedReader.Reset(bytes.NewReader(data))
			actualMessage, actualReferences := createFileMerkleTree(reusedReader)
			protorecordtest.RequireEqualBuilders(t, expectedMessage, actualMessage)
			require.Equal(t, expectedReferences, actualReferences)
		}

		// Objects may not refer to the buffer of the reader, as
		// its contents are overwritten when reading the next
		// file. Their contents should thus still match their
		// references after all files have been processed.
		require.NotEmpty(t, capturedObjects)
		for _, contents := range capturedObjects {
			_, err := object.NewContentsFromFullData(contents.GetLocalReference(), contents.GetFullData())
			require.NoError(t, err)
		}
	})

	t.Run("FromFile", func(t *testing.T) {
		// Readers may be reused across calls, both sequentially
		// and concurrently, and for files of different sizes.
		// This should yield the same results as creating Merkle
		// trees of the files from memory.
		rng := rand.NewChaCha8([32]byte{})
		files := make([][]byte, 32)
		for i := range files {
			files[i] = make([]byte, (i*7%len(files))<<17+i)
			rng.Read(files[i])
		}

		actualContents := make([]model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], model_core.NoopReferenceMetadata], len(files))
		var group errgroup.Group
		group.SetLimit(4)
		for i, data := range files {
			group.Go(func() (err error) {
				actualContents[i], err = model_filesystem.CreateFileMerkleTreeFromFile(
					ctx,
					fileCreationParameters,
					bytes.NewReader(data),
					model_filesystem.NewSimpleFileMerkleTreeCapturer(model_core.DiscardingCreatedObjectCapturer),
				)
				return err
			})
		}
		require.NoError(t, group.Wait())

		for i, data := range files {
			expectedContents, err := model_filesystem.CreateFileMerkleTree(
				ctx,
				fileCreationParameters,
				cdc.NewBytesPeeker(data),
				model_filesystem.NewSimpleFileMerkleTreeCapturer(model_core.DiscardingCreatedObjectCapturer),
			)
			require.NoError(t, err)
			require.True(t, model_core.PatchedMessagesEqual(expectedContents, actualContents[i]))
		}
	})

	t.Run("PooledReaderTooSmall", func(t *testing.T) {
		// The buffers of readers that are reused may be too
		// small for other file creation parameters, whose
		// chunker peeks further ahead. Such readers may not be
		// used.
		largeFileCreationParameters, err := model_filesystem.NewFileCreationParameters(
			protorecord.ToView(
				(&model_filesystem_pb.FileCreationParametersBuilder{}).
					SetAccess((&model_filesystem_pb.FileAccessParametersBuilder{}).Build()).
					SetChunkParameters((&model_chunking_pb.ParametersBuilder{}).
						SetMinimumSizeBytes(1<<20).
						SetHorizonSizeBytes(1<<20).Build()).
					SetFileContentsListParameters((&model_chunking_pb.ParametersBuilder{}).
						SetMinimumSizeBytes(1<<12).
						SetHorizonSizeBytes(8<<12).Build()).
					Build(),
			),
			util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1)),
			model_encoding.NewBinaryEncoderFactory(true),
		)
		require.NoError(t, err)

		rng := rand.NewChaCha8([32]byte{})
		data := make([]byte, 7<<20)
		rng.Read(data)
		for range 3 {
			for _, parameters := range []*model_filesystem.FileCreationParameters{fileCreationParameters, largeFileCreationParameters} {
				expectedContents, err := model_filesystem.CreateFileMerkleTree(
					ctx,
					parameters,
					cdc.NewBytesPeeker(data),
					model_filesystem.NewSimpleFileMerkleTreeCapturer(model_core.DiscardingCreatedObjectCapturer),
				)
				require.NoError(t, err)
				actualContents, err := model_filesystem.CreateFileMerkleTreeFromReader(
					ctx,
					parameters,
					bytes.NewReader(data),
					model_filesystem.NewSimpleFileMerkleTreeCapturer(model_core.DiscardingCreatedObjectCapturer),
				)
				require.NoError(t, err)
				require.True(t, model_core.PatchedMessagesEqual(expectedContents, actualContents))
			}
		}
	})

	t.Run("ChaCha8_1GB", func(t *testing.T) {
		// Create a Merkle tree for a 1 GB file consisting of
		// the first 1 GB of data returned by a ChaCha8 random
		// number generator with the seed set to zero. The
		// resulting tree should have a height of two.
		rng := rand.NewChaCha8([32]byte{})
		rootFileContents, err := model_filesystem.CreateFileMerkleTreeFromReader(
			ctx,
			fileCreationParameters,
			io.LimitReader(rng, 1<<30),
			model_filesystem.NewSimpleFileMerkleTreeCapturer(model_core.DiscardingCreatedObjectCapturer),
		)
		require.NoError(t, err)

		references, _ := rootFileContents.Patcher.SortAndSetReferences()
		protorecordtest.RequireEqualBuilders(t, (&model_filesystem_pb.FileContentsBuilder{}).SetParent((&model_filesystem_pb.FileContents_ParentBuilder{}).SetReference((&model_core_pb.DecodableReferenceBuilder{}).
			SetReference(new(model_core_pb.Reference(0))).Build()).SetSummary((&model_filesystem_pb.FileSummaryBuilder{}).SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(1<<30).Build()).SetSparse(false).Build()).Build()), rootFileContents.Message)
		require.Equal(t, object.OutgoingReferencesList[object.LocalReference]{
			object.MustNewSHA256V1LocalReference("8a7220b7efa2bfb84aa5a3a5eda62b02b8cd373f2a4b915ef055ba664d550696", 6659, 2, 120, 8156),
		}, references)
	})

	t.Run("UTF8Text", func(t *testing.T) {
		// Create a Merkle tree for a large text file containing
		// multi-byte runes, so that chunk boundaries are likely
		// to split runes. The UTF-8 stat of the root should be
		// identical to that of the file as a whole.
		rng := rand.New(rand.NewPCG(1, 2))
		pieces := []string{"a", "b", " ", "\n", "é", "€", "𝄞"}
		var text bytes.Buffer
		for text.Len() < 64<<20 {
			text.WriteString(pieces[rng.IntN(len(pieces))])
		}
		text.WriteString("\n")
		expectedStat := utf8stat.Compute(text.Bytes())
		require.True(t, expectedStat.IsValidFile())
		require.True(t, expectedStat.HasTrailingNewline())

		rootFileContents, err := model_filesystem.CreateFileMerkleTreeFromReader(
			ctx,
			fileCreationParameters,
			&text,
			model_filesystem.NewSimpleFileMerkleTreeCapturer(model_core.DiscardingCreatedObjectCapturer),
		)
		require.NoError(t, err)

		references, _ := rootFileContents.Patcher.SortAndSetReferences()
		require.Len(t, references, 1)
		require.Greater(t, references[0].GetHeight(), 1)
		require.Equal(t, uint64(expectedStat), model_filesystem.GetFileContentsStats(protorecord.ToView(rootFileContents.Message)).GetUtf8Stat())
	})
}

// bytesFileReader is a filesystem.FileReader that reads from a byte
// slice, without any holes.
type bytesFileReader struct {
	*bytes.Reader
	closed bool
}

func newBytesFileReader(data []byte) *bytesFileReader {
	return &bytesFileReader{Reader: bytes.NewReader(data)}
}

func (r *bytesFileReader) Close() error {
	r.closed = true
	return nil
}

func (r *bytesFileReader) GetNextRegionOffset(offset int64, regionType filesystem.RegionType) (int64, error) {
	if offset >= r.Size() {
		return 0, io.EOF
	}
	if regionType == filesystem.Data {
		return offset, nil
	}
	return r.Size(), nil
}

func (r *bytesFileReader) Len() (int64, error) {
	return r.Size(), nil
}

// getObjectsWrittenCount returns the number of objects containing a
// given type of message that were reported as being written to storage.
func getObjectsWrittenCount(t *testing.T, typeName string) uint64 {
	metricFamilies, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, metricFamily := range metricFamilies {
		if metricFamily.GetName() == "bonanza_message_object_creator_objects_written_size_bytes" {
			for _, metric := range metricFamily.GetMetric() {
				for _, label := range metric.GetLabel() {
					if label.GetName() == "type" && label.GetValue() == typeName {
						return metric.GetHistogram().GetSampleCount()
					}
				}
			}
		}
	}
	return 0
}

func TestCreateChunkDiscardingFileMerkleTree(t *testing.T) {
	fileCreationParameters, err := model_filesystem.NewFileCreationParameters(
		protorecord.ToView(
			(&model_filesystem_pb.FileCreationParametersBuilder{}).
				SetAccess((&model_filesystem_pb.FileAccessParametersBuilder{}).Build()).
				SetChunkParameters((&model_chunking_pb.ParametersBuilder{}).
					SetMinimumSizeBytes(1<<16).
					SetHorizonSizeBytes(1<<19).Build()).
				SetFileContentsListParameters((&model_chunking_pb.ParametersBuilder{}).
					SetMinimumSizeBytes(1<<12).
					SetHorizonSizeBytes(8<<12).Build()).
				Build(),
		),
		util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1)),
		model_encoding.NewBinaryEncoderFactory(true),
	)
	require.NoError(t, err)

	fileContentsListTypeName := messagetype.Name(list_pb.ListView[model_filesystem_pb.FileContentsView]{}.Type())
	rng := rand.NewChaCha8([32]byte{})
	for _, sizeBytes := range []int{5, 3 << 20} {
		// Both files consisting of a single chunk and files
		// having a contents list need to be inspected before
		// the indices of references are assigned by the caller.
		data := make([]byte, sizeBytes)
		rng.Read(data)
		f := newBytesFileReader(data)
		fileContents, err := model_filesystem.CreateChunkDiscardingFileMerkleTree(context.Background(), fileCreationParameters, f)
		require.NoError(t, err)
		require.False(t, f.closed)

		// Callers merge the patcher into that of an enclosing
		// message, causing the indices to be reassigned.
		patcher := model_core.NewReferencePatcher[dag.ObjectContentsWalker]()
		properties := (&model_filesystem_pb.FilePropertiesBuilder{}).
			SetContents(fileContents.Merge(patcher)).
			Build()
		references, walkers := patcher.SortAndSetReferences()
		require.Len(t, references, 1)
		require.Len(t, walkers, 1)
		require.Equal(t, uint64(sizeBytes), model_filesystem.GetFileContentsStats(
			protorecord.ToView(properties).GetContents(),
		).GetTotalSizeBytes())

		// Uploading the file should yield all objects of its
		// Merkle tree. Chunks are recreated from the file, which
		// should be closed once all objects have been obtained.
		// Every object should be reported as being written.
		chunksWrittenBefore := getObjectsWrittenCount(t, "google.protobuf.BytesValue")
		listsWrittenBefore := getObjectsWrittenCount(t, fileContentsListTypeName)
		var chunksCount, listsCount uint64
		var walk func(reference object.LocalReference, w dag.ObjectContentsWalker)
		walk = func(reference object.LocalReference, w dag.ObjectContentsWalker) {
			contents, children, err := w.GetContents(context.Background())
			require.NoError(t, err)
			require.Equal(t, reference, contents.GetLocalReference())
			require.Len(t, children, contents.GetDegree())
			if contents.GetDegree() == 0 {
				chunksCount++
			} else {
				listsCount++
			}
			for i, child := range children {
				walk(contents.GetOutgoingReference(i), child)
			}
		}
		walk(references[0], walkers[0])
		require.True(t, f.closed)
		require.Equal(t, chunksWrittenBefore+chunksCount, getObjectsWrittenCount(t, "google.protobuf.BytesValue"))
		require.Equal(t, listsWrittenBefore+listsCount, getObjectsWrittenCount(t, fileContentsListTypeName))
	}
}

func BenchmarkCreateChunkDiscardingFileMerkleTree(b *testing.B) {
	// Let chunks be compressed and encrypted, so that the
	// benchmark includes the cost of encoding them.
	fileCreationParameters := util.Must(model_filesystem.NewFileCreationParameters(
		protorecord.ToView(
			(&model_filesystem_pb.FileCreationParametersBuilder{}).
				SetAccess((&model_filesystem_pb.FileAccessParametersBuilder{}).
					SetChunkEncoders(protorecord.BuildRepeatedMessage(
						(&model_encoding_pb.BinaryEncoderBuilder{}).
							SetZstdCompressing((&wellknown.EmptyBuilder{}).Build()).
							Build(),
						(&model_encoding_pb.BinaryEncoderBuilder{}).
							SetEncrypting((&model_encoding_pb.EncryptingBinaryEncoderBuilder{}).
								SetEncryptionKey(make([]byte, 32)).
								Build()).
							Build(),
					)).
					Build()).
				SetChunkParameters((&model_chunking_pb.ParametersBuilder{}).
					SetMinimumSizeBytes(64*1024).
					SetHorizonSizeBytes(512*1024).Build()).
				SetFileContentsListParameters((&model_chunking_pb.ParametersBuilder{}).
					SetMinimumSizeBytes(4*1024).
					SetHorizonSizeBytes(8*4*1024).Build()).
				Build(),
		),
		util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1)),
		model_encoding.NewBinaryEncoderFactory(true),
	))

	rng := rand.NewChaCha8([32]byte{})
	for _, sizeBytes := range []int{1 << 10, 64 << 10, 1 << 20, 2 << 20, 64 << 20} {
		data := make([]byte, sizeBytes)
		rng.Read(data)
		b.Run(strconv.Itoa(sizeBytes), func(b *testing.B) {
			b.SetBytes(int64(sizeBytes))
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					fileContents, err := model_filesystem.CreateChunkDiscardingFileMerkleTree(context.Background(), fileCreationParameters, newBytesFileReader(data))
					if err != nil {
						b.Fatal(err)
					}
					fileContents.Discard()
				}
			})
		})
	}
}
