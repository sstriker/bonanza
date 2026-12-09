package analysis

import (
	"errors"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	"bonanza.build/pkg/starlark/eval"

	"github.com/stretchr/testify/require"
)

// repositoryOSTestEnvironment provides the values that repository_os
// is permitted to request for its arch and name attributes. Requesting
// any other value panics, as the embedded interface is nil.
type repositoryOSTestEnvironment struct {
	moduleOrRepositoryContextEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

	operatingSystem         *model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueBuilder
	operatingSystemRequests int
}

func (e *repositoryOSTestEnvironment) GetRegisteredRepoPlatformOperatingSystemValue(key *model_analysis_pb.RegisteredRepoPlatformOperatingSystem_KeyBuilder) model_core.Message[model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueView, model_core.CreatedObjectTree] {
	e.operatingSystemRequests++
	if e.operatingSystem == nil {
		return model_core.Message[model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueView, model_core.CreatedObjectTree]{}
	}
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](builderToView[model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueView](e.operatingSystem))
}

func TestRepositoryOS(t *testing.T) {
	// newTestRepositoryOS creates a repository_os object whose
	// RegisteredRepoPlatformOperatingSystem value is the provided
	// one. If nil, the value has not been evaluated yet.
	newTestRepositoryOS := func(operatingSystem *model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueBuilder) (*repositoryOSTestEnvironment, *moduleOrRepositoryContext[model_core.CreatedObjectTree, model_core.CreatedObjectTree], *repositoryOS[model_core.CreatedObjectTree, model_core.CreatedObjectTree]) {
		e := &repositoryOSTestEnvironment{
			operatingSystem: operatingSystem,
		}
		mrc := &moduleOrRepositoryContext[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
			context:     t.Context(),
			environment: e,
		}
		return e, mrc, &repositoryOS[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
			moduleOrRepositoryContext: mrc,
		}
	}
	newLinuxAMD64 := func() *model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueBuilder {
		return (&model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueBuilder{}).
			SetArch("amd64").
			SetName("linux")
	}
	universe := eval.Universe()

	t.Run("NoRequestsUntilRead", func(t *testing.T) {
		// Module extensions and repository rules that don't
		// read any attributes should not depend on the repo
		// platform.
		e, _, os := newTestRepositoryOS(nil)
		thread := eval.NewThread(t.Context(), nil)

		typeName, err := eval.Call(thread, universe["type"], eval.Args{Positional: []eval.Value{os}})
		require.NoError(t, err)
		require.Equal(t, eval.String("repository_os"), typeName)

		truth, err := os.Truth(thread)
		require.NoError(t, err)
		require.True(t, truth)

		repr, err := eval.Repr(thread, os)
		require.NoError(t, err)
		require.Equal(t, "<repository_os>", repr)

		attrNames, err := os.AttrNames(thread)
		require.NoError(t, err)
		require.Equal(t, []string{"arch", "environ", "name"}, attrNames)

		require.Zero(t, e.operatingSystemRequests)
	})

	t.Run("ArchAndName", func(t *testing.T) {
		// Reading the architecture or the name of the operating
		// system should only request the operating system of
		// the repo platform, and not the repo platform as a
		// whole.
		e, _, os := newTestRepositoryOS(newLinuxAMD64())
		thread := eval.NewThread(t.Context(), nil)

		arch, err := os.Attr(thread, "arch")
		require.NoError(t, err)
		require.Equal(t, eval.String("amd64"), arch)
		require.Equal(t, 1, e.operatingSystemRequests)

		name, err := os.Attr(thread, "name")
		require.NoError(t, err)
		require.Equal(t, eval.String("linux"), name)
		require.Equal(t, 2, e.operatingSystemRequests)
	})

	t.Run("ArchAndNameNotEvaluatedYet", func(t *testing.T) {
		e, _, os := newTestRepositoryOS(nil)
		thread := eval.NewThread(t.Context(), nil)

		_, err := os.Attr(thread, "arch")
		require.True(t, errors.Is(err, evaluation.ErrMissingDependency))

		_, err = os.Attr(thread, "name")
		require.True(t, errors.Is(err, evaluation.ErrMissingDependency))

		require.Equal(t, 2, e.operatingSystemRequests)
	})

	t.Run("Hasattr", func(t *testing.T) {
		// hasattr() should only return False for attributes
		// that don't exist. Errors returned by existing
		// attributes should be propagated, so that evaluation
		// is restarted once their values are available.
		hasattr := func(os eval.Value, name string) (eval.Value, error) {
			return eval.Call(
				eval.NewThread(t.Context(), nil),
				universe["hasattr"],
				eval.Args{Positional: []eval.Value{os, eval.String(name)}},
			)
		}

		_, _, os := newTestRepositoryOS(newLinuxAMD64())
		v, err := hasattr(os, "arch")
		require.NoError(t, err)
		require.Equal(t, eval.True, v)

		v, err = hasattr(os, "version")
		require.NoError(t, err)
		require.Equal(t, eval.False, v)

		_, _, os = newTestRepositoryOS(nil)
		_, err = hasattr(os, "arch")
		require.True(t, errors.Is(err, evaluation.ErrMissingDependency))
	})

	t.Run("Environ", func(t *testing.T) {
		// Environment variables should be returned as an
		// immutable dict that is sorted by name.
		e, mrc, os := newTestRepositoryOS(nil)
		mrc.repoEnvironmentVariables = map[string]string{
			"PATH": "/usr/bin:/bin",
			"HOME": "/root",
			"LANG": "C",
		}
		thread := eval.NewThread(t.Context(), nil)

		environ, err := os.Attr(thread, "environ")
		require.NoError(t, err)
		environDict, ok := environ.(eval.Dict)
		require.True(t, ok)

		var names, values []eval.Value
		var errIter error
		for name, value := range environDict.Items(thread, &errIter) {
			names = append(names, name)
			values = append(values, value)
		}
		require.NoError(t, errIter)
		require.Equal(t, []eval.Value{eval.String("HOME"), eval.String("LANG"), eval.String("PATH")}, names)
		require.Equal(t, []eval.Value{eval.String("/root"), eval.String("C"), eval.String("/usr/bin:/bin")}, values)

		require.Equal(t, eval.NewFrozenError("dict"), environDict.SetKey(thread, eval.String("TMPDIR"), eval.String("/tmp")))
		require.Zero(t, e.operatingSystemRequests)
	})

	t.Run("UnknownAttribute", func(t *testing.T) {
		e, _, os := newTestRepositoryOS(newLinuxAMD64())
		thread := eval.NewThread(t.Context(), nil)

		_, err := os.Attr(thread, "version")
		var noSuchAttr eval.NoSuchAttrError
		require.True(t, errors.As(err, &noSuchAttr))
		require.Equal(t, "version", noSuchAttr.Name)
		require.Zero(t, e.operatingSystemRequests)
	})
}
