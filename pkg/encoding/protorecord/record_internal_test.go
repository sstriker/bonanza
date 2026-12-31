package protorecord

import (
	"bytes"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"
)

// requireRecordMatchesHeader checks that ParseRecord() accepts the same
// records as parseRecordHeader(), and that the functions that look up
// fields return what is stored in the header, even though they don't
// decode it if the record only holds a single field.
func requireRecordMatchesHeader(t *testing.T, b []byte) {
	// Surround the record with other data, so that its region does
	// not start at the beginning of the buffer.
	data := append(append([]byte{0xff}, b...), 0xff)
	r := newValidatedRegion(data).nested(newSpan(1, 1+len(b)))

	var h recordHeader
	var errHeader error
	if len(b) > 0 {
		h, errHeader = parseRecordHeader(b)
	}
	record, err := ParseRecord(r)
	require.Equal(t, errHeader, err, "record %x", b)
	if err != nil {
		return
	}
	require.Equal(t, h, record.header, "record %x", b)

	type numberedField struct {
		num   FieldNumber
		field RecordField
	}
	var expected, actual []numberedField
	for i, num := range h.fieldNumbers() {
		expected = append(expected, numberedField{num: num, field: RecordField{
			Region: r.nested(h.fieldSpan(b, i)),
			Layout: h.fieldLayout(b, i),
		}})
	}
	for num, field := range record.Fields() {
		actual = append(actual, numberedField{num: num, field: field})
	}
	require.Equal(t, expected, actual, "record %x", b)

	// Stopping iteration early should be permitted.
	for num, field := range record.Fields() {
		require.Equal(t, expected[0], numberedField{num: num, field: field}, "record %x", b)
		break
	}

	// Look up every field individually.
	type lookupResult struct {
		field   RecordField
		present bool
		has     bool
		which   FieldNumber
	}
	var expectedResults, actualResults [MaximumRecordFieldNumber + 1]lookupResult
	for _, f := range expected {
		if f.num != 0 {
			expectedResults[f.num] = lookupResult{field: f.field, present: true, has: true, which: f.num}
		}
	}
	for num := FieldNumber(1); num <= MaximumRecordFieldNumber; num++ {
		payload, layout, present := GetRecordFieldWithLayout(r, num)
		actualResults[num] = lookupResult{
			field:   RecordField{Region: payload, Layout: layout},
			present: present,
			has:     HasRecordField(r, num),
			which:   WhichRecordField(r, RecordFieldBit(num)),
		}
	}
	require.Equal(t, expectedResults, actualResults, "record %x", b)

	// GetOnlyRecordMessage() should only return fields that can be
	// read without decoding the header.
	for num := FieldNumber(1); num <= MaximumRecordFieldNumber; num++ {
		message, ok := GetOnlyRecordMessage(r, num)
		if len(expected) == 1 && expected[0].num == num && num <= 5 && expected[0].field.Layout <= FieldLayoutLinkOrMessageWithLinks {
			require.True(t, ok, "record %x", b)
			require.Equal(t, GetRecordMessage(r.ValidatedMessage(), num).Region(), message, "record %x", b)
		} else {
			require.False(t, ok, "record %x", b)
		}
	}

	// GetOnlyNestedRecordField() should be identical to calling
	// GetOnlyRecordMessage() twice.
	for outer := FieldNumber(1); outer <= 7; outer++ {
		message, isMessage := GetOnlyRecordMessage(r, outer)
		for inner := FieldNumber(1); inner <= 7; inner++ {
			var expectedPayload []byte
			expectedOK := false
			if isMessage {
				if payload, ok := GetOnlyRecordMessage(message, inner); ok {
					expectedPayload, expectedOK = payload.Raw(), true
				}
			}
			// Only call into the assertion library upon failure, as
			// doing so for every pair of fields is slow.
			if payload, ok := GetOnlyNestedRecordField(r, outer, inner); ok != expectedOK || !bytes.Equal(expectedPayload, payload) {
				require.Failf(t, "Unexpected nested field", "record %x, fields %d and %d", b, outer, inner)
			}
		}
	}
}

func TestRecordMatchesHeader(t *testing.T) {
	t.Run("Exhaustive", func(t *testing.T) {
		// All records of up to two bytes, which includes all
		// possible first bytes, both with and without a payload.
		requireRecordMatchesHeader(t, nil)
		for c := range 256 {
			requireRecordMatchesHeader(t, []byte{byte(c)})
			for d := range 256 {
				requireRecordMatchesHeader(t, []byte{byte(c), byte(d)})
			}
		}
	})

	t.Run("Random", func(t *testing.T) {
		random := rand.New(rand.NewPCG(1, 2))
		for range 100000 {
			b := make([]byte, 3+random.IntN(100))
			for i := range b {
				b[i] = byte(random.Uint32())
			}
			requireRecordMatchesHeader(t, b)
		}
	})
}

func TestRecordHasLinksSingleField(t *testing.T) {
	// Whether the only field of a record contains links follows from
	// its field layout, unless it holds multiple values. Fields 6 and
	// up require presence masks that are larger than a single byte.
	appendNothing := func(dst []byte, _ int) []byte { return dst }
	for name, tc := range map[string]struct {
		payload  []byte
		layout   FieldLayout
		hasLinks bool
	}{
		"Empty":              {layout: FieldLayoutValueWithoutLinks},
		"Value":              {payload: []byte{1, 0, 0, 0}, layout: FieldLayoutValueWithoutLinks},
		"Link":               {payload: []byte{1, 0, 0, 0}, layout: FieldLayoutLinkOrMessageWithLinks, hasLinks: true},
		"ListWithoutLinks":   {payload: AppendList(nil, []int{0, 0}, func(int) bool { return false }, appendNothing), layout: FieldLayoutListOfFlaggedElements},
		"ListWithLinks":      {payload: AppendList(nil, []int{0, 0}, func(i int) bool { return i == 1 }, appendNothing), layout: FieldLayoutListOfFlaggedElements, hasLinks: true},
		"PackedWithoutLinks": {payload: AppendPackedInts(nil, []int64{1, 2}), layout: FieldLayoutPackedScalarsOrLinks},
		"PackedLinks":        {payload: AppendPackedLinks(nil, []uint32{1, 2}), layout: FieldLayoutPackedScalarsOrLinks, hasLinks: true},
	} {
		t.Run(name, func(t *testing.T) {
			for num := FieldNumber(1); num <= MaximumRecordFieldNumber; num++ {
				b := AppendRecord(nil, RecordFieldBit(num), []int{len(tc.payload)}, []FieldLayout{tc.layout}, func(dst []byte, _ int) []byte {
					return append(dst, tc.payload...)
				})
				require.Equal(t, num <= 5, isSingleField(b[0]))
				require.Equal(t, tc.hasLinks, RecordHasLinks(newValidatedRegion(b)), "field %d", num)
			}
		})
	}
}
