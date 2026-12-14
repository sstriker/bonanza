package build

import (
	"testing"

	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestGetSupersededEvaluationAction(t *testing.T) {
	aborted := status.New(codes.Aborted, "Results of this key keep changing between builds")

	t.Run("OtherFailure", func(t *testing.T) {
		// Failures other than ABORTED are reported as is.
		for attempt := 1; attempt <= 2; attempt++ {
			require.Equal(t, supersededEvaluationReport, getSupersededEvaluationAction(status.New(codes.InvalidArgument, "Syntax error"), attempt, true))
		}
	})

	t.Run("RetryOnce", func(t *testing.T) {
		// Superseded evaluations are retried exactly once.
		require.Equal(t, supersededEvaluationRetry, getSupersededEvaluationAction(aborted, 1, true))
		require.Equal(t, supersededEvaluationFail, getSupersededEvaluationAction(aborted, 2, true))
	})

	t.Run("RetryDisabled", func(t *testing.T) {
		require.Equal(t, supersededEvaluationFail, getSupersededEvaluationAction(aborted, 1, false))
	})
}
