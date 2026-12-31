package analysis_test

import (
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestModuleExtensionRepos(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)

	t.Run("TagsInOtherObjects", func(t *testing.T) {
		// If a module declares many tags, they are stored as a
		// B-tree by UsedModuleExtensions, whose root is copied
		// by UsedModuleExtension. Implementation functions of
		// module extensions should be provided with all tags, in
		// the order in which they were declared. Use encoders
		// that differ from each other, so that reading the
		// objects using the wrong encoders fails.
		identifier := util.Must(label.NewCanonicalStarlarkIdentifier("@@my_module+//:extensions.bzl%ext"))
		moduleExtension := identifier.ToModuleExtension().String()
		umet := newUsedModuleExtensionsTester(ctrl)
		umet.analysisEncoders = umet.newEncryptingAnalysisEncoders("0123456789abcdef")
		umet.starlarkValueEncoders = umet.newEncryptingStarlarkValueEncoders("fedcba9876543210")
		usedModuleExtensions, err := umet.compute(ctx, `module(name = "my_module")
ext = use_extension("//:extensions.bzl", "ext")
[ext.tag(value = "`+strings.Repeat("x", 100)+`" + str(i)) for i in range(1000)]
`)
		require.NoError(t, err)

		eExtension := NewMockUsedModuleExtensionEnvironmentForTesting(ctrl)
		eExtension.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(umet.analysisEncoders, true).AnyTimes()
		eExtension.EXPECT().GetUsedModuleExtensionsValue(gomock.Any()).
			Return(requireMultipleObjects[model_analysis_pb.UsedModuleExtensions_ValueView](t, usedModuleExtensions))
		eExtension.EXPECT().CaptureExistingObject(gomock.Any()).DoAndReturn(createdObjectTreeCapturer{}.CaptureExistingObject).AnyTimes()
		usedModuleExtension, err := umet.computer.ComputeUsedModuleExtensionValue(
			ctx,
			testBuilderView[model_analysis_pb.UsedModuleExtension_KeyView]((&model_analysis_pb.UsedModuleExtension_KeyBuilder{}).
				SetModuleExtension(moduleExtension)),
			eExtension,
		)
		require.NoError(t, err)
		usedModuleExtensionValue := requireMultipleObjects[model_analysis_pb.UsedModuleExtension_ValueView](t, usedModuleExtension)
		require.Equal(
			t,
			model_core_btree_pb.Node_Parent_case,
			usedModuleExtensionValue.Message.GetModuleExtension().GetUsers().At(0).GetTagClasses().At(0).GetTags().At(0).WhichLevel(),
		)

		implementation, program := compileTestBzlFunction(t, "@@my_module+//:extensions.bzl", `
def _impl(module_ctx):
    tags = module_ctx.modules[0].tags.tag
    for i, tag in enumerate(tags):
        if tag.value != "x" * 100 + str(i):
            fail("unexpected value of tag %d: %s" % (i, tag.value))
    fail("module extension was called with %d tags" % len(tags))
`, "_impl")
		e := NewMockModuleExtensionReposEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(umet.analysisEncoders, true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(umet.starlarkValueEncoders, true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(umet.newFileReader(), true).AnyTimes()
		e.EXPECT().GetFileCreationParametersObject(gomock.Any()).Return(umet.newFileCreationParameters(), true).AnyTimes()
		e.EXPECT().GetBuiltinsModuleNamesValue(gomock.Any()).
			Return(newBuilderView[model_analysis_pb.BuiltinsModuleNames_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.BuiltinsModuleNames_ValueBuilder {
				return &model_analysis_pb.BuiltinsModuleNames_ValueBuilder{}
			}))
		e.EXPECT().GetUsedModuleExtensionValue(
			eqKey((&model_analysis_pb.UsedModuleExtension_KeyBuilder{}).SetModuleExtension(moduleExtension)),
		).Return(usedModuleExtensionValue)
		e.EXPECT().GetRepoStrategyValue(
			eqKey((&model_analysis_pb.RepoStrategy_KeyBuilder{}).SetStarlarkIdentifier("ext")),
		).Return(newBuilderView[model_analysis_pb.RepoStrategy_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoStrategy_ValueBuilder {
			return (&model_analysis_pb.RepoStrategy_ValueBuilder{}).SetRepoPlatformName("linux")
		}))
		e.EXPECT().GetCompiledBzlFileGlobalValue(
			eqKey((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).SetIdentifier(identifier.String())),
		).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](model_core.Nested(implementation, (&model_analysis_pb.CompiledBzlFileGlobal_ValueBuilder{}).
			SetGlobal((&model_starlark_pb.ValueBuilder{}).
				SetModuleExtension((&model_starlark_pb.ModuleExtensionBuilder{}).
					SetImplementation(protorecordtest.EmbedWithSameLinks(implementation.Message)).
					SetTagClasses(protorecord.BuildRepeatedMessage((&model_starlark_pb.ModuleExtension_NamedTagClassBuilder{}).
						SetName("tag").
						SetTagClass((&model_starlark_pb.TagClassBuilder{}).
							SetAttrs(protorecord.BuildRepeatedMessage((&model_starlark_pb.NamedAttrBuilder{}).
								SetName("value").
								SetAttr((&model_starlark_pb.AttrBuilder{}).
									SetString_((&model_starlark_pb.Attr_StringTypeBuilder{}).Build()).Build()).Build())).Build()).Build())).Build()).Build()))))
		e.EXPECT().GetCompiledBzlFileValue(gomock.Any()).
			Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFile_ValueView](model_core.Nested(program, (&model_analysis_pb.CompiledBzlFile_ValueBuilder{}).
				SetCompiledProgram(protorecordtest.EmbedWithSameLinks(program.Message))))).AnyTimes()

		_, err = umet.computer.ComputeModuleExtensionReposValue(
			ctx,
			testBuilderView[model_analysis_pb.ModuleExtensionRepos_KeyView]((&model_analysis_pb.ModuleExtensionRepos_KeyBuilder{}).
				SetModuleExtension(moduleExtension)),
			e,
		)
		require.ErrorContains(t, err, "module extension was called with 1000 tags")
	})
}
