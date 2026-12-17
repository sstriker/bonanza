package starlark_test

import (
	"maps"
	"slices"
	"testing"

	model_starlark "bonanza.build/pkg/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/starlark/unpack"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

func TestTransitionOutputConfigurationsUnpackerInto(t *testing.T) {
	unpacker := model_starlark.NewTransitionOutputConfigurationsUnpackerInto(unpack.String)
	thread := newTestThread(t)

	newDict := func(entries ...eval.Value) eval.Dict {
		d := eval.NewDict()
		for i := 0; i < len(entries); i += 2 {
			require.NoError(t, d.SetKey(thread, entries[i], entries[i+1]))
		}
		return d
	}
	// summarize converts unpacked output configurations to lists
	// of strings containing the key, followed by the build setting
	// labels and their values in sorted order.
	summarize := func(configurations []model_starlark.TransitionOutputConfiguration[string]) [][]string {
		var summary [][]string
		for _, configuration := range configurations {
			entry := []string{configuration.Key}
			for _, label := range slices.Sorted(maps.Keys(configuration.Outputs)) {
				entry = append(entry, label+"="+util.Must(eval.Repr(thread, configuration.Outputs[label])))
			}
			summary = append(summary, entry)
		}
		return summary
	}

	t.Run("OneToOne", func(t *testing.T) {
		// A single dict is a 1:1 transition, having key "".
		// Build setting labels are retained as written.
		var configurations []model_starlark.TransitionOutputConfiguration[string]
		require.NoError(t, unpacker.UnpackInto(thread, newDict(
			eval.String(":b"), eval.MakeInt(1),
			eval.String("//command_line_option:cpu"), eval.String("k8"),
		), &configurations))
		require.Equal(t, [][]string{{
			"",
			"//command_line_option:cpu=\"k8\"",
			":b=1",
		}}, summarize(configurations))
	})

	t.Run("Empty", func(t *testing.T) {
		var configurations []model_starlark.TransitionOutputConfiguration[string]
		require.NoError(t, unpacker.UnpackInto(thread, eval.NewDict(), &configurations))
		require.Equal(t, [][]string{{""}}, summarize(configurations))
	})

	t.Run("List", func(t *testing.T) {
		// A list is a 1:2+ transition, keyed by index.
		var configurations []model_starlark.TransitionOutputConfiguration[string]
		require.NoError(t, unpacker.UnpackInto(thread, eval.NewList([]eval.Value{
			newDict(eval.String(":a"), eval.MakeInt(1)),
			newDict(eval.String(":a"), eval.MakeInt(2)),
		}), &configurations))
		require.Equal(t, [][]string{
			{"0", ":a=1"},
			{"1", ":a=2"},
		}, summarize(configurations))
	})

	t.Run("DictOfDicts", func(t *testing.T) {
		// A dict of dicts is a 1:2+ transition, sorted by key.
		var configurations []model_starlark.TransitionOutputConfiguration[string]
		require.NoError(t, unpacker.UnpackInto(thread, newDict(
			eval.String("y"), newDict(eval.String(":a"), eval.MakeInt(1)),
			eval.String("x"), newDict(eval.String(":a"), eval.MakeInt(2)),
		), &configurations))
		require.Equal(t, [][]string{
			{"x", ":a=2"},
			{"y", ":a=1"},
		}, summarize(configurations))
	})

	t.Run("InvalidType", func(t *testing.T) {
		var configurations []model_starlark.TransitionOutputConfiguration[string]
		require.EqualError(t, unpacker.UnpackInto(thread, eval.MakeInt(42), &configurations), "got int, want list or dict")
		require.EqualError(t, unpacker.UnpackInto(thread, newDict(eval.MakeInt(1), eval.MakeInt(2)), &configurations), "got int, want string")
	})
}
