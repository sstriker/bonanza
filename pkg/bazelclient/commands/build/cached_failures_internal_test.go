package build

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"

	"github.com/stretchr/testify/require"
)

func TestNewCachedFailures(t *testing.T) {
	for _, tc := range []struct {
		rerunCachedFailures      bool
		acceptCachedTestFailures bool
		expectedTests            model_evaluation_pb.Action_CachedFailures_Policy
		expectedOtherActions     model_evaluation_pb.Action_CachedFailures_Policy
	}{
		// By default, the builder decides: recorded failures
		// of tests are executed again, while those of other
		// actions are returned.
		{false, false, model_evaluation_pb.Action_CachedFailures_DEFAULT, model_evaluation_pb.Action_CachedFailures_DEFAULT},
		// --rerun_cached_failures.
		{true, false, model_evaluation_pb.Action_CachedFailures_RERUN, model_evaluation_pb.Action_CachedFailures_RERUN},
		// --cache_test_results=yes.
		{false, true, model_evaluation_pb.Action_CachedFailures_ACCEPT, model_evaluation_pb.Action_CachedFailures_DEFAULT},
		// --cache_test_results=yes is specific to tests, and
		// takes precedence for them.
		{true, true, model_evaluation_pb.Action_CachedFailures_ACCEPT, model_evaluation_pb.Action_CachedFailures_RERUN},
	} {
		cachedFailures := protorecord.ToView(newCachedFailures(tc.rerunCachedFailures, tc.acceptCachedTestFailures).Build())
		require.Equal(t, tc.expectedTests, cachedFailures.GetTests(), "rerun_cached_failures=%t accept_cached_test_failures=%t", tc.rerunCachedFailures, tc.acceptCachedTestFailures)
		require.Equal(t, tc.expectedOtherActions, cachedFailures.GetOtherActions(), "rerun_cached_failures=%t accept_cached_test_failures=%t", tc.rerunCachedFailures, tc.acceptCachedTestFailures)
	}
}
