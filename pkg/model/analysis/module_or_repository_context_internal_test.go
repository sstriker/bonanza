package analysis

import (
	"errors"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	"bonanza.build/pkg/starlark/eval"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/stretchr/testify/require"
)

// getenvTestEnvironment provides the values that getenv() is permitted
// to request. Requesting any other value panics, as the embedded
// interface is nil.
type getenvTestEnvironment struct {
	moduleOrRepositoryContextEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

	environmentVariables         map[string]*model_analysis_pb.RegisteredRepoPlatformEnvironmentVariable_ValueBuilder
	stableInputRootPath          *model_starlark.BarePath
	requestedNames               []string
	requestedStableInputRootPath bool
}

func (e *getenvTestEnvironment) GetRegisteredRepoPlatformEnvironmentVariableValue(key *model_analysis_pb.RegisteredRepoPlatformEnvironmentVariable_KeyBuilder) model_core.Message[model_analysis_pb.RegisteredRepoPlatformEnvironmentVariable_ValueView, model_core.CreatedObjectTree] {
	name := builderToView[model_analysis_pb.RegisteredRepoPlatformEnvironmentVariable_KeyView](key).GetName()
	e.requestedNames = append(e.requestedNames, name)
	value, ok := e.environmentVariables[name]
	if !ok {
		return model_core.Message[model_analysis_pb.RegisteredRepoPlatformEnvironmentVariable_ValueView, model_core.CreatedObjectTree]{}
	}
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](builderToView[model_analysis_pb.RegisteredRepoPlatformEnvironmentVariable_ValueView](value))
}

func (e *getenvTestEnvironment) GetStableInputRootPathObject(key *model_analysis_pb.StableInputRootPath_KeyBuilder) (*model_starlark.BarePath, bool) {
	e.requestedStableInputRootPath = true
	return e.stableInputRootPath, e.stableInputRootPath != nil
}

func TestModuleOrRepositoryContextGetenv(t *testing.T) {
	var stableInputRootPath model_starlark.PathResolver
	require.NoError(t, path.Resolve(path.UNIXFormat.NewParser("/stable/root"), &stableInputRootPath))

	newValue := func(environmentVariable *model_command_pb.EnvironmentVariableBuilder) *model_analysis_pb.RegisteredRepoPlatformEnvironmentVariable_ValueBuilder {
		return (&model_analysis_pb.RegisteredRepoPlatformEnvironmentVariable_ValueBuilder{}).
			SetEnvironmentVariable(environmentVariable.Build())
	}
	newPlainValue := func(name, value string) *model_analysis_pb.RegisteredRepoPlatformEnvironmentVariable_ValueBuilder {
		return newValue((&model_command_pb.EnvironmentVariableBuilder{}).
			SetName(name).
			SetValue(model_command.NewPlainStringTemplate(value)))
	}
	// getenv calls getenv() through a Starlark thread, as module
	// extensions and repository rules do.
	getenv := func(environmentVariables map[string]*model_analysis_pb.RegisteredRepoPlatformEnvironmentVariable_ValueBuilder, stableInputRootPath *model_starlark.BarePath, args ...eval.Value) (*getenvTestEnvironment, eval.Value, error) {
		e := &getenvTestEnvironment{
			environmentVariables: environmentVariables,
			stableInputRootPath:  stableInputRootPath,
		}
		mrc := &moduleOrRepositoryContext[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
			context:     t.Context(),
			environment: e,
		}
		value, err := eval.Call(
			eval.NewThread(t.Context(), nil),
			eval.NewBuiltin("repository_ctx.getenv", mrc.doGetenv),
			eval.Args{Positional: args},
		)
		return e, value, err
	}

	t.Run("NotEvaluatedYet", func(t *testing.T) {
		// Only the environment variable that is read should be
		// requested, so that changes to other environment
		// variables don't invalidate the caller.
		e, _, err := getenv(nil, stableInputRootPath.CurrentPath, eval.String("JAVA_HOME"))
		require.True(t, errors.Is(err, evaluation.ErrMissingDependency))
		require.Equal(t, []string{"JAVA_HOME"}, e.requestedNames)
	})

	t.Run("Set", func(t *testing.T) {
		e, value, err := getenv(map[string]*model_analysis_pb.RegisteredRepoPlatformEnvironmentVariable_ValueBuilder{
			"JAVA_HOME": newPlainValue("JAVA_HOME", "/usr/lib/jvm"),
		}, stableInputRootPath.CurrentPath, eval.String("JAVA_HOME"), eval.String("/opt/jdk"))
		require.NoError(t, err)
		require.Equal(t, eval.String("/usr/lib/jvm"), value)
		require.Equal(t, []string{"JAVA_HOME"}, e.requestedNames)
		require.False(t, e.requestedStableInputRootPath)
	})

	t.Run("SetToEmpty", func(t *testing.T) {
		// Environment variables that are set to the empty
		// string should not yield the default value.
		_, value, err := getenv(map[string]*model_analysis_pb.RegisteredRepoPlatformEnvironmentVariable_ValueBuilder{
			"JAVA_HOME": newPlainValue("JAVA_HOME", ""),
		}, stableInputRootPath.CurrentPath, eval.String("JAVA_HOME"), eval.String("/opt/jdk"))
		require.NoError(t, err)
		require.Equal(t, eval.String(""), value)
	})

	t.Run("UnsetWithDefault", func(t *testing.T) {
		_, value, err := getenv(map[string]*model_analysis_pb.RegisteredRepoPlatformEnvironmentVariable_ValueBuilder{
			"JAVA_HOME": newValue(nil),
		}, stableInputRootPath.CurrentPath, eval.String("JAVA_HOME"), eval.String("/opt/jdk"))
		require.NoError(t, err)
		require.Equal(t, eval.String("/opt/jdk"), value)
	})

	t.Run("UnsetWithoutDefault", func(t *testing.T) {
		_, value, err := getenv(map[string]*model_analysis_pb.RegisteredRepoPlatformEnvironmentVariable_ValueBuilder{
			"JAVA_HOME": newValue(nil),
		}, stableInputRootPath.CurrentPath, eval.String("JAVA_HOME"))
		require.NoError(t, err)
		require.Equal(t, eval.None, value)
	})

	newTemplatedEnvironmentVariables := func() map[string]*model_analysis_pb.RegisteredRepoPlatformEnvironmentVariable_ValueBuilder {
		return map[string]*model_analysis_pb.RegisteredRepoPlatformEnvironmentVariable_ValueBuilder{
			"JAVA_HOME": newValue((&model_command_pb.EnvironmentVariableBuilder{}).
				SetName("JAVA_HOME").
				SetValue((&model_command_pb.StringTemplateBuilder{}).
					SetParts(protorecord.BuildRepeatedMessage(
						(&model_command_pb.StringTemplate_PartBuilder{}).
							SetInputRootAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
							SetSuffix("/jdk").
							Build(),
					)).
					Build())),
		}
	}

	t.Run("InputRootAbsolutePath", func(t *testing.T) {
		// Directives in the value should be expanded, using the
		// stable input root path as the absolute path of the
		// input root.
		e, value, err := getenv(newTemplatedEnvironmentVariables(), stableInputRootPath.CurrentPath, eval.String("JAVA_HOME"))
		require.NoError(t, err)
		require.Equal(t, eval.String("/stable/root/jdk"), value)
		require.Equal(t, []string{"JAVA_HOME"}, e.requestedNames)
		require.True(t, e.requestedStableInputRootPath)
	})

	t.Run("InputRootAbsolutePathNotEvaluatedYet", func(t *testing.T) {
		// If the stable input root path is needed to expand the
		// value but has not been computed yet, the evaluation
		// should be restarted.
		e, _, err := getenv(newTemplatedEnvironmentVariables(), nil, eval.String("JAVA_HOME"))
		require.True(t, errors.Is(err, evaluation.ErrMissingDependency))
		require.Equal(t, []string{"JAVA_HOME"}, e.requestedNames)
		require.True(t, e.requestedStableInputRootPath)
	})
}
