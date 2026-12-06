package filesystem

import (
	"bytes"
	"context"
	"io"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/encoding/utf8stat"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// maximumSuffixSizeBytes is the maximum size of literal data that
	// is stored as the suffix of a slice. Larger runs of data, and
	// data that is not preceded by a slice, are stored as chunks.
	maximumSuffixSizeBytes = 1 << 10

	// maximumComposedChunkSizeBytes is the maximum size of chunks
	// that are created to store literal data of composed files.
	maximumComposedChunkSizeBytes = 1 << 16
)

// ComposedFileMerkleTreeCapturer is used by
// CreateComposedFileMerkleTree() to capture the objects that it
// creates, and to obtain metadata for the objects of the source files
// that slices refer to.
type ComposedFileMerkleTreeCapturer[TReference any, TMetadata model_core.ReferenceMetadata] interface {
	FileMerkleTreeCapturer[TMetadata]
	model_core.ExistingObjectCapturer[TReference, TMetadata]
}

type pendingComposedPartKind int

const (
	pendingComposedPartNone pendingComposedPartKind = iota
	pendingComposedPartHole
	pendingComposedPartData
	pendingComposedPartSlice
)

// composedSlice describes a range of bytes of a source file, followed
// by a suffix of literal data.
type composedSlice struct {
	input       uint64
	offsetBytes uint64
	sizeBytes   uint64
	suffix      []byte
}

type composedFileMerkleTreeBuilder[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	context     context.Context
	parameters  *FileCreationParameters
	capturer    ComposedFileMerkleTreeCapturer[TReference, TMetadata]
	sources     []FileContentsEntry[TReference]
	treeBuilder btree.Builder[model_filesystem_pb.FilePartView, model_filesystem_pb.FileSummaryView, fileContentsSummary, TMetadata]

	// The first part of the file is not pushed into the B-tree
	// immediately, as slices may not be stored at the root of a
	// file's B-tree. If the first part is a slice, firstSlice
	// describes it.
	firstPart    model_core.PatchedMessage[fileContentsNode, TMetadata]
	firstSlice   *composedSlice
	hasFirstPart bool
	partsCount   int

	// The part that is currently being accumulated. Adjacent holes
	// and adjacent runs of data are coalesced, as are slices that
	// are contiguous within the same source.
	pendingKind      pendingComposedPartKind
	pendingSizeBytes uint64
	pendingData      []byte
	pendingSlice     composedSlice
}

func (b *composedFileMerkleTreeBuilder[TReference, TMetadata]) pushPart(part model_core.PatchedMessage[fileContentsNode, TMetadata], slice *composedSlice) error {
	b.partsCount++
	if b.partsCount == 1 {
		b.firstPart = part
		b.firstSlice = slice
		b.hasFirstPart = true
		return nil
	}
	if b.hasFirstPart {
		b.hasFirstPart = false
		if err := b.treeBuilder.PushChild(b.firstPart); err != nil {
			part.Discard()
			return err
		}
	}
	return b.treeBuilder.PushChild(part)
}

// newChunkPart stores data in a separate chunk object, and returns a
// part referring to it. Data consisting entirely of null bytes is
// stored as a hole.
func (b *composedFileMerkleTreeBuilder[TReference, TMetadata]) newChunkPart(data []byte) (model_core.PatchedMessage[fileContentsNode, TMetadata], error) {
	if isAllNullBytes(data) {
		return model_core.NewSimplePatchedMessage[TMetadata](newFileContentsPart(
			(&model_filesystem_pb.FilePartBuilder{}).SetHole((&wellknown.EmptyBuilder{}).Build()),
			uint64(len(data)),
			0,
		)), nil
	}
	encodedChunk, err := b.parameters.EncodeChunk(data)
	if err != nil {
		return model_core.PatchedMessage[fileContentsNode, TMetadata]{}, err
	}
	chunkMetadata, err := b.capturer.CaptureChunk(b.context, encodedChunk.Value)
	if err != nil {
		return model_core.PatchedMessage[fileContentsNode, TMetadata]{}, err
	}
	return model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) fileContentsNode {
		return newFileContentsPart(
			(&model_filesystem_pb.FilePartBuilder{}).
				SetChunkReference((&model_core_pb.DecodableReferenceBuilder{}).
					SetReference(patcher.AddReference(model_core.MetadataEntry[TMetadata]{
						LocalReference: encodedChunk.Value.GetLocalReference(),
						Metadata:       chunkMetadata,
					})).
					SetDecodingParameters(encodedChunk.GetDecodingParameters()).
					Build()),
			uint64(len(data)),
			utf8stat.Compute(data),
		)
	}), nil
}

// newSlicePart creates a part that refers to a range of bytes of a
// source file, followed by a suffix. The contents of the source file
// are constructed from its FileContentsEntry, as opposed to copying
// the original message, as composed files may contain millions of
// slices.
func (b *composedFileMerkleTreeBuilder[TReference, TMetadata]) newSlicePart(slice composedSlice) model_core.PatchedMessage[fileContentsNode, TMetadata] {
	source := &b.sources[slice.input]
	return model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) fileContentsNode {
		return newFileContentsPart(
			(&model_filesystem_pb.FilePartBuilder{}).
				SetSlice((&model_filesystem_pb.FilePart_SliceBuilder{}).
					SetSource(newFileContentsFromEntry(source, patcher, b.capturer.CaptureExistingObject(source.reference.Value))).
					SetOffsetBytes(slice.offsetBytes).
					SetSuffix(slice.suffix).
					Build()),
			slice.sizeBytes+uint64(len(slice.suffix)),
			0,
		)
	})
}

// flushPending emits the part that is currently being accumulated.
func (b *composedFileMerkleTreeBuilder[TReference, TMetadata]) flushPending() error {
	kind := b.pendingKind
	b.pendingKind = pendingComposedPartNone
	switch kind {
	case pendingComposedPartHole:
		return b.pushPart(
			model_core.NewSimplePatchedMessage[TMetadata](newFileContentsPart(
				(&model_filesystem_pb.FilePartBuilder{}).SetHole((&wellknown.EmptyBuilder{}).Build()),
				b.pendingSizeBytes,
				0,
			)),
			nil,
		)
	case pendingComposedPartData:
		data := b.pendingData
		b.pendingData = nil
		for len(data) > 0 {
			piece := data[:min(len(data), maximumComposedChunkSizeBytes)]
			data = data[len(piece):]
			part, err := b.newChunkPart(piece)
			if err != nil {
				return err
			}
			if err := b.pushPart(part, nil); err != nil {
				return err
			}
		}
		return nil
	case pendingComposedPartSlice:
		slice := b.pendingSlice
		b.pendingSlice = composedSlice{}
		return b.pushPart(b.newSlicePart(slice), &slice)
	default:
		return nil
	}
}

func (b *composedFileMerkleTreeBuilder[TReference, TMetadata]) addHole(sizeBytes uint64) error {
	if b.pendingKind != pendingComposedPartHole {
		if err := b.flushPending(); err != nil {
			return err
		}
		b.pendingKind = pendingComposedPartHole
		b.pendingSizeBytes = 0
	}
	b.pendingSizeBytes += sizeBytes
	return nil
}

func (b *composedFileMerkleTreeBuilder[TReference, TMetadata]) addData(data []byte) error {
	switch b.pendingKind {
	case pendingComposedPartSlice:
		if len(b.pendingSlice.suffix)+len(data) <= maximumSuffixSizeBytes {
			// Small amounts of data following a slice are
			// stored as the suffix of the slice.
			b.pendingSlice.suffix = append(b.pendingSlice.suffix, data...)
			return nil
		}
		if err := b.flushPending(); err != nil {
			return err
		}
		b.pendingKind = pendingComposedPartData
	case pendingComposedPartData:
	default:
		if err := b.flushPending(); err != nil {
			return err
		}
		b.pendingKind = pendingComposedPartData
	}
	b.pendingData = append(b.pendingData, data...)
	if len(b.pendingData) >= maximumComposedChunkSizeBytes {
		return b.flushPending()
	}
	return nil
}

func (b *composedFileMerkleTreeBuilder[TReference, TMetadata]) addSlice(input, offsetBytes, sizeBytes uint64) error {
	if pending := &b.pendingSlice; b.pendingKind == pendingComposedPartSlice && len(pending.suffix) == 0 && pending.input == input && pending.offsetBytes+pending.sizeBytes == offsetBytes {
		// Extend the previous slice, as it is contiguous with
		// the current one.
		pending.sizeBytes += sizeBytes
		return nil
	}
	if err := b.flushPending(); err != nil {
		return err
	}
	b.pendingKind = pendingComposedPartSlice
	b.pendingSlice = composedSlice{
		input:       input,
		offsetBytes: offsetBytes,
		sizeBytes:   sizeBytes,
	}
	return nil
}

// finalizeSingleSlice returns the contents of a file that consists of
// a single slice. As slices may not be stored at the root of a file's
// B-tree, the slice is either replaced by the contents of the source
// file, or split up into two parts.
func (b *composedFileMerkleTreeBuilder[TReference, TMetadata]) finalizeSingleSlice(slice *composedSlice, sources []model_core.Message[model_filesystem_pb.FileContentsView, TReference]) (model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata], error) {
	if len(slice.suffix) == 0 && slice.offsetBytes == 0 && slice.sizeBytes == b.sources[slice.input].endBytes {
		// Slice covers the entire source file. Use the
		// contents of the source file.
		return model_core.Patch(b.capturer, sources[slice.input]), nil
	}

	if len(slice.suffix) > 0 {
		if err := b.treeBuilder.PushChild(b.newSlicePart(composedSlice{
			input:       slice.input,
			offsetBytes: slice.offsetBytes,
			sizeBytes:   slice.sizeBytes,
		})); err != nil {
			return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, err
		}
		chunk, err := b.newChunkPart(slice.suffix)
		if err != nil {
			return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, err
		}
		if err := b.treeBuilder.PushChild(chunk); err != nil {
			return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, err
		}
	} else {
		if slice.sizeBytes < 2 {
			return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, status.Error(codes.Unimplemented, "Composed files consisting of a single byte of a larger source file are not supported")
		}
		halfSizeBytes := slice.sizeBytes / 2
		for _, half := range []composedSlice{
			{input: slice.input, offsetBytes: slice.offsetBytes, sizeBytes: halfSizeBytes},
			{input: slice.input, offsetBytes: slice.offsetBytes + halfSizeBytes, sizeBytes: slice.sizeBytes - halfSizeBytes},
		} {
			if err := b.treeBuilder.PushChild(b.newSlicePart(half)); err != nil {
				return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, err
			}
		}
	}
	return b.finalize()
}

func (b *composedFileMerkleTreeBuilder[TReference, TMetadata]) finalize() (model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata], error) {
	root, err := b.treeBuilder.FinalizeSingle()
	return model_core.NewPatchedMessage(root.Message.Built, root.Patcher), err
}

// CreateComposedFileMerkleTree creates a Merkle tree for a file whose
// contents are described by a segment list, without reading the
// contents of the source files. Ranges of bytes of source files are
// stored as slices, small amounts of literal data following them are
// stored as suffixes of these slices, other literal data is stored as
// chunks, and runs of null bytes are stored as holes. Reading the
// resulting file causes the data of the source files to be read on
// demand.
//
// Sources may not themselves contain slices. This is not validated by
// this function, but by FileReader when reading the resulting file.
func CreateComposedFileMerkleTree[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	parameters *FileCreationParameters,
	segments *SegmentListReader,
	sources []model_core.Message[model_filesystem_pb.FileContentsView, TReference],
	capturer ComposedFileMerkleTreeCapturer[TReference, TMetadata],
) (model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata], error) {
	if inputsCount := segments.GetInputsCount(); uint64(len(sources)) != inputsCount {
		return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, status.Errorf(codes.InvalidArgument, "Segment list expects %d inputs, while %d sources were provided", inputsCount, len(sources))
	}
	sourceEntries := make([]FileContentsEntry[TReference], 0, len(sources))
	for i, source := range sources {
		entry, err := NewFileContentsEntry(source)
		if err != nil {
			return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, util.StatusWrapf(err, "Invalid contents of source %d", i)
		}
		sourceEntries = append(sourceEntries, entry)
	}

	b := composedFileMerkleTreeBuilder[TReference, TMetadata]{
		context:     ctx,
		parameters:  parameters,
		capturer:    capturer,
		sources:     sourceEntries,
		treeBuilder: newFileContentsBuilder(ctx, parameters, capturer),
	}
	defer func() {
		b.treeBuilder.Discard()
		if b.hasFirstPart {
			b.firstPart.Discard()
		}
	}()

	for {
		if err := util.StatusFromContext(ctx); err != nil {
			return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, err
		}
		segment, err := segments.Next()
		if err == io.EOF {
			break
		} else if err != nil {
			return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, err
		}

		switch segment.Kind {
		case SegmentKindSlice:
			source := &sourceEntries[segment.Input]
			sourceSizeBytes := source.GetEndBytes()
			if segment.OffsetBytes > sourceSizeBytes || segment.SizeBytes > sourceSizeBytes-segment.OffsetBytes {
				return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, status.Errorf(codes.InvalidArgument, "Slice at offset %d with size %d exceeds the size of input %d, which is %d bytes", segment.OffsetBytes, segment.SizeBytes, segment.Input, sourceSizeBytes)
			}
			if source.IsHole() {
				// Slices of files consisting of null
				// bytes are holes.
				err = b.addHole(segment.SizeBytes)
			} else {
				err = b.addSlice(segment.Input, segment.OffsetBytes, segment.SizeBytes)
			}
		case SegmentKindInline:
			err = b.addData(segment.Data)
		case SegmentKindFill:
			if segment.FillByte == 0 {
				err = b.addHole(segment.SizeBytes)
			} else {
				// Expand runs of non-null bytes in
				// pieces, so that their size does not
				// affect memory usage.
				piece := bytes.Repeat([]byte{segment.FillByte}, int(min(segment.SizeBytes, maximumComposedChunkSizeBytes)))
				for remainingBytes := segment.SizeBytes; remainingBytes > 0 && err == nil; {
					n := min(remainingBytes, uint64(len(piece)))
					err = b.addData(piece[:n])
					remainingBytes -= n
				}
			}
		}
		if err != nil {
			return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, err
		}
	}
	if err := b.flushPending(); err != nil {
		return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, err
	}

	if b.hasFirstPart {
		// File consists of a single part.
		b.hasFirstPart = false
		if slice := b.firstSlice; slice != nil {
			b.firstPart.Discard()
			return b.finalizeSingleSlice(slice, sources)
		}
		if err := b.treeBuilder.PushChild(b.firstPart); err != nil {
			return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, err
		}
	}
	return b.finalize()
}
