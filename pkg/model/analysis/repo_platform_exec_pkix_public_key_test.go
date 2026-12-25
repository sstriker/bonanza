package analysis_test

import (
	"testing"

	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestRepoPlatformExecPkixPublicKey(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	key := testBuilderView[model_analysis_pb.RepoPlatformExecPkixPublicKey_KeyView](
		(&model_analysis_pb.RepoPlatformExecPkixPublicKey_KeyBuilder{}).SetRepoPlatformName("macos"),
	)
	expectGetRegisteredRepoPlatformValue := func(e *MockRepoPlatformExecPkixPublicKeyEnvironmentForTesting) *gomock.Call {
		return e.EXPECT().GetRegisteredRepoPlatformValue(eqKey((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName("macos")))
	}

	t.Run("MissingDependency", func(t *testing.T) {
		e := NewMockRepoPlatformExecPkixPublicKeyEnvironmentForTesting(ctrl)
		expectGetRegisteredRepoPlatformValue(e).Return(model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree]{})

		_, err := bct.computer.ComputeRepoPlatformExecPkixPublicKeyValue(ctx, key, e)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("Values", func(t *testing.T) {
		// The value should only depend on the public key, so
		// that repos remain cached if environment variables
		// change.
		for _, testCase := range []struct {
			execPKIXPublicKey string
			path              string
		}{
			{"", "/bin"},
			{"", "/usr/bin"},
			{"key1", "/bin"},
			{"key2", "/usr/bin"},
		} {
			e := NewMockRepoPlatformExecPkixPublicKeyEnvironmentForTesting(ctrl)
			expectGetRegisteredRepoPlatformValue(e).Return(newBuilderView[model_analysis_pb.RegisteredRepoPlatform_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredRepoPlatform_ValueBuilder {
				return (&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
					setTestMessages(
						(&model_analysis_pb.RepoPlatformBuilder{}).
							SetExecPkixPublicKey([]byte(testCase.execPKIXPublicKey)),
						[]*model_command_pb.EnvironmentVariableListBuilder{
							(&model_command_pb.EnvironmentVariableListBuilder{}).SetLeaf(
								(&model_command_pb.EnvironmentVariableBuilder{}).
									SetName("PATH").
									SetValue(model_command.NewPlainStringTemplate(testCase.path)).
									Build(),
							),
						},
						(*model_analysis_pb.RepoPlatformBuilder).SetEnvironmentVariables,
					).Build(),
				)
			}))

			value, err := bct.computer.ComputeRepoPlatformExecPkixPublicKeyValue(ctx, key, e)
			require.NoError(t, err)
			requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoPlatformExecPkixPublicKey_ValueBuilder {
				return (&model_analysis_pb.RepoPlatformExecPkixPublicKey_ValueBuilder{}).SetExecPkixPublicKey([]byte(testCase.execPKIXPublicKey))
			}, value)
		}
	})
}
