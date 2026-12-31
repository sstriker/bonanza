package analysis_test

import (
	"context"
	"fmt"
	"maps"
	"math/big"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/glob"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_parser "bonanza.build/pkg/model/parser"
	model_starlark "bonanza.build/pkg/model/starlark"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

// normalizeCanonicalQuery converts a query expression containing
// canonical target patterns to normal form, as is done when
// constructing QueryExpansion keys.
// allPackagesPattern is the pattern that query expansion provides to
// PackagesAtAndBelow to obtain all packages below a base package.
var allPackagesPattern = util.Must(glob.NewNFAFromPatterns([]string{"**"}, nil)).Bytes()

func normalizeCanonicalQuery(query string) string {
	return label.QueryToString(util.Must(label.NewQuery(query, label.NewCanonicalTargetPattern)))
}

func newTargetLabels(labels ...string) []*model_analysis_pb.TargetLabelListBuilder {
	targetLabels := []*model_analysis_pb.TargetLabelListBuilder{}
	for _, l := range labels {
		targetLabels = append(targetLabels, (&model_analysis_pb.TargetLabelListBuilder{}).
			SetLeaf(wellknown.NewStringValue(l)))
	}
	return targetLabels
}

func getTargetLabels(t *testing.T, targetLabels protorecord.RepeatedMessage[model_analysis_pb.TargetLabelListView]) []string {
	t.Helper()
	labels := make([]string, 0, targetLabels.Len())
	for label := range targetLabels.Values() {
		require.Equal(t, model_core_btree_pb.Node_Leaf_case, label.WhichLevel())
		labels = append(labels, label.GetLeaf().GetValue())
	}
	return labels
}

func newQueryExpansionValue(labels ...string) model_core.Message[*model_analysis_pb.QueryExpansion_ValueBuilder, model_core.CreatedObjectTree] {
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](setTestMessages(&model_analysis_pb.QueryExpansion_ValueBuilder{}, newTargetLabels(labels...), (*model_analysis_pb.QueryExpansion_ValueBuilder).SetTargetLabels))
}

func newSourceFileTargetDefinition() *model_starlark_pb.Target_DefinitionBuilder {
	return (&model_starlark_pb.Target_DefinitionBuilder{}).
		SetSourceFileTarget((&model_starlark_pb.SourceFileTargetBuilder{}).Build())
}

func newSourceFileTargetValue() model_core.Message[*model_analysis_pb.Target_ValueBuilder, model_core.CreatedObjectTree] {
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](
		(&model_analysis_pb.Target_ValueBuilder{}).SetDefinition(newSourceFileTargetDefinition().Build()),
	)
}

func labelListValue(labels ...string) *model_starlark_pb.ValueBuilder {
	elements := make([]*model_starlark_pb.ValueListBuilder, 0, len(labels))
	for _, l := range labels {
		elements = append(elements, (&model_starlark_pb.ValueListBuilder{}).
			SetLeaf(labelValue(l).Build()))
	}
	return (&model_starlark_pb.ValueBuilder{}).
		SetList((&list_pb.ListBuilder[model_starlark_pb.ValueListView]{}).
			SetElements(protorecord.BuildAll(elements)).Build())
}

func stringValue(s string) *model_starlark_pb.ValueBuilder {
	return newStringValue(s)
}

// newRuleDefinitionValue returns the value of a CompiledBzlFileGlobal
// key that refers to a rule having a given set of attributes.
func newRuleDefinitionValue(ruleType model_starlark_pb.Rule_Definition_Type, attrs ...*model_starlark_pb.NamedAttrBuilder) model_core.Message[*model_analysis_pb.CompiledBzlFileGlobal_ValueBuilder, model_core.CreatedObjectTree] {
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.CompiledBzlFileGlobal_ValueBuilder{}).
		SetGlobal((&model_starlark_pb.ValueBuilder{}).
			SetRule((&model_starlark_pb.RuleBuilder{}).
				SetDefinition((&model_starlark_pb.Rule_DefinitionBuilder{}).
					SetAttrs(protorecord.BuildAll(attrs)).
					SetType(ruleType).Build()).Build()).Build()))
}

func valueSelectGroup(v *model_starlark_pb.ValueBuilder) *model_starlark_pb.Select_GroupBuilder {
	return (&model_starlark_pb.Select_GroupBuilder{}).
		SetNoMatchValue(v.Build())
}

func TestQueryExpansion(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	expectQueryExpansion := func(e *MockQueryExpansionEnvironmentForTesting, query string, value model_core.Message[*model_analysis_pb.QueryExpansion_ValueBuilder, model_core.CreatedObjectTree]) *gomock.Call {
		return e.EXPECT().GetQueryExpansionValue(
			eqKey((&model_analysis_pb.QueryExpansion_KeyBuilder{}).SetQuery(query)),
		).Return(testMessageBuilderView[model_analysis_pb.QueryExpansion_ValueView](value))
	}
	expectPackageDependencies := func(e *MockQueryExpansionEnvironmentForTesting, targets map[string]*model_analysis_pb.TargetDependenciesBuilder) {
		packages := map[string]map[string]*model_analysis_pb.TargetDependenciesBuilder{}
		for l, targetDependencies := range targets {
			canonicalLabel := util.Must(label.NewCanonicalLabel(l))
			canonicalPackage := canonicalLabel.GetCanonicalPackage().String()
			if packages[canonicalPackage] == nil {
				packages[canonicalPackage] = map[string]*model_analysis_pb.TargetDependenciesBuilder{}
			}
			targetName := canonicalLabel.GetTargetName().String()
			packages[canonicalPackage][targetName] = targetDependencies.SetTargetName(targetName)
		}
		for canonicalPackage, packageTargets := range packages {
			elements := make([]protorecord.Built[model_analysis_pb.TargetDependenciesListView], 0, len(packageTargets))
			for _, targetName := range slices.Sorted(maps.Keys(packageTargets)) {
				elements = append(elements, (&model_analysis_pb.TargetDependenciesListBuilder{}).
					SetLeaf(packageTargets[targetName].Build()).Build())
			}
			e.EXPECT().GetPackageDependenciesValue(
				eqKey((&model_analysis_pb.PackageDependencies_KeyBuilder{}).SetPackage(canonicalPackage)),
			).Return(testMessageBuilderView[model_analysis_pb.PackageDependencies_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](
				(&model_analysis_pb.PackageDependencies_ValueBuilder{}).SetTargets(protorecord.BuildRepeatedMessage(elements...)),
			))).AnyTimes()
		}
	}
	expectDirectDependencies := func(e *MockQueryExpansionEnvironmentForTesting, dependencies map[string][]string) {
		targets := make(map[string]*model_analysis_pb.TargetDependenciesBuilder, len(dependencies))
		for l, labels := range dependencies {
			targets[l] = setTestMessages(&model_analysis_pb.TargetDependenciesBuilder{}, newTargetLabels(labels...), (*model_analysis_pb.TargetDependenciesBuilder).SetExplicitDependencies)
		}
		expectPackageDependencies(e, targets)
	}
	computeQueryExpansion := func(e *MockQueryExpansionEnvironmentForTesting, query string) ([]string, error) {
		value, err := bct.computer.ComputeQueryExpansionValue(ctx, testBuilderView[model_analysis_pb.QueryExpansion_KeyView]((&model_analysis_pb.QueryExpansion_KeyBuilder{}).SetQuery(normalizeCanonicalQuery(query))), e)
		if err != nil {
			return nil, err
		}
		return getTargetLabels(t, testBuilderView[model_analysis_pb.QueryExpansion_ValueView](value.Message).GetTargetLabels()), nil
	}

	expectPackage := func(e *MockQueryExpansionEnvironmentForTesting, canonicalPackage string, targets ...*model_starlark_pb.TargetBuilder) {
		elements := make([]protorecord.Built[model_analysis_pb.TargetListView], 0, len(targets))
		for _, target := range targets {
			elements = append(elements, (&model_analysis_pb.TargetListBuilder{}).
				SetLeaf(target.Build()).Build())
		}
		value := (&model_analysis_pb.PackageTargets_ValueBuilder{}).SetTargets(protorecord.BuildRepeatedMessage(elements...))
		e.EXPECT().GetPackageTargetsValue(
			eqKey((&model_analysis_pb.PackageTargets_KeyBuilder{}).SetPackage(canonicalPackage)),
		).Return(testMessageBuilderView[model_analysis_pb.PackageTargets_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](value))).AnyTimes()
	}
	ruleTargetDefinition := func(tags ...string) *model_starlark_pb.Target_DefinitionBuilder {
		return (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
				SetRuleIdentifier("@@rules+//:defs.bzl%my_rule").
				SetTags(protorecord.BuildRepeatedString(tags...)).Build())
	}
	ruleTarget := func(name string, tags ...string) *model_starlark_pb.TargetBuilder {
		return (&model_starlark_pb.TargetBuilder{}).
			SetName(name).
			SetDefinition(ruleTargetDefinition(tags...).Build())
	}
	otherRuleTarget := func(name string) *model_starlark_pb.TargetBuilder {
		return (&model_starlark_pb.TargetBuilder{}).
			SetName(name).
			SetDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
				SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
					SetRuleIdentifier("@@rules+//:defs.bzl%other_rule").Build()).Build())
	}
	sourceFileTargetDefinition := func() *model_starlark_pb.Target_DefinitionBuilder {
		return (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetSourceFileTarget((&model_starlark_pb.SourceFileTargetBuilder{}).Build())
	}
	sourceFileTarget := func(name string) *model_starlark_pb.TargetBuilder {
		return (&model_starlark_pb.TargetBuilder{}).
			SetName(name).
			SetDefinition(sourceFileTargetDefinition().Build())
	}

	t.Run("SinglePackageTargetPattern", func(t *testing.T) {
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectPackage(e, "@@main+//foo", ruleTarget("a", "manual"), ruleTarget("b"), sourceFileTarget("c.txt"), ruleTarget("foo"))

		t.Run("All", func(t *testing.T) {
			// ":all" excludes file targets. As is the case
			// for "bazel query", targets having tag "manual"
			// are included.
			value, err := bct.computer.ComputeQueryExpansionValue(ctx, testBuilderView[model_analysis_pb.QueryExpansion_KeyView]((&model_analysis_pb.QueryExpansion_KeyBuilder{}).SetQuery("@@main+//foo:all")), e)
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//foo:a", "@@main+//foo:b", "@@main+//foo"}, getTargetLabels(t, testBuilderView[model_analysis_pb.QueryExpansion_ValueView](value.Message).GetTargetLabels()))
		})

		t.Run("IncludeFileTargets", func(t *testing.T) {
			value, err := bct.computer.ComputeQueryExpansionValue(ctx, testBuilderView[model_analysis_pb.QueryExpansion_KeyView]((&model_analysis_pb.QueryExpansion_KeyBuilder{}).SetQuery("@@main+//foo:*")), e)
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//foo:a", "@@main+//foo:b", "@@main+//foo:c.txt", "@@main+//foo"}, getTargetLabels(t, testBuilderView[model_analysis_pb.QueryExpansion_ValueView](value.Message).GetTargetLabels()))
		})
	})

	// readTargetLabels returns all labels contained in the value
	// of QueryExpansion, loading any objects referenced by parent
	// nodes. It also validates that parent nodes contain the
	// correct range of labels, and returns how many parent nodes
	// were encountered.
	targetLabelReader := model_parser.LookupParsedObjectReader(
		bct.parsedObjectPoolIngester,
		model_parser.NewUnmarshalingObjectParser[model_core.CreatedObjectTree](model_core.NewViewUnmarshaler[list_pb.ListView[model_analysis_pb.TargetLabelListView]]()),
	)
	readTargetLabels := func(t *testing.T, value model_core.PatchedMessage[*model_analysis_pb.QueryExpansion_ValueBuilder, model_core.CreatedObjectTree]) ([]string, int) {
		parentsSeen := 0
		var getLabels func(list model_core.Message[protorecord.RepeatedMessage[model_analysis_pb.TargetLabelListView], model_core.CreatedObjectTree]) []string
		getLabels = func(list model_core.Message[protorecord.RepeatedMessage[model_analysis_pb.TargetLabelListView], model_core.CreatedObjectTree]) []string {
			var labels []string
			for targetLabel := range list.Message.Values() {
				switch targetLabel.WhichLevel() {
				case model_core_btree_pb.Node_Leaf_case:
					labels = append(labels, targetLabel.GetLeaf().GetValue())
				case model_core_btree_pb.Node_Parent_case:
					reference, err := model_core.FlattenDecodableReference(model_core.Nested(list, targetLabel.GetParent().GetReference()))
					require.NoError(t, err)
					children, err := targetLabelReader.ReadObject(ctx, reference)
					require.NoError(t, err)
					childLabels := getLabels(model_core.Nested(children, children.Message.GetElements()))
					require.NotEmpty(t, childLabels)
					require.Equal(t, childLabels[0], targetLabel.GetParent().GetSummary().GetFirstLabel())
					require.Equal(t, childLabels[len(childLabels)-1], targetLabel.GetParent().GetSummary().GetLastLabel())
					labels = append(labels, childLabels...)
					parentsSeen++
				default:
					t.Fatal("invalid level type")
				}
			}
			return labels
		}
		sortedValue, metadata := model_core.SortAndSetReferences(model_core.BuildPatched(value))
		labels := getLabels(model_core.NewMessage(
			sortedValue.Message.GetTargetLabels(),
			object.OutgoingReferencesList[model_core.CreatedObjectTree](metadata),
		))
		return labels, parentsSeen
	}
	expectCaptureObjects := func(e *MockQueryExpansionEnvironmentForTesting) {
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
	}
	// newTargetLabelsParent creates a parent node of a B-tree of
	// labels, referencing an object containing the provided labels.
	newTargetLabelsParent := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree], firstLabel, lastLabel string, labels ...string) *model_analysis_pb.TargetLabelListBuilder {
		return (&model_analysis_pb.TargetLabelListBuilder{}).
			SetParent((&model_analysis_pb.TargetLabelList_ParentBuilder{}).
				SetReference(attachObject(patcher, newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[list_pb.ListView[model_analysis_pb.TargetLabelListView]] {
					return (&list_pb.ListBuilder[model_analysis_pb.TargetLabelListView]{}).SetElements(protorecord.BuildAll[model_analysis_pb.TargetLabelListView](newTargetLabels(labels...))).Build()
				})).Build()).
				SetSummary((&model_analysis_pb.TargetLabelListSummaryBuilder{}).
					SetFirstLabel(firstLabel).
					SetLastLabel(lastLabel).Build()).Build())
	}

	// expectTargetLabels expects a QueryExpansion key to be
	// requested, returning a B-tree of labels.
	expectTargetLabels := func(e *MockQueryExpansionEnvironmentForTesting, query string, build func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder) {
		expectQueryExpansion(e, query, newMessage(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.QueryExpansion_ValueBuilder {
			return setTestMessages(&model_analysis_pb.QueryExpansion_ValueBuilder{}, build(patcher), (*model_analysis_pb.QueryExpansion_ValueBuilder).SetTargetLabels)
		}))
	}
	leafTargetLabel := func(l string) *model_analysis_pb.TargetLabelListBuilder {
		return (&model_analysis_pb.TargetLabelListBuilder{}).
			SetLeaf(wellknown.NewStringValue(l))
	}

	t.Run("LargePackage", func(t *testing.T) {
		// Results that are too large to store in a single
		// object should be stored in a B-tree. Parent nodes
		// should contain the first and last label stored in
		// the objects they reference.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectCaptureObjects(e)
		var targets []*model_starlark_pb.TargetBuilder
		var expectedLabels []string
		for i := range 10000 {
			name := fmt.Sprintf("target_%05d", i)
			targets = append(targets, ruleTarget(name))
			expectedLabels = append(expectedLabels, "@@main+//large:"+name)
		}
		expectPackage(e, "@@main+//large", targets...)

		value, err := bct.computer.ComputeQueryExpansionValue(ctx, testBuilderView[model_analysis_pb.QueryExpansion_KeyView]((&model_analysis_pb.QueryExpansion_KeyBuilder{}).SetQuery("@@main+//large:all")), e)
		require.NoError(t, err)

		labels, parentsSeen := readTargetLabels(t, value)
		require.Equal(t, expectedLabels, labels)
		require.Greater(t, parentsSeen, 1)
	})

	t.Run("RecursiveTargetPattern", func(t *testing.T) {
		// Targets in the base package should be followed by the
		// results of the subpackages, which are requested as
		// separate keys. The result should be sorted, even though
		// "@@main+//foo/bar:y" sorts after "@@main+//foo/bar2:z" when
		// compared as strings.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		e.EXPECT().GetPackagesAtAndBelowValue(
			eqKey((&model_analysis_pb.PackagesAtAndBelow_KeyBuilder{}).SetBasePackage("@@main+//foo").SetPattern(allPackagesPattern)),
		).Return(testMessageBuilderView[model_analysis_pb.PackagesAtAndBelow_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](setTestPathNodes((&model_analysis_pb.PackagesAtAndBelow_ValueBuilder{}).
			SetPackageAtBasePackage(true), []string{"bar", "bar2"}, (*model_analysis_pb.PackagesAtAndBelow_ValueBuilder).SetPackagesBelowBasePackage))))
		expectPackage(e, "@@main+//foo", ruleTarget("x"))
		expectQueryExpansion(e, "@@main+//foo/bar/...", newQueryExpansionValue("@@main+//foo/bar:y"))
		expectQueryExpansion(e, "@@main+//foo/bar2/...", newQueryExpansionValue("@@main+//foo/bar2:z"))

		labels, err := computeQueryExpansion(e, "@@main+//foo/...")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//foo:x", "@@main+//foo/bar:y", "@@main+//foo/bar2:z"}, labels)
	})

	t.Run("MultipleTargetPatterns", func(t *testing.T) {
		// Each target pattern in a set should be expanded using a
		// separate key, so that results can be reused.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//foo/...", newQueryExpansionValue("@@main+//foo:x", "@@main+//foo/bar:y"))
		expectQueryExpansion(e, "@@main+//bar:all", newQueryExpansionValue("@@main+//bar:z"))

		labels, err := computeQueryExpansion(e, "set(@@main+//foo/... @@main+//bar:all)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//bar:z", "@@main+//foo:x", "@@main+//foo/bar:y"}, labels)
	})

	t.Run("ImplicitDepsForTargetPatterns", func(t *testing.T) {
		// Implicit dependencies have no effect on queries that
		// don't follow dependencies, so keys should not request
		// them.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		for _, query := range []string{
			"@@main+//foo/...",
			"kind(rule, @@main+//foo:all)",
		} {
			_, err := bct.computer.ComputeQueryExpansionValue(ctx, testBuilderView[model_analysis_pb.QueryExpansion_KeyView]((&model_analysis_pb.QueryExpansion_KeyBuilder{}).SetQuery(query).SetIncludeImplicitDeps(true)), e)
			require.EqualError(t, err, "implicit dependencies cannot be included, as they do not affect the results of the query")
		}
	})

	t.Run("PerPackage", func(t *testing.T) {
		// Queries consisting of a single recursive target pattern,
		// set operations and functions that process targets
		// individually should be evaluated for each package
		// separately. Results for the base package and the
		// subpackages are requested as separate keys. For the
		// base package, the target pattern is replaced by a
		// query yielding the targets in the package.
		expectPackagesAtAndBelow := func(e *MockQueryExpansionEnvironmentForTesting, packageAtBasePackage bool) {
			e.EXPECT().GetPackagesAtAndBelowValue(
				eqKey((&model_analysis_pb.PackagesAtAndBelow_KeyBuilder{}).SetBasePackage("@@main+//foo").SetPattern(allPackagesPattern)),
			).Return(testMessageBuilderView[model_analysis_pb.PackagesAtAndBelow_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](setTestPathNodes((&model_analysis_pb.PackagesAtAndBelow_ValueBuilder{}).
				SetPackageAtBasePackage(packageAtBasePackage), []string{"bar"}, (*model_analysis_pb.PackagesAtAndBelow_ValueBuilder).SetPackagesBelowBasePackage))))
		}

		t.Run("Kind", func(t *testing.T) {
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectPackagesAtAndBelow(e, true)
			expectQueryExpansion(e, "kind(rule, rules(siblings(@@main+//foo:*)))", newQueryExpansionValue("@@main+//foo:x"))
			expectQueryExpansion(e, "kind(rule, @@main+//foo/bar/...)", newQueryExpansionValue("@@main+//foo/bar:z"))

			labels, err := computeQueryExpansion(e, "kind(rule, @@main+//foo/...)")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//foo:x", "@@main+//foo/bar:z"}, labels)
		})

		t.Run("IncludeFileTargets", func(t *testing.T) {
			// If file targets are included, there is no
			// need to filter the targets in the base
			// package using rules().
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectPackagesAtAndBelow(e, true)
			expectQueryExpansion(e, "packages(siblings(@@main+//foo:*))", newQueryExpansionValue("@@main+//foo"))
			expectQueryExpansion(e, "packages(@@main+//foo/bar/...:*)", newQueryExpansionValue("@@main+//foo/bar"))

			labels, err := computeQueryExpansion(e, "packages(@@main+//foo/...:*)")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//foo", "@@main+//foo/bar"}, labels)
		})

		t.Run("ExcludeTag", func(t *testing.T) {
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectPackagesAtAndBelow(e, true)
			expectQueryExpansion(e, normalizeCanonicalQuery("rules(siblings(@@main+//foo:*)) - tag(manual, rules(siblings(@@main+//foo:*)))"), newQueryExpansionValue("@@main+//foo:x"))
			expectQueryExpansion(e, normalizeCanonicalQuery("@@main+//foo/bar/... - tag(manual, @@main+//foo/bar/...)"), newQueryExpansionValue("@@main+//foo/bar:z"))

			labels, err := computeQueryExpansion(e, "@@main+//foo/... - tag(manual, @@main+//foo/...)")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//foo:x", "@@main+//foo/bar:z"}, labels)
		})

		t.Run("NoBasePackage", func(t *testing.T) {
			// If the base package does not exist, only the
			// subpackages should be evaluated.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectPackagesAtAndBelow(e, false)
			expectQueryExpansion(e, "kind(rule, @@main+//foo/bar/...)", newQueryExpansionValue("@@main+//foo/bar:z"))

			labels, err := computeQueryExpansion(e, "kind(rule, @@main+//foo/...)")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//foo/bar:z"}, labels)
		})

		t.Run("MissingDependencies", func(t *testing.T) {
			// Subpackages should still be requested if the
			// results of the base package are not available
			// yet.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectPackagesAtAndBelow(e, true)
			expectQueryExpansion(e, "kind(rule, rules(siblings(@@main+//foo:*)))", model_core.Message[*model_analysis_pb.QueryExpansion_ValueBuilder, model_core.CreatedObjectTree]{})
			expectQueryExpansion(e, "kind(rule, @@main+//foo/bar/...)", newQueryExpansionValue("@@main+//foo/bar:z"))

			_, err := computeQueryExpansion(e, "kind(rule, @@main+//foo/...)")
			require.ErrorIs(t, err, evaluation.ErrMissingDependency)
		})

		t.Run("NotSplittable", func(t *testing.T) {
			// Queries involving other target patterns can't
			// be evaluated for each package separately.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectQueryExpansion(e, "@@main+//foo/...", newQueryExpansionValue("@@main+//foo:x", "@@main+//foo/bar:z"))
			expectQueryExpansion(e, "@@main+//foo:x", newQueryExpansionValue("@@main+//foo:x"))

			labels, err := computeQueryExpansion(e, "@@main+//foo/... - @@main+//foo:x")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//foo/bar:z"}, labels)
		})
	})

	t.Run("SinglePackage", func(t *testing.T) {
		// Queries that only process the targets yielded by
		// siblings() for a single package should be evaluated in
		// memory, without requesting separate keys for their
		// subexpressions.
		t.Run("ExcludeTag", func(t *testing.T) {
			// rules() should exclude file targets.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			x, y, z := ruleTarget("x"), ruleTarget("y", "manual"), sourceFileTarget("z")
			expectPackage(e, "@@main+//foo", x, y, z)
			targetDefinitions := expectTargetDefinitions(e.EXPECT())
			for _, target := range []*model_starlark_pb.TargetBuilder{x, y, z} {
				targetDefinitions.addTarget("@@main+//foo", target)
			}

			labels, err := computeQueryExpansion(e, "rules(siblings(@@main+//foo:*)) - tag(manual, rules(siblings(@@main+//foo:*)))")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//foo:x"}, labels)
		})

		t.Run("RulesWithoutLoadingTargets", func(t *testing.T) {
			// rules(siblings(//foo:*)) can be evaluated
			// using the definitions stored in the package.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectPackage(e, "@@main+//foo", ruleTarget("x"), sourceFileTarget("y"))

			labels, err := computeQueryExpansion(e, "rules(siblings(@@main+//foo:*))")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//foo:x"}, labels)
		})

		for name, query := range map[string]string{
			"AllTargets":  "rules(siblings(@@main+//foo:*), @@rules+//:defs.bzl%my_rule)",
			"RuleTargets": "rules(rules(siblings(@@main+//foo:*)), @@rules+//:defs.bzl%my_rule)",
		} {
			t.Run("RulesOfIdentifierWithoutLoading"+name, func(t *testing.T) {
				// The same holds if a rule identifier is
				// provided.
				e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
				e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
				e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
				e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
				expectPackage(e, "@@main+//foo", ruleTarget("x"), otherRuleTarget("y"), sourceFileTarget("z"))

				labels, err := computeQueryExpansion(e, query)
				require.NoError(t, err)
				require.Equal(t, []string{"@@main+//foo:x"}, labels)
			})
		}

		t.Run("RulesOfIdentifierOfPackages", func(t *testing.T) {
			// packages() may yield labels of targets that
			// don't exist, which should be reported.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectPackage(e, "@@main+//foo", ruleTarget("x"))
			expectTargetDefinitions(e.EXPECT())

			_, err := computeQueryExpansion(e, "rules(packages(siblings(@@main+//foo:*)), @@rules+//:defs.bzl%my_rule)")
			require.ErrorContains(t, err, "target \"@@main+//foo\" does not exist")
		})

		t.Run("Tests", func(t *testing.T) {
			// tests() can't be evaluated in memory, as test
			// suites may refer to tests in other packages.
			// The results of its operand should be
			// requested separately.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			x := (&model_starlark_pb.TargetBuilder{}).
				SetName("x").
				SetDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
					SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
						SetRuleIdentifier("@@rules+//:defs.bzl%my_rule").
						SetTest((&model_starlark_pb.RuleTarget_TestBuilder{}).Build()).Build()).Build())
			y := sourceFileTarget("y")
			expectQueryExpansion(e, "siblings(@@main+//foo:*)", newQueryExpansionValue("@@main+//foo:x", "@@main+//foo:y"))
			targetDefinitions := expectTargetDefinitions(e.EXPECT())
			targetDefinitions.addTarget("@@main+//foo", x)
			targetDefinitions.addTarget("@@main+//foo", y)

			labels, err := computeQueryExpansion(e, "tests(siblings(@@main+//foo:*))")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//foo:x"}, labels)
		})

		t.Run("Packages", func(t *testing.T) {
			// Targets don't need to be loaded to compute
			// the labels of their packages.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectPackage(e, "@@main+//foo", ruleTarget("x"), sourceFileTarget("y"))

			labels, err := computeQueryExpansion(e, "packages(siblings(@@main+//foo:*))")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//foo"}, labels)
		})

		t.Run("MissingPackage", func(t *testing.T) {
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			e.EXPECT().GetPackageTargetsValue(
				eqKey((&model_analysis_pb.PackageTargets_KeyBuilder{}).SetPackage("@@main+//foo")),
			).Return(model_core.Message[model_analysis_pb.PackageTargets_ValueView, model_core.CreatedObjectTree]{})

			_, err := computeQueryExpansion(e, "rules(siblings(@@main+//foo:*))")
			require.ErrorIs(t, err, evaluation.ErrMissingDependency)
		})

		t.Run("SiblingsUsedTwice", func(t *testing.T) {
			// Queries that use siblings() multiple times
			// can't be evaluated as a single package.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectQueryExpansion(e, "siblings(@@main+//foo:*)", newQueryExpansionValue("@@main+//foo:x"))
			expectQueryExpansion(e, "siblings(@@main+//bar:*)", newQueryExpansionValue("@@main+//bar:y"))

			labels, err := computeQueryExpansion(e, "siblings(@@main+//foo:*) + siblings(@@main+//bar:*)")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//bar:y", "@@main+//foo:x"}, labels)
		})
	})

	t.Run("Siblings", func(t *testing.T) {
		t.Run("Wildcards", func(t *testing.T) {
			// If the operand only contains target patterns
			// matching all targets in a package, the
			// packages should be read directly, without
			// expanding the target patterns. This is
			// correct even if a package contains a target
			// named "*", which "@@main+//a:*" would match
			// exclusively.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectPackage(e, "@@main+//a", ruleTarget("*"), sourceFileTarget("x"))
			expectPackage(e, "@@main+//b", ruleTarget("y"))

			labels, err := computeQueryExpansion(e, "siblings(set(@@main+//a:* @@main+//b:all-targets))")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//a:*", "@@main+//a:x", "@@main+//b:y"}, labels)
		})

		t.Run("OtherTargetPatterns", func(t *testing.T) {
			// "@@main+//a:all" yields no targets if a
			// package only contains file targets, meaning
			// it needs to be expanded.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectQueryExpansion(e, "@@main+//a:all", newQueryExpansionValue("@@main+//a:y"))
			expectPackage(e, "@@main+//a", sourceFileTarget("x"), ruleTarget("y"))

			labels, err := computeQueryExpansion(e, "siblings(@@main+//a:all)")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//a:x", "@@main+//a:y"}, labels)
		})
	})

	t.Run("Rules", func(t *testing.T) {
		// Rule targets and targets that behave like rules should
		// be matched. File targets and package groups should not.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		targetDefinitions := expectTargetDefinitions(e.EXPECT())
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//:*", newQueryExpansionValue("@@main+//:a", "@@main+//:b", "@@main+//:c", "@@main+//:d", "@@main+//:e"))
		expectTarget := func(l string, definition *model_starlark_pb.Target_DefinitionBuilder) {
			targetDefinitions.addValue(l, model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
				SetDefinition(definition.Build())))
		}
		expectTarget("@@main+//:a", ruleTargetDefinition())
		expectTarget("@@main+//:b", (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetAlias((&model_starlark_pb.AliasBuilder{}).Build()))
		expectTarget("@@main+//:c", (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetLabelSetting((&model_starlark_pb.LabelSettingBuilder{}).Build()))
		expectTarget("@@main+//:d", sourceFileTargetDefinition())
		expectTarget("@@main+//:e", (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetPackageGroup((&model_starlark_pb.PackageGroupBuilder{}).Build()))

		labels, err := computeQueryExpansion(e, "rules(@@main+//:*)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:a", "@@main+//:b", "@@main+//:c"}, labels)
	})

	t.Run("RulesOfIdentifier", func(t *testing.T) {
		// If a rule identifier is provided, only instances of
		// that exact rule should be matched. Aliases should not
		// be followed.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		targetDefinitions := expectTargetDefinitions(e.EXPECT())
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "set(@@main+//:a @@main+//:b @@main+//:c @@main+//:d)", newQueryExpansionValue("@@main+//:a", "@@main+//:b", "@@main+//:c", "@@main+//:d"))
		expectTarget := func(l string, definition *model_starlark_pb.Target_DefinitionBuilder) {
			targetDefinitions.addValue(l, model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
				SetDefinition(definition.Build())))
		}
		expectTarget("@@main+//:a", ruleTargetDefinition())
		expectTarget("@@main+//:b", (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
				SetRuleIdentifier("@@rules+//:defs.bzl%other_rule").Build()))
		expectTarget("@@main+//:c", (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetAlias((&model_starlark_pb.AliasBuilder{}).Build()))
		expectTarget("@@main+//:d", sourceFileTargetDefinition())

		labels, err := computeQueryExpansion(e, "rules(set(@@main+//:a @@main+//:b @@main+//:c @@main+//:d), @@rules+//:defs.bzl%my_rule)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:a"}, labels)
	})

	t.Run("RulesOfIdentifierInPackage", func(t *testing.T) {
		// If the operand is a target pattern that matches a
		// single package, the definitions stored in the package
		// should be used, instead of loading the targets
		// individually.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectPackage(e, "@@main+//foo", ruleTarget("a"), otherRuleTarget("b"), ruleTarget("c"), sourceFileTarget("d"))
		// If a package contains an actual target named "all",
		// only that target should be considered.
		expectPackage(e, "@@main+//bar", ruleTarget("a"), ruleTarget("all"))
		expectPackage(e, "@@main+//baz", ruleTarget("a"), otherRuleTarget("all"))

		labels, err := computeQueryExpansion(e, "rules(@@main+//foo:all, @@rules+//:defs.bzl%my_rule)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//foo:a", "@@main+//foo:c"}, labels)

		labels, err = computeQueryExpansion(e, "rules(@@main+//bar:all, @@rules+//:defs.bzl%my_rule)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//bar:all"}, labels)

		labels, err = computeQueryExpansion(e, "rules(@@main+//baz:all, @@rules+//:defs.bzl%my_rule)")
		require.NoError(t, err)
		require.Empty(t, labels)
	})

	t.Run("NotInNormalForm", func(t *testing.T) {
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		_, err := bct.computer.ComputeQueryExpansionValue(ctx, testBuilderView[model_analysis_pb.QueryExpansion_KeyView]((&model_analysis_pb.QueryExpansion_KeyBuilder{}).SetQuery("@@main+//:a union @@main+//:b")), e)
		require.EqualError(t, err, "query is not in normal form, which is \"@@main+//:a + @@main+//:b\"")
	})

	t.Run("SingleTarget", func(t *testing.T) {
		// Single targets are checked for existence.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		targetDefinitions := expectTargetDefinitions(e.EXPECT())
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		targetDefinitions.addValue("@@main+//:b", newSourceFileTargetValue())
		targetDefinitions.addValue("@@main+//:a", newSourceFileTargetValue())

		labels, err := computeQueryExpansion(e, "set(@@main+//:b @@main+//:a)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:a", "@@main+//:b"}, labels)
	})

	t.Run("SetOperation", func(t *testing.T) {
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "set(@@main+//:a @@main+//:b)", newQueryExpansionValue("@@main+//:a", "@@main+//:b"))
		expectQueryExpansion(e, "deps(@@main+//:c)", newQueryExpansionValue("@@main+//:b", "@@main+//:c"))

		labels, err := computeQueryExpansion(e, "set(@@main+//:a @@main+//:b) - deps(@@main+//:c)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:a"}, labels)
	})

	t.Run("Union", func(t *testing.T) {
		// Unions are computed by merging the B-trees of the
		// results of the operands.
		t.Run("Disjoint", func(t *testing.T) {
			// Nodes that don't overlap with the other
			// operand should be copied as is, without
			// loading the objects they reference.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectCaptureObjects(e)
			expectQueryExpansion(e, "@@main+//b/...", newMessage(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.QueryExpansion_ValueBuilder {
				return (&model_analysis_pb.QueryExpansion_ValueBuilder{}).
					SetTargetLabels(protorecord.BuildRepeatedMessage(newTargetLabelsParent(patcher, "@@main+//b:1", "@@main+//b:3", "@@main+//b:1", "@@main+//b:2", "@@main+//b:3").Build(), newTargetLabelsParent(patcher, "@@main+//b/c:1", "@@main+//b/c:2", "@@main+//b/c:1", "@@main+//b/c:2").Build()))
			}))
			expectQueryExpansion(e, "@@main+//a/...", newQueryExpansionValue("@@main+//a:1", "@@main+//a/b:2"))
			expectQueryExpansion(e, "@@main+//d/...", newQueryExpansionValue("@@main+//d:1"))

			value, err := bct.computer.ComputeQueryExpansionValue(ctx, testBuilderView[model_analysis_pb.QueryExpansion_KeyView]((&model_analysis_pb.QueryExpansion_KeyBuilder{}).SetQuery(normalizeCanonicalQuery("@@main+//b/... + @@main+//a/... + @@main+//d/..."))), e)
			require.NoError(t, err)
			labels, parentsSeen := readTargetLabels(t, value)
			require.Equal(t, []string{
				"@@main+//a:1",
				"@@main+//a/b:2",
				"@@main+//b:1",
				"@@main+//b:2",
				"@@main+//b:3",
				"@@main+//b/c:1",
				"@@main+//b/c:2",
				"@@main+//d:1",
			}, labels)
			require.Equal(t, 2, parentsSeen)
		})

		t.Run("Overlapping", func(t *testing.T) {
			// Nodes that overlap with the other operand
			// should be descended into. Labels that are
			// present in both operands should only be
			// returned once.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectCaptureObjects(e)
			expectQueryExpansion(e, "@@main+//a/...", newMessage(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.QueryExpansion_ValueBuilder {
				return (&model_analysis_pb.QueryExpansion_ValueBuilder{}).
					SetTargetLabels(protorecord.BuildRepeatedMessage(newTargetLabelsParent(patcher, "@@main+//a:1", "@@main+//a:5", "@@main+//a:1", "@@main+//a:3", "@@main+//a:5").Build(), newTargetLabelsParent(patcher, "@@main+//a:7", "@@main+//a:9", "@@main+//a:7", "@@main+//a:9").Build()))
			}))
			expectQueryExpansion(e, "@@main+//a:*", newQueryExpansionValue("@@main+//a:2", "@@main+//a:3", "@@main+//a:6"))

			value, err := bct.computer.ComputeQueryExpansionValue(ctx, testBuilderView[model_analysis_pb.QueryExpansion_KeyView]((&model_analysis_pb.QueryExpansion_KeyBuilder{}).SetQuery(normalizeCanonicalQuery("@@main+//a/... + @@main+//a:*"))), e)
			require.NoError(t, err)
			labels, parentsSeen := readTargetLabels(t, value)
			require.Equal(t, []string{
				"@@main+//a:1",
				"@@main+//a:2",
				"@@main+//a:3",
				"@@main+//a:5",
				"@@main+//a:6",
				"@@main+//a:7",
				"@@main+//a:9",
			}, labels)
			// Only the second parent node does not
			// overlap, meaning it can be copied as is.
			require.Equal(t, 1, parentsSeen)
		})

		t.Run("IdenticalParents", func(t *testing.T) {
			// If both operands contain identical parent
			// nodes, they contain the same labels. They
			// should be copied once, without descending
			// into them.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectCaptureObjects(e)
			for _, query := range []string{"@@main+//a/...", "@@main+//a:*"} {
				expectTargetLabels(e, query, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
					return []*model_analysis_pb.TargetLabelListBuilder{
						newTargetLabelsParent(patcher, "@@main+//a:1", "@@main+//a:2", "@@main+//a:1", "@@main+//a:2"),
					}
				})
			}

			value, err := bct.computer.ComputeQueryExpansionValue(ctx, testBuilderView[model_analysis_pb.QueryExpansion_KeyView]((&model_analysis_pb.QueryExpansion_KeyBuilder{}).SetQuery(normalizeCanonicalQuery("@@main+//a/... + @@main+//a:*"))), e)
			require.NoError(t, err)
			labels, parentsSeen := readTargetLabels(t, value)
			require.Equal(t, []string{"@@main+//a:1", "@@main+//a:2"}, labels)
			require.Equal(t, 1, parentsSeen)
		})

		t.Run("IdenticalParentsOverlappingOtherOperand", func(t *testing.T) {
			// If identical parent nodes overlap with a
			// third operand, they should be descended into,
			// so that duplicate labels are removed.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectCaptureObjects(e)
			for _, query := range []string{"@@main+//a/...", "@@main+//a:*"} {
				expectTargetLabels(e, query, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
					return []*model_analysis_pb.TargetLabelListBuilder{
						newTargetLabelsParent(patcher, "@@main+//a:1", "@@main+//a:3", "@@main+//a:1", "@@main+//a:3"),
					}
				})
			}
			expectQueryExpansion(e, "@@main+//a:all", newQueryExpansionValue("@@main+//a:2", "@@main+//a:3"))

			value, err := bct.computer.ComputeQueryExpansionValue(ctx, testBuilderView[model_analysis_pb.QueryExpansion_KeyView]((&model_analysis_pb.QueryExpansion_KeyBuilder{}).SetQuery(normalizeCanonicalQuery("@@main+//a/... + @@main+//a:* + @@main+//a:all"))), e)
			require.NoError(t, err)
			labels, parentsSeen := readTargetLabels(t, value)
			require.Equal(t, []string{"@@main+//a:1", "@@main+//a:2", "@@main+//a:3"}, labels)
			require.Equal(t, 0, parentsSeen)
		})

		t.Run("ParentWithoutRange", func(t *testing.T) {
			// Parent nodes that lack the range of labels
			// they contain should be rejected.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectQueryExpansion(e, "@@main+//a/...", newMessage(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.QueryExpansion_ValueBuilder {
				return (&model_analysis_pb.QueryExpansion_ValueBuilder{}).
					SetTargetLabels(protorecord.BuildRepeatedMessage(newTargetLabelsParent(patcher, "", "", "@@main+//a:1", "@@main+//a:2").Build()))
			}))
			expectQueryExpansion(e, "@@main+//a:*", newQueryExpansionValue("@@main+//a:1"))

			_, err := bct.computer.ComputeQueryExpansionValue(ctx, testBuilderView[model_analysis_pb.QueryExpansion_KeyView]((&model_analysis_pb.QueryExpansion_KeyBuilder{}).SetQuery(normalizeCanonicalQuery("@@main+//a/... + @@main+//a:*"))), e)
			require.ErrorContains(t, err, "invalid first label \"\": ")
		})
	})

	// Parent nodes that reference an object containing an invalid
	// label. These can be used to assert that set operations don't
	// descend into nodes, as doing so causes them to fail. The
	// invalid label is derived from the range, so that parent nodes
	// with different ranges reference different objects.
	newUnloadableTargetLabelsParent := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree], firstLabel, lastLabel string) *model_analysis_pb.TargetLabelListBuilder {
		return newTargetLabelsParent(patcher, firstLabel, lastLabel, "invalid "+firstLabel)
	}
	computeSetOperation := func(t *testing.T, e *MockQueryExpansionEnvironmentForTesting, query string) ([]string, int) {
		value, err := bct.computer.ComputeQueryExpansionValue(ctx, testBuilderView[model_analysis_pb.QueryExpansion_KeyView]((&model_analysis_pb.QueryExpansion_KeyBuilder{}).SetQuery(normalizeCanonicalQuery(query))), e)
		require.NoError(t, err)
		return readTargetLabels(t, value)
	}

	t.Run("Intersect", func(t *testing.T) {
		// Intersections are computed by merging the B-trees of
		// the results of the operands.
		t.Run("Disjoint", func(t *testing.T) {
			// Nodes that don't overlap with the other
			// operand should be skipped, without loading
			// the objects they reference.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectCaptureObjects(e)
			expectTargetLabels(e, "@@main+//a/...", func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
				return []*model_analysis_pb.TargetLabelListBuilder{
					newUnloadableTargetLabelsParent(patcher, "@@main+//a:1", "@@main+//a:3"),
					leafTargetLabel("@@main+//c:1"),
				}
			})
			expectTargetLabels(e, "@@main+//b/...", func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
				return []*model_analysis_pb.TargetLabelListBuilder{
					newUnloadableTargetLabelsParent(patcher, "@@main+//b:1", "@@main+//b:2"),
					leafTargetLabel("@@main+//c:1"),
					newUnloadableTargetLabelsParent(patcher, "@@main+//d:1", "@@main+//d:2"),
				}
			})

			labels, parentsSeen := computeSetOperation(t, e, "@@main+//a/... ^ @@main+//b/...")
			require.Equal(t, []string{"@@main+//c:1"}, labels)
			require.Equal(t, 0, parentsSeen)
		})

		t.Run("Overlapping", func(t *testing.T) {
			// Nodes that overlap with the other operand
			// should be descended into.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectCaptureObjects(e)
			expectTargetLabels(e, "@@main+//a/...", func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
				return []*model_analysis_pb.TargetLabelListBuilder{
					newTargetLabelsParent(patcher, "@@main+//a:1", "@@main+//a:5", "@@main+//a:1", "@@main+//a:3", "@@main+//a:5"),
					newUnloadableTargetLabelsParent(patcher, "@@main+//a:7", "@@main+//a:9"),
				}
			})
			expectQueryExpansion(e, "@@main+//a:*", newQueryExpansionValue("@@main+//a:2", "@@main+//a:3", "@@main+//a:5", "@@main+//a:6"))

			labels, parentsSeen := computeSetOperation(t, e, "@@main+//a/... ^ @@main+//a:*")
			require.Equal(t, []string{"@@main+//a:3", "@@main+//a:5"}, labels)
			require.Equal(t, 0, parentsSeen)
		})

		t.Run("IdenticalParents", func(t *testing.T) {
			// Identical parent nodes should be copied as
			// is.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectCaptureObjects(e)
			expectTargetLabels(e, "@@main+//a/...", func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
				return []*model_analysis_pb.TargetLabelListBuilder{
					newTargetLabelsParent(patcher, "@@main+//a:1", "@@main+//a:2", "@@main+//a:1", "@@main+//a:2"),
					leafTargetLabel("@@main+//a:3"),
				}
			})
			expectTargetLabels(e, "@@main+//a:*", func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
				return []*model_analysis_pb.TargetLabelListBuilder{
					newTargetLabelsParent(patcher, "@@main+//a:1", "@@main+//a:2", "@@main+//a:1", "@@main+//a:2"),
				}
			})

			labels, parentsSeen := computeSetOperation(t, e, "@@main+//a/... ^ @@main+//a:*")
			require.Equal(t, []string{"@@main+//a:1", "@@main+//a:2"}, labels)
			require.Equal(t, 1, parentsSeen)
		})
	})

	t.Run("Except", func(t *testing.T) {
		// Differences are computed by merging the B-trees of
		// the results of the operands.
		t.Run("Disjoint", func(t *testing.T) {
			// Nodes of the left operand that don't overlap
			// with the right operand should be copied as
			// is. Nodes of the right operand that don't
			// overlap with the left operand should be
			// skipped. In both cases the objects they
			// reference should not be loaded.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectCaptureObjects(e)
			expectTargetLabels(e, "@@main+//a/...", func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
				return []*model_analysis_pb.TargetLabelListBuilder{
					newTargetLabelsParent(patcher, "@@main+//a:1", "@@main+//a:3", "@@main+//a:1", "@@main+//a:2", "@@main+//a:3"),
					newTargetLabelsParent(patcher, "@@main+//c:1", "@@main+//c:2", "@@main+//c:1", "@@main+//c:2"),
				}
			})
			expectTargetLabels(e, "deps(@@main+//b)", func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
				return []*model_analysis_pb.TargetLabelListBuilder{
					newUnloadableTargetLabelsParent(patcher, "@@main+//b:1", "@@main+//b:2"),
					newUnloadableTargetLabelsParent(patcher, "@@main+//d:1", "@@main+//d:2"),
				}
			})

			labels, parentsSeen := computeSetOperation(t, e, "@@main+//a/... - deps(@@main+//b)")
			require.Equal(t, []string{
				"@@main+//a:1",
				"@@main+//a:2",
				"@@main+//a:3",
				"@@main+//c:1",
				"@@main+//c:2",
			}, labels)
			require.Equal(t, 2, parentsSeen)
		})

		t.Run("Overlapping", func(t *testing.T) {
			// Nodes that overlap with the other operand
			// should be descended into.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectCaptureObjects(e)
			expectTargetLabels(e, "@@main+//a/...", func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
				return []*model_analysis_pb.TargetLabelListBuilder{
					newTargetLabelsParent(patcher, "@@main+//a:1", "@@main+//a:5", "@@main+//a:1", "@@main+//a:3", "@@main+//a:5"),
					newTargetLabelsParent(patcher, "@@main+//a:7", "@@main+//a:9", "@@main+//a:7", "@@main+//a:9"),
				}
			})
			expectQueryExpansion(e, "@@main+//a:*", newQueryExpansionValue("@@main+//a:3", "@@main+//a:6"))

			labels, parentsSeen := computeSetOperation(t, e, "@@main+//a/... - @@main+//a:*")
			require.Equal(t, []string{"@@main+//a:1", "@@main+//a:5", "@@main+//a:7", "@@main+//a:9"}, labels)
			// Only the second parent node does not
			// overlap, meaning it can be copied as is.
			require.Equal(t, 1, parentsSeen)
		})

		t.Run("IdenticalParents", func(t *testing.T) {
			// Identical parent nodes should be skipped,
			// without loading the objects they reference.
			// This allows excluding the results of
			// subpackages from queries against recursive
			// target patterns cheaply, as the B-trees share
			// these nodes.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectCaptureObjects(e)
			expectTargetLabels(e, "kind(rule, @@main+//a/...)", func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
				return []*model_analysis_pb.TargetLabelListBuilder{
					leafTargetLabel("@@main+//a:1"),
					newUnloadableTargetLabelsParent(patcher, "@@main+//a/b:1", "@@main+//a/b:2"),
				}
			})
			expectTargetLabels(e, "kind(rule, @@main+//a/b/...)", func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
				return []*model_analysis_pb.TargetLabelListBuilder{
					newUnloadableTargetLabelsParent(patcher, "@@main+//a/b:1", "@@main+//a/b:2"),
				}
			})

			labels, parentsSeen := computeSetOperation(t, e, "kind(rule, @@main+//a/...) - kind(rule, @@main+//a/b/...)")
			require.Equal(t, []string{"@@main+//a:1"}, labels)
			require.Equal(t, 0, parentsSeen)
		})
	})

	t.Run("ExcludedDirectories", func(t *testing.T) {
		// Subtracting recursive target patterns from queries
		// that can be evaluated for each package separately
		// should cause the corresponding directories to be
		// skipped, as opposed to being traversed.
		expectPackagesAtAndBelow := func(e *MockQueryExpansionEnvironmentForTesting, basePackage string, packageAtBasePackage bool, packagesBelowBasePackage ...string) {
			e.EXPECT().GetPackagesAtAndBelowValue(
				eqKey((&model_analysis_pb.PackagesAtAndBelow_KeyBuilder{}).SetBasePackage(basePackage).SetPattern(allPackagesPattern)),
			).Return(testMessageBuilderView[model_analysis_pb.PackagesAtAndBelow_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](setTestPathNodes((&model_analysis_pb.PackagesAtAndBelow_ValueBuilder{}).
				SetPackageAtBasePackage(packageAtBasePackage), packagesBelowBasePackage, (*model_analysis_pb.PackagesAtAndBelow_ValueBuilder).SetPackagesBelowBasePackage))))
		}

		t.Run("Subpackage", func(t *testing.T) {
			// Subpackages in the excluded directory should
			// not be requested. Other subpackages should be
			// requested using the original query, so that
			// their results can be shared.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectPackagesAtAndBelow(e, "@@main+", true, "a", "b", "c/d")
			expectQueryExpansion(e, "rules(siblings(@@main+//:*))", newQueryExpansionValue("@@main+//:x"))
			expectQueryExpansion(e, "@@main+//a/...", newQueryExpansionValue("@@main+//a:x"))
			expectQueryExpansion(e, "@@main+//c/d/...", newQueryExpansionValue("@@main+//c/d:x"))

			labels, err := computeQueryExpansion(e, "@@main+//... - @@main+//b/...")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//:x", "@@main+//a:x", "@@main+//c/d:x"}, labels)
		})

		t.Run("NestedDirectory", func(t *testing.T) {
			// Subpackages containing an excluded directory
			// should be requested with the exclusion
			// applied. Exclusions that are contained in
			// other exclusions should be omitted, and
			// exclusions should be sorted.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectPackagesAtAndBelow(e, "@@main+", false, "a", "b", "c")
			expectQueryExpansion(e, "@@main+//a/... - @@main+//a/x/... - @@main+//a/y/...", newQueryExpansionValue("@@main+//a:x"))
			expectQueryExpansion(e, "@@main+//b/...", newQueryExpansionValue("@@main+//b:x"))

			labels, err := computeQueryExpansion(e, "@@main+//... - set(@@main+//c/... @@main+//a/y/...) - (@@main+//a/x/... + @@main+//a/x/z/...)")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//a:x", "@@main+//b:x"}, labels)
		})

		t.Run("TagFilters", func(t *testing.T) {
			// Exclusions should also work for queries
			// created by NewQueryFromTargetPatternArguments().
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectPackagesAtAndBelow(e, "@@main+", false, "a", "b")
			expectQueryExpansion(e, normalizeCanonicalQuery("tag(x, @@main+//a/...) - tag(manual, @@main+//a/...)"), newQueryExpansionValue("@@main+//a:x"))

			labels, err := computeQueryExpansion(e, "tag(x, @@main+//...) - tag(manual, @@main+//...) - @@main+//b/...")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//a:x"}, labels)
		})

		t.Run("BaseExcluded", func(t *testing.T) {
			// If the base package is excluded, nothing
			// needs to be evaluated.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			for _, query := range []string{
				"@@main+//... - @@main+//...",
				"@@main+//...:* - @@main+//...:*",
				"tag(x, @@main+//a/...) - @@main+//...",
			} {
				labels, err := computeQueryExpansion(e, query)
				require.NoError(t, err)
				require.Empty(t, labels, query)
			}
		})

		t.Run("Unrelated", func(t *testing.T) {
			// Exclusions that are not below the base
			// package have no effect.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectQueryExpansion(e, "@@main+//a/...", newQueryExpansionValue("@@main+//a:x"))

			labels, err := computeQueryExpansion(e, "@@main+//a/... - @@main+//b/... - @@other+//a/...")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//a:x"}, labels)
		})

		t.Run("FileTargetsNotExcluded", func(t *testing.T) {
			// If the query yields file targets while the
			// exclusion does not, directories can't be
			// skipped.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectQueryExpansion(e, "@@main+//...:*", newQueryExpansionValue("@@main+//b:file", "@@main+//b:rule"))
			expectQueryExpansion(e, "@@main+//b/...", newQueryExpansionValue("@@main+//b:rule"))

			labels, err := computeQueryExpansion(e, "@@main+//...:* - @@main+//b/...")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//b:file"}, labels)
		})

		t.Run("Packages", func(t *testing.T) {
			// packages() yields labels that are not
			// necessarily matched by the excluded target
			// patterns.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectQueryExpansion(e, "packages(@@main+//...)", newQueryExpansionValue("@@main+//b"))
			expectQueryExpansion(e, "@@main+//b/...", newQueryExpansionValue("@@main+//b:x"))

			labels, err := computeQueryExpansion(e, "packages(@@main+//...) - @@main+//b/...")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//b"}, labels)
		})
	})

	t.Run("SetOperationsRandomized", func(t *testing.T) {
		// Compare the results of set operations against ones
		// computed using plain sets, for B-trees whose labels
		// are randomly spread across parent nodes. As labels
		// are drawn from a small universe, operands frequently
		// share identical parent nodes.
		random := rand.New(rand.NewPCG(1, 2))
		universe := make([]string, 12)
		for i := range universe {
			universe[i] = fmt.Sprintf("@@main+//a:%02d", i)
		}
		randomTargetLabels := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree], labels []string) []*model_analysis_pb.TargetLabelListBuilder {
			var targetLabels []*model_analysis_pb.TargetLabelListBuilder
			for len(labels) > 0 {
				n := min(len(labels), 1+random.IntN(4))
				if random.IntN(2) == 0 {
					targetLabels = append(targetLabels, newTargetLabelsParent(patcher, labels[0], labels[n-1], labels[:n]...))
				} else {
					for _, l := range labels[:n] {
						targetLabels = append(targetLabels, leafTargetLabel(l))
					}
				}
				labels = labels[n:]
			}
			return targetLabels
		}
		for range 500 {
			var left, right []string
			leftSet, rightSet := map[string]bool{}, map[string]bool{}
			for _, l := range universe {
				if random.IntN(3) > 0 {
					left = append(left, l)
					leftSet[l] = true
				}
				if random.IntN(3) > 0 {
					right = append(right, l)
					rightSet[l] = true
				}
			}
			for _, operator := range []string{"+", "^", "-"} {
				e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
				e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
				e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
				e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
				expectCaptureObjects(e)
				expectTargetLabels(e, "@@main+//a/...", func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
					return randomTargetLabels(patcher, left)
				})
				expectTargetLabels(e, "@@main+//a:*", func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
					return randomTargetLabels(patcher, right)
				})

				expectedLabels := []string{}
				for _, l := range universe {
					if (operator == "+" && (leftSet[l] || rightSet[l])) ||
						(operator == "^" && leftSet[l] && rightSet[l]) ||
						(operator == "-" && leftSet[l] && !rightSet[l]) {
						expectedLabels = append(expectedLabels, l)
					}
				}
				labels, _ := computeSetOperation(t, e, "@@main+//a/... "+operator+" @@main+//a:*")
				if labels == nil {
					labels = []string{}
				}
				require.Equal(t, expectedLabels, labels, "%v %s %v", left, operator, right)
			}
		}
	})

	t.Run("MissingOperands", func(t *testing.T) {
		// Both operands should be requested, even if the first
		// one is not available yet.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "deps(@@main+//:a)", model_core.Message[*model_analysis_pb.QueryExpansion_ValueBuilder, model_core.CreatedObjectTree]{})
		expectQueryExpansion(e, "deps(@@main+//:b)", newQueryExpansionValue("@@main+//:b"))

		_, err := computeQueryExpansion(e, "deps(@@main+//:a) ^ deps(@@main+//:b)")
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("Deps", func(t *testing.T) {
		// With a maximum depth of two, the dependencies of the
		// targets at depth two should not be requested.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//:a", newQueryExpansionValue("@@main+//:a"))
		expectDirectDependencies(e, map[string][]string{
			"@@main+//:a": {"@@main+//:b"},
			"@@main+//:b": {"@@main+//:a", "@@main+//:c"},
		})

		labels, err := computeQueryExpansion(e, "deps(@@main+//:a, 2)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:a", "@@main+//:b", "@@main+//:c"}, labels)
	})

	t.Run("ReverseDeps", func(t *testing.T) {
		// Within the universe, :a depends on :b, which depends
		// on :c. :x depends on nothing.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//...", newQueryExpansionValue("@@main+//:a", "@@main+//:x")).Times(2)
		expectQueryExpansion(e, "@@main+//:c", newQueryExpansionValue("@@main+//:c")).Times(2)
		expectDirectDependencies(e, map[string][]string{
			"@@main+//:a": {"@@main+//:b"},
			"@@main+//:b": {"@@main+//:c"},
			"@@main+//:c": {},
			"@@main+//:x": {},
		})

		labels, err := computeQueryExpansion(e, "rdeps(@@main+//..., @@main+//:c)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:a", "@@main+//:b", "@@main+//:c"}, labels)

		labels, err = computeQueryExpansion(e, "rdeps(@@main+//..., @@main+//:c, 1)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:b", "@@main+//:c"}, labels)
	})

	t.Run("DepsAcrossPackages", func(t *testing.T) {
		// The dependencies of the targets at the same depth
		// should be obtained by requesting the tables of all of
		// their packages at once.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "set(@@main+//p:a @@main+//q:b)", newQueryExpansionValue("@@main+//p:a", "@@main+//q:b"))
		expectDirectDependencies(e, map[string][]string{
			"@@main+//p:a": {"@@main+//q:b"},
		})
		e.EXPECT().GetPackageDependenciesValue(
			eqKey((&model_analysis_pb.PackageDependencies_KeyBuilder{}).SetPackage("@@main+//q")),
		).Return(model_core.Message[model_analysis_pb.PackageDependencies_ValueView, model_core.CreatedObjectTree]{})

		_, err := computeQueryExpansion(e, "deps(set(@@main+//p:a @@main+//q:b))")
		require.ErrorIs(t, err, evaluation.ErrMissingDependency)
	})

	t.Run("DepsTargetDoesNotExist", func(t *testing.T) {
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//:a", newQueryExpansionValue("@@main+//:a"))
		expectDirectDependencies(e, map[string][]string{
			"@@main+//:a": {"@@main+//:b"},
		})
		// The package is consulted for a macro instance whose
		// namespace contains the target. It has none.
		e.EXPECT().GetPackageValue(
			eqKey((&model_analysis_pb.Package_KeyBuilder{}).SetLabel("@@main+")),
		).Return(testMessageBuilderView[model_analysis_pb.Package_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](&model_analysis_pb.Package_ValueBuilder{})))

		_, err := computeQueryExpansion(e, "deps(@@main+//:a)")
		require.EqualError(t, err, "target \"@@main+//:b\" does not exist")
	})

	t.Run("DepsCycle", func(t *testing.T) {
		// Like Bazel, cycles between targets are tolerated.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//:a", newQueryExpansionValue("@@main+//:a")).AnyTimes()
		expectQueryExpansion(e, "@@main+//...", newQueryExpansionValue("@@main+//:a", "@@main+//:x")).AnyTimes()
		expectDirectDependencies(e, map[string][]string{
			"@@main+//:a":  {"@@main+//:b"},
			"@@main+//:b":  {"@@main+//:a", "@@main+//p:c"},
			"@@main+//p:c": {"@@main+//:b", "@@main+//p:c"},
			"@@main+//:x":  {"@@main+//p:c"},
		})

		labels, err := computeQueryExpansion(e, "deps(@@main+//:a)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:a", "@@main+//:b", "@@main+//p:c"}, labels)

		labels, err = computeQueryExpansion(e, "rdeps(@@main+//..., @@main+//:a)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:a", "@@main+//:b", "@@main+//:x", "@@main+//p:c"}, labels)
	})

	t.Run("DepsImplicit", func(t *testing.T) {
		// Implicit dependencies are only followed if requested.
		// Labels that can't be made canonical only cause the
		// query to fail if they are followed.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		e.EXPECT().GetQueryExpansionValue(gomock.Any()).Return(testMessageBuilderView[model_analysis_pb.QueryExpansion_ValueView](newQueryExpansionValue("@@main+//:a"))).AnyTimes()
		expectPackageDependencies(e, map[string]*model_analysis_pb.TargetDependenciesBuilder{
			"@@main+//:a": setTestMessages(
				setTestMessages(&model_analysis_pb.TargetDependenciesBuilder{}, newTargetLabels("@@main+//:b"), (*model_analysis_pb.TargetDependenciesBuilder).SetExplicitDependencies),
				newTargetLabels("@@main+//:c"),
				(*model_analysis_pb.TargetDependenciesBuilder).SetImplicitDependencies,
			),
			"@@main+//:b": (&model_analysis_pb.TargetDependenciesBuilder{}).
				SetUnresolvedImplicitDependencies(protorecord.BuildRepeatedString("@@[unknown repo 'foo' requested from @@main+]//:x")),
			"@@main+//:c": (&model_analysis_pb.TargetDependenciesBuilder{}).
				SetUnresolvedExplicitDependencies(protorecord.BuildRepeatedString("@@[unknown repo 'bar' requested from @@main+]//:y")),
		})
		computeWithImplicitDeps := func(query string, includeImplicitDeps bool) ([]string, error) {
			value, err := bct.computer.ComputeQueryExpansionValue(ctx, testBuilderView[model_analysis_pb.QueryExpansion_KeyView]((&model_analysis_pb.QueryExpansion_KeyBuilder{}).
				SetQuery(normalizeCanonicalQuery(query)).
				SetIncludeImplicitDeps(includeImplicitDeps)), e)
			if err != nil {
				return nil, err
			}
			return getTargetLabels(t, testBuilderView[model_analysis_pb.QueryExpansion_ValueView](value.Message).GetTargetLabels()), nil
		}

		labels, err := computeWithImplicitDeps("deps(@@main+//:a)", false)
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:a", "@@main+//:b"}, labels)

		_, err = computeWithImplicitDeps("deps(@@main+//:a)", true)
		require.EqualError(t, err, "failed to obtain direct dependencies of target \"@@main+//:b\": invalid label \"@@[unknown repo 'foo' requested from @@main+]//:x\": unknown repo 'foo' requested from @@main+")

		labels, err = computeWithImplicitDeps("deps(@@main+//:a, 1)", true)
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:a", "@@main+//:b", "@@main+//:c"}, labels)
	})

	t.Run("DepsUnresolvedButCanonical", func(t *testing.T) {
		// Labels are only stored as unresolved if they cannot
		// be converted to canonical labels. Values violating
		// this are rejected.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//:a", newQueryExpansionValue("@@main+//:a"))
		expectPackageDependencies(e, map[string]*model_analysis_pb.TargetDependenciesBuilder{
			"@@main+//:a": (&model_analysis_pb.TargetDependenciesBuilder{}).
				SetUnresolvedExplicitDependencies(protorecord.BuildRepeatedString("@@main+//:b")),
		})

		_, err := computeQueryExpansion(e, "deps(@@main+//:a)")
		require.EqualError(t, err, "failed to obtain direct dependencies of target \"@@main+//:a\": label \"@@main+//:b\" is stored as unresolved, even though it is canonical")
	})

	t.Run("DepsMacroInstance", func(t *testing.T) {
		// Targets declared by a macro instance are looked up
		// along the same path as lookupTargetDefinitionInPackage()
		// does. The macro instance is only expanded if a query
		// reaches a target in its namespace that the package
		// does not declare itself, meaning that a macro
		// implementation that fails only affects such queries.
		// The mock fails if values for the macro instance are
		// requested while they are not expected.
		newEnvironment := func(t *testing.T) *MockQueryExpansionEnvironmentForTesting {
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			e.EXPECT().GetQueryExpansionValue(gomock.Any()).DoAndReturn(func(key *model_analysis_pb.QueryExpansion_KeyBuilder) model_core.Message[model_analysis_pb.QueryExpansion_ValueView, model_core.CreatedObjectTree] {
				return testMessageBuilderView[model_analysis_pb.QueryExpansion_ValueView](newQueryExpansionValue(testBuilderView[model_analysis_pb.QueryExpansion_KeyView](key).GetQuery()))
			}).AnyTimes()
			// The package declares :a, :b and :c, and macro
			// instance "m", whose namespace contains :m_x.
			expectDirectDependencies(e, map[string][]string{
				"@@main+//p:a": {"@@main+//p:b"},
				"@@main+//p:b": {},
				"@@main+//p:c": {"@@main+//p:m_x"},
			})
			d := newDeclarations(newSourceFileTargetDeclaration("a"), newSourceFileTargetDeclaration("b"), newSourceFileTargetDeclaration("c")).withMacroExpansionContexts("m")
			e.EXPECT().GetPackageValue(
				eqKey((&model_analysis_pb.Package_KeyBuilder{}).SetLabel("@@main+//p")),
			).Return(testMessageBuilderView[model_analysis_pb.Package_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](setTestMessages(setTestMessages(&model_analysis_pb.Package_ValueBuilder{}, d.targets, (*model_analysis_pb.Package_ValueBuilder).SetTargets), d.macroExpansionContexts, (*model_analysis_pb.Package_ValueBuilder).SetMacroExpansionContexts)))).AnyTimes()
			return e
		}
		macroInstanceKey := (&model_analysis_pb.PackageDependencies_KeyBuilder{}).
			SetPackage("@@main+//p").
			SetMacroInstanceName(protorecord.BuildRepeatedString("m"))

		t.Run("NotReached", func(t *testing.T) {
			e := newEnvironment(t)
			labels, err := computeQueryExpansion(e, "deps(@@main+//p:a)")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//p:a", "@@main+//p:b"}, labels)
		})

		t.Run("Failing", func(t *testing.T) {
			// The evaluator yields no value for a key whose
			// computation failed, and reports its error.
			e := newEnvironment(t)
			e.EXPECT().GetPackageDependenciesValue(eqKey(macroInstanceKey)).
				Return(model_core.Message[model_analysis_pb.PackageDependencies_ValueView, model_core.CreatedObjectTree]{})
			_, err := computeQueryExpansion(e, "deps(@@main+//p:c)")
			require.ErrorIs(t, err, evaluation.ErrMissingDependency)
		})

		t.Run("Success", func(t *testing.T) {
			// :m_x depends on :m_n_y, which is declared by
			// macro instance "_n", nested in "m".
			e := newEnvironment(t)
			expectTable := func(macroInstanceName []string, targetName string, dependencies ...string) {
				e.EXPECT().GetPackageDependenciesValue(eqKey((&model_analysis_pb.PackageDependencies_KeyBuilder{}).
					SetPackage("@@main+//p").
					SetMacroInstanceName(protorecord.BuildRepeatedString(macroInstanceName...))),
				).Return(testMessageBuilderView[model_analysis_pb.PackageDependencies_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](
					(&model_analysis_pb.PackageDependencies_ValueBuilder{}).SetTargets(protorecord.BuildRepeatedMessage(
						(&model_analysis_pb.TargetDependenciesListBuilder{}).SetLeaf(
							setTestMessages(&model_analysis_pb.TargetDependenciesBuilder{}, newTargetLabels(dependencies...), (*model_analysis_pb.TargetDependenciesBuilder).SetExplicitDependencies).
								SetTargetName(targetName).Build(),
						).Build(),
					)),
				)))
			}
			expectTable([]string{"m"}, "m_x", "@@main+//p:a", "@@main+//p:m_n_y")
			expectTable([]string{"m", "_n"}, "m_n_y")
			d := newDeclarations(newSourceFileTargetDeclaration("m_x")).withMacroExpansionContexts("_n")
			e.EXPECT().GetPackageValue(
				eqKey((&model_analysis_pb.Package_KeyBuilder{}).SetLabel("@@main+//p").SetMacroInstanceName(protorecord.BuildRepeatedString("m"))),
			).Return(testMessageBuilderView[model_analysis_pb.Package_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](setTestMessages(setTestMessages(&model_analysis_pb.Package_ValueBuilder{}, d.targets, (*model_analysis_pb.Package_ValueBuilder).SetTargets), d.macroExpansionContexts, (*model_analysis_pb.Package_ValueBuilder).SetMacroExpansionContexts))))

			labels, err := computeQueryExpansion(e, "deps(@@main+//p:c)")
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//p:a", "@@main+//p:b", "@@main+//p:c", "@@main+//p:m_n_y", "@@main+//p:m_x"}, labels)
		})
	})

	t.Run("DepsMacroInstanceRestarts", func(t *testing.T) {
		// Simulate the evaluator, which restarts the computation
		// once the values it requested are available, and count
		// the restarts. //r:root depends on one target in each of
		// //p0_0 to //p0_<width-1>, which depends on the target in
		// //p1_<i>, and so on, up to a search depth of
		// searchDepth. All of these targets are declared at
		// macroDepth levels of macro nesting.
		countRestarts := func(t *testing.T, width, searchDepth, macroDepth int) int {
			targetName := "x"
			if macroDepth > 0 {
				targetName = "m" + strings.Repeat("_n", macroDepth-1) + "_x"
			}
			packageDependencies := map[string]model_core.Message[*model_analysis_pb.PackageDependencies_ValueBuilder, model_core.CreatedObjectTree]{}
			packages := map[string]model_core.Message[*model_analysis_pb.Package_ValueBuilder, model_core.CreatedObjectTree]{}
			newTable := func(targetName string, dependencies ...string) model_core.Message[*model_analysis_pb.PackageDependencies_ValueBuilder, model_core.CreatedObjectTree] {
				return model_core.NewSimpleMessage[model_core.CreatedObjectTree](
					(&model_analysis_pb.PackageDependencies_ValueBuilder{}).SetTargets(protorecord.BuildRepeatedMessage(
						(&model_analysis_pb.TargetDependenciesListBuilder{}).SetLeaf(
							setTestMessages(&model_analysis_pb.TargetDependenciesBuilder{}, newTargetLabels(dependencies...), (*model_analysis_pb.TargetDependenciesBuilder).SetExplicitDependencies).
								SetTargetName(targetName).Build(),
						).Build(),
					)),
				)
			}
			var rootDependencies []string
			for i := range width {
				rootDependencies = append(rootDependencies, fmt.Sprintf("@@main+//p0_%d:%s", i, targetName))
			}
			packageDependencies["@@main+//r "] = newTable("root", rootDependencies...)
			for depth := range searchDepth {
				for i := range width {
					canonicalPackage := fmt.Sprintf("@@main+//p%d_%d", depth, i)
					var dependencies []string
					if depth+1 < searchDepth {
						dependencies = append(dependencies, fmt.Sprintf("@@main+//p%d_%d:%s", depth+1, i, targetName))
					}
					macroInstanceName := []string{}
					for level := 0; level <= macroDepth; level++ {
						id := canonicalPackage + " " + strings.Join(macroInstanceName, "/")
						d := newDeclarations()
						if level == macroDepth {
							packageDependencies[id] = newTable(targetName, dependencies...)
							d = newDeclarations(newSourceFileTargetDeclaration(targetName))
						} else {
							packageDependencies[id] = model_core.NewSimpleMessage[model_core.CreatedObjectTree](&model_analysis_pb.PackageDependencies_ValueBuilder{})
							if level == 0 {
								d = d.withMacroExpansionContexts("m")
							} else {
								d = d.withMacroExpansionContexts("_n")
							}
						}
						packages[id] = model_core.NewSimpleMessage[model_core.CreatedObjectTree](setTestMessages(setTestMessages(&model_analysis_pb.Package_ValueBuilder{}, d.targets, (*model_analysis_pb.Package_ValueBuilder).SetTargets), d.macroExpansionContexts, (*model_analysis_pb.Package_ValueBuilder).SetMacroExpansionContexts))
						if level == 0 {
							macroInstanceName = append(macroInstanceName, "m")
						} else {
							macroInstanceName = append(macroInstanceName, "_n")
						}
					}
				}
			}

			available := map[string]struct{}{}
			requested := map[string]struct{}{}
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			e.EXPECT().GetQueryExpansionValue(gomock.Any()).DoAndReturn(func(key *model_analysis_pb.QueryExpansion_KeyBuilder) model_core.Message[model_analysis_pb.QueryExpansion_ValueView, model_core.CreatedObjectTree] {
				query := testBuilderView[model_analysis_pb.QueryExpansion_KeyView](key).GetQuery()
				if _, ok := available["QueryExpansion "+query]; !ok {
					requested["QueryExpansion "+query] = struct{}{}
					return model_core.Message[model_analysis_pb.QueryExpansion_ValueView, model_core.CreatedObjectTree]{}
				}
				return testMessageBuilderView[model_analysis_pb.QueryExpansion_ValueView](newQueryExpansionValue(query))
			}).AnyTimes()
			e.EXPECT().GetPackageDependenciesValue(gomock.Any()).DoAndReturn(func(key *model_analysis_pb.PackageDependencies_KeyBuilder) model_core.Message[model_analysis_pb.PackageDependencies_ValueView, model_core.CreatedObjectTree] {
				keyView := testBuilderView[model_analysis_pb.PackageDependencies_KeyView](key)
				id := keyView.GetPackage() + " " + strings.Join(keyView.GetMacroInstanceName().ToSlice(), "/")
				value, ok := packageDependencies[id]
				require.True(t, ok, "Unexpected PackageDependencies key %#v", id)
				if _, ok := available["PackageDependencies "+id]; !ok {
					requested["PackageDependencies "+id] = struct{}{}
					return model_core.Message[model_analysis_pb.PackageDependencies_ValueView, model_core.CreatedObjectTree]{}
				}
				return testMessageBuilderView[model_analysis_pb.PackageDependencies_ValueView](value)
			}).AnyTimes()
			e.EXPECT().GetPackageValue(gomock.Any()).DoAndReturn(func(key *model_analysis_pb.Package_KeyBuilder) model_core.Message[model_analysis_pb.Package_ValueView, model_core.CreatedObjectTree] {
				keyView := testBuilderView[model_analysis_pb.Package_KeyView](key)
				id := keyView.GetLabel() + " " + strings.Join(keyView.GetMacroInstanceName().ToSlice(), "/")
				value, ok := packages[id]
				require.True(t, ok, "Unexpected Package key %#v", id)
				if _, ok := available["Package "+id]; !ok {
					requested["Package "+id] = struct{}{}
					return model_core.Message[model_analysis_pb.Package_ValueView, model_core.CreatedObjectTree]{}
				}
				return testMessageBuilderView[model_analysis_pb.Package_ValueView](value)
			}).AnyTimes()

			for restarts := 0; ; restarts++ {
				labels, err := computeQueryExpansion(e, "deps(@@main+//r:root)")
				if err == nil {
					require.Len(t, labels, 1+width*searchDepth)
					return restarts
				}
				require.ErrorIs(t, err, evaluation.ErrMissingDependency)
				require.NotEmpty(t, requested)
				for id := range requested {
					available[id] = struct{}{}
					// PackageDependencies depends on
					// Package for the same key, meaning
					// that Package is computed as well.
					if packageID, ok := strings.CutPrefix(id, "PackageDependencies "); ok {
						available["Package "+packageID] = struct{}{}
					}
				}
				clear(requested)
			}
		}

		// One restart to obtain the operand of deps(), one for
		// the table of //r:root, and one per depth and level of
		// macro nesting. The number of restarts does not depend
		// on the number of targets at the same depth, as the
		// values for all of them are requested at once.
		for _, width := range []int{1, 4} {
			for _, searchDepth := range []int{1, 3} {
				for _, macroDepth := range []int{0, 1, 2, 3} {
					t.Run(fmt.Sprintf("Width%dSearchDepth%dMacroDepth%d", width, searchDepth, macroDepth), func(t *testing.T) {
						restarts := countRestarts(t, width, searchDepth, macroDepth)
						t.Logf("width=%d searchDepth=%d macroDepth=%d restarts=%d", width, searchDepth, macroDepth, restarts)
						require.Equal(t, 2+searchDepth*(macroDepth+1), restarts)
					})
				}
			}
		}
	})

	t.Run("AllPaths", func(t *testing.T) {
		// :a depends on :c through :b and through :d. :e is
		// reachable from :a, but does not lead to :c. :x
		// depends on :c, but is not reachable from :a.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//:a", newQueryExpansionValue("@@main+//:a")).AnyTimes()
		expectQueryExpansion(e, "@@main+//:c", newQueryExpansionValue("@@main+//:c")).AnyTimes()
		expectQueryExpansion(e, "set(@@main+//:a @@main+//:x)", newQueryExpansionValue("@@main+//:a", "@@main+//:x")).AnyTimes()
		expectDirectDependencies(e, map[string][]string{
			"@@main+//:a": {"@@main+//:b", "@@main+//:d"},
			"@@main+//:b": {"@@main+//:c", "@@main+//:e"},
			"@@main+//:c": {},
			"@@main+//:d": {"@@main+//:c"},
			"@@main+//:e": {},
			"@@main+//:x": {"@@main+//:c"},
		})

		labels, err := computeQueryExpansion(e, "allpaths(@@main+//:a, @@main+//:c)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:a", "@@main+//:b", "@@main+//:c", "@@main+//:d"}, labels)

		// allpaths(s, e) is equal to rdeps(deps(s), e).
		labels, err = computeQueryExpansion(e, "allpaths(set(@@main+//:a @@main+//:x), @@main+//:c)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:a", "@@main+//:b", "@@main+//:c", "@@main+//:d", "@@main+//:x"}, labels)
	})

	t.Run("SomePath", func(t *testing.T) {
		// Both :b and :c lead from :a to :d. The path through
		// :b should be chosen, as ties are broken by label.
		// The path through :x is longer.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		for _, l := range []string{"@@main+//:a", "@@main+//:b", "@@main+//:e"} {
			expectQueryExpansion(e, l, newQueryExpansionValue(l)).AnyTimes()
		}
		expectQueryExpansion(e, "set(@@main+//:a @@main+//:b)", newQueryExpansionValue("@@main+//:a", "@@main+//:b")).AnyTimes()
		expectDirectDependencies(e, map[string][]string{
			"@@main+//:a": {"@@main+//:c", "@@main+//:b", "@@main+//:x"},
			"@@main+//:b": {"@@main+//:d"},
			"@@main+//:c": {"@@main+//:d"},
			"@@main+//:d": {"@@main+//:e"},
			"@@main+//:e": {"@@main+//:a"},
			"@@main+//:x": {"@@main+//:y"},
			"@@main+//:y": {"@@main+//:e"},
		})

		labels, err := computeQueryExpansion(e, "somepath(@@main+//:a, @@main+//:e)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:a", "@@main+//:b", "@@main+//:d", "@@main+//:e"}, labels)

		// A start target that is also an end target is a path
		// of its own.
		labels, err = computeQueryExpansion(e, "somepath(set(@@main+//:a @@main+//:b), @@main+//:b)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:b"}, labels)
	})

	t.Run("SomePathNone", func(t *testing.T) {
		// If no path exists, the result is empty.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//:a", newQueryExpansionValue("@@main+//:a"))
		expectQueryExpansion(e, "@@main+//:x", newQueryExpansionValue("@@main+//:x"))
		expectDirectDependencies(e, map[string][]string{
			"@@main+//:a": {"@@main+//:b"},
			"@@main+//:b": {"@@main+//:a"},
		})

		labels, err := computeQueryExpansion(e, "somepath(@@main+//:a, @@main+//:x)")
		require.NoError(t, err)
		require.Empty(t, labels)
	})

	t.Run("SamePackageDirectReverseDeps", func(t *testing.T) {
		// :a depends on :c explicitly, :b implicitly, :m_x,
		// declared by macro instance "m", explicitly, and package
		// group :g includes package group :h. :d
		// depends on a target in another package, and :e on a
		// repo that does not exist, which should not cause a
		// failure, as it can't refer to a target in this package.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		e.EXPECT().GetQueryExpansionValue(gomock.Any()).DoAndReturn(func(key *model_analysis_pb.QueryExpansion_KeyBuilder) model_core.Message[model_analysis_pb.QueryExpansion_ValueView, model_core.CreatedObjectTree] {
			return testMessageBuilderView[model_analysis_pb.QueryExpansion_ValueView](newQueryExpansionValue(testBuilderView[model_analysis_pb.QueryExpansion_KeyView](key).GetQuery()))
		}).AnyTimes()
		packageGroupTarget := func(name string) *model_starlark_pb.TargetBuilder {
			return (&model_starlark_pb.TargetBuilder{}).
				SetName(name).
				SetDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
					SetPackageGroup((&model_starlark_pb.PackageGroupBuilder{}).Build()).Build())
		}
		expectPackage(e, "@@main+//p", ruleTarget("a"), ruleTarget("b"), ruleTarget("c"), ruleTarget("d"), ruleTarget("e"), packageGroupTarget("g"), packageGroupTarget("h"), ruleTarget("m_x"))
		expectPackageDependencies(e, map[string]*model_analysis_pb.TargetDependenciesBuilder{
			"@@main+//p:a": setTestMessages(&model_analysis_pb.TargetDependenciesBuilder{}, newTargetLabels("@@main+//p:c"), (*model_analysis_pb.TargetDependenciesBuilder).SetExplicitDependencies),
			"@@main+//p:b": setTestMessages(&model_analysis_pb.TargetDependenciesBuilder{}, newTargetLabels("@@main+//p:c"), (*model_analysis_pb.TargetDependenciesBuilder).SetImplicitDependencies),
			"@@main+//p:c": {},
			"@@main+//p:d": setTestMessages(&model_analysis_pb.TargetDependenciesBuilder{}, newTargetLabels("@@main+//q:y"), (*model_analysis_pb.TargetDependenciesBuilder).SetExplicitDependencies),
			"@@main+//p:g": setTestMessages(&model_analysis_pb.TargetDependenciesBuilder{}, newTargetLabels("@@main+//p:h"), (*model_analysis_pb.TargetDependenciesBuilder).SetExplicitDependencies),
			"@@main+//p:h": {},
			"@@main+//p:e": (&model_analysis_pb.TargetDependenciesBuilder{}).
				SetUnresolvedExplicitDependencies(protorecord.BuildRepeatedString("@@[unknown repo 'foo' requested from @@main+]//:x")),
		})
		d := newDeclarations(
			newSourceFileTargetDeclaration("a"),
			newSourceFileTargetDeclaration("b"),
			newSourceFileTargetDeclaration("c"),
			newSourceFileTargetDeclaration("d"),
			newSourceFileTargetDeclaration("e"),
		).withMacroExpansionContexts("m")
		e.EXPECT().GetPackageValue(
			eqKey((&model_analysis_pb.Package_KeyBuilder{}).SetLabel("@@main+//p")),
		).Return(testMessageBuilderView[model_analysis_pb.Package_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](setTestMessages(setTestMessages(&model_analysis_pb.Package_ValueBuilder{}, d.targets, (*model_analysis_pb.Package_ValueBuilder).SetTargets), d.macroExpansionContexts, (*model_analysis_pb.Package_ValueBuilder).SetMacroExpansionContexts)))).AnyTimes()
		e.EXPECT().GetPackageDependenciesValue(eqKey((&model_analysis_pb.PackageDependencies_KeyBuilder{}).
			SetPackage("@@main+//p").
			SetMacroInstanceName(protorecord.BuildRepeatedString("m"))),
		).Return(testMessageBuilderView[model_analysis_pb.PackageDependencies_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](
			(&model_analysis_pb.PackageDependencies_ValueBuilder{}).SetTargets(protorecord.BuildRepeatedMessage(
				(&model_analysis_pb.TargetDependenciesListBuilder{}).SetLeaf(
					setTestMessages(&model_analysis_pb.TargetDependenciesBuilder{}, newTargetLabels("@@main+//p:c"), (*model_analysis_pb.TargetDependenciesBuilder).SetExplicitDependencies).
						SetTargetName("m_x").Build(),
				).Build(),
			)),
		))).AnyTimes()
		compute := func(query string, includeImplicitDeps bool) []string {
			value, err := bct.computer.ComputeQueryExpansionValue(ctx, testBuilderView[model_analysis_pb.QueryExpansion_KeyView]((&model_analysis_pb.QueryExpansion_KeyBuilder{}).
				SetQuery(normalizeCanonicalQuery(query)).
				SetIncludeImplicitDeps(includeImplicitDeps)), e)
			require.NoError(t, err)
			return getTargetLabels(t, testBuilderView[model_analysis_pb.QueryExpansion_ValueView](value.Message).GetTargetLabels())
		}

		require.Equal(t, []string{"@@main+//p:a", "@@main+//p:m_x"}, compute("same_pkg_direct_rdeps(@@main+//p:c)", false))
		require.Equal(t, []string{"@@main+//p:a", "@@main+//p:b", "@@main+//p:m_x"}, compute("same_pkg_direct_rdeps(@@main+//p:c)", true))
		require.Equal(t, []string{"@@main+//p:g"}, compute("same_pkg_direct_rdeps(@@main+//p:h)", false))
	})

	t.Run("SamePackageDirectReverseDepsMissingDependencies", func(t *testing.T) {
		// The values of PackageTargets of all packages should be
		// requested before returning ErrMissingDependency.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		e.EXPECT().GetQueryExpansionValue(gomock.Any()).Return(testMessageBuilderView[model_analysis_pb.QueryExpansion_ValueView](newQueryExpansionValue("@@main+//p:c", "@@main+//q:c"))).AnyTimes()
		for _, canonicalPackage := range []string{"@@main+//p", "@@main+//q"} {
			e.EXPECT().GetPackageTargetsValue(
				eqKey((&model_analysis_pb.PackageTargets_KeyBuilder{}).SetPackage(canonicalPackage)),
			).Return(model_core.Message[model_analysis_pb.PackageTargets_ValueView, model_core.CreatedObjectTree]{})
		}

		_, err := computeQueryExpansion(e, "same_pkg_direct_rdeps(set(@@main+//p:c @@main+//q:c))")
		require.ErrorIs(t, err, evaluation.ErrMissingDependency)
	})

	t.Run("Filter", func(t *testing.T) {
		// Canonical labels are matched.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//:*", newQueryExpansionValue("@@main+//:a", "@@main+//:ab", "@@other+//:a")).Times(2)

		labels, err := computeQueryExpansion(e, "filter('^@@main\\+//:a$', @@main+//:*)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:a"}, labels)

		labels, err = computeQueryExpansion(e, "filter('^@@other\\+//', @@main+//:*)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@other+//:a"}, labels)
	})

	t.Run("Kind", func(t *testing.T) {
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		targetDefinitions := expectTargetDefinitions(e.EXPECT())
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//:*", newQueryExpansionValue("@@main+//:a", "@@main+//:b"))
		targetDefinitions.addValue("@@main+//:a", newSourceFileTargetValue())
		targetDefinitions.addValue("@@main+//:b", model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
			SetDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
				SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
					SetRuleIdentifier("@@rules_cc+//cc:defs.bzl%cc_library").Build()).Build())))

		labels, err := computeQueryExpansion(e, "kind('cc_.* rule', @@main+//:*)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:b"}, labels)
	})

	t.Run("AttrDict", func(t *testing.T) {
		// Dict attributes are matched as "{key=value, ...}".
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		targetDefinitions := expectTargetDefinitions(e.EXPECT())
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//:t", newQueryExpansionValue("@@main+//:t")).Times(2)
		targetDefinitions.addValue("@@main+//:t", model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
			SetDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
				SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
					SetRuleIdentifier("@@rules+//:defs.bzl%my_rule").
					SetPublicAttrValues(protorecord.BuildRepeatedMessage((&model_starlark_pb.RuleTarget_PublicAttrValueBuilder{}).
						SetValueParts(protorecord.BuildRepeatedMessage(valueSelectGroup((&model_starlark_pb.ValueBuilder{}).
							SetDict((&model_starlark_pb.DictBuilder{}).
								SetEntries(protorecord.BuildRepeatedMessage((&model_starlark_pb.Dict_EntryNodeBuilder{}).
									SetLeaf((&model_starlark_pb.Dict_EntryBuilder{}).
										SetKey(stringValue("A").Build()).
										SetValue(stringValue("1").Build()).Build()).Build(), (&model_starlark_pb.Dict_EntryNodeBuilder{}).
									SetLeaf((&model_starlark_pb.Dict_EntryBuilder{}).
										SetKey(stringValue("B").Build()).
										SetValue(stringValue("2").Build()).Build()).Build())).Build())).Build())).Build())).Build()).Build())))
		e.EXPECT().GetCompiledBzlFileGlobalValue(
			eqKey((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).SetIdentifier("@@rules+//:defs.bzl%my_rule")),
		).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](newRuleDefinitionValue(model_starlark_pb.Rule_Definition_NON_EXECUTABLE, (&model_starlark_pb.NamedAttrBuilder{}).
			SetName("env").
			SetAttr((&model_starlark_pb.AttrBuilder{}).
				SetStringDict((&model_starlark_pb.Attr_StringDictTypeBuilder{}).Build()).Build())))).Times(2)

		labels, err := computeQueryExpansion(e, "attr(env, '[{ ]B=2[,}]', @@main+//:t)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:t"}, labels)

		labels, err = computeQueryExpansion(e, "attr(env, 'B: 2', @@main+//:t)")
		require.NoError(t, err)
		require.Empty(t, labels)
	})

	t.Run("AttrTest", func(t *testing.T) {
		// Attributes that are common to all tests should be
		// matchable. shard_count and args are configurable.
		intValue := func(i int64) *model_starlark_pb.ValueBuilder {
			return (&model_starlark_pb.ValueBuilder{}).
				SetInt(model_starlark.EncodeInt(big.NewInt(i)))
		}
		newTestTarget := func(test *model_starlark_pb.RuleTarget_TestBuilder) model_core.Message[*model_analysis_pb.Target_ValueBuilder, model_core.CreatedObjectTree] {
			test.SetArgs(protorecord.BuildAll([]*model_starlark_pb.Select_GroupBuilder{valueSelectGroup((&model_starlark_pb.ValueBuilder{}).
				SetList((&list_pb.ListBuilder[model_starlark_pb.ValueListView]{}).Build()))}))
			return model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
				SetDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
					SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
						SetRuleIdentifier("@@rules+//:defs.bzl%my_test").
						SetTest(test.Build()).Build()).Build()))
		}
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		targetDefinitions := expectTargetDefinitions(e.EXPECT())
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//:*", newQueryExpansionValue("@@main+//:a", "@@main+//:b")).AnyTimes()
		targetDefinitions.addValue("@@main+//:a", newTestTarget((&model_starlark_pb.RuleTarget_TestBuilder{}).
			SetSize(model_starlark_pb.TestSize_SMALL).
			SetTimeout(model_starlark_pb.TestTimeout_SHORT).
			SetShardCount(protorecord.BuildRepeatedMessage((&model_starlark_pb.Select_GroupBuilder{}).
				SetConditions(protorecord.BuildRepeatedMessage((&model_starlark_pb.Select_ConditionBuilder{}).
					SetConditionIdentifier("@@main+//:cond").
					SetValue(intValue(4).Build()).Build())).
				SetNoMatchValue(intValue(2).Build()).Build()))))
		targetDefinitions.addValue("@@main+//:b", newTestTarget((&model_starlark_pb.RuleTarget_TestBuilder{}).
			SetSize(model_starlark_pb.TestSize_MEDIUM).
			SetTimeout(model_starlark_pb.TestTimeout_MODERATE).
			SetFlaky(true).
			SetShardCount(protorecord.BuildRepeatedMessage(valueSelectGroup(intValue(1)).Build()))))
		e.EXPECT().GetCompiledBzlFileGlobalValue(
			eqKey((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).SetIdentifier("@@rules+//:defs.bzl%my_test")),
		).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](newRuleDefinitionValue(model_starlark_pb.Rule_Definition_TEST))).AnyTimes()

		for query, expectedLabels := range map[string][]string{
			"attr(size, '^small$', @@main+//:*)":       {"@@main+//:a"},
			"attr(timeout, '^moderate$', @@main+//:*)": {"@@main+//:b"},
			"attr(flaky, '^1$', @@main+//:*)":          {"@@main+//:b"},
			"attr(shard_count, '^4$', @@main+//:*)":    {"@@main+//:a"},
			"attr(shard_count, '^[12]$', @@main+//:*)": {"@@main+//:a", "@@main+//:b"},
			"attr(local, '^1$', @@main+//:*)":          {},
		} {
			labels, err := computeQueryExpansion(e, query)
			require.NoError(t, err, query)
			require.Equal(t, expectedLabels, labels, query)
		}
	})

	t.Run("AttrVisibility", func(t *testing.T) {
		// Visibility is stored as a package group. Like Bazel,
		// attr() should match it against the labels that
		// declare it, such as //visibility:public.
		subpackages := func(includeSubpackages bool, packages ...*model_starlark_pb.PackageGroup_PackageBuilder) *model_starlark_pb.PackageGroup_SubpackagesBuilder {
			b := (&model_starlark_pb.PackageGroup_SubpackagesBuilder{}).SetIncludeSubpackages(includeSubpackages)
			if len(packages) > 0 {
				b.SetOverrides(newInlinePackageGroupOverrides(packages))
			}
			return b
		}
		pkg := func(component string, includePackage bool, children *model_starlark_pb.PackageGroup_SubpackagesBuilder) *model_starlark_pb.PackageGroup_PackageBuilder {
			return (&model_starlark_pb.PackageGroup_PackageBuilder{}).
				SetComponent(component).
				SetIncludePackage(includePackage).
				SetSubpackages(children.Build())
		}
		targetWithDefinition := func(definition *model_starlark_pb.Target_DefinitionBuilder) model_core.Message[*model_analysis_pb.Target_ValueBuilder, model_core.CreatedObjectTree] {
			return model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
				SetDefinition(definition.Build()))
		}
		ruleTargetWithVisibility := func(visibility *model_starlark_pb.PackageGroupBuilder) model_core.Message[*model_analysis_pb.Target_ValueBuilder, model_core.CreatedObjectTree] {
			return model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
				SetDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
					SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
						SetRuleIdentifier("@@rules+//:defs.bzl%my_rule").
						SetInheritableAttrs((&model_starlark_pb.InheritableAttrsBuilder{}).
							SetVisibility(visibility.Build()).Build()).Build()).Build()))
		}
		targets := map[string]model_core.Message[*model_analysis_pb.Target_ValueBuilder, model_core.CreatedObjectTree]{
			"@@main+//:private": ruleTargetWithVisibility((&model_starlark_pb.PackageGroupBuilder{}).
				SetTree(subpackages(false).Build())),
			"@@main+//:public": ruleTargetWithVisibility((&model_starlark_pb.PackageGroupBuilder{}).
				SetTree(subpackages(true).Build())),
			// visibility = [
			//     "//:__pkg__",
			//     "//a/b:__pkg__",
			//     "//c:__subpackages__",
			//     "@other//:__pkg__",
			//     "//:group",
			// ]
			"@@main+//:packages": ruleTargetWithVisibility((&model_starlark_pb.PackageGroupBuilder{}).
				SetTree(subpackages(
					false,
					pkg("main+", true, subpackages(
						false,
						pkg("a", false, subpackages(false, pkg("b", true, subpackages(false)))),
						pkg("c", true, subpackages(true)),
					)),
					pkg("other+", true, subpackages(false)),
				).Build()).
				SetIncludePackageGroups(protorecord.BuildRepeatedString("@@main+//:group"))),
			// Targets that are not rule targets also have a
			// visibility, except for package groups.
			"@@main+//:alias": targetWithDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
				SetAlias((&model_starlark_pb.AliasBuilder{}).
					SetVisibility((&model_starlark_pb.PackageGroupBuilder{}).
						SetTree(subpackages(true).Build()).Build()).Build())),
			"@@main+//:group": targetWithDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
				SetPackageGroup((&model_starlark_pb.PackageGroupBuilder{}).
					SetTree(subpackages(true).Build()).Build())),
			"@@main+//:label_setting": targetWithDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
				SetLabelSetting((&model_starlark_pb.LabelSettingBuilder{}).
					SetVisibility((&model_starlark_pb.PackageGroupBuilder{}).
						SetTree(subpackages(false, pkg("main+", true, subpackages(false))).Build()).Build()).Build())),
			// Predeclared outputs have the visibility of the
			// rule target that owns them.
			"@@main+//:output": targetWithDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
				SetPredeclaredOutputFileTarget((&model_starlark_pb.PredeclaredOutputFileTargetBuilder{}).
					SetOwnerTargetName("public").Build())),
			"@@main+//:source": newSourceFileTargetValue(),
			"@@main+//:suite": targetWithDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
				SetTestSuite((&model_starlark_pb.TestSuiteBuilder{}).
					SetVisibility((&model_starlark_pb.PackageGroupBuilder{}).
						SetTree(subpackages(false, pkg("other+", true, subpackages(false))).Build()).Build()).Build())),
		}
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		targetDefinitions := expectTargetDefinitions(e.EXPECT())
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//:*", newQueryExpansionValue(slices.Sorted(maps.Keys(targets))...)).AnyTimes()
		for l, target := range targets {
			targetDefinitions.addValue(l, target)
		}
		e.EXPECT().GetCompiledBzlFileGlobalValue(
			eqKey((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).SetIdentifier("@@rules+//:defs.bzl%my_rule")),
		).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](newRuleDefinitionValue(model_starlark_pb.Rule_Definition_NON_EXECUTABLE))).AnyTimes()

		for query, expectedLabels := range map[string][]string{
			"attr(visibility, public, @@main+//:*)":                         {"@@main+//:alias", "@@main+//:output", "@@main+//:public"},
			"attr(visibility, '^\\[//visibility:public\\]$', @@main+//:*)":  {"@@main+//:alias", "@@main+//:output", "@@main+//:public"},
			"attr(visibility, '^\\[//visibility:private\\]$', @@main+//:*)": {"@@main+//:private", "@@main+//:source"},
			"attr(visibility, '^\\[@@main\\+//:__pkg__, @@main\\+//a/b:__pkg__, @@main\\+//c:__subpackages__, @@other\\+//:__pkg__, @@main\\+//:group\\]$', @@main+//:*)": {"@@main+//:packages"},
			"attr(visibility, '^\\[@@main\\+//:__pkg__\\]$', @@main+//:*)":  {"@@main+//:label_setting"},
			"attr(visibility, '^\\[@@other\\+//:__pkg__\\]$', @@main+//:*)": {"@@main+//:suite"},
			"attr(visibility, '.', @@main+//:*)": {
				"@@main+//:alias",
				"@@main+//:label_setting",
				"@@main+//:output",
				"@@main+//:packages",
				"@@main+//:private",
				"@@main+//:public",
				"@@main+//:source",
				"@@main+//:suite",
			},
			// //visibility:public and //visibility:private
			// don't refer to targets, so labels() only
			// returns the other labels.
			"labels(visibility, @@main+//:*)": {
				"@@main+//:__pkg__",
				"@@main+//:group",
				"@@main+//a/b:__pkg__",
				"@@main+//c:__subpackages__",
				"@@other+//:__pkg__",
			},
		} {
			labels, err := computeQueryExpansion(e, query)
			require.NoError(t, err, query)
			require.Equal(t, expectedLabels, labels, query)
		}
	})

	t.Run("AttrTooManyValues", func(t *testing.T) {
		// Concatenating select() expressions causes the number
		// of possible values of an attribute to grow
		// exponentially. Instead of only considering some of
		// them, attr() should fail.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		targetDefinitions := expectTargetDefinitions(e.EXPECT())
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//:t", newQueryExpansionValue("@@main+//:t"))
		newSelectGroup := func(prefix string) *model_starlark_pb.Select_GroupBuilder {
			conditions := make([]protorecord.Built[model_starlark_pb.Select_ConditionView], 0, 31)
			for i := range 31 {
				conditions = append(conditions, (&model_starlark_pb.Select_ConditionBuilder{}).
					SetConditionIdentifier(fmt.Sprintf("@@main+//:condition_%02d", i)).
					SetValue(stringValue(fmt.Sprintf("%s%d", prefix, i)).Build()).Build())
			}
			return (&model_starlark_pb.Select_GroupBuilder{}).
				SetConditions(protorecord.BuildRepeatedMessage(conditions...)).
				SetNoMatchValue(stringValue(prefix).Build())
		}
		targetDefinitions.addValue("@@main+//:t", model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
			SetDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
				SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
					SetRuleIdentifier("@@rules+//:defs.bzl%my_rule").
					SetPublicAttrValues(protorecord.BuildRepeatedMessage((&model_starlark_pb.RuleTarget_PublicAttrValueBuilder{}).
						// 32 * 32 = 1024 possible values.
						SetValueParts(protorecord.BuildRepeatedMessage(newSelectGroup("a").Build(),
							newSelectGroup("b").Build())).Build())).Build()).Build())))
		e.EXPECT().GetCompiledBzlFileGlobalValue(
			eqKey((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).SetIdentifier("@@rules+//:defs.bzl%my_rule")),
		).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](newRuleDefinitionValue(model_starlark_pb.Rule_Definition_NON_EXECUTABLE, (&model_starlark_pb.NamedAttrBuilder{}).
			SetName("copts").
			SetAttr((&model_starlark_pb.AttrBuilder{}).
				SetString_((&model_starlark_pb.Attr_StringTypeBuilder{}).Build()).Build()))))

		_, err := computeQueryExpansion(e, "attr(copts, x, @@main+//:t)")
		require.EqualError(t, err, "attr \"copts\" of target \"@@main+//:t\": more than 1000 possible values exist, due to concatenated select() expressions")
	})

	t.Run("Tests", func(t *testing.T) {
		// Only tests and the tests contained in test suites
		// should be yielded. Test suites may refer to tests in
		// other packages, and the results should be
		// deduplicated.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		targetDefinitions := expectTargetDefinitions(e.EXPECT())
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//:*", newQueryExpansionValue("@@main+//:a", "@@main+//:b", "@@main+//:c", "@@main+//:d"))
		expectTarget := func(l string, definition *model_starlark_pb.Target_DefinitionBuilder) {
			targetDefinitions.addValue(l, model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
				SetDefinition(definition.Build())))
		}
		expectTarget("@@main+//:a", (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
				SetRuleIdentifier("@@rules+//:defs.bzl%my_test").
				SetTest((&model_starlark_pb.RuleTarget_TestBuilder{}).Build()).Build()))
		expectTarget("@@main+//:b", ruleTargetDefinition())
		expectTarget("@@main+//:c", sourceFileTargetDefinition())
		expectTarget("@@main+//:d", (&model_starlark_pb.Target_DefinitionBuilder{}).
			SetTestSuite((&model_starlark_pb.TestSuiteBuilder{}).
				SetTests(protorecord.BuildAll(newTestSuiteTests("@@main+//:a", "@@other+//:x"))).Build()))
		e.EXPECT().GetTestSuiteTestsValue(
			eqKey((&model_analysis_pb.TestSuiteTests_KeyBuilder{}).SetLabel("@@main+//:d")),
		).Return(testMessageBuilderView[model_analysis_pb.TestSuiteTests_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](setTestMessages(&model_analysis_pb.TestSuiteTests_ValueBuilder{}, newTargetLabels("@@main+//:a", "@@other+//:x"), (*model_analysis_pb.TestSuiteTests_ValueBuilder).SetTargetLabels))))

		labels, err := computeQueryExpansion(e, "tests(@@main+//:*)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:a", "@@other+//:x"}, labels)
	})

	t.Run("TestTagFiltersAfterTestsExpansion", func(t *testing.T) {
		// "bazel test" applies --test_tag_filters to the results
		// of tests(), so that tests contained in a test suite
		// are filtered by their own tags, as opposed to those
		// of the test suite. Running "bazel test
		// --test_tag_filters=-flaky //pkg:suite" should thus
		// skip the flaky test in the suite.
		newTestDefinition := func(tags ...string) *model_starlark_pb.Target_DefinitionBuilder {
			return (&model_starlark_pb.Target_DefinitionBuilder{}).
				SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
					SetRuleIdentifier("@@rules+//:defs.bzl%my_test").
					SetTags(protorecord.BuildRepeatedString(tags...)).
					SetTest((&model_starlark_pb.RuleTarget_TestBuilder{}).Build()).Build())
		}
		newEnvironment := func() *MockQueryExpansionEnvironmentForTesting {
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			return e
		}
		testsQuery := normalizeCanonicalQuery("tests(@@main+//pkg:suite)")
		flakyTestsQuery := normalizeCanonicalQuery("tag(flaky, tests(@@main+//pkg:suite))")

		t.Run("Tag", func(t *testing.T) {
			// The tags of the tests are matched, even
			// though the test suite itself is not tagged.
			e := newEnvironment()
			targetDefinitions := expectTargetDefinitions(e.EXPECT())
			expectQueryExpansion(e, testsQuery, newQueryExpansionValue("@@main+//pkg:flaky_test", "@@main+//pkg:stable_test"))
			targetDefinitions.add("@@main+//pkg:flaky_test", newTestDefinition("flaky").Build())
			targetDefinitions.add("@@main+//pkg:stable_test", newTestDefinition().Build())

			labels, err := computeQueryExpansion(e, flakyTestsQuery)
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//pkg:flaky_test"}, labels)
		})

		t.Run("Exclude", func(t *testing.T) {
			// The query constructed by "bazel test"
			// should yield the tests in the suite that
			// are not tagged.
			e := newEnvironment()
			expectQueryExpansion(e, testsQuery, newQueryExpansionValue("@@main+//pkg:flaky_test", "@@main+//pkg:stable_test"))
			expectQueryExpansion(e, flakyTestsQuery, newQueryExpansionValue("@@main+//pkg:flaky_test"))

			labels, err := computeQueryExpansion(e, label.QueryToString(label.NewTagFilteredQuery(
				label.NewTestsQuery(util.Must(label.NewQuery("@@main+//pkg:suite", label.NewCanonicalTargetPattern))),
				[]string{"-flaky"},
			)))
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//pkg:stable_test"}, labels)
		})

		t.Run("IncludeMultiple", func(t *testing.T) {
			// With multiple tags to include, tests need to
			// have at least one of them.
			e := newEnvironment()
			expectQueryExpansion(e, normalizeCanonicalQuery("tag(a, tests(@@main+//pkg:suite))"), newQueryExpansionValue("@@main+//pkg:a_test", "@@main+//pkg:ab_test", "@@main+//pkg:ac_test"))
			expectQueryExpansion(e, normalizeCanonicalQuery("tag(b, tests(@@main+//pkg:suite))"), newQueryExpansionValue("@@main+//pkg:ab_test", "@@main+//pkg:b_test"))

			labels, err := computeQueryExpansion(e, label.QueryToString(label.NewTagFilteredQuery(
				label.NewTestsQuery(util.Must(label.NewQuery("@@main+//pkg:suite", label.NewCanonicalTargetPattern))),
				[]string{"b", "a"},
			)))
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//pkg:a_test", "@@main+//pkg:ab_test", "@@main+//pkg:ac_test", "@@main+//pkg:b_test"}, labels)
		})

		t.Run("IncludeAndExclude", func(t *testing.T) {
			// Tests having any of the tags to exclude
			// should be removed from the tests having any
			// of the tags to include.
			e := newEnvironment()
			expectQueryExpansion(e, normalizeCanonicalQuery("let v0 = tests(@@main+//pkg:suite) in tag(a, $v0) + tag(b, $v0)"), newQueryExpansionValue("@@main+//pkg:a_test", "@@main+//pkg:ab_test", "@@main+//pkg:ac_test", "@@main+//pkg:b_test"))
			expectQueryExpansion(e, normalizeCanonicalQuery("tag(c, tests(@@main+//pkg:suite))"), newQueryExpansionValue("@@main+//pkg:ac_test", "@@main+//pkg:c_test"))

			labels, err := computeQueryExpansion(e, label.QueryToString(label.NewTagFilteredQuery(
				label.NewTestsQuery(util.Must(label.NewQuery("@@main+//pkg:suite", label.NewCanonicalTargetPattern))),
				[]string{"b", "-c", "a"},
			)))
			require.NoError(t, err)
			require.Equal(t, []string{"@@main+//pkg:a_test", "@@main+//pkg:ab_test", "@@main+//pkg:b_test"}, labels)
		})
	})

	t.Run("TestSuiteAttrs", func(t *testing.T) {
		// tag() and attr(tags, ...) should only consider the
		// positive tags of test suites and "manual". Negative
		// tags and sizes are only used to filter tests.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		targetDefinitions := expectTargetDefinitions(e.EXPECT())
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//:suite", newQueryExpansionValue("@@main+//:suite")).AnyTimes()
		targetDefinitions.addValue("@@main+//:suite", model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
			SetDefinition((&model_starlark_pb.Target_DefinitionBuilder{}).
				SetTestSuite((&model_starlark_pb.TestSuiteBuilder{}).
					SetTests(protorecord.BuildAll(newTestSuiteTests("@@main+//:a"))).
					SetPositiveTags(protorecord.BuildRepeatedString("integration")).
					SetNegativeTags(protorecord.BuildRepeatedString("flaky")).
					SetSizes(protorecord.BuildRepeatedInt[model_starlark_pb.TestSize](model_starlark_pb.TestSize_SMALL)).
					SetManual(true).Build()).Build())))

		for query, expected := range map[string][]string{
			"tag(integration, @@main+//:suite)":                          {"@@main+//:suite"},
			"tag(manual, @@main+//:suite)":                               {"@@main+//:suite"},
			"tag(flaky, @@main+//:suite)":                                {},
			"tag(small, @@main+//:suite)":                                {},
			"attr(tags, \"\\[integration, manual\\]\", @@main+//:suite)": {"@@main+//:suite"},
			"attr(tests, \"\\[@@main\\+//:a\\]\", @@main+//:suite)":      {"@@main+//:suite"},
			"kind(\"test_suite rule\", @@main+//:suite)":                 {"@@main+//:suite"},
		} {
			labels, err := computeQueryExpansion(e, query)
			require.NoError(t, err, query)
			require.Equal(t, expected, labels, query)
		}
	})

	t.Run("Visible", func(t *testing.T) {
		// visibleTo returns a package group containing a set of
		// packages in the main repo.
		visibleTo := func(packages ...string) *model_starlark_pb.PackageGroupBuilder {
			var overrides []*model_starlark_pb.PackageGroup_PackageBuilder
			for _, p := range packages {
				overrides = append(overrides, (&model_starlark_pb.PackageGroup_PackageBuilder{}).
					SetComponent(p).
					SetIncludePackage(true).
					SetSubpackages((&model_starlark_pb.PackageGroup_SubpackagesBuilder{}).Build()))
			}
			return (&model_starlark_pb.PackageGroupBuilder{}).
				SetTree((&model_starlark_pb.PackageGroup_SubpackagesBuilder{}).
					SetOverrides(newInlinePackageGroupOverrides([]*model_starlark_pb.PackageGroup_PackageBuilder{
						(&model_starlark_pb.PackageGroup_PackageBuilder{}).
							SetComponent("main+").
							SetSubpackages((&model_starlark_pb.PackageGroup_SubpackagesBuilder{}).
								SetOverrides(newInlinePackageGroupOverrides(overrides)).Build()),
					})).Build())
		}
		ruleTargetVisibleTo := func(packages ...string) *model_starlark_pb.Target_DefinitionBuilder {
			return (&model_starlark_pb.Target_DefinitionBuilder{}).
				SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
					SetRuleIdentifier("@@rules+//:defs.bzl%my_rule").
					SetInheritableAttrs((&model_starlark_pb.InheritableAttrsBuilder{}).
						SetVisibility(visibleTo(packages...).Build()).Build()).Build())
		}
		// All targets in the input are part of the root package.
		definitions := map[string]*model_starlark_pb.Target_DefinitionBuilder{
			"@@main+//:p":    ruleTargetVisibleTo("p"),
			"@@main+//:pq":   ruleTargetVisibleTo("p", "q"),
			"@@main+//:none": ruleTargetVisibleTo(),
			"@@main+//:source": (&model_starlark_pb.Target_DefinitionBuilder{}).
				SetSourceFileTarget((&model_starlark_pb.SourceFileTargetBuilder{}).
					SetVisibility(visibleTo("q").Build()).Build()),
			"@@main+//:group": (&model_starlark_pb.Target_DefinitionBuilder{}).
				SetPackageGroup(visibleTo().Build()),
			"@@main+//:output": (&model_starlark_pb.Target_DefinitionBuilder{}).
				SetPredeclaredOutputFileTarget((&model_starlark_pb.PredeclaredOutputFileTargetBuilder{}).
					SetOwnerTargetName("p").Build()),
			// Aliases should not be followed, meaning only
			// the visibility of the alias itself is considered.
			"@@main+//:alias": (&model_starlark_pb.Target_DefinitionBuilder{}).
				SetAlias((&model_starlark_pb.AliasBuilder{}).
					SetVisibility(visibleTo("q").Build()).Build()),
		}
		inputLabels := slices.Sorted(maps.Keys(definitions))
		computeVisible := func(t *testing.T, predicate string, predicatePackages ...string) []string {
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			targetDefinitions := expectTargetDefinitions(e.EXPECT())
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectQueryExpansion(e, normalizeCanonicalQuery("packages("+predicate+")"), newQueryExpansionValue(predicatePackages...))
			expectQueryExpansion(e, "@@main+//:*", newQueryExpansionValue(inputLabels...))
			for l, definition := range definitions {
				targetDefinitions.addValue(l, model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
					SetDefinition(definition.Build())))
			}
			labels, err := computeQueryExpansion(e, "visible("+predicate+", @@main+//:*)")
			require.NoError(t, err)
			return labels
		}

		t.Run("SinglePackage", func(t *testing.T) {
			require.Equal(t, []string{
				"@@main+//:group",
				"@@main+//:output",
				"@@main+//:p",
				"@@main+//:pq",
			}, computeVisible(t, "@@main+//p:x", "@@main+//p"))
		})

		t.Run("AllPackages", func(t *testing.T) {
			// Targets need to be visible to all packages in
			// the predicate.
			require.Equal(t, []string{
				"@@main+//:group",
				"@@main+//:pq",
			}, computeVisible(t, "set(@@main+//p:x @@main+//q:x)", "@@main+//p", "@@main+//q"))
		})

		t.Run("SamePackage", func(t *testing.T) {
			// Targets are always visible within the same
			// package.
			require.Equal(t, inputLabels, computeVisible(t, "@@main+//:x", "@@main+"))
		})

		t.Run("EmptyPredicate", func(t *testing.T) {
			require.Equal(t, inputLabels, computeVisible(t, "@@main+//p:*"))
		})
	})

	t.Run("Executables", func(t *testing.T) {
		// Only targets whose rule is executable should be
		// yielded. Tests are executable as well, but should only
		// be yielded by tests().
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		targetDefinitions := expectTargetDefinitions(e.EXPECT())
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//:*", newQueryExpansionValue("@@main+//:a", "@@main+//:b", "@@main+//:c", "@@main+//:d"))
		expectTarget := func(l, ruleIdentifier string) {
			definition := sourceFileTargetDefinition()
			if ruleIdentifier != "" {
				definition = (&model_starlark_pb.Target_DefinitionBuilder{}).
					SetRuleTarget((&model_starlark_pb.RuleTargetBuilder{}).
						SetRuleIdentifier(ruleIdentifier).Build())
			}
			targetDefinitions.addValue(l, model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
				SetDefinition(definition.Build())))
		}
		expectRuleDefinition := func(ruleIdentifier string, definition *model_starlark_pb.Rule_DefinitionBuilder) {
			e.EXPECT().GetCompiledBzlFileGlobalValue(
				eqKey((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).SetIdentifier(ruleIdentifier)),
			).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.CompiledBzlFileGlobal_ValueBuilder{}).
				SetGlobal((&model_starlark_pb.ValueBuilder{}).
					SetRule((&model_starlark_pb.RuleBuilder{}).
						SetDefinition(definition.Build()).Build()).Build()))))
		}
		expectTarget("@@main+//:a", "@@rules+//:defs.bzl%my_binary")
		expectTarget("@@main+//:b", "@@rules+//:defs.bzl%my_test")
		expectTarget("@@main+//:c", "@@rules+//:defs.bzl%my_library")
		expectTarget("@@main+//:d", "")
		expectRuleDefinition("@@rules+//:defs.bzl%my_binary", (&model_starlark_pb.Rule_DefinitionBuilder{}).
			SetType(model_starlark_pb.Rule_Definition_EXECUTABLE))
		expectRuleDefinition("@@rules+//:defs.bzl%my_test", (&model_starlark_pb.Rule_DefinitionBuilder{}).
			SetType(model_starlark_pb.Rule_Definition_TEST))
		expectRuleDefinition("@@rules+//:defs.bzl%my_library", (&model_starlark_pb.Rule_DefinitionBuilder{}).
			SetType(model_starlark_pb.Rule_Definition_NON_EXECUTABLE))

		labels, err := computeQueryExpansion(e, "executables(@@main+//:*)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:a"}, labels)
	})

	t.Run("Tag", func(t *testing.T) {
		// Tags are matched exactly. Targets other than rule
		// targets don't have any tags, and should not match.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		targetDefinitions := expectTargetDefinitions(e.EXPECT())
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//:*", newQueryExpansionValue("@@main+//:a", "@@main+//:b", "@@main+//:c")).Times(2)
		expectTarget := func(l string, definition *model_starlark_pb.Target_DefinitionBuilder) {
			targetDefinitions.addValue(l, model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.Target_ValueBuilder{}).
				SetDefinition(definition.Build())))
		}
		expectTarget("@@main+//:a", ruleTargetDefinition("manual", "x"))
		expectTarget("@@main+//:b", ruleTargetDefinition("manually"))
		expectTarget("@@main+//:c", sourceFileTargetDefinition())

		labels, err := computeQueryExpansion(e, "tag(manual, @@main+//:*)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:a"}, labels)

		labels, err = computeQueryExpansion(e, "tag(y, @@main+//:*)")
		require.NoError(t, err)
		require.Empty(t, labels)
	})

	t.Run("Packages", func(t *testing.T) {
		// Each package should only be returned once. The root
		// package of a repo is identified by the repo's label.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, normalizeCanonicalQuery("set(@@main+//a:b @@main+//a:c @@main+//:d @@other+//:e)"), newQueryExpansionValue("@@main+//:d", "@@main+//a:b", "@@main+//a:c", "@@other+//:e"))

		labels, err := computeQueryExpansion(e, "packages(set(@@main+//a:b @@main+//a:c @@main+//:d @@other+//:e))")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+", "@@main+//a", "@@other+"}, labels)
	})

	t.Run("Streaming", func(t *testing.T) {
		// Expressions whose results are sorted if the results of
		// their operands are sorted should be evaluated without
		// loading the results of their operands into memory.
		t.Run("SomeStopsEarly", func(t *testing.T) {
			// some() should stop reading its operand once
			// enough labels have been obtained.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectCaptureObjects(e)
			expectTargetLabels(e, "deps(@@main+//:x)", func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
				return []*model_analysis_pb.TargetLabelListBuilder{
					leafTargetLabel("@@main+//:a"),
					leafTargetLabel("@@main+//:b"),
					newUnloadableTargetLabelsParent(patcher, "@@main+//:c", "@@main+//:d"),
				}
			})

			labels, _ := computeSetOperation(t, e, "some(deps(@@main+//:x), 2)")
			require.Equal(t, []string{"@@main+//:a", "@@main+//:b"}, labels)
		})

		t.Run("InvalidOperand", func(t *testing.T) {
			// Invalid labels contained in the operand should
			// cause evaluation to fail, as opposed to the
			// operand being truncated.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectCaptureObjects(e)
			expectTargetLabels(e, "deps(@@main+//:x)", func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.TargetLabelListBuilder {
				return []*model_analysis_pb.TargetLabelListBuilder{
					leafTargetLabel("@@main+//:a"),
					newUnloadableTargetLabelsParent(patcher, "@@main+//:c", "@@main+//:d"),
				}
			})

			_, err := computeQueryExpansion(e, "filter(., deps(@@main+//:x))")
			require.ErrorContains(t, err, "invalid target label \"invalid @@main+//:c\"")
		})

		// Operand spanning multiple batches, where packages
		// cross batch boundaries.
		var operandLabels []string
		for i := range 2500 {
			operandLabels = append(operandLabels, fmt.Sprintf("@@main+//p%d:t%04d", i/1200, i))
		}

		t.Run("FilterAcrossBatches", func(t *testing.T) {
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectCaptureObjects(e)
			expectQueryExpansion(e, "deps(@@main+//:x)", newQueryExpansionValue(operandLabels...))

			labels, _ := computeSetOperation(t, e, "filter('[05]$', deps(@@main+//:x))")
			var expectedLabels []string
			for _, l := range operandLabels {
				if strings.HasSuffix(l, "0") || strings.HasSuffix(l, "5") {
					expectedLabels = append(expectedLabels, l)
				}
			}
			require.Equal(t, expectedLabels, labels)
		})

		t.Run("PackagesAcrossBatches", func(t *testing.T) {
			// Packages spanning multiple batches should only
			// be yielded once.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectCaptureObjects(e)
			expectQueryExpansion(e, "deps(@@main+//:x)", newQueryExpansionValue(operandLabels...))

			labels, _ := computeSetOperation(t, e, "packages(deps(@@main+//:x))")
			require.Equal(t, []string{"@@main+//p0", "@@main+//p1", "@@main+//p2"}, labels)
		})

		t.Run("MissingDependenciesAcrossBatches", func(t *testing.T) {
			// If targets in one batch are not available yet,
			// targets in other batches should still be
			// requested.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectCaptureObjects(e)
			expectQueryExpansion(e, "deps(@@main+//:x)", newQueryExpansionValue(operandLabels...))
			// The first package is not available yet. The
			// others should still be requested.
			targetDefinitions := newTestTargetDefinitions()
			for _, l := range operandLabels {
				targetDefinitions.add(l, newSourceFileTargetDefinition().Build())
			}
			requested := map[string]bool{}
			e.EXPECT().GetPackageValue(gomock.Any()).
				DoAndReturn(func(key *model_analysis_pb.Package_KeyBuilder) model_core.Message[model_analysis_pb.Package_ValueView, model_core.CreatedObjectTree] {
					canonicalPackage := testBuilderView[model_analysis_pb.Package_KeyView](key).GetLabel()
					requested[canonicalPackage] = true
					if canonicalPackage == "@@main+//p0" {
						return model_core.Message[model_analysis_pb.Package_ValueView, model_core.CreatedObjectTree]{}
					}
					return targetDefinitions.getValue(canonicalPackage)
				}).
				AnyTimes()

			_, err := computeQueryExpansion(e, "rules(deps(@@main+//:x))")
			require.ErrorIs(t, err, evaluation.ErrMissingDependency)
			require.Equal(t, map[string]bool{"@@main+//p0": true, "@@main+//p1": true, "@@main+//p2": true}, requested)
		})

		t.Run("Siblings", func(t *testing.T) {
			// Each package should only be loaded once, even
			// if the operand contains multiple targets in it.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectCaptureObjects(e)
			expectQueryExpansion(e, "deps(@@main+//:x)", newQueryExpansionValue("@@main+//a:x", "@@main+//a:y", "@@main+//b:z"))
			for canonicalPackage, targets := range map[string][]*model_starlark_pb.TargetBuilder{
				"@@main+//a": {ruleTarget("x"), ruleTarget("y"), sourceFileTarget("z")},
				"@@main+//b": {sourceFileTarget("w"), ruleTarget("z")},
			} {
				elements := make([]protorecord.Built[model_analysis_pb.TargetListView], 0, len(targets))
				for _, target := range targets {
					elements = append(elements, (&model_analysis_pb.TargetListBuilder{}).
						SetLeaf(target.Build()).Build())
				}
				value := (&model_analysis_pb.PackageTargets_ValueBuilder{}).SetTargets(protorecord.BuildRepeatedMessage(elements...))
				e.EXPECT().GetPackageTargetsValue(
					eqKey((&model_analysis_pb.PackageTargets_KeyBuilder{}).SetPackage(canonicalPackage)),
				).Return(testMessageBuilderView[model_analysis_pb.PackageTargets_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](value)))
			}

			labels, _ := computeSetOperation(t, e, "siblings(deps(@@main+//:x))")
			require.Equal(t, []string{"@@main+//a:x", "@@main+//a:y", "@@main+//a:z", "@@main+//b:w", "@@main+//b:z"}, labels)
		})

		t.Run("SiblingsOfWildcardsSorted", func(t *testing.T) {
			// Sets of target patterns are sorted as strings,
			// which differs from the order of packages.
			// Packages should be visited in label order.
			e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
			e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
			e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
			e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
			expectCaptureObjects(e)
			expectPackage(e, "@@main+//a", ruleTarget("x"))
			expectPackage(e, "@@main+//a/c", ruleTarget("y"))
			expectPackage(e, "@@main+//b", ruleTarget("z"))

			labels, _ := computeSetOperation(t, e, "siblings(set(@@main+//b:* @@main+//a/c:* @@main+//a:*))")
			require.Equal(t, []string{"@@main+//a:x", "@@main+//a/c:y", "@@main+//b:z"}, labels)
		})
	})

	t.Run("Some", func(t *testing.T) {
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//...", newQueryExpansionValue("@@main+//:a", "@@main+//:b", "@@main+//:c"))

		labels, err := computeQueryExpansion(e, "some(@@main+//..., 2)")
		require.NoError(t, err)
		require.Equal(t, []string{"@@main+//:a", "@@main+//:b"}, labels)
	})

	t.Run("SomeEmpty", func(t *testing.T) {
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		expectQueryExpansion(e, "@@main+//...", newQueryExpansionValue())

		_, err := computeQueryExpansion(e, "some(@@main+//...)")
		require.EqualError(t, err, "argument set of some() is empty")
	})

	t.Run("LoadFilesAndBuildFiles", func(t *testing.T) {
		// Package //p is declared by BUILD.bazel, and package
		// //q by BUILD. The BUILD files load .bzl files in
		// packages //p and @@rules+//r, which loads another
		// from a directory that is not a package.
		e := NewMockQueryExpansionEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(nil, true).AnyTimes()
		e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).Return(bct.newDirectoryReaders(), true).AnyTimes()
		e.EXPECT().GetSourceTreeValue(gomock.Any()).Return(newTestSourceTreeValue(
			"main+/p/BUILD.bazel",
			"main+/p/defs.bzl",
			"main+/q/BUILD",
			"rules+/r/BUILD.bazel",
			"rules+/r/defs.bzl",
			"rules+/r/private/impl.bzl",
		)).AnyTimes()
		expectQueryExpansion(e, "set(@@main+//p:a @@main+//p:b @@main+//q:c)", newQueryExpansionValue("@@main+//p:a", "@@main+//p:b", "@@main+//q:c")).AnyTimes()
		expectFile := func(l string, exists bool, transitiveLoads ...string) {
			e.EXPECT().GetFileTransitiveLoadsValue(
				eqKey((&model_analysis_pb.FileTransitiveLoads_KeyBuilder{}).SetLabel(l)),
			).Return(testMessageBuilderView[model_analysis_pb.FileTransitiveLoads_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree](
				(&model_analysis_pb.FileTransitiveLoads_ValueBuilder{}).
					SetExists(exists).
					SetTransitiveLoads(protorecord.BuildRepeatedString(transitiveLoads...)),
			))).AnyTimes()
		}
		expectFile("@@main+//p:BUILD.bazel", true, "@@main+//p:defs.bzl", "@@rules+//r:defs.bzl", "@@rules+//r/private:impl.bzl")
		expectFile("@@main+//q:BUILD.bazel", false)
		expectFile("@@main+//q:BUILD", true, "@@rules+//r:defs.bzl", "@@rules+//r/private:impl.bzl")

		labels, err := computeQueryExpansion(e, "loadfiles(set(@@main+//p:a @@main+//p:b @@main+//q:c))")
		require.NoError(t, err)
		require.Equal(t, []string{
			"@@main+//p:defs.bzl",
			"@@rules+//r:defs.bzl",
			"@@rules+//r/private:impl.bzl",
		}, labels)

		// buildfiles() also yields the BUILD files of the
		// packages containing the .bzl files, but not the files
		// these BUILD files load. Directories containing .bzl
		// files that are not packages are skipped. Only the
		// existence of these BUILD files is checked, meaning
		// that FileTransitiveLoads is not requested for
		// @@rules+//r:BUILD.bazel. Its loads not being valid
		// thus doesn't cause buildfiles() to fail.
		labels, err = computeQueryExpansion(e, "buildfiles(set(@@main+//p:a @@main+//p:b @@main+//q:c))")
		require.NoError(t, err)
		require.Equal(t, []string{
			"@@main+//p:BUILD.bazel",
			"@@main+//p:defs.bzl",
			"@@main+//q:BUILD",
			"@@rules+//r:BUILD.bazel",
			"@@rules+//r:defs.bzl",
			"@@rules+//r/private:impl.bzl",
		}, labels)
	})
}

// newStringValue creates a Value message containing a string that is
// stored inline.
func newStringValue(s string) *model_starlark_pb.ValueBuilder {
	contents := &model_filesystem_pb.MaybeInlineFileContentsBuilder{}
	if s != "" {
		contents.SetContentsInline([]byte(s))
	}
	return (&model_starlark_pb.ValueBuilder{}).
		SetStr(contents.Build())
}
