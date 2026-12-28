package filesystem

import (
	"bufio"
	"context"
	"io"
	"math"
	"sync"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/encoding/utf8stat"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/storage/dag"

	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/buildbarn/go-cdc"
)

// isAllNullBytes returns true if a byte slice only contains null bytes.
// If a file chunk only contains null bytes, it may not be stored as a
// regular file chunk. Instead, such adjoining chunks should be encoded
// as a hole.
func isAllNullBytes(chunk []byte) bool {
	for _, b := range chunk {
		if b != 0 {
			return false
		}
	}
	return true
}

// fileContentsNode is a node of the B-tree containing the contents of
// a file that is under construction.
type fileContentsNode = btree.Node[model_filesystem_pb.FilePartView, model_filesystem_pb.FileSummaryView, fileContentsSummary]

// newFileContentsPart creates a leaf of the B-tree containing the
// contents of a file that is under construction.
func newFileContentsPart(part *model_filesystem_pb.FilePartBuilder, totalSizeBytes uint64, utf8Stat utf8stat.Stat) fileContentsNode {
	isHole, isSlice := part.HasHole(), part.HasSlice()
	return btree.NewLeaf[model_filesystem_pb.FilePartView, model_filesystem_pb.FileSummaryView](
		part.SetStats(newFileContentsStats(totalSizeBytes, utf8Stat)).Build(),
		fileContentsSummary{
			totalSizeBytes: totalSizeBytes,
			utf8Stat:       utf8Stat,
			sparse:         isHole,
			containsSlices: isSlice,
		},
	)
}

// newFileContentsBuilder creates a builder for the B-tree containing
// the contents of a file.
func newFileContentsBuilder[T model_core.ReferenceMetadata](ctx context.Context, parameters *FileCreationParameters, capturer FileMerkleTreeCapturer[T]) btree.Builder[model_filesystem_pb.FilePartView, model_filesystem_pb.FileSummaryView, fileContentsSummary, T] {
	return btree.NewBuilder(
		ctx,
		btree.Options[T]{
			Capturer:           model_core.CreatedObjectCapturerFunc[T](capturer.CaptureFileContentsList),
			ChunkingParameters: parameters.fileContentsListParameters,
		},
		model_core.DeterministicMessageObjectCreator[T, list_pb.ListView[model_filesystem_pb.FileContentsView]](parameters.fileContentsListCreator),
		btree.Summarizer[model_filesystem_pb.FilePartView, model_filesystem_pb.FileSummaryView, fileContentsSummary](fileContentsSummarizer{}),
	)
}

// maybeWriteHole writes hole entries if one or more previous chunks
// only consisted of null bytes.
func maybeWriteHole[T model_core.ReferenceMetadata](treeBuilder btree.Builder[model_filesystem_pb.FilePartView, model_filesystem_pb.FileSummaryView, fileContentsSummary, T], holeSizeBytes uint64) error {
	if holeSizeBytes > 0 {
		if err := treeBuilder.PushChild(
			model_core.NewSimplePatchedMessage[T](newFileContentsPart(
				(&model_filesystem_pb.FilePartBuilder{}).SetHole((&wellknown.EmptyBuilder{}).Build()),
				holeSizeBytes,
				0,
			)),
		); err != nil {
			return err
		}
	}
	return nil
}

// CreateFileMerkleTree constructs file contents with their outgoing
// references. If the file is empty, the file contents are left unset.
// Data returned by the Peeker is copied into the objects that are
// created, meaning that callers may reuse its buffer once this function
// returns.
func CreateFileMerkleTree[T model_core.ReferenceMetadata](ctx context.Context, parameters *FileCreationParameters, f cdc.Peeker, capturer FileMerkleTreeCapturer[T]) (model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], T], error) {
	chunkReader := parameters.contentDefinedChunker.NewChunkReader(f)
	chunkCreator := model_core.DeterministicMessageObjectCreator[T, wellknown.BytesValueView](parameters.chunkCreator)
	chunkCapturer := model_core.CreatedObjectCapturerFunc[T](capturer.CaptureChunk)
	treeBuilder := newFileContentsBuilder(ctx, parameters, capturer)
	defer treeBuilder.Discard()

	currentHoleSizeBytes := uint64(0)
	for {
		// Permit cancelation.
		if err := util.StatusFromContext(ctx); err != nil {
			return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], T]{}, err
		}

		// Read the next chunk of data from the file and create
		// a chunk object out of it.
		chunk, err := chunkReader.ReadNextChunk()
		if err != nil {
			if err == io.EOF {
				// Emit the final lists of FileContents
				// messages and return the FileContents
				// message of the file's root.
				if err := maybeWriteHole(treeBuilder, currentHoleSizeBytes); err != nil {
					return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], T]{}, err
				}
				root, err := treeBuilder.FinalizeSingle()
				return model_core.NewPatchedMessage(root.Message.Built, root.Patcher), err
			}
			return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], T]{}, err
		}
		if isAllNullBytes(chunk) {
			currentHoleSizeBytes += uint64(len(chunk))
		} else {
			if err := maybeWriteHole(treeBuilder, currentHoleSizeBytes); err != nil {
				return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], T]{}, err
			}
			currentHoleSizeBytes = 0

			capturedChunk, err := chunkCreator.WriteObject(
				ctx,
				chunkCapturer,
				model_core.NewSimplePatchedMessage[T]((&wellknown.BytesValueBuilder{}).SetValue(chunk).Build()),
			)
			if err != nil {
				return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], T]{}, err
			}

			// Insert a FileContents message for it into the B-tree.
			if err := treeBuilder.PushChild(
				model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[T]) fileContentsNode {
					return newFileContentsPart(
						(&model_filesystem_pb.FilePartBuilder{}).
							SetChunkReference(patcher.AddDecodableReference(capturedChunk).Build()),
						uint64(len(chunk)),
						utf8stat.Compute(chunk),
					)
				}),
			); err != nil {
				return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], T]{}, err
			}
		}
	}
}

// chunkingReaderPool contains readers created by NewChunkingReader()
// that are not in use. CreateFileMerkleTreeFromReader() reuses them,
// as allocating their buffers is expensive.
var chunkingReaderPool sync.Pool

// CreateFileMerkleTreeFromReader is identical to CreateFileMerkleTree(),
// except that it reads the contents of a file through a chunking reader
// that is reused across calls.
func CreateFileMerkleTreeFromReader[T model_core.ReferenceMetadata](ctx context.Context, parameters *FileCreationParameters, f io.Reader, capturer FileMerkleTreeCapturer[T]) (model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], T], error) {
	r, ok := chunkingReaderPool.Get().(*bufio.Reader)
	if !ok || r.Size() < parameters.getChunkingBufferSizeBytes() {
		r = parameters.NewChunkingReader(nil)
	}
	r.Reset(f)
	fileContents, err := CreateFileMerkleTree(ctx, parameters, r, capturer)

	// Prevent the pool from keeping the file alive.
	r.Reset(nil)
	chunkingReaderPool.Put(r)
	return fileContents, err
}

// CreateFileMerkleTreeFromFile is identical to
// CreateFileMerkleTreeFromReader(), except that it reads the contents
// of a file through its io.ReaderAt interface.
func CreateFileMerkleTreeFromFile[T model_core.ReferenceMetadata](ctx context.Context, parameters *FileCreationParameters, f io.ReaderAt, capturer FileMerkleTreeCapturer[T]) (model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], T], error) {
	return CreateFileMerkleTreeFromReader(ctx, parameters, io.NewSectionReader(f, 0, math.MaxInt64), capturer)
}

// CreateChunkDiscardingFileMerkleTree is a helper function for creating
// a Merkle tree of a file and immediately constructing an
// ObjectContentsWalker for it. This function takes ownership of the
// file that is provided. Its contents may be re-read when the
// ObjectContentsWalker is accessed, and it will be released when no
// more ObjectContentsWalkers for the file exist.
func CreateChunkDiscardingFileMerkleTree(ctx context.Context, parameters *FileCreationParameters, f filesystem.FileReader) (model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], dag.ObjectContentsWalker], error) {
	fileContents, err := CreateFileMerkleTreeFromFile(
		ctx,
		parameters,
		f,
		ChunkDiscardingFileMerkleTreeCapturer,
	)
	if err != nil {
		f.Close()
		return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], dag.ObjectContentsWalker]{}, err
	}

	if !fileContents.Message.IsSet() {
		// File is empty. Close the file immediately, so that it
		// doesn't leak.
		f.Close()
		return model_core.NewSimplePatchedMessage[dag.ObjectContentsWalker](protorecord.Built[model_filesystem_pb.FileContentsView]{}), nil
	}

	// Indices of references are reassigned once the caller merges
	// the patcher into that of an enclosing message.
	topLevelContents, _ := model_core.SortAndSetReferences(fileContents)
	contents := topLevelContents.Message
	reference := GetFileContentsReference(contents)
	if !reference.IsSet() {
		// File only consists of a hole.
		f.Close()
		return model_core.NewSimplePatchedMessage[dag.ObjectContentsWalker](fileContents.Message), nil
	}
	decodingParameters := reference.GetDecodingParameters()

	return model_core.NewPatchedMessage(
		fileContents.Message,
		model_core.MapReferencePatcherMetadata(
			fileContents.Patcher,
			func(capturedObject model_core.MetadataEntry[model_core.CreatedObjectTree]) dag.ObjectContentsWalker {
				return NewCapturedFileWalker(
					parameters,
					f,
					capturedObject.LocalReference,
					GetFileContentsStats(contents).GetTotalSizeBytes(),
					&capturedObject.Metadata,
					decodingParameters,
				)
			},
		),
	), nil
}
