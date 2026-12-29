package analysis

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/label"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_starlark "bonanza.build/pkg/model/starlark"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

// getenvTestEnvironment provides the values that getenv() is permitted
// to request. Requesting any other value panics, as the embedded
// interface is nil.
type getenvTestEnvironment struct {
	moduleOrRepositoryContextEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

	environmentVariables         map[string]*model_analysis_pb.RepoEnvironmentVariable_ValueBuilder
	stableInputRootPath          *model_starlark.BarePath
	requestedNames               []string
	requestedStableInputRootPath bool
}

func (e *getenvTestEnvironment) GetRepoEnvironmentVariableValue(key *model_analysis_pb.RepoEnvironmentVariable_KeyBuilder) model_core.Message[model_analysis_pb.RepoEnvironmentVariable_ValueView, model_core.CreatedObjectTree] {
	name := builderToView[model_analysis_pb.RepoEnvironmentVariable_KeyView](key).GetEnvironmentVariableName()
	e.requestedNames = append(e.requestedNames, name)
	value, ok := e.environmentVariables[name]
	if !ok {
		return model_core.Message[model_analysis_pb.RepoEnvironmentVariable_ValueView, model_core.CreatedObjectTree]{}
	}
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](builderToView[model_analysis_pb.RepoEnvironmentVariable_ValueView](value))
}

func (e *getenvTestEnvironment) GetStableInputRootPathObject(key *model_analysis_pb.StableInputRootPath_KeyBuilder) (*model_starlark.BarePath, bool) {
	e.requestedStableInputRootPath = true
	return e.stableInputRootPath, e.stableInputRootPath != nil
}

func TestModuleOrRepositoryContextGetenv(t *testing.T) {
	var stableInputRootPath model_starlark.PathResolver
	require.NoError(t, path.Resolve(path.UNIXFormat.NewParser("/stable/root"), &stableInputRootPath))

	newPlainValue := func(value string) *model_analysis_pb.RepoEnvironmentVariable_ValueBuilder {
		return (&model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{}).
			SetValue(model_command.NewPlainStringTemplate(value))
	}
	// getenv calls getenv() through a Starlark thread, as module
	// extensions and repository rules do.
	getenv := func(environmentVariables map[string]*model_analysis_pb.RepoEnvironmentVariable_ValueBuilder, stableInputRootPath *model_starlark.BarePath, args ...eval.Value) (*getenvTestEnvironment, eval.Value, error) {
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
		e, value, err := getenv(map[string]*model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{
			"JAVA_HOME": newPlainValue("/usr/lib/jvm"),
		}, stableInputRootPath.CurrentPath, eval.String("JAVA_HOME"), eval.String("/opt/jdk"))
		require.NoError(t, err)
		require.Equal(t, eval.String("/usr/lib/jvm"), value)
		require.Equal(t, []string{"JAVA_HOME"}, e.requestedNames)
		require.False(t, e.requestedStableInputRootPath)
	})

	t.Run("SetToEmpty", func(t *testing.T) {
		// Environment variables that are set to the empty
		// string should not yield the default value.
		_, value, err := getenv(map[string]*model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{
			"JAVA_HOME": newPlainValue(""),
		}, stableInputRootPath.CurrentPath, eval.String("JAVA_HOME"), eval.String("/opt/jdk"))
		require.NoError(t, err)
		require.Equal(t, eval.String(""), value)
	})

	t.Run("UnsetWithDefault", func(t *testing.T) {
		_, value, err := getenv(map[string]*model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{
			"JAVA_HOME": {},
		}, stableInputRootPath.CurrentPath, eval.String("JAVA_HOME"), eval.String("/opt/jdk"))
		require.NoError(t, err)
		require.Equal(t, eval.String("/opt/jdk"), value)
	})

	t.Run("UnsetWithoutDefault", func(t *testing.T) {
		_, value, err := getenv(map[string]*model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{
			"JAVA_HOME": {},
		}, stableInputRootPath.CurrentPath, eval.String("JAVA_HOME"))
		require.NoError(t, err)
		require.Equal(t, eval.None, value)
	})

	newTemplatedEnvironmentVariables := func() map[string]*model_analysis_pb.RepoEnvironmentVariable_ValueBuilder {
		return map[string]*model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{
			"JAVA_HOME": (&model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{}).
				SetValue((&model_command_pb.StringTemplateBuilder{}).
					SetParts(protorecord.BuildRepeatedMessage(
						(&model_command_pb.StringTemplate_PartBuilder{}).
							SetInputRootAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
							SetSuffix("/jdk").
							Build(),
					)).
					Build()),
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

func TestNewModuleOrRepositoryContext(t *testing.T) {
	// Names of repo platforms are pathname components. If the build
	// specification provides another name, that should be reported.
	_, err := (*baseComputer[model_core.CreatedObjectTree, model_core.CreatedObjectTree])(nil).newModuleOrRepositoryContext(
		t.Context(),
		nil,
		path.ComponentPath{model_starlark.ComponentExternal, path.MustNewComponent("rules_java++toolchains+local_jdk")},
		"repository rule",
		util.Must(label.NewCanonicalStarlarkIdentifier("@@rules_java+//toolchains:local_java_repository.bzl%_local_java_repository_rule")),
		"..",
	)
	require.EqualError(t, err, "invalid repo platform name \"..\"")
}

// repoPlatformTestEnvironment provides the properties of the repo
// platform on which a repository rule is evaluated. All requests are
// recorded, together with the name of the repo platform they are for.
// The values that are needed to run commands and to capture files are
// reported as not being evaluated yet. Requesting any other value
// panics, as the embedded interface is nil.
type repoPlatformTestEnvironment struct {
	moduleOrRepositoryContextEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

	// The name of the repo platform on which the repository rule
	// is evaluated.
	repoPlatformName string
	// If set, the public key of the workers of the repo platform.
	execPKIXPublicKey   []byte
	operatingSystem     *model_analysis_pb.RepoPlatform_OperatingSystemBuilder
	stableInputRootPath *model_starlark.BarePath
	requests            []string
}

func (e *repoPlatformTestEnvironment) GetRegisteredRepoPlatformValue(key *model_analysis_pb.RegisteredRepoPlatform_KeyBuilder) model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree] {
	e.requests = append(e.requests, "RegisteredRepoPlatform "+key.GetName())
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](builderToView[model_analysis_pb.RegisteredRepoPlatform_ValueView](
		(&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
			(&model_analysis_pb.RepoPlatformBuilder{}).
				SetExecPkixPublicKey(e.execPKIXPublicKey).
				Build(),
		),
	))
}

func (e *repoPlatformTestEnvironment) GetRepoPlatformOperatingSystemValue(key *model_analysis_pb.RepoPlatformOperatingSystem_KeyBuilder) model_core.Message[model_analysis_pb.RepoPlatformOperatingSystem_ValueView, model_core.CreatedObjectTree] {
	e.requests = append(e.requests, "RepoPlatformOperatingSystem "+key.GetRepoPlatformName())
	value := &model_analysis_pb.RepoPlatformOperatingSystem_ValueBuilder{}
	if e.operatingSystem != nil {
		value.SetOperatingSystem(e.operatingSystem.Build())
	}
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](builderToView[model_analysis_pb.RepoPlatformOperatingSystem_ValueView](value))
}

func (e *repoPlatformTestEnvironment) GetRepoEnvironmentVariableValue(key *model_analysis_pb.RepoEnvironmentVariable_KeyBuilder) model_core.Message[model_analysis_pb.RepoEnvironmentVariable_ValueView, model_core.CreatedObjectTree] {
	e.requests = append(e.requests, "RepoEnvironmentVariable "+key.GetRepoPlatformName()+" "+key.GetEnvironmentVariableName())
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](builderToView[model_analysis_pb.RepoEnvironmentVariable_ValueView](
		&model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{},
	))
}

func (e *repoPlatformTestEnvironment) GetRepoPlatformExecPkixPublicKeyValue(key *model_analysis_pb.RepoPlatformExecPkixPublicKey_KeyBuilder) model_core.Message[model_analysis_pb.RepoPlatformExecPkixPublicKey_ValueView, model_core.CreatedObjectTree] {
	e.requests = append(e.requests, "RepoPlatformExecPkixPublicKey "+key.GetRepoPlatformName())
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](builderToView[model_analysis_pb.RepoPlatformExecPkixPublicKey_ValueView](
		(&model_analysis_pb.RepoPlatformExecPkixPublicKey_ValueBuilder{}).SetExecPkixPublicKey(e.execPKIXPublicKey),
	))
}

func (e *repoPlatformTestEnvironment) GetStableInputRootPathObject(key *model_analysis_pb.StableInputRootPath_KeyBuilder) (*model_starlark.BarePath, bool) {
	e.requests = append(e.requests, "StableInputRootPath "+key.GetRepoPlatformName())
	return e.stableInputRootPath, e.stableInputRootPath != nil
}

func (e *repoPlatformTestEnvironment) GetActionEncodersObject(key *model_analysis_pb.ActionEncoders_KeyBuilder) (*ActionEncoders[model_core.CreatedObjectTree, model_core.CreatedObjectTree], bool) {
	e.requests = append(e.requests, "ActionEncoders")
	return nil, false
}

func (*repoPlatformTestEnvironment) GetDirectoryCreationParametersObject(key *model_analysis_pb.DirectoryCreationParameters_KeyBuilder) (*model_filesystem.DirectoryCreationParameters, bool) {
	return nil, false
}

func (*repoPlatformTestEnvironment) GetDirectoryCreationParametersValue(key *model_analysis_pb.DirectoryCreationParameters_KeyBuilder) model_core.Message[model_analysis_pb.DirectoryCreationParameters_ValueView, model_core.CreatedObjectTree] {
	return model_core.Message[model_analysis_pb.DirectoryCreationParameters_ValueView, model_core.CreatedObjectTree]{}
}

func (*repoPlatformTestEnvironment) GetFileCreationParametersObject(key *model_analysis_pb.FileCreationParameters_KeyBuilder) (*model_filesystem.FileCreationParameters, bool) {
	return nil, false
}

func (*repoPlatformTestEnvironment) GetFileCreationParametersValue(key *model_analysis_pb.FileCreationParameters_KeyBuilder) model_core.Message[model_analysis_pb.FileCreationParameters_ValueView, model_core.CreatedObjectTree] {
	return model_core.Message[model_analysis_pb.FileCreationParameters_ValueView, model_core.CreatedObjectTree]{}
}

func (e *repoPlatformTestEnvironment) GetSourceTreeValue(key *model_analysis_pb.SourceTree_KeyBuilder) model_core.Message[model_analysis_pb.SourceTree_ValueView, model_core.CreatedObjectTree] {
	e.requests = append(e.requests, "SourceTree "+key.GetPath())
	return model_core.Message[model_analysis_pb.SourceTree_ValueView, model_core.CreatedObjectTree]{}
}

func TestModuleOrRepositoryContextRepoPlatform(t *testing.T) {
	const noWorkersError = "repository rule \"@@rules_java+//toolchains:local_java_repository.bzl%_local_java_repository_rule\" is evaluated on repo platform \"no workers\", which has no workers to run commands on or to capture files from; use --repo_strategy=_local_java_repository_rule=<platform> to evaluate it on a repo platform that has workers"

	type testModuleOrRepositoryContext = moduleOrRepositoryContext[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

	newBarePath := func(p string) *model_starlark.BarePath {
		var resolver model_starlark.PathResolver
		require.NoError(t, path.Resolve(path.UNIXFormat.NewParser(p), &resolver))
		return resolver.CurrentPath
	}
	repoComponent := path.MustNewComponent("rules_java++toolchains+local_jdk")
	identifier := util.Must(label.NewCanonicalStarlarkIdentifier("@@rules_java+//toolchains:local_java_repository.bzl%_local_java_repository_rule"))

	// newContext creates a repository context for a repo whose
	// contents are stored in the provided directory, with all
	// parameters needed to inspect the input root already loaded.
	newContext := func(e *repoPlatformTestEnvironment, repoDirectory *testChangeTrackingDirectory) *testModuleOrRepositoryContext {
		return &testModuleOrRepositoryContext{
			context:     t.Context(),
			environment: e,
			subdirectoryPath: path.ComponentPath{
				model_starlark.ComponentExternal,
				repoComponent,
			},
			kind:             "repository rule",
			identifier:       identifier,
			repoPlatformName: path.MustNewComponent(e.repoPlatformName),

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
	// newNoWorkersEnvironment creates an environment in which the
	// repository rule is evaluated on a repo platform that has no
	// workers and no operating system.
	newNoWorkersEnvironment := func() *repoPlatformTestEnvironment {
		return &repoPlatformTestEnvironment{
			repoPlatformName:    "no workers",
			stableInputRootPath: newBarePath(repoPlatformWithoutWorkersInputRootPath),
		}
	}
	// newLinuxEnvironment creates an environment in which the
	// repository rule is evaluated on a repo platform that has
	// workers.
	newLinuxEnvironment := func() *repoPlatformTestEnvironment {
		return &repoPlatformTestEnvironment{
			repoPlatformName:    "linux",
			execPKIXPublicKey:   []byte("key"),
			stableInputRootPath: newBarePath("/stable/root"),
		}
	}
	// newRepoDirectory creates the contents of a repo that contains
	// a symbolic link with the provided target.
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
	call := func(name string, fn eval.BuiltinFunc, args ...eval.Value) (eval.Value, error) {
		return eval.Call(
			eval.NewThread(t.Context(), nil),
			eval.NewBuiltin(name, fn),
			eval.Args{Positional: args},
		)
	}

	t.Run("NoWorkersProbes", func(t *testing.T) {
		// On a repo platform without workers, paths outside the
		// input root don't exist, and no programs can be found.
		// No commands should be run: the test environment
		// panics if their results are requested. There should
		// also be no dependency on the repo platform as a
		// whole, as that contains all environment variables.
		e := newNoWorkersEnvironment()
		mrc := newContext(e, &testChangeTrackingDirectory{})

		exists, err := mrc.Exists(newBarePath("/usr/bin/java"))
		require.NoError(t, err)
		require.False(t, exists)

		isDir, err := mrc.IsDir(newBarePath("/usr/lib/jvm"))
		require.NoError(t, err)
		require.False(t, isDir)

		program, err := call("repository_ctx.which", mrc.doWhich, eval.String("java"))
		require.NoError(t, err)
		require.Equal(t, eval.None, program)

		// Paths inside the input root are not affected.
		exists, err = mrc.Exists(newBarePath("/input_root/external/rules_java++toolchains+local_jdk"))
		require.NoError(t, err)
		require.True(t, exists)

		// Environment variables can be read.
		value, err := call("repository_ctx.getenv", mrc.doGetenv, eval.String("HOME"), eval.String("fallback"))
		require.NoError(t, err)
		require.Equal(t, eval.String("fallback"), value)

		require.Equal(t, []string{
			"StableInputRootPath no workers",
			"RepoPlatformExecPkixPublicKey no workers",
			"RepoPlatformExecPkixPublicKey no workers",
			"RepoPlatformExecPkixPublicKey no workers",
			"RepoEnvironmentVariable no workers HOME",
		}, e.requests)
	})

	t.Run("OperatingSystemNotAnnounced", func(t *testing.T) {
		// Reading the properties of an operating system that
		// is not announced should fail, regardless of whether
		// the repo platform has workers, without requesting
		// anything else. The operating system should only be
		// requested once.
		for _, newEnvironment := range []func() *repoPlatformTestEnvironment{newNoWorkersEnvironment, newLinuxEnvironment} {
			e := newEnvironment()
			ro := &repositoryOS[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
				moduleOrRepositoryContext: newContext(e, &testChangeTrackingDirectory{}),
			}
			for _, name := range []string{"arch", "name"} {
				_, err := ro.Attr(nil, name)
				require.EqualError(t, err, fmt.Sprintf("repo platform %#[1]v does not announce repository_os.%[2]s; provide --repo_platform_os_arch=%[1]s=<value> and --repo_platform_os_name=%[1]s=<value>, or use --repo_strategy=_local_java_repository_rule=<platform> to run the repository rule on a platform announcing repository_os.%[2]s", e.repoPlatformName, name))
			}
			require.Equal(t, []string{
				"RepoPlatformOperatingSystem " + e.repoPlatformName,
			}, e.requests)
		}

		// If it does announce them, they can be read, also
		// without it having workers.
		e := newNoWorkersEnvironment()
		e.operatingSystem = (&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).
			SetArch("riscv64").
			SetName("freebsd")
		ro := &repositoryOS[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
			moduleOrRepositoryContext: newContext(e, &testChangeTrackingDirectory{}),
		}
		name, err := ro.Attr(nil, "name")
		require.NoError(t, err)
		require.Equal(t, eval.String("freebsd"), name)
	})

	t.Run("NoWorkersErrors", func(t *testing.T) {
		// Anything that needs a host should fail with an error
		// that names the repository rule and states how to
		// place it.
		hostPath := newBarePath("/usr/lib/jvm")
		for name, run := range map[string]func(*testModuleOrRepositoryContext) error{
			"repository_ctx.execute": func(mrc *testModuleOrRepositoryContext) error {
				_, err := call("repository_ctx.execute", mrc.doExecute, eval.NewList([]eval.Value{eval.String("java"), eval.String("-version")}))
				return err
			},
			"repository_ctx.read": func(mrc *testModuleOrRepositoryContext) error {
				_, err := call("repository_ctx.read", mrc.doRead, eval.String("/etc/hosts"))
				return err
			},
			"path.readdir": func(mrc *testModuleOrRepositoryContext) error {
				_, err := mrc.Readdir(hostPath)
				return err
			},
			"path.realpath": func(mrc *testModuleOrRepositoryContext) error {
				_, err := mrc.Realpath(hostPath)
				return err
			},
		} {
			t.Run(name, func(t *testing.T) {
				e := newNoWorkersEnvironment()
				err := run(newContext(e, &testChangeTrackingDirectory{}))
				require.EqualError(t, err, noWorkersError)
				// The environment variables of the repo
				// platform are not needed to fail.
				require.Contains(t, e.requests, "RepoPlatformExecPkixPublicKey no workers")
				require.NotContains(t, e.requests, "RegisteredRepoPlatform no workers")
			})
		}

		t.Run("SymlinkCapture", func(t *testing.T) {
			// Symbolic links pointing to locations outside
			// the input root can't be redirected to files
			// captured from the repo platform. The capture
			// should not be requested.
			e := newNoWorkersEnvironment()
			err := newContext(e, newRepoDirectory("/usr/lib/jvm")).relativizeSymlinks(1)
			require.EqualError(t, err, "symlink \"external/rules_java++toolchains+local_jdk/jdk\" with target \"/usr/lib/jvm\": "+noWorkersError)
			require.Equal(t, []string{"StableInputRootPath no workers", "RepoPlatformExecPkixPublicKey no workers"}, e.requests)
		})

		t.Run("SymlinkInsideRepo", func(t *testing.T) {
			// Symbolic links pointing to locations inside
			// the repo should still be made relative.
			e := newNoWorkersEnvironment()
			repoDirectory := newRepoDirectory("/input_root/external/rules_java++toolchains+local_jdk/bin")
			require.NoError(t, newContext(e, repoDirectory).relativizeSymlinks(1))
			target, err := getSymlinkTargetString(repoDirectory.symlinks[path.MustNewComponent("jdk")])
			require.NoError(t, err)
			require.Equal(t, "bin", target)
			require.Equal(t, []string{"StableInputRootPath no workers"}, e.requests)
		})
	})

	t.Run("ModuleExtension", func(t *testing.T) {
		// Errors should state what kind of object needs to be
		// placed on another repo platform.
		e := newNoWorkersEnvironment()
		e.repoPlatformName = "empty-host"
		mrc := newContext(e, &testChangeTrackingDirectory{})
		mrc.kind = "module extension"
		mrc.identifier = util.Must(label.NewCanonicalStarlarkIdentifier("@@gazelle+//:extensions.bzl%go_deps"))
		_, err := call("module_ctx.execute", mrc.doExecute, eval.NewList([]eval.Value{eval.String("go"), eval.String("version")}))
		require.EqualError(t, err, "module extension \"@@gazelle+//:extensions.bzl%go_deps\" is evaluated on repo platform \"empty-host\", which has no workers to run commands on or to capture files from; use --repo_strategy=go_deps=<platform> to evaluate it on a repo platform that has workers")
	})

	t.Run("NamedRepoPlatformWithWorkers", func(t *testing.T) {
		// On a repo platform that has workers, commands should
		// be run on it, using its environment variables.
		for name, run := range map[string]func(*testModuleOrRepositoryContext) error{
			"repository_ctx.execute": func(mrc *testModuleOrRepositoryContext) error {
				_, err := call("repository_ctx.execute", mrc.doExecute, eval.NewList([]eval.Value{eval.String("java")}))
				return err
			},
			"repository_ctx.which": func(mrc *testModuleOrRepositoryContext) error {
				_, err := call("repository_ctx.which", mrc.doWhich, eval.String("java"))
				return err
			},
			"path.exists": func(mrc *testModuleOrRepositoryContext) error {
				_, err := mrc.Exists(newBarePath("/usr/bin/java"))
				return err
			},
			"path.is_dir": func(mrc *testModuleOrRepositoryContext) error {
				_, err := mrc.IsDir(newBarePath("/usr/bin/java"))
				return err
			},
		} {
			t.Run(name, func(t *testing.T) {
				e := newLinuxEnvironment()
				err := run(newContext(e, &testChangeTrackingDirectory{}))
				require.True(t, errors.Is(err, evaluation.ErrMissingDependency))
				require.Contains(t, e.requests, "RegisteredRepoPlatform linux")
				require.Contains(t, e.requests, "ActionEncoders")
			})
		}

		t.Run("SymlinkCapture", func(t *testing.T) {
			// Files are captured into the directory of the
			// repo platform.
			e := newLinuxEnvironment()
			err := newContext(e, newRepoDirectory("/usr/lib/jvm")).relativizeSymlinks(1)
			require.Equal(t, evaluation.ErrMissingDependency, err)
			require.Equal(t, []string{
				"StableInputRootPath linux",
				"RepoPlatformExecPkixPublicKey linux",
				"SourceTree copied_from_repo_platform/linux/usr/lib/jvm",
			}, e.requests)
		})
	})
}

func TestModuleOrRepositoryContextCommandEnvironmentVariableList(t *testing.T) {
	// The repo platform provides MAKEFLAGS and PATH.
	repoEnvironmentVariables := map[string]protorecord.Built[model_command_pb.StringTemplateView]{
		"MAKEFLAGS": model_command.NewPlainStringTemplate("-k"),
		"PATH":      model_command.NewPlainStringTemplate("/bin"),
	}
	newContext := func() (*moduleOrRepositoryContext[model_core.CreatedObjectTree, model_core.CreatedObjectTree], *repoPlatformTestEnvironment) {
		e := &repoPlatformTestEnvironment{
			repoPlatformName: "linux",
		}
		var nodes []protorecord.Built[model_command_pb.EnvironmentVariableListView]
		for _, name := range slices.Sorted(maps.Keys(repoEnvironmentVariables)) {
			nodes = append(nodes, (&model_command_pb.EnvironmentVariableListBuilder{}).
				SetLeaf((&model_command_pb.EnvironmentVariableBuilder{}).
					SetName(name).
					SetValue(repoEnvironmentVariables[name]).
					Build()).
				Build())
		}
		return &moduleOrRepositoryContext[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
			context:     t.Context(),
			environment: e,
			computer: &baseComputer[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
				referenceFormat: object.SHA256V1ReferenceFormat,
			},
			repoPlatformName: path.MustNewComponent(e.repoPlatformName),
			actionCreators: &ActionCreators[model_core.CreatedObjectTree]{
				CommandEnvironmentVariableList: model_core.NewDeterministicMessageObjectCreator[model_core.CreatedObjectTree, list_pb.ListView[model_command_pb.EnvironmentVariableListView]](
					object.SHA256V1ReferenceFormat,
					model_encoding.NewChainedDeterministicBinaryEncoder(nil),
				),
			},
			actionReaders: &ActionReaders[model_core.CreatedObjectTree]{},
			repoPlatform: model_core.NewSimpleMessage[model_core.CreatedObjectTree](builderToView[model_analysis_pb.RegisteredRepoPlatform_ValueView](
				(&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
					(&model_analysis_pb.RepoPlatformBuilder{}).
						SetEnvironmentVariables(protorecord.BuildRepeatedMessage(nodes...)).
						Build(),
				),
			)),
		}, e
	}
	getEnvironmentVariables := func(t *testing.T, explicitEnvironment, executionRequirements map[string]string) (map[string][]byte, []string) {
		mrc, e := newContext()
		list, err := mrc.newCommandEnvironmentVariableList(explicitEnvironment, executionRequirements)
		require.NoError(t, err)
		environment := map[string]protorecord.Built[model_command_pb.StringTemplateView]{}
		// Embed the list in a message, so that it can be viewed.
		for _, node := range protorecord.ToView((&model_analysis_pb.RepoPlatformBuilder{}).SetEnvironmentVariables(list.Message).Build()).GetEnvironmentVariables().All() {
			leaf := node.GetLeaf()
			environment[leaf.GetName()] = protorecord.NewEmbedded(leaf.GetValue(), func(int) *int { panic("value does not contain links") })
		}
		return marshalEnvironment(environment), e.requests
	}

	t.Run("WithoutJobserver", func(t *testing.T) {
		// The environment variables of the repo platform should
		// be used, unless they are provided explicitly.
		environment, requests := getEnvironmentVariables(t, map[string]string{"HOME": "/home", "PATH": "/usr/bin"}, map[string]string{"no-remote": ""})
		require.Equal(
			t,
			marshalEnvironment(map[string]protorecord.Built[model_command_pb.StringTemplateView]{
				"HOME":      model_command.NewPlainStringTemplate("/home"),
				"MAKEFLAGS": model_command.NewPlainStringTemplate("-k"),
				"PATH":      model_command.NewPlainStringTemplate("/usr/bin"),
			}),
			environment,
		)
		require.Empty(t, requests)
	})

	t.Run("JobserverWithExplicitMakeflags", func(t *testing.T) {
		// The path of the jobserver FIFO should be appended to
		// MAKEFLAGS provided to execute().
		environment, requests := getEnvironmentVariables(t, map[string]string{"MAKEFLAGS": "-s"}, map[string]string{"supports-jobserver": ""})
		require.Equal(
			t,
			marshalEnvironment(map[string]protorecord.Built[model_command_pb.StringTemplateView]{
				"MAKEFLAGS": newTemplate("-s --jobserver-auth=fifo:", newJobserverPart("")),
				"PATH":      model_command.NewPlainStringTemplate("/bin"),
			}),
			environment,
		)
		require.Empty(t, requests)
	})

	t.Run("JobserverWithRepoPlatformMakeflags", func(t *testing.T) {
		// Otherwise it should be appended to MAKEFLAGS of the
		// repo platform.
		environment, requests := getEnvironmentVariables(t, map[string]string{}, map[string]string{"supports-jobserver": ""})
		require.Equal(
			t,
			marshalEnvironment(map[string]protorecord.Built[model_command_pb.StringTemplateView]{
				"MAKEFLAGS": newTemplate("-k --jobserver-auth=fifo:", newJobserverPart("")),
				"PATH":      model_command.NewPlainStringTemplate("/bin"),
			}),
			environment,
		)
		require.Empty(t, requests)
	})
}
