package query

import (
	"bufio"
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
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_parser "bonanza.build/pkg/model/parser"
	"bonanza.build/pkg/model/render"
	model_starlark "bonanza.build/pkg/model/starlark"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/storage/object"

	build_pb "github.com/bazelbuild/buildtools/build_proto"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"

	"golang.org/x/term"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protodelim"
	"google.golang.org/protobuf/proto"
)

// DoQuery implements the "bazel query" command, which evaluates a query
// expression against the targets in the current workspace, and prints
// the targets yielded by it.
func DoQuery(args *arguments.QueryCommand, workspacePath path.Parser) {
	logger := logging.NewLoggerFromFlags(&args.CommonFlags)
	commands.ValidateInsideWorkspace(logger, "query", workspacePath)

	// Like Bazel, accept query expressions that are spread across
	// multiple arguments.
	queryString := strings.Join(args.Arguments, " ")
	if queryString == "" {
		logger.Fatal(formatted.Text("Missing query expression"))
	}

	// Only request as much of the definitions of targets as needed
	// to print the results. When only printing packages, let the
	// query yield packages instead of targets, so that this does
	// not require traversing all targets.
	output := args.QueryFlags.Output
	var definitionDetail model_analysis_pb.QueryTarget_DefinitionDetail
	switch output {
	case arguments.QueryOutput_Label, arguments.QueryOutput_Package:
		definitionDetail = model_analysis_pb.QueryTarget_NONE
	case arguments.QueryOutput_LabelKind:
		definitionDetail = model_analysis_pb.QueryTarget_KIND
	case arguments.QueryOutput_Build, arguments.QueryOutput_Proto, arguments.QueryOutput_StreamedProto:
		definitionDetail = model_analysis_pb.QueryTarget_FULL
	default:
		panic("unknown query output format")
	}

	keepGoing := args.CommonFlags.KeepGoing
	evaluation := build.Evaluate(logger, &args.CommonFlags, workspacePath, "query", build.EvaluateOptions{
		KeepGoing: keepGoing,
		OnFailure: func(failure *status.Status, isKeyFailure bool) {
			exitCode := getQueryFailureExitCode(failure, isKeyFailure)
			if exitCode == exitCodeQueryFailed {
				logger.Error(formatted.Textf("Evaluation of query \"%s\" failed", queryString))
			}
			os.Exit(exitCode)
		},
	}, func(currentPackage label.CanonicalPackage) []model_core_pb.TopLevelAnyView {
		// Resolve target patterns relative to the current
		// package.
		query, err := label.NewQuery(queryString, currentPackage.AppendTargetPattern)
		if err != nil {
			logger.Fatal(formatted.Textf("Invalid query expression: %s", err))
		}
		if output == arguments.QueryOutput_Package {
			query, err = label.NewQuery("packages("+label.QueryToString(query)+")", label.NewApparentTargetPattern)
			if err != nil {
				logger.Fatal(formatted.Textf("Failed to construct query expression for printing packages: %s", err))
			}
		}
		return []model_core_pb.TopLevelAnyView{
			model_core.PackAny(
				(model_analysis_pb.QueryResult_KeyView{}).Type(),
				(&model_analysis_pb.QueryResult_KeyBuilder{}).
					SetQuery(label.QueryToString(query)).
					SetIncludeImplicitDeps(args.QueryFlags.ImplicitDeps).
					SetDefinitionDetail(definitionDetail).
					SetOrder(getQueryResultOrder(args.QueryFlags.OrderOutput, query)),
			),
		}
	})

	// Apply syntax highlighting to targets printed using
	// --output=build, using the same rules as for log messages.
	writeFormatted := formatted.WritePlainText
	switch args.CommonFlags.Color {
	case arguments.Color_Yes:
		writeFormatted = formatted.WriteVT100
	case arguments.Color_Auto:
		if term.IsTerminal(int(os.Stdout.Fd())) {
			writeFormatted = formatted.WriteVT100
		}
	}

	// Wrap targets printed using --output=build to the width of
	// the terminal. If output is not written to a terminal, use a
	// fixed width, so that the output does not depend on the
	// environment.
	width := defaultBuildOutputWidth
	if terminalWidth, _, err := term.GetSize(int(os.Stdout.Fd())); err == nil && terminalWidth > 0 {
		width = terminalWidth
	}

	w := bufio.NewWriter(os.Stdout)
	count, queryErrors, err := printQueryResult(context.Background(), evaluation, output, keepGoing, w, writeFormatted, width)
	if err != nil {
		logger.Fatal(formatted.Textf("Failed to print query result: %s", err))
	}
	if err := w.Flush(); err != nil {
		logger.Fatal(formatted.Textf("Failed to write query result: %s", err))
	}
	if exitCode := reportQueryErrors(logger, queryString, queryErrors, keepGoing); exitCode != 0 {
		os.Exit(exitCode)
	}
	if count == 0 {
		logger.Info(formatted.Text("Empty results"))
	}
}

// getQueryResultOrder returns the order in which the targets yielded by
// a query expression should be returned, based on the value of
// --order_output.
//
// Like Bazel, the default order is lexicographical, except for
// somepath(), whose results are returned in dependency order, so that
// the path is printed from start to end. Unlike Bazel, the targets are
// also printed in lexicographical order with --order_output=no, and
// --order_output=deps yields the same order as --order_output=full.
func getQueryResultOrder(orderOutput arguments.OrderOutput, query label.Query[label.ApparentTargetPattern]) model_analysis_pb.QueryResult_Order {
	switch orderOutput {
	case arguments.OrderOutput_Auto:
		if expressions := query.GetExpressions(); len(expressions) > 0 {
			if _, ok := expressions[len(expressions)-1].(*label.QuerySomePath[label.ApparentTargetPattern]); ok {
				return model_analysis_pb.QueryResult_DEPENDENCIES
			}
		}
		return model_analysis_pb.QueryResult_LABEL
	case arguments.OrderOutput_No:
		return model_analysis_pb.QueryResult_LABEL
	case arguments.OrderOutput_Deps, arguments.OrderOutput_Full:
		return model_analysis_pb.QueryResult_DEPENDENCIES
	default:
		panic("unknown query output order")
	}
}

const (
	// exitCodePartialSuccess is the exit code of "bazel query" if
	// --keep_going is set and errors were encountered, meaning that
	// the results may be incomplete.
	exitCodePartialSuccess = 3
	// exitCodeQueryFailed is the exit code of "bazel query" if
	// evaluation of the query failed.
	exitCodeQueryFailed = 7

	// maximumReportedQueryErrors is the maximum number of errors
	// that are printed if a query yields errors.
	maximumReportedQueryErrors = 100
)

// getQueryFailureExitCode returns the exit code of "bazel query" if
// evaluation failed. Failures of keys are failures of the query, unless
// they have a status code that indicates a failure of storage, the
// scheduler or the builder. Failures that are not of a key (e.g.,
// because evaluation was aborted after storage misbehaved) are never
// caused by the query, whatever their status code.
func getQueryFailureExitCode(failure *status.Status, isKeyFailure bool) int {
	if !isKeyFailure || !model_evaluation.IsToleratedCode(failure.Code()) {
		return 1
	}
	return exitCodeQueryFailed
}

// queryError is an error that was tolerated while evaluating a query,
// as stored in the value of QueryResult.
type queryError struct {
	subject string
	message string
}

// reportQueryErrors prints the errors that were tolerated while
// evaluating a query, and returns the exit code with which the command
// should terminate. Zero is returned if no errors were encountered.
//
// Errors can only be returned if --keep_going is set, or if results of
// a previous invocation with --keep_going were reused. In the latter
// case, the query is reported to have failed, like Bazel does without
// --keep_going.
func reportQueryErrors(logger logging.Logger, queryString string, queryErrors []queryError, keepGoing bool) int {
	if len(queryErrors) == 0 {
		return 0
	}
	for _, queryError := range queryErrors[:min(len(queryErrors), maximumReportedQueryErrors)] {
		logger.Error(formatted.Textf("%s: %s", queryError.subject, queryError.message))
	}
	if len(queryErrors) > maximumReportedQueryErrors {
		logger.Error(formatted.Textf("%d errors in total, of which the first %d are shown", len(queryErrors), maximumReportedQueryErrors))
	}
	if !keepGoing {
		logger.Error(formatted.Textf("Evaluation of query \"%s\" failed", queryString))
		return exitCodeQueryFailed
	}
	logger.Warning(formatted.Text("--keep_going specified, ignoring errors. Results may be inaccurate"))
	return exitCodePartialSuccess
}

// defaultBuildOutputWidth is the maximum width of lines written when
// displaying targets using --output=build, if output is not written to
// a terminal. Values of attributes that don't fit are spread across
// multiple lines.
const defaultBuildOutputWidth = 80

// printQueryResult writes the targets contained in the value of a
// QueryResult to a writer, using the requested output format. Targets
// are written in the order in which they are stored, which is the
// order that was requested in the key. It returns the number of
// targets written, and the errors that were tolerated while
// evaluating the query. If errors were encountered and keepGoing is not
// set, no targets are written, as the results are incomplete.
func printQueryResult(ctx context.Context, evaluation *build.Evaluation, output arguments.QueryOutput, keepGoing bool, w *bufio.Writer, writeFormatted func(formatted.Node, io.StringWriter) (int, error), width int) (int, []queryError, error) {
	opaqueValue, err := evaluation.GetRequestedValue(ctx, 0)
	if err != nil {
		return 0, nil, err
	}
	queryResult, err := model_core.UnmarshalOpaque(opaqueValue, model_core.NewViewUnmarshaler[model_analysis_pb.QueryResult_ValueView]())
	if err != nil {
		return 0, nil, fmt.Errorf("failed to unmarshal value: %w", err)
	}
	var queryErrors []queryError
	for err := range queryResult.Message.GetErrors().Values() {
		queryErrors = append(queryErrors, queryError{
			subject: err.GetSubject(),
			message: err.GetMessage(),
		})
	}
	if len(queryErrors) > 0 && !keepGoing {
		return 0, queryErrors, nil
	}
	count, err := printQueryTargets(ctx, evaluation, queryResult, output, w, writeFormatted, width)
	return count, queryErrors, err
}

// printQueryTargets writes the targets contained in the value of a
// QueryResult to a writer, using the requested output format.
func printQueryTargets(ctx context.Context, evaluation *build.Evaluation, queryResult model_core.TopLevelMessage[model_analysis_pb.QueryResult_ValueView, object.LocalReference], output arguments.QueryOutput, w *bufio.Writer, writeFormatted func(formatted.Node, io.StringWriter) (int, error), width int) (int, error) {
	// Objects containing parents of the B-tree of targets and
	// Starlark values are created by the analysis functions, using
	// the encoders that were provided in the BuildSpecification.
	parsedObjectPoolIngester := evaluation.GetParsedObjectPoolIngester()
	analysisEncoder := evaluation.GetAnalysisEncoder()
	starlarkValueEncoder := evaluation.GetStarlarkValueEncoder()
	targetReader := model_parser.LookupParsedObjectReader(
		parsedObjectPoolIngester,
		model_parser.NewChainedObjectParser(
			model_parser.NewEncodedObjectParser[object.LocalReference](analysisEncoder),
			model_parser.NewProtoObjectParser[object.LocalReference, list_pb.ListView[model_analysis_pb.QueryTargetListView]](),
		),
	)
	starlarkRenderer := render.StarlarkRenderer{
		Context: ctx,
		DictReader: model_parser.LookupParsedObjectReader(
			parsedObjectPoolIngester,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](starlarkValueEncoder),
				model_parser.NewProtoObjectParser[object.LocalReference, list_pb.ListView[model_starlark_pb.Dict_EntryNodeView]](),
			),
		),
		ListReader: model_parser.LookupParsedObjectReader(
			parsedObjectPoolIngester,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](starlarkValueEncoder),
				model_parser.NewProtoObjectParser[object.LocalReference, list_pb.ListView[model_starlark_pb.ValueListView]](),
			),
		),
		TestSuiteTestReader: model_parser.LookupParsedObjectReader(
			parsedObjectPoolIngester,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](analysisEncoder),
				model_parser.NewProtoObjectParser[object.LocalReference, list_pb.ListView[model_starlark_pb.TestSuite_TestNodeView]](),
			),
		),
		PackageGroupPackageReader: model_parser.LookupParsedObjectReader(
			parsedObjectPoolIngester,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](starlarkValueEncoder),
				model_parser.NewProtoObjectParser[object.LocalReference, list_pb.ListView[model_starlark_pb.PackageGroup_PackageNodeView]](),
			),
		),
		PackageGroupSubpackagesReader: model_parser.LookupParsedObjectReader(
			parsedObjectPoolIngester,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](starlarkValueEncoder),
				model_parser.NewProtoObjectParser[object.LocalReference, model_starlark_pb.PackageGroup_SubpackagesView](),
			),
		),
	}

	protoConverter := protoTargetConverter{
		context:    ctx,
		listReader: starlarkRenderer.ListReader,
		dictReader: starlarkRenderer.DictReader,
	}
	var protoQueryResult build_pb.QueryResult

	count := 0
	var errIter error
	for entry := range btree.AllLeaves(ctx, targetReader, model_core.Nested(queryResult.Decay(), queryResult.Message.GetTargets()), &errIter) {
		labelString := entry.Message.GetLabel()
		targetLabel, err := label.NewCanonicalLabel(labelString)
		if err != nil {
			return count, fmt.Errorf("invalid label %#v: %w", labelString, err)
		}
		switch output {
		case arguments.QueryOutput_Label:
			_, err = fmt.Fprintln(w, targetLabel.String())
		case arguments.QueryOutput_LabelKind:
			kind, errKind := model_starlark.GetTargetKind(entry.Message.GetDefinition())
			if errKind != nil {
				return count, fmt.Errorf("failed to obtain kind of target %#v: %w", labelString, errKind)
			}
			_, err = fmt.Fprintln(w, kind, targetLabel.String())
		case arguments.QueryOutput_Build:
			// Separate targets by an empty line, as is
			// done in BUILD files.
			doc := starlarkRenderer.TargetView(
				targetLabel,
				model_core.Nested(entry, entry.Message.GetDefinition()),
				entry.Message.GetPublicAttrNames().ToSlice(),
			)
			if _, err = writeFormatted(build.FormatDoc(doc, width, "    "), w); err == nil {
				_, err = w.WriteString("\n")
			}
		case arguments.QueryOutput_Package:
			// The query was wrapped in packages(), meaning
			// that each label corresponds to a package.
			_, err = fmt.Fprintln(w, targetLabel.GetCanonicalPackage().String())
		case arguments.QueryOutput_Proto, arguments.QueryOutput_StreamedProto:
			target, errConvert := protoConverter.convertTarget(
				targetLabel,
				model_core.Nested(entry, entry.Message.GetDefinition()),
				entry.Message.GetPublicAttrNames().ToSlice(),
			)
			if errConvert != nil {
				return count, fmt.Errorf("failed to convert target %#v to a protobuf message: %w", labelString, errConvert)
			}
			if output == arguments.QueryOutput_StreamedProto {
				// Like Bazel, write each target as a
				// length-delimited message.
				_, err = protodelim.MarshalTo(w, target)
			} else {
				protoQueryResult.Target = append(protoQueryResult.Target, target)
			}
		default:
			panic("unknown query output format")
		}
		if err != nil {
			return count, err
		}
		count++
	}
	if errIter != nil {
		return count, errIter
	}
	if output == arguments.QueryOutput_Proto {
		data, err := proto.Marshal(&protoQueryResult)
		if err != nil {
			return count, err
		}
		if _, err := w.Write(data); err != nil {
			return count, err
		}
	}
	return count, nil
}
