package build

import (
	"testing"

	model_encoding "bonanza.build/pkg/model/encoding"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

func TestCreateHoistedKeysObject(t *testing.T) {
	encoder := model_encoding.NewChainedDeterministicBinaryEncoder(nil)

	t.Run("Empty", func(t *testing.T) {
		// An empty set is stored as zero bytes, which is not a
		// valid object. Actions should not reference it.
		createdHoistedKeys, err := createHoistedKeysObject(model_evaluation.NewHoistedKeys(nil), object.SHA256V1ReferenceFormat, encoder)
		require.NoError(t, err)
		require.Nil(t, createdHoistedKeys)
	})

	t.Run("NonEmpty", func(t *testing.T) {
		createdHoistedKeys, err := createHoistedKeysObject(
			model_evaluation.NewHoistedKeys(map[model_evaluation_pb.KeyReferenceType][]uint64{
				model_evaluation_pb.KeyReferenceType_KEY_TYPE: {7},
			}),
			object.SHA256V1ReferenceFormat,
			encoder,
		)
		require.NoError(t, err)
		require.NotNil(t, createdHoistedKeys)
		require.NotEmpty(t, createdHoistedKeys.Value.GetPayload())
	})
}
