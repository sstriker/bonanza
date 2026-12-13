package embeddedmodules_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"bonanza.build/pkg/bazelclient/embeddedmodules"
	"bonanza.build/pkg/starlark/compile"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/starlark/resolve"
	"bonanza.build/pkg/starlark/syntax"

	"github.com/stretchr/testify/require"
)

const gitWorkerPath = "bazel_tools/tools/build_defs/repo/git_worker.bzl"

// testStruct is a minimal implementation of Starlark's struct type,
// used to provide git_worker.bzl with a repository context.
type testStruct struct {
	attrs map[string]eval.Value
}

func (*testStruct) Type() string                     { return "struct" }
func (*testStruct) Truth(*eval.Thread) (bool, error) { return true, nil }

func (*testStruct) Repr(_ *eval.Thread, p *eval.Printer) error {
	p.WriteString("struct(...)")
	return nil
}

func (s *testStruct) Attr(_ *eval.Thread, name string) (eval.Value, error) {
	if v, ok := s.attrs[name]; ok {
		return v, nil
	}
	return nil, eval.NoSuchAttrError{Value: s, Name: name}
}

func (s *testStruct) AttrNames(*eval.Thread) ([]string, error) {
	names := make([]string, 0, len(s.attrs))
	for name := range s.attrs {
		names = append(names, name)
	}
	slices.Sort(names)
	return names, nil
}

func newStruct(t *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	if len(args.Positional) > 0 {
		return nil, fmt.Errorf("%s() only accepts keyword arguments", b.Name())
	}
	s := &testStruct{attrs: map[string]eval.Value{}}
	for _, arg := range args.Named {
		s.attrs[arg.Name] = arg.Value
	}
	return s, nil
}

// executedCommand is a command that git_worker.bzl ran through
// ctx.execute().
type executedCommand struct {
	arguments        []string
	workingDirectory string
}

// fakeRepositoryContext records the commands that git_worker.bzl
// runs, and returns results for them that are provided by the test.
type fakeRepositoryContext struct {
	executed []executedCommand
	results  []*testStruct
}

func (rc *fakeRepositoryContext) result(returnCode int, stdout, stderr string) {
	rc.results = append(rc.results, &testStruct{attrs: map[string]eval.Value{
		"return_code": eval.MakeInt(returnCode),
		"stdout":      eval.String(stdout),
		"stderr":      eval.String(stderr),
	}})
}

func (rc *fakeRepositoryContext) execute(t *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	var arguments eval.Value
	var environment eval.Value
	var workingDirectory eval.String
	if err := eval.UnpackArgs(
		t, b.Name(), args,
		"arguments", &arguments,
		"environment?", &environment,
		"working_directory?", &workingDirectory,
	); err != nil {
		return nil, err
	}
	var command executedCommand
	var errIter error
	for argument := range arguments.(eval.Iterable).Iterate(t, &errIter) {
		s, ok := argument.(eval.String)
		if !ok {
			return nil, fmt.Errorf("argument %#v is not a string", argument)
		}
		command.arguments = append(command.arguments, string(s))
	}
	if errIter != nil {
		return nil, errIter
	}
	command.workingDirectory = string(workingDirectory)
	rc.executed = append(rc.executed, command)
	if len(rc.results) == 0 {
		return nil, fmt.Errorf("no result provided for command %v", command.arguments)
	}
	result := rc.results[0]
	rc.results = rc.results[1:]
	return result, nil
}

func (rc *fakeRepositoryContext) value(attr map[string]eval.Value) eval.Value {
	noop := func(*eval.Thread, *eval.Builtin, eval.Args) (eval.Value, error) {
		return eval.None, nil
	}
	return &testStruct{attrs: map[string]eval.Value{
		"attr": &testStruct{attrs: attr},
		"name": eval.String("example"),
		"os": &testStruct{attrs: map[string]eval.Value{
			"environ": eval.NewDict(),
		}},
		"delete":  eval.NewBuiltin("delete", noop),
		"execute": eval.NewBuiltin("execute", rc.execute),
		"path": eval.NewBuiltin("path", func(_ *eval.Thread, _ *eval.Builtin, args eval.Args) (eval.Value, error) {
			return args.Positional[0], nil
		}),
		"report_progress": eval.NewBuiltin("report_progress", noop),
	}}
}

func execFileForTesting(t *testing.T, thread *eval.Thread, filename, src string, importer func(*eval.Thread, compile.Import) (eval.Value, error)) map[string]eval.Value {
	f, err := syntax.Parse(filename, []byte(src), syntax.Options{})
	require.NoError(t, err)
	universe := eval.Universe()
	predeclared := map[string]eval.Value{
		"provider": eval.NewBuiltin("provider", func(*eval.Thread, *eval.Builtin, eval.Args) (eval.Value, error) {
			return eval.NewBuiltin("GitRepoInfo", newStruct), nil
		}),
		"struct": eval.NewBuiltin("struct", newStruct),
	}
	m, err := resolve.File(
		f,
		&resolve.BzlDialect,
		func(name string) bool { _, ok := predeclared[name]; return ok },
		func(name string) bool { _, ok := universe[name]; return ok },
	)
	require.NoError(t, err)
	module := eval.NewInMemoryModule(filename, predeclared, importer)
	require.NoError(t, eval.ExecFile(thread, compile.File(f, m), module))
	return module.Globals()
}

func loadGitWorker(t *testing.T, thread *eval.Thread) map[string]eval.Value {
	src, err := embeddedmodules.Modules.ReadFile(gitWorkerPath)
	require.NoError(t, err)
	return execFileForTesting(t, thread, gitWorkerPath, string(src), func(*eval.Thread, compile.Import) (eval.Value, error) {
		return nil, fmt.Errorf("git_worker.bzl is not expected to load any files")
	})
}

// TestGitWorkerSignatures checks that git_worker.bzl provides all
// public functions that Bazel's copy of this file provides, with
// signatures that are compatible with Bazel's. Other rule sets load
// these functions.
func TestGitWorkerSignatures(t *testing.T) {
	src, err := embeddedmodules.Modules.ReadFile(gitWorkerPath)
	require.NoError(t, err)
	f, err := syntax.Parse(gitWorkerPath, src, syntax.Options{})
	require.NoError(t, err)

	type param struct {
		name       string
		hasDefault bool
	}
	functions := map[string][]param{}
	for _, stmt := range f.Stmts {
		if def, ok := stmt.(*syntax.DefStmt); ok && !strings.HasPrefix(def.Name.Name, "_") {
			var params []param
			for _, p := range def.Params {
				require.Equal(t, syntax.ParamNormal, p.Kind, "function %s", def.Name.Name)
				params = append(params, param{name: p.Name.Name, hasDefault: p.Default != nil})
			}
			functions[def.Name.Name] = params
		}
	}

	for name, want := range map[string][]param{
		"git_repo":          {{"ctx", false}, {"directory", false}},
		"init":              {{"ctx", false}, {"git_repo", false}},
		"add_origin":        {{"ctx", false}, {"git_repo", false}, {"remote", false}},
		"fetch":             {{"ctx", false}, {"git_repo", false}},
		"reset":             {{"ctx", false}, {"git_repo", false}},
		"clean":             {{"ctx", false}, {"git_repo", false}},
		"update_submodules": {{"ctx", false}, {"git_repo", false}, {"recursive", true}},
	} {
		got, ok := functions[name]
		require.True(t, ok, "function %s is missing", name)
		require.GreaterOrEqual(t, len(got), len(want), "function %s", name)
		require.Equal(t, want, got[:len(want)], "function %s", name)
		for _, p := range got[len(want):] {
			require.True(t, p.hasDefault, "additional parameter %s of function %s must be optional", p.name, name)
		}
	}
}

func TestGitWorkerExecute(t *testing.T) {
	thread := eval.NewThread(context.Background(), eval.Universe())
	gitWorker := loadGitWorker(t, thread)

	// A file that loads the functions of git_worker.bzl in the same
	// way as aspect_rules_js's npm/private/npm_import.bzl, and
	// calls them in the same order to fetch an npm package from git.
	rulesJS := execFileForTesting(t, thread, "npm_import.bzl", `
load(
    "@bazel_tools//tools/build_defs/repo:git_worker.bzl",
    _git_add_origin = "add_origin",
    _git_clean = "clean",
    _git_fetch = "fetch",
    _git_init = "init",
    _git_reset = "reset",
)

def fetch_git_repository(rctx):
    git_repo = struct(
        directory = rctx.path("package"),
        shallow = "--depth=1",
        reset_ref = rctx.attr.commit,
        fetch_ref = rctx.attr.commit,
        remote = rctx.attr.url,
    )
    _git_init(rctx, git_repo)
    _git_add_origin(rctx, git_repo, rctx.attr.url)
    _git_fetch(rctx, git_repo)
    _git_reset(rctx, git_repo)
    _git_clean(rctx, git_repo)
`, func(_ *eval.Thread, imp compile.Import) (eval.Value, error) {
		if imp.Module != "@bazel_tools//tools/build_defs/repo:git_worker.bzl" {
			return nil, fmt.Errorf("unexpected module %s", imp.Module)
		}
		v, ok := gitWorker[imp.Name]
		if !ok {
			return nil, fmt.Errorf("git_worker.bzl does not declare %s", imp.Name)
		}
		return v, nil
	})

	const commit = "0123456789abcdef0123456789abcdef01234567"
	const url = "https://example.com/package.git"
	attr := map[string]eval.Value{
		"commit": eval.String(commit),
		"url":    eval.String(url),
	}
	git := func(args ...string) executedCommand {
		return executedCommand{
			arguments:        append([]string{"git", "-c", "core.fsmonitor=false"}, args...),
			workingDirectory: "package",
		}
	}

	t.Run("RulesJSSuccess", func(t *testing.T) {
		rc := &fakeRepositoryContext{}
		for range 5 {
			rc.result(0, "", "")
		}
		_, err := eval.Call(thread, rulesJS["fetch_git_repository"], eval.Args{
			Positional: []eval.Value{rc.value(attr)},
		})
		require.NoError(t, err)
		require.Equal(t, []executedCommand{
			{arguments: []string{"git", "init", "package"}},
			git("remote", "add", "origin", url),
			git("fetch", "--depth=1", "origin", commit),
			git("reset", "--hard", commit),
			git("clean", "-xdf"),
		}, rc.executed)
	})

	t.Run("RulesJSFetchFallback", func(t *testing.T) {
		// If the server refuses to serve the commit, all
		// branches and tags are fetched instead.
		rc := &fakeRepositoryContext{}
		rc.result(0, "", "")
		rc.result(0, "", "")
		rc.result(1, "", "shallow fetch refused")
		rc.result(1, "", "fetch refused")
		for range 3 {
			rc.result(0, "", "")
		}
		_, err := eval.Call(thread, rulesJS["fetch_git_repository"], eval.Args{
			Positional: []eval.Value{rc.value(attr)},
		})
		require.NoError(t, err)
		require.Equal(t, []executedCommand{
			{arguments: []string{"git", "init", "package"}},
			git("remote", "add", "origin", url),
			git("fetch", "--depth=1", "origin", commit),
			git("fetch", "origin", commit),
			git("fetch", "origin", "refs/heads/*:refs/remotes/origin/*", "refs/tags/*:refs/tags/*"),
			git("reset", "--hard", commit),
			git("clean", "-xdf"),
		}, rc.executed)
	})

	t.Run("RulesJSInitFailure", func(t *testing.T) {
		rc := &fakeRepositoryContext{}
		rc.result(128, "", "permission denied")
		_, err := eval.Call(thread, rulesJS["fetch_git_repository"], eval.Args{
			Positional: []eval.Value{rc.value(attr)},
		})
		require.ErrorContains(t, err, "error running 'git init package' while working with @example:\npermission denied")
	})

	t.Run("UpdateSubmodules", func(t *testing.T) {
		rc := &fakeRepositoryContext{}
		rc.result(0, "", "")
		rc.result(0, "", "")
		gitRepo := &testStruct{attrs: map[string]eval.Value{"directory": eval.String("package")}}
		_, err := eval.Call(thread, gitWorker["update_submodules"], eval.Args{
			Positional: []eval.Value{rc.value(attr), gitRepo},
		})
		require.NoError(t, err)
		_, err = eval.Call(thread, gitWorker["update_submodules"], eval.Args{
			Positional: []eval.Value{rc.value(attr), gitRepo},
			Named:      []eval.NamedArg{{Name: "recursive", Value: eval.True}},
		})
		require.NoError(t, err)
		require.Equal(t, []executedCommand{
			git("-c", "protocol.file.allow=always", "submodule", "update", "--init", "--checkout", "--force"),
			git("-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive", "--checkout", "--force"),
		}, rc.executed)
	})

	t.Run("GitRepo", func(t *testing.T) {
		// git_repo() clones the repository using a single
		// command, and returns the commit and its date.
		rc := &fakeRepositoryContext{}
		rc.result(0, commit+"\n1700000000 +0000", "")
		v, err := eval.Call(thread, gitWorker["git_repo"], eval.Args{
			Positional: []eval.Value{
				rc.value(map[string]eval.Value{
					"branch":                    eval.String(""),
					"commit":                    eval.String(""),
					"init_submodules":           eval.False,
					"recursive_init_submodules": eval.False,
					"remote":                    eval.String(url),
					"shallow_since":             eval.String(""),
					"strip_prefix":              eval.String(""),
					"tag":                       eval.String("v1.0.0"),
					"verbose":                   eval.False,
				}),
				eval.String("checkout"),
			},
		})
		require.NoError(t, err)
		require.Len(t, rc.executed, 1)
		require.Equal(t, []string{"bash", "-c"}, rc.executed[0].arguments[:2])
		require.Equal(t, []string{"git_repo", "checkout", url, "refs/tags/v1.0.0", "--depth=1", "", ""}, rc.executed[0].arguments[3:])

		result := v.(*testStruct)
		require.Equal(t, eval.String(commit), result.attrs["commit"])
		require.Equal(t, eval.String("1700000000 +0000"), result.attrs["shallow_since"])
	})
}
