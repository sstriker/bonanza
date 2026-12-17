package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestActionCredentialHosts(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	buildSpecification := newBuilderView[model_analysis_pb.BuildSpecification_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.BuildSpecification_ValueBuilder {
		return (&model_analysis_pb.BuildSpecification_ValueBuilder{}).SetActionCredentialHosts(
			(&model_analysis_pb.BuildSpecification_Value_ActionCredentialHostsBuilder{}).
				SetEntries(protorecord.BuildRepeatedMessage(
					(&model_analysis_pb.BuildSpecification_Value_ActionCredentialHosts_EntryBuilder{}).
						SetMnemonic("OCIPush").
						SetHosts(protorecord.BuildRepeatedString("registry.example.org")).
						Build(),
					(&model_analysis_pb.BuildSpecification_Value_ActionCredentialHosts_EntryBuilder{}).
						SetMnemonic("SignBinary").
						SetHosts(protorecord.BuildRepeatedString("kms.example.org", "time.example.org")).
						Build(),
				)).
				Build(),
		)
	})
	compute := func(buildSpecification model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree]) (model_analysis.PatchedActionCredentialHostsValue[model_core.CreatedObjectTree], error) {
		e := NewMockActionCredentialHostsEnvironmentForTesting(ctrl)
		e.EXPECT().GetBuildSpecificationValue(eqKey(&model_analysis_pb.BuildSpecification_KeyBuilder{})).Return(buildSpecification)
		return bct.computer.ComputeActionCredentialHostsValue(
			ctx,
			testBuilderView[model_analysis_pb.ActionCredentialHosts_KeyView](&model_analysis_pb.ActionCredentialHosts_KeyBuilder{}),
			e,
		)
	}

	t.Run("MissingDependency", func(t *testing.T) {
		_, err := compute(model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree]{})
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("Hosts", func(t *testing.T) {
		// Only the hosts are copied from the build
		// specification, so that build actions don't depend on
		// any of its other fields.
		value, err := compute(buildSpecification)
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ActionCredentialHosts_ValueBuilder {
			return (&model_analysis_pb.ActionCredentialHosts_ValueBuilder{}).SetActionCredentialHosts(
				protorecord.NewEmbedded(buildSpecification.Message.GetActionCredentialHosts(), func(int) *int { panic("no references") }),
			)
		}, value)
	})
}
