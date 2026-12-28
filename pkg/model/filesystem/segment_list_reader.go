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

	// For SegmentKindInline, the offset within the segment list at
	// which the data of the segment is stored. The data itself can
	// be obtained by calling SegmentListReader.ReadData().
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
// LEB128 varints of at most 64 bits unless noted otherwise.
//
//	magic "BSL", followed by version byte 0x01
//	total size in bytes
//	number of inputs
//	size in bytes of each input
//	number of segments
//	segments, each starting with a kind byte:
//	  0 = slice:         input index, offset, size
//	  1 = inline:        size, followed by the data
//	  2 = fill:          byte value (one byte), size
//	  3 = patched slice: input index, offset, size, number of
//	      patches, followed by for each patch: its gap, its size,
//	      and its data
//
// The inputs are the files that slices refer to. The size of an input
// is the size of the entire file, and offsets are relative to its
// start. A file MAY be listed as an input more than once, and MAY be
// empty. The sizes are compared against the ones provided to
// NewSegmentListReader(), so that files provided in the wrong order
// are detected.
//
// A patched slice is a range of bytes of an input, of which some parts
// are replaced by patches, whose data is stored in the segment list.
// This is a compact way of describing code to which relocations have
// been applied. The gap of a patch is the number of bytes of the input
// between the start of the slice, or the end of the previous patch,
// and the patch. SegmentListReader returns patched slices as the
// slices and inline segments of which they consist.
//
// Writers MUST adhere to the following rules:
//
//   - The range of a slice or patched slice lies within the input.
//   - Sizes of segments, gaps and patches are greater than zero, and
//     the sizes of the segments add up to the total size. Adjoining
//     patches are thus merged, and a patch at the start of a range of
//     an input is stored as an inline segment.
//   - A patched slice contains at least one patch, and at least one
//     byte of the input follows its last patch. A range without
//     patches is thus stored as a slice, and a patch at the end of a
//     range as an inline segment.
//   - No data follows the last segment.
//
// Data of inline segments is only read if requested, as callers may
// refer to it in place. The size of inline data is checked against the
// size of the segment list before it is read, so that memory usage is
// bounded by the size of the segment list, even if it is corrupted.
type SegmentListReader struct {
	r                 segmentListBuffer
	sizeBytes         uint64
	unreadDataBytes   uint64
	totalSizeBytes    uint64
	inputSizesBytes   []uint64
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

const (
	segmentListMagic   = "BSL"
	segmentListVersion = 1
)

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

func (r *segmentListBuffer) skip(n uint64) error {
	for n > 0 {
		if len(r.data) == 0 {
			if err := r.fill(); err != nil {
				return err
			}
		}
		m := min(n, uint64(len(r.data)))
		r.data = r.data[m:]
		r.offsetBytes += m
		n -= m
	}
	return nil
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
// list of a given size from the provided reader. The header of the
// segment list is read immediately, and the sizes of the inputs that
// it contains are compared against the sizes of the files that slices
// refer to.
func NewSegmentListReader(base io.Reader, sizeBytes uint64, inputSizesBytes []uint64) (*SegmentListReader, error) {
	r := &segmentListBuffer{base: base}
	var header [len(segmentListMagic) + 1]byte
	if err := r.readFull(header[:]); err != nil {
		return nil, segmentListReadError(err, "header")
	}
	if string(header[:len(segmentListMagic)]) != segmentListMagic {
		return nil, status.Errorf(codes.InvalidArgument, "Segment list does not start with magic %#v", segmentListMagic)
	}
	if version := header[len(segmentListMagic)]; version != segmentListVersion {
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
	if inputsCount != uint64(len(inputSizesBytes)) {
		return nil, status.Errorf(codes.InvalidArgument, "Segment list has %d inputs, while %d were provided", inputsCount, len(inputSizesBytes))
	}
	for i, inputSizeBytes := range inputSizesBytes {
		expectedSizeBytes, err := r.readUvarint()
		if err != nil {
			return nil, segmentListReadError(err, "input size")
		}
		if inputSizeBytes != expectedSizeBytes {
			return nil, status.Errorf(codes.InvalidArgument, "Input %d has a size of %d bytes, while the segment list expects %d bytes", i, inputSizeBytes, expectedSizeBytes)
		}
	}
	segmentsCount, err := r.readUvarint()
	if err != nil {
		return nil, segmentListReadError(err, "number of segments")
	}
	return &SegmentListReader{
		r:                 *r,
		sizeBytes:         sizeBytes,
		totalSizeBytes:    totalSizeBytes,
		inputSizesBytes:   inputSizesBytes,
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

// checkDataSize returns an error if data of a given size cannot be
// stored in the remainder of the segment list.
func (r *SegmentListReader) checkDataSize(sizeBytes uint64) error {
	if offsetBytes := r.r.offsetBytes; offsetBytes > r.sizeBytes || sizeBytes > r.sizeBytes-offsetBytes {
		return status.Errorf(codes.InvalidArgument, "Data of %d bytes at offset %d exceeds the size of the segment list, which is %d bytes", sizeBytes, offsetBytes, r.sizeBytes)
	}
	return nil
}

// checkSlice returns an error if a slice refers to an input that does
// not exist, or to a range of bytes that lies outside of the input.
func (r *SegmentListReader) checkSlice(input, offsetBytes, sizeBytes uint64) error {
	if input >= uint64(len(r.inputSizesBytes)) {
		return status.Errorf(codes.InvalidArgument, "Slice refers to input %d, while the segment list only has %d inputs", input, len(r.inputSizesBytes))
	}
	// Subtract instead of add, so that this can't overflow.
	if inputSizeBytes := r.inputSizesBytes[input]; offsetBytes > inputSizeBytes || sizeBytes > inputSizeBytes-offsetBytes {
		return status.Errorf(codes.InvalidArgument, "Slice at offset %d with size %d exceeds the size of input %d, which is %d bytes", offsetBytes, sizeBytes, input, inputSizeBytes)
	}
	return nil
}

// ReadData returns the data of the inline segment that was returned by
// the last call to Next(). It may be called at most once per segment.
func (r *SegmentListReader) ReadData() ([]byte, error) {
	data := make([]byte, r.unreadDataBytes)
	if err := r.r.readFull(data); err != nil {
		return nil, segmentListReadError(err, "inline data")
	}
	r.unreadDataBytes = 0
	return data, nil
}

// Next returns the next segment in the segment list. Once all segments
// have been returned, io.EOF is returned, after validating that the
// sizes of all segments add up to the total size, and that no trailing
// data is present.
func (r *SegmentListReader) Next() (Segment, error) {
	if r.unreadDataBytes > 0 {
		if err := r.r.skip(r.unreadDataBytes); err != nil {
			return Segment{}, segmentListReadError(err, "inline data")
		}
		r.unreadDataBytes = 0
	}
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
		if segment.OffsetBytes, err = r.r.readUvarint(); err != nil {
			return Segment{}, segmentListReadError(err, "slice offset")
		}
		if segment.SizeBytes, err = r.r.readUvarint(); err != nil {
			return Segment{}, segmentListReadError(err, "slice size")
		}
		if err := r.checkSlice(segment.Input, segment.OffsetBytes, segment.SizeBytes); err != nil {
			return Segment{}, err
		}
	case 1:
		segment.Kind = SegmentKindInline
		if segment.SizeBytes, err = r.r.readUvarint(); err != nil {
			return Segment{}, segmentListReadError(err, "inline size")
		}
		if err := r.checkDataSize(segment.SizeBytes); err != nil {
			return Segment{}, err
		}
		segment.DataOffsetBytes = r.r.offsetBytes
		r.unreadDataBytes = segment.SizeBytes
	case 2:
		segment.Kind = SegmentKindFill
		if segment.FillByte, err = r.r.ReadByte(); err != nil {
			return Segment{}, segmentListReadError(err, "fill byte")
		}
		if segment.SizeBytes, err = r.r.readUvarint(); err != nil {
			return Segment{}, segmentListReadError(err, "fill size")
		}
	case 3:
		var err error
		if r.patchedSliceInput, err = r.r.readUvarint(); err != nil {
			return Segment{}, segmentListReadError(err, "patched slice input")
		}
		if r.patchedSliceOffsetBytes, err = r.r.readUvarint(); err != nil {
			return Segment{}, segmentListReadError(err, "patched slice offset")
		}
		sizeBytes, err := r.r.readUvarint()
		if err != nil {
			return Segment{}, segmentListReadError(err, "patched slice size")
		}
		if err := r.checkSlice(r.patchedSliceInput, r.patchedSliceOffsetBytes, sizeBytes); err != nil {
			return Segment{}, err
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
		if err := r.checkDataSize(patchSizeBytes); err != nil {
			return Segment{}, err
		}
		segment := Segment{
			Kind:            SegmentKindInline,
			SizeBytes:       patchSizeBytes,
			DataOffsetBytes: r.r.offsetBytes,
		}
		r.unreadDataBytes = patchSizeBytes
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
