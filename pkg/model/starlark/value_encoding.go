package starlark

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/bits"
	"slices"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	pg_label "bonanza.build/pkg/label"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/core/spill"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"
)

// ValueEncodingOptionsKey is the key under which ValueEncodingOptions
// can be stored in the thread local variables of a Starlark thread.
//
// Calling into rules or repository rules causes new targets and
// repositories to be registered. These are immediately converted to
// Protobuf messages, which is why in those contexts the
// ValueEncodingOptions must be available.
const ValueEncodingOptionsKey = "value_encoding_options"

// ValueCreators contains MessageObjectCreators that can be used to
// create the objects in which parts of Starlark values are stored. It
// is the counterpart of ValueReaders.
type ValueCreators[TMetadata model_core.ReferenceMetadata] struct {
	CompiledProgram          model_core.DeterministicMessageObjectCreator[TMetadata, model_starlark_pb.CompiledProgramView]
	CompiledProgramFunctions model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_starlark_pb.CompiledProgram_FunctionNodeView]]
	Dict                     model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_starlark_pb.Dict_EntryNodeView]]
	List                     model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_starlark_pb.ValueListView]]
	MacroExpansionContext    model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_starlark_pb.MacroExpansionContextListView]]
	MacroInstance            model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_starlark_pb.MacroExpansionContext_Definition_MacroInstanceNodeView]]
	PackageGroupPackage      model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_starlark_pb.PackageGroup_PackageNodeView]]
	PackageGroupSubpackages  model_core.DeterministicMessageObjectCreator[TMetadata, model_starlark_pb.PackageGroup_SubpackagesView]
	StringList               model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_starlark_pb.TestSuite_TestNodeView]]
}

// NewValueCreators creates ValueCreators that create objects using the
// provided encoder.
func NewValueCreators[TMetadata model_core.ReferenceMetadata](referenceFormat object.ReferenceFormat, encoder model_encoding.DeterministicBinaryEncoder) *ValueCreators[TMetadata] {
	return &ValueCreators[TMetadata]{
		CompiledProgram:          model_core.NewDeterministicMessageObjectCreator[TMetadata, model_starlark_pb.CompiledProgramView](referenceFormat, encoder),
		CompiledProgramFunctions: model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_starlark_pb.CompiledProgram_FunctionNodeView]](referenceFormat, encoder),
		Dict:                     model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_starlark_pb.Dict_EntryNodeView]](referenceFormat, encoder),
		List:                     model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_starlark_pb.ValueListView]](referenceFormat, encoder),
		MacroExpansionContext:    model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_starlark_pb.MacroExpansionContextListView]](referenceFormat, encoder),
		MacroInstance:            model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_starlark_pb.MacroExpansionContext_Definition_MacroInstanceNodeView]](referenceFormat, encoder),
		PackageGroupPackage:      model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_starlark_pb.PackageGroup_PackageNodeView]](referenceFormat, encoder),
		PackageGroupSubpackages:  model_core.NewDeterministicMessageObjectCreator[TMetadata, model_starlark_pb.PackageGroup_SubpackagesView](referenceFormat, encoder),
		StringList:               model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_starlark_pb.TestSuite_TestNodeView]](referenceFormat, encoder),
	}
}

// ValueEncodingOptions contains parameters that always need to be
// passed along when recursively encoding Starlark value objects.
type ValueEncodingOptions[TReference any, TMetadata model_core.ReferenceMetadata] struct {
	CurrentFilename *pg_label.CanonicalLabel

	// Options to use when storing Starlark values in separate objects.
	Context                  context.Context
	ObjectCreators           *ValueCreators[TMetadata]
	ObjectManager            model_core.ObjectManager[TReference, TMetadata]
	ObjectChunkingParameters chunking.Parameters

	// Strings that are larger than the minimum object size are
	// stored in the same way as file contents, using the provided
	// parameters.
	FileCreationParameters *model_filesystem.FileCreationParameters
}

// ValueEncodingContext holds the state of a single pass of encoding
// Starlark values. Values that are encoded using the same context and
// refer to each other's contents only need to be encoded a limited
// number of times.
//
// Contexts must not be reused after control has been returned to
// Starlark code. Values are identified by their address, and may have
// been mutated in the meantime.
type ValueEncodingContext[TReference any, TMetadata model_core.ReferenceMetadata] struct {
	options *ValueEncodingOptions[TReference, TMetadata]

	// Mutable composite values and functions that are currently
	// being encoded, which is used to detect cycles.
	path []eval.Value

	// Composite values that have already been encoded.
	sharedValues map[any]sharedValue[TReference]
}

// NewValueEncodingContext creates a context for encoding one or more
// Starlark values.
func NewValueEncodingContext[TReference any, TMetadata model_core.ReferenceMetadata](options *ValueEncodingOptions[TReference, TMetadata]) *ValueEncodingContext[TReference, TMetadata] {
	return &ValueEncodingContext[TReference, TMetadata]{
		options: options,
	}
}

// enter a value that may refer to itself, failing if the value is
// already being encoded. If successful, it must be followed by a call to
// leave().
func (ec *ValueEncodingContext[TReference, TMetadata]) enter(value eval.Value) error {
	for _, v := range ec.path {
		if v == value {
			return errors.New("value is defined recursively")
		}
	}
	ec.path = append(ec.path, value)
	return nil
}

// leave the value that was provided to the last call to enter().
func (ec *ValueEncodingContext[TReference, TMetadata]) leave() {
	ec.path = ec.path[:len(ec.path)-1]
}

// sharedValue keeps track of a composite value that has been encoded at
// least once using the same ValueEncodingContext.
type sharedValue[TReference any] struct {
	// The encoded value. Only set if the value has been encoded at
	// least twice.
	encoded model_core.TopLevelMessage[model_starlark_pb.ValueView, object.LocalReference]
	// The same outgoing references as the ones of the encoded value,
	// but in a form that can be captured once more.
	outgoingReferences object.OutgoingReferencesList[TReference]
}

// newSharedValue converts an encoded value to a form that allows it to
// be copied into other messages any number of times.
func newSharedValue[TReference any, TMetadata model_core.ReferenceMetadata](value EncodedValue[TMetadata], options *ValueEncodingOptions[TReference, TMetadata]) sharedValue[TReference] {
	encoded, metadata := model_core.SortAndSetReferences(value)
	outgoingReferences := make(object.OutgoingReferencesList[TReference], 0, len(metadata))
	for i, m := range metadata {
		outgoingReferences = append(
			outgoingReferences,
			options.ObjectManager.ReferenceObject(model_core.MetadataEntry[TMetadata]{
				LocalReference: encoded.OutgoingReferences.GetOutgoingReference(i),
				Metadata:       m,
			}),
		)
	}
	return sharedValue[TReference]{
		encoded:            encoded,
		outgoingReferences: outgoingReferences,
	}
}

// copySharedValue creates a copy of a value that was encoded
// previously.
func copySharedValue[TReference any, TMetadata model_core.ReferenceMetadata](value sharedValue[TReference], options *ValueEncodingOptions[TReference, TMetadata]) EncodedValue[TMetadata] {
	patcher := model_core.NewReferencePatcher[TMetadata]()
	return model_core.NewPatchedMessage(
		model_core.EmbedView(
			patcher,
			value.encoded.Decay(),
			model_core.NewExistingObjectMetadataCreator(value.outgoingReferences, options.ObjectManager),
		),
		patcher,
	)
}

// encodeSharedValue encodes a value that may contain arbitrary other
// values by calling into a provided function, reusing the results of
// previous calls for the same value. The key must identify the value by
// its address.
//
// Values may refer to the same value repeatedly. As this can happen at
// every level, naively traversing a value may take time that is
// exponential in its depth. Implementations of EncodeValue() should
// therefore call this function if they store the values they contain in
// B-trees, as these ensure that the size of the encoded value is
// bounded.
func (ec *ValueEncodingContext[TReference, TMetadata]) encodeSharedValue(key any, encode func() (EncodedValue[TMetadata], error)) (EncodedValue[TMetadata], error) {
	shared, seen := ec.sharedValues[key]
	if shared.encoded.IsSet() {
		return copySharedValue(shared, ec.options), nil
	}
	encodedValue, err := encode()
	if err != nil {
		return EncodedValue[TMetadata]{}, err
	}
	if seen {
		// Only retain the encoded value the second time it is
		// encountered. This prevents the need for marshaling
		// values that are only referenced once.
		shared = newSharedValue(encodedValue, ec.options)
		encodedValue = copySharedValue(shared, ec.options)
	}
	if ec.sharedValues == nil {
		ec.sharedValues = map[any]sharedValue[TReference]{}
	}
	ec.sharedValues[key] = shared
	return encodedValue, nil
}

// addListElementCounts adds the number of elements contained in two
// parts of a list, clamping the result to the maximum value.
func addListElementCounts(a, b uint64) uint64 {
	sum, carryOut := bits.Add64(a, b, 0)
	if carryOut > 0 {
		return math.MaxUint64
	}
	return sum
}

// ValueListSummarizer is the summarizer of B-trees of type ValueList,
// whose parent nodes hold the number of leaves contained in them.
type ValueListSummarizer struct{}

var _ btree.Summarizer[model_starlark_pb.ValueView, model_starlark_pb.ValueListSummaryView, uint64] = ValueListSummarizer{}

// Combine the number of leaves contained in the children of a parent
// node.
func (ValueListSummarizer) Combine(children []uint64) (uint64, error) {
	count := uint64(0)
	for _, child := range children {
		count = addListElementCounts(count, child)
	}
	return count, nil
}

// Build the summary of a parent node.
func (ValueListSummarizer) Build(count uint64) protorecord.Built[model_starlark_pb.ValueListSummaryView] {
	return (&model_starlark_pb.ValueListSummaryBuilder{}).SetCount(count).Build()
}

// LeafFromView returns the summary of a leaf, which is always one.
func (ValueListSummarizer) LeafFromView(model_starlark_pb.ValueView) (uint64, error) {
	return 1, nil
}

// ParentFromView returns the number of leaves contained in a parent
// node.
func (ValueListSummarizer) ParentFromView(summary model_starlark_pb.ValueListSummaryView) (uint64, error) {
	return summary.GetCount(), nil
}

// ListElement is an element of a Starlark list that is under
// construction, as created by NewListBuilder().
type ListElement = btree.Node[model_starlark_pb.ValueView, model_starlark_pb.ValueListSummaryView, uint64]

// NewListElementLeaf creates a leaf element of a Starlark list under
// construction, containing a single encoded value.
func NewListElementLeaf(value protorecord.Built[model_starlark_pb.ValueView]) ListElement {
	return btree.NewLeaf[model_starlark_pb.ValueView, model_starlark_pb.ValueListSummaryView](value, uint64(1))
}

// newListElementFromProto creates an element of a Starlark list under
// construction from an existing ValueList message that is backed by
// storage, copying it as is.
func newListElementFromProto[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](element model_core.Message[model_starlark_pb.ValueListView, TReference], options *ValueEncodingOptions[TReference, TMetadata]) (model_core.PatchedMessage[ListElement, TMetadata], error) {
	return btree.NewNodeFromView(ValueListSummarizer{}, element, options.ObjectManager)
}

// btreeOptions returns the options that are needed to construct B-trees
// that are stored next to encoded Starlark values.
func (o *ValueEncodingOptions[TReference, TMetadata]) btreeOptions() btree.Options[TMetadata] {
	return btree.Options[TMetadata]{
		Capturer:           o.ObjectManager,
		ChunkingParameters: o.ObjectChunkingParameters,
	}
}

// spillOptions returns the options that are needed to construct
// messages containing Spillable fields that are stored next to encoded
// Starlark values.
func (o *ValueEncodingOptions[TReference, TMetadata]) spillOptions() spill.Options[TMetadata] {
	return spill.Options[TMetadata]{
		Capturer:         o.ObjectManager,
		MinimumSizeBytes: o.ObjectChunkingParameters.GetMinimumSizeBytes(),
	}
}

// NewListBuilder creates a B-tree builder for writing Starlark lists to
// storage.
func NewListBuilder[TReference any, TMetadata model_core.ReferenceMetadata](options *ValueEncodingOptions[TReference, TMetadata]) btree.Builder[model_starlark_pb.ValueView, model_starlark_pb.ValueListSummaryView, uint64, TMetadata] {
	return btree.NewBuilder(options.Context, options.btreeOptions(), options.ObjectCreators.List, btree.Summarizer[model_starlark_pb.ValueView, model_starlark_pb.ValueListSummaryView, uint64](ValueListSummarizer{}))
}

// BuildListElements combines the elements of a Starlark list under
// construction into a list, so that they can be stored in a repeated
// field of type ValueList.
func BuildListElements(elements []ListElement) protorecord.Built[protorecord.RepeatedMessage[model_starlark_pb.ValueListView]] {
	built := make([]protorecord.Built[model_starlark_pb.ValueListView], 0, len(elements))
	for _, element := range elements {
		built = append(built, element.Built)
	}
	return protorecord.BuildRepeatedMessage(built...)
}

// EncodedValue is the result of encoding a Starlark value. It contains
// a Value message that has been built, which can be stored in fields of
// messages under construction.
type EncodedValue[TMetadata model_core.ReferenceMetadata] = model_core.PatchedMessage[protorecord.Built[model_starlark_pb.ValueView], TMetadata]

// newEncodedValue creates an EncodedValue from a builder of a Value
// message.
func newEncodedValue[TMetadata model_core.ReferenceMetadata](value *model_starlark_pb.ValueBuilder, patcher *model_core.ReferencePatcher[TMetadata]) EncodedValue[TMetadata] {
	return model_core.NewPatchedMessage(value.Build(), patcher)
}

// newSimpleEncodedValue creates an EncodedValue from a builder of a
// Value message that does not contain any references.
func newSimpleEncodedValue[TMetadata model_core.ReferenceMetadata](value *model_starlark_pb.ValueBuilder) EncodedValue[TMetadata] {
	return newEncodedValue(value, model_core.NewReferencePatcher[TMetadata]())
}

// EncodableValue is implemented by Starlark value types in this package
// that can be converted to a Protobuf message. This includes values
// that are backed by storage, which encode by returning their original
// message.
type EncodableValue[TReference any, TMetadata model_core.ReferenceMetadata] interface {
	// EncodeValue encodes the value. currentIdentifier is set if the
	// value is being assigned to a global, which is needed by values
	// that track their own name, such as rules and providers.
	EncodeValue(thread *eval.Thread, currentIdentifier *pg_label.CanonicalStarlarkIdentifier, ec *ValueEncodingContext[TReference, TMetadata]) (EncodedValue[TMetadata], error)
}

// EncodeValue converts a Starlark value to a Protobuf message, so that
// it can be written to storage.
func EncodeValue[TReference any, TMetadata model_core.ReferenceMetadata](thread *eval.Thread, value eval.Value, currentIdentifier *pg_label.CanonicalStarlarkIdentifier, ec *ValueEncodingContext[TReference, TMetadata]) (EncodedValue[TMetadata], error) {
	if encodableValue, ok := value.(EncodableValue[TReference, TMetadata]); ok {
		return encodableValue.EncodeValue(thread, currentIdentifier, ec)
	}

	switch value.(type) {
	case eval.List, eval.Dict, eval.Set:
		if err := ec.enter(value); err != nil {
			return EncodedValue[TMetadata]{}, err
		}
		defer ec.leave()
	}

	switch typedValue := value.(type) {
	case eval.NoneType:
		return newSimpleEncodedValue[TMetadata]((&model_starlark_pb.ValueBuilder{}).SetNone((&wellknown.EmptyBuilder{}).Build())), nil
	case eval.Bool:
		return newSimpleEncodedValue[TMetadata]((&model_starlark_pb.ValueBuilder{}).SetBool(bool(typedValue))), nil
	case eval.Int:
		return newSimpleEncodedValue[TMetadata]((&model_starlark_pb.ValueBuilder{}).SetInt(EncodeInt(typedValue.BigInt()))), nil
	case eval.String:
		return encodeString(string(typedValue), ec.options)
	case *eval.LargeString:
		return encodeLargeString(thread, typedValue, ec)
	case *eval.Builtin:
		if typedValue.Receiver() != nil {
			// Builtins are encoded by name, meaning the
			// receiver of methods would get lost.
			return EncodedValue[TMetadata]{}, fmt.Errorf("method %s of %s value cannot be encoded", typedValue.Name(), typedValue.Receiver().Type())
		}
		return newSimpleEncodedValue[TMetadata]((&model_starlark_pb.ValueBuilder{}).SetBuiltin(typedValue.Name())), nil
	case eval.Function:
		return encodeFunctionValue(thread, typedValue, ec)
	case eval.List:
		return ec.encodeSharedValue(value, func() (EncodedValue[TMetadata], error) {
			elements, err := encodeIterable(thread, typedValue, ec)
			if err != nil {
				return EncodedValue[TMetadata]{}, err
			}
			list := (&list_pb.ListBuilder[model_starlark_pb.ValueListView]{}).SetElements(BuildListElements(elements.Message))
			return newEncodedValue((&model_starlark_pb.ValueBuilder{}).SetList(list.Build()), elements.Patcher), nil
		})
	case eval.Set:
		return ec.encodeSharedValue(value, func() (EncodedValue[TMetadata], error) {
			elements, err := encodeIterable(thread, typedValue, ec)
			if err != nil {
				return EncodedValue[TMetadata]{}, err
			}
			set := (&list_pb.ListBuilder[model_starlark_pb.ValueListView]{}).SetElements(BuildListElements(elements.Message))
			return newEncodedValue((&model_starlark_pb.ValueBuilder{}).SetSet(set.Build()), elements.Patcher), nil
		})
	case eval.Tuple:
		return ec.encodeSharedValue(eval.GetTupleIdentity(typedValue), func() (EncodedValue[TMetadata], error) {
			elements, err := encodeIterable(thread, typedValue, ec)
			if err != nil {
				return EncodedValue[TMetadata]{}, err
			}
			tuple := (&list_pb.ListBuilder[model_starlark_pb.ValueListView]{}).SetElements(BuildListElements(elements.Message))
			return newEncodedValue((&model_starlark_pb.ValueBuilder{}).SetTuple(tuple.Build()), elements.Patcher), nil
		})
	case eval.Dict:
		return ec.encodeSharedValue(value, func() (EncodedValue[TMetadata], error) {
			return encodeDict(thread, typedValue, ec)
		})
	case nil:
		return EncodedValue[TMetadata]{}, errors.New("no value provided")
	default:
		return EncodedValue[TMetadata]{}, fmt.Errorf("value of type %s cannot be encoded", value.Type())
	}
}

// EncodeStructFields encodes a set of named values to a Struct.Fields
// message, such as the attributes of a module extension tag or repo.
func EncodeStructFields[TReference any, TMetadata model_core.ReferenceMetadata](thread *eval.Thread, fields map[string]eval.Value, options *ValueEncodingOptions[TReference, TMetadata]) (model_core.PatchedMessage[*model_starlark_pb.Struct_FieldsBuilder, TMetadata], error) {
	keys := slices.Sorted(maps.Keys(fields))
	values, err := EncodeListElements(thread, func(yield func(eval.Value) bool) {
		for _, key := range keys {
			if !yield(fields[key]) {
				return
			}
		}
	}, NewValueEncodingContext(options))
	if err != nil {
		return model_core.PatchedMessage[*model_starlark_pb.Struct_FieldsBuilder, TMetadata]{}, err
	}
	structFields := (&model_starlark_pb.Struct_FieldsBuilder{}).
		SetKeys(protorecord.BuildRepeatedString(keys...)).
		SetValues(BuildListElements(values.Message))
	return model_core.NewPatchedMessage(structFields, values.Patcher), nil
}

// encodeIterable encodes the elements of an iterable value, such as a
// list, set or tuple, to a B-tree of Protobuf messages.
func encodeIterable[TReference any, TMetadata model_core.ReferenceMetadata](thread *eval.Thread, iterable eval.Iterable, ec *ValueEncodingContext[TReference, TMetadata]) (model_core.PatchedMessage[[]ListElement, TMetadata], error) {
	var errIter error
	elements, err := EncodeListElements(thread, iterable.Iterate(thread, &errIter), ec)
	if err != nil {
		return model_core.PatchedMessage[[]ListElement, TMetadata]{}, err
	}
	if errIter != nil {
		elements.Discard()
		return model_core.PatchedMessage[[]ListElement, TMetadata]{}, errIter
	}
	return elements, nil
}

// EncodeListElements encodes a sequence of values to a B-tree of
// Protobuf messages.
func EncodeListElements[TReference any, TMetadata model_core.ReferenceMetadata](thread *eval.Thread, values func(func(eval.Value) bool), ec *ValueEncodingContext[TReference, TMetadata]) (model_core.PatchedMessage[[]ListElement, TMetadata], error) {
	listBuilder := NewListBuilder[TReference, TMetadata](ec.options)
	defer listBuilder.Discard()

	i := 0
	var errEncode error
	for value := range values {
		encodedValue, err := EncodeValue(thread, value, nil, ec)
		if err != nil {
			errEncode = fmt.Errorf("at index %d: %w", i, err)
			break
		}
		if err := listBuilder.PushChild(model_core.NewPatchedMessage(
			NewListElementLeaf(encodedValue.Message),
			encodedValue.Patcher,
		)); err != nil {
			errEncode = err
			break
		}
		i++
	}
	if errEncode != nil {
		return model_core.PatchedMessage[[]ListElement, TMetadata]{}, errEncode
	}
	return listBuilder.FinalizeList()
}

// encodeDict encodes a dict to a B-tree of Protobuf messages,
// preserving insertion order.
func encodeDict[TReference any, TMetadata model_core.ReferenceMetadata](thread *eval.Thread, d eval.Dict, ec *ValueEncodingContext[TReference, TMetadata]) (EncodedValue[TMetadata], error) {
	treeBuilder := btree.NewBuilder(
		ec.options.Context,
		ec.options.btreeOptions(),
		ec.options.ObjectCreators.Dict,
		btree.Summarizer[model_starlark_pb.Dict_EntryView, wellknown.EmptyView, struct{}](btree.NoSummarizer[model_starlark_pb.Dict_EntryView]{}),
	)
	defer treeBuilder.Discard()

	var errIter error
	for key, value := range d.Items(thread, &errIter) {
		encodedKey, err := EncodeValue(thread, key, nil, ec)
		if err != nil {
			return EncodedValue[TMetadata]{}, fmt.Errorf("in key: %w", err)
		}
		encodedValue, err := EncodeValue(thread, value, nil, ec)
		if err != nil {
			encodedKey.Discard()
			return EncodedValue[TMetadata]{}, fmt.Errorf("in value: %w", err)
		}
		encodedKey.Patcher.Merge(encodedValue.Patcher)
		if err := treeBuilder.PushLeaf(
			model_core.NewPatchedMessage(
				(&model_starlark_pb.Dict_EntryBuilder{}).
					SetKey(encodedKey.Message).
					SetValue(encodedValue.Message).
					Build(),
				encodedKey.Patcher,
			),
			struct{}{},
		); err != nil {
			return EncodedValue[TMetadata]{}, err
		}
	}
	if errIter != nil {
		return EncodedValue[TMetadata]{}, errIter
	}
	entries, err := treeBuilder.FinalizeList()
	if err != nil {
		return EncodedValue[TMetadata]{}, err
	}
	dict := (&model_starlark_pb.DictBuilder{}).SetEntries(btree.BuildAll(entries.Message))
	return newEncodedValue((&model_starlark_pb.ValueBuilder{}).SetDict(dict.Build()), entries.Patcher), nil
}
