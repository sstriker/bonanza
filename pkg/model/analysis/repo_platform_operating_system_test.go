package analysis_test

import (
	"crypto/sha256"
	"testing"

	"bonanza.build/pkg/encoding/protorecord/wellknown"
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
			return (&model_analysis_pb.RepoPlatformOperatingSystem_ValueBuilder{}).SetNotAnnounced((&wellknown.EmptyBuilder{}).Build())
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

	t.Run("ContainerImage", func(t *testing.T) {
		// Without flags, the operating system is taken from
		// the configuration of the container image.
		indexHash := sha256.Sum256([]byte("index"))
		manifestHash := sha256.Sum256([]byte("manifest"))
		newImageRepoPlatformValue := func() model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree] {
			return newBuilderView[model_analysis_pb.RegisteredRepoPlatform_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredRepoPlatform_ValueBuilder {
				return (&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
					(&model_analysis_pb.RepoPlatformBuilder{}).SetContainerImage(testOCIImageReference(indexHash[:]).Build()).Build(),
				)
			})
		}
		computeFromImage := func(os, architecture, variant string) (model_analysis.PatchedRepoPlatformOperatingSystemValue[model_core.CreatedObjectTree], error) {
			e := NewMockRepoPlatformOperatingSystemEnvironmentForTesting(ctrl)
			expectGetRegisteredRepoPlatformValue(e).Return(newImageRepoPlatformValue())
			e.EXPECT().GetOciImageManifestValue(eqKey((&model_analysis_pb.OciImageManifest_KeyBuilder{}).SetImage(testOCIImageReference(indexHash[:]).Build()))).
				Return(newBuilderView[model_analysis_pb.OciImageManifest_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.OciImageManifest_ValueBuilder {
					return (&model_analysis_pb.OciImageManifest_ValueBuilder{}).SetImageManifest(testOCIImageReference(manifestHash[:]).Build())
				}))
			e.EXPECT().GetOciImageConfigValue(eqKey((&model_analysis_pb.OciImageConfig_KeyBuilder{}).SetImageManifest(testOCIImageReference(manifestHash[:]).Build()))).
				Return(newBuilderView[model_analysis_pb.OciImageConfig_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.OciImageConfig_ValueBuilder {
					return (&model_analysis_pb.OciImageConfig_ValueBuilder{}).SetPlatform(
						(&model_analysis_pb.OciPlatformBuilder{}).
							SetOs(os).
							SetArchitecture(architecture).
							SetVariant(variant).
							Build(),
					)
				}))
			return computeOperatingSystem(e)
		}

		for _, testCase := range []struct {
			architecture, variant, arch string
		}{
			{"amd64", "", "amd64"},
			{"arm64", "", "aarch64"},
			{"arm64", "v8", "aarch64"},
			{"386", "", "x86"},
			// ARM without a variant is ARMv7, as it is
			// for container runtimes.
			{"arm", "", "arm"},
			{"arm", "v7", "arm"},
			// Variants without a name of their own are
			// announced using the name of their
			// architecture.
			{"amd64", "v3", "amd64"},
			{"arm", "v6", "arm"},
			{"ppc64le", "", "ppc64le"},
			{"s390x", "", "s390x"},
			{"riscv64", "", "riscv64"},
		} {
			value, err := computeFromImage("linux", testCase.architecture, testCase.variant)
			require.NoError(t, err)
			requireOperatingSystem(t, testCase.arch, "linux", value)
		}

		// Platforms without corresponding values of
		// repository_os are reported, so that reading
		// repository_os fails naming them, including their
		// variant.
		for _, testCase := range []struct {
			os, architecture, variant string
		}{
			{"linux", "mips64le", ""},
			{"windows", "amd64", ""},
			{"windows", "arm64", "v8"},
		} {
			value, err := computeFromImage(testCase.os, testCase.architecture, testCase.variant)
			require.NoError(t, err)
			requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoPlatformOperatingSystem_ValueBuilder {
				return (&model_analysis_pb.RepoPlatformOperatingSystem_ValueBuilder{}).SetUnsupportedImagePlatform(
					(&model_analysis_pb.OciPlatformBuilder{}).
						SetOs(testCase.os).
						SetArchitecture(testCase.architecture).
						SetVariant(testCase.variant).
						Build(),
				)
			}, value)
		}

		t.Run("ImageIndex", func(t *testing.T) {
			// An entry of an image index can only be chosen
			// using the flags, which the error should name.
			e := NewMockRepoPlatformOperatingSystemEnvironmentForTesting(ctrl)
			expectGetRegisteredRepoPlatformValue(e).Return(newImageRepoPlatformValue())
			e.EXPECT().GetOciImageManifestValue(eqKey((&model_analysis_pb.OciImageManifest_KeyBuilder{}).SetImage(testOCIImageReference(indexHash[:]).Build()))).
				Return(newBuilderView[model_analysis_pb.OciImageManifest_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.OciImageManifest_ValueBuilder {
					return (&model_analysis_pb.OciImageManifest_ValueBuilder{}).SetIndexPlatforms(newTestIndexPlatforms(
						[3]string{"linux", "amd64", ""},
						[3]string{"linux", "arm64", "v8"},
					))
				}))
			_, err := computeOperatingSystem(e)
			require.EqualError(t, err, "the container image of repo platform \"macos\" is an image index, whose entry can only be chosen by providing --repo_platform_os_name=macos=<value> and --repo_platform_os_arch=macos=<value>, which take the names of Java's \"os.name\" and \"os.arch\" properties; values for its entries: linux/amd64 (linux, amd64 or x86_64), linux/arm64/v8 (linux, aarch64)")
		})

		// Flags take precedence over the configuration of the
		// image, which is then not requested.
		e := NewMockRepoPlatformOperatingSystemEnvironmentForTesting(ctrl)
		expectGetRegisteredRepoPlatformValue(e).Return(newBuilderView[model_analysis_pb.RegisteredRepoPlatform_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredRepoPlatform_ValueBuilder {
			return (&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
				(&model_analysis_pb.RepoPlatformBuilder{}).
					SetContainerImage(testOCIImageReference(indexHash[:]).Build()).
					SetOperatingSystem((&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).SetArch("riscv64").SetName("linux").Build()).
					Build(),
			)
		}))
		value, err := computeOperatingSystem(e)
		require.NoError(t, err)
		requireOperatingSystem(t, "riscv64", "linux", value)
	})
}
