package filesystem

import (
	"encoding/binary"
	"io"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// SegmentKind indicates how the data of a segment in a segment list is
// obtained.
type SegmentKind int

const (
	// SegmentKindSlice indicates that the data of the segment is a
	// range of bytes of one of the input files.
	SegmentKindSlice SegmentKind = iota
	// SegmentKindInline indicates that the data of the segment is
	// stored in the segment list itself.
	SegmentKindInline
	// SegmentKindFill indicates that the segment consists of a
	// single byte value that is repeated.
	SegmentKindFill
)

// Segment of a composed file, as returned by SegmentListReader.
type Segment struct {
	Kind      SegmentKind
	SizeBytes uint64

	// For SegmentKindSlice, the index of the input file and the
	// offset within the input file at which the slice starts.
	Input       uint64
	OffsetBytes uint64

	// For SegmentKindInline, the literal data of the segment, and
	// the offset within the segment list at which it is stored.
	Data            []byte
	DataOffsetBytes uint64

	// For SegmentKindFill, the byte value that is repeated.
	FillByte byte
}

// SegmentListReader reads segment lists, which describe how a file
// can be composed out of ranges of bytes of other files, data that is
// stored inline, and runs of repeated bytes. These lists are generated
// by tools like relink, so that linked executables don't need to be
// written out and stored, if their contents are already present in
// the object files from which they are linked.
//
// The format is as follows, with all integers encoded as unsigned
// LEB128 varints unless noted otherwise:
//
//	magic "RLSG", version (uint16, little endian) = 1 or 2
//	total size in bytes
//	number of inputs
//	number of segments
//	segments, each starting with a kind byte:
//	  0 = slice:  input index, offset, size
//	  1 = inline: size, followed by the data
//	  2 = fill:   byte value (one byte), size
//	  3 = patched slice (version 2 only): input index, offset, size,
//	      number of patches, followed by for each patch: the number
//	      of bytes of the input preceding it, its size, and its data
//
// A patched slice is a range of bytes of an input file, of which some
// parts are replaced by data that is stored in the segment list. This
// is a compact way of describing code to which relocations have been
// applied. At least one byte of the input MUST follow the last patch.
// SegmentListReader returns patched slices as the slices and inline
// segments of which they consist.
//
// Sizes of segments MUST be greater than zero, and MUST sum up to the
// total size. No data may follow the last segment.
type SegmentListReader struct {
	r                 segmentListBuffer
	totalSizeBytes    uint64
	inputsCount       uint64
	version           uint16
	remainingSegments uint64
	remainingBytes    uint64

	// State of the patched slice that is being returned as
	// multiple segments. patchedSliceRemainingBytes is zero if
	// none is being returned.
	patchedSliceInput            uint64
	patchedSliceOffsetBytes      uint64
	patchedSliceRemainingBytes   uint64
	patchedSliceRemainingPatches uint64
	patchedSlicePatchSizeBytes   uint64
}

const segmentListMagic = "RLSG"

// segmentListBuffer reads from an io.Reader through a buffer, keeping
// track of the offset. Segment lists consist of millions of varints,
// so these need to be decoded straight from the buffer, as opposed to
// calling into the underlying reader for every byte.
type segmentListBuffer struct {
	base        io.Reader
	buffer      []byte
	data        []byte
	offsetBytes uint64
	err         error
}

const segmentListBufferSizeBytes = 1 << 16

// fill attempts to make at least one more byte available than is
// currently present.
func (r *segmentListBuffer) fill() error {
	if r.err != nil {
		return r.err
	}
	if r.buffer == nil {
		r.buffer = make([]byte, segmentListBufferSizeBytes)
	}
	n := copy(r.buffer, r.data)
	for {
		nRead, err := r.base.Read(r.buffer[n:])
		n += nRead
		if err != nil {
			r.err = err
		}
		if nRead > 0 || err != nil {
			break
		}
	}
	gotData := n > len(r.data)
	r.data = r.buffer[:n]
	if !gotData {
		return r.err
	}
	return nil
}

func (r *segmentListBuffer) ReadByte() (byte, error) {
	if len(r.data) == 0 {
		if err := r.fill(); err != nil {
			return 0, err
		}
	}
	b := r.data[0]
	r.data = r.data[1:]
	r.offsetBytes++
	return b, nil
}

func (r *segmentListBuffer) readUvarint() (uint64, error) {
	if len(r.data) < binary.MaxVarintLen64 {
		// Not enough data to decode any varint. Read more,
		// falling back to decoding byte for byte at the end.
		if err := r.fill(); err != nil || len(r.data) < binary.MaxVarintLen64 {
			return binary.ReadUvarint(r)
		}
	}
	v, n := binary.Uvarint(r.data)
	if n <= 0 {
		return 0, status.Error(codes.InvalidArgument, "Integer overflows 64 bits")
	}
	r.data = r.data[n:]
	r.offsetBytes += uint64(n)
	return v, nil
}

func (r *segmentListBuffer) readFull(p []byte) error {
	for len(p) > 0 {
		if len(r.data) == 0 {
			if err := r.fill(); err != nil {
				return err
			}
		}
		n := copy(p, r.data)
		p = p[n:]
		r.data = r.data[n:]
		r.offsetBytes += uint64(n)
	}
	return nil
}

// NewSegmentListReader creates a SegmentListReader that reads a segment
// list from the provided reader. The header of the segment list is
// read immediately.
func NewSegmentListReader(base io.Reader) (*SegmentListReader, error) {
	r := &segmentListBuffer{base: base}
	var header [6]byte
	if err := r.readFull(header[:]); err != nil {
		return nil, segmentListReadError(err, "header")
	}
	if string(header[:4]) != segmentListMagic {
		return nil, status.Error(codes.InvalidArgument, "Segment list does not start with magic \"RLSG\"")
	}
	version := binary.LittleEndian.Uint16(header[4:])
	if version != 1 && version != 2 {
		return nil, status.Errorf(codes.InvalidArgument, "Unsupported segment list version %d", version)
	}
	totalSizeBytes, err := r.readUvarint()
	if err != nil {
		return nil, segmentListReadError(err, "total size")
	}
	inputsCount, err := r.readUvarint()
	if err != nil {
		return nil, segmentListReadError(err, "number of inputs")
	}
	segmentsCount, err := r.readUvarint()
	if err != nil {
		return nil, segmentListReadError(err, "number of segments")
	}
	return &SegmentListReader{
		r:                 *r,
		version:           version,
		totalSizeBytes:    totalSizeBytes,
		inputsCount:       inputsCount,
		remainingSegments: segmentsCount,
		remainingBytes:    totalSizeBytes,
	}, nil
}

func segmentListReadError(err error, field string) error {
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	if _, ok := status.FromError(err); ok && status.Code(err) != codes.Unknown {
		return err
	}
	return status.Errorf(codes.InvalidArgument, "Failed to read %s of segment list: %s", field, err)
}

// GetTotalSizeBytes returns the size of the composed file.
func (r *SegmentListReader) GetTotalSizeBytes() uint64 {
	return r.totalSizeBytes
}

// GetInputsCount returns the number of input files the segment list
// refers to.
func (r *SegmentListReader) GetInputsCount() uint64 {
	return r.inputsCount
}

// Next returns the next segment in the segment list. Once all segments
// have been returned, io.EOF is returned, after validating that the
// sizes of all segments add up to the total size, and that no trailing
// data is present.
func (r *SegmentListReader) Next() (Segment, error) {
	if r.patchedSliceRemainingBytes > 0 {
		return r.nextOfPatchedSlice()
	}
	if r.remainingSegments == 0 {
		if r.remainingBytes != 0 {
			return Segment{}, status.Errorf(codes.InvalidArgument, "Segments have a total size of %d bytes, while %d bytes were expected", r.totalSizeBytes-r.remainingBytes, r.totalSizeBytes)
		}
		if _, err := r.r.ReadByte(); err != io.EOF {
			if err != nil {
				return Segment{}, segmentListReadError(err, "end")
			}
			return Segment{}, status.Error(codes.InvalidArgument, "Segment list contains trailing data")
		}
		return Segment{}, io.EOF
	}

	kind, err := r.r.ReadByte()
	if err != nil {
		return Segment{}, segmentListReadError(err, "segment kind")
	}
	var segment Segment
	switch kind {
	case 0:
		segment.Kind = SegmentKindSlice
		if segment.Input, err = r.r.readUvarint(); err != nil {
			return Segment{}, segmentListReadError(err, "slice input")
		}
		if segment.Input >= r.inputsCount {
			return Segment{}, status.Errorf(codes.InvalidArgument, "Slice refers to input %d, while the segment list only has %d inputs", segment.Input, r.inputsCount)
		}
		if segment.OffsetBytes, err = r.r.readUvarint(); err != nil {
			return Segment{}, segmentListReadError(err, "slice offset")
		}
		if segment.SizeBytes, err = r.r.readUvarint(); err != nil {
			return Segment{}, segmentListReadError(err, "slice size")
		}
	case 1:
		segment.Kind = SegmentKindInline
		if segment.SizeBytes, err = r.r.readUvarint(); err != nil {
			return Segment{}, segmentListReadError(err, "inline size")
		}
		if segment.SizeBytes > r.remainingBytes {
			// Check this before allocating memory.
			return Segment{}, status.Errorf(codes.InvalidArgument, "Segment of %d bytes exceeds the remaining size of %d bytes", segment.SizeBytes, r.remainingBytes)
		}
		segment.DataOffsetBytes = r.r.offsetBytes
		segment.Data = make([]byte, segment.SizeBytes)
		if err := r.r.readFull(segment.Data); err != nil {
			return Segment{}, segmentListReadError(err, "inline data")
		}
	case 2:
		segment.Kind = SegmentKindFill
		if segment.FillByte, err = r.r.ReadByte(); err != nil {
			return Segment{}, segmentListReadError(err, "fill byte")
		}
		if segment.SizeBytes, err = r.r.readUvarint(); err != nil {
			return Segment{}, segmentListReadError(err, "fill size")
		}
	case 3:
		if r.version < 2 {
			return Segment{}, status.Error(codes.InvalidArgument, "Patched slices require segment list version 2")
		}
		var err error
		if r.patchedSliceInput, err = r.r.readUvarint(); err != nil {
			return Segment{}, segmentListReadError(err, "patched slice input")
		}
		if r.patchedSliceInput >= r.inputsCount {
			return Segment{}, status.Errorf(codes.InvalidArgument, "Slice refers to input %d, while the segment list only has %d inputs", r.patchedSliceInput, r.inputsCount)
		}
		if r.patchedSliceOffsetBytes, err = r.r.readUvarint(); err != nil {
			return Segment{}, segmentListReadError(err, "patched slice offset")
		}
		sizeBytes, err := r.r.readUvarint()
		if err != nil {
			return Segment{}, segmentListReadError(err, "patched slice size")
		}
		if sizeBytes > r.remainingBytes {
			return Segment{}, status.Errorf(codes.InvalidArgument, "Segment of %d bytes exceeds the remaining size of %d bytes", sizeBytes, r.remainingBytes)
		}
		if r.patchedSliceRemainingPatches, err = r.r.readUvarint(); err != nil {
			return Segment{}, segmentListReadError(err, "patched slice patch count")
		}
		if r.patchedSliceRemainingPatches == 0 {
			return Segment{}, status.Error(codes.InvalidArgument, "Patched slice does not contain any patches")
		}
		if sizeBytes == 0 {
			return Segment{}, status.Error(codes.InvalidArgument, "Segment has a size of zero bytes")
		}
		r.patchedSliceRemainingBytes = sizeBytes
		r.patchedSlicePatchSizeBytes = 0
		r.remainingBytes -= sizeBytes
		r.remainingSegments--
		return r.nextOfPatchedSlice()
	default:
		return Segment{}, status.Errorf(codes.InvalidArgument, "Unknown segment kind %d", kind)
	}
	if segment.SizeBytes == 0 {
		return Segment{}, status.Error(codes.InvalidArgument, "Segment has a size of zero bytes")
	}
	if segment.SizeBytes > r.remainingBytes {
		return Segment{}, status.Errorf(codes.InvalidArgument, "Segment of %d bytes exceeds the remaining size of %d bytes", segment.SizeBytes, r.remainingBytes)
	}
	r.remainingBytes -= segment.SizeBytes
	r.remainingSegments--
	return segment, nil
}

// nextOfPatchedSlice returns the next slice or inline segment of the
// patched slice that is currently being read.
func (r *SegmentListReader) nextOfPatchedSlice() (Segment, error) {
	if patchSizeBytes := r.patchedSlicePatchSizeBytes; patchSizeBytes > 0 {
		// Return the data of the patch whose preceding slice
		// was returned previously.
		segment := Segment{
			Kind:            SegmentKindInline,
			SizeBytes:       patchSizeBytes,
			DataOffsetBytes: r.r.offsetBytes,
			Data:            make([]byte, patchSizeBytes),
		}
		if err := r.r.readFull(segment.Data); err != nil {
			return Segment{}, segmentListReadError(err, "patch data")
		}
		r.patchedSlicePatchSizeBytes = 0
		r.patchedSliceOffsetBytes += patchSizeBytes
		r.patchedSliceRemainingBytes -= patchSizeBytes
		return segment, nil
	}

	segment := Segment{
		Kind:        SegmentKindSlice,
		Input:       r.patchedSliceInput,
		OffsetBytes: r.patchedSliceOffsetBytes,
	}
	if r.patchedSliceRemainingPatches == 0 {
		// Data of the input following the last patch.
		segment.SizeBytes = r.patchedSliceRemainingBytes
	} else {
		// Data of the input preceding the next patch.
		var err error
		if segment.SizeBytes, err = r.r.readUvarint(); err != nil {
			return Segment{}, segmentListReadError(err, "patch offset")
		}
		patchSizeBytes, err := r.r.readUvarint()
		if err != nil {
			return Segment{}, segmentListReadError(err, "patch size")
		}
		if segment.SizeBytes == 0 || patchSizeBytes == 0 {
			return Segment{}, status.Error(codes.InvalidArgument, "Segment has a size of zero bytes")
		}
		// Subtract instead of add, so that this can't overflow.
		// Data of the input needs to follow the last patch.
		if segment.SizeBytes >= r.patchedSliceRemainingBytes || patchSizeBytes >= r.patchedSliceRemainingBytes-segment.SizeBytes {
			return Segment{}, status.Error(codes.InvalidArgument, "Patches exceed the size of the patched slice")
		}
		r.patchedSlicePatchSizeBytes = patchSizeBytes
		r.patchedSliceRemainingPatches--
	}
	r.patchedSliceOffsetBytes += segment.SizeBytes
	r.patchedSliceRemainingBytes -= segment.SizeBytes
	return segment, nil
}
