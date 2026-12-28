package analysis

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/storage/object"
)

func (c *baseComputer[TReference, TMetadata]) ComputeTestSummaryValue(ctx context.Context, key model_core.Message[model_analysis_pb.TestSummary_KeyView, TReference], e TestSummaryEnvironment[TReference, TMetadata]) (PatchedTestSummaryValue[TMetadata], error) {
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

	// Determine which tests to execute. The query does not depend
	// on the configuration, so it is expanded once.
	var testLabels []label.CanonicalLabel
	if canonicalQuery, err := parseRootModuleQuery(e, key.Message.GetQuery()); err == nil {
		var iterErr error
		testLabels = slices.Collect(c.allQueryLabels(
			ctx,
			e,
			analysisReaders,
			canonicalQuery,
			&iterErr,
		))
		if iterErr != nil {
			if !errors.Is(iterErr, evaluation.ErrMissingDependency) {
				return PatchedTestSummaryValue[TMetadata]{}, fmt.Errorf("failed to expand query: %w", iterErr)
			}
			missingDependencies = true
		}
	} else {
		if !errors.Is(err, evaluation.ErrMissingDependency) {
			return PatchedTestSummaryValue[TMetadata]{}, err
		}
		missingDependencies = true
	}

	// Request the result of every test in every configuration.
	// Each test is executed by its own TestResult, meaning that
	// this function only aggregates their results.
	//
	// TODO: Failures to build or execute a single test cause
	// TestSummary to fail as a whole. Like Bazel, report these
	// for each test (e.g., as "FAILED TO BUILD" or "NO STATUS"),
	// so that the results of the other tests can be reported.
	tests := testResultsGatherer[TReference, TMetadata]{
		environment: e,
	}
	for i, configuration := range key.Message.GetConfigurations().All() {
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
		for _, testLabel := range testLabels {
			tests.addTest(testLabel, configurationReference)
		}
	}
	if missingDependencies || tests.missingDependencies {
		return PatchedTestSummaryValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// Store the results of the tests in a B-tree, as the number of
	// tests may be large.
	slices.SortStableFunc(tests.results, func(a, b testResult[TReference]) int {
		return a.label.Compare(b.label)
	})
	treeBuilder := btree.NewBuilder(
		ctx,
		c.btreeOptions(e),
		analysisEncoders.Creators.TestSummaryValueTest,
		btree.Summarizer[model_analysis_pb.TestSummary_Value_TestView, wellknown.EmptyView, struct{}](btree.NoSummarizer[model_analysis_pb.TestSummary_Value_TestView]{}),
	)
	defer treeBuilder.Discard()
	for _, test := range tests.results {
		if err := treeBuilder.PushLeaf(
			model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) protorecord.Built[model_analysis_pb.TestSummary_Value_TestView] {
				return (&model_analysis_pb.TestSummary_Value_TestBuilder{}).
					SetLabel(test.label.String()).
					SetResult(model_core.Patch(e, test.result).Merge(patcher)).
					SetConfigurationReference(model_core.Patch(e, test.configurationReference).Merge(patcher)).
					Build()
			}),
			struct{}{},
		); err != nil {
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

// testResultsGathererEnvironment contains the functions that
// testResultsGatherer needs to request the results of tests.
type testResultsGathererEnvironment[TReference any, TMetadata model_core.ReferenceMetadata] interface {
	model_core.ObjectManager[TReference, TMetadata]

	GetTargetIncomingEdgeTransitionValue(key model_core.PatchedMessage[*model_analysis_pb.TargetIncomingEdgeTransition_KeyBuilder, TMetadata]) model_core.Message[model_analysis_pb.TargetIncomingEdgeTransition_ValueView, TReference]
	GetTestResultValue(key model_core.PatchedMessage[*model_analysis_pb.TestResult_KeyBuilder, TMetadata]) model_core.Message[model_analysis_pb.TestResult_ValueView, TReference]
}

// testResult is the result of a test executed in a given
// configuration.
type testResult[TReference any] struct {
	label                  label.CanonicalLabel
	configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference]
	result                 model_core.Message[model_analysis_pb.TestResult_ValueView, TReference]
}

// testResultsGatherer requests the results of the tests that
// TestSummary needs to report.
//
// Before requesting the result of a test, the test's incoming edge
// transition is applied. The key of TestResult thus contains the
// configuration in which the test is executed, meaning that a test
// that is reached through multiple configurations that transition to
// the same configuration is only executed and reported once.
type testResultsGatherer[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	environment         testResultsGathererEnvironment[TReference, TMetadata]
	results             []testResult[TReference]
	resultIndicesByTest map[label.CanonicalLabel][]int
	missingDependencies bool
}

func (g *testResultsGatherer[TReference, TMetadata]) addTest(testLabel label.CanonicalLabel, configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference]) {
	e := g.environment
	testLabelStr := testLabel.String()
	incomingEdgeTransition := e.GetTargetIncomingEdgeTransitionValue(
		model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_analysis_pb.TargetIncomingEdgeTransition_KeyBuilder {
			return (&model_analysis_pb.TargetIncomingEdgeTransition_KeyBuilder{}).
				SetLabel(testLabelStr).
				SetConfigurationReference(model_core.Patch(e, configurationReference).Merge(patcher))
		}),
	)
	if !incomingEdgeTransition.IsSet() {
		g.missingDependencies = true
		return
	}
	testConfigurationReference := model_core.Nested(incomingEdgeTransition, incomingEdgeTransition.Message.GetOutputConfigurationReference())
	// Unset references refer to the empty configuration.
	for _, i := range g.resultIndicesByTest[testLabel] {
		existing := g.results[i].configurationReference
		if existing.Message.IsSet() == testConfigurationReference.Message.IsSet() &&
			(!existing.Message.IsSet() || model_core.ViewsEqual(existing, testConfigurationReference)) {
			return
		}
	}

	result := e.GetTestResultValue(
		model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_analysis_pb.TestResult_KeyBuilder {
			return (&model_analysis_pb.TestResult_KeyBuilder{}).
				SetLabel(testLabelStr).
				SetConfigurationReference(model_core.Patch(e, testConfigurationReference).Merge(patcher))
		}),
	)
	if !result.IsSet() {
		g.missingDependencies = true
		return
	}
	if g.resultIndicesByTest == nil {
		g.resultIndicesByTest = map[label.CanonicalLabel][]int{}
	}
	g.resultIndicesByTest[testLabel] = append(g.resultIndicesByTest[testLabel], len(g.results))
	g.results = append(g.results, testResult[TReference]{
		label:                  testLabel,
		configurationReference: testConfigurationReference,
		result:                 result,
	})
}

// TestSummaryEnvironmentForTesting is used to generate mocks for
// testing ComputeTestSummaryValue().
type TestSummaryEnvironmentForTesting TestSummaryEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
