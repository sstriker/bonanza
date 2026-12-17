package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestQueryTargets(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	newTargetLabelsObject := func(build func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder) model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]] {
		return newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[list_pb.ListView[model_analysis_pb.TargetLabelListView]] {
			return (&list_pb.ListBuilder[model_analysis_pb.TargetLabelListView]{}).SetElements(protorecord.BuildAll[model_analysis_pb.TargetLabelListView](build(patcher))).Build()
		})
	}
	leafTargetLabel := func(l string) *model_analysis_pb.TargetLabelListBuilder {
		return (&model_analysis_pb.TargetLabelListBuilder{}).
			SetLeaf(wellknown.NewStringValue(l))
	}
	leafQueryTarget := func(l string, definition *model_starlark_pb.Target_DefinitionBuilder) *model_analysis_pb.QueryTargetListBuilder {
		return (&model_analysis_pb.QueryTargetListBuilder{}).
			SetLeaf((&model_analysis_pb.QueryTargetBuilder{}).
				SetLabel(l).
				SetDefinition(definition.Build()).Build())
	}
	ruleTargetDefinition := (&model_starlark_pb.Target_DefinitionBuilder{}).
		SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
			SetRuleIdentifier("@@rules_cc+//cc:defs.bzl%cc_library").
			SetTags(protorecord.BuildRepeatedString("manual")).Build())
	ruleTargetKindDefinition := (&model_starlark_pb.Target_DefinitionBuilder{}).
		SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
			SetRuleIdentifier("@@rules_cc+//cc:defs.bzl%cc_library").Build())
	expectTarget := func(targetDefinitions *testTargetDefinitions, l string, definition *model_starlark_pb.Target_DefinitionBuilder) {
		if definition != nil {
			targetDefinitions.add(l, definition.Build())
		}
	}
	// Before loading targets, the existence of their packages is
	// checked. Package @@main+//tools does not exist, as it does
	// not have a BUILD file.
	expectSourceTree := func(e *MockQueryTargetsEnvironmentForTesting) {
		e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).Return(bct.newDirectoryReaders(), true).AnyTimes()
		e.EXPECT().GetSourceTreeValue(gomock.Any()).Return(newTestSourceTreeValue(
			"main+/BUILD.bazel",
			"main+/tools/defs.bzl",
		)).AnyTimes()
	}

	t.Run("NoDefinitions", func(t *testing.T) {
		// If no definitions are requested, there is no need to
		// load any targets.
		e := NewMockQueryTargetsEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()

		value, err := bct.computer.ComputeQueryTargetsValue(
			ctx,
			testMessageBuilderView[model_analysis_pb.QueryTargets_KeyView](newMessage(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.QueryTargets_KeyBuilder {
				return (&model_analysis_pb.QueryTargets_KeyBuilder{}).
					SetTargetLabelsReference(attachObject(patcher, newTargetLabelsObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
						return []*model_analysis_pb.TargetLabelListBuilder{
							leafTargetLabel("@@main+//:a"),
							leafTargetLabel("@@main+//:b"),
						}
					})).Build()).
					SetDefinitionDetail(model_analysis_pb.QueryTarget_NONE)
			})),
			e,
		)
		require.NoError(t, err)
		requireEqualBuilders(t, (&model_analysis_pb.QueryTargets_ValueBuilder{}).
			SetTargets(protorecord.BuildRepeatedMessage(leafQueryTarget("@@main+//:a", nil).Build(), leafQueryTarget("@@main+//:b", nil).Build())), value.Message)
	})

	t.Run("FullDefinitions", func(t *testing.T) {
		// Full definitions should be returned as is. For rule
		// targets, the names of the attributes of the rule
		// should be provided, so that clients can display their
		// values, and which of the public ones are outputs and
		// predeclared outputs.
		e := NewMockQueryTargetsEnvironmentForTesting(ctrl)
		targetDefinitions := expectTargetDefinitions(e.EXPECT())
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		expectSourceTree(e)
		expectTarget(targetDefinitions, "@@main+//:a", ruleTargetDefinition)
		expectTarget(targetDefinitions, "@@main+//:b", newSourceFileTargetDefinition())
		e.EXPECT().GetCompiledBzlFileGlobalValue(
			eqKey((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).SetIdentifier("@@rules_cc+//cc:defs.bzl%cc_library")),
		).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](newRuleDefinitionValue(
			model_starlark_pb.Rule_Definition_NON_EXECUTABLE,
			(&model_starlark_pb.NamedAttrBuilder{}).
				SetName("_compiler").
				SetAttr((&model_starlark_pb.AttrBuilder{}).Build()),
			(&model_starlark_pb.NamedAttrBuilder{}).
				SetName("deps").
				SetAttr((&model_starlark_pb.AttrBuilder{}).Build()),
			(&model_starlark_pb.NamedAttrBuilder{}).
				SetName("out").
				SetAttr((&model_starlark_pb.AttrBuilder{}).
					SetOutput((&model_starlark_pb.Attr_OutputTypeBuilder{}).Build()).Build()),
			(&model_starlark_pb.NamedAttrBuilder{}).
				SetName("outs").
				SetAttr((&model_starlark_pb.AttrBuilder{}).
					SetOutputList((&model_starlark_pb.Attr_OutputListTypeBuilder{}).Build()).Build()),
			(&model_starlark_pb.NamedAttrBuilder{}).
				SetName("predeclared").
				SetAttr((&model_starlark_pb.AttrBuilder{}).
					SetOutput((&model_starlark_pb.Attr_OutputTypeBuilder{}).
						SetFilenameTemplate("%{name}.out").Build()).Build()),
			(&model_starlark_pb.NamedAttrBuilder{}).
				SetName("srcs").
				SetAttr((&model_starlark_pb.AttrBuilder{}).Build()),
		)))

		value, err := bct.computer.ComputeQueryTargetsValue(
			ctx,
			testMessageBuilderView[model_analysis_pb.QueryTargets_KeyView](newMessage(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.QueryTargets_KeyBuilder {
				return (&model_analysis_pb.QueryTargets_KeyBuilder{}).
					SetTargetLabelsReference(attachObject(patcher, newTargetLabelsObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
						return []*model_analysis_pb.TargetLabelListBuilder{
							leafTargetLabel("@@main+//:a"),
							leafTargetLabel("@@main+//:b"),
						}
					})).Build()).
					SetDefinitionDetail(model_analysis_pb.QueryTarget_FULL)
			})),
			e,
		)
		require.NoError(t, err)
		requireEqualBuilders(t, (&model_analysis_pb.QueryTargets_ValueBuilder{}).
			SetTargets(protorecord.BuildRepeatedMessage((&model_analysis_pb.QueryTargetListBuilder{}).
				SetLeaf(setTestStrings(setTestStrings((&model_analysis_pb.QueryTargetBuilder{}).
					SetLabel("@@main+//:a").
					SetDefinition(ruleTargetDefinition.Build()), []string{"_compiler", "deps", "out", "outs", "predeclared", "srcs"}, (*model_analysis_pb.QueryTargetBuilder).SetAttrNames), []string{"out", "outs"}, (*model_analysis_pb.QueryTargetBuilder).SetPublicOutputAttrNames).
					SetPublicPredeclaredOutputAttrNames(protorecord.BuildRepeatedString("predeclared")).Build()).Build(), leafQueryTarget("@@main+//:b", newSourceFileTargetDefinition()).Build())), value.Message)
	})

	t.Run("DoesNotExist", func(t *testing.T) {
		e := NewMockQueryTargetsEnvironmentForTesting(ctrl)
		targetDefinitions := expectTargetDefinitions(e.EXPECT())
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		expectSourceTree(e)
		expectTarget(targetDefinitions, "@@main+//:missing", nil)

		_, err := bct.computer.ComputeQueryTargetsValue(
			ctx,
			testMessageBuilderView[model_analysis_pb.QueryTargets_KeyView](newMessage(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.QueryTargets_KeyBuilder {
				return (&model_analysis_pb.QueryTargets_KeyBuilder{}).
					SetTargetLabelsReference(attachObject(patcher, newTargetLabelsObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
						return []*model_analysis_pb.TargetLabelListBuilder{
							leafTargetLabel("@@main+//:missing"),
						}
					})).Build()).
					SetDefinitionDetail(model_analysis_pb.QueryTarget_FULL)
			})),
			e,
		)
		require.ErrorContains(t, err, "target \"@@main+//:missing\" does not exist")
	})

	t.Run("UndeclaredFiles", func(t *testing.T) {
		// Files that are not declared as targets, such as the
		// BUILD files and .bzl files yielded by buildfiles(),
		// should be returned as source files, even if they are
		// not contained in a package.
		for _, definitionDetail := range []model_analysis_pb.QueryTarget_DefinitionDetail{
			model_analysis_pb.QueryTarget_KIND,
			model_analysis_pb.QueryTarget_FULL,
		} {
			// Package must only be requested for @@main+, as
			// @@main+//tools is not a package.
			e := NewMockQueryTargetsEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			expectSourceTree(e)
			e.EXPECT().GetPackageValue(
				eqKey((&model_analysis_pb.Package_KeyBuilder{}).SetLabel("@@main+")),
			).Return(testMessageBuilderView[model_analysis_pb.Package_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](&model_analysis_pb.Package_ValueBuilder{})))

			value, err := bct.computer.ComputeQueryTargetsValue(
				ctx,
				testMessageBuilderView[model_analysis_pb.QueryTargets_KeyView](newMessage(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.QueryTargets_KeyBuilder {
					return (&model_analysis_pb.QueryTargets_KeyBuilder{}).
						SetTargetLabelsReference(attachObject(patcher, newTargetLabelsObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
							return []*model_analysis_pb.TargetLabelListBuilder{
								leafTargetLabel("@@main+//:BUILD.bazel"),
								leafTargetLabel("@@main+//tools:defs.bzl"),
							}
						})).Build()).
						SetDefinitionDetail(definitionDetail)
				})),
				e,
			)
			require.NoError(t, err)
			requireEqualBuilders(t, (&model_analysis_pb.QueryTargets_ValueBuilder{}).
				SetTargets(protorecord.BuildRepeatedMessage(leafQueryTarget("@@main+//:BUILD.bazel", newSourceFileTargetDefinition()).Build(), leafQueryTarget("@@main+//tools:defs.bzl", newSourceFileTargetDefinition()).Build())), value.Message)
		}
	})

	t.Run("KindsWithChildObject", func(t *testing.T) {
		// If only kinds are requested, definitions should be
		// pruned. Labels stored in child objects should be
		// processed by requesting QueryTargets for them. The top-level nodes
		// of their results should be inserted in place, so that
		// the order of the labels is preserved.
		e := NewMockQueryTargetsEnvironmentForTesting(ctrl)
		targetDefinitions := expectTargetDefinitions(e.EXPECT())
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		expectSourceTree(e)
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(func(reference model_core.CreatedObjectTree) model_core.CreatedObjectTree {
				return reference
			}).
			AnyTimes()
		childObject := newTargetLabelsObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
			return []*model_analysis_pb.TargetLabelListBuilder{
				leafTargetLabel("@@main+//:b"),
				leafTargetLabel("@@main+//:c"),
			}
		})
		expectTarget(targetDefinitions, "@@main+//:a", ruleTargetDefinition)
		e.EXPECT().GetQueryTargetsValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.QueryTargets_KeyBuilder {
				return (&model_analysis_pb.QueryTargets_KeyBuilder{}).
					SetTargetLabelsReference(attachObject(patcher, childObject).Build()).
					SetDefinitionDetail(model_analysis_pb.QueryTarget_KIND)
			}),
		).Return(testMessageBuilderView[model_analysis_pb.QueryTargets_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.QueryTargets_ValueBuilder{}).
			SetTargets(protorecord.BuildRepeatedMessage(leafQueryTarget("@@main+//:b", ruleTargetKindDefinition).Build(), leafQueryTarget("@@main+//:c", ruleTargetKindDefinition).Build())))))
		expectTarget(targetDefinitions, "@@main+//:d", newSourceFileTargetDefinition())

		value, err := bct.computer.ComputeQueryTargetsValue(
			ctx,
			testMessageBuilderView[model_analysis_pb.QueryTargets_KeyView](newMessage(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.QueryTargets_KeyBuilder {
				return (&model_analysis_pb.QueryTargets_KeyBuilder{}).
					SetTargetLabelsReference(attachObject(patcher, newTargetLabelsObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
						return []*model_analysis_pb.TargetLabelListBuilder{
							leafTargetLabel("@@main+//:a"),
							(&model_analysis_pb.TargetLabelListBuilder{}).
								SetParent((&model_analysis_pb.TargetLabelList_ParentBuilder{}).
									SetReference(attachObject(patcher, childObject).Build()).Build()),
							leafTargetLabel("@@main+//:d"),
						}
					})).Build()).
					SetDefinitionDetail(model_analysis_pb.QueryTarget_KIND)
			})),
			e,
		)
		require.NoError(t, err)
		requireEqualBuilders(t, (&model_analysis_pb.QueryTargets_ValueBuilder{}).
			SetTargets(protorecord.BuildRepeatedMessage(leafQueryTarget("@@main+//:a", ruleTargetKindDefinition).Build(), leafQueryTarget("@@main+//:b", ruleTargetKindDefinition).Build(), leafQueryTarget("@@main+//:c", ruleTargetKindDefinition).Build(), leafQueryTarget("@@main+//:d", newSourceFileTargetDefinition()).Build())), value.Message)
	})
}
