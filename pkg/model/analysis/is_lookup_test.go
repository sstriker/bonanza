package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	messagetype_pb "bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestIsLookup(t *testing.T) {
	ctrl := gomock.NewController(t)
	computer := model_analysis.NewTypedComputer(newBaseComputerTester(ctrl).computer)

	isLookup := func(keyType interface {
		Type() protorecord.Built[messagetype_pb.TypeView]
	}, key protorecord.PayloadBuilder,
	) bool {
		return computer.GetKeyProperties(
			model_core.NewSimpleTopLevelMessage[model_core.CreatedObjectTree](
				protorecord.ToView(model_core.NewTopLevelAny(keyType.Type(), key)),
			),
		).IsLookup
	}

	t.Run("Fixed", func(t *testing.T) {
		require.True(t, isLookup(model_analysis_pb.Target_KeyView{}, (&model_analysis_pb.Target_KeyBuilder{}).SetLabel("@@a+//b")))
		require.False(t, isLookup(model_analysis_pb.Package_KeyView{}, (&model_analysis_pb.Package_KeyBuilder{}).SetLabel("@@a+//b")))
	})

	t.Run("SourceTree", func(t *testing.T) {
		for path, expected := range map[string]bool{
			// Repos need to be fetched.
			"myrepo+": false,
			// Paths inside repos are obtained from the parent.
			"myrepo+/dir":      true,
			"myrepo+/dir/file": true,
			// Paths on the repo platform need to be captured.
			"copied_from_repo_platform":               false,
			"copied_from_repo_platform/linux/usr/bin": false,
		} {
			require.Equal(t, expected, isLookup(model_analysis_pb.SourceTree_KeyView{}, (&model_analysis_pb.SourceTree_KeyBuilder{}).SetPath(path)), path)
		}
	})

	t.Run("TargetProviders", func(t *testing.T) {
		// Provider instances only need to be merged if aspects
		// are applied to the target.
		require.True(t, isLookup(model_analysis_pb.TargetProviders_KeyView{}, (&model_analysis_pb.TargetProviders_KeyBuilder{}).SetLabel("@@a+//b")))
		require.False(t, isLookup(
			model_analysis_pb.TargetProviders_KeyView{},
			(&model_analysis_pb.TargetProviders_KeyBuilder{}).
				SetLabel("@@a+//b").
				SetVariant((&model_starlark_pb.TargetVariantBuilder{}).
					SetAspects(protorecord.BuildRepeatedMessage(
						(&model_starlark_pb.AppliedAspectBuilder{}).SetIdentifier("@@a+//:b.bzl%c").Build(),
					)).
					Build()),
		))
	})
}
