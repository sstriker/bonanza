package analysis

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

// customFlagLabelResolver is a label resolver in which the root module
// "main" has a dependency "dep". Any other repo is reported as not having
// been computed yet.
type customFlagLabelResolver struct{}

func (customFlagLabelResolver) GetCanonicalRepo(fromCanonicalRepo label.CanonicalRepo, toApparentRepo label.ApparentRepo) (*label.CanonicalRepo, error) {
	if toApparentRepo.String() == "dep" {
		canonicalRepo := util.Must(label.NewCanonicalRepo("dep+"))
		return &canonicalRepo, nil
	}
	return nil, evaluation.ErrMissingDependency
}

func (customFlagLabelResolver) GetRootModule() (label.Module, error) {
	return util.Must(label.NewModule("main")), nil
}

func TestExecPropagationOptions(t *testing.T) {
	rootPackage := util.Must(label.NewCanonicalPackage("@@main+"))
	flag := util.Must(label.NewCanonicalLabel("@@main+//foo/bar:flag"))
	empty := (&wellknown.EmptyBuilder{}).Build()
	scopes := map[string]model_starlark_pb.BuildSettingScopeView{
		"Unset":     {},
		"Target":    protorecord.ToView((&model_starlark_pb.BuildSettingScopeBuilder{}).SetTarget(empty).Build()),
		"Project":   protorecord.ToView((&model_starlark_pb.BuildSettingScopeBuilder{}).SetProject(empty).Build()),
		"Universal": protorecord.ToView((&model_starlark_pb.BuildSettingScopeBuilder{}).SetUniversal(empty).Build()),
		"Exec":      protorecord.ToView((&model_starlark_pb.BuildSettingScopeBuilder{}).SetExec("@@main+//foo/bar:host_flag").Build()),
	}

	for name, tc := range map[string]struct {
		excludeStarlarkFlags bool
		customFlags          []string
		propagateUnset       bool
	}{
		// Build settings that don't have a scope propagate by
		// default.
		"Include": {propagateUnset: true},
		"IncludeWithOtherCustomFlag": {
			customFlags:    []string{"//foo/bar:other"},
			propagateUnset: true,
		},
		// With --incompatible_exclude_starlark_flags_from_exec_config,
		// they only propagate if they are listed in
		// --experimental_propagate_custom_flag.
		"Exclude": {excludeStarlarkFlags: true},
		"ExcludeWithLabel": {
			excludeStarlarkFlags: true,
			customFlags:          []string{"//foo/bar:other", "//foo/bar:flag"},
			propagateUnset:       true,
		},
		"ExcludeWithCanonicalLabel": {
			excludeStarlarkFlags: true,
			customFlags:          []string{"@@main+//foo/bar:flag"},
			propagateUnset:       true,
		},
		"ExcludeWithOtherLabel": {
			excludeStarlarkFlags: true,
			customFlags:          []string{"//foo/bar:other"},
		},
		"ExcludeWithLabelInOtherRepo": {
			excludeStarlarkFlags: true,
			customFlags:          []string{"@dep//foo/bar:flag"},
		},
		"ExcludeWithPackage": {
			excludeStarlarkFlags: true,
			customFlags:          []string{"//foo/bar/..."},
			propagateUnset:       true,
		},
		"ExcludeWithParentPackage": {
			excludeStarlarkFlags: true,
			customFlags:          []string{"//foo/..."},
			propagateUnset:       true,
		},
		"ExcludeWithRootPackage": {
			excludeStarlarkFlags: true,
			customFlags:          []string{"//..."},
			propagateUnset:       true,
		},
		"ExcludeWithChildPackage": {
			excludeStarlarkFlags: true,
			customFlags:          []string{"//foo/bar/baz/..."},
		},
		"ExcludeWithPackageNamePrefix": {
			excludeStarlarkFlags: true,
			customFlags:          []string{"//foo/ba/..."},
		},
		"ExcludeWithPackageInOtherRepo": {
			excludeStarlarkFlags: true,
			customFlags:          []string{"@dep//foo/..."},
		},
	} {
		t.Run(name, func(t *testing.T) {
			options, err := newExecPropagationOptions(tc.excludeStarlarkFlags, false, tc.customFlags, rootPackage, customFlagLabelResolver{})
			require.NoError(t, err)
			actual := map[string]bool{}
			for name, scope := range scopes {
				actual[name], err = options.shouldPropagateBuildSetting(flag, scope)
				require.NoError(t, err)
			}

			// --incompatible_exclude_starlark_flags_from_exec_config
			// and --experimental_propagate_custom_flag have
			// no effect on build settings with a scope.
			require.Equal(t, map[string]bool{
				"Unset":     tc.propagateUnset,
				"Target":    false,
				"Project":   true,
				"Universal": true,
				"Exec":      false,
			}, actual)
		})
	}

	t.Run("Defines", func(t *testing.T) {
		newStringValue := func(s string) protorecord.Built[model_starlark_pb.ValueView] {
			return (&model_starlark_pb.ValueBuilder{}).SetStr(
				(&model_filesystem_pb.MaybeInlineFileContentsBuilder{}).SetContentsInline([]byte(s)).Build(),
			).Build()
		}
		var entries []*model_starlark_pb.Dict_EntryNodeBuilder
		for _, define := range [][2]string{{"foo", "bar"}, {"foobar", "1,2=3"}, {"other", ""}} {
			entries = append(entries, (&model_starlark_pb.Dict_EntryNodeBuilder{}).
				SetLeaf((&model_starlark_pb.Dict_EntryBuilder{}).
					SetKey(newStringValue(define[0])).
					SetValue(newStringValue(define[1])).Build()))
		}
		defines := model_core.NewSimpleMessage[object.LocalReference](protorecord.ToView(
			(&model_starlark_pb.ValueBuilder{}).
				SetDict((&model_starlark_pb.DictBuilder{}).SetEntries(protorecord.BuildAll(entries)).Build()).Build(),
		))

		for _, tc := range []struct {
			excludeDefines bool
			customFlags    []string
			propagated     string
		}{
			// --define options propagate by default.
			{propagated: `{"foo": "bar", "foobar": "1,2=3", "other": ""}`},
			{customFlags: []string{"foo"}, propagated: `{"foo": "bar", "foobar": "1,2=3", "other": ""}`},
			// With
			// --experimental_exclude_defines_from_exec_config,
			// they only propagate if their name is listed
			// in --experimental_propagate_custom_flag.
			{excludeDefines: true, propagated: `{}`},
			{excludeDefines: true, customFlags: []string{"foo"}, propagated: `{"foo": "bar"}`},
			{excludeDefines: true, customFlags: []string{"other", "//foo/bar:flag", "foobar"}, propagated: `{"foobar": "1,2=3", "other": ""}`},
			{excludeDefines: true, customFlags: []string{"foo=bar"}, propagated: `{}`},
		} {
			options, err := newExecPropagationOptions(true, tc.excludeDefines, tc.customFlags, rootPackage, customFlagLabelResolver{})
			require.NoError(t, err)
			propagated, err := getPropagatingDefines(t.Context(), options, &model_starlark.ValueReaders[object.LocalReference]{}, defines)
			require.NoError(t, err)
			actual, err := eval.Repr(eval.NewThread(t.Context(), nil), propagated)
			require.NoError(t, err)
			require.Equal(t, tc.propagated, actual)
		}
	})

	t.Run("UnknownScope", func(t *testing.T) {
		options, err := newExecPropagationOptions(false, false, nil, rootPackage, customFlagLabelResolver{})
		require.NoError(t, err)
		_, err = options.shouldPropagateBuildSetting(flag, protorecord.ToView((&model_starlark_pb.BuildSettingScopeBuilder{}).Build()))
		require.EqualError(t, err, "unknown build setting scope")
	})

	t.Run("InvalidCustomFlag", func(t *testing.T) {
		_, err := newExecPropagationOptions(true, false, []string{"//foo//bar"}, rootPackage, customFlagLabelResolver{})
		require.ErrorContains(t, err, "invalid custom flag \"//foo//bar\": ")
	})

	t.Run("NonRecursiveWildcardCustomFlag", func(t *testing.T) {
		_, err := newExecPropagationOptions(true, false, []string{"//foo:all"}, rootPackage, customFlagLabelResolver{})
		require.EqualError(t, err, "custom flag \"//foo:all\" is neither a label, nor a recursive target pattern")
	})

	t.Run("MissingDependency", func(t *testing.T) {
		_, err := newExecPropagationOptions(true, false, []string{"@missing//:flag"}, rootPackage, customFlagLabelResolver{})
		require.ErrorIs(t, err, evaluation.ErrMissingDependency)
	})
}
