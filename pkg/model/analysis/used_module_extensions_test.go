package analysis_test

import (
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestUsedModuleExtensions(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	compute := func(t *testing.T, starlarkValueEncoders *model_analysis.StarlarkValueEncoders[model_core.CreatedObjectTree, model_core.CreatedObjectTree], rootModuleDotBazel string) (model_analysis.PatchedUsedModuleExtensionsValue[model_core.CreatedObjectTree], error) {
		e := NewMockUsedModuleExtensionsEnvironmentForTesting(ctrl)
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(starlarkValueEncoders, true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(bct.newFileReader(), true).AnyTimes()
		e.EXPECT().GetFileCreationParametersObject(gomock.Any()).Return(bct.newFileCreationParameters(), true).AnyTimes()
		e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).DoAndReturn(createdObjectTreeCapturer{}.CaptureCreatedObject).AnyTimes()
		e.EXPECT().GetModulesWithMultipleVersionsObject(gomock.Any()).Return(map[label.Module]model_analysis.OverrideVersions{}, true)
		e.EXPECT().GetRootModuleValue(gomock.Any()).
			Return(testMessageBuilderView[model_analysis_pb.RootModule_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](
				(&model_analysis_pb.RootModule_ValueBuilder{}).SetRootModuleName("my_module"),
			)))
		for moduleInstance, contents := range map[string]string{
			"my_module+":   rootModuleDotBazel,
			"bazel_tools+": "module(name = \"bazel_tools\")\nbazel_tools_ext = use_extension(\"//:extensions.bzl\", \"bazel_tools_ext\")\n",
		} {
			e.EXPECT().GetModuleDotBazelContentsValue(
				eqKey((&model_analysis_pb.ModuleDotBazelContents_KeyBuilder{}).SetModuleInstance(moduleInstance)),
			).Return(newTestModuleDotBazelContentsValue(contents))
		}
		return bct.computer.ComputeUsedModuleExtensionsValue(
			ctx,
			testBuilderView[model_analysis_pb.UsedModuleExtensions_KeyView](&model_analysis_pb.UsedModuleExtensions_KeyBuilder{}),
			e,
		)
	}

	t.Run("Tags", func(t *testing.T) {
		// Module extensions are sorted by name. The tag classes
		// of each user are sorted by name, while tags are kept
		// in the order in which they are declared.
		value, err := compute(t, bct.newStarlarkValueEncoders(), `module(name = "my_module")
b_ext = use_extension("//:extensions.bzl", "b_ext")
b_ext.second(name = "x")
b_ext.first(name = "y")
b_ext.second(name = "z")
a_ext = use_extension("//:extensions.bzl", "a_ext", dev_dependency = True)
a_ext.first(name = "w")
`)
		require.NoError(t, err)

		newTag := func(name string, isDevDependency bool) protorecord.Built[model_analysis_pb.ModuleExtension_TagView] {
			return (&model_analysis_pb.ModuleExtension_TagBuilder{}).
				SetAttrs((&model_starlark_pb.Struct_FieldsBuilder{}).
					SetKeys(protorecord.BuildRepeatedString("name")).
					SetValues(protorecord.BuildRepeatedMessage(
						(&model_starlark_pb.ValueListBuilder{}).SetLeaf(newStringValue(name).Build()).Build(),
					)).Build()).
				SetIsDevDependency(isDevDependency).
				Build()
		}
		newUser := func(moduleInstance string, isRoot bool, tagClasses ...protorecord.Built[model_analysis_pb.ModuleExtension_TagClassView]) protorecord.Built[model_analysis_pb.ModuleExtension_UserView] {
			return (&model_analysis_pb.ModuleExtension_UserBuilder{}).
				SetModuleInstance(moduleInstance).
				SetIsRoot(isRoot).
				SetTagClasses(protorecord.BuildRepeatedMessage(tagClasses...)).
				Build()
		}
		newTagClass := func(name string, tags ...protorecord.Built[model_analysis_pb.ModuleExtension_TagView]) protorecord.Built[model_analysis_pb.ModuleExtension_TagClassView] {
			return (&model_analysis_pb.ModuleExtension_TagClassBuilder{}).
				SetName(name).
				SetTags(protorecord.BuildRepeatedMessage(tags...)).
				Build()
		}
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.UsedModuleExtensions_ValueBuilder {
			return (&model_analysis_pb.UsedModuleExtensions_ValueBuilder{}).
				SetModuleExtensions(protorecord.BuildRepeatedMessage(
					(&model_analysis_pb.ModuleExtensionBuilder{}).
						SetIdentifier("@@bazel_tools+//:extensions.bzl%bazel_tools_ext").
						SetUsers(protorecord.BuildRepeatedMessage(newUser("bazel_tools+", false))).
						Build(),
					(&model_analysis_pb.ModuleExtensionBuilder{}).
						SetIdentifier("@@my_module+//:extensions.bzl%a_ext").
						SetUsers(protorecord.BuildRepeatedMessage(newUser(
							"my_module+",
							true,
							newTagClass("first", newTag("w", true)),
						))).
						Build(),
					(&model_analysis_pb.ModuleExtensionBuilder{}).
						SetIdentifier("@@my_module+//:extensions.bzl%b_ext").
						SetUsers(protorecord.BuildRepeatedMessage(newUser(
							"my_module+",
							true,
							newTagClass("first", newTag("y", false)),
							newTagClass("second", newTag("x", false), newTag("z", false)),
						))).
						SetRootModuleHasNonDevDependency(true).
						Build(),
				))
		}, value)
	})

	t.Run("TagReferencingObjects", func(t *testing.T) {
		// Attributes of tags may contain values that are too
		// large to be stored inline, such as long lists. The
		// value should reference the objects containing them.
		starlarkValueEncoders := bct.newStarlarkValueEncoders()
		value, err := compute(t, starlarkValueEncoders, `module(name = "my_module")
ext = use_extension("//:extensions.bzl", "ext")
ext.tag(values = ["`+strings.Repeat("x", 100)+`"] * 1000)
`)
		require.NoError(t, err)

		_, metadata := value.Patcher.SortAndSetReferences()
		require.NotEmpty(t, metadata)
		m := model_core.NewMessage(
			util.Must(protorecord.Parse[model_analysis_pb.UsedModuleExtensions_ValueView](
				util.Must(protorecord.Marshal(protorecord.BuildPayload[protorecord.Message](value.Message))),
				len(metadata),
			)),
			object.OutgoingReferencesList[model_core.CreatedObjectTree](metadata),
		)
		moduleExtension := m.Message.GetModuleExtensions().At(1)
		require.Equal(t, "@@my_module+//:extensions.bzl%ext", moduleExtension.GetIdentifier())
		tag := moduleExtension.GetUsers().At(0).GetTagClasses().At(0).GetTags().At(0)

		elementsCount := 0
		var errIter error
		for name, field := range model_starlark.AllStructFields(ctx, starlarkValueEncoders.Readers.ListView, model_core.Nested(m, tag.GetAttrs()), &errIter) {
			require.Equal(t, "values", name)
			for range model_starlark.AllListLeafElements(ctx, starlarkValueEncoders.Readers.ListView, model_core.Nested(field, field.Message.GetList().GetElements()), &errIter) {
				elementsCount++
			}
		}
		require.NoError(t, errIter)
		require.Equal(t, 1000, elementsCount)
	})
}
