package analysis_test

import (
	"testing"

	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestRepoPlatformHostPath(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	t.Run("NoWorkers", func(t *testing.T) {
		// Paths can only be captured from the repo platform that
		// is contained in the key if it has workers.
		e := NewMockRepoPlatformHostPathEnvironmentForTesting(ctrl)
		e.EXPECT().GetActionEncodersObject(gomock.Any()).Return(bct.newActionEncoders(), true)
		e.EXPECT().GetDirectoryCreationParametersObject(gomock.Any()).Return(&model_filesystem.DirectoryCreationParameters{}, true)
		e.EXPECT().GetDirectoryCreationParametersValue(gomock.Any()).
			Return(newBuilderView[model_analysis_pb.DirectoryCreationParameters_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.DirectoryCreationParameters_ValueBuilder {
				return &model_analysis_pb.DirectoryCreationParameters_ValueBuilder{}
			}))
		e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{}, true)
		e.EXPECT().GetFileCreationParametersValue(gomock.Any()).
			Return(newBuilderView[model_analysis_pb.FileCreationParameters_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.FileCreationParameters_ValueBuilder {
				return &model_analysis_pb.FileCreationParameters_ValueBuilder{}
			}))
		e.EXPECT().GetRegisteredRepoPlatformValue(eqKey((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName("no workers"))).
			Return(newBuilderView[model_analysis_pb.RegisteredRepoPlatform_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredRepoPlatform_ValueBuilder {
				return (&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
					(&model_analysis_pb.RepoPlatformBuilder{}).Build(),
				)
			}))
		e.EXPECT().GetRepoPlatformExecPkixPublicKeyValue(eqKey((&model_analysis_pb.RepoPlatformExecPkixPublicKey_KeyBuilder{}).SetRepoPlatformName("no workers"))).
			Return(newBuilderView[model_analysis_pb.RepoPlatformExecPkixPublicKey_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoPlatformExecPkixPublicKey_ValueBuilder {
				return &model_analysis_pb.RepoPlatformExecPkixPublicKey_ValueBuilder{}
			}))

		_, err := bct.computer.ComputeRepoPlatformHostPathValue(
			ctx,
			testBuilderView[model_analysis_pb.RepoPlatformHostPath_KeyView](
				(&model_analysis_pb.RepoPlatformHostPath_KeyBuilder{}).
					SetRepoPlatformName("no workers").
					SetAbsolutePath("/usr/bin"),
			),
			e,
		)
		require.EqualError(t, err, "repo platform \"no workers\" has no workers, meaning commands cannot be run on it")
	})
}
