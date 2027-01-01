package starlark_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	"bonanza.build/pkg/label"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestVisibility(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	encoder := model_encoding.NewChainedDeterministicBinaryEncoder(nil)
	chunkingParameters := util.Must(chunking.NewParameters(16*1024, 8*(16*1024), object.SHA256V1ReferenceFormat))
	bzlFileBuiltins, _ := model_starlark.GetBuiltins[object.LocalReference, model_core.CreatedObjectTree]()
	alias := util.Must(bzlFileBuiltins["native"].(eval.HasAttrs).Attr(newTestThread(t), "alias"))

	newLabel := func(value string) eval.Value {
		return model_starlark.NewLabel[object.LocalReference, model_core.CreatedObjectTree](util.Must(label.NewResolvedLabel(value)))
	}

	// callAlias declares an alias in package @@main+//foo, and
	// returns its visibility.
	callAlias := func(t *testing.T, visibility ...eval.Value) (model_starlark_pb.PackageGroupView, error) {
		objectManager := NewMockObjectManagerForTesting(ctrl)
		targetRegistrar := model_starlark.NewTargetRegistrar[object.LocalReference, model_core.CreatedObjectTree](
			ctx,
			model_starlark.NewValueCreators[model_core.CreatedObjectTree](chunkingParameters.GetReferenceFormat(), encoder),
			chunkingParameters,
			objectManager,
			&model_starlark.ValueReaders[object.LocalReference]{},
			model_core.NewSimpleMessage[object.LocalReference](model_starlark_pb.InheritableAttrsView{}),
		)
		t.Cleanup(targetRegistrar.Discard)

		labelResolver := NewMockLabelResolver(ctrl)
		labelResolver.EXPECT().GetCanonicalRepo(util.Must(label.NewCanonicalRepo("main+")), util.Must(label.NewApparentRepo("other"))).
			Return(new(util.Must(label.NewCanonicalRepo("other+"))), nil).
			AnyTimes()
		thread := newTestThread(t)
		thread.SetLocal(model_starlark.TargetRegistrarKey, targetRegistrar)
		thread.SetLocal(model_starlark.CanonicalPackageKey, util.Must(label.NewCanonicalPackage("@@main+//foo")))
		thread.SetLocal(model_starlark.LabelResolverKey, labelResolver)
		thread.SetLocal(model_starlark.ValueEncodingOptionsKey, &model_starlark.ValueEncodingOptions[object.LocalReference, model_core.CreatedObjectTree]{
			Context:                  ctx,
			ObjectCreators:           model_starlark.NewValueCreators[model_core.CreatedObjectTree](chunkingParameters.GetReferenceFormat(), encoder),
			ObjectManager:            objectManager,
			ObjectChunkingParameters: chunkingParameters,
		})
		if _, err := eval.Call(thread, alias, eval.Args{Named: []eval.NamedArg{
			{Name: "name", Value: eval.String("a")},
			{Name: "actual", Value: eval.String("//bar:baz")},
			{Name: "visibility", Value: eval.NewList(visibility)},
		}}); err != nil {
			return model_starlark_pb.PackageGroupView{}, err
		}
		return getTargetDefinition(t, targetRegistrar, "a").GetAlias().GetVisibility(), nil
	}

	for name, testCase := range map[string]struct {
		visibility     []eval.Value
		expectedLabels []string
	}{
		"Public":       {[]eval.Value{eval.String("//visibility:public")}, []string{"//visibility:public"}},
		"Private":      {[]eval.Value{eval.String("//visibility:private")}, []string{"//visibility:private"}},
		"RelativeRepo": {[]eval.Value{eval.String("//bar:__pkg__"), eval.String(":group")}, []string{"@@main+//bar:__pkg__", "@@main+//foo:group"}},
		// Only strings have a special meaning. Label objects
		// always refer to a target in a specific repo.
		"LabelObjects": {
			[]eval.Value{newLabel("@@rules+//visibility:private"), newLabel("@@rules+//visibility:public")},
			[]string{"@@rules+//visibility:private", "@@rules+//visibility:public"},
		},
		// If a repo name is provided explicitly, the label
		// refers to an actual target. It has no special
		// meaning, and may be combined with other labels.
		"OtherRepo": {
			[]eval.Value{eval.String("@other//visibility:public"), eval.String("@@main+//visibility:private")},
			[]string{"@@main+//visibility:private", "@@other+//visibility:public"},
		},
		// Labels referring to repos that don't exist should be
		// ignored. This must not cause the target to inherit
		// the default visibility.
		"NonexistentRepo": {[]eval.Value{newLabel("@@[unknown repo]//bar:__pkg__")}, []string{"//visibility:private"}},
		// An empty list is not the same as omitting the
		// argument. It must not cause the target to inherit the
		// default visibility.
		"Empty": {nil, []string{"//visibility:private"}},
	} {
		t.Run(name, func(t *testing.T) {
			visibility, err := callAlias(t, testCase.visibility...)
			require.NoError(t, err)
			protorecordtest.RequireEqual(t, newPackageGroupFromLabels(t, testCase.expectedLabels...), visibility)
		})
	}

	t.Run("InvalidCombination", func(t *testing.T) {
		// Invalid visibilities should be reported when the
		// target is declared, so that the error refers to the
		// right location in the BUILD file.
		for _, l := range []string{"//visibility:private", "//visibility:public"} {
			_, err := callAlias(t, eval.String("//bar:__pkg__"), eval.String(l))
			require.ErrorContains(t, err, "for parameter visibility: "+l+" may not be combined with other labels")

			// Whether the list is valid should not depend on
			// which repos exist.
			_, err = callAlias(t, newLabel("@@[unknown repo]//bar:__pkg__"), eval.String(l))
			require.ErrorContains(t, err, "for parameter visibility: "+l+" may not be combined with other labels")
		}
	})
}
