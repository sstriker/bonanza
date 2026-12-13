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
	// the same evaluation, using the same configurations.
	workspaceStatus := build.NewWorkspaceStatus(logger, workspacePath, &args.BuildFlags)
	evaluation := build.Evaluate(logger, &args.CommonFlags, workspacePath, "test", workspaceStatus, func(currentPackage label.CanonicalPackage) []model_core_pb.TopLevelAnyView {
		buildQuery, testQuery, err := newQueries(currentPackage, args)
		if err != nil {
			logger.Fatal(formatted.Textf("Invalid target patterns: %s", err))
		}
		keys := make([]model_core_pb.TopLevelAnyView, 2)
		keys[buildResultKeyIndex] = model_core.PackAny(
			(model_analysis_pb.BuildResult_KeyView{}).Type(),
			build.NewBuildResultKey(logger, currentPackage, &args.BuildFlags, buildQuery, args.BuildSettingOverrides),
		)
		keys[testSummaryKeyIndex] = model_core.PackAny(
			(model_analysis_pb.TestSummary_KeyView{}).Type(),
			(&model_analysis_pb.TestSummary_KeyBuilder{}).
				SetQuery(label.QueryToString(testQuery)).
				SetConfigurations(build.NewCommandLineConfigurations(currentPackage, &args.BuildFlags, args.BuildSettingOverrides)),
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
	logs := &testLogReader{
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
		outputsReference := model_core.Nested(test, result.GetOutputsReference())
		tests = append(tests, testOutcome{
			label:    test.Message.GetLabel(),
			exitCode: result.GetExitCode(),
			timedOut: result.GetTimedOut(),
			writeLogs: func(w io.Writer) error {
				return logs.writeLogs(ctx, w, outputsReference)
			},
		})
	}
	if errIter != nil {
		logger.Fatal(formatted.Textf("Failed to obtain test results: %s", errIter))
	}

	if len(tests) == 0 {
		// Like Bazel, report this as an error and terminate
		// with exit code 4.
		logger.Error(formatted.Text("No test targets were found, yet testing was requested"))
		os.Exit(exitCodeNoTestsFound)
	}
	exitCode, err := writeTestSummary(os.Stdout, tests, args.TestFlags.TestOutput)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to write test results: %s", err))
	}
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

// newQueries converts the target patterns provided to "bazel test" to
// a query yielding the targets to build, and a query yielding the tests
// to execute.
//
// Like Bazel, the tests to execute are obtained by applying
// --test_tag_filters to the results of tests(), so that they also apply
// to tests contained in test suites. Like Bazel, --build_tag_filters
// does not affect which tests are executed, and tests that are executed
// are built, even if --build_tag_filters excludes them. The query
// yielding the targets to build therefore also includes the tests that
// are executed.
func newQueries(currentPackage label.CanonicalPackage, args *arguments.TestCommand) (buildQuery, testQuery label.Query[label.ApparentTargetPattern], err error) {
	targetsQuery, err := label.NewQueryFromTargetPatternArguments(args.Arguments, nil, currentPackage.AppendTargetPattern)
	if err != nil {
		return label.Query[label.ApparentTargetPattern]{}, label.Query[label.ApparentTargetPattern]{}, err
	}
	buildQuery, err = label.NewQueryFromTargetPatternArguments(args.Arguments, build.SplitTagFilters(args.BuildFlags.BuildTagFilters), currentPackage.AppendTargetPattern)
	if err != nil {
		return label.Query[label.ApparentTargetPattern]{}, label.Query[label.ApparentTargetPattern]{}, err
	}
	testQuery = label.NewTagFilteredQuery(label.NewTestsQuery(targetsQuery), build.SplitTagFilters(args.TestFlags.TestTagFilters))
	return label.CombineQueries(label.QuerySetOperatorUnion, buildQuery, testQuery), testQuery, nil
}

// testLogReader reads the logs of tests from the outputs of the
// actions that executed them, which TestResult references.
type testLogReader struct {
	outputs    model_parser.MessageObjectReader[object.LocalReference, model_command_pb.OutputsView]
	fileReader *model_filesystem.FileReader[object.LocalReference]
}

// writeLogs writes the full standard output and standard error of a
// test to a writer. Unlike Bazel, which writes both to the same log
// file, standard output and standard error are captured separately.
// Standard output is therefore written first, followed by standard
// error.
func (r *testLogReader) writeLogs(ctx context.Context, w io.Writer, outputsReference model_core.Message[model_core_pb.DecodableReferenceView, object.LocalReference]) error {
	outputs, err := model_parser.MaybeDereference(ctx, r.outputs, outputsReference)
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
// logs of the test are only obtained when needed.
type testOutcome struct {
	label     string
	exitCode  int64
	timedOut  bool
	writeLogs func(w io.Writer) error
}

func (o *testOutcome) passed() bool {
	return o.exitCode == 0 && !o.timedOut
}

// writeTestSummary writes the results of one or more tests that were
// executed in a format similar to Bazel's, and returns the exit code
// with which the command should terminate.
//
// Unlike Bazel, tests are identified by their canonical labels, as is
// done by "bazel query". Tests that are executed in multiple
// configurations are listed once for each configuration, as Bazel only
// supports building for a single target platform.
//
// TODO: Lines of a test that is executed in multiple configurations
// are indistinguishable. Identify the configuration in each line and
// in the header preceding its logs. TestSummary only reports the
// configuration yielded by the test's incoming edge transition, which
// may be the same for multiple configurations provided on the command
// line, so this requires a way to name such configurations.
func writeTestSummary(w io.Writer, tests []testOutcome, testOutput arguments.TestOutput) (int, error) {
	// Print logs of tests, depending on --test_output. Unlike
	// Bazel, --test_output=streamed prints the logs once all tests
	// have completed, like --test_output=all.
	passed := 0
	for _, test := range tests {
		if test.passed() {
			passed++
		}
		if testOutput == arguments.TestOutput_All ||
			testOutput == arguments.TestOutput_Streamed ||
			(testOutput == arguments.TestOutput_Errors && !test.passed()) {
			fmt.Fprintf(w, "==================== Test output for %s:\n", test.label)
			if err := test.writeLogs(w); err != nil {
				return 0, fmt.Errorf("failed to write logs of test %#v: %w", test.label, err)
			}
			fmt.Fprintln(w, strings.Repeat("=", 80))
		}
	}

	// Print the status of each test.
	for _, test := range tests {
		status := "PASSED"
		if test.timedOut {
			status = "TIMEOUT"
		} else if test.exitCode != 0 {
			status = "FAILED"
		}
		fmt.Fprintf(w, "%-70s %s\n", test.label, status)
	}

	// Unlike Bazel, which only counts tests that were executed as
	// part of the current build, all tests are counted as
	// executed, as it is not known which results were obtained
	// from the cache.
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
