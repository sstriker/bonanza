package test

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"bonanza.build/pkg/bazelclient/arguments"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/stretchr/testify/require"
)

func TestWriteTestSummary(t *testing.T) {
	passedTest := testOutcome{
		label:  "@@main+//foo:passing_test",
		status: model_analysis_pb.TestResult_Value_PASSED,
		getExitCode: func() (int64, error) {
			return 0, nil
		},
		writeLogs: func(w io.Writer) error {
			_, err := io.WriteString(w, "all good\n")
			return err
		},
	}
	failedTest := testOutcome{
		label:  "@@main+//foo:failing_test",
		status: model_analysis_pb.TestResult_Value_FAILED,
		getExitCode: func() (int64, error) {
			return 1, nil
		},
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
