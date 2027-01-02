package analysis_test

import (
	"testing"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestEmptyDefaultInfo(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	t.Run("MissingStarlarkValueEncoders", func(t *testing.T) {
		// All dependencies should be requested, even if the
		// first ones are missing.
		e := NewMockEmptyDefaultInfoEnvironmentForTesting(ctrl)
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(nil, false).MinTimes(1)
		e.EXPECT().GetFileCreationParametersObject(gomock.Any()).Return(nil, true)
		e.EXPECT().GetBuiltinsModuleNamesValue(gomock.Any()).Return(model_core.Message[model_analysis_pb.BuiltinsModuleNames_ValueView, model_core.CreatedObjectTree]{})
		e.EXPECT().GetCompiledBzlFileGlobalValue(gomock.Any()).Return(model_core.Message[model_analysis_pb.CompiledBzlFileGlobal_ValueView, model_core.CreatedObjectTree]{})

		_, err := bct.computer.ComputeEmptyDefaultInfoValue(
			ctx,
			testBuilderView[model_analysis_pb.EmptyDefaultInfo_KeyView](&model_analysis_pb.EmptyDefaultInfo_KeyBuilder{}),
			e,
		)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})
}
