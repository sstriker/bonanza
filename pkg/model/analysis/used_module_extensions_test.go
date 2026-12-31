package analysis_test

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_analysis "bonanza.build/pkg/model/analysis"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_encoding "bonanza.build/pkg/model/encoding"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"golang.org/x/sync/semaphore"

	"go.uber.org/mock/gomock"
)

// usedModuleExtensionsTester computes values of UsedModuleExtensions
// for a root module whose MODULE.bazel file has given contents.
type usedModuleExtensionsTester struct {
	*baseComputerTester
	ctrl                  *gomock.Controller
	analysisEncoders      *model_analysis.Encoders[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
	starlarkValueEncoders *model_analysis.StarlarkValueEncoders[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
}

func newUsedModuleExtensionsTester(ctrl *gomock.Controller) *usedModuleExtensionsTester {
	bct := newBaseComputerTester(ctrl)
	return &usedModuleExtensionsTester{
		baseComputerTester:    bct,
		ctrl:                  ctrl,
		analysisEncoders:      bct.newAnalysisEncoders(),
		starlarkValueEncoders: bct.newStarlarkValueEncoders(),
	}
}

func (umet *usedModuleExtensionsTester) compute(ctx context.Context, rootModuleDotBazel string) (model_analysis.PatchedUsedModuleExtensionsValue[model_core.CreatedObjectTree], error) {
	e := NewMockUsedModuleExtensionsEnvironmentForTesting(umet.ctrl)
	e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(umet.analysisEncoders, true).AnyTimes()
	e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(umet.starlarkValueEncoders, true).AnyTimes()
	e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(umet.newFileReader(), true).AnyTimes()
	e.EXPECT().GetFileCreationParametersObject(gomock.Any()).Return(umet.newFileCreationParameters(), true).AnyTimes()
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
	return umet.computer.ComputeUsedModuleExtensionsValue(
		ctx,
		testBuilderView[model_analysis_pb.UsedModuleExtensions_KeyView](&model_analysis_pb.UsedModuleExtensions_KeyBuilder{}),
		e,
	)
}

// newManyModuleExtensionsModuleDotBazel returns the contents of a
// MODULE.bazel file of a root module that uses a given number of module
// extensions, each having a single tag. These are named "ext_10000",
// "ext_10001", etc., so that their names sort numerically.
func newManyModuleExtensionsModuleDotBazel(count int) string {
	return fmt.Sprintf(
		"module(name = \"my_module\")\n[use_extension(\"//:extensions.bzl\", \"ext_\" + str(10000 + i)).tag(value = \"%s\") for i in range(%d)]\n",
		strings.Repeat("x", 100),
		count,
	)
}

// readTestModuleExtensions returns all module extensions contained in a
// value of UsedModuleExtensions, which may be spread out across multiple
// objects.
func readTestModuleExtensions(t *testing.T, analysisReaders *model_analysis.Readers[model_core.CreatedObjectTree], value model_core.Message[model_analysis_pb.UsedModuleExtensions_ValueView, model_core.CreatedObjectTree]) []model_core.Message[model_analysis_pb.ModuleExtensionView, model_core.CreatedObjectTree] {
	t.Helper()
	var moduleExtensions []model_core.Message[model_analysis_pb.ModuleExtensionView, model_core.CreatedObjectTree]
	var errIter error
	for moduleExtension := range btree.AllLeaves(t.Context(), analysisReaders.UsedModuleExtensionsModuleExtension, model_core.Nested(value, value.Message.GetModuleExtensions()), &errIter) {
		moduleExtensions = append(moduleExtensions, moduleExtension)
	}
	require.NoError(t, errIter)
	return moduleExtensions
}

func TestUsedModuleExtensions(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)

	t.Run("Tags", func(t *testing.T) {
		// Module extensions are sorted by name. The tag classes
		// of each user are sorted by name, while tags are kept
		// in the order in which they are declared. As the lists
		// of module extensions and tags are small, they are
		// stored in the value itself.
		value, err := newUsedModuleExtensionsTester(ctrl).compute(ctx, `module(name = "my_module")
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
		newTagClass := func(name string, tags ...protorecord.Built[model_analysis_pb.ModuleExtension_TagView]) protorecord.Built[model_analysis_pb.ModuleExtension_TagClassView] {
			tagNodes := make([]protorecord.Built[model_analysis_pb.ModuleExtension_TagClass_TagNodeView], 0, len(tags))
			for _, tag := range tags {
				tagNodes = append(tagNodes, (&model_analysis_pb.ModuleExtension_TagClass_TagNodeBuilder{}).SetLeaf(tag).Build())
			}
			return (&model_analysis_pb.ModuleExtension_TagClassBuilder{}).
				SetName(name).
				SetTags(protorecord.BuildRepeatedMessage(tagNodes...)).
				Build()
		}
		newUser := func(moduleInstance string, isRoot bool, tagClasses ...protorecord.Built[model_analysis_pb.ModuleExtension_TagClassView]) protorecord.Built[model_analysis_pb.ModuleExtension_UserView] {
			return (&model_analysis_pb.ModuleExtension_UserBuilder{}).
				SetModuleInstance(moduleInstance).
				SetIsRoot(isRoot).
				SetTagClasses(protorecord.BuildRepeatedMessage(tagClasses...)).
				Build()
		}
		newModuleExtensionNode := func(moduleExtension *model_analysis_pb.ModuleExtensionBuilder) protorecord.Built[model_analysis_pb.UsedModuleExtensions_Value_ModuleExtensionNodeView] {
			return (&model_analysis_pb.UsedModuleExtensions_Value_ModuleExtensionNodeBuilder{}).
				SetLeaf(moduleExtension.Build()).
				Build()
		}
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.UsedModuleExtensions_ValueBuilder {
			return (&model_analysis_pb.UsedModuleExtensions_ValueBuilder{}).
				SetModuleExtensions(protorecord.BuildRepeatedMessage(
					newModuleExtensionNode((&model_analysis_pb.ModuleExtensionBuilder{}).
						SetIdentifier("@@bazel_tools+//:extensions.bzl%bazel_tools_ext").
						SetUsers(protorecord.BuildRepeatedMessage(newUser("bazel_tools+", false)))),
					newModuleExtensionNode((&model_analysis_pb.ModuleExtensionBuilder{}).
						SetIdentifier("@@my_module+//:extensions.bzl%a_ext").
						SetUsers(protorecord.BuildRepeatedMessage(newUser(
							"my_module+",
							true,
							newTagClass("first", newTag("w", true)),
						)))),
					newModuleExtensionNode((&model_analysis_pb.ModuleExtensionBuilder{}).
						SetIdentifier("@@my_module+//:extensions.bzl%b_ext").
						SetUsers(protorecord.BuildRepeatedMessage(newUser(
							"my_module+",
							true,
							newTagClass("first", newTag("y", false)),
							newTagClass("second", newTag("x", false), newTag("z", false)),
						))).
						SetRootModuleHasNonDevDependency(true)),
				))
		}, value)
	})

	t.Run("TagReferencingObjects", func(t *testing.T) {
		// Attributes of tags may contain values that are too
		// large to be stored inline, such as long lists. The
		// value should reference the objects containing them.
		umet := newUsedModuleExtensionsTester(ctrl)
		value, err := umet.compute(ctx, `module(name = "my_module")
ext = use_extension("//:extensions.bzl", "ext")
ext.tag(values = ["`+strings.Repeat("x", 100)+`"] * 1000)
`)
		require.NoError(t, err)

		m := requireMultipleObjects[model_analysis_pb.UsedModuleExtensions_ValueView](t, value)
		moduleExtension := m.Message.GetModuleExtensions().At(1).GetLeaf()
		require.Equal(t, "@@my_module+//:extensions.bzl%ext", moduleExtension.GetIdentifier())
		tag := moduleExtension.GetUsers().At(0).GetTagClasses().At(0).GetTags().At(0).GetLeaf()

		elementsCount := 0
		var errIter error
		for name, field := range model_starlark.AllStructFields(ctx, umet.starlarkValueEncoders.Readers.ListView, model_core.Nested(m, tag.GetAttrs()), &errIter) {
			require.Equal(t, "values", name)
			for range model_starlark.AllListLeafElements(ctx, umet.starlarkValueEncoders.Readers.ListView, model_core.Nested(field, field.Message.GetList().GetElements()), &errIter) {
				elementsCount++
			}
		}
		require.NoError(t, errIter)
		require.Equal(t, 1000, elementsCount)
	})

	t.Run("MaximumObjectSize", func(t *testing.T) {
		// A root module using so many module extensions that
		// the list of module extensions would exceed the
		// maximum object size if stored in the value itself.
		umet := newUsedModuleExtensionsTester(ctrl)
		value, err := umet.compute(ctx, newManyModuleExtensionsModuleDotBazel(15000))
		require.NoError(t, err)

		m := requireMultipleObjects[model_analysis_pb.UsedModuleExtensions_ValueView](t, value)
		moduleExtensions := readTestModuleExtensions(t, &umet.analysisEncoders.Readers, m)
		require.Len(t, moduleExtensions, 15001)
		require.Equal(t, "@@bazel_tools+//:extensions.bzl%bazel_tools_ext", moduleExtensions[0].Message.GetIdentifier())
		sizeBytes := 0
		for i, moduleExtension := range moduleExtensions[1:] {
			require.Equal(t, fmt.Sprintf("@@my_module+//:extensions.bzl%%ext_%d", 10000+i), moduleExtension.Message.GetIdentifier())
			sizeBytes += len(moduleExtension.Message.Raw())
		}
		require.Greater(t, sizeBytes, object.SHA256V1ReferenceFormat.GetMaximumObjectSizeBytes())
	})

	t.Run("ManyTags", func(t *testing.T) {
		// A module declaring so many tags for a single module
		// extension that the module extension would exceed the
		// maximum object size if its tags were stored in it.
		umet := newUsedModuleExtensionsTester(ctrl)
		value, err := umet.compute(ctx, `module(name = "my_module")
ext = use_extension("//:extensions.bzl", "ext")
[ext.tag(value = "`+strings.Repeat("x", 60)+`" + str(i)) for i in range(33000)]
`)
		require.NoError(t, err)

		m := requireMultipleObjects[model_analysis_pb.UsedModuleExtensions_ValueView](t, value)
		moduleExtensions := readTestModuleExtensions(t, &umet.analysisEncoders.Readers, m)
		require.Len(t, moduleExtensions, 2)
		moduleExtension := moduleExtensions[1]
		require.Equal(t, "@@my_module+//:extensions.bzl%ext", moduleExtension.Message.GetIdentifier())
		tagClass := moduleExtension.Message.GetUsers().At(0).GetTagClasses().At(0)
		require.Equal(t, "tag", tagClass.GetName())

		i := 0
		sizeBytes := 0
		var errIter error
		for tag := range btree.AllLeaves(ctx, umet.analysisEncoders.Readers.ModuleExtensionTagClassTag, model_core.Nested(moduleExtension, tagClass.GetTags()), &errIter) {
			for name, field := range model_starlark.AllStructFields(ctx, umet.starlarkValueEncoders.Readers.ListView, model_core.Nested(tag, tag.Message.GetAttrs()), &errIter) {
				require.Equal(t, "value", name)
				requireEqualBuilderView(t, newStringValue(strings.Repeat("x", 60)+strconv.Itoa(i)), field.Message)
			}
			i++
			sizeBytes += len(tag.Message.Raw())
		}
		require.NoError(t, errIter)
		require.Equal(t, 33000, i)
		require.Greater(t, sizeBytes, object.SHA256V1ReferenceFormat.GetMaximumObjectSizeBytes())
	})

	t.Run("AnalysisEncoders", func(t *testing.T) {
		// Objects containing module extensions and tags are
		// created using the analysis encoders, while the
		// attributes of tags are encoded using the Starlark value
		// encoders. Use encoders that differ from each other, so
		// that creating objects using the wrong encoders causes
		// reading to fail.
		umet := newUsedModuleExtensionsTester(ctrl)
		umet.analysisEncoders = umet.newEncryptingAnalysisEncoders("0123456789abcdef")
		umet.starlarkValueEncoders = umet.newEncryptingStarlarkValueEncoders("fedcba9876543210")
		value, err := umet.compute(
			ctx,
			newManyModuleExtensionsModuleDotBazel(2000)+`ext = use_extension("//:extensions.bzl", "ext_99999")
ext.large(values = ["`+strings.Repeat("x", 100)+`"] * 1000)
[ext.small(value = "`+strings.Repeat("x", 100)+`" + str(i)) for i in range(1000)]
`,
		)
		require.NoError(t, err)

		m := requireMultipleObjects[model_analysis_pb.UsedModuleExtensions_ValueView](t, value)
		moduleExtensions := readTestModuleExtensions(t, &umet.analysisEncoders.Readers, m)
		require.Len(t, moduleExtensions, 2002)
		moduleExtension := moduleExtensions[2001]
		require.Equal(t, "@@my_module+//:extensions.bzl%ext_99999", moduleExtension.Message.GetIdentifier())
		tagClasses := moduleExtension.Message.GetUsers().At(0).GetTagClasses()
		require.Equal(t, "large", tagClasses.At(0).GetName())
		require.Equal(t, "small", tagClasses.At(1).GetName())

		elementsCount := 0
		var errIter error
		for tag := range btree.AllLeaves(ctx, umet.analysisEncoders.Readers.ModuleExtensionTagClassTag, model_core.Nested(moduleExtension, tagClasses.At(0).GetTags()), &errIter) {
			for _, field := range model_starlark.AllStructFields(ctx, umet.starlarkValueEncoders.Readers.ListView, model_core.Nested(tag, tag.Message.GetAttrs()), &errIter) {
				for range model_starlark.AllListLeafElements(ctx, umet.starlarkValueEncoders.Readers.ListView, model_core.Nested(field, field.Message.GetList().GetElements()), &errIter) {
					elementsCount++
				}
			}
		}
		require.NoError(t, errIter)
		require.Equal(t, 1000, elementsCount)

		// The tags of the second tag class are spread out
		// across multiple objects.
		smallTags := model_core.Nested(moduleExtension, tagClasses.At(1).GetTags())
		require.Equal(t, model_core_btree_pb.Node_Parent_case, smallTags.Message.At(0).WhichLevel())
		tagsCount := 0
		for range btree.AllLeaves(ctx, umet.analysisEncoders.Readers.ModuleExtensionTagClassTag, smallTags, &errIter) {
			tagsCount++
		}
		require.NoError(t, errIter)
		require.Equal(t, 1000, tagsCount)
	})
}

func TestUsedModuleExtension(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)

	lookup := func(t *testing.T, umet *usedModuleExtensionsTester, usedModuleExtensions model_core.Message[model_analysis_pb.UsedModuleExtensions_ValueView, model_core.CreatedObjectTree], moduleExtension string) (model_analysis.PatchedUsedModuleExtensionValue[model_core.CreatedObjectTree], error) {
		e := NewMockUsedModuleExtensionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(umet.analysisEncoders, true).AnyTimes()
		e.EXPECT().GetUsedModuleExtensionsValue(gomock.Any()).Return(usedModuleExtensions)
		e.EXPECT().CaptureExistingObject(gomock.Any()).DoAndReturn(createdObjectTreeCapturer{}.CaptureExistingObject).AnyTimes()
		return umet.computer.ComputeUsedModuleExtensionValue(
			ctx,
			testBuilderView[model_analysis_pb.UsedModuleExtension_KeyView]((&model_analysis_pb.UsedModuleExtension_KeyBuilder{}).
				SetModuleExtension(moduleExtension)),
			e,
		)
	}

	t.Run("MultipleObjects", func(t *testing.T) {
		// Module extensions should be found by name, even if
		// the list of module extensions is spread out across
		// multiple objects.
		umet := newUsedModuleExtensionsTester(ctrl)
		value, err := umet.compute(ctx, newManyModuleExtensionsModuleDotBazel(2000))
		require.NoError(t, err)
		usedModuleExtensions := requireMultipleObjects[model_analysis_pb.UsedModuleExtensions_ValueView](t, value)

		for _, name := range []string{"bazel_tools_ext", "ext_10000", "ext_11000", "ext_11999"} {
			identifier := util.Must(label.NewCanonicalStarlarkIdentifier("@@my_module+//:extensions.bzl%" + name))
			if name == "bazel_tools_ext" {
				identifier = util.Must(label.NewCanonicalStarlarkIdentifier("@@bazel_tools+//:extensions.bzl%" + name))
			}
			usedModuleExtension, err := lookup(t, umet, usedModuleExtensions, identifier.ToModuleExtension().String())
			require.NoError(t, err)
			require.Equal(t, identifier.String(), testBuilderView[model_analysis_pb.UsedModuleExtension_ValueView](usedModuleExtension.Message).GetModuleExtension().GetIdentifier())
		}

		for _, identifier := range []string{
			"@@a+//:extensions.bzl%ext",
			"@@my_module+//:extensions.bzl%ext_12000",
			"@@my_module+//:other.bzl%ext_10000",
			"@@zzz+//:extensions.bzl%ext",
		} {
			_, err := lookup(t, umet, usedModuleExtensions, util.Must(label.NewCanonicalStarlarkIdentifier(identifier)).ToModuleExtension().String())
			require.EqualError(t, err, "module extension not found")
		}
	})

	t.Run("InvalidIdentifier", func(t *testing.T) {
		// The name of a module extension is derived from its
		// identifier. Identifiers that are invalid should cause
		// lookups to fail.
		umet := newUsedModuleExtensionsTester(ctrl)
		_, err := lookup(t, umet, newBuilderView[model_analysis_pb.UsedModuleExtensions_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.UsedModuleExtensions_ValueBuilder {
			return (&model_analysis_pb.UsedModuleExtensions_ValueBuilder{}).
				SetModuleExtensions(protorecord.BuildRepeatedMessage(
					(&model_analysis_pb.UsedModuleExtensions_Value_ModuleExtensionNodeBuilder{}).
						SetLeaf((&model_analysis_pb.ModuleExtensionBuilder{}).
							SetIdentifier("invalid").
							Build()).
						Build(),
				))
		}), "my_module++abcdef+ext")
		require.ErrorContains(t, err, "invalid module extension Starlark identifier \"invalid\"")
	})
}

// leakCheckingUsedModuleExtensionsEnvironment is an environment for
// computing UsedModuleExtensions that keeps track of the reference
// metadata of all objects that are created. MODULE.bazel files that are
// not provided are reported as not being available yet.
type leakCheckingUsedModuleExtensionsEnvironment struct {
	missingUsedModuleExtensionsEnvironment
	*model_core.LeakCheckingObjectManager[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
	baseComputerTester    *baseComputerTester
	analysisEncoders      *model_analysis.Encoders[model_core.CreatedObjectTree, leakCheckingMetadata]
	starlarkValueEncoders *model_analysis.StarlarkValueEncoders[model_core.CreatedObjectTree, leakCheckingMetadata]
	moduleDotBazels       map[string]string
}

type (
	leakCheckingMetadata = *model_core.LeakCheckingReferenceMetadata[model_core.CreatedObjectTree]

	// missingUsedModuleExtensionsEnvironment embeds the interface at
	// one level deeper, so that the methods of
	// leakCheckingUsedModuleExtensionsEnvironment take precedence.
	missingUsedModuleExtensionsEnvironment struct {
		model_analysis.UsedModuleExtensionsEnvironment[model_core.CreatedObjectTree, leakCheckingMetadata]
	}
)

func (e *leakCheckingUsedModuleExtensionsEnvironment) GetAnalysisEncodersObject(*model_analysis_pb.AnalysisEncoders_KeyBuilder) (*model_analysis.Encoders[model_core.CreatedObjectTree, leakCheckingMetadata], bool) {
	return e.analysisEncoders, true
}

func (e *leakCheckingUsedModuleExtensionsEnvironment) GetStarlarkValueEncodersObject(*model_analysis_pb.StarlarkValueEncoders_KeyBuilder) (*model_analysis.StarlarkValueEncoders[model_core.CreatedObjectTree, leakCheckingMetadata], bool) {
	return e.starlarkValueEncoders, true
}

func (e *leakCheckingUsedModuleExtensionsEnvironment) GetFileAccessParametersObject(*model_analysis_pb.FileAccessParameters_KeyBuilder) (*model_filesystem.FileReader[model_core.CreatedObjectTree], bool) {
	return e.baseComputerTester.newFileReader(), true
}

func (e *leakCheckingUsedModuleExtensionsEnvironment) GetFileCreationParametersObject(*model_analysis_pb.FileCreationParameters_KeyBuilder) (*model_filesystem.FileCreationParameters, bool) {
	return e.baseComputerTester.newFileCreationParameters(), true
}

func (leakCheckingUsedModuleExtensionsEnvironment) GetModulesWithMultipleVersionsObject(*model_analysis_pb.ModulesWithMultipleVersions_KeyBuilder) (map[label.Module]model_analysis.OverrideVersions, bool) {
	return map[label.Module]model_analysis.OverrideVersions{}, true
}

func (leakCheckingUsedModuleExtensionsEnvironment) GetRootModuleValue(*model_analysis_pb.RootModule_KeyBuilder) model_core.Message[model_analysis_pb.RootModule_ValueView, model_core.CreatedObjectTree] {
	return testMessageBuilderView[model_analysis_pb.RootModule_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](
		(&model_analysis_pb.RootModule_ValueBuilder{}).SetRootModuleName("my_module"),
	))
}

func (e *leakCheckingUsedModuleExtensionsEnvironment) GetModuleDotBazelContentsValue(key *model_analysis_pb.ModuleDotBazelContents_KeyBuilder) model_core.Message[model_analysis_pb.ModuleDotBazelContents_ValueView, model_core.CreatedObjectTree] {
	contents, ok := e.moduleDotBazels[testBuilderView[model_analysis_pb.ModuleDotBazelContents_KeyView](key).GetModuleInstance()]
	if !ok {
		return model_core.Message[model_analysis_pb.ModuleDotBazelContents_ValueView, model_core.CreatedObjectTree]{}
	}
	return newTestModuleDotBazelContentsValue(contents)
}

var errCaptureFailed = errors.New("failed to capture object")

// failingCreatedObjectTreeCapturer is identical to
// createdObjectTreeCapturer, except that it fails to capture one of the
// objects that is created.
type failingCreatedObjectTreeCapturer struct {
	createdObjectTreeCapturer
	capturesUntilFailure int
}

func (c *failingCreatedObjectTreeCapturer) CaptureCreatedObject(ctx context.Context, createdObject model_core.CreatedObject[model_core.CreatedObjectTree]) (model_core.CreatedObjectTree, error) {
	c.capturesUntilFailure--
	if c.capturesUntilFailure == 0 {
		return model_core.CreatedObjectTree{}, errCaptureFailed
	}
	return c.createdObjectTreeCapturer.CaptureCreatedObject(ctx, createdObject)
}

func TestUsedModuleExtensionsLeaks(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)
	bzlFileBuiltins, buildFileBuiltins := model_starlark.GetBuiltins[model_core.CreatedObjectTree, leakCheckingMetadata]()
	computer := model_analysis.NewBaseComputer[model_core.CreatedObjectTree, leakCheckingMetadata](
		bct.parsedObjectPoolIngester,
		object.SHA256V1ReferenceFormat,
		util.Must(chunking.NewParameters(32*1024, 8*32*1024, object.SHA256V1ReferenceFormat)),
		bct.filePool,
		NewMockExecutionClientForTesting(ctrl),
		bzlFileBuiltins,
		buildFileBuiltins,
		semaphore.NewWeighted(1),
		model_encoding.NewBinaryEncoderFactory(true),
	)
	analysisEncoders, err := computer.ComputeAnalysisEncodersObject(
		model_core.NewSimpleMessage[model_core.CreatedObjectTree](
			testBuilderView[model_analysis_pb.AnalysisEncoders_ValueView](&model_analysis_pb.AnalysisEncoders_ValueBuilder{}),
		),
	)
	require.NoError(t, err)
	starlarkValueEncoders, err := computer.ComputeStarlarkValueEncodersObject(
		model_core.NewSimpleMessage[model_core.CreatedObjectTree](
			testBuilderView[model_analysis_pb.StarlarkValueEncoders_ValueView](
				(&model_analysis_pb.StarlarkValueEncoders_ValueBuilder{}).SetFileAccessParameters((&model_filesystem_pb.FileAccessParametersBuilder{}).Build()),
			),
		),
	)
	require.NoError(t, err)

	// The attribute of the first tag of "ext" is too large to be
	// stored inline, meaning that the tag references objects. The
	// lists of module extensions and of tags of "ext" are both
	// spread out across multiple objects.
	rootModuleDotBazel := newManyModuleExtensionsModuleDotBazel(500) + `ext = use_extension("//:extensions.bzl", "ext")
ext.tag(values = ["` + strings.Repeat("x", 100) + `"] * 1000)
[ext.tag(values = ["` + strings.Repeat("x", 100) + `"]) for i in range(500)]
`
	compute := func(base model_core.ObjectManager[model_core.CreatedObjectTree, model_core.CreatedObjectTree], moduleDotBazels map[string]string) (*model_core.LeakCheckingObjectManager[model_core.CreatedObjectTree, model_core.CreatedObjectTree], model_analysis.PatchedUsedModuleExtensionsValue[leakCheckingMetadata], error) {
		objectManager := model_core.NewLeakCheckingObjectManager[model_core.CreatedObjectTree, model_core.CreatedObjectTree](base, true)
		value, err := computer.ComputeUsedModuleExtensionsValue(
			ctx,
			testBuilderView[model_analysis_pb.UsedModuleExtensions_KeyView](&model_analysis_pb.UsedModuleExtensions_KeyBuilder{}),
			&leakCheckingUsedModuleExtensionsEnvironment{
				LeakCheckingObjectManager: objectManager,
				baseComputerTester:        bct,
				analysisEncoders:          analysisEncoders,
				starlarkValueEncoders:     starlarkValueEncoders,
				moduleDotBazels:           moduleDotBazels,
			},
		)
		return objectManager, value, err
	}

	t.Run("Success", func(t *testing.T) {
		// All objects should be referenced by the value.
		objectManager, value, err := compute(createdObjectTreeCapturer{}, map[string]string{
			"my_module+":   rootModuleDotBazel,
			"bazel_tools+": "module(name = \"bazel_tools\")\n",
		})
		require.NoError(t, err)
		require.NotEqual(t, 0, objectManager.GetCurrentValidMetadataCount())
		value.Discard()
		require.Equal(t, 0, objectManager.GetCurrentValidMetadataCount(), objectManager.FormatLeaks())
	})

	t.Run("MissingDependency", func(t *testing.T) {
		// If some MODULE.bazel files are not available yet, the
		// tags of modules that were visited should be
		// discarded. Otherwise the leak checker turns the
		// restart into a failure.
		objectManager, _, err := compute(createdObjectTreeCapturer{}, map[string]string{
			"my_module+": rootModuleDotBazel,
		})
		require.ErrorIs(t, err, evaluation.ErrMissingDependency)
		require.Equal(t, 0, objectManager.GetCurrentValidMetadataCount(), objectManager.FormatLeaks())
	})

	t.Run("CaptureFailure", func(t *testing.T) {
		// Fail to capture each of the objects that is created.
		// Objects that were captured up to that point should be
		// discarded.
		for attempt := 1; ; attempt++ {
			objectManager, value, err := compute(&failingCreatedObjectTreeCapturer{capturesUntilFailure: attempt}, map[string]string{
				"my_module+":   rootModuleDotBazel,
				"bazel_tools+": "module(name = \"bazel_tools\")\n",
			})
			if err == nil {
				value.Discard()
				require.Greater(t, attempt, 1)
				return
			}
			require.ErrorContains(t, err, errCaptureFailed.Error())
			require.Equal(t, 0, objectManager.GetCurrentValidMetadataCount(), objectManager.FormatLeaks())
		}
	})
}
