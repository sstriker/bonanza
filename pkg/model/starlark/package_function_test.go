package starlark_test

import (
	"testing"

	"bonanza.build/pkg/label"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestPackageFunction(t *testing.T) {
	// Bazel permits calling package() after targets have been
	// declared. Its defaults then also apply to the targets
	// declared before it, as Bazel only consults them when targets
	// are analyzed. Gazelle generates such BUILD files, e.g. for
	// github.com/google/safeopen.
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	encoder := model_encoding.NewChainedDeterministicBinaryEncoder(nil)
	_, buildFileBuiltins := model_starlark.GetBuiltins[object.LocalReference, model_core.CreatedObjectTree]()
	ruleIdentifier := util.Must(label.NewCanonicalStarlarkIdentifier("@@rules+//:defs.bzl%my_rule"))
	macroIdentifier := util.Must(label.NewCanonicalStarlarkIdentifier("@@rules+//:defs.bzl%my_macro"))
	predeclared := map[string]eval.Value{
		"alias":   buildFileBuiltins["alias"],
		"package": buildFileBuiltins["package"],
		"my_rule": model_starlark.NewRule(
			&ruleIdentifier,
			model_starlark.NewStarlarkRuleDefinition[object.LocalReference, model_core.CreatedObjectTree](
				/* attrs = */ nil,
				/* buildSetting = */ nil,
				/* cfg = */ nil,
				/* execGroups = */ nil,
				/* implementation = */ nil,
				/* initializer = */ nil,
				/* provides = */ nil,
				model_starlark_pb.Rule_Definition_NON_EXECUTABLE,
				/* subrules = */ nil,
			),
		),
		"my_macro": model_starlark.NewMacro(
			&macroIdentifier,
			model_starlark.NewStarlarkMacroDefinition[object.LocalReference, model_core.CreatedObjectTree](
				/* attrs = */ nil,
				/* implementation = */ nil,
				/* finalizer = */ false,
			),
		),
	}

	// execBuildFile executes a BUILD file in package @@main+//foo,
	// and finalizes the targets declared by it.
	execBuildFile := func(t *testing.T, source string) (*model_starlark.TargetRegistrar[object.LocalReference, model_core.CreatedObjectTree], error) {
		objectManager := NewMockObjectManagerForTesting(ctrl)
		targetRegistrar := model_starlark.NewTargetRegistrar[object.LocalReference, model_core.CreatedObjectTree](
			ctx,
			encoder,
			util.Must(chunking.NewParameters(16*1024, 8*(16*1024), object.SHA256V1ReferenceFormat)),
			objectManager,
			model_core.NewSimpleMessage[object.LocalReference](model_starlark_pb.InheritableAttrsView{}),
		)
		t.Cleanup(targetRegistrar.Discard)

		canonicalPackage := util.Must(label.NewCanonicalPackage("@@main+//foo"))
		valueEncodingOptions := &model_starlark.ValueEncodingOptions[object.LocalReference, model_core.CreatedObjectTree]{
			Context:                  ctx,
			ObjectEncoder:            encoder,
			ObjectCapturer:           objectManager,
			ObjectChunkingParameters: util.Must(chunking.NewParameters(32*1024, 8*32*1024, object.SHA256V1ReferenceFormat)),
		}
		thread := newTestThread(t)
		thread.SetLocal(model_starlark.TargetRegistrarKey, targetRegistrar)
		thread.SetLocal(model_starlark.CanonicalPackageKey, canonicalPackage)
		thread.SetLocal(model_starlark.LabelResolverKey, NewMockLabelResolver(ctrl))
		thread.SetLocal(model_starlark.ValueEncodingOptionsKey, valueEncodingOptions)
		thread.SetLocal(model_starlark.ValueDecodingOptionsKey, &model_starlark.ValueDecodingOptions[object.LocalReference]{
			Readers: &model_starlark.ValueReaders[object.LocalReference]{},
		})
		if _, err := execBzlFile(thread, util.Must(label.NewCanonicalLabel("@@main+//foo:BUILD.bazel")), source, predeclared); err != nil {
			return nil, err
		}
		return targetRegistrar, targetRegistrar.Finalize(thread, canonicalPackage, valueEncodingOptions)
	}
	getRuleTargetAttrs := func(t *testing.T, targetRegistrar *model_starlark.TargetRegistrar[object.LocalReference, model_core.CreatedObjectTree], name string) model_starlark_pb.InheritableAttrsView {
		return targetDefinitionView(t, targetRegistrar.GetAndRemoveTarget(name)).GetRuleTarget().GetInheritableAttrs()
	}
	getMacroInstanceAttrs := func(t *testing.T, targetRegistrar *model_starlark.TargetRegistrar[object.LocalReference, model_core.CreatedObjectTree], name string) model_starlark_pb.InheritableAttrsView {
		return getMacroExpansionContextProto(t, targetRegistrar, name).GetDefinition().GetRootMacroInstanceDefinition().GetInheritableAttrs()
	}
	isPublic := func(visibility model_starlark_pb.PackageGroupView) bool {
		return visibility.GetTree().GetIncludeSubpackages()
	}

	t.Run("Defaults", func(t *testing.T) {
		// Targets and macro instances declared before and
		// after package() should all use its defaults.
		targetRegistrar, err := execBuildFile(t, `
my_rule(name = "rule_before")
my_macro(name = "macro_before")
alias(name = "alias_before", actual = ":actual")

package(
    default_deprecation = "Don't use this",
    default_package_metadata = ["//:metadata"],
    default_testonly = True,
    default_visibility = ["//visibility:public"],
)

my_rule(name = "rule_after")
my_macro(name = "macro_after")
alias(name = "alias_after", actual = ":actual")
`)
		require.NoError(t, err)

		for _, name := range []string{"rule_before", "rule_after"} {
			attrs := getRuleTargetAttrs(t, targetRegistrar, name)
			require.Equal(t, "Don't use this", attrs.GetDeprecation(), name)
			require.Equal(t, []string{"@@main+//:metadata"}, attrs.GetPackageMetadata().ToSlice(), name)
			require.True(t, attrs.GetTestonly(), name)
			require.True(t, isPublic(attrs.GetVisibility()), name)
		}
		for _, name := range []string{"macro_before", "macro_after"} {
			attrs := getMacroInstanceAttrs(t, targetRegistrar, name)
			require.Equal(t, "Don't use this", attrs.GetDeprecation(), name)
			require.Equal(t, []string{"@@main+//:metadata"}, attrs.GetPackageMetadata().ToSlice(), name)
			require.True(t, attrs.GetTestonly(), name)
			require.True(t, isPublic(attrs.GetVisibility()), name)
		}
		for _, name := range []string{"alias_before", "alias_after"} {
			require.True(t, isPublic(targetDefinitionView(t, targetRegistrar.GetAndRemoveTarget(name)).GetAlias().GetVisibility()), name)
		}
	})

	t.Run("ExplicitValues", func(t *testing.T) {
		// Values that are provided explicitly should take
		// precedence over the defaults of the package.
		targetRegistrar, err := execBuildFile(t, `
my_rule(
    name = "explicit",
    deprecation = "",
    package_metadata = [],
    testonly = False,
    visibility = ["//bar:__pkg__"],
)
my_rule(
    name = "applicable_licenses",
    applicable_licenses = ["//:license"],
)
my_macro(
    name = "macro",
    visibility = ["//bar:__pkg__"],
)

package(
    default_deprecation = "Don't use this",
    default_package_metadata = ["//:metadata"],
    default_testonly = True,
    default_visibility = ["//visibility:public"],
)
`)
		require.NoError(t, err)

		attrs := getRuleTargetAttrs(t, targetRegistrar, "explicit")
		require.Empty(t, attrs.GetDeprecation())
		require.Empty(t, attrs.GetPackageMetadata().ToSlice())
		require.False(t, attrs.GetTestonly())
		require.False(t, isPublic(attrs.GetVisibility()))

		attrs = getRuleTargetAttrs(t, targetRegistrar, "applicable_licenses")
		require.Equal(t, []string{"@@main+//:license"}, attrs.GetPackageMetadata().ToSlice())
		require.True(t, attrs.GetTestonly())

		attrs = getMacroInstanceAttrs(t, targetRegistrar, "macro")
		require.True(t, attrs.GetTestonly())
		require.False(t, isPublic(attrs.GetVisibility()))
	})

	t.Run("CalledTwice", func(t *testing.T) {
		_, err := execBuildFile(t, `
package(default_visibility = ["//visibility:public"])
my_rule(name = "rule")
package(default_visibility = ["//visibility:public"])
`)
		require.ErrorContains(t, err, "function can only be invoked once")
	})
}
