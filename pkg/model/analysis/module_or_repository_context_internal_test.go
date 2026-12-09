package analysis

import (
	"errors"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	"bonanza.build/pkg/starlark/eval"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"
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

// hostAccessTestEnvironment provides whether the repository rule may
// access the host of the repo platform and, for operations that need
// to resolve paths first, the stable input root path. Requests for
// these values are recorded. Requesting any other value panics, as
// the embedded interface is nil.
type hostAccessTestEnvironment struct {
	moduleOrRepositoryContextEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

	// Whether the value of RegisteredRepoPlatformHostAccess has
	// been evaluated, and if so, whether host access is forbidden.
	hostAccessEvaluated bool
	hostAccessForbidden bool
	stableInputRootPath *model_starlark.BarePath
	requests            []string
}

func (e *hostAccessTestEnvironment) GetRegisteredRepoPlatformHostAccessValue(key *model_analysis_pb.RegisteredRepoPlatformHostAccess_KeyBuilder) model_core.Message[model_analysis_pb.RegisteredRepoPlatformHostAccess_ValueView, model_core.CreatedObjectTree] {
	e.requests = append(e.requests, "RegisteredRepoPlatformHostAccess "+key.GetRepositoryRuleIdentifier())
	if !e.hostAccessEvaluated {
		return model_core.Message[model_analysis_pb.RegisteredRepoPlatformHostAccess_ValueView, model_core.CreatedObjectTree]{}
	}
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](builderToView[model_analysis_pb.RegisteredRepoPlatformHostAccess_ValueView](
		(&model_analysis_pb.RegisteredRepoPlatformHostAccess_ValueBuilder{}).SetForbidden(e.hostAccessForbidden),
	))
}

func (e *hostAccessTestEnvironment) GetStableInputRootPathObject(key *model_analysis_pb.StableInputRootPath_KeyBuilder) (*model_starlark.BarePath, bool) {
	e.requests = append(e.requests, "StableInputRootPath")
	return e.stableInputRootPath, e.stableInputRootPath != nil
}

// hostCommandTestEnvironment additionally reports the values that are
// needed to run commands on the repo platform and to capture files
// from it as not being evaluated yet, while recording requests for
// them.
type hostCommandTestEnvironment struct {
	hostAccessTestEnvironment
}

func (e *hostCommandTestEnvironment) GetActionEncodersObject(key *model_analysis_pb.ActionEncoders_KeyBuilder) (*ActionEncoders[model_core.CreatedObjectTree], bool) {
	e.requests = append(e.requests, "ActionEncoders")
	return nil, false
}

func (e *hostCommandTestEnvironment) GetDirectoryAccessParametersObject(key *model_analysis_pb.DirectoryAccessParameters_KeyBuilder) (*DirectoryReaders[model_core.CreatedObjectTree], bool) {
	e.requests = append(e.requests, "DirectoryAccessParameters")
	return nil, false
}

func (e *hostCommandTestEnvironment) GetDirectoryCreationParametersObject(key *model_analysis_pb.DirectoryCreationParameters_KeyBuilder) (*model_filesystem.DirectoryCreationParameters, bool) {
	e.requests = append(e.requests, "DirectoryCreationParameters")
	return nil, false
}

func (e *hostCommandTestEnvironment) GetDirectoryCreationParametersValue(key *model_analysis_pb.DirectoryCreationParameters_KeyBuilder) model_core.Message[model_analysis_pb.DirectoryCreationParameters_ValueView, model_core.CreatedObjectTree] {
	e.requests = append(e.requests, "DirectoryCreationParameters")
	return model_core.Message[model_analysis_pb.DirectoryCreationParameters_ValueView, model_core.CreatedObjectTree]{}
}

func (e *hostCommandTestEnvironment) GetFileCreationParametersObject(key *model_analysis_pb.FileCreationParameters_KeyBuilder) (*model_filesystem.FileCreationParameters, bool) {
	e.requests = append(e.requests, "FileCreationParameters")
	return nil, false
}

func (e *hostCommandTestEnvironment) GetFileCreationParametersValue(key *model_analysis_pb.FileCreationParameters_KeyBuilder) model_core.Message[model_analysis_pb.FileCreationParameters_ValueView, model_core.CreatedObjectTree] {
	e.requests = append(e.requests, "FileCreationParameters")
	return model_core.Message[model_analysis_pb.FileCreationParameters_ValueView, model_core.CreatedObjectTree]{}
}

func (e *hostCommandTestEnvironment) GetRegisteredRepoPlatformValue(key *model_analysis_pb.RegisteredRepoPlatform_KeyBuilder) model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree] {
	e.requests = append(e.requests, "RegisteredRepoPlatform")
	return model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree]{}
}

func (e *hostCommandTestEnvironment) GetRepoPlatformHostPathValue(key *model_analysis_pb.RepoPlatformHostPath_KeyBuilder) model_core.Message[model_analysis_pb.RepoPlatformHostPath_ValueView, model_core.CreatedObjectTree] {
	e.requests = append(e.requests, "RepoPlatformHostPath "+key.GetAbsolutePath())
	return model_core.Message[model_analysis_pb.RepoPlatformHostPath_ValueView, model_core.CreatedObjectTree]{}
}

func TestModuleOrRepositoryContextHostAccess(t *testing.T) {
	const repositoryRuleIdentifier = "@@rules_java+//toolchains:local_java_repository.bzl%_local_java_repository_rule"
	const hostAccessRequest = "RegisteredRepoPlatformHostAccess " + repositoryRuleIdentifier
	const forbiddenError = "repository rule \"@@rules_java+//toolchains:local_java_repository.bzl%_local_java_repository_rule\" may not access the host of the repo platform"

	type testModuleOrRepositoryContext = moduleOrRepositoryContext[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

	newBarePath := func(p string) *model_starlark.BarePath {
		var resolver model_starlark.PathResolver
		require.NoError(t, path.Resolve(path.UNIXFormat.NewParser(p), &resolver))
		return resolver.CurrentPath
	}
	stableInputRootPath := newBarePath("/stable/root")
	repoComponent := path.MustNewComponent("rules_java++toolchains+local_jdk")

	// newContext creates a repository context for a repo whose
	// contents are stored in the provided directory, with all
	// parameters needed to inspect the input root already loaded.
	newContext := func(e moduleOrRepositoryContextEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree], identifier string, repoDirectory *testChangeTrackingDirectory) *testModuleOrRepositoryContext {
		return &testModuleOrRepositoryContext{
			context:     t.Context(),
			environment: e,
			subdirectoryComponents: []path.Component{
				model_starlark.ComponentExternal,
				repoComponent,
			},
			repositoryRuleIdentifier: identifier,

			directoryCreationParameters: &model_filesystem.DirectoryCreationParameters{},
			directoryLoadOptions: &changeTrackingDirectoryLoadOptions[model_core.CreatedObjectTree]{
				context: t.Context(),
			},
			directoryReaders: &DirectoryReaders[model_core.CreatedObjectTree]{},
			fileReader:       &model_filesystem.FileReader[model_core.CreatedObjectTree]{},

			inputRootDirectory: &testChangeTrackingDirectory{
				directories: map[path.Component]*testChangeTrackingDirectory{
					model_starlark.ComponentExternal: {
						directories: map[path.Component]*testChangeTrackingDirectory{
							repoComponent: repoDirectory,
						},
					},
				},
			},
		}
	}
	newForbiddenEnvironment := func() *hostAccessTestEnvironment {
		return &hostAccessTestEnvironment{
			hostAccessEvaluated: true,
			hostAccessForbidden: true,
			stableInputRootPath: stableInputRootPath,
		}
	}
	newForbiddenCommandEnvironment := func() *hostCommandTestEnvironment {
		return &hostCommandTestEnvironment{
			hostAccessTestEnvironment: *newForbiddenEnvironment(),
		}
	}

	t.Run("CheckHostAccess", func(t *testing.T) {
		t.Run("ModuleExtension", func(t *testing.T) {
			// Module extensions have no repository rule
			// identifier, meaning nothing is requested.
			e := &hostAccessTestEnvironment{}
			require.NoError(t, newContext(e, "", &testChangeTrackingDirectory{}).checkHostAccess())
			require.Empty(t, e.requests)
		})

		t.Run("NotEvaluatedYet", func(t *testing.T) {
			e := &hostAccessTestEnvironment{}
			err := newContext(e, repositoryRuleIdentifier, &testChangeTrackingDirectory{}).checkHostAccess()
			require.Equal(t, evaluation.ErrMissingDependency, err)
			require.Equal(t, []string{hostAccessRequest}, e.requests)
		})

		t.Run("Permitted", func(t *testing.T) {
			e := &hostAccessTestEnvironment{hostAccessEvaluated: true}
			require.NoError(t, newContext(e, repositoryRuleIdentifier, &testChangeTrackingDirectory{}).checkHostAccess())
			require.Equal(t, []string{hostAccessRequest}, e.requests)
		})

		t.Run("Forbidden", func(t *testing.T) {
			e := newForbiddenEnvironment()
			err := newContext(e, repositoryRuleIdentifier, &testChangeTrackingDirectory{}).checkHostAccess()
			require.EqualError(t, err, forbiddenError)
			require.Equal(t, []string{hostAccessRequest}, e.requests)
		})
	})

	t.Run("ForbiddenCommands", func(t *testing.T) {
		// Running commands and looking up programs should fail
		// once the entry of the repository rule is requested,
		// which happens after requesting the parameters of the
		// command. Requesting the result of the command panics,
		// as the test environment does not provide it.
		for _, builtin := range []struct {
			name string
			fn   func(*testModuleOrRepositoryContext) eval.BuiltinFunc
			args []eval.Value
		}{
			{
				name: "repository_ctx.execute",
				fn: func(mrc *testModuleOrRepositoryContext) eval.BuiltinFunc {
					return mrc.doExecute
				},
				args: []eval.Value{eval.NewList([]eval.Value{eval.String("java"), eval.String("-version")})},
			},
			{
				name: "repository_ctx.which",
				fn: func(mrc *testModuleOrRepositoryContext) eval.BuiltinFunc {
					return mrc.doWhich
				},
				args: []eval.Value{eval.String("java")},
			},
		} {
			t.Run(builtin.name, func(t *testing.T) {
				e := newForbiddenCommandEnvironment()
				mrc := newContext(e, repositoryRuleIdentifier, &testChangeTrackingDirectory{})
				_, err := eval.Call(
					eval.NewThread(t.Context(), nil),
					eval.NewBuiltin(builtin.name, builtin.fn(mrc)),
					eval.Args{Positional: builtin.args},
				)
				require.EqualError(t, err, forbiddenError)
				require.Contains(t, e.requests, "RegisteredRepoPlatform")
				require.Equal(t, hostAccessRequest, e.requests[len(e.requests)-1])
			})
		}

		t.Run("HostCommand", func(t *testing.T) {
			e := newForbiddenCommandEnvironment()
			mrc := newContext(e, repositoryRuleIdentifier, &testChangeTrackingDirectory{})
			_, err := mrc.newHostCommandExecuteRequest([]string{"ls", "-A"}, "/usr/lib/jvm")
			require.EqualError(t, err, forbiddenError)
			require.Contains(t, e.requests, "RegisteredRepoPlatform")
			require.Equal(t, hostAccessRequest, e.requests[len(e.requests)-1])
		})
	})

	t.Run("NotEvaluatedYet", func(t *testing.T) {
		// If the entry of the repository rule is not available
		// yet, it should be requested together with the
		// parameters of the command, so that a single restart
		// suffices.
		for name, run := range map[string]func(*testModuleOrRepositoryContext) error{
			"repository_ctx.execute": func(mrc *testModuleOrRepositoryContext) error {
				_, err := mrc.doExecute(eval.NewThread(t.Context(), nil), eval.NewBuiltin("repository_ctx.execute", mrc.doExecute), eval.Args{})
				return err
			},
			"repository_ctx.which": func(mrc *testModuleOrRepositoryContext) error {
				_, err := mrc.doWhich(eval.NewThread(t.Context(), nil), eval.NewBuiltin("repository_ctx.which", mrc.doWhich), eval.Args{})
				return err
			},
			"HostCommand": func(mrc *testModuleOrRepositoryContext) error {
				_, err := mrc.newHostCommandExecuteRequest([]string{"ls", "-A"}, "/usr/lib/jvm")
				return err
			},
		} {
			t.Run(name, func(t *testing.T) {
				e := &hostCommandTestEnvironment{
					hostAccessTestEnvironment: hostAccessTestEnvironment{
						stableInputRootPath: stableInputRootPath,
					},
				}
				err := run(newContext(e, repositoryRuleIdentifier, &testChangeTrackingDirectory{}))
				require.Equal(t, evaluation.ErrMissingDependency, err)
				require.Contains(t, e.requests, "ActionEncoders")
				require.Contains(t, e.requests, "RegisteredRepoPlatform")
				require.Contains(t, e.requests, hostAccessRequest)
			})
		}
	})

	t.Run("ForbiddenPaths", func(t *testing.T) {
		// Inspecting or reading paths outside the input root
		// requires running commands on the repo platform, which
		// should fail after resolving the path and requesting
		// the parameters of the command.
		hostPath := newBarePath("/usr/bin/java")
		for name, inspect := range map[string]func(*testModuleOrRepositoryContext) error{
			"Exists": func(mrc *testModuleOrRepositoryContext) error {
				_, err := mrc.Exists(hostPath)
				return err
			},
			"IsDir": func(mrc *testModuleOrRepositoryContext) error {
				_, err := mrc.IsDir(hostPath)
				return err
			},
			"Readdir": func(mrc *testModuleOrRepositoryContext) error {
				_, err := mrc.Readdir(hostPath)
				return err
			},
			"Realpath": func(mrc *testModuleOrRepositoryContext) error {
				_, err := mrc.Realpath(hostPath)
				return err
			},
			"Read": func(mrc *testModuleOrRepositoryContext) error {
				_, err := eval.Call(
					eval.NewThread(t.Context(), nil),
					eval.NewBuiltin("repository_ctx.read", mrc.doRead),
					eval.Args{Positional: []eval.Value{eval.String("/etc/hosts")}},
				)
				return err
			},
		} {
			t.Run(name, func(t *testing.T) {
				e := newForbiddenCommandEnvironment()
				err := inspect(newContext(e, repositoryRuleIdentifier, &testChangeTrackingDirectory{}))
				require.EqualError(t, err, forbiddenError)
				require.Equal(t, "StableInputRootPath", e.requests[0])
				require.Contains(t, e.requests, "RegisteredRepoPlatform")
				require.Equal(t, hostAccessRequest, e.requests[len(e.requests)-1])
			})
		}
	})

	t.Run("InputRootPaths", func(t *testing.T) {
		// Inspecting paths inside the input root does not
		// involve the repo platform, meaning the entry of the
		// repository rule should not be requested.
		e := newForbiddenEnvironment()
		mrc := newContext(e, repositoryRuleIdentifier, &testChangeTrackingDirectory{})

		exists, err := mrc.Exists(stableInputRootPath)
		require.NoError(t, err)
		require.True(t, exists)

		isDir, err := mrc.IsDir(newBarePath("/stable/root/external/rules_java++toolchains+local_jdk"))
		require.NoError(t, err)
		require.True(t, isDir)

		require.Equal(t, []string{"StableInputRootPath"}, e.requests)
	})

	t.Run("HermeticCalls", func(t *testing.T) {
		// getenv() and repository_os only return properties of
		// the repo platform that are part of the build
		// specification, meaning the entry of the repository
		// rule should not be requested. The test environment
		// panics if it is.
		e := &repositoryOSTestEnvironment{
			operatingSystem: (&model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueBuilder{}).
				SetArch("amd64").
				SetName("linux"),
			environmentVariables: []*model_command_pb.EnvironmentVariableBuilder{
				(&model_command_pb.EnvironmentVariableBuilder{}).
					SetName("JAVA_HOME").
					SetValue(model_command.NewPlainStringTemplate("/usr/lib/jvm")),
			},
		}
		mrc := newContext(e, repositoryRuleIdentifier, &testChangeTrackingDirectory{})
		thread := eval.NewThread(t.Context(), nil)

		value, err := eval.Call(
			thread,
			eval.NewBuiltin("repository_ctx.getenv", mrc.doGetenv),
			eval.Args{Positional: []eval.Value{eval.String("JAVA_HOME")}},
		)
		require.NoError(t, err)
		require.Equal(t, eval.String("/usr/lib/jvm"), value)

		ro := &repositoryOS[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{moduleOrRepositoryContext: mrc}
		for name, want := range map[string]eval.Value{
			"arch": eval.String("amd64"),
			"name": eval.String("linux"),
		} {
			value, err := ro.Attr(thread, name)
			require.NoError(t, err)
			require.Equal(t, want, value)
		}
		environ, err := ro.Attr(thread, "environ")
		require.NoError(t, err)
		value, found, err := environ.(eval.Dict).Get(thread, eval.String("JAVA_HOME"))
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, eval.String("/usr/lib/jvm"), value)
	})

	t.Run("Permitted", func(t *testing.T) {
		// If host access is permitted, creating a command
		// should continue by requesting the repo platform.
		e := &hostCommandTestEnvironment{
			hostAccessTestEnvironment: hostAccessTestEnvironment{
				hostAccessEvaluated: true,
			},
		}
		mrc := &testModuleOrRepositoryContext{
			context:                  t.Context(),
			environment:              e,
			repositoryRuleIdentifier: repositoryRuleIdentifier,
		}
		_, err := mrc.newHostCommandExecuteRequest([]string{"ls", "-A"}, "/usr/lib/jvm")
		require.Equal(t, evaluation.ErrMissingDependency, err)
		require.Contains(t, e.requests, hostAccessRequest)
		require.Contains(t, e.requests, "RegisteredRepoPlatform")
	})

	t.Run("Capture", func(t *testing.T) {
		// newRepoDirectory creates the contents of a repo that
		// contains a symbolic link with the provided target.
		newRepoDirectory := func(target string) *testChangeTrackingDirectory {
			return &testChangeTrackingDirectory{
				directories: map[path.Component]*testChangeTrackingDirectory{
					path.MustNewComponent("bin"): {},
				},
				symlinks: map[path.Component]path.Parser{
					path.MustNewComponent("jdk"): path.UNIXFormat.NewParser(target),
				},
			}
		}

		t.Run("Forbidden", func(t *testing.T) {
			// Symbolic links pointing to locations outside
			// the input root may not be replaced by files
			// captured from the repo platform. The test
			// environment panics if a capture is requested.
			e := newForbiddenEnvironment()
			mrc := newContext(e, repositoryRuleIdentifier, newRepoDirectory("/usr/lib/jvm"))
			err := mrc.relativizeSymlinks(1)
			require.EqualError(t, err, "symlink \"external/rules_java++toolchains+local_jdk/jdk\" with target \"/usr/lib/jvm\": "+forbiddenError)
			require.Equal(t, forbiddenError, errors.Unwrap(err).Error())
			require.Equal(t, []string{"StableInputRootPath", hostAccessRequest}, e.requests)
		})

		t.Run("NotEvaluatedYet", func(t *testing.T) {
			// The evaluation should be restarted if it is
			// not known yet whether a capture is permitted.
			e := &hostAccessTestEnvironment{stableInputRootPath: stableInputRootPath}
			mrc := newContext(e, repositoryRuleIdentifier, newRepoDirectory("/usr/lib/jvm"))
			err := mrc.relativizeSymlinks(1)
			require.True(t, errors.Is(err, evaluation.ErrMissingDependency))
			require.Equal(t, []string{"StableInputRootPath", hostAccessRequest}, e.requests)
		})

		t.Run("InsideRepo", func(t *testing.T) {
			// Symbolic links pointing to locations inside
			// the repo should still be made relative,
			// without requesting the entry.
			e := newForbiddenEnvironment()
			repoDirectory := newRepoDirectory("/stable/root/external/rules_java++toolchains+local_jdk/bin")
			mrc := newContext(e, repositoryRuleIdentifier, repoDirectory)
			require.NoError(t, mrc.relativizeSymlinks(1))
			target, err := getSymlinkTargetString(repoDirectory.symlinks[path.MustNewComponent("jdk")])
			require.NoError(t, err)
			require.Equal(t, "bin", target)
			require.Equal(t, []string{"StableInputRootPath"}, e.requests)
		})

		t.Run("Permitted", func(t *testing.T) {
			// If host access is permitted, the target of the
			// symbolic link should be captured from the repo
			// platform.
			e := &hostCommandTestEnvironment{
				hostAccessTestEnvironment: hostAccessTestEnvironment{
					hostAccessEvaluated: true,
					stableInputRootPath: stableInputRootPath,
				},
			}
			mrc := newContext(e, repositoryRuleIdentifier, newRepoDirectory("/usr/lib/jvm"))
			err := mrc.relativizeSymlinks(1)
			require.Equal(t, evaluation.ErrMissingDependency, err)
			require.Equal(t, []string{"StableInputRootPath", hostAccessRequest, "RepoPlatformHostPath /usr/lib/jvm"}, e.requests)
		})

		t.Run("Unrestricted", func(t *testing.T) {
			// Without a repository rule identifier, the
			// target of the symbolic link should be
			// captured without requesting any entry.
			e := &hostCommandTestEnvironment{
				hostAccessTestEnvironment: hostAccessTestEnvironment{
					stableInputRootPath: stableInputRootPath,
				},
			}
			mrc := newContext(e, "", newRepoDirectory("/usr/lib/jvm"))
			err := mrc.relativizeSymlinks(1)
			require.Equal(t, evaluation.ErrMissingDependency, err)
			require.Equal(t, []string{"StableInputRootPath", "RepoPlatformHostPath /usr/lib/jvm"}, e.requests)
		})

		t.Run("NoHostAccessCheck", func(t *testing.T) {
			// Captures of nested symbolic links are performed
			// by a relativizer that has no host access check.
			// The target should be captured directly.
			e := &hostCommandTestEnvironment{}
			sr := changeTrackingDirectorySymlinksRelativizer[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
				context:     t.Context(),
				environment: e,
				directoryLoadOptions: &changeTrackingDirectoryLoadOptions[model_core.CreatedObjectTree]{
					context: t.Context(),
				},
				virtualRootScopeWalkerFactory: util.Must(path.NewVirtualRootScopeWalkerFactory(stableInputRootPath, nil)),
			}
			err := sr.relativizeSymlinksRecursively(util.NewNonEmptyStack(newRepoDirectory("/usr/lib/jvm")), nil, 0)
			require.Equal(t, evaluation.ErrMissingDependency, err)
			require.Equal(t, []string{"RepoPlatformHostPath /usr/lib/jvm"}, e.requests)
		})
	})
}
