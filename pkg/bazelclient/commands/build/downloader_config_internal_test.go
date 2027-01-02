package build

import (
	"os"
	"path/filepath"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/stretchr/testify/require"
)

func TestDownloaderConfigParser(t *testing.T) {
	type part = protorecord.Built[model_analysis_pb.DownloaderConfig_Rewrite_ReplacementPartView]
	literal := func(s string) part {
		return (&model_analysis_pb.DownloaderConfig_Rewrite_ReplacementPartBuilder{}).SetLiteral(s).Build()
	}
	captureGroup := func(index uint32) part {
		return (&model_analysis_pb.DownloaderConfig_Rewrite_ReplacementPartBuilder{}).SetCaptureGroup(index).Build()
	}
	rewrite := func(pattern string, replacement ...part) protorecord.Built[model_analysis_pb.DownloaderConfig_RewriteView] {
		return (&model_analysis_pb.DownloaderConfig_RewriteBuilder{}).
			SetPattern(`\A(?:` + pattern + `)\z`).
			SetReplacement(protorecord.BuildRepeatedMessage(replacement...)).
			Build()
	}
	requireConfig := func(t *testing.T, want *model_analysis_pb.DownloaderConfigBuilder, contents string) {
		t.Helper()
		parser := newDownloaderConfigParser()
		require.NoError(t, parser.parse(contents))
		wantData, err := protorecord.Marshal(want.Build())
		require.NoError(t, err)
		gotData, err := protorecord.Marshal(parser.finalize().Build())
		require.NoError(t, err)
		require.Equal(t, wantData, gotData)
	}

	t.Run("Empty", func(t *testing.T) {
		requireConfig(t, &model_analysis_pb.DownloaderConfigBuilder{}, "")
		requireConfig(t, &model_analysis_pb.DownloaderConfigBuilder{}, "\n# Comment\n  #Another comment\r\n")
	})

	t.Run("Directives", func(t *testing.T) {
		requireConfig(
			t,
			(&model_analysis_pb.DownloaderConfigBuilder{}).
				SetRewrites(protorecord.BuildRepeatedMessage(
					rewrite("(github.com)/(.*)", literal("https://mirror.bazel.build/"), captureGroup(1), literal("/"), captureGroup(2)),
					rewrite("(github.com)/(.*)", literal("https://"), captureGroup(1), literal("/"), captureGroup(2)),
				)).
				SetAllowedHosts(protorecord.BuildRepeatedString("github.com", "mirror.bazel.build")).
				SetBlockedHosts(protorecord.BuildRepeatedString("example.com")).
				SetBlockAllHosts(true).
				SetAllBlockedMessage("See  example.com for more information."),
			`
# Comment
all_blocked_message  See  example.com for more information.
block *
block example.com
block example.com
allow mirror.bazel.build
allow GitHub.com
rewrite (github.com)/(.*) https://mirror.bazel.build/$1/$2
	rewrite   (github.com)/(.*)   https://$1/$2
`,
		)
	})

	t.Run("Replacement", func(t *testing.T) {
		urlEncoded := func(index uint32) part {
			return (&model_analysis_pb.DownloaderConfig_Rewrite_ReplacementPartBuilder{}).SetUrlEncodedCaptureGroup(index).Build()
		}
		for replacement, want := range map[string][]part{
			"$2$0":                             {captureGroup(2), captureGroup(0)},
			"a${2}0":                           {literal("a"), captureGroup(2), literal("0")},
			"$01":                              {captureGroup(1)},
			`\$1\\\a`:                          {literal(`$1\a`)},
			"a/urlencode($1)/${urlencode($2)}": {literal("a/"), urlEncoded(1), literal("/"), urlEncoded(2)},
			`\urlencode`:                       {literal("urlencode")},
			// Like in Bazel, these have no special meaning.
			"a$${b}$c\\": {literal("a$${b}$c\\")},
		} {
			requireConfig(
				t,
				(&model_analysis_pb.DownloaderConfigBuilder{}).
					SetRewrites(protorecord.BuildRepeatedMessage(rewrite("(a)(b)", want...))),
				"rewrite (a)(b) "+replacement,
			)
		}
	})

	t.Run("Invalid", func(t *testing.T) {
		for contents, want := range map[string]string{
			"\nallow":                           "line 2: only the host name is allowed after \"allow\"",
			"block a b":                         "line 1: only the host name is allowed after \"block\"",
			"rewrite a":                         "line 1: only the matching pattern and rewrite pattern are allowed after \"rewrite\"",
			"rewrite ( b":                       "line 1: invalid pattern: error parsing regexp: missing closing ): `(`",
			`rewrite \Qa b`:                     "line 1: pattern cannot be anchored: error parsing regexp: missing closing ): `\\A(?:\\Qa)\\z`",
			"rewrite (a) $10":                   "line 1: invalid rewrite pattern \"$10\": pattern does not have a capture group with index 10",
			"rewrite (a) $99999999999999999999": "line 1: invalid rewrite pattern \"$99999999999999999999\": pattern does not have a capture group with index 99999999999999999999",
			"rewrite (a) urlencode(a)":          "line 1: invalid rewrite pattern \"urlencode(a)\": invalid urlencode() syntax",
			"all_blocked_message":               "line 1: \"all_blocked_message\" must be followed by a message",
			"all_blocked_message a\nall_blocked_message b": "line 2: at most one \"all_blocked_message\" directive is allowed",
			"deny a": "line 1: unknown directive \"deny\"",
		} {
			require.EqualError(t, newDownloaderConfigParser().parse(contents), want, contents)
		}
	})
}

func TestReadDownloaderConfig(t *testing.T) {
	workspaceDirectory := t.TempDir()
	workspacePath := path.LocalFormat.NewParser(workspaceDirectory)
	configPath := filepath.Join(workspaceDirectory, "downloader.cfg")
	require.NoError(t, os.WriteFile(configPath, []byte("block *\n"), 0o666))

	otherConfigPath := filepath.Join(workspaceDirectory, "other.cfg")
	require.NoError(t, os.WriteFile(otherConfigPath, []byte("allow example.com\nall_blocked_message a\n"), 0o666))

	read := func(t *testing.T, configPaths ...string) model_analysis_pb.DownloaderConfigView {
		t.Helper()
		downloaderConfig, err := readDownloaderConfig(configPaths, workspacePath)
		require.NoError(t, err)
		return protorecord.ToView(downloaderConfig.Build())
	}

	require.False(t, read(t).GetBlockAllHosts())

	// Relative paths should be resolved against the workspace, as
	// opposed to the working directory.
	require.True(t, read(t, "downloader.cfg").GetBlockAllHosts())
	require.True(t, read(t, configPath).GetBlockAllHosts())

	// Directives in multiple files should be combined.
	combined := read(t, "downloader.cfg", "other.cfg")
	require.True(t, combined.GetBlockAllHosts())
	require.Equal(t, []string{"example.com"}, combined.GetAllowedHosts().ToSlice())

	// Empty paths should disable the feature.
	require.False(t, read(t, "downloader.cfg", "").GetBlockAllHosts())

	_, err := readDownloaderConfig([]string{"nonexistent.cfg"}, workspacePath)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = readDownloaderConfig([]string{"other.cfg", "other.cfg"}, workspacePath)
	require.EqualError(t, err, otherConfigPath+": line 2: at most one \"all_blocked_message\" directive is allowed")
}
