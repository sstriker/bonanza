package filesystem

import (
	"io"
	"sort"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/encoding/utf8stat"
	"bonanza.build/pkg/encoding/varint"
	model_core "bonanza.build/pkg/model/core"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/dag"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// FileContentsEntry contains the properties of a part of a concatenated
// file. This type is equivalent to the FileContents message, except
// that counters like size and sparseness are cumulative with respect to
// the list in which the entries are stored. This allows for efficient
// lookups. The UTF-8 stat is not cumulative, as it always describes the
// current entry.
type FileContentsEntry[TReference object.BasicReference] struct {
	// Cumulative size of the file, up to and including the current entry.
	endBytes uint64

	// When smaller than zero, the current entry is empty or
	// corresponds to a hole in the file.
	//
	// When zero, the current entry refers to a list that contains
	// one or more holes (directly or indirectly).
	//
	// When greater than zero, the next hole may be found by
	// traversing the entry stored contiguousCount places after the
	// current entry. If no holes exist in the list, contiguousCount
	// will refer to the end of the list.
	contiguousCount int

	// When contiguousCount is zero or greater, a reference to a
	// chunk or a nested FileContents list.
	reference model_core.Decodable[TReference]

	// Summary of whether the data of the current entry is valid
	// UTF-8 and how many line breaks it contains.
	utf8Stat utf8stat.Stat

	// Whether the current entry refers to a list that contains one
	// or more slices (directly or indirectly). Such files cannot be
	// used as the source of a slice.
	containsSlices bool

	// If set, the current entry is a slice of another file,
	// optionally followed by literal data. Such entries may only be
	// stored in file contents lists. contiguousCount is greater
	// than zero, as these entries consist of data, but no reference
	// is set.
	slice *slicePart[TReference]
}

// slicePart contains the properties of an entry in a file contents
// list whose data consists of ranges of bytes of another file, each
// optionally followed by literal data.
type slicePart[TReference object.BasicReference] struct {
	source FileContentsEntry[TReference]
	ranges []sliceRange
}

// sliceRange is a single range of bytes of the source file of a slice,
// followed by literal data.
type sliceRange struct {
	sourceOffsetBytes uint64
	sourceSizeBytes   uint64
	suffix            []byte

	// The offset within the part at which the suffix ends.
	endBytes uint64
}

// findRange returns the index of the range containing the provided
// offset within the part, and the offset within the part at which the
// range starts.
func (sp *slicePart[TReference]) findRange(offsetBytes uint64) (int, uint64) {
	index := sort.Search(len(sp.ranges), func(i int) bool {
		return sp.ranges[i].endBytes > offsetBytes
	})
	if index == 0 {
		return 0, 0
	}
	return index, sp.ranges[index-1].endBytes
}

// newFileContentsListEntry constructs a FileContentsEntry based on a
// FileContents message that is stored in a file contents list. Unlike
// NewFileContentsEntry(), it permits the use of slices.
func newFileContentsListEntry[TReference object.BasicReference](fileContents model_core.Message[model_filesystem_pb.FileContentsView, TReference]) (FileContentsEntry[TReference], error) {
	if fileContents.Message.WhichLevel() != model_core_btree_pb.Node_Leaf_case || fileContents.Message.GetLeaf().WhichKind() != model_filesystem_pb.FilePart_Slice_case {
		return NewFileContentsEntry(fileContents)
	}
	part := fileContents.Message.GetLeaf()
	sizeBytes := part.GetStats().GetTotalSizeBytes()
	slice := part.GetSlice()
	source, err := NewFileContentsEntry(model_core.Nested(fileContents, slice.GetSource()))
	if err != nil {
		return FileContentsEntry[TReference]{}, util.StatusWrap(err, "Invalid slice source")
	}
	if source.GetReference() == nil {
		return FileContentsEntry[TReference]{}, status.Error(codes.InvalidArgument, "Slice source must be a chunk or a parent node")
	}
	if source.containsSlices {
		return FileContentsEntry[TReference]{}, status.Error(codes.InvalidArgument, "Slice source contains slices")
	}

	rangesList := slice.GetRanges()
	if rangesList.Len() == 0 {
		return FileContentsEntry[TReference]{}, status.Error(codes.InvalidArgument, "Slice does not contain any ranges")
	}
	ranges := make([]sliceRange, 0, rangesList.Len())
	endBytes := uint64(0)
	for i, r := range rangesList.All() {
		offsetBytes, sourceSizeBytes, suffix := r.GetOffsetBytes(), r.GetSizeBytes(), r.GetSuffix()
		if sourceSizeBytes == 0 {
			return FileContentsEntry[TReference]{}, status.Errorf(codes.InvalidArgument, "Range at index %d of slice does not contain any data of the source file", i)
		}
		if offsetBytes > source.endBytes || sourceSizeBytes > source.endBytes-offsetBytes {
			return FileContentsEntry[TReference]{}, status.Errorf(codes.InvalidArgument, "Range at index %d of slice at offset %d with size %d exceeds the size of the source file, which is %d bytes", i, offsetBytes, sourceSizeBytes, source.endBytes)
		}
		rangeSizeBytes := sourceSizeBytes + uint64(len(suffix))
		if rangeSizeBytes > sizeBytes-endBytes {
			return FileContentsEntry[TReference]{}, status.Errorf(codes.InvalidArgument, "Ranges of slice exceed its total size of %d bytes", sizeBytes)
		}
		endBytes += rangeSizeBytes
		ranges = append(ranges, sliceRange{
			sourceOffsetBytes: offsetBytes,
			sourceSizeBytes:   sourceSizeBytes,
			suffix:            suffix,
			endBytes:          endBytes,
		})
	}
	if endBytes != sizeBytes {
		return FileContentsEntry[TReference]{}, status.Errorf(codes.InvalidArgument, "Slice has a total size of %d bytes, while its ranges have a total size of %d bytes", sizeBytes, endBytes)
	}
	return FileContentsEntry[TReference]{
		endBytes:        sizeBytes,
		contiguousCount: 1,
		slice: &slicePart[TReference]{
			source: source,
			ranges: ranges,
		},
	}, nil
}

// NewFileContentsEntry constructs a FileContentsEntry based on
// the contents of a single FileContents message, referring to the file
// as a whole.
func NewFileContentsEntry[TReference object.BasicReference](fileContents model_core.Message[model_filesystem_pb.FileContentsView, TReference]) (FileContentsEntry[TReference], error) {
	if !fileContents.Message.IsSet() {
		// File is empty, meaning that it is not backed by any
		// object. Leave the reference unset.
		return FileContentsEntry[TReference]{
			endBytes:        0,
			contiguousCount: -1,
		}, nil
	}

	stats := GetFileContentsStats(fileContents.Message)
	totalSizeBytes := stats.GetTotalSizeBytes()
	if totalSizeBytes < 1 {
		return FileContentsEntry[TReference]{}, status.Error(codes.InvalidArgument, "File contents does not have any data")
	}
	var reference model_core.Decodable[TReference]
	var contiguousCount int
	containsSlices := false
	switch fileContents.Message.WhichLevel() {
	case model_core_btree_pb.Node_Parent_case:
		parent := fileContents.Message.GetParent()
		var err error
		reference, err = model_core.FlattenDecodableReference(model_core.Nested(fileContents, parent.GetReference()))
		if err != nil {
			return FileContentsEntry[TReference]{}, err
		}
		if reference.Value.GetHeight() == 0 {
			return FileContentsEntry[TReference]{}, status.Error(codes.InvalidArgument, "File contents list reference cannot have height 0")
		}
		summary := parent.GetSummary()
		if summary.GetSparse() {
			contiguousCount = 0
		} else {
			contiguousCount = 1
		}
		containsSlices = summary.GetContainsSlices()
	case model_core_btree_pb.Node_Leaf_case:
		switch part := fileContents.Message.GetLeaf(); part.WhichKind() {
		case model_filesystem_pb.FilePart_ChunkReference_case:
			var err error
			reference, err = model_core.FlattenDecodableReference(model_core.Nested(fileContents, part.GetChunkReference()))
			if err != nil {
				return FileContentsEntry[TReference]{}, err
			}
			if reference.Value.GetHeight() != 0 {
				return FileContentsEntry[TReference]{}, status.Error(codes.InvalidArgument, "Chunk reference must have height 0")
			}
			contiguousCount = 1
		case model_filesystem_pb.FilePart_Hole_case:
			contiguousCount = -1
		case model_filesystem_pb.FilePart_Slice_case:
			return FileContentsEntry[TReference]{}, status.Error(codes.InvalidArgument, "Slices may only be stored in file contents lists")
		default:
			return FileContentsEntry[TReference]{}, status.Error(codes.InvalidArgument, "Unknown file contents part kind")
		}
	default:
		return FileContentsEntry[TReference]{}, status.Error(codes.InvalidArgument, "Unknown file contents level")
	}
	return FileContentsEntry[TReference]{
		endBytes:        totalSizeBytes,
		contiguousCount: contiguousCount,
		reference:       reference,
		utf8Stat:        utf8stat.Stat(stats.GetUtf8Stat()),
		containsSlices:  containsSlices,
	}, nil
}

// Flags that are stored by FileContentsEntry.AppendBinary() for
// entries that refer to a file contents list.
const (
	fileContentsListFlagSparse         = 1 << 0
	fileContentsListFlagContainsSlices = 1 << 1
)

// NewFileContentsEntryFromBinary constructs a FileContentsEntry from a
// binary representation that was previously obtained by calling
// FileContentsEntry.AppendBinary().
func NewFileContentsEntryFromBinary(r io.ByteReader, getDecodingParametersSizeBytes func(isFileContentsList bool) int) (FileContentsEntry[object.LocalReference], error) {
	endBytes, err := varint.ReadForward[uint64](r)
	if err != nil {
		return FileContentsEntry[object.LocalReference]{}, err
	}
	contiguousCount := -1
	var reference model_core.Decodable[object.LocalReference]
	var utf8Stat utf8stat.Stat
	containsSlices := false
	if endBytes > 0 {
		isNotHole, err := r.ReadByte()
		if err != nil {
			return FileContentsEntry[object.LocalReference]{}, err
		}
		if isNotHole != 0 {
			// File contents list or chunk.
			contiguousCount = 1
			referenceFormatValue, err := varint.ReadForward[object_pb.ReferenceFormat_Value](r)
			if err != nil {
				return FileContentsEntry[object.LocalReference]{}, err
			}
			referenceFormat, err := object.NewReferenceFormat(referenceFormatValue)
			if err != nil {
				return FileContentsEntry[object.LocalReference]{}, err
			}
			referenceSizeBytes := referenceFormat.GetReferenceSizeBytes()
			rawReference := make([]byte, 0, referenceSizeBytes)
			for i := 0; i < referenceSizeBytes; i++ {
				b, err := r.ReadByte()
				if err != nil {
					return FileContentsEntry[object.LocalReference]{}, err
				}
				rawReference = append(rawReference, b)
			}
			localReference, err := referenceFormat.NewLocalReference(rawReference)
			if err != nil {
				return FileContentsEntry[object.LocalReference]{}, err
			}
			isFileContentsList := localReference.GetHeight() > 0
			decodingParametersSizeBytes := getDecodingParametersSizeBytes(isFileContentsList)
			decodingParameters := make([]byte, 0, decodingParametersSizeBytes)
			for i := 0; i < int(decodingParametersSizeBytes); i++ {
				b, err := r.ReadByte()
				if err != nil {
					return FileContentsEntry[object.LocalReference]{}, err
				}
				decodingParameters = append(decodingParameters, b)
			}
			reference, err = model_core.NewDecodable(localReference, decodingParameters)
			if err != nil {
				return FileContentsEntry[object.LocalReference]{}, err
			}
			if isFileContentsList {
				flags, err := r.ReadByte()
				if err != nil {
					return FileContentsEntry[object.LocalReference]{}, err
				}
				if flags&^(fileContentsListFlagSparse|fileContentsListFlagContainsSlices) != 0 {
					return FileContentsEntry[object.LocalReference]{}, status.Errorf(codes.InvalidArgument, "Unknown file contents list flags 0x%02x", flags)
				}
				if flags&fileContentsListFlagSparse != 0 {
					contiguousCount = 0
				}
				containsSlices = flags&fileContentsListFlagContainsSlices != 0
			}
			utf8Stat, err = varint.ReadForward[utf8stat.Stat](r)
			if err != nil {
				return FileContentsEntry[object.LocalReference]{}, err
			}
		}
	}
	return FileContentsEntry[object.LocalReference]{
		endBytes:        endBytes,
		contiguousCount: contiguousCount,
		reference:       reference,
		utf8Stat:        utf8Stat,
		containsSlices:  containsSlices,
	}, nil
}

// GetEndBytes returns the byte offset at which the current entry ends,
// with respect to the file contents list in which the entry is placed.
func (fce *FileContentsEntry[TReference]) GetEndBytes() uint64 {
	return fce.endBytes
}

// GetUTF8Stat returns a summary of whether the data of the current
// entry is valid UTF-8 and how many line breaks it contains. Unlike
// GetEndBytes(), the value is not cumulative with respect to the file
// contents list in which the entry is placed.
func (fce *FileContentsEntry[TReference]) GetUTF8Stat() utf8stat.Stat {
	return fce.utf8Stat
}

// GetReference returns the reference of the chunk or file contents list
// stored in this entry. If the current entry is a hole or a slice, this
// function returns nil.
func (fce *FileContentsEntry[TReference]) GetReference() *model_core.Decodable[TReference] {
	if fce.contiguousCount < 0 || fce.slice != nil {
		return nil
	}
	return &fce.reference
}

// IsHole returns true if the current entry corresponds to a hole in the
// file.
func (fce *FileContentsEntry[TReference]) IsHole() bool {
	return fce.contiguousCount < 0
}

// AppendBinary converts a FileContentsEntry to a compact binary
// representation. This can, for example, be embedded in the file handle
// of a file exposed via an NFSv4 mount.
func (fce *FileContentsEntry[TReference]) AppendBinary(b []byte) []byte {
	b = varint.AppendForward(b, fce.endBytes)
	if fce.endBytes > 0 {
		if fce.contiguousCount < 0 {
			// Hole.
			b = append(b, 0x00)
		} else {
			// File contents list or chunk.
			b = append(b, 0x01)
			b = varint.AppendForward(b, fce.reference.Value.GetReferenceFormat().ToProto())
			b = append(b, fce.reference.Value.GetRawReference()...)
			b = append(b, fce.reference.GetDecodingParameters()...)
			if fce.reference.Value.GetHeight() > 0 {
				// File contents list. Store whether the
				// list is sparse and contains slices.
				var flags byte
				if fce.contiguousCount == 0 {
					flags |= fileContentsListFlagSparse
				}
				if fce.containsSlices {
					flags |= fileContentsListFlagContainsSlices
				}
				b = append(b, flags)
			}
			b = varint.AppendForward(b, fce.utf8Stat)
		}
	}
	return b
}

// FileContentsEntryToBuilder reconstructs file contents for inclusion
// in an output tree. If the file is empty, the file contents are left
// unset.
func FileContentsEntryToBuilder[TReference object.BasicReference](
	entry *FileContentsEntry[TReference],
) model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], dag.ObjectContentsWalker] {
	if entry.endBytes == 0 {
		return model_core.NewSimplePatchedMessage[dag.ObjectContentsWalker](protorecord.Built[model_filesystem_pb.FileContentsView]{})
	}

	if entry.contiguousCount < 0 {
		return model_core.NewSimplePatchedMessage[dag.ObjectContentsWalker](
			(&model_filesystem_pb.FileContentsBuilder{}).
				SetLeaf((&model_filesystem_pb.FilePartBuilder{}).
					SetHole((&wellknown.EmptyBuilder{}).Build()).
					SetStats(newFileContentsStats(entry.endBytes, 0)).
					Build()).
				Build(),
		)
	}

	return model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[dag.ObjectContentsWalker]) protorecord.Built[model_filesystem_pb.FileContentsView] {
		return newFileContentsFromEntry(entry, patcher, dag.ExistingObjectContentsWalker)
	})
}

// newFileContentsFromEntry reconstructs the file contents of an entry
// that refers to a chunk or a file contents list. The reference is
// added to the provided patcher, using the provided metadata.
func newFileContentsFromEntry[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	entry *FileContentsEntry[TReference],
	patcher *model_core.ReferencePatcher[TMetadata],
	metadata TMetadata,
) protorecord.Built[model_filesystem_pb.FileContentsView] {
	reference := (&model_core_pb.DecodableReferenceBuilder{}).
		SetReference(patcher.AddReference(model_core.MetadataEntry[TMetadata]{
			LocalReference: entry.reference.Value.GetLocalReference(),
			Metadata:       metadata,
		})).
		SetDecodingParameters(entry.reference.GetDecodingParameters()).
		Build()
	stats := newFileContentsStats(entry.endBytes, entry.utf8Stat)
	if entry.reference.Value.GetHeight() > 0 {
		return (&model_filesystem_pb.FileContentsBuilder{}).
			SetParent((&model_filesystem_pb.FileContents_ParentBuilder{}).
				SetReference(reference).
				SetSummary((&model_filesystem_pb.FileSummaryBuilder{}).
					SetStats(stats).
					SetSparse(entry.contiguousCount == 0).
					SetContainsSlices(entry.containsSlices).
					Build()).
				Build()).
			Build()
	}
	return (&model_filesystem_pb.FileContentsBuilder{}).
		SetLeaf((&model_filesystem_pb.FilePartBuilder{}).
			SetChunkReference(reference).
			SetStats(stats).
			Build()).
		Build()
}
