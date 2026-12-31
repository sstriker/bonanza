package test

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/label"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

func TestNewQueries(t *testing.T) {
	currentPackage := util.Must(label.NewCanonicalPackage("@@main+//foo"))
	getQueries := func(args *arguments.TestCommand) (string, string) {
		buildQuery, testQuery, err := newQueries(currentPackage, args)
		require.NoError(t, err)
		return label.QueryToString(buildQuery), label.QueryToString(testQuery)
	}

	t.Run("NoTagFilters", func(t *testing.T) {
		buildQuery, testQuery := getQueries(&arguments.TestCommand{
			Arguments: []string{"..."},
		})
		require.Equal(t, "let v0 = @@main+//foo/... in let v1 = $v0 - tag(manual, $v0) in $v1 + tests($v1)", buildQuery)
		require.Equal(t, "let v0 = @@main+//foo/... in tests($v0 - tag(manual, $v0))", testQuery)
	})

	t.Run("TagFilters", func(t *testing.T) {
		// Like Bazel, --build_tag_filters only affects which
		// targets are built, and tests that are executed are
		// built regardless. --test_tag_filters is applied to
		// the tests after expanding test suites, in both the
		// query of the targets to build and the query of the
		// tests to execute.
		buildQuery, testQuery := getQueries(&arguments.TestCommand{
			Arguments: []string{"..."},
			BuildFlags: arguments.BuildFlags{
				BuildTagFilters: "c",
			},
			TestFlags: arguments.TestFlags{
				TestTagFilters: "a,,-b",
			},
		})
		require.Equal(t, "let v0 = @@main+//foo/... in let v1 = tag(manual, $v0) in let v2 = tests($v0 - $v1) in tag(c, $v0) - $v1 + (tag(a, $v2) - tag(b, $v2))", buildQuery)
		require.Equal(t, "let v0 = @@main+//foo/... in let v1 = tests($v0 - tag(manual, $v0)) in tag(a, $v1) - tag(b, $v1)", testQuery)
	})

	t.Run("InvalidTargetPattern", func(t *testing.T) {
		_, _, err := newQueries(currentPackage, &arguments.TestCommand{
			Arguments: []string{"//foo:bar:baz"},
		})
		require.Error(t, err)
	})
}

func TestWriteTestSummary(t *testing.T) {
	passedTest := testOutcome{
		label:    "@@main+//foo:passing_test",
		exitCode: 0,
		writeLogs: func(w io.Writer) error {
			_, err := io.WriteString(w, "all good\n")
			return err
		},
	}
	failedTest := testOutcome{
		label:    "@@main+//foo:failing_test",
		exitCode: 1,
		writeLogs: func(w io.Writer) error {
			_, err := io.WriteString(w, "running\nassertion failed\n")
			return err
		},
	}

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
		require.Contains(t, b.String(), " FAILED\n")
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

	t.Run("TimedOut", func(t *testing.T) {
		// Tests that time out fail, regardless of their exit
		// code.
		timedOutTest := passedTest
		timedOutTest.timedOut = true
		var b bytes.Buffer
		exitCode, err := writeTestSummary(&b, []testOutcome{timedOutTest}, arguments.TestOutput_Summary)
		require.NoError(t, err)
		require.Equal(t, 3, exitCode)
		require.Contains(t, b.String(), " TIMEOUT\n")
		require.Contains(t, b.String(), "Executed 1 out of 1 test: 0 tests pass and 1 fails.\n")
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
