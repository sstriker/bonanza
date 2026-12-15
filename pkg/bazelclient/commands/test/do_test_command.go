package test

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/bazelclient/commands"
	"bonanza.build/pkg/bazelclient/commands/build"
	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/bazelclient/logging"
	"bonanza.build/pkg/label"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

const (
	// Exit codes used by Bazel.
	exitCodeTestsFailed  = 3
	exitCodeNoTestsFound = 4
)

// Indices of the keys that are requested by "bazel test".
const (
	buildResultKeyIndex = iota
	testSummaryKeyIndex
)

// DoTest implements the "bazel test" command, which builds the targets
// matching the provided target patterns, and executes the tests among
// them remotely.
func DoTest(args *arguments.TestCommand, workspacePath path.Parser) {
	logger := logging.NewLoggerFromFlags(&args.CommonFlags)
	commands.ValidateInsideWorkspace(logger, "test", workspacePath)

	// Request both the BuildResult for building the targets and
	// the TestSummary for executing the tests among them as part of
	// the same evaluation, using the same query and configurations.
	evaluation := build.Evaluate(logger, &args.CommonFlags, args.TestFlags.CacheTestResults == arguments.CacheTestResults_Yes, workspacePath, "test", func(currentPackage label.CanonicalPackage) []model_core_pb.TopLevelAnyView {
		keys := make([]model_core_pb.TopLevelAnyView, 2)
		keys[buildResultKeyIndex] = model_core.PackAny(
			(model_analysis_pb.BuildResult_KeyView{}).Type(),
			build.NewBuildResultKey(logger, currentPackage, &args.BuildFlags, args.Arguments, args.BuildSettingOverrides),
		)
		keys[testSummaryKeyIndex] = model_core.PackAny(
			(model_analysis_pb.TestSummary_KeyView{}).Type(),
			(&model_analysis_pb.TestSummary_KeyBuilder{}).
				SetQuery(build.NewBuildResultQuery(logger, currentPackage, &args.BuildFlags, args.Arguments)).
				SetConfigurations(build.NewBuildResultConfigurations(currentPackage, &args.BuildFlags, args.BuildSettingOverrides)),
		)
		return keys
	})
	if outcomesLink, ok := evaluation.GetOutcomesLink(buildResultKeyIndex); ok {
		logger.Info(formatted.Join(formatted.Text("Got build results "), outcomesLink))
	}
	if outcomesLink, ok := evaluation.GetOutcomesLink(testSummaryKeyIndex); ok {
		logger.Info(formatted.Join(formatted.Text("Got test results "), outcomesLink))
	}

	ctx := context.Background()
	opaqueValue, err := evaluation.GetRequestedValue(ctx, testSummaryKeyIndex)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to obtain test results: %s", err))
	}
	testSummary, err := model_core.UnmarshalOpaque(opaqueValue, model_core.NewViewUnmarshaler[model_analysis_pb.TestSummary_ValueView]())
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to unmarshal test results: %s", err))
	}

	// Objects containing parents of the B-tree of test results are
	// created by the analysis functions, using the encoder that was
	// provided in the BuildSpecification.
	parsedObjectPoolIngester := evaluation.GetParsedObjectPoolIngester()
	testReader := model_parser.LookupParsedObjectReader(
		parsedObjectPoolIngester,
		model_parser.NewChainedObjectParser(
			model_parser.NewEncodedObjectParser[object.LocalReference](evaluation.GetAnalysisEncoder()),
			model_parser.NewProtoObjectParser[object.LocalReference, list_pb.ListView[model_analysis_pb.TestSummary_Value_TestNodeView]](),
		),
	)
	commandResults := &commandResultReader{
		results: model_parser.LookupParsedObjectReader(
			parsedObjectPoolIngester,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](evaluation.GetActionEncoder()),
				model_parser.NewProtoObjectParser[object.LocalReference, model_command_pb.ResultView](),
			),
		),
		outputs: model_parser.LookupParsedObjectReader(
			parsedObjectPoolIngester,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](evaluation.GetDirectoryEncoder()),
				model_parser.NewProtoObjectParser[object.LocalReference, model_command_pb.OutputsView](),
			),
		),
		fileReader: evaluation.GetFileReader(),
	}

	var tests []testOutcome
	var errIter error
	for test := range btree.AllLeaves(ctx, testReader, model_core.Nested(testSummary.Decay(), testSummary.Message.GetTests()), &errIter) {
		result := test.Message.GetResult()
		resultReference := model_core.Nested(test, result.GetResultReference())
		tests = append(tests, testOutcome{
			label:  test.Message.GetLabel(),
			status: result.GetStatus(),
			getExitCode: func() (int64, error) {
				return commandResults.getExitCode(ctx, resultReference)
			},
			writeLogs: func(w io.Writer) error {
				return commandResults.writeLogs(ctx, w, resultReference)
			},
		})
	}
	if errIter != nil {
		logger.Fatal(formatted.Textf("Failed to obtain test results: %s", errIter))
	}

	exitCode, err := writeTestSummary(os.Stdout, tests, args.TestFlags.TestOutput)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to write test results: %s", err))
	}
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

// commandResultReader reads the results of the commands that executed
// tests, which TestResult references.
type commandResultReader struct {
	results    model_parser.MessageObjectReader[object.LocalReference, model_command_pb.ResultView]
	outputs    model_parser.MessageObjectReader[object.LocalReference, model_command_pb.OutputsView]
	fileReader *model_filesystem.FileReader[object.LocalReference]
}

func (r *commandResultReader) getExitCode(ctx context.Context, resultReference model_core.Message[model_core_pb.DecodableReferenceView, object.LocalReference]) (int64, error) {
	result, err := model_parser.Dereference(ctx, r.results, resultReference)
	if err != nil {
		return 0, fmt.Errorf("failed to read command result: %w", err)
	}
	return result.Message.GetExitCode(), nil
}

// writeLogs writes the full standard output and standard error of a
// command to a writer.
func (r *commandResultReader) writeLogs(ctx context.Context, w io.Writer, resultReference model_core.Message[model_core_pb.DecodableReferenceView, object.LocalReference]) error {
	result, err := model_parser.Dereference(ctx, r.results, resultReference)
	if err != nil {
		return fmt.Errorf("failed to read command result: %w", err)
	}
	outputs, err := model_parser.MaybeDereference(ctx, r.outputs, model_core.Nested(result, result.Message.GetOutputsReference()))
	if err != nil {
		return fmt.Errorf("failed to read command outputs: %w", err)
	}
	for _, name := range []string{model_command.StdoutLogName, model_command.StderrLogName} {
		log := model_command.GetLog(outputs, name)
		if !log.IsSet() {
			continue
		}
		contents, err := model_filesystem.NewFileContentsEntry(model_core.Nested(log, log.Message.GetContents()))
		if err != nil {
			return fmt.Errorf("invalid contents of log %#v: %w", name, err)
		}
		lw := lineTerminatingWriter{w: w}
		if _, err := io.Copy(&lw, r.fileReader.FileOpenRead(ctx, contents, 0)); err != nil {
			return fmt.Errorf("failed to read log %#v: %w", name, err)
		}
		if err := lw.terminateLine(); err != nil {
			return err
		}
	}
	return nil
}

// lineTerminatingWriter keeps track of whether the data written to a
// writer ends with a newline character, so that one can be added if
// needed.
type lineTerminatingWriter struct {
	w                 io.Writer
	needsLineTerminal bool
}

func (w *lineTerminatingWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		w.needsLineTerminal = p[len(p)-1] != '\n'
	}
	return w.w.Write(p)
}

func (w *lineTerminatingWriter) terminateLine() error {
	if w.needsLineTerminal {
		w.needsLineTerminal = false
		_, err := io.WriteString(w.w, "\n")
		return err
	}
	return nil
}

// testOutcome contains the outcome of executing a single test. The
// exit code and logs of the test are only obtained when needed.
type testOutcome struct {
	label       string
	status      model_analysis_pb.TestResult_Value_Status
	getExitCode func() (int64, error)
	writeLogs   func(w io.Writer) error
}

// writeTestSummary writes the results of the tests that were executed
// in a format similar to Bazel's, and returns the exit code with which
// the command should terminate.
func writeTestSummary(w io.Writer, tests []testOutcome, testOutput arguments.TestOutput) (int, error) {
	if len(tests) == 0 {
		fmt.Fprintln(w, "ERROR: No test targets were found, yet testing was requested")
		return exitCodeNoTestsFound, nil
	}

	// Print logs of tests, depending on --test_output.
	passed := 0
	for _, test := range tests {
		if test.status == model_analysis_pb.TestResult_Value_PASSED {
			passed++
		}
		if testOutput == arguments.TestOutput_All ||
			testOutput == arguments.TestOutput_Streamed ||
			(testOutput == arguments.TestOutput_Errors && test.status != model_analysis_pb.TestResult_Value_PASSED) {
			fmt.Fprintf(w, "==================== Test output for %s:\n", test.label)
			if err := test.writeLogs(w); err != nil {
				return 0, fmt.Errorf("failed to write logs of test %#v: %w", test.label, err)
			}
			fmt.Fprintln(w, strings.Repeat("=", 80))
		}
	}

	// Print the status of each test.
	for _, test := range tests {
		var status string
		switch test.status {
		case model_analysis_pb.TestResult_Value_PASSED:
			status = "PASSED"
		case model_analysis_pb.TestResult_Value_FAILED:
			exitCode, err := test.getExitCode()
			if err != nil {
				return 0, fmt.Errorf("failed to obtain exit code of test %#v: %w", test.label, err)
			}
			status = fmt.Sprintf("FAILED (exit code %d)", exitCode)
		case model_analysis_pb.TestResult_Value_TIMEOUT:
			status = "TIMEOUT"
		default:
			status = "NO STATUS"
		}
		fmt.Fprintf(w, "%-70s %s\n", test.label, status)
	}

	testsCount := len(tests)
	failed := testsCount - passed
	fmt.Fprintln(w)
	summary := fmt.Sprintf("Executed %d out of %d %s: %d %s", testsCount, testsCount, pluralize(testsCount, "test", "tests"), passed, pluralize(passed, "test passes", "tests pass"))
	if failed > 0 {
		summary += fmt.Sprintf(" and %d %s", failed, pluralize(failed, "fails", "fail"))
	}
	fmt.Fprintln(w, summary+".")
	if failed > 0 {
		return exitCodeTestsFailed, nil
	}
	return 0, nil
}

func pluralize(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}
