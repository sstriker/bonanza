package evaluation_test

import (
	"encoding/binary"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	messagetype_pb "bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestHoistedKeys(t *testing.T) {
	newClass := func(keyReferenceType model_evaluation_pb.KeyReferenceType, keyReferences ...uint64) *model_evaluation_pb.HoistedKeys_ClassBuilder {
		return (&model_evaluation_pb.HoistedKeys_ClassBuilder{}).
			SetKeyReferenceType(keyReferenceType).
			SetKeyReferences(protorecord.BuildRepeatedInt(keyReferences...))
	}
	newView := func(classes ...*model_evaluation_pb.HoistedKeys_ClassBuilder) model_evaluation_pb.HoistedKeysView {
		var built []protorecord.Built[model_evaluation_pb.HoistedKeys_ClassView]
		for _, class := range classes {
			built = append(built, class.Build())
		}
		return protorecord.ToView(
			(&model_evaluation_pb.HoistedKeysBuilder{}).
				SetClasses(protorecord.BuildRepeatedMessage(built...)).
				Build(),
		)
	}

	t.Run("Success", func(t *testing.T) {
		// The order of references, duplicates and empty lists
		// should not affect the resulting message.
		hoistedKeys := model_evaluation.NewHoistedKeys(map[model_evaluation_pb.KeyReferenceType][]uint64{
			model_evaluation_pb.KeyReferenceType_KEY:        {},
			model_evaluation_pb.KeyReferenceType_KEY_TYPE:   {7},
			model_evaluation_pb.KeyReferenceType_ERASED_KEY: {1 << 63, 3, 5, 3},
		})
		view := protorecord.ToView(hoistedKeys.ToBuilder().Build())
		require.Equal(
			t,
			newView(
				newClass(model_evaluation_pb.KeyReferenceType_ERASED_KEY, 3, 5, 1<<63),
				newClass(model_evaluation_pb.KeyReferenceType_KEY_TYPE, 7),
			).Raw(),
			view.Raw(),
		)

		parsed, err := model_evaluation.NewHoistedKeysFromView(view)
		require.NoError(t, err)
		require.Equal(t, hoistedKeys, parsed)

		type reference struct {
			keyReferenceType model_evaluation_pb.KeyReferenceType
			keyReference     uint64
		}
		var references []reference
		for keyReferenceType, keyReference := range parsed.All() {
			references = append(references, reference{keyReferenceType, keyReference})
		}
		require.Equal(t, []reference{
			{model_evaluation_pb.KeyReferenceType_ERASED_KEY, 3},
			{model_evaluation_pb.KeyReferenceType_ERASED_KEY, 5},
			{model_evaluation_pb.KeyReferenceType_ERASED_KEY, 1 << 63},
			{model_evaluation_pb.KeyReferenceType_KEY_TYPE, 7},
		}, references)

		// References should only match ones of the same type.
		require.False(t, parsed.HasType(model_evaluation_pb.KeyReferenceType_KEY))
		require.True(t, parsed.HasType(model_evaluation_pb.KeyReferenceType_ERASED_KEY))
		require.True(t, parsed.HasType(model_evaluation_pb.KeyReferenceType_KEY_TYPE))
		require.True(t, parsed.Contains(model_evaluation_pb.KeyReferenceType_ERASED_KEY, 3))
		require.True(t, parsed.Contains(model_evaluation_pb.KeyReferenceType_ERASED_KEY, 1<<63))
		require.False(t, parsed.Contains(model_evaluation_pb.KeyReferenceType_ERASED_KEY, 4))
		require.False(t, parsed.Contains(model_evaluation_pb.KeyReferenceType_ERASED_KEY, 7))
		require.False(t, parsed.Contains(model_evaluation_pb.KeyReferenceType_KEY, 3))
		require.True(t, parsed.Contains(model_evaluation_pb.KeyReferenceType_KEY_TYPE, 7))
	})

	t.Run("Empty", func(t *testing.T) {
		parsed, err := model_evaluation.NewHoistedKeysFromView(newView())
		require.NoError(t, err)
		require.Equal(t, model_evaluation.NewHoistedKeys(nil), parsed)
		require.False(t, parsed.Contains(model_evaluation_pb.KeyReferenceType_KEY, 0))
	})

	for name, testCase := range map[string]struct {
		classes []*model_evaluation_pb.HoistedKeys_ClassBuilder
		message string
	}{
		"UnknownType": {
			classes: []*model_evaluation_pb.HoistedKeys_ClassBuilder{newClass(123, 1)},
			message: "Class at index 0 has unknown key reference type 123",
		},
		"DuplicateType": {
			classes: []*model_evaluation_pb.HoistedKeys_ClassBuilder{
				newClass(model_evaluation_pb.KeyReferenceType_KEY, 1),
				newClass(model_evaluation_pb.KeyReferenceType_KEY, 2),
			},
			message: "Key reference type of class at index 1 is not higher than the one before it",
		},
		"NoReferences": {
			classes: []*model_evaluation_pb.HoistedKeys_ClassBuilder{newClass(model_evaluation_pb.KeyReferenceType_KEY_TYPE)},
			message: "Class at index 0 does not contain any key references",
		},
		"UnsortedReferences": {
			classes: []*model_evaluation_pb.HoistedKeys_ClassBuilder{newClass(model_evaluation_pb.KeyReferenceType_KEY, 1, 3, 2)},
			message: "Key reference at index 2 of class at index 0 is not higher than the one before it",
		},
		"DuplicateReferences": {
			classes: []*model_evaluation_pb.HoistedKeys_ClassBuilder{newClass(model_evaluation_pb.KeyReferenceType_KEY, 1, 1)},
			message: "Key reference at index 1 of class at index 0 is not higher than the one before it",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := model_evaluation.NewHoistedKeysFromView(newView(testCase.classes...))
			testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, testCase.message), err)
		})
	}
}

func TestHoistedKeysWithKeyTypes(t *testing.T) {
	keyTypes := []messagetype_pb.TypeView{
		protorecord.ToView((model_core_pb.AnyView{}).Type()),
		protorecord.ToView((model_core_pb.OpaqueView{}).Type()),
	}
	keyTypeReference1 := uint64(util.Must(model_evaluation.NewKeyTypeReference(keyTypes[0], object.SHA256V1ReferenceFormat)))
	keyTypeReference2 := uint64(util.Must(model_evaluation.NewKeyTypeReference(keyTypes[1], object.SHA256V1ReferenceFormat)))
	expected := model_evaluation.NewHoistedKeys(map[model_evaluation_pb.KeyReferenceType][]uint64{
		model_evaluation_pb.KeyReferenceType_KEY:      {5},
		model_evaluation_pb.KeyReferenceType_KEY_TYPE: {7, keyTypeReference1, keyTypeReference2},
	})

	// The result should not depend on which of the types were already
	// part of the set. The original set should not be altered.
	for name, existingKeyTypeReferences := range map[string][]uint64{
		"None": {7},
		"Some": {7, keyTypeReference2},
		"All":  {7, keyTypeReference2, keyTypeReference1},
	} {
		t.Run(name, func(t *testing.T) {
			newOriginal := func() *model_evaluation.HoistedKeys {
				return model_evaluation.NewHoistedKeys(map[model_evaluation_pb.KeyReferenceType][]uint64{
					model_evaluation_pb.KeyReferenceType_KEY:      {5},
					model_evaluation_pb.KeyReferenceType_KEY_TYPE: existingKeyTypeReferences,
				})
			}
			original := newOriginal()
			extended, err := original.WithKeyTypes(keyTypes, object.SHA256V1ReferenceFormat)
			require.NoError(t, err)
			require.Equal(t, expected, extended)
			require.Equal(t, newOriginal(), original)
		})
	}

	t.Run("Empty", func(t *testing.T) {
		extended, err := model_evaluation.NewHoistedKeys(nil).WithKeyTypes(nil, object.SHA256V1ReferenceFormat)
		require.NoError(t, err)
		require.Equal(t, model_evaluation.NewHoistedKeys(nil), extended)
	})

	t.Run("NoSet", func(t *testing.T) {
		// If no set is present, all keys are hoisted. Creating
		// one would cause all other keys to be nested.
		extended, err := (*model_evaluation.HoistedKeys)(nil).WithKeyTypes(keyTypes, object.SHA256V1ReferenceFormat)
		require.NoError(t, err)
		require.Nil(t, extended)
	})
}

func TestHoistedKeysContainsKey(t *testing.T) {
	// Create two keys that only differ in the object to which they
	// refer. They should only be considered to be the same if they
	// are not identified by their own reference.
	referenceFormat := object.SHA256V1ReferenceFormat
	newKey := func(hash string) model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference] {
		key, _ := model_core.SortAndSetReferences(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.NoopReferenceMetadata]) protorecord.Built[model_core_pb.TopLevelAnyView] {
			return model_core.NewTopLevelAny(
				(model_core_pb.AnyView{}).Type(),
				(&model_core_pb.AnyBuilder{}).
					SetReferences(protorecord.BuildRepeatedLink(
						patcher.AddReference(model_core.MetadataEntry[model_core.NoopReferenceMetadata]{
							LocalReference: object.MustNewSHA256V1LocalReference(hash, 100, 0, 0, 0),
						}),
					)),
			)
		}))
		return key
	}
	key1 := newKey("2d4fd1c3cd10b2fd2d5c5c7c5bd5e8b63a3ae0ec4a5f7a0c1c1ac8b9d0c2c7e1")
	key2 := newKey("8f3b1a6c5d7e9f0a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f607182")
	otherKey := cacheTestKey(1)

	contains := func(hoistedKeys *model_evaluation.HoistedKeys, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]) bool {
		return util.Must(model_evaluation.HoistedKeysContainsKey(
			hoistedKeys,
			util.Must(model_core.ComputeTopLevelMessageReference(key, referenceFormat)),
			key,
			referenceFormat,
		))
	}
	newHoistedKeys := func(keyReferenceType model_evaluation_pb.KeyReferenceType, keyReference uint64) *model_evaluation.HoistedKeys {
		return model_evaluation.NewHoistedKeys(map[model_evaluation_pb.KeyReferenceType][]uint64{
			keyReferenceType: {keyReference},
		})
	}

	hoistedKeys := model_evaluation.NewHoistedKeys(nil)
	require.False(t, contains(hoistedKeys, key1))

	key1Reference := util.Must(model_core.ComputeTopLevelMessageReference(key1, referenceFormat))
	hoistedKeys = newHoistedKeys(model_evaluation_pb.KeyReferenceType_KEY, binary.LittleEndian.Uint64(key1Reference.GetRawReference()))
	require.True(t, contains(hoistedKeys, key1))
	require.False(t, contains(hoistedKeys, key2))
	require.False(t, contains(hoistedKeys, otherKey))

	hoistedKeys = newHoistedKeys(model_evaluation_pb.KeyReferenceType_ERASED_KEY, uint64(util.Must(model_evaluation.GetErasedKeyReference(key1, referenceFormat))))
	require.True(t, contains(hoistedKeys, key1))
	require.True(t, contains(hoistedKeys, key2))
	require.False(t, contains(hoistedKeys, otherKey))

	hoistedKeys = newHoistedKeys(model_evaluation_pb.KeyReferenceType_KEY_TYPE, uint64(util.Must(model_evaluation.NewKeyTypeReference(key1.Message.GetType(), referenceFormat))))
	require.True(t, contains(hoistedKeys, key1))
	require.True(t, contains(hoistedKeys, key2))
	require.False(t, contains(hoistedKeys, otherKey))
}
