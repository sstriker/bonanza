package protorecord_test

import (
	"math/rand/v2"
	"slices"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	testmessages_pb "bonanza.build/pkg/proto/encoding/protorecord/testmessages"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/stretchr/testify/require"
)

// shapelessView parses messages of type TView, without providing their
// shape. This causes ValidateMessageField() to parse every element.
type shapelessView[TView protorecord.ValidatableMessage[TView]] struct {
	view TView
}

func (shapelessView[TView]) Parse(r protorecord.Region, maximumDepth, linkTableSize int) (shapelessView[TView], error) {
	var zero TView
	view, err := zero.Parse(r, maximumDepth, linkTableSize)
	return shapelessView[TView]{view: view}, err
}

func (v shapelessView[TView]) ContainsLinks() bool {
	return v.view.ContainsLinks()
}

func (shapelessView[TView]) ScalarShape() protorecord.ScalarShape {
	return protorecord.ScalarShape{}
}

// elementsParsed is the number of times parseCountingView.Parse() has
// been called.
var elementsParsed int

// parseCountingView is identical to TView, except that it counts the
// number of messages that are parsed.
type parseCountingView[TView protorecord.ValidatableMessage[TView]] struct {
	shapelessView[TView]
}

func (parseCountingView[TView]) Parse(r protorecord.Region, maximumDepth, linkTableSize int) (parseCountingView[TView], error) {
	elementsParsed++
	var zero shapelessView[TView]
	view, err := zero.Parse(r, maximumDepth, linkTableSize)
	return parseCountingView[TView]{shapelessView: view}, err
}

func (parseCountingView[TView]) ScalarShape() protorecord.ScalarShape {
	var zero TView
	return zero.ScalarShape()
}

// scalarPayloads are payloads of fields that are valid for at least one
// type of scalar, or are nearly so.
var scalarPayloads = [][]byte{
	{},
	{0x00},
	{0x01},
	{0x02},
	{0x03},
	{0x7f},
	{0x80},
	{0xff},
	{0x00, 0x00},
	{0x01, 0x00},
	{0x00, 0x01},
	{0x80, 0x00},
	{0xff, 0xff},
	{0x00, 0x00, 0x80},
	{0xff, 0xff, 0xff, 0x7f},
	{0xff, 0xff, 0xff, 0xff},
	{0x00, 0x00, 0x00, 0x00, 0x01},
	{0xf8, 0x3f},
	{0x00, 0x00, 0xf8, 0x3f},
	{0x9a, 0x99, 0x99, 0x99, 0x99, 0x99, 0xf1, 0x3f},
	{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
	{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01},
	[]byte("hello"),
	[]byte("h\xc3\xa9llo"),
	[]byte("h\xc3"),
	[]byte("\xed\xa0\x80"),
}

// testScalarShape checks that the shape of a message does not affect
// which lists of these messages are valid, and which errors are returned
// if they are not. header holds the headers of the records in which a
// scalar is nested. If the messages have a shape, recordsCount is the
// number of these records, and messages starting with the header should be
// validated without parsing them. Otherwise it is zero.
func testScalarShape[TView protorecord.ValidatableMessage[TView]](t *testing.T, header []byte, recordsCount int) {
	validate := func(payload []byte, layout protorecord.FieldLayout, maximumDepth, linkTableSize int) (error, int) {
		region := mustNewRegion(payload)
		expectedErr := protorecord.ValidateMessageField[shapelessView[TView]](region, layout, maximumDepth, linkTableSize)
		elementsParsed = 0
		actualErr := protorecord.ValidateMessageField[parseCountingView[TView]](region, layout, maximumDepth, linkTableSize)
		if expectedErr == nil {
			require.NoError(t, actualErr, "payload %x layout %d", payload, layout)
		} else {
			require.EqualError(t, actualErr, expectedErr.Error(), "payload %x layout %d", payload, layout)
		}
		return expectedErr, elementsParsed
	}
	buildList := func(elements [][]byte, flags []bool) []byte {
		sizes := make([]int, 0, len(elements))
		for _, element := range elements {
			sizes = append(sizes, len(element))
		}
		return protorecord.AppendList(
			nil,
			sizes,
			func(i int) bool { return flags[i] },
			func(dst []byte, i int) []byte { return append(dst, elements[i]...) },
		)
	}

	// Lists of messages that solely consist of a scalar.
	validElements := [][]byte{{}}
	for _, payload := range scalarPayloads {
		element := slices.Concat(header, payload)
		list := buildList([][]byte{element, element}, []bool{false, false})
		if err, parsed := validate(list, protorecord.FieldLayoutListOfFlaggedElements, protorecord.DefaultMaximumDepth, 0); err == nil {
			validElements = append(validElements, element)
			if recordsCount > 0 {
				require.Equal(t, 0, parsed, "payload %x", payload)

				// Messages at the maximum nesting depth
				// should not need to be parsed either.
				err, parsed := validate(list, protorecord.FieldLayoutListOfFlaggedElements, recordsCount-1, 0)
				require.NoError(t, err)
				require.Equal(t, 0, parsed, "payload %x", payload)
				err, _ = validate(list, protorecord.FieldLayoutListOfFlaggedElements, recordsCount-2, 0)
				require.ErrorContains(t, err, "message exceeds maximum nesting depth")
			} else {
				require.Equal(t, 2, parsed, "payload %x", payload)
			}
		}

		// The maximum nesting depth should be respected.
		err, _ := validate(list, protorecord.FieldLayoutListOfFlaggedElements, -1, 0)
		require.EqualError(t, err, "element 0: message exceeds maximum nesting depth")
	}
	require.Greater(t, len(validElements), 1)

	// Lists of arbitrary elements, some of which are corrupted.
	r := rand.New(rand.NewPCG(1, 2))
	corrupt := func(b []byte) []byte {
		b = slices.Clone(b)
		for range 1 + r.IntN(2) {
			i := r.IntN(len(b) + 1)
			switch r.IntN(3) {
			case 0:
				b = slices.Insert(b, i, byte(r.Uint32()))
			case 1:
				if i < len(b) {
					b[i] ^= 1 << r.IntN(8)
				}
			case 2:
				if i < len(b) {
					b = slices.Delete(b, i, i+1)
				}
			}
		}
		return b
	}
	validCount, invalidCount := 0, 0
	for range 20000 {
		elements := make([][]byte, 0, 5)
		flags := make([]bool, 0, cap(elements))
		for range r.IntN(cap(elements) + 1) {
			element := validElements[r.IntN(len(validElements))]
			switch r.IntN(12) {
			case 0:
				element = corrupt(element)
			case 1:
				// Any combination of fields and layouts.
				element = nil
				for range 1 + r.IntN(4) {
					element = append(element, byte(r.IntN(16)))
				}
				element = append(element, scalarPayloads[r.IntN(len(scalarPayloads))]...)
			}
			elements = append(elements, element)
			flags = append(flags, r.IntN(20) == 0)
		}
		list := buildList(elements, flags)
		if r.IntN(10) == 0 {
			list = corrupt(list)
		}
		layout := protorecord.FieldLayoutListOfFlaggedElements
		if r.IntN(10) == 0 {
			layout = protorecord.FieldLayout(r.IntN(5))
		}
		if err, _ := validate(list, layout, r.IntN(12)-1, r.IntN(3)); err == nil {
			validCount++
		} else {
			invalidCount++
		}
	}
	require.Greater(t, validCount, 1000)
	require.Greater(t, invalidCount, 1000)
}

type stringNodeView = model_core_btree_pb.NodeView[wellknown.StringValueView, wellknown.EmptyView]

func TestScalarShape(t *testing.T) {
	type nodeView2 = model_core_btree_pb.NodeView[stringNodeView, wellknown.EmptyView]
	type nodeView4 = model_core_btree_pb.NodeView[model_core_btree_pb.NodeView[nodeView2, wellknown.EmptyView], wellknown.EmptyView]
	type nodeView7 = model_core_btree_pb.NodeView[model_core_btree_pb.NodeView[model_core_btree_pb.NodeView[nodeView4, wellknown.EmptyView], wellknown.EmptyView], wellknown.EmptyView]
	type nodeView8 = model_core_btree_pb.NodeView[nodeView7, wellknown.EmptyView]

	// Messages that only hold a single scalar of any type.
	t.Run("Bool", func(t *testing.T) { testScalarShape[wellknown.BoolValueView](t, []byte{0x04}, 1) })
	t.Run("Bytes", func(t *testing.T) { testScalarShape[wellknown.BytesValueView](t, []byte{0x04}, 1) })
	t.Run("Double", func(t *testing.T) { testScalarShape[wellknown.DoubleValueView](t, []byte{0x04}, 1) })
	t.Run("Float", func(t *testing.T) { testScalarShape[wellknown.FloatValueView](t, []byte{0x04}, 1) })
	t.Run("Int32", func(t *testing.T) { testScalarShape[wellknown.Int32ValueView](t, []byte{0x04}, 1) })
	t.Run("Int64", func(t *testing.T) { testScalarShape[wellknown.Int64ValueView](t, []byte{0x04}, 1) })
	t.Run("String", func(t *testing.T) { testScalarShape[wellknown.StringValueView](t, []byte{0x04}, 1) })
	t.Run("UInt32", func(t *testing.T) { testScalarShape[wellknown.UInt32ValueView](t, []byte{0x04}, 1) })
	t.Run("UInt64", func(t *testing.T) { testScalarShape[wellknown.UInt64ValueView](t, []byte{0x04}, 1) })
	t.Run("Enum", func(t *testing.T) { testScalarShape[testmessages_pb.SingleColorView](t, []byte{0x00, 0x0e}, 1) })

	// Nodes of B-trees whose leaves are such messages.
	t.Run("BoolNode", func(t *testing.T) {
		testScalarShape[model_core_btree_pb.NodeView[wellknown.BoolValueView, wellknown.EmptyView]](t, []byte{0x04, 0x04}, 2)
	})
	t.Run("EnumNode", func(t *testing.T) {
		testScalarShape[model_core_btree_pb.NodeView[testmessages_pb.SingleColorView, wellknown.EmptyView]](t, []byte{0x04, 0x00, 0x0e}, 2)
	})
	t.Run("StringNode", func(t *testing.T) { testScalarShape[stringNodeView](t, []byte{0x04, 0x04}, 2) })
	t.Run("UInt64Node", func(t *testing.T) {
		testScalarShape[model_core_btree_pb.NodeView[wellknown.UInt64ValueView, wellknown.StringValueView]](t, []byte{0x04, 0x04}, 2)
	})
	t.Run("NestedStringNode", func(t *testing.T) { testScalarShape[nodeView2](t, []byte{0x04, 0x04, 0x04}, 3) })
	t.Run("DeeplyNestedStringNode", func(t *testing.T) {
		testScalarShape[nodeView7](t, []byte{0x04, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04}, 8)
	})

	// Messages without a shape.
	t.Run("TooDeeplyNestedStringNode", func(t *testing.T) {
		testScalarShape[nodeView8](t, []byte{0x04, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04}, 0)
	})
	t.Run("Scalars", func(t *testing.T) { testScalarShape[testmessages_pb.ScalarsView](t, []byte{0x04}, 0) })
	t.Run("RepeatedScalar", func(t *testing.T) { testScalarShape[model_starlark_pb.ProviderSetView](t, []byte{0x04}, 0) })
	t.Run("List", func(t *testing.T) {
		testScalarShape[list_pb.ListView[stringNodeView]](t, []byte{0x04, 0x04, 0x04}, 0)
	})
	t.Run("FileContents", func(t *testing.T) { testScalarShape[model_filesystem_pb.FileContentsView](t, []byte{0x04}, 0) })
	t.Run("StarlarkValueNode", func(t *testing.T) { testScalarShape[model_starlark_pb.ValueListView](t, []byte{0x04, 0x10}, 0) })
}
