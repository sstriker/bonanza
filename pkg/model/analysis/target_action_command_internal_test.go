package analysis

import (
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/stretchr/testify/require"
)

func TestSpillArguments(t *testing.T) {
	// Arguments, grouped by the Args.add*() call that yielded them.
	argumentGroups := [][]string{
		{"--foo"},
		{"bar baz", "it's"},
		{},
		{"--qux", "a", "b"},
		{"", "c", "d"},
	}
	newUseParamFile := func(format model_analysis_pb.Args_UseParamFile_Format, paramFileArg string, useAlways bool) model_analysis_pb.Args_UseParamFileView {
		return protorecord.ToView(
			(&model_analysis_pb.Args_UseParamFileBuilder{}).
				SetFormat(format).
				SetParamFileArg(paramFileArg).
				SetUseAlways(useAlways).
				Build(),
		)
	}

	t.Run("NoParamFile", func(t *testing.T) {
		// Without Args.use_param_file(), arguments should be
		// placed on the command line, regardless of their size.
		arguments, _, spilled, err := spillArguments(argumentGroups, model_analysis_pb.Args_UseParamFileView{}, maximumCommandLineSizeBytes, "params")
		require.NoError(t, err)
		require.False(t, spilled)
		require.Equal(t, []string{"--foo", "bar baz", "it's", "--qux", "a", "b", "", "c", "d"}, arguments)
	})

	t.Run("BelowLimit", func(t *testing.T) {
		// Arguments that fit should remain on the command line.
		arguments, _, spilled, err := spillArguments(argumentGroups, newUseParamFile(model_analysis_pb.Args_UseParamFile_SHELL, "@%s", false), 0, "params")
		require.NoError(t, err)
		require.False(t, spilled)
		require.Equal(t, []string{"--foo", "bar baz", "it's", "--qux", "a", "b", "", "c", "d"}, arguments)
	})

	t.Run("AboveLimit", func(t *testing.T) {
		// Arguments should be spilled if the command line would
		// exceed the limit, including the arguments of Args
		// objects preceding it.
		arguments, contents, spilled, err := spillArguments(argumentGroups, newUseParamFile(model_analysis_pb.Args_UseParamFile_MULTILINE, "--params=%s", false), maximumCommandLineSizeBytes-10, "dir/params")
		require.NoError(t, err)
		require.True(t, spilled)
		require.Equal(t, []string{"--params=dir/params"}, arguments)
		require.Equal(t, "--foo\nbar baz\nit's\n--qux\na\nb\n\nc\nd\n", string(contents))
	})

	t.Run("UseAlways", func(t *testing.T) {
		// Arguments should be spilled regardless of their size,
		// and be shell-quoted if requested. Percent signs in
		// the param file argument should be unescaped.
		arguments, contents, spilled, err := spillArguments(argumentGroups, newUseParamFile(model_analysis_pb.Args_UseParamFile_SHELL, "--x=%%%s", true), 0, "params")
		require.NoError(t, err)
		require.True(t, spilled)
		require.Equal(t, []string{"--x=%params"}, arguments)
		require.Equal(t, "--foo\n'bar baz'\nit\\'s\n--qux\na\nb\n''\nc\nd\n", string(contents))
	})

	t.Run("FlagPerLineBelowLimit", func(t *testing.T) {
		// The arguments of each Args.add*() call yielding two or
		// more arguments should be joined, even if they are not
		// spilled. The first argument is omitted if empty.
		arguments, _, spilled, err := spillArguments(argumentGroups, newUseParamFile(model_analysis_pb.Args_UseParamFile_FLAG_PER_LINE, "--flagfile=%s", false), 0, "params")
		require.NoError(t, err)
		require.False(t, spilled)
		require.Equal(t, []string{"--foo", "bar baz=it's", "--qux=a b", "c d"}, arguments)
	})

	t.Run("FlagPerLineAboveLimit", func(t *testing.T) {
		// Only flags should be spilled. Other arguments should
		// follow the argument referring to the param file.
		arguments, contents, spilled, err := spillArguments(
			append([][]string{{"--long", strings.Repeat("x", maximumCommandLineSizeBytes)}}, argumentGroups...),
			newUseParamFile(model_analysis_pb.Args_UseParamFile_FLAG_PER_LINE, "--flagfile=%s", false),
			0,
			"params",
		)
		require.NoError(t, err)
		require.True(t, spilled)
		require.Equal(t, []string{"--flagfile=params", "bar baz=it's", "c d"}, arguments)
		require.Equal(t, "--long="+strings.Repeat("x", maximumCommandLineSizeBytes)+"\n--foo\n--qux=a b\n", string(contents))
	})

	t.Run("InvalidParamFileArg", func(t *testing.T) {
		// Param file arguments without a single "%s" can't
		// refer to the param file.
		_, _, _, err := spillArguments(argumentGroups, newUseParamFile(model_analysis_pb.Args_UseParamFile_SHELL, "--params", true), 0, "params")
		require.Error(t, err)
	})
}

func TestGetParamFileName(t *testing.T) {
	// Names should be valid filenames, regardless of what the
	// identifier of the action looks like, and differ between
	// actions and between Args objects of the same action.
	name := getParamFileName([]byte("dir/output.o"), 0)
	_, ok := path.NewComponent(name)
	require.True(t, ok)
	require.NotEqual(t, name, getParamFileName([]byte("dir/output.o"), 1))
	require.NotEqual(t, getParamFileName([]byte("a"), 0), getParamFileName([]byte("b"), 0))
}
