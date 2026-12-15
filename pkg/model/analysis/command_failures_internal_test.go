package analysis

import (
	"slices"
	"testing"

	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/stretchr/testify/require"
)

func TestGetCommandFailures(t *testing.T) {
	for _, tc := range []struct {
		rerunCachedFailures model_analysis_pb.BuildSpecification_Value_RerunCachedFailures
		runsTest            bool
		nonHermetic         bool
		expected            model_analysis_pb.ExecuteRequest_CommandFailures
	}{
		// By default, cached failures of tests are executed
		// again, while cached failures of other actions (e.g.,
		// compilation errors) are returned.
		{model_analysis_pb.BuildSpecification_Value_AUTO, false, false, model_analysis_pb.ExecuteRequest_RETURNED},
		{model_analysis_pb.BuildSpecification_Value_AUTO, true, false, model_analysis_pb.ExecuteRequest_RERUN},
		// The client may request that all cached failures are
		// executed again, or that all of them are returned.
		{model_analysis_pb.BuildSpecification_Value_ALWAYS, false, false, model_analysis_pb.ExecuteRequest_RERUN},
		{model_analysis_pb.BuildSpecification_Value_ALWAYS, true, false, model_analysis_pb.ExecuteRequest_RERUN},
		{model_analysis_pb.BuildSpecification_Value_NEVER, false, false, model_analysis_pb.ExecuteRequest_RETURNED},
		{model_analysis_pb.BuildSpecification_Value_NEVER, true, false, model_analysis_pb.ExecuteRequest_RETURNED},
		// Failures of actions that are not hermetic are never
		// cached, regardless of what the client requested.
		{model_analysis_pb.BuildSpecification_Value_AUTO, false, true, model_analysis_pb.ExecuteRequest_NOT_CACHED},
		{model_analysis_pb.BuildSpecification_Value_AUTO, true, true, model_analysis_pb.ExecuteRequest_NOT_CACHED},
		{model_analysis_pb.BuildSpecification_Value_ALWAYS, false, true, model_analysis_pb.ExecuteRequest_NOT_CACHED},
		{model_analysis_pb.BuildSpecification_Value_NEVER, false, true, model_analysis_pb.ExecuteRequest_NOT_CACHED},
		{model_analysis_pb.BuildSpecification_Value_NEVER, true, true, model_analysis_pb.ExecuteRequest_NOT_CACHED},
	} {
		commandFailures, err := getCommandFailures(tc.rerunCachedFailures, tc.runsTest, tc.nonHermetic)
		require.NoError(t, err)
		require.Equal(t, tc.expected, commandFailures, "rerun_cached_failures=%s runs_test=%t non_hermetic=%t", tc.rerunCachedFailures, tc.runsTest, tc.nonHermetic)
	}

	_, err := getCommandFailures(model_analysis_pb.BuildSpecification_Value_RerunCachedFailures(42), false, false)
	require.Error(t, err)
}

func TestDeclaresNonHermetic(t *testing.T) {
	// Execution requirements that are used in practice to declare
	// that actions are not hermetic, or must not be cached.
	for _, executionRequirement := range []string{
		"external",
		"local",
		"no-cache",
		"no-remote",
		"no-remote-cache",
		"requires-network",
	} {
		require.True(t, declaresNonHermetic(slices.Values([]string{"manual", executionRequirement})), executionRequirement)
	}

	// Other execution requirements and tags don't affect caching.
	require.False(t, declaresNonHermetic(slices.Values([]string{})))
	require.False(t, declaresNonHermetic(slices.Values([]string{
		"block-network",
		"cpu:4",
		"exclusive",
		"flaky",
		"manual",
		"no-remote-exec",
		"no-sandbox",
		"supports-workers",
		"requires-fakeroot",
		"NO-CACHE",
	})))
}
