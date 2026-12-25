package analysis_test

import (
	"testing"

	model_analysis "bonanza.build/pkg/model/analysis"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestRepoPlatformOperatingSystem(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	// newRepoPlatformValue creates the value of RegisteredRepoPlatform
	// for a repo platform having the provided properties.
	newRepoPlatformValue := func(execPKIXPublicKey, osArch, osName string, environmentVariables ...*model_command_pb.EnvironmentVariableBuilder) model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree] {
		return newBuilderView[model_analysis_pb.RegisteredRepoPlatform_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredRepoPlatform_ValueBuilder {
			environmentVariablesLeaves := make([]*model_command_pb.EnvironmentVariableListBuilder, 0, len(environmentVariables))
			for _, environmentVariable := range environmentVariables {
				environmentVariablesLeaves = append(environmentVariablesLeaves, (&model_command_pb.EnvironmentVariableListBuilder{}).SetLeaf(environmentVariable.Build()))
			}
			return (&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
				setTestMessages(
					(&model_analysis_pb.RepoPlatformBuilder{}).
						SetExecPkixPublicKey([]byte(execPKIXPublicKey)).
						SetOperatingSystem(
							(&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).
								SetArch(osArch).
								SetName(osName).
								Build(),
						),
					environmentVariablesLeaves,
					(*model_analysis_pb.RepoPlatformBuilder).SetEnvironmentVariables,
				).Build(),
			)
		})
	}
	newEnvironmentVariable := func(name, value string) *model_command_pb.EnvironmentVariableBuilder {
		return (&model_command_pb.EnvironmentVariableBuilder{}).
			SetName(name).
			SetValue(model_command.NewPlainStringTemplate(value))
	}
	expectGetRegisteredRepoPlatformValue := func(e *MockRepoPlatformOperatingSystemEnvironmentForTesting) *gomock.Call {
		return e.EXPECT().GetRegisteredRepoPlatformValue(eqKey((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName("macos")))
	}
	computeOperatingSystem := func(e *MockRepoPlatformOperatingSystemEnvironmentForTesting) (model_analysis.PatchedRepoPlatformOperatingSystemValue[model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeRepoPlatformOperatingSystemValue(
			ctx,
			testBuilderView[model_analysis_pb.RepoPlatformOperatingSystem_KeyView](
				(&model_analysis_pb.RepoPlatformOperatingSystem_KeyBuilder{}).SetRepoPlatformName("macos"),
			),
			e,
		)
	}
	// requireOperatingSystem requires that the value contains the
	// provided architecture and operating system name.
	requireOperatingSystem := func(t *testing.T, arch, name string, got model_analysis.PatchedRepoPlatformOperatingSystemValue[model_core.CreatedObjectTree]) {
		t.Helper()
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoPlatformOperatingSystem_ValueBuilder {
			return (&model_analysis_pb.RepoPlatformOperatingSystem_ValueBuilder{}).
				SetOperatingSystem(
					(&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).
						SetArch(arch).
						SetName(name).
						Build(),
				)
		}, got)
	}

	t.Run("MissingDependency", func(t *testing.T) {
		e := NewMockRepoPlatformOperatingSystemEnvironmentForTesting(ctrl)
		expectGetRegisteredRepoPlatformValue(e).Return(model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree]{})

		_, err := computeOperatingSystem(e)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("Values", func(t *testing.T) {
		// The architecture and the name of the operating system
		// should be copied from the repo platform.
		for _, osArch := range []string{"aarch64", "amd64"} {
			for _, osName := range []string{"linux", "mac os x"} {
				e := NewMockRepoPlatformOperatingSystemEnvironmentForTesting(ctrl)
				expectGetRegisteredRepoPlatformValue(e).Return(newRepoPlatformValue("key", osArch, osName))

				value, err := computeOperatingSystem(e)
				require.NoError(t, err)
				requireOperatingSystem(t, osArch, osName, value)
			}
		}
	})

	t.Run("NotAnnounced", func(t *testing.T) {
		// Repo platforms don't need to announce an operating
		// system. The value should then not contain one either.
		e := NewMockRepoPlatformOperatingSystemEnvironmentForTesting(ctrl)
		expectGetRegisteredRepoPlatformValue(e).Return(newBuilderView[model_analysis_pb.RegisteredRepoPlatform_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredRepoPlatform_ValueBuilder {
			return (&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
				(&model_analysis_pb.RepoPlatformBuilder{}).Build(),
			)
		}))

		value, err := computeOperatingSystem(e)
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoPlatformOperatingSystem_ValueBuilder {
			return &model_analysis_pb.RepoPlatformOperatingSystem_ValueBuilder{}
		}, value)
	})

	t.Run("IndependentOfOtherProperties", func(t *testing.T) {
		// Repo platforms that only differ in their public keys
		// and environment variables should yield the same value,
		// so that module extensions and repository rules that
		// only read repository_os.arch and repository_os.name
		// remain cached when those change.
		for _, repoPlatformValue := range []model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree]{
			newRepoPlatformValue(
				"key1",
				"amd64",
				"linux",
			),
			newRepoPlatformValue(
				"key2",
				"amd64",
				"linux",
				newEnvironmentVariable("HOME", "/root"),
				newEnvironmentVariable("PATH", "/usr/bin:/bin"),
			),
		} {
			e := NewMockRepoPlatformOperatingSystemEnvironmentForTesting(ctrl)
			expectGetRegisteredRepoPlatformValue(e).Return(repoPlatformValue)

			value, err := computeOperatingSystem(e)
			require.NoError(t, err)
			requireOperatingSystem(t, "amd64", "linux", value)
		}
	})
}
