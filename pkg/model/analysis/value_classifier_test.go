package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

func TestClassifyValue(t *testing.T) {
	rawActionResultKeyTypeName := "bonanza.model.analysis.RawActionResult.Key"
	newRawActionResultValue := func(exitCode int64) model_core.TopLevelMessage[[]byte, object.LocalReference] {
		marshaled, err := protorecord.Marshal((&model_analysis_pb.RawActionResult_ValueBuilder{}).SetExitCode(exitCode).Build())
		require.NoError(t, err)
		return model_core.NewSimpleTopLevelMessage[object.LocalReference](marshaled)
	}

	t.Run("ActionSucceeded", func(t *testing.T) {
		valueClass, err := model_analysis.ClassifyValue(rawActionResultKeyTypeName, newRawActionResultValue(0))
		require.NoError(t, err)
		require.Equal(t, evaluation.ValueClassSuccess, valueClass)
	})

	t.Run("ActionFailed", func(t *testing.T) {
		valueClass, err := model_analysis.ClassifyValue(rawActionResultKeyTypeName, newRawActionResultValue(1))
		require.NoError(t, err)
		require.Equal(t, evaluation.ValueClassFailure, valueClass)
	})

	t.Run("OtherKeyType", func(t *testing.T) {
		// Values of ActionResult are not classified, as builds
		// that observed different exit codes never race for
		// the same cache entry of ActionResult.
		valueClass, err := model_analysis.ClassifyValue("bonanza.model.analysis.ActionResult.Key", newRawActionResultValue(1))
		require.NoError(t, err)
		require.Equal(t, evaluation.ValueClassUnknown, valueClass)
	})
}
