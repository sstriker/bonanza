package analysis

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/label"
	"bonanza.build/pkg/model/evaluation"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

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
		for _, tc := range []struct {
			excludeDefines bool
			customFlags    []string
			propagated     []string
		}{
			// --define options propagate by default.
			{propagated: []string{"foo=bar", "foobar=1", "novalue"}},
			{customFlags: []string{"foo"}, propagated: []string{"foo=bar", "foobar=1", "novalue"}},
			// With
			// --experimental_exclude_defines_from_exec_config,
			// they only propagate if their name is listed
			// in --experimental_propagate_custom_flag.
			{excludeDefines: true},
			{excludeDefines: true, customFlags: []string{"foo"}, propagated: []string{"foo=bar"}},
			{excludeDefines: true, customFlags: []string{"novalue", "//foo/bar:flag", "foobar"}, propagated: []string{"foobar=1", "novalue"}},
			{excludeDefines: true, customFlags: []string{"foo=bar"}},
		} {
			options, err := newExecPropagationOptions(true, tc.excludeDefines, tc.customFlags, rootPackage, customFlagLabelResolver{})
			require.NoError(t, err)
			var propagated []string
			for _, define := range []string{"foo=bar", "foobar=1", "novalue"} {
				if options.shouldPropagateDefine(define) {
					propagated = append(propagated, define)
				}
			}
			require.Equal(t, tc.propagated, propagated)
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
