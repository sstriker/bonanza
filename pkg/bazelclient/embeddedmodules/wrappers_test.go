package embeddedmodules_test

import (
	"testing"

	"bonanza.build/pkg/bazelclient/embeddedmodules"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/compile"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/starlark/resolve"
	"bonanza.build/pkg/starlark/syntax"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

type (
	testReference = object.LocalReference
	testMetadata  = model_core.CreatedObjectTree
)

// depLabelResolver is a label resolver that only knows about an
// external repository named "dep".
type depLabelResolver struct{}

func (depLabelResolver) GetCanonicalRepo(fromCanonicalRepo label.CanonicalRepo, toApparentRepo label.ApparentRepo) (*label.CanonicalRepo, error) {
	if toApparentRepo.String() != "dep" {
		return nil, nil
	}
	canonicalRepo := util.Must(label.NewCanonicalRepo("dep+"))
	return &canonicalRepo, nil
}

func (depLabelResolver) GetRootModule() (label.Module, error) {
	return label.NewModule("main")
}

// loadWrappers executes builtins_core's wrappers.bzl, and returns its
// globals. Symbols that are loaded from other files are replaced with
// their names, so that these can be used as keys to look up providers.
func loadWrappers(t *testing.T, thread *eval.Thread) map[string]eval.Value {
	const filename = "@@builtins_core+//:wrappers.bzl"
	data, err := embeddedmodules.Modules.ReadFile("builtins_core/wrappers.bzl")
	require.NoError(t, err)
	file, err := syntax.Parse(filename, data, syntax.Options{})
	require.NoError(t, err)
	universe := eval.Universe()
	resolvedModule, err := resolve.File(
		file,
		&resolve.BzlDialect,
		/* isPredeclared = */ func(name string) bool {
			return name == "depset" || name == "struct"
		},
		/* isUniversal = */ func(name string) bool {
			_, ok := universe[name]
			return ok
		},
	)
	require.NoError(t, err)

	module := eval.NewInMemoryModule(
		filename,
		map[string]eval.Value{
			"struct": eval.NewBuiltin("struct", func(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
				entries := make(map[string]any, len(args.Named))
				for _, arg := range args.Named {
					entries[arg.Name] = arg.Value
				}
				return newStruct(entries), nil
			}),
		},
		func(thread *eval.Thread, imp compile.Import) (eval.Value, error) {
			return eval.String(imp.Name), nil
		},
	)
	require.NoError(t, eval.ExecFile(thread, compile.File(file, resolvedModule), module))
	return module.Globals()
}

// newStruct creates a struct having the provided fields.
func newStruct(entries map[string]any) eval.Value {
	return model_starlark.NewStructFromDict[testReference, testMetadata](nil, entries)
}

// newLabel creates a Label object.
func newLabel(value string) eval.Value {
	return model_starlark.NewLabel[testReference, testMetadata](util.Must(label.NewCanonicalLabel(value)).AsResolved())
}

// newFile creates a File object of a source file, or that of an output
// file.
func newFile(value string, isOutput bool) eval.Value {
	file := (&model_starlark_pb.FileBuilder{}).SetLabel(value)
	if isOutput {
		file.SetOwner((&model_starlark_pb.File_OwnerBuilder{}).
			SetTargetName("owner").Build())
	}
	return model_starlark.NewFile[testReference, testMetadata](
		model_core.NewSimpleMessage[testReference](protorecord.ToView(file.Build())),
	)
}

// newTarget creates a target, only having the fields that are accessed
// when expanding location functions.
func newTarget(originalLabel, actualLabel string, executable eval.Value, files ...eval.Value) eval.Value {
	return newStruct(map[string]any{
		"original_label": newLabel(originalLabel),
		"label":          newLabel(actualLabel),
		"files": newStruct(map[string]any{
			"to_list": eval.NewBuiltin("to_list", func(*eval.Thread, *eval.Builtin, eval.Args) (eval.Value, error) {
				return eval.NewList(files), nil
			}),
		}),
		"files_to_run": newStruct(map[string]any{
			"executable": executable,
		}),
	})
}

// expandLocation calls ctx.expand_location() from within the
// implementation function of a rule.
func expandLocation(thread *eval.Thread, wrappers map[string]eval.Value, ctx eval.Value, input string, targets ...eval.Value) (string, error) {
	result, err := eval.Call(thread, wrappers["invoke_rule"], eval.Args{
		Positional: []eval.Value{
			eval.NewBuiltin("implementation", func(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
				expandLocation, err := args.Positional[0].(eval.HasAttrs).Attr(thread, "expand_location")
				if err != nil {
					return nil, err
				}
				return eval.Call(thread, expandLocation, eval.Args{
					Positional: []eval.Value{eval.String(input), eval.NewList(targets)},
				})
			}),
			ctx,
		},
	})
	if err != nil {
		return "", err
	}
	return string(result.(eval.String)), nil
}

func TestExpandLocation(t *testing.T) {
	thread := eval.NewThread(t.Context(), eval.Universe())
	thread.SetLocal(model_starlark.LabelResolverKey, depLabelResolver{})
	wrappers := loadWrappers(t, thread)

	ctx := newStruct(map[string]any{
		"actions":     newStruct(nil),
		"attr":        newStruct(nil),
		"bin_dir":     eval.None,
		"exec_groups": eval.NewDict(),
		"label":       newLabel("@@main+//pkg:my_rule"),
		"outputs": newStruct(map[string]any{
			"out":   newFile("@@main+//pkg:out.txt", true),
			"unset": eval.None,
		}),
	})
	targets := []eval.Value{
		newTarget("@@main+//pkg:two", "@@main+//pkg:two", eval.None, newFile("@@main+//pkg:b", false), newFile("@@main+//pkg:a", false)),
		// The same file, built in multiple configurations.
		newTarget("@@main+//pkg:multi", "@@main+//pkg:multi", eval.None, newFile("@@main+//pkg:multi.txt", false), newFile("@@main+//pkg:multi.txt", true)),
		newTarget("@@main+//pkg:empty", "@@main+//pkg:empty", eval.None),
	}

	for name, testCase := range map[string]struct {
		input    string
		expected string
	}{
		"Execpaths":       {"$(execpaths two)", "external/main+/pkg/a external/main+/pkg/b"},
		"Output":          {"$(rootpath out.txt)", "../main+/pkg/out.txt"},
		"DuplicatedPath":  {"$(rootpath multi)", "../main+/pkg/multi.txt"},
		"DuplicatedPaths": {"$(rootpaths multi)", "../main+/pkg/multi.txt"},
		"MakeVariable":    {"$(BINDIR) $$(location two)", "$(BINDIR) $$(location two)"},
	} {
		t.Run(name, func(t *testing.T) {
			output, err := expandLocation(thread, wrappers, ctx, testCase.input, targets...)
			require.NoError(t, err)
			require.Equal(t, testCase.expected, output)
		})
	}

	for name, testCase := range map[string]struct {
		input         string
		expectedError string
	}{
		"MultipleFiles":      {"$(location two)", "expression expands to 2 files, please use $(locations two) instead"},
		"DifferentExecpaths": {"$(execpath multi)", "expression expands to 2 files, please use $(execpaths multi) instead"},
		"NoFiles":            {"$(location empty)", "expression expands to no files"},
		"UndeclaredLabel":    {"$(location other)", "is not declared as a prerequisite of this rule"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := expandLocation(thread, wrappers, ctx, testCase.input, targets...)
			require.ErrorContains(t, err, testCase.expectedError)
		})
	}
}

func TestExpandTestArgs(t *testing.T) {
	thread := eval.NewThread(t.Context(), eval.Universe())
	thread.SetLocal(model_starlark.LabelResolverKey, depLabelResolver{})
	expandTestArgs := loadWrappers(t, thread)["expand_test_args"]
	require.NotNil(t, expandTestArgs)

	newToolchain := func(variables map[string]string) eval.Value {
		variablesDict := eval.NewDict()
		for name, value := range variables {
			require.NoError(t, variablesDict.SetKey(thread, eval.String(name), eval.String(value)))
		}
		toolchain := eval.NewDict()
		require.NoError(t, toolchain.SetKey(thread, eval.String("TemplateVariableInfo"), newStruct(map[string]any{
			"variables": variablesDict,
		})))
		return toolchain
	}

	ctx := newStruct(map[string]any{
		"label": newLabel("@@main+//pkg:my_test"),
		"outputs": newStruct(map[string]any{
			"out":   newFile("@@main+//pkg:out.txt", true),
			"unset": eval.None,
		}),
		"attr": newStruct(map[string]any{
			"srcs": eval.NewList([]eval.Value{
				// Targets in srcs expand to all files,
				// even if they have an executable.
				newTarget("@@main+//pkg:src", "@@main+//pkg:src", newFile("@@main+//pkg:src", true), newFile("@@main+//pkg:src.b", false), newFile("@@main+//pkg:src.a", false)),
			}),
			"deps": eval.NewList([]eval.Value{
				// The same file, built in multiple
				// configurations.
				newTarget("@@main+//pkg:multi", "@@main+//pkg:multi", eval.None, newFile("@@main+//pkg:multi.txt", false), newFile("@@main+//pkg:multi.txt", true)),
			}),
			"data": eval.NewList([]eval.Value{
				newTarget("@@main+//pkg:data.txt", "@@main+//pkg:data.txt", eval.None, newFile("@@main+//pkg:data.txt", false)),
				newTarget("@@main+//pkg:with space's", "@@main+//pkg:with space's", eval.None, newFile("@@main+//pkg:with space's", false)),
				newTarget("@@main+//pkg:a~b.txt", "@@main+//pkg:a~b.txt", eval.None, newFile("@@main+//pkg:a~b.txt", false)),
				newTarget("@@main+//pkg:empty", "@@main+//pkg:empty", eval.None),
				newTarget("@@main+//pkg:alias", "@@dep+//tools:bin", newFile("@@dep+//tools:bin", true), newFile("@@dep+//tools:bin", true), newFile("@@dep+//tools:bin.debug", true)),
			}),
			// Attributes with these names that are not
			// lists of labels should be ignored.
			"tools": eval.NewList([]eval.Value{eval.String("data.txt")}),
			// Attributes that Bazel does not consider.
			"other": eval.NewList([]eval.Value{
				newTarget("@@main+//pkg:other", "@@main+//pkg:other", eval.None, newFile("@@main+//pkg:other", false)),
			}),
			"__default_toolchains": eval.NewList([]eval.Value{
				newToolchain(map[string]string{
					"BINDIR":     "bazel-out/bin",
					"TWO_TOKENS": "a 'b c'",
					"RECURSIVE":  "$(BINDIR)/x",
				}),
			}),
			"toolchains": eval.NewList([]eval.Value{
				newToolchain(map[string]string{"FROM_TARGET": "x"}),
			}),
		}),
	})
	expand := func(ctx eval.Value, args ...string) ([]string, error) {
		argValues := make([]eval.Value, 0, len(args))
		for _, arg := range args {
			argValues = append(argValues, eval.String(arg))
		}
		result, err := eval.Call(thread, expandTestArgs, eval.Args{
			Positional: []eval.Value{ctx, eval.NewList(argValues)},
		})
		if err != nil {
			return nil, err
		}
		elements, err := eval.Elements(thread, result)
		if err != nil {
			return nil, err
		}
		tokens := make([]string, 0, len(elements))
		for _, element := range elements {
			tokens = append(tokens, string(element.(eval.String)))
		}
		return tokens, nil
	}

	for name, testCase := range map[string]struct {
		args     []string
		expected []string
	}{
		"Empty":      {nil, []string{}},
		"Plain":      {[]string{"--foo", "bar"}, []string{"--foo", "bar"}},
		"Whitespace": {[]string{" a\t b ", "", "  "}, []string{"a", "b"}},
		"Newline":    {[]string{"a\nb"}, []string{"a\nb"}},
		"Quotes": {
			[]string{`'a b'"c d"e`, `''`, `""`, `'"'`, `"'"`},
			[]string{"a bc de", "", "", `"`, "'"},
		},
		"Backslashes": {
			[]string{`a\ b`, `'a\b'`, `"a\b\"\\"`, `\'`, `\\`},
			[]string{"a b", `a\b`, `a\b"\`, "'", `\`},
		},
		"NonASCII": {[]string{"naïve '日本 語'"}, []string{"naïve", "日本 語"}},

		"MakeVariables": {
			[]string{"$(BINDIR)/$(FROM_TARGET)", "$$HOME", "$$(BINDIR)"},
			[]string{"bazel-out/bin/x", "$HOME", "$(BINDIR)"},
		},
		// Tokenization happens after expansion.
		"MakeVariableTokenized": {[]string{"$(TWO_TOKENS)", "'$(BINDIR) x'"}, []string{"a", "b c", "bazel-out/bin x"}},

		// Unlike for ctx.expand_location(), $(location) expands
		// to the root path. These paths are relative to the
		// directory of any repository in the runfiles directory.
		"Location":      {[]string{"--data=$(location data.txt)"}, []string{"--data=../main+/pkg/data.txt"}},
		"Rootpath":      {[]string{"$(rootpath :data.txt)"}, []string{"../main+/pkg/data.txt"}},
		"Execpath":      {[]string{"$(execpath //pkg:data.txt)"}, []string{"external/main+/pkg/data.txt"}},
		"Rlocationpath": {[]string{"$(rlocationpath data.txt)"}, []string{"main+/pkg/data.txt"}},
		"Locations":     {[]string{"$(locations src)"}, []string{"../main+/pkg/src.a", "../main+/pkg/src.b"}},
		"Rootpaths":     {[]string{"'$(rootpaths src)'"}, []string{"../main+/pkg/src.a ../main+/pkg/src.b"}},
		"Output":        {[]string{"$(location out.txt)"}, []string{"../main+/pkg/out.txt"}},
		"Escaped":       {[]string{"$$(location data.txt)"}, []string{"$(location", "data.txt)"}},

		// Paths that contain special characters are quoted, so
		// that they are not split during tokenization.
		"SpecialCharacters": {[]string{"$(location with space's)"}, []string{"../main+/pkg/with space's"}},

		"Tilde": {[]string{`"$(location a~b.txt)"`}, []string{"../main+/pkg/a~b.txt"}},

		// Targets that have an executable expand to it, and can
		// be referred to both through an alias and directly.
		"Alias":           {[]string{"$(location alias)"}, []string{"../dep+/tools/bin"}},
		"AliasedTarget":   {[]string{"$(locations @dep//tools:bin)"}, []string{"../dep+/tools/bin"}},
		"DuplicatedPaths": {[]string{"$(location multi)"}, []string{"../main+/pkg/multi.txt"}},
	} {
		t.Run(name, func(t *testing.T) {
			tokens, err := expand(ctx, testCase.args...)
			require.NoError(t, err)
			require.Equal(t, testCase.expected, tokens)
		})
	}

	for name, testCase := range map[string]struct {
		arg           string
		expectedError string
	}{
		"UnterminatedSingleQuotation": {"'a", "unterminated quotation: 'a"},
		"UnterminatedDoubleQuotation": {`"a`, `unterminated quotation: "a`},
		"TrailingBackslash":           {`a\`, `backslash at end of string: a\`},
		"UndefinedVariable":           {"$(UNKNOWN)", "$(UNKNOWN) not defined"},
		"UndefinedFunction":           {"$(unknown data.txt)", "$(unknown data.txt) not defined"},
		"UnescapedDollar":             {"$HOME", "$(H) not defined"},
		"RecursiveVariable":           {"$(RECURSIVE)", "TODO: expand value \"$(BINDIR)/x\" of make variable $(RECURSIVE) recursively"},
		"UndeclaredLabel":             {"$(location other)", "is not declared as a prerequisite of this rule"},
		"MultipleFiles":               {"$(location src)", "expression expands to 2 files, please use $(locations src) instead"},
		"DifferentExecpaths":          {"$(execpath multi)", "expression expands to 2 files, please use $(execpaths multi) instead"},
		"NoFiles":                     {"$(locations empty)", "expression expands to no files"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := expand(ctx, testCase.arg)
			require.ErrorContains(t, err, testCase.expectedError)
		})
	}

	t.Run("NoMakeVariables", func(t *testing.T) {
		// Rules may opt out of having access to make variables.
		ctx := newStruct(map[string]any{
			"label":   newLabel("@@main+//pkg:my_test"),
			"outputs": newStruct(nil),
			"attr":    newStruct(nil),
		})
		tokens, err := expand(ctx, "a b")
		require.NoError(t, err)
		require.Equal(t, []string{"a", "b"}, tokens)

		_, err = expand(ctx, "$(BINDIR)")
		require.ErrorContains(t, err, "$(BINDIR) not defined")
	})
}
