package filesystem_test

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	model_filesystem "bonanza.build/pkg/model/filesystem"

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
	version2       bool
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
	b.version2 = true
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

func (b *segmentListBuilder) build(inputsCount uint64) []byte {
	return b.buildWithTotalSize(inputsCount, b.totalSizeBytes)
}

func (b *segmentListBuilder) buildWithTotalSize(inputsCount, totalSizeBytes uint64) []byte {
	out := []byte("RLSG\x01\x00")
	if b.version2 {
		out[4] = 2
	}
	out = binary.AppendUvarint(out, totalSizeBytes)
	out = binary.AppendUvarint(out, inputsCount)
	out = binary.AppendUvarint(out, b.segmentsCount)
	return append(out, b.segments...)
}

func readAllSegments(data []byte) ([]model_filesystem.Segment, error) {
	r, err := model_filesystem.NewSegmentListReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	var segments []model_filesystem.Segment
	for {
		segment, err := r.Next()
		if err == io.EOF {
			return segments, nil
		} else if err != nil {
			return segments, err
		}
		segments = append(segments, segment)
	}
}

func TestSegmentListReader(t *testing.T) {
	t.Run("Valid", func(t *testing.T) {
		data := (&segmentListBuilder{}).
			slice(1, 100, 20).
			inline([]byte("Hello")).
			fill(0, 1000).
			fill(0x90, 3).
			build(2)
		r, err := model_filesystem.NewSegmentListReader(bytes.NewReader(data))
		require.NoError(t, err)
		require.Equal(t, uint64(1028), r.GetTotalSizeBytes())
		require.Equal(t, uint64(2), r.GetInputsCount())

		segments, err := readAllSegments(data)
		require.NoError(t, err)
		require.Equal(t, []model_filesystem.Segment{
			{Kind: model_filesystem.SegmentKindSlice, SizeBytes: 20, Input: 1, OffsetBytes: 100},
			{Kind: model_filesystem.SegmentKindInline, SizeBytes: 5, Data: []byte("Hello"), DataOffsetBytes: 16},
			{Kind: model_filesystem.SegmentKindFill, SizeBytes: 1000},
			{Kind: model_filesystem.SegmentKindFill, SizeBytes: 3, FillByte: 0x90},
		}, segments)
	})

	t.Run("PatchedSlice", func(t *testing.T) {
		// Patched slices should be returned as the slices and
		// inline segments of which they consist. The offsets
		// of inline data should refer to the data of patches.
		data := (&segmentListBuilder{}).
			fill(0, 7).
			patchedSlice(
				1, 100, 30,
				segmentListPatch{precedingSizeBytes: 8, data: []byte("abcd")},
				segmentListPatch{precedingSizeBytes: 8, data: []byte("e")},
			).
			slice(0, 5, 2).
			build(2)
		r, err := model_filesystem.NewSegmentListReader(bytes.NewReader(data))
		require.NoError(t, err)
		require.Equal(t, uint64(39), r.GetTotalSizeBytes())

		segments, err := readAllSegments(data)
		require.NoError(t, err)
		require.Equal(t, []model_filesystem.Segment{
			{Kind: model_filesystem.SegmentKindFill, SizeBytes: 7},
			{Kind: model_filesystem.SegmentKindSlice, SizeBytes: 8, Input: 1, OffsetBytes: 100},
			{Kind: model_filesystem.SegmentKindInline, SizeBytes: 4, Data: []byte("abcd"), DataOffsetBytes: 19},
			{Kind: model_filesystem.SegmentKindSlice, SizeBytes: 8, Input: 1, OffsetBytes: 112},
			{Kind: model_filesystem.SegmentKindInline, SizeBytes: 1, Data: []byte("e"), DataOffsetBytes: 25},
			{Kind: model_filesystem.SegmentKindSlice, SizeBytes: 9, Input: 1, OffsetBytes: 121},
			{Kind: model_filesystem.SegmentKindSlice, SizeBytes: 2, Input: 0, OffsetBytes: 5},
		}, segments)
	})

	t.Run("Empty", func(t *testing.T) {
		segments, err := readAllSegments((&segmentListBuilder{}).build(0))
		require.NoError(t, err)
		require.Empty(t, segments)
	})

	for name, tc := range map[string]struct {
		data []byte
		code codes.Code
	}{
		"BadMagic":         {[]byte("RLSX\x01\x00\x00\x00\x00"), codes.InvalidArgument},
		"BadVersion":       {[]byte("RLSG\x03\x00\x00\x00\x00"), codes.InvalidArgument},
		"TruncatedHeader":  {[]byte("RLSG\x01"), codes.InvalidArgument},
		"InputOutOfRange":  {(&segmentListBuilder{}).slice(2, 0, 1).build(2), codes.InvalidArgument},
		"ZeroLengthSlice":  {(&segmentListBuilder{}).slice(0, 0, 0).build(1), codes.InvalidArgument},
		"ZeroLengthFill":   {(&segmentListBuilder{}).fill(1, 0).build(0), codes.InvalidArgument},
		"ZeroLengthInline": {(&segmentListBuilder{}).inline(nil).build(0), codes.InvalidArgument},
		"UnknownKind":      {append((&segmentListBuilder{segmentsCount: 1}).buildWithTotalSize(0, 1), 4, 1), codes.InvalidArgument},
		// Patched slices are only part of version 2.
		"PatchedSliceInVersion1":      {append((&segmentListBuilder{segmentsCount: 1}).buildWithTotalSize(1, 10), 3, 0, 0, 10, 1, 4, 2, 'x', 'y'), codes.InvalidArgument},
		"PatchedSliceInputOutOfRange": {(&segmentListBuilder{}).patchedSlice(2, 0, 10, segmentListPatch{4, []byte("xy")}).build(2), codes.InvalidArgument},
		"PatchedSliceWithoutPatches":  {(&segmentListBuilder{}).patchedSlice(0, 0, 10).build(1), codes.InvalidArgument},
		"PatchedSliceZeroPreceding":   {(&segmentListBuilder{}).patchedSlice(0, 0, 10, segmentListPatch{0, []byte("xy")}).build(1), codes.InvalidArgument},
		"PatchedSliceEmptyPatch":      {(&segmentListBuilder{}).patchedSlice(0, 0, 10, segmentListPatch{4, nil}).build(1), codes.InvalidArgument},
		// Data of the input needs to follow the last patch.
		"PatchedSliceEndsWithPatch": {(&segmentListBuilder{}).patchedSlice(0, 0, 6, segmentListPatch{4, []byte("xy")}).build(1), codes.InvalidArgument},
		"PatchedSliceTooSmall":      {(&segmentListBuilder{}).patchedSlice(0, 0, 4, segmentListPatch{4, []byte("xy")}).build(1), codes.InvalidArgument},
		"PatchedSliceTooLarge":      {(&segmentListBuilder{}).patchedSlice(0, 0, 10, segmentListPatch{4, []byte("xy")}).buildWithTotalSize(1, 9), codes.InvalidArgument},
		"PatchedSliceTruncated":     {(&segmentListBuilder{}).patchedSlice(0, 0, 10, segmentListPatch{4, []byte("xy")}).build(1)[:16], codes.InvalidArgument},
		"SizeTooSmall":              {(&segmentListBuilder{}).fill(1, 10).buildWithTotalSize(0, 11), codes.InvalidArgument},
		"SizeTooLarge":              {(&segmentListBuilder{}).fill(1, 10).buildWithTotalSize(0, 9), codes.InvalidArgument},
		"TrailingData":              {append((&segmentListBuilder{}).fill(1, 10).build(0), 0), codes.InvalidArgument},
		"TruncatedInline":           {(&segmentListBuilder{}).inline([]byte("Hello")).build(0)[:15], codes.InvalidArgument},
		// An inline segment whose size exceeds the remaining
		// size should be rejected before allocating memory.
		"HugeInline": {append((&segmentListBuilder{segmentsCount: 1}).buildWithTotalSize(0, 10), 1, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f), codes.InvalidArgument},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := readAllSegments(tc.data)
			require.Error(t, err)
			require.Equal(t, tc.code, status.Code(err), err.Error())
		})
	}
}
