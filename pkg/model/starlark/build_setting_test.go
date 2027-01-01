package starlark_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestBuildSettingScopeUnpackerInto(t *testing.T) {
	ctrl := gomock.NewController(t)
	unpacker := model_starlark.NewBuildSettingScopeUnpackerInto[object.LocalReference, model_core.CreatedObjectTree](
		util.Must(label.NewCanonicalPackage("@@main+//foo")),
	)
	newThread := func() *eval.Thread {
		thread := newTestThread(t)
		thread.SetLocal(model_starlark.LabelResolverKey, NewMockLabelResolver(ctrl))
		return thread
	}

	t.Run("Success", func(t *testing.T) {
		for input, expected := range map[string]*model_starlark_pb.BuildSettingScopeBuilder{
			"target": (&model_starlark_pb.BuildSettingScopeBuilder{}).
				SetTarget((&wellknown.EmptyBuilder{}).Build()),
			"project": (&model_starlark_pb.BuildSettingScopeBuilder{}).
				SetProject((&wellknown.EmptyBuilder{}).Build()),
			"universal": (&model_starlark_pb.BuildSettingScopeBuilder{}).
				SetUniversal((&wellknown.EmptyBuilder{}).Build()),
			"exec:--:host_flag": (&model_starlark_pb.BuildSettingScopeBuilder{}).
				SetExec("@@main+//foo:host_flag"),
			"exec:--//bar:host": (&model_starlark_pb.BuildSettingScopeBuilder{}).
				SetExec("@@main+//bar:host"),
			"exec:--@@other+//:baz": (&model_starlark_pb.BuildSettingScopeBuilder{}).
				SetExec("@@other+//:baz"),
		} {
			var scope *model_starlark_pb.BuildSettingScopeBuilder
			require.NoError(t, unpacker.UnpackInto(newThread(), eval.String(input), &scope), input)
			protorecordtest.RequireEqual(t, expected, scope)
		}
	})

	t.Run("Canonicalize", func(t *testing.T) {
		v, err := unpacker.Canonicalize(newThread(), eval.String("exec:--:host_flag"))
		require.NoError(t, err)
		require.Equal(t, eval.String("exec:--@@main+//foo:host_flag"), v)
	})

	t.Run("Failure", func(t *testing.T) {
		for _, input := range []eval.Value{
			eval.String(""),
			eval.String("default"),
			eval.String("Target"),
			eval.String("exec:--"),
			eval.MakeInt(42),
		} {
			var scope *model_starlark_pb.BuildSettingScopeBuilder
			require.Error(t, unpacker.UnpackInto(newThread(), input, &scope), util.Must(eval.Repr(newThread(), input)))
		}
	})
}

func TestStringDictBuildSettingType(t *testing.T) {
	ctrl := gomock.NewController(t)
	canonicalizer := model_starlark.NewStringDictBuildSettingType[object.LocalReference, model_core.CreatedObjectTree]().
		GetCanonicalizer(util.Must(label.NewCanonicalPackage("@@main+//foo")))

	t.Run("CanonicalizeStringList", func(t *testing.T) {
		for _, tc := range []struct {
			values   []string
			expected string
		}{
			// Each value sets a single entry. Values are not
			// split on commas.
			{[]string{"a=1"}, `{"a": "1"}`},
			{[]string{"a=1,b=2"}, `{"a": "1,b=2"}`},
			{[]string{"a=b=c"}, `{"a": "b=c"}`},
			{[]string{"a="}, `{"a": ""}`},
			// Entries are sorted by key, regardless of the
			// order in which they are provided.
			{[]string{"b=2", "a=1"}, `{"a": "1", "b": "2"}`},
			{[]string{"a=1", "b=2"}, `{"a": "1", "b": "2"}`},
			// The last value of each key is used.
			{[]string{"a=1", "a=2"}, `{"a": "2"}`},
			{[]string{"a=1", "b=2", "a=3"}, `{"a": "3", "b": "2"}`},
		} {
			v, err := canonicalizer.CanonicalizeStringList(tc.values, NewMockLabelResolver(ctrl))
			require.NoError(t, err, tc.values)
			require.Equal(t, tc.expected, util.Must(eval.Repr(newTestThread(t), v)), tc.values)
		}

		for _, value := range []string{"", "a", "=1"} {
			_, err := canonicalizer.CanonicalizeStringList([]string{value, "a=1"}, NewMockLabelResolver(ctrl))
			require.ErrorContains(t, err, "dict entries must be of the form \"key=value\"", value)
		}
	})

	t.Run("Canonicalize", func(t *testing.T) {
		thread := newTestThread(t)
		d := eval.NewDict()
		require.NoError(t, d.SetKey(thread, eval.String("b"), eval.String("2")))
		require.NoError(t, d.SetKey(thread, eval.String("a"), eval.String("1")))
		v, err := canonicalizer.Canonicalize(thread, d)
		require.NoError(t, err)
		require.Equal(t, `{"a": "1", "b": "2"}`, util.Must(eval.Repr(thread, v)))

		_, err = canonicalizer.Canonicalize(thread, eval.NewList([]eval.Value{eval.String("a=1")}))
		require.EqualError(t, err, "got list, want dict")
	})
	t.Run("OnlyAvailableToBazelTools", func(t *testing.T) {
		source := "setting = config.string_dict(flag = True)\n"
		_, err := execBzlFile(
			newTestThread(t),
			util.Must(label.NewCanonicalLabel("@@bazel_tools+//command_line_option:settings.bzl")),
			source,
			nil,
		)
		require.NoError(t, err)

		for _, repo := range []string{"main+", "rules_foo+", "builtins_core+"} {
			_, err := execBzlFile(
				newTestThread(t),
				util.Must(label.NewCanonicalLabel("@@"+repo+"//:settings.bzl")),
				source,
				nil,
			)
			require.ErrorContains(t, err, "config.string_dict: only available to files in bazel_tools", repo)
		}
	})
}
