package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestTargetCompletion(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	newEnvironment := func() *MockTargetCompletionEnvironmentForTesting {
		e := NewMockTargetCompletionEnvironmentForTesting(ctrl)
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		return e
	}
	expectTargetProvider := func(e *MockTargetCompletionEnvironmentForTesting, providerIdentifier, fieldName string) {
		// Let the provider have a single field, containing a
		// depset with a single output file.
		file := (&model_starlark_pb.FileBuilder{}).
			SetLabel("@@main+//:foo.txt").
			SetOwner((&model_starlark_pb.File_OwnerBuilder{}).SetTargetName("foo").Build())
		depset := (&model_starlark_pb.DepsetBuilder{}).
			SetElements(protorecord.BuildRepeatedMessage(
				(&model_starlark_pb.ValueListBuilder{}).
					SetLeaf((&model_starlark_pb.ValueBuilder{}).SetFile(file.Build()).Build()).
					Build(),
			))
		fields := (&model_starlark_pb.Struct_FieldsBuilder{}).
			SetKeys(protorecord.BuildRepeatedString(fieldName)).
			SetValues(protorecord.BuildRepeatedMessage(
				(&model_starlark_pb.ValueListBuilder{}).
					SetLeaf((&model_starlark_pb.ValueBuilder{}).SetDepset(depset.Build()).Build()).
					Build(),
			))
		e.EXPECT().GetTargetProviderValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetProvider_KeyBuilder {
				return (&model_analysis_pb.TargetProvider_KeyBuilder{}).
					SetTarget((&model_analysis_pb.TargetIdBuilder{}).SetLabel("@@main+//:foo").Build()).
					SetProviderIdentifier(providerIdentifier)
			}),
		).Return(newBuilderView[model_analysis_pb.TargetProvider_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetProvider_ValueBuilder {
			return (&model_analysis_pb.TargetProvider_ValueBuilder{}).SetFields(fields.Build())
		}))
	}
	compute := func(e *MockTargetCompletionEnvironmentForTesting, outputs *model_analysis_pb.OutputSelectionBuilder) (model_analysis.PatchedTargetCompletionValue[model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeTargetCompletionValue(
			ctx,
			newBuilderView[model_analysis_pb.TargetCompletion_KeyView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetCompletion_KeyBuilder {
				return (&model_analysis_pb.TargetCompletion_KeyBuilder{}).
					SetTarget((&model_analysis_pb.TargetIdBuilder{}).SetLabel("@@main+//:foo").Build()).
					SetOutputs(outputs.Build())
			}),
			e,
		)
	}

	const (
		defaultInfo     = "@@builtins_core+//:exports.bzl%DefaultInfo"
		outputGroupInfo = "@@builtins_core+//:exports.bzl%OutputGroupInfo"
	)

	t.Run("Build", func(t *testing.T) {
		// By default, the files in the selected outputs are
		// built.
		e := newEnvironment()
		expectTargetProvider(e, defaultInfo, "files")
		e.EXPECT().CaptureExistingObject(gomock.Any()).AnyTimes()
		e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).
			Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{}, true)
		e.EXPECT().GetFileRootValue(gomock.Any()).
			Return(model_core.Message[model_analysis_pb.FileRoot_ValueView, model_core.CreatedObjectTree]{})

		_, err := compute(e, (&model_analysis_pb.OutputSelectionBuilder{}).
			SetDefaultInfoFiles(true))
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("AnalyzeOnly", func(t *testing.T) {
		// Output groups that are provided should be reported,
		// but no files should be built.
		e := newEnvironment()
		expectTargetProvider(e, defaultInfo, "files")
		expectTargetProvider(e, outputGroupInfo, "b")

		value, err := compute(e, (&model_analysis_pb.OutputSelectionBuilder{}).
			SetDefaultInfoFiles(true).
			SetOutputGroups(protorecord.BuildRepeatedString("a", "b")).
			SetAnalyzeOnly(true))
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetCompletion_ValueBuilder {
			return (&model_analysis_pb.TargetCompletion_ValueBuilder{}).
				SetProvidedOutputGroups(protorecord.BuildRepeatedString("b"))
		}, value)
	})

	t.Run("AnalyzeOnlyWithoutOutputs", func(t *testing.T) {
		// Targets should also be analyzed if no outputs are
		// selected.
		e := newEnvironment()
		expectTargetProvider(e, defaultInfo, "files")

		_, err := compute(e, (&model_analysis_pb.OutputSelectionBuilder{}).
			SetAnalyzeOnly(true))
		require.NoError(t, err)
	})
}
