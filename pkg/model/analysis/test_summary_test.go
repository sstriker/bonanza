package analysis_test

import (
	"context"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestComputeTestSummaryValue(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)
	bct := newBaseComputerTester(ctrl)

	e := NewMockTestSummaryEnvironmentForTesting(ctrl)
	e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, createdObject model_core.CreatedObject[model_core.CreatedObjectTree]) (model_core.CreatedObjectTree, error) {
			return model_core.CreatedObjectTree(createdObject), nil
		}).
		AnyTimes()
	e.EXPECT().CaptureExistingObject(gomock.Any()).
		DoAndReturn(func(reference model_core.CreatedObjectTree) model_core.CreatedObjectTree {
			return reference
		}).
		AnyTimes()
	e.EXPECT().ReferenceObject(gomock.Any()).
		DoAndReturn(func(entry model_core.MetadataEntry[model_core.CreatedObjectTree]) model_core.CreatedObjectTree {
			return entry.Metadata
		}).
		AnyTimes()
	e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
	e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
	e.EXPECT().GetFileCreationParametersObject(gomock.Any()).Return(bct.newFileCreationParameters(), true).AnyTimes()
	e.EXPECT().GetRootModuleValue(gomock.Any()).Return(newBuilderView[model_analysis_pb.RootModule_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RootModule_ValueBuilder {
		return (&model_analysis_pb.RootModule_ValueBuilder{}).SetRootModuleName("main")
	})).AnyTimes()
	e.EXPECT().GetBuiltinsModuleNamesValue(gomock.Any()).Return(newBuilderView[model_analysis_pb.BuiltinsModuleNames_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.BuiltinsModuleNames_ValueBuilder {
		return &model_analysis_pb.BuiltinsModuleNames_ValueBuilder{}
	}))

	// The query should be executed as given. It does not depend on
	// the configuration, meaning that it should only be expanded
	// once, even though tests are executed in two configurations.
	const query = "let v0 = tests(@@main+//foo/...) in tag(a, $v0) - tag(b, $v0)"
	e.EXPECT().GetQueryExpansionValue(eqKey(
		(&model_analysis_pb.QueryExpansion_KeyBuilder{}).
			SetQuery(normalizeCanonicalQuery(query)),
	)).Return(testMessageBuilderView[model_analysis_pb.QueryExpansion_ValueView](
		newQueryExpansionValue("@@main+//foo:a_test", "@@main+//foo:b_test"),
	))

	// Both configurations are empty, meaning that the keys of the
	// incoming edge transitions are the same for both of them.
	// Configurations are processed in order, and tests in the order
	// of the query's results. Let the transitions of the tests in
	// the first configuration yield the empty configuration, and
	// those in the second configuration yield one that sets a build
	// setting, so that each test is executed in two configurations.
	newConfigurationReference := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_core_pb.DecodableReferenceView] {
		return attachObject(patcher, newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[list_pb.ListView[model_starlark_pb.BuildSettingOverrideListView]] {
			return (&list_pb.ListBuilder[model_starlark_pb.BuildSettingOverrideListView]{}).SetElements(protorecord.BuildAll([]*model_starlark_pb.BuildSettingOverrideListBuilder{
				(&model_starlark_pb.BuildSettingOverrideListBuilder{}).
					SetLeaf((&model_starlark_pb.BuildSettingOverrideBuilder{}).
						SetLabel("@@main+//:setting").
						SetValue(stringValue("overridden").Build()).Build()),
			})).Build()
		})).Build()
	}
	transitionCalls := 0
	e.EXPECT().GetTargetIncomingEdgeTransitionValue(gomock.Any()).
		DoAndReturn(func(model_core.PatchedMessage[*model_analysis_pb.TargetIncomingEdgeTransition_KeyBuilder, model_core.CreatedObjectTree]) model_core.Message[model_analysis_pb.TargetIncomingEdgeTransition_ValueView, model_core.CreatedObjectTree] {
			transitionCalls++
			secondConfiguration := transitionCalls > 2
			return newBuilderView[model_analysis_pb.TargetIncomingEdgeTransition_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetIncomingEdgeTransition_ValueBuilder {
				b := &model_analysis_pb.TargetIncomingEdgeTransition_ValueBuilder{}
				if secondConfiguration {
					b.SetOutputConfigurationReference(newConfigurationReference(patcher))
				}
				return b
			})
		}).
		Times(4)

	// Each test is executed once in each configuration. Let the
	// exit code identify the test and configuration, in the order
	// in which the results are obtained.
	for i, test := range []struct {
		label               string
		secondConfiguration bool
	}{
		{"@@main+//foo:a_test", false},
		{"@@main+//foo:b_test", false},
		{"@@main+//foo:a_test", true},
		{"@@main+//foo:b_test", true},
	} {
		e.EXPECT().GetTestResultValue(eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TestResult_KeyBuilder {
			b := (&model_analysis_pb.TestResult_KeyBuilder{}).SetLabel(test.label)
			if test.secondConfiguration {
				b.SetConfigurationReference(newConfigurationReference(patcher))
			}
			return b
		})).Return(newBuilderView[model_analysis_pb.TestResult_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TestResult_ValueBuilder {
			return (&model_analysis_pb.TestResult_ValueBuilder{}).SetExitCode(int64(i))
		}))
	}

	value, err := bct.computer.ComputeTestSummaryValue(
		ctx,
		testMessageBuilderView[model_analysis_pb.TestSummary_KeyView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](
			(&model_analysis_pb.TestSummary_KeyBuilder{}).
				SetConfigurations(protorecord.BuildRepeatedMessage(
					(&model_analysis_pb.CommandLineConfigurationBuilder{}).Build(),
					(&model_analysis_pb.CommandLineConfigurationBuilder{}).Build(),
				)).
				SetQuery(label.QueryToString(util.Must(label.NewQuery(query, label.NewApparentTargetPattern)))),
		)),
		e,
	)
	require.NoError(t, err)

	// The results of the tests should be stored in a B-tree,
	// sorted by label, and subsequently by the order of the
	// configurations.
	tests := model_core.Unpatch(e, model_core.BuildPatched(value)).Decay().Message.GetTests()
	var results []string
	var exitCodes []int64
	var configurationsSet []bool
	for test := range tests.Values() {
		leaf := test.GetLeaf()
		results = append(results, leaf.GetLabel())
		exitCodes = append(exitCodes, leaf.GetResult().GetExitCode())
		configurationsSet = append(configurationsSet, leaf.GetConfigurationReference().IsSet())
	}
	require.Equal(t, []string{"@@main+//foo:a_test", "@@main+//foo:a_test", "@@main+//foo:b_test", "@@main+//foo:b_test"}, results)
	require.Equal(t, []int64{0, 2, 1, 3}, exitCodes)
	require.Equal(t, []bool{false, true, false, true}, configurationsSet)
}
