package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestRawActionResultCredentialHosts(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	newKey := func(hosts ...string) model_core.Message[model_analysis_pb.RawActionResult_KeyView, model_core.CreatedObjectTree] {
		return newBuilderView[model_analysis_pb.RawActionResult_KeyView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RawActionResult_KeyBuilder {
			return (&model_analysis_pb.RawActionResult_KeyBuilder{}).SetExecuteRequest(
				(&model_analysis_pb.ExecuteRequestBuilder{}).
					SetCredentialHosts(protorecord.BuildRepeatedString(hosts...)).
					Build(),
			)
		})
	}

	t.Run("InvalidHosts", func(t *testing.T) {
		// Hosts must have exactly one encoding, so that
		// equivalent actions have the same key. Such keys are
		// rejected before any dependency is requested.
		for _, hosts := range [][]string{
			{"github.com", "example.com"},
			{"example.com", "example.com"},
			{"GitHub.com"},
			{""},
		} {
			e := NewMockRawActionResultEnvironmentForTesting(ctrl)
			_, err := bct.computer.ComputeRawActionResultValue(ctx, newKey(hosts...), e)
			require.ErrorContains(t, err, "is not a lower case ASCII host name, or hosts are not sorted and unique")
		}
	})

	t.Run("NoHosts", func(t *testing.T) {
		// Commands for which no hosts are listed don't depend
		// on the access to any host. All dependencies are
		// requested before returning that some are missing.
		e := NewMockRawActionResultEnvironmentForTesting(ctrl)
		e.EXPECT().GetActionEncodersValue(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).
			Return(model_core.Message[model_analysis_pb.ActionEncoders_ValueView, model_core.CreatedObjectTree]{})
		e.EXPECT().GetActionEncodersObject(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).Return(nil, false)
		_, err := bct.computer.ComputeRawActionResultValue(ctx, newKey(), e)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("Hosts", func(t *testing.T) {
		// The access to every listed host is requested,
		// together with all other dependencies.
		e := NewMockRawActionResultEnvironmentForTesting(ctrl)
		for _, host := range []string{"example.com", "github.com"} {
			e.EXPECT().GetCredentialHostAccessValue(eqKey((&model_analysis_pb.CredentialHostAccess_KeyBuilder{}).SetHost(host))).
				Return(model_core.Message[model_analysis_pb.CredentialHostAccess_ValueView, model_core.CreatedObjectTree]{})
		}
		e.EXPECT().GetActionEncodersValue(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).
			Return(model_core.Message[model_analysis_pb.ActionEncoders_ValueView, model_core.CreatedObjectTree]{})
		e.EXPECT().GetActionEncodersObject(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).Return(nil, false)
		_, err := bct.computer.ComputeRawActionResultValue(ctx, newKey("example.com", "github.com"), e)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})
}
