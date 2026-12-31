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
