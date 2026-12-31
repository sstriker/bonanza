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
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// maximumSuffixSizeBytes is the maximum size of literal data that
	// is stored as the suffix of a range of a slice. Larger runs of
	// data, and data that is not preceded by a slice, are stored as
	// chunks. A lower limit is used if file contents lists are
	// small.
	maximumSuffixSizeBytes = 1 << 10

	// maximumComposedChunkSizeBytes is the maximum size of chunks
	// that are created to store literal data of composed files.
	maximumComposedChunkSizeBytes = 1 << 16

	// maximumSliceRangesCount is the maximum number of ranges of a
	// source file that are stored in a single slice. Storing
	// multiple ranges in a slice reduces the size of composed
	// files, as the source file only needs to be referenced once.
	// It also reduces the time needed to create them. The number of
	// ranges is limited, as slices cannot be split across objects,
	// and need to be decoded in their entirety when read.
	maximumSliceRangesCount = 256

	// sliceEncodedBaseSizeBytes and sliceEncodedRangeSizeBytes are
	// upper bounds of the encoded size of a slice without any
	// ranges, and of a range without its suffix. These are used to
	// limit the encoded size of slices to half of the minimum size
	// of file contents lists. This guarantees that every file
	// contents list contains at least two parts.
	sliceEncodedBaseSizeBytes  = 192
	sliceEncodedRangeSizeBytes = 32

	// maximumMultiRangeSliceSizeBytes is the size of a slice at
	// which no further ranges are added to it. This ensures that
	// reading a small part of a composed file does not require
	// reading large amounts of data of source files.
	maximumMultiRangeSliceSizeBytes = 1 << 16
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
	pendingComposedPartData
	pendingComposedPartSlice
)

// composedSliceRange describes a range of bytes of a source file,
// followed by a suffix of literal data.
type composedSliceRange struct {
	offsetBytes uint64
	sizeBytes   uint64
	suffix      []byte
}

// composedSlice describes one or more ranges of bytes of a source
// file, each followed by a suffix of literal data.
type composedSlice struct {
	input     uint64
	ranges    []composedSliceRange
	sizeBytes uint64

	// Upper bound of the encoded size of the slice.
	encodedSizeBytes int
}

type composedFileMerkleTreeBuilder[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	context    context.Context
	parameters *FileCreationParameters
	capturer   ComposedFileMerkleTreeCapturer[TReference, TMetadata]
	sources    []FileContentsEntry[TReference]

	// The maximum encoded size of slices, and the maximum size of
	// the suffix of a range, which are derived from the minimum
	// size of file contents lists.
	maximumSliceEncodedSizeBytes int
	maximumSuffixSizeBytes       int

	// If set, the index in sources of the segment list itself.
	// Literal data that is too large to be stored as a suffix is
	// then stored as a slice of the segment list.
	segmentsInput    uint64
	hasSegmentsInput bool

	treeBuilder btree.Builder[model_filesystem_pb.FilePartView, model_filesystem_pb.FileSummaryView, fileContentsSummary, TMetadata]

	// The first part of the file is not pushed into the B-tree
	// immediately, as slices may not be stored at the root of a
	// file's B-tree. If the first part is a slice, firstSlice
	// describes it.
	firstPart    model_core.PatchedMessage[fileContentsNode, TMetadata]
	firstSlice   *composedSlice
	hasFirstPart bool
	partsCount   int

	// The size of the hole that precedes the part that is currently
	// being accumulated. Holes are only pushed into the B-tree when
	// followed by another part, as adjoining holes need to be
	// merged.
	holeSizeBytes uint64

	// The part that is currently being accumulated. Adjacent runs of
	// data are coalesced. Slices of the same source are stored as
	// ranges of a single slice.
	pendingKind  pendingComposedPartKind
	pendingData  []byte
	pendingSlice composedSlice
}

// pushPart pushes a part into the B-tree, preceded by the hole that
// was accumulated before it, if any.
func (b *composedFileMerkleTreeBuilder[TReference, TMetadata]) pushPart(part model_core.PatchedMessage[fileContentsNode, TMetadata], slice *composedSlice) error {
	if err := b.flushHole(); err != nil {
		part.Discard()
		return err
	}
	return b.pushPartAfterHole(part, slice)
}

// flushHole pushes the hole that was accumulated into the B-tree.
func (b *composedFileMerkleTreeBuilder[TReference, TMetadata]) flushHole() error {
	if b.holeSizeBytes == 0 {
		return nil
	}
	holeSizeBytes := b.holeSizeBytes
	b.holeSizeBytes = 0
	return b.pushPartAfterHole(
		model_core.NewSimplePatchedMessage[TMetadata](newFileContentsPart(
			(&model_filesystem_pb.FilePartBuilder{}).SetHole((&wellknown.EmptyBuilder{}).Build()),
			holeSizeBytes,
			0,
		)),
		nil,
	)
}

func (b *composedFileMerkleTreeBuilder[TReference, TMetadata]) pushPartAfterHole(part model_core.PatchedMessage[fileContentsNode, TMetadata], slice *composedSlice) error {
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
// stored as a hole. Callers that may push holes next to it need to
// merge these themselves.
func (b *composedFileMerkleTreeBuilder[TReference, TMetadata]) newChunkPart(data []byte) (model_core.PatchedMessage[fileContentsNode, TMetadata], error) {
	if isAllNullBytes(data) {
		return model_core.NewSimplePatchedMessage[TMetadata](newFileContentsPart(
			(&model_filesystem_pb.FilePartBuilder{}).SetHole((&wellknown.EmptyBuilder{}).Build()),
			uint64(len(data)),
			0,
		)), nil
	}
	capturedChunk, err := model_core.DeterministicMessageObjectCreator[TMetadata, wellknown.BytesValueView](b.parameters.chunkCreator).WriteObject(
		b.context,
		model_core.CreatedObjectCapturerFunc[TMetadata](b.capturer.CaptureChunk),
		model_core.NewSimplePatchedMessage[TMetadata]((&wellknown.BytesValueBuilder{}).SetValue(data).Build()),
	)
	if err != nil {
		return model_core.PatchedMessage[fileContentsNode, TMetadata]{}, err
	}
	return model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) fileContentsNode {
		return newFileContentsPart(
			(&model_filesystem_pb.FilePartBuilder{}).
				SetChunkReference(patcher.AddDecodableReference(capturedChunk).Build()),
			uint64(len(data)),
			utf8stat.Compute(data),
		)
	}), nil
}

// newSlicePart creates a part that refers to ranges of bytes of a
// source file, each followed by a suffix. The contents of the source
// file are constructed from its FileContentsEntry, as opposed to
// copying the original message, as composed files may contain many
// slices.
func (b *composedFileMerkleTreeBuilder[TReference, TMetadata]) newSlicePart(slice composedSlice) model_core.PatchedMessage[fileContentsNode, TMetadata] {
	source := &b.sources[slice.input]
	ranges := make([]protorecord.Built[model_filesystem_pb.FilePart_Slice_RangeView], 0, len(slice.ranges))
	sizeBytes := uint64(0)
	for _, r := range slice.ranges {
		ranges = append(ranges, (&model_filesystem_pb.FilePart_Slice_RangeBuilder{}).
			SetOffsetBytes(r.offsetBytes).
			SetSizeBytes(r.sizeBytes).
			SetSuffix(r.suffix).
			Build())
		sizeBytes += r.sizeBytes + uint64(len(r.suffix))
	}
	return model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) fileContentsNode {
		return newFileContentsPart(
			(&model_filesystem_pb.FilePartBuilder{}).
				SetSlice((&model_filesystem_pb.FilePart_SliceBuilder{}).
					SetSource(newFileContentsFromEntry(source, patcher, b.capturer.CaptureExistingObject(source.reference.Value))).
					SetRanges(protorecord.BuildRepeatedMessage(ranges...)).
					Build()),
			sizeBytes,
			0,
		)
	})
}

// flushPending emits the part that is currently being accumulated.
func (b *composedFileMerkleTreeBuilder[TReference, TMetadata]) flushPending() error {
	kind := b.pendingKind
	b.pendingKind = pendingComposedPartNone
	switch kind {
	case pendingComposedPartData:
		data := b.pendingData
		b.pendingData = nil
		for len(data) > 0 {
			piece := data[:min(len(data), maximumComposedChunkSizeBytes)]
			data = data[len(piece):]
			if isAllNullBytes(piece) {
				b.holeSizeBytes += uint64(len(piece))
				continue
			}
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
	if err := b.flushPending(); err != nil {
		return err
	}
	b.holeSizeBytes += sizeBytes
	return nil
}

func (b *composedFileMerkleTreeBuilder[TReference, TMetadata]) addData(data []byte) error {
	switch b.pendingKind {
	case pendingComposedPartSlice:
		if last := &b.pendingSlice.ranges[len(b.pendingSlice.ranges)-1]; len(last.suffix)+len(data) <= b.maximumSuffixSizeBytes && b.pendingSlice.encodedSizeBytes+len(data) <= b.maximumSliceEncodedSizeBytes {
			// Small amounts of data following a slice are
			// stored as the suffix of the slice.
			last.suffix = append(last.suffix, data...)
			b.pendingSlice.sizeBytes += uint64(len(data))
			b.pendingSlice.encodedSizeBytes += len(data)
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
	if pending := &b.pendingSlice; b.pendingKind == pendingComposedPartSlice && pending.input == input {
		if last := &pending.ranges[len(pending.ranges)-1]; len(last.suffix) == 0 && last.offsetBytes+last.sizeBytes == offsetBytes {
			// Extend the previous range, as it is contiguous
			// with the current one.
			last.sizeBytes += sizeBytes
			pending.sizeBytes += sizeBytes
			return nil
		}
		if len(pending.ranges) < maximumSliceRangesCount &&
			pending.sizeBytes < maximumMultiRangeSliceSizeBytes && sizeBytes < maximumMultiRangeSliceSizeBytes &&
			pending.encodedSizeBytes+sliceEncodedRangeSizeBytes <= b.maximumSliceEncodedSizeBytes {
			// Store the range in the same slice as the
			// previous one, so that the source only needs
			// to be referenced once.
			pending.ranges = append(pending.ranges, composedSliceRange{
				offsetBytes: offsetBytes,
				sizeBytes:   sizeBytes,
			})
			pending.sizeBytes += sizeBytes
			pending.encodedSizeBytes += sliceEncodedRangeSizeBytes
			return nil
		}
	}
	if err := b.flushPending(); err != nil {
		return err
	}
	b.pendingKind = pendingComposedPartSlice
	b.pendingSlice = composedSlice{
		input: input,
		ranges: []composedSliceRange{{
			offsetBytes: offsetBytes,
			sizeBytes:   sizeBytes,
		}},
		sizeBytes:        sizeBytes,
		encodedSizeBytes: sliceEncodedBaseSizeBytes + sliceEncodedRangeSizeBytes,
	}
	return nil
}

// finalizeSingleSlice returns the contents of a file that consists of
// a single slice. As slices may not be stored at the root of a file's
// B-tree, the slice is either replaced by the contents of the source
// file, or split up into two parts.
func (b *composedFileMerkleTreeBuilder[TReference, TMetadata]) finalizeSingleSlice(slice *composedSlice, sources []model_core.Message[model_filesystem_pb.FileContentsView, TReference]) (model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata], error) {
	if len(slice.ranges) > 1 {
		// Slice consists of multiple ranges. Store them in
		// two separate slices.
		half := len(slice.ranges) / 2
		for _, ranges := range [][]composedSliceRange{slice.ranges[:half], slice.ranges[half:]} {
			if err := b.treeBuilder.PushChild(b.newSlicePart(composedSlice{
				input:  slice.input,
				ranges: ranges,
			})); err != nil {
				return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, err
			}
		}
		return b.finalize()
	}

	r := slice.ranges[0]
	if len(r.suffix) == 0 && r.offsetBytes == 0 && r.sizeBytes == b.sources[slice.input].endBytes {
		// Slice covers the entire source file. Use the
		// contents of the source file.
		return model_core.Patch(b.capturer, sources[slice.input]), nil
	}

	if len(r.suffix) > 0 {
		if err := b.treeBuilder.PushChild(b.newSlicePart(composedSlice{
			input: slice.input,
			ranges: []composedSliceRange{{
				offsetBytes: r.offsetBytes,
				sizeBytes:   r.sizeBytes,
			}},
		})); err != nil {
			return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, err
		}
		chunk, err := b.newChunkPart(r.suffix)
		if err != nil {
			return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, err
		}
		if err := b.treeBuilder.PushChild(chunk); err != nil {
			return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, err
		}
	} else {
		if r.sizeBytes < 2 {
			return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, status.Error(codes.Unimplemented, "Composed files consisting of a single byte of a larger source file are not supported")
		}
		halfSizeBytes := r.sizeBytes / 2
		for _, half := range []composedSliceRange{
			{offsetBytes: r.offsetBytes, sizeBytes: halfSizeBytes},
			{offsetBytes: r.offsetBytes + halfSizeBytes, sizeBytes: r.sizeBytes - halfSizeBytes},
		} {
			if err := b.treeBuilder.PushChild(b.newSlicePart(composedSlice{
				input:  slice.input,
				ranges: []composedSliceRange{half},
			})); err != nil {
				return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, err
			}
		}
	}
	return b.finalize()
}

// newSliceSourceEntry returns the entry of the contents of a file that
// slices are going to refer to, provided that it does not contain any
// slices itself.
func newSliceSourceEntry[TReference object.BasicReference](contents model_core.Message[model_filesystem_pb.FileContentsView, TReference]) (FileContentsEntry[TReference], error) {
	entry, err := NewFileContentsEntry(contents)
	if err != nil {
		return FileContentsEntry[TReference]{}, err
	}
	if entry.containsSlices {
		return FileContentsEntry[TReference]{}, status.Error(codes.InvalidArgument, "File contains slices")
	}
	return entry, nil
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
// If the contents of the file containing the segment list are
// provided, literal data that is too large to be stored as a suffix of
// a slice is stored as a slice of the segment list, as opposed to
// copying it into chunks. As the segment list is already present in
// storage, creating the Merkle tree then only requires writing file
// contents lists. If the contents are not set, or if the segment list
// contains slices itself, such data is stored in chunks.
//
// Sources may not themselves contain slices. Their sizes are compared
// against the ones in the segment list, so that sources provided in the
// wrong order are rejected.
func CreateComposedFileMerkleTree[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	parameters *FileCreationParameters,
	segmentsData io.Reader,
	segmentsSizeBytes uint64,
	segmentsContents model_core.Message[model_filesystem_pb.FileContentsView, TReference],
	sources []model_core.Message[model_filesystem_pb.FileContentsView, TReference],
	capturer ComposedFileMerkleTreeCapturer[TReference, TMetadata],
) (model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata], error) {
	sourceEntries := make([]FileContentsEntry[TReference], 0, len(sources))
	sourceSizesBytes := make([]uint64, 0, len(sources))
	for i, source := range sources {
		entry, err := newSliceSourceEntry(source)
		if err != nil {
			return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, util.StatusWrapf(err, "Invalid contents of source %d", i)
		}
		sourceEntries = append(sourceEntries, entry)
		sourceSizesBytes = append(sourceSizesBytes, entry.GetEndBytes())
	}
	segments, err := NewSegmentListReader(segmentsData, segmentsSizeBytes, sourceSizesBytes)
	if err != nil {
		return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, err
	}

	b := composedFileMerkleTreeBuilder[TReference, TMetadata]{
		context:     ctx,
		parameters:  parameters,
		capturer:    capturer,
		sources:     sourceEntries,
		treeBuilder: newFileContentsBuilder(ctx, parameters, capturer),
	}
	if segmentsContents.Message.IsSet() {
		entry, err := NewFileContentsEntry(segmentsContents)
		if err != nil {
			return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, util.StatusWrap(err, "Invalid contents of segment list")
		}
		// The segment list reader checks that inline data lies
		// within the segment list, so that slices of it lie
		// within its contents.
		if entry.GetEndBytes() != segmentsSizeBytes {
			return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]{}, status.Errorf(codes.InvalidArgument, "Contents of segment list have a size of %d bytes, while the segment list has a size of %d bytes", entry.GetEndBytes(), segmentsSizeBytes)
		}
		// Slices may not refer to files containing slices. If
		// the segment list is a composed file itself, store
		// literal data in chunks.
		if entry.GetReference() != nil && !entry.containsSlices {
			b.segmentsInput = uint64(len(sourceEntries))
			b.hasSegmentsInput = true
			b.sources = append(sourceEntries, entry)
			sources = append(sources[:len(sources):len(sources)], segmentsContents)
		}
	}
	b.maximumSliceEncodedSizeBytes = parameters.fileContentsListParameters.GetMinimumSizeBytes() / 2
	b.maximumSuffixSizeBytes = min(maximumSuffixSizeBytes, b.maximumSliceEncodedSizeBytes-sliceEncodedBaseSizeBytes-sliceEncodedRangeSizeBytes)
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
			if sourceEntries[segment.Input].IsHole() {
				// Slices of files consisting of null
				// bytes are holes.
				err = b.addHole(segment.SizeBytes)
			} else {
				err = b.addSlice(segment.Input, segment.OffsetBytes, segment.SizeBytes)
			}
		case SegmentKindInline:
			if b.hasSegmentsInput && segment.SizeBytes > uint64(b.maximumSuffixSizeBytes) {
				err = b.addSlice(b.segmentsInput, segment.DataOffsetBytes, segment.SizeBytes)
			} else {
				var data []byte
				if data, err = segments.ReadData(); err == nil {
					err = b.addData(data)
				}
			}
		case SegmentKindFill:
			if segment.FillByte == 0 {
				err = b.addHole(segment.SizeBytes)
			} else {
				// Expand runs of non-null bytes in
				// pieces, so that their size does not
				// affect memory usage. Runs may be
				// arbitrarily large, so check for
				// cancellation for every piece.
				piece := bytes.Repeat([]byte{segment.FillByte}, int(min(segment.SizeBytes, maximumComposedChunkSizeBytes)))
				for remainingBytes := segment.SizeBytes; remainingBytes > 0 && err == nil; {
					if err = util.StatusFromContext(ctx); err == nil {
						n := min(remainingBytes, uint64(len(piece)))
						err = b.addData(piece[:n])
						remainingBytes -= n
					}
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
	if err := b.flushHole(); err != nil {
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
