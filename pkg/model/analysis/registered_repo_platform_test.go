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

func TestRegisteredRepoPlatform(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	newLinux := func() *model_analysis_pb.RepoPlatformBuilder {
		return (&model_analysis_pb.RepoPlatformBuilder{}).
			SetExecPkixPublicKey([]byte("linux key")).
			SetOperatingSystem(
				(&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).
					SetArch("amd64").
					SetName("linux").
					Build(),
			)
	}
	newMacOS := func() *model_analysis_pb.RepoPlatformBuilder {
		return (&model_analysis_pb.RepoPlatformBuilder{}).
			SetOperatingSystem(
				(&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).
					SetArch("aarch64").
					SetName("mac os x").
					Build(),
			)
	}
	// The build specification provides repo platforms sorted by
	// name.
	expectGetBuildSpecificationValue := func(e *MockRegisteredRepoPlatformEnvironmentForTesting) *gomock.Call {
		return e.EXPECT().GetBuildSpecificationValue(eqKey(&model_analysis_pb.BuildSpecification_KeyBuilder{}))
	}
	newBuildSpecificationValue := func() model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree] {
		return newBuilderView[model_analysis_pb.BuildSpecification_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.BuildSpecification_ValueBuilder {
			return (&model_analysis_pb.BuildSpecification_ValueBuilder{}).SetRepoPlatforms(
				protorecord.BuildRepeatedMessage(
					(&model_analysis_pb.NamedRepoPlatformBuilder{}).
						SetName("linux").
						SetRepoPlatform(newLinux().Build()).
						Build(),
					(&model_analysis_pb.NamedRepoPlatformBuilder{}).
						SetName("macos").
						SetRepoPlatform(newMacOS().Build()).
						Build(),
				),
			)
		})
	}
	compute := func(e *MockRegisteredRepoPlatformEnvironmentForTesting, name string) (model_analysis.PatchedRegisteredRepoPlatformValue[model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeRegisteredRepoPlatformValue(
			ctx,
			testBuilderView[model_analysis_pb.RegisteredRepoPlatform_KeyView](
				(&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName(name),
			),
			e,
		)
	}
	requireRepoPlatform := func(t *testing.T, want *model_analysis_pb.RepoPlatformBuilder, got model_analysis.PatchedRegisteredRepoPlatformValue[model_core.CreatedObjectTree]) {
		t.Helper()
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredRepoPlatform_ValueBuilder {
			return (&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(want.Build())
		}, got)
	}

	t.Run("MissingDependency", func(t *testing.T) {
		e := NewMockRegisteredRepoPlatformEnvironmentForTesting(ctrl)
		expectGetBuildSpecificationValue(e).Return(model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree]{})

		_, err := compute(e, "linux")
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("WithWorkers", func(t *testing.T) {
		e := NewMockRegisteredRepoPlatformEnvironmentForTesting(ctrl)
		expectGetBuildSpecificationValue(e).Return(newBuildSpecificationValue())

		value, err := compute(e, "linux")
		require.NoError(t, err)
		requireRepoPlatform(t, newLinux(), value)
	})

	t.Run("WithoutWorkers", func(t *testing.T) {
		// Repo platforms don't need to have workers.
		e := NewMockRegisteredRepoPlatformEnvironmentForTesting(ctrl)
		expectGetBuildSpecificationValue(e).Return(newBuildSpecificationValue())

		value, err := compute(e, "macos")
		require.NoError(t, err)
		requireRepoPlatform(t, newMacOS(), value)
	})

	t.Run("NotDeclared", func(t *testing.T) {
		e := NewMockRegisteredRepoPlatformEnvironmentForTesting(ctrl)
		expectGetBuildSpecificationValue(e).Return(newBuildSpecificationValue())

		_, err := compute(e, "freebsd")
		require.EqualError(t, err, "repo platform \"freebsd\" is not declared; use --repo_platform=freebsd to declare it")
	})

	t.Run("NoneDeclared", func(t *testing.T) {
		// No repo platform is built in, including "default".
		e := NewMockRegisteredRepoPlatformEnvironmentForTesting(ctrl)
		expectGetBuildSpecificationValue(e).Return(newBuilderView[model_analysis_pb.BuildSpecification_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.BuildSpecification_ValueBuilder {
			return &model_analysis_pb.BuildSpecification_ValueBuilder{}
		}))

		_, err := compute(e, "default")
		require.EqualError(t, err, "repo platform \"default\" is not declared; use --repo_platform=default to declare it")
	})

	t.Run("ContainerImage", func(t *testing.T) {
		// A repo platform may have a container image, as long
		// as it has no workers.
		image := (&model_analysis_pb.OciImageReferenceBuilder{}).
			SetRegistry("registry-1.docker.io").
			SetRepository("library/alpine").
			SetManifestSha256(make([]byte, 32))
		newBuildSpecificationValue := func(repoPlatform *model_analysis_pb.RepoPlatformBuilder) model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree] {
			return newBuilderView[model_analysis_pb.BuildSpecification_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.BuildSpecification_ValueBuilder {
				return (&model_analysis_pb.BuildSpecification_ValueBuilder{}).SetRepoPlatforms(
					protorecord.BuildRepeatedMessage(
						(&model_analysis_pb.NamedRepoPlatformBuilder{}).
							SetName("linux").
							SetRepoPlatform(repoPlatform.Build()).
							Build(),
					),
				)
			})
		}

		e := NewMockRegisteredRepoPlatformEnvironmentForTesting(ctrl)
		expectGetBuildSpecificationValue(e).Return(newBuildSpecificationValue((&model_analysis_pb.RepoPlatformBuilder{}).SetContainerImage(image.Build())))
		value, err := compute(e, "linux")
		require.NoError(t, err)
		requireRepoPlatform(t, (&model_analysis_pb.RepoPlatformBuilder{}).SetContainerImage(image.Build()), value)

		// Commands can't be run in the image, meaning that the
		// combination with workers is refused.
		e = NewMockRegisteredRepoPlatformEnvironmentForTesting(ctrl)
		expectGetBuildSpecificationValue(e).Return(newBuildSpecificationValue((&model_analysis_pb.RepoPlatformBuilder{}).
			SetContainerImage(image.Build()).
			SetExecPkixPublicKey([]byte("linux key"))))
		_, err = compute(e, "linux")
		require.EqualError(t, err, "repo platform \"linux\" has a container image and a PKIX public key; running commands in the image of a repo platform is not supported yet, remove --repo_platform_exec_pkix_public_key=linux to resolve paths in the image without running commands")
	})
}
