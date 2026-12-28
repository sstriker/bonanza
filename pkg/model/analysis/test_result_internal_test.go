package analysis

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/stretchr/testify/require"
)

func TestGetTestStatus(t *testing.T) {
	getTestStatusOf := func(actionResult *model_analysis_pb.ActionResult_ValueBuilder) model_analysis_pb.TestResult_Value_Status {
		return getTestStatus(protorecord.ToView(actionResult.Build()))
	}

	t.Run("Passed", func(t *testing.T) {
		require.Equal(t, model_analysis_pb.TestResult_Value_PASSED, getTestStatusOf(&model_analysis_pb.ActionResult_ValueBuilder{}))
	})

	t.Run("Failed", func(t *testing.T) {
		require.Equal(t, model_analysis_pb.TestResult_Value_FAILED, getTestStatusOf((&model_analysis_pb.ActionResult_ValueBuilder{}).
			SetExitCode(1)))
	})

	t.Run("TimedOut", func(t *testing.T) {
		// Tests that time out are commonly killed by a signal,
		// meaning their exit code is not meaningful. Timeouts
		// should take precedence.
		require.Equal(t, model_analysis_pb.TestResult_Value_TIMEOUT, getTestStatusOf((&model_analysis_pb.ActionResult_ValueBuilder{}).
			SetExitCode(137).
			SetTimedOut(true)))
	})
}
