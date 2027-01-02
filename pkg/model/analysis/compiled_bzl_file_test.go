package analysis_test

import (
	"testing"

	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestCompiledBzlFile(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	t.Run("MissingStarlarkValueEncoders", func(t *testing.T) {
		// Evaluation should be restarted if the encoders are
		// missing, while the other parameters are available.
		e := NewMockCompiledBzlFileEnvironmentForTesting(ctrl)
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(nil, false).MinTimes(1)
		e.EXPECT().GetFileCreationParametersObject(gomock.Any()).Return(nil, true)

		_, err := bct.computer.ComputeCompiledBzlFileValue(
			ctx,
			testBuilderView[model_analysis_pb.CompiledBzlFile_KeyView]((&model_analysis_pb.CompiledBzlFile_KeyBuilder{}).
				SetLabel("@@main+//:defs.bzl")),
			e,
		)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})
}
