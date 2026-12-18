package starlark_test

import (
	"context"
	"testing"

	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	"bonanza.build/pkg/label"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

// countingObjectManager extends inMemoryObjectStore to count the number
// of objects that are created.
type countingObjectManager struct {
	inMemoryObjectStore
	createdObjects int
}

func (om *countingObjectManager) CaptureCreatedObject(ctx context.Context, createdObject model_core.CreatedObject[model_core.NoopReferenceMetadata]) (model_core.NoopReferenceMetadata, error) {
	om.createdObjects++
	return om.inMemoryObjectStore.CaptureCreatedObject(ctx, createdObject)
}

func TestEncodeValueShared(t *testing.T) {
	type leakCheckingMetadata = *model_core.LeakCheckingReferenceMetadata[model_core.NoopReferenceMetadata]
	type testStruct = model_starlark.Struct[object.LocalReference, leakCheckingMetadata]
	type testDepset = model_starlark.Depset[object.LocalReference, leakCheckingMetadata]

	thread := newTestThread(t)
	newStruct := func(fields map[string]any) *testStruct {
		return model_starlark.NewStructFromDict[object.LocalReference, leakCheckingMetadata](nil, fields)
	}

	// Every kind of composite value, referring to its child twice.
	// If both children are the same value, the number of paths
	// leading to the innermost value is exponential in the depth.
	kinds := map[string]func(t *testing.T, depth int, newChild func() eval.Value) eval.Value{
		"Struct": func(t *testing.T, depth int, newChild func() eval.Value) eval.Value {
			return newStruct(map[string]any{"a": newChild(), "b": newChild()})
		},
		"List": func(t *testing.T, depth int, newChild func() eval.Value) eval.Value {
			return eval.NewList([]eval.Value{newChild(), newChild()})
		},
		"Tuple": func(t *testing.T, depth int, newChild func() eval.Value) eval.Value {
			return eval.NewTuple([]eval.Value{newChild(), newChild()})
		},
		"Dict": func(t *testing.T, depth int, newChild func() eval.Value) eval.Value {
			d := eval.NewDict()
			require.NoError(t, d.SetKey(thread, eval.String("a"), newChild()))
			require.NoError(t, d.SetKey(thread, eval.String("b"), newChild()))
			return d
		},
		"Depset": func(t *testing.T, depth int, newChild func() eval.Value) eval.Value {
			newDepset := func() *testDepset {
				contents, err := model_starlark.NewDepsetContents[object.LocalReference, leakCheckingMetadata](
					thread,
					[]eval.Value{newChild()},
					nil,
					model_starlark_pb.Depset_DEFAULT,
				)
				require.NoError(t, err)
				return model_starlark.NewDepset(contents, func() []byte {
					return []byte{byte(depth)}
				})
			}
			return newStruct(map[string]any{"a": newDepset(), "b": newDepset()})
		},
		// Selects store their values inline, meaning that they
		// depend on the values surrounding them being shared.
		"Select": func(t *testing.T, depth int, newChild func() eval.Value) eval.Value {
			return eval.NewList([]eval.Value{
				model_starlark.NewSelect[object.LocalReference, leakCheckingMetadata](
					[]model_starlark.SelectGroup{
						model_starlark.NewSelectGroup(
							map[label.ResolvedLabel]eval.Value{
								util.Must(label.NewResolvedLabel("@@a+//:a")): newChild(),
							},
							newChild(),
							/* noMatchError = */ "",
						),
					},
					/* concatenationOperator = */ 0,
				),
			})
		},
		// The way in which rules_go refers to dependencies of
		// libraries that are recompiled as part of go_test().
		"GoArchive": func(t *testing.T, depth int, newChild func() eval.Value) eval.Value {
			return newStruct(map[string]any{
				"direct": eval.NewList([]eval.Value{newChild()}),
				"source": newStruct(map[string]any{
					"deps": eval.NewList([]eval.Value{newChild()}),
				}),
			})
		},
	}

	encode := func(t *testing.T, value eval.Value) (model_core.TopLevelMessage[model_starlark_pb.ValueView, object.LocalReference], *countingObjectManager) {
		base := &countingObjectManager{
			inMemoryObjectStore: inMemoryObjectStore{objects: map[object.LocalReference]*object.Contents{}},
		}
		objectManager := model_core.NewLeakCheckingObjectManager[object.LocalReference, model_core.NoopReferenceMetadata](base)
		options := &model_starlark.ValueEncodingOptions[object.LocalReference, leakCheckingMetadata]{
			Context:                  t.Context(),
			ObjectCreators:           model_starlark.NewValueCreators[leakCheckingMetadata](object.SHA256V1ReferenceFormat, model_encoding.NewChainedDeterministicBinaryEncoder(nil)),
			ObjectManager:            objectManager,
			ObjectChunkingParameters: util.Must(chunking.NewParameters(1024, 8*1024, object.SHA256V1ReferenceFormat)),
		}
		encoded, err := encodeValueView(model_starlark.EncodeValue[object.LocalReference, leakCheckingMetadata](thread, value, nil, model_starlark.NewValueEncodingContext(options)))
		require.NoError(t, err)
		require.Equal(t, 0, objectManager.GetCurrentValidMetadataCount(), objectManager.FormatLeaks())
		return encoded, base
	}

	for name, newParent := range kinds {
		t.Run(name, func(t *testing.T) {
			newLeaf := func() eval.Value {
				return eval.NewList([]eval.Value{eval.String("Hello")})
			}
			newSharedValue := func(depth int) eval.Value {
				value := newLeaf()
				for i := range depth {
					child := value
					value = newParent(t, i, func() eval.Value { return child })
				}
				return value
			}
			var newUnsharedValue func(depth int) eval.Value
			newUnsharedValue = func(depth int) eval.Value {
				if depth == 0 {
					return newLeaf()
				}
				return newParent(t, depth-1, func() eval.Value { return newUnsharedValue(depth - 1) })
			}

			t.Run("SameEncoding", func(t *testing.T) {
				// Whether children are the same value or
				// merely equal should not have any effect
				// on what is stored.
				unshared, unsharedManager := encode(t, newUnsharedValue(10))
				shared, sharedManager := encode(t, newSharedValue(10))
				require.Less(t, sharedManager.createdObjects, unsharedManager.createdObjects)
				require.NotEmpty(t, sharedManager.objects)
				require.True(t, model_core.ViewsEqual(unshared.Decay(), shared.Decay()))
				require.Equal(t, unsharedManager.objects, sharedManager.objects)
			})

			t.Run("LinearTime", func(t *testing.T) {
				// Without reuse this would take at least
				// 2^200 steps.
				_, om := encode(t, newSharedValue(200))
				require.Less(t, om.createdObjects, 5000)
			})
		})
	}

	t.Run("Mutation", func(t *testing.T) {
		// Lists may be mutated between passes. Encoded values
		// should therefore not be reused across contexts.
		list := eval.NewList([]eval.Value{eval.String("before")})
		value := eval.NewTuple([]eval.Value{list, list, list})
		objectManager := &countingObjectManager{
			inMemoryObjectStore: inMemoryObjectStore{objects: map[object.LocalReference]*object.Contents{}},
		}
		options := &model_starlark.ValueEncodingOptions[object.LocalReference, model_core.NoopReferenceMetadata]{
			Context:                  t.Context(),
			ObjectCreators:           model_starlark.NewValueCreators[model_core.NoopReferenceMetadata](object.SHA256V1ReferenceFormat, model_encoding.NewChainedDeterministicBinaryEncoder(nil)),
			ObjectManager:            objectManager,
			ObjectChunkingParameters: util.Must(chunking.NewParameters(1024, 8*1024, object.SHA256V1ReferenceFormat)),
		}
		_, err := encodeValueView(model_starlark.EncodeValue(thread, value, nil, model_starlark.NewValueEncodingContext(options)))
		require.NoError(t, err)
		require.NoError(t, list.Append(thread, eval.String("after")))
		mutated, err := encodeValueView(model_starlark.EncodeValue(thread, value, nil, model_starlark.NewValueEncodingContext(options)))
		require.NoError(t, err)

		newList := eval.NewList([]eval.Value{eval.String("before"), eval.String("after")})
		expected, err := encodeValueView(model_starlark.EncodeValue(thread, eval.NewTuple([]eval.Value{newList, newList, newList}), nil, model_starlark.NewValueEncodingContext(options)))
		require.NoError(t, err)
		protorecordtest.RequireEqual(t, expected.Message, mutated.Message)
	})

	t.Run("Recursive", func(t *testing.T) {
		// Cycles should still be reported if values are shared.
		list := eval.NewList(nil)
		require.NoError(t, list.Append(thread, eval.NewTuple([]eval.Value{list})))
		objectManager := &countingObjectManager{}
		_, err := model_starlark.EncodeValue(thread, list, nil, model_starlark.NewValueEncodingContext(&model_starlark.ValueEncodingOptions[object.LocalReference, model_core.NoopReferenceMetadata]{
			Context:                  t.Context(),
			ObjectCreators:           model_starlark.NewValueCreators[model_core.NoopReferenceMetadata](object.SHA256V1ReferenceFormat, model_encoding.NewChainedDeterministicBinaryEncoder(nil)),
			ObjectManager:            objectManager,
			ObjectChunkingParameters: util.Must(chunking.NewParameters(1024, 8*1024, object.SHA256V1ReferenceFormat)),
		}))
		require.ErrorContains(t, err, "value is defined recursively")
	})
}
