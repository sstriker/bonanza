package test

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

func TestNewTestSummaryKey(t *testing.T) {
	currentPackage := util.Must(label.NewCanonicalPackage("@@main+//foo"))
	newKey := func(args *arguments.TestCommand) model_analysis_pb.TestSummary_KeyView {
		key, err := newTestSummaryKey(currentPackage, args)
		require.NoError(t, err)
		return protorecord.ToView(key.Build())
	}

	t.Run("NoTagFilters", func(t *testing.T) {
		key := newKey(&arguments.TestCommand{
			Arguments: []string{"..."},
		})
		require.Equal(t, "let v0 = @@main+//foo/... in $v0 - tag(manual, $v0)", key.GetQuery())
		require.Empty(t, key.GetTestTagFilters().ToSlice())
	})

	t.Run("TagFilters", func(t *testing.T) {
		// Like Bazel, --build_tag_filters only affects which
		// targets are built. --test_tag_filters is passed on
		// to TestSummary, which applies it after expanding
		// test suites.
		key := newKey(&arguments.TestCommand{
			Arguments: []string{"..."},
			BuildFlags: arguments.BuildFlags{
				BuildTagFilters: "c",
			},
			TestFlags: arguments.TestFlags{
				TestTagFilters: "a,,-b",
			},
		})
		require.Equal(t, "let v0 = @@main+//foo/... in $v0 - tag(manual, $v0)", key.GetQuery())
		require.Equal(t, []string{"a", "-b"}, key.GetTestTagFilters().ToSlice())
	})

	t.Run("InvalidTargetPattern", func(t *testing.T) {
		_, err := newTestSummaryKey(currentPackage, &arguments.TestCommand{
			Arguments: []string{"//foo:bar:baz"},
		})
		require.Error(t, err)
	})
}

func TestWriteTestSummary(t *testing.T) {
	passedTest := testOutcome{
		label:    "@@main+//foo:passing_test",
		status:   model_analysis_pb.TestResult_Value_PASSED,
		exitCode: 0,
		writeLogs: func(w io.Writer) error {
			_, err := io.WriteString(w, "all good\n")
			return err
		},
	}
	failedTest := testOutcome{
		label:    "@@main+//foo:failing_test",
		status:   model_analysis_pb.TestResult_Value_FAILED,
		exitCode: 1,
		writeLogs: func(w io.Writer) error {
			_, err := io.WriteString(w, "running\nassertion failed\n")
			return err
		},
	}

	t.Run("NoTests", func(t *testing.T) {
		var b bytes.Buffer
		exitCode, err := writeTestSummary(&b, nil, arguments.TestOutput_Summary)
		require.NoError(t, err)
		require.Equal(t, 4, exitCode)
		require.Equal(t, "ERROR: No test targets were found, yet testing was requested\n", b.String())
	})

	t.Run("AllPassed", func(t *testing.T) {
		var b bytes.Buffer
		exitCode, err := writeTestSummary(&b, []testOutcome{passedTest}, arguments.TestOutput_Summary)
		require.NoError(t, err)
		require.Equal(t, 0, exitCode)
		require.Contains(t, b.String(), "@@main+//foo:passing_test")
		require.Contains(t, b.String(), " PASSED\n")
		require.Contains(t, b.String(), "Executed 1 out of 1 test: 1 test passes.\n")
		require.NotContains(t, b.String(), "all good")
	})

	t.Run("FailureWithErrorsOutput", func(t *testing.T) {
		// Only the logs of failed tests are printed.
		var b bytes.Buffer
		exitCode, err := writeTestSummary(&b, []testOutcome{failedTest, passedTest}, arguments.TestOutput_Errors)
		require.NoError(t, err)
		require.Equal(t, 3, exitCode)
		require.Contains(t, b.String(), "==================== Test output for @@main+//foo:failing_test:\nrunning\nassertion failed\n")
		require.NotContains(t, b.String(), "all good")
		require.Contains(t, b.String(), " FAILED (exit code 1)\n")
		require.Contains(t, b.String(), "Executed 2 out of 2 tests: 1 test passes and 1 fails.\n")
	})

	t.Run("AllOutput", func(t *testing.T) {
		var b bytes.Buffer
		exitCode, err := writeTestSummary(&b, []testOutcome{failedTest, passedTest}, arguments.TestOutput_All)
		require.NoError(t, err)
		require.Equal(t, 3, exitCode)
		require.Contains(t, b.String(), "all good\n")
		require.Contains(t, b.String(), "assertion failed\n")
	})

	t.Run("LogsUnavailable", func(t *testing.T) {
		brokenTest := failedTest
		brokenTest.writeLogs = func(w io.Writer) error {
			return errors.New("object not found")
		}
		var b bytes.Buffer
		_, err := writeTestSummary(&b, []testOutcome{brokenTest}, arguments.TestOutput_Errors)
		require.ErrorContains(t, err, "object not found")
	})
}

func TestLineTerminatingWriter(t *testing.T) {
	for input, expected := range map[string]string{
		"":         "",
		"a\n":      "a\n",
		"a":        "a\n",
		"a\nb":     "a\nb\n",
		"a\nb\n\n": "a\nb\n\n",
	} {
		var b bytes.Buffer
		w := lineTerminatingWriter{w: &b}
		_, err := io.WriteString(&w, input)
		require.NoError(t, err)
		require.NoError(t, w.terminateLine())
		require.Equal(t, expected, b.String(), "input %#v", input)
	}
}
