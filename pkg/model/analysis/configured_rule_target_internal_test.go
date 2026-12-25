package analysis

import (
	"fmt"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

func TestCheckProvides(t *testing.T) {
	const (
		ccInfo   = "@@rules_cc+//cc:defs.bzl%CcInfo"
		javaInfo = "@@rules_java+//java:defs.bzl%JavaInfo"
		pyInfo   = "@@rules_python+//python:defs.bzl%PyInfo"
	)
	providersSeen := map[string]struct{}{
		ccInfo:   {},
		javaInfo: {},
	}

	t.Run("NoneAdvertised", func(t *testing.T) {
		require.NoError(t, checkProvides(providersSeen, nil))
	})

	t.Run("AllReturned", func(t *testing.T) {
		// Returning providers that are not advertised is
		// permitted.
		require.NoError(t, checkProvides(providersSeen, []string{ccInfo}))
		require.NoError(t, checkProvides(providersSeen, []string{ccInfo, javaInfo}))
	})

	t.Run("Missing", func(t *testing.T) {
		require.EqualError(
			t,
			checkProvides(providersSeen, []string{ccInfo, pyInfo}),
			"implementation function did not return providers @@rules_python+//python:defs.bzl%PyInfo, even though they are listed in provides",
		)
	})
}

func TestRuleTargetAnalysisCheckAttrsNonEmpty(t *testing.T) {
	stringListAttr := func(name string, allowEmpty bool) *model_starlark_pb.NamedAttrBuilder {
		return (&model_starlark_pb.NamedAttrBuilder{}).
			SetName(name).
			SetAttr((&model_starlark_pb.AttrBuilder{}).
				SetStringList((&model_starlark_pb.Attr_StringListTypeBuilder{}).
					SetListOptions((&model_starlark_pb.Attr_CompositeOptionsBuilder{}).
						SetAllowEmpty(allowEmpty).Build()).Build()).Build())
	}
	newAnalysis := func(attrValues map[string]any) *ruleTargetAnalysis[object.LocalReference, model_core.CreatedObjectTree] {
		return &ruleTargetAnalysis[object.LocalReference, model_core.CreatedObjectTree]{
			thread: eval.NewThread(t.Context(), nil),
			ruleDefinition: testMessageBuilderView[model_starlark_pb.Rule_DefinitionView](model_core.NewSimpleMessage[object.LocalReference]((&model_starlark_pb.Rule_DefinitionBuilder{}).
				SetAttrs(protorecord.BuildRepeatedMessage(stringListAttr("allowed", true).Build(), stringListAttr("disallowed", false).Build(), (&model_starlark_pb.NamedAttrBuilder{}).
					SetName("string_dict").
					SetAttr((&model_starlark_pb.AttrBuilder{}).
						SetStringDict((&model_starlark_pb.Attr_StringDictTypeBuilder{}).Build()).Build()).Build(), (&model_starlark_pb.NamedAttrBuilder{}).
					SetName("string").
					SetAttr((&model_starlark_pb.AttrBuilder{}).
						SetString_((&model_starlark_pb.Attr_StringTypeBuilder{}).Build()).Build()).Build())))),
			attrValues: attrValues,
		}
	}
	nonEmptyList := eval.NewList([]eval.Value{eval.String("x")})
	nonEmptyDict := eval.NewDict()
	require.NoError(t, nonEmptyDict.SetKey(eval.NewThread(t.Context(), nil), eval.String("k"), eval.String("v")))

	t.Run("NonEmpty", func(t *testing.T) {
		// Attrs that allow empty values may be empty, and
		// non-composite attrs are not checked.
		require.NoError(t, newAnalysis(map[string]any{
			"allowed":     eval.NewList(nil),
			"disallowed":  nonEmptyList,
			"string_dict": nonEmptyDict,
			"string":      eval.String(""),
		}).checkAttrsNonEmpty())
	})

	t.Run("EmptyList", func(t *testing.T) {
		require.EqualError(t, newAnalysis(map[string]any{
			"allowed":     eval.NewList(nil),
			"disallowed":  eval.NewList(nil),
			"string_dict": nonEmptyDict,
			"string":      eval.String(""),
		}).checkAttrsNonEmpty(), "attr \"disallowed\" must be non empty")
	})

	t.Run("EmptyDict", func(t *testing.T) {
		require.EqualError(t, newAnalysis(map[string]any{
			"allowed":     eval.NewList(nil),
			"disallowed":  nonEmptyList,
			"string_dict": eval.NewDict(),
			"string":      eval.String(""),
		}).checkAttrsNonEmpty(), "attr \"string_dict\" must be non empty")
	})

	t.Run("NotComputed", func(t *testing.T) {
		// Values of attrs that have not been computed due to
		// missing dependencies should be ignored.
		require.NoError(t, newAnalysis(map[string]any{}).checkAttrsNonEmpty())
	})
}

func TestGetExecutionTimeout(t *testing.T) {
	t.Run("Default", func(t *testing.T) {
		for _, executionRequirements := range []map[string]string{
			nil,
			{"no-cache": "1"},
		} {
			seconds, err := getExecutionTimeout(executionRequirements)
			require.NoError(t, err)
			require.Equal(t, int64(0), seconds)
		}
	})

	t.Run("Explicit", func(t *testing.T) {
		seconds, err := getExecutionTimeout(map[string]string{"timeout": "7200"})
		require.NoError(t, err)
		require.Equal(t, int64(7200), seconds)
	})

	t.Run("Invalid", func(t *testing.T) {
		for _, timeout := range []string{"", "0", "-1", "1h", "1.5", "4294967296"} {
			_, err := getExecutionTimeout(map[string]string{"timeout": timeout})
			require.EqualError(t, err, fmt.Sprintf("execution requirement \"timeout\" has value %#v, which is not a positive number of seconds", timeout))
		}
	})
}
