package analysis

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (c *baseComputer[TReference, TMetadata]) ComputeTestSummaryValue(ctx context.Context, key model_analysis_pb.TestSummary_KeyView, e TestSummaryEnvironment[TReference, TMetadata]) (PatchedTestSummaryValue[TMetadata], error) {
	analysisEncoders, gotAnalysisEncoders := getAnalysisEncoders(e)
	starlarkValueEncoders, gotStarlarkValueEncoders := getStarlarkValueEncoders(e)

	rootModuleValue := e.GetRootModuleValue(&model_analysis_pb.RootModule_KeyBuilder{})
	allBuiltinsModulesNames := e.GetBuiltinsModuleNamesValue(&model_analysis_pb.BuiltinsModuleNames_KeyBuilder{})
	if !rootModuleValue.IsSet() || !allBuiltinsModulesNames.IsSet() || !gotAnalysisEncoders || !gotStarlarkValueEncoders {
		return PatchedTestSummaryValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	analysisReaders := &analysisEncoders.Readers

	rootModuleName := rootModuleValue.Message.GetRootModuleName()
	rootModule, err := label.NewModule(rootModuleName)
	if err != nil {
		return PatchedTestSummaryValue[TMetadata]{}, fmt.Errorf("invalid root module name %#v: %w", rootModuleName, err)
	}
	rootPackage := rootModule.ToModuleInstance(nil).GetBareCanonicalRepo().GetRootPackage()

	thread, err := c.newStarlarkThread(ctx, e, starlarkValueEncoders, allBuiltinsModulesNames.Message.GetBuiltinsModuleNames().ToSlice())
	if err != nil {
		return PatchedTestSummaryValue[TMetadata]{}, err
	}
	missingDependencies := false

	// Determine which tests to execute. Wrap the query in tests(),
	// so that test suites are expanded and targets that are not
	// tests are ignored. The query is only expanded after creating
	// the configurations, so that the dependencies of both are
	// requested together.
	var canonicalTestQuery label.Query[label.CanonicalTargetPattern]
	canonicalQuery, err := parseRootModuleQuery(e, key.GetQuery())
	gotCanonicalQuery := err == nil
	if gotCanonicalQuery {
		canonicalTestQuery = label.NewTestsQuery(canonicalQuery)
	} else {
		if !errors.Is(err, evaluation.ErrMissingDependency) {
			return PatchedTestSummaryValue[TMetadata]{}, err
		}
		missingDependencies = true
	}

	// Request the result of every test in every configuration.
	// Each test is executed by its own TestResult, meaning that
	// this function only aggregates their results.
	type testResult struct {
		label  label.CanonicalLabel
		result model_core.Message[model_analysis_pb.TestResult_ValueView, TReference]
	}
	var tests []testResult
	for i, configuration := range key.GetConfigurations().All() {
		targetPlatformConfigurationReference, err := c.createInitialConfiguration(ctx, e, analysisEncoders, starlarkValueEncoders, thread, rootPackage, configuration)
		if err != nil {
			if !errors.Is(err, evaluation.ErrMissingDependency) {
				return PatchedTestSummaryValue[TMetadata]{}, fmt.Errorf("failed to create initial configuration for configuration at index %d: %w", i, err)
			}
			missingDependencies = true
			continue
		}
		configurationReference := model_core.Unpatch(
			e,
			model_core.BuildPatched(targetPlatformConfigurationReference),
		).Decay()

		if !gotCanonicalQuery {
			continue
		}
		var iterErr error
		for canonicalTestLabel := range c.allQueryLabels(
			ctx,
			e,
			analysisReaders,
			canonicalTestQuery,
			&iterErr,
		) {
			testResultValue := e.GetTestResultValue(
				model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_analysis_pb.TestResult_KeyBuilder {
					return (&model_analysis_pb.TestResult_KeyBuilder{}).
						SetLabel(canonicalTestLabel.String()).
						SetConfigurationReference(model_core.Patch(e, configurationReference).Merge(patcher))
				}),
			)
			if !testResultValue.IsSet() {
				missingDependencies = true
				continue
			}
			tests = append(tests, testResult{
				label:  canonicalTestLabel,
				result: testResultValue,
			})
		}
		if iterErr != nil {
			if !errors.Is(iterErr, evaluation.ErrMissingDependency) {
				return PatchedTestSummaryValue[TMetadata]{}, fmt.Errorf("failed to expand query: %w", iterErr)
			}
			missingDependencies = true
		}
	}
	if missingDependencies {
		return PatchedTestSummaryValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// Store the results of the tests in a B-tree, as the number of
	// tests may be large.
	slices.SortStableFunc(tests, func(a, b testResult) int {
		return a.label.Compare(b.label)
	})
	treeBuilder := btree.NewBuilder(
		ctx,
		c.btreeOptions(e, analysisEncoders),
		btree.Summarizer[model_analysis_pb.TestSummary_Value_TestView, wellknown.EmptyView, struct{}](btree.NoSummarizer[model_analysis_pb.TestSummary_Value_TestView]{}),
	)
	defer treeBuilder.Discard()
	for _, test := range tests {
		result := model_core.Patch(e, test.result)
		if err := treeBuilder.PushChild(model_core.NewPatchedMessage(
			btree.NewLeaf[model_analysis_pb.TestSummary_Value_TestView, wellknown.EmptyView](
				(&model_analysis_pb.TestSummary_Value_TestBuilder{}).
					SetLabel(test.label.String()).
					SetResult(result.Message).
					Build(),
				struct{}{},
			),
			result.Patcher,
		)); err != nil {
			return PatchedTestSummaryValue[TMetadata]{}, err
		}
	}
	testsList, err := treeBuilder.FinalizeList()
	if err != nil {
		return PatchedTestSummaryValue[TMetadata]{}, err
	}
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.TestSummary_ValueBuilder{}).
			SetTests(btree.BuildAll(testsList.Message)),
		testsList.Patcher,
	), nil
}
