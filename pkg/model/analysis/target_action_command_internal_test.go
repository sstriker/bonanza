package analysis

import (
	"testing"

	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/stretchr/testify/require"
)

func TestFormatParamFile(t *testing.T) {
	// Arguments, grouped by the Args.add*() call that yielded them.
	argumentGroups := [][]string{
		{"--foo"},
		{"bar baz", "it's"},
		{},
		{"--qux", "a", "b"},
	}

	t.Run("Multiline", func(t *testing.T) {
		// Arguments should be written verbatim, one per line.
		contents, unspilledArguments, err := formatParamFile(argumentGroups, model_analysis_pb.Args_UseParamFile_MULTILINE)
		require.NoError(t, err)
		require.Equal(t, "--foo\nbar baz\nit's\n--qux\na\nb\n", string(contents))
		require.Empty(t, unspilledArguments)
	})

	t.Run("Shell", func(t *testing.T) {
		// Arguments that are not safe to pass to a shell should
		// be quoted.
		contents, unspilledArguments, err := formatParamFile(argumentGroups, model_analysis_pb.Args_UseParamFile_SHELL)
		require.NoError(t, err)
		require.Equal(t, "--foo\n'bar baz'\nit\\'s\n--qux\na\nb\n", string(contents))
		require.Empty(t, unspilledArguments)
	})

	t.Run("FlagPerLine", func(t *testing.T) {
		// The arguments of each Args.add*() call should be
		// placed on a single line. Lines that aren't flags
		// should remain on the command line.
		contents, unspilledArguments, err := formatParamFile(argumentGroups, model_analysis_pb.Args_UseParamFile_FLAG_PER_LINE)
		require.NoError(t, err)
		require.Equal(t, "--foo\n--qux=a b\n", string(contents))
		require.Equal(t, []string{"bar baz=it's"}, unspilledArguments)
	})

	t.Run("Empty", func(t *testing.T) {
		for _, format := range []model_analysis_pb.Args_UseParamFile_Format{
			model_analysis_pb.Args_UseParamFile_MULTILINE,
			model_analysis_pb.Args_UseParamFile_SHELL,
			model_analysis_pb.Args_UseParamFile_FLAG_PER_LINE,
		} {
			contents, unspilledArguments, err := formatParamFile(nil, format)
			require.NoError(t, err)
			require.Empty(t, contents)
			require.Empty(t, unspilledArguments)
		}
	})
}

func TestGetParamFileName(t *testing.T) {
	// Names should be valid filenames, regardless of what the
	// identifier of the action looks like, and differ between
	// actions and between Args objects of the same action.
	require.Equal(t, "params-efc80ad1b088c986bd9e168fdad92e64-0", getParamFileName([]byte("dir/output.o"), 0))
	require.NotEqual(t, getParamFileName([]byte("dir/output.o"), 0), getParamFileName([]byte("dir/output.o"), 1))
	require.NotEqual(t, getParamFileName([]byte("a"), 0), getParamFileName([]byte("b"), 0))
}
