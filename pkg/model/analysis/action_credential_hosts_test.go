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
			protorecord.BuildRepeatedMessage(
				(&model_analysis_pb.ActionCredentialHostsEntryBuilder{}).
					SetMnemonic("OCIPush").
					SetHosts(protorecord.BuildRepeatedString("registry.example.org")).
					Build(),
				(&model_analysis_pb.ActionCredentialHostsEntryBuilder{}).
					SetMnemonic("SignBinary").
					SetHosts(protorecord.BuildRepeatedString("kms.example.org", "time.example.org")).
					Build(),
			),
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
			return (&model_analysis_pb.ActionCredentialHosts_ValueBuilder{}).SetEntries(
				protorecord.NewEmbedded(buildSpecification.Message.GetActionCredentialHosts(), func(int) *int { panic("no references") }),
			)
		}, value)
	})

	t.Run("InvalidEntries", func(t *testing.T) {
		// Entries provided by the client should be rejected if
		// they are not in normal form, as lookups would miss
		// entries otherwise.
		newBuildSpecification := func(entries ...protorecord.Built[model_analysis_pb.ActionCredentialHostsEntryView]) model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree] {
			return newBuilderView[model_analysis_pb.BuildSpecification_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.BuildSpecification_ValueBuilder {
				return (&model_analysis_pb.BuildSpecification_ValueBuilder{}).SetActionCredentialHosts(protorecord.BuildRepeatedMessage(entries...))
			})
		}
		newEntry := func(mnemonic string, hosts ...string) protorecord.Built[model_analysis_pb.ActionCredentialHostsEntryView] {
			return (&model_analysis_pb.ActionCredentialHostsEntryBuilder{}).
				SetMnemonic(mnemonic).
				SetHosts(protorecord.BuildRepeatedString(hosts...)).
				Build()
		}

		_, err := compute(newBuildSpecification(newEntry("SignBinary", "kms.example.org"), newEntry("OCIPush", "registry.example.org")))
		require.EqualError(t, err, "action credential hosts entry for \"OCIPush\" does not sort after the one for \"SignBinary\"")

		_, err = compute(newBuildSpecification(newEntry("OCIPush", "Registry.example.org")))
		require.EqualError(t, err, "invalid action credential hosts for \"OCIPush\": credential host \"Registry.example.org\" is not a lower case ASCII host name, or hosts are not sorted and unique")
	})
}
