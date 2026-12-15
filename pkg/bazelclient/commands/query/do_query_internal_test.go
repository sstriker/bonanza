package query

import (
	"fmt"
	"strings"
	"testing"

	"bonanza.build/pkg/bazelclient/formatted"

	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// recordingLogger is a logging.Logger that records the messages that
// are logged, prefixed with their severity.
type recordingLogger struct {
	lines []string
}

func (l *recordingLogger) log(severity string, message formatted.Node) {
	var b strings.Builder
	formatted.WritePlainText(message, &b)
	l.lines = append(l.lines, severity+": "+b.String())
}

func (l *recordingLogger) Error(message formatted.Node)   { l.log("ERROR", message) }
func (*recordingLogger) Fatal(message formatted.Node)     { panic("unexpected call to Fatal()") }
func (l *recordingLogger) Info(message formatted.Node)    { l.log("INFO", message) }
func (l *recordingLogger) Warning(message formatted.Node) { l.log("WARNING", message) }
func (*recordingLogger) RemovePreviousLines(int)          {}

func TestReportQueryErrors(t *testing.T) {
	t.Run("NoErrors", func(t *testing.T) {
		for _, keepGoing := range []bool{false, true} {
			var logger recordingLogger
			require.Equal(t, 0, reportQueryErrors(&logger, "deps(//...)", nil, keepGoing))
			require.Empty(t, logger.lines)
		}
	})

	errs := []queryError{
		{subject: "@@main+//broken", message: "fail() called"},
		{subject: "@@main+//p:x", message: "target \"@@main+//p:x\" does not exist"},
	}

	t.Run("KeepGoing", func(t *testing.T) {
		var logger recordingLogger
		require.Equal(t, 3, reportQueryErrors(&logger, "deps(//...)", errs, true))
		require.Equal(t, []string{
			"ERROR: @@main+//broken: fail() called",
			"ERROR: @@main+//p:x: target \"@@main+//p:x\" does not exist",
			"WARNING: --keep_going specified, ignoring errors. Results may be inaccurate",
		}, logger.lines)
	})

	t.Run("NoKeepGoing", func(t *testing.T) {
		// Results of a previous invocation with --keep_going
		// were reused. The query is reported as failed.
		var logger recordingLogger
		require.Equal(t, 7, reportQueryErrors(&logger, "deps(//...)", errs, false))
		require.Equal(t, []string{
			"ERROR: @@main+//broken: fail() called",
			"ERROR: @@main+//p:x: target \"@@main+//p:x\" does not exist",
			"ERROR: Evaluation of query \"deps(//...)\" failed",
		}, logger.lines)
	})

	t.Run("Limit", func(t *testing.T) {
		// At most 100 errors are printed, followed by the
		// total count.
		var manyErrs []queryError
		for i := 0; i < 150; i++ {
			manyErrs = append(manyErrs, queryError{
				subject: fmt.Sprintf("@@main+//p%03d", i),
				message: "fail() called",
			})
		}
		var logger recordingLogger
		require.Equal(t, 3, reportQueryErrors(&logger, "//...", manyErrs, true))
		require.Len(t, logger.lines, 102)
		require.Equal(t, "ERROR: @@main+//p099: fail() called", logger.lines[99])
		require.Equal(t, "ERROR: 150 errors in total, of which the first 100 are shown", logger.lines[100])
	})
}

func TestGetQueryFailureExitCode(t *testing.T) {
	// Failures of keys are failures of the query.
	require.Equal(t, 7, getQueryFailureExitCode(status.New(codes.Unknown, "fail() called"), true))
	require.Equal(t, 7, getQueryFailureExitCode(status.New(codes.FailedPrecondition, "Target does not exist"), true))

	// Failures of storage, the scheduler and the builder are not.
	require.Equal(t, 1, getQueryFailureExitCode(status.New(codes.Unavailable, "Storage is unavailable"), true))
	require.Equal(t, 1, getQueryFailureExitCode(status.New(codes.Internal, "Leaked metadata values"), true))

	// Neither are failures of the evaluation as a whole, whatever
	// their status code.
	require.Equal(t, 1, getQueryFailureExitCode(status.New(codes.FailedPrecondition, "Storage did not report which value it kept for a cached evaluation result"), false))
}
