package filesystem_test

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	model_filesystem "bonanza.build/pkg/model/filesystem"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// segmentListBuilder is a helper for constructing segment lists in
// unit tests.
type segmentListBuilder struct {
	segments       []byte
	segmentsCount  uint64
	totalSizeBytes uint64
}

// patch of a patched slice: data that replaces data of the input,
// preceded by a number of bytes of the input.
type segmentListPatch struct {
	precedingSizeBytes uint64
	data               []byte
}

func (b *segmentListBuilder) patchedSlice(input, offsetBytes, sizeBytes uint64, patches ...segmentListPatch) *segmentListBuilder {
	b.segments = append(b.segments, 3)
	b.segments = binary.AppendUvarint(b.segments, input)
	b.segments = binary.AppendUvarint(b.segments, offsetBytes)
	b.segments = binary.AppendUvarint(b.segments, sizeBytes)
	b.segments = binary.AppendUvarint(b.segments, uint64(len(patches)))
	for _, patch := range patches {
		b.segments = binary.AppendUvarint(b.segments, patch.precedingSizeBytes)
		b.segments = binary.AppendUvarint(b.segments, uint64(len(patch.data)))
		b.segments = append(b.segments, patch.data...)
	}
	b.segmentsCount++
	b.totalSizeBytes += sizeBytes
	return b
}

func (b *segmentListBuilder) slice(input, offsetBytes, sizeBytes uint64) *segmentListBuilder {
	b.segments = append(b.segments, 0)
	b.segments = binary.AppendUvarint(b.segments, input)
	b.segments = binary.AppendUvarint(b.segments, offsetBytes)
	b.segments = binary.AppendUvarint(b.segments, sizeBytes)
	b.segmentsCount++
	b.totalSizeBytes += sizeBytes
	return b
}

func (b *segmentListBuilder) inline(data []byte) *segmentListBuilder {
	b.segments = append(b.segments, 1)
	b.segments = binary.AppendUvarint(b.segments, uint64(len(data)))
	b.segments = append(b.segments, data...)
	b.segmentsCount++
	b.totalSizeBytes += uint64(len(data))
	return b
}

func (b *segmentListBuilder) fill(value byte, sizeBytes uint64) *segmentListBuilder {
	b.segments = append(b.segments, 2, value)
	b.segments = binary.AppendUvarint(b.segments, sizeBytes)
	b.segmentsCount++
	b.totalSizeBytes += sizeBytes
	return b
}

func (b *segmentListBuilder) build(inputSizesBytes ...uint64) []byte {
	return b.buildWithTotalSize(b.totalSizeBytes, inputSizesBytes...)
}

func (b *segmentListBuilder) buildWithTotalSize(totalSizeBytes uint64, inputSizesBytes ...uint64) []byte {
	out := []byte("BSL\x01")
	out = binary.AppendUvarint(out, totalSizeBytes)
	out = binary.AppendUvarint(out, uint64(len(inputSizesBytes)))
	for _, inputSizeBytes := range inputSizesBytes {
		out = binary.AppendUvarint(out, inputSizeBytes)
	}
	out = binary.AppendUvarint(out, b.segmentsCount)
	return append(out, b.segments...)
}

// segmentWithData is a segment returned by SegmentListReader, and the
// data of inline segments.
type segmentWithData struct {
	model_filesystem.Segment
	data []byte
}

func readAllSegments(data []byte, inputSizesBytes []uint64) ([]segmentWithData, error) {
	r, err := model_filesystem.NewSegmentListReader(bytes.NewReader(data), uint64(len(data)), inputSizesBytes)
	if err != nil {
		return nil, err
	}
	var segments []segmentWithData
	for {
		segment, err := r.Next()
		if err == io.EOF {
			return segments, nil
		} else if err != nil {
			return segments, err
		}
		s := segmentWithData{Segment: segment}
		if segment.Kind == model_filesystem.SegmentKindInline {
			if s.data, err = r.ReadData(); err != nil {
				return segments, err
			}
		}
		segments = append(segments, s)
	}
}

func TestSegmentListReader(t *testing.T) {
	// Sizes of the inputs provided to the reader. The segment lists
	// used by the tests below are built for these inputs.
	inputSizesBytes := []uint64{200, 1 << 40}

	t.Run("Valid", func(t *testing.T) {
		segments, err := readAllSegments(
			(&segmentListBuilder{}).
				slice(1, 100, 20).
				inline([]byte("Hello")).
				fill(0, 1000).
				fill(0x90, 3).
				build(inputSizesBytes...),
			inputSizesBytes,
		)
		require.NoError(t, err)
		require.Equal(t, []segmentWithData{
			{Segment: model_filesystem.Segment{Kind: model_filesystem.SegmentKindSlice, SizeBytes: 20, Input: 1, OffsetBytes: 100}},
			{Segment: model_filesystem.Segment{Kind: model_filesystem.SegmentKindInline, SizeBytes: 5, DataOffsetBytes: 22}, data: []byte("Hello")},
			{Segment: model_filesystem.Segment{Kind: model_filesystem.SegmentKindFill, SizeBytes: 1000}},
			{Segment: model_filesystem.Segment{Kind: model_filesystem.SegmentKindFill, SizeBytes: 3, FillByte: 0x90}},
		}, segments)
	})

	t.Run("UnreadData", func(t *testing.T) {
		// Data of inline segments that is not requested should
		// be skipped.
		data := (&segmentListBuilder{}).
			inline([]byte("Hello")).
			slice(0, 3, 4).
			build(inputSizesBytes...)
		r, err := model_filesystem.NewSegmentListReader(bytes.NewReader(data), uint64(len(data)), inputSizesBytes)
		require.NoError(t, err)
		segment, err := r.Next()
		require.NoError(t, err)
		require.Equal(t, model_filesystem.Segment{Kind: model_filesystem.SegmentKindInline, SizeBytes: 5, DataOffsetBytes: 17}, segment)
		segment, err = r.Next()
		require.NoError(t, err)
		require.Equal(t, model_filesystem.Segment{Kind: model_filesystem.SegmentKindSlice, SizeBytes: 4, OffsetBytes: 3}, segment)
		_, err = r.Next()
		require.Equal(t, io.EOF, err)
	})

	t.Run("PatchedSlice", func(t *testing.T) {
		// Patched slices should be returned as the slices and
		// inline segments of which they consist. The offsets
		// of inline data should refer to the data of patches.
		segments, err := readAllSegments(
			(&segmentListBuilder{}).
				fill(0, 7).
				patchedSlice(
					1, 100, 30,
					segmentListPatch{precedingSizeBytes: 8, data: []byte("abcd")},
					segmentListPatch{precedingSizeBytes: 8, data: []byte("e")},
				).
				slice(0, 5, 2).
				build(inputSizesBytes...),
			inputSizesBytes,
		)
		require.NoError(t, err)
		require.Equal(t, []segmentWithData{
			{Segment: model_filesystem.Segment{Kind: model_filesystem.SegmentKindFill, SizeBytes: 7}},
			{Segment: model_filesystem.Segment{Kind: model_filesystem.SegmentKindSlice, SizeBytes: 8, Input: 1, OffsetBytes: 100}},
			{Segment: model_filesystem.Segment{Kind: model_filesystem.SegmentKindInline, SizeBytes: 4, DataOffsetBytes: 25}, data: []byte("abcd")},
			{Segment: model_filesystem.Segment{Kind: model_filesystem.SegmentKindSlice, SizeBytes: 8, Input: 1, OffsetBytes: 112}},
			{Segment: model_filesystem.Segment{Kind: model_filesystem.SegmentKindInline, SizeBytes: 1, DataOffsetBytes: 31}, data: []byte("e")},
			{Segment: model_filesystem.Segment{Kind: model_filesystem.SegmentKindSlice, SizeBytes: 9, Input: 1, OffsetBytes: 121}},
			{Segment: model_filesystem.Segment{Kind: model_filesystem.SegmentKindSlice, SizeBytes: 2, Input: 0, OffsetBytes: 5}},
		}, segments)
	})

	t.Run("Empty", func(t *testing.T) {
		segments, err := readAllSegments((&segmentListBuilder{}).build(), nil)
		require.NoError(t, err)
		require.Empty(t, segments)
	})

	t.Run("EmptyInputs", func(t *testing.T) {
		// Inputs may be empty, and may be listed multiple
		// times.
		segments, err := readAllSegments((&segmentListBuilder{}).slice(1, 0, 3).build(0, 3, 0, 3), []uint64{0, 3, 0, 3})
		require.NoError(t, err)
		require.Equal(t, []segmentWithData{
			{Segment: model_filesystem.Segment{Kind: model_filesystem.SegmentKindSlice, SizeBytes: 3, Input: 1}},
		}, segments)
	})

	for name, tc := range map[string]struct {
		data []byte
		err  error
	}{
		"BadMagic":        {[]byte("BSX\x01\x00\x02\xc8\x01\x80\x80\x80\x80\x80\x20\x00"), status.Error(codes.InvalidArgument, "Segment list does not start with magic \"BSL\"")},
		"BadVersion":      {[]byte("BSL\x02\x00\x02\xc8\x01\x80\x80\x80\x80\x80\x20\x00"), status.Error(codes.InvalidArgument, "Unsupported segment list version 2")},
		"TruncatedHeader": {[]byte("BSL"), status.Error(codes.InvalidArgument, "Failed to read header of segment list: unexpected EOF")},
		// The number and sizes of the inputs need to match
		// the ones that are provided.
		"TruncatedInputSizes": {(&segmentListBuilder{}).build(inputSizesBytes...)[:8], status.Error(codes.InvalidArgument, "Failed to read input size of segment list: unexpected EOF")},
		"TooFewInputs":        {(&segmentListBuilder{}).build(inputSizesBytes[0]), status.Error(codes.InvalidArgument, "Segment list has 1 inputs, while 2 were provided")},
		"TooManyInputs":       {(&segmentListBuilder{}).build(append(inputSizesBytes, 1)...), status.Error(codes.InvalidArgument, "Segment list has 3 inputs, while 2 were provided")},
		"InputSizeMismatch":   {(&segmentListBuilder{}).build(inputSizesBytes[0], inputSizesBytes[1]-1), status.Error(codes.InvalidArgument, "Input 1 has a size of 1099511627776 bytes, while the segment list expects 1099511627775 bytes")},
		"InputsSwapped":       {(&segmentListBuilder{}).build(inputSizesBytes[1], inputSizesBytes[0]), status.Error(codes.InvalidArgument, "Input 0 has a size of 200 bytes, while the segment list expects 1099511627776 bytes")},
		// A corrupted number of inputs should be rejected
		// before allocating memory for their sizes.
		"HugeInputsCount":         {[]byte("BSL\x01\x00\xff\xff\xff\xff\xff\xff\xff\xff\x3f"), status.Error(codes.InvalidArgument, "Segment list has 4611686018427387903 inputs, while 2 were provided")},
		"InputOutOfRange":         {(&segmentListBuilder{}).slice(2, 0, 1).build(inputSizesBytes...), status.Error(codes.InvalidArgument, "Slice refers to input 2, while the segment list only has 2 inputs")},
		"SliceExceedsInput":       {(&segmentListBuilder{}).slice(0, 150, 51).build(inputSizesBytes...), status.Error(codes.InvalidArgument, "Slice at offset 150 with size 51 exceeds the size of input 0, which is 200 bytes")},
		"SliceOffsetExceedsInput": {(&segmentListBuilder{}).slice(0, 201, 1).build(inputSizesBytes...), status.Error(codes.InvalidArgument, "Slice at offset 201 with size 1 exceeds the size of input 0, which is 200 bytes")},
		// Offset plus size overflows, wrapping around to a value
		// that lies within the input.
		"SliceSizeOverflows":          {(&segmentListBuilder{}).slice(0, 100, ^uint64(0)-50).build(inputSizesBytes...), status.Error(codes.InvalidArgument, "Slice at offset 100 with size 18446744073709551565 exceeds the size of input 0, which is 200 bytes")},
		"ZeroLengthSlice":             {(&segmentListBuilder{}).slice(0, 0, 0).build(inputSizesBytes...), status.Error(codes.InvalidArgument, "Segment has a size of zero bytes")},
		"ZeroLengthFill":              {(&segmentListBuilder{}).fill(1, 0).build(inputSizesBytes...), status.Error(codes.InvalidArgument, "Segment has a size of zero bytes")},
		"ZeroLengthInline":            {(&segmentListBuilder{}).inline(nil).build(inputSizesBytes...), status.Error(codes.InvalidArgument, "Segment has a size of zero bytes")},
		"UnknownKind":                 {append((&segmentListBuilder{segmentsCount: 1}).buildWithTotalSize(1, inputSizesBytes...), 4, 1), status.Error(codes.InvalidArgument, "Unknown segment kind 4")},
		"PatchedSliceInputOutOfRange": {(&segmentListBuilder{}).patchedSlice(2, 0, 10, segmentListPatch{4, []byte("xy")}).build(inputSizesBytes...), status.Error(codes.InvalidArgument, "Slice refers to input 2, while the segment list only has 2 inputs")},
		"PatchedSliceExceedsInput":    {(&segmentListBuilder{}).patchedSlice(0, 190, 20, segmentListPatch{4, []byte("xy")}).build(inputSizesBytes...), status.Error(codes.InvalidArgument, "Slice at offset 190 with size 20 exceeds the size of input 0, which is 200 bytes")},
		"PatchedSliceWithoutPatches":  {(&segmentListBuilder{}).patchedSlice(0, 0, 10).build(inputSizesBytes...), status.Error(codes.InvalidArgument, "Patched slice does not contain any patches")},
		"PatchedSliceZeroPreceding":   {(&segmentListBuilder{}).patchedSlice(0, 0, 10, segmentListPatch{0, []byte("xy")}).build(inputSizesBytes...), status.Error(codes.InvalidArgument, "Segment has a size of zero bytes")},
		"PatchedSliceEmptyPatch":      {(&segmentListBuilder{}).patchedSlice(0, 0, 10, segmentListPatch{4, nil}).build(inputSizesBytes...), status.Error(codes.InvalidArgument, "Segment has a size of zero bytes")},
		// Data of the input needs to follow the last patch.
		"PatchedSliceEndsWithPatch": {(&segmentListBuilder{}).patchedSlice(0, 0, 6, segmentListPatch{4, []byte("xy")}).build(inputSizesBytes...), status.Error(codes.InvalidArgument, "Patches exceed the size of the patched slice")},
		"PatchedSliceTooSmall":      {(&segmentListBuilder{}).patchedSlice(0, 0, 4, segmentListPatch{5, []byte("xy")}).build(inputSizesBytes...), status.Error(codes.InvalidArgument, "Patches exceed the size of the patched slice")},
		"PatchedSliceTooLarge":      {(&segmentListBuilder{}).patchedSlice(0, 0, 10, segmentListPatch{4, []byte("xy")}).buildWithTotalSize(9, inputSizesBytes...), status.Error(codes.InvalidArgument, "Segment of 10 bytes exceeds the remaining size of 9 bytes")},
		"PatchedSliceTruncated":     {(&segmentListBuilder{}).patchedSlice(0, 0, 10, segmentListPatch{4, []byte("xy")}).build(inputSizesBytes...)[:22], status.Error(codes.InvalidArgument, "Data of 2 bytes at offset 22 exceeds the size of the segment list, which is 22 bytes")},
		"SizeTooSmall":              {(&segmentListBuilder{}).fill(1, 10).buildWithTotalSize(11, inputSizesBytes...), status.Error(codes.InvalidArgument, "Segments have a total size of 10 bytes, while 11 bytes were expected")},
		"SizeTooLarge":              {(&segmentListBuilder{}).fill(1, 10).buildWithTotalSize(9, inputSizesBytes...), status.Error(codes.InvalidArgument, "Segment of 10 bytes exceeds the remaining size of 9 bytes")},
		"TrailingData":              {append((&segmentListBuilder{}).fill(1, 10).build(inputSizesBytes...), 0), status.Error(codes.InvalidArgument, "Segment list contains trailing data")},
		"TruncatedInline":           {(&segmentListBuilder{}).inline([]byte("Hello")).build(inputSizesBytes...)[:21], status.Error(codes.InvalidArgument, "Data of 5 bytes at offset 17 exceeds the size of the segment list, which is 21 bytes")},
		// An inline segment whose size exceeds the size of the
		// segment list should be rejected before allocating
		// memory.
		"HugeInline": {append((&segmentListBuilder{segmentsCount: 1}).buildWithTotalSize(10, inputSizesBytes...), 1, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f), status.Error(codes.InvalidArgument, "Data of 9223372036854775807 bytes at offset 25 exceeds the size of the segment list, which is 25 bytes")},
		// The same holds if the total size in the header permits
		// it.
		"InlineExceedsSegmentList": {append((&segmentListBuilder{segmentsCount: 1}).buildWithTotalSize(1<<40, inputSizesBytes...), 1, 0x80, 0x80, 0x80, 0x80, 0x80, 0x20, 'x'), status.Error(codes.InvalidArgument, "Data of 1099511627776 bytes at offset 27 exceeds the size of the segment list, which is 28 bytes")},
		"PatchExceedsSegmentList":  {append((&segmentListBuilder{segmentsCount: 1}).buildWithTotalSize(1<<40, inputSizesBytes...), 3, 1, 0, 0x80, 0x80, 0x80, 0x80, 0x80, 0x20, 1, 4, 0x80, 0x80, 0x80, 0x80, 0x80, 0x10, 'x'), status.Error(codes.InvalidArgument, "Data of 549755813888 bytes at offset 37 exceeds the size of the segment list, which is 38 bytes")},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := readAllSegments(tc.data, inputSizesBytes)
			testutil.RequireEqualStatus(t, tc.err, err)
		})
	}
}
