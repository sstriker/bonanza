package starlark_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_starlark "bonanza.build/pkg/model/starlark"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_core_spill_pb "bonanza.build/pkg/proto/model/core/spill"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

var errInjected = errors.New("injected failure")

// failingObjectManager is an ObjectManager that fails to capture one of
// the objects that is created.
type failingObjectManager struct {
	capturesUntilFailure int
}

func (om *failingObjectManager) CaptureCreatedObject(ctx context.Context, createdObject model_core.CreatedObject[model_core.NoopReferenceMetadata]) (model_core.NoopReferenceMetadata, error) {
	om.capturesUntilFailure--
	if om.capturesUntilFailure == 0 {
		return model_core.NoopReferenceMetadata{}, errInjected
	}
	return model_core.NoopReferenceMetadata{}, nil
}

func (*failingObjectManager) CaptureExistingObject(object.LocalReference) model_core.NoopReferenceMetadata {
	return model_core.NoopReferenceMetadata{}
}

func (*failingObjectManager) ReferenceObject(entry model_core.MetadataEntry[model_core.NoopReferenceMetadata]) object.LocalReference {
	return entry.LocalReference
}

// failingEncoder is an encoder that fails to encode one of the objects
// that is created.
type failingEncoder struct {
	model_encoding.DeterministicBinaryEncoder
	encodesUntilFailure int
}

func (e *failingEncoder) EncodeBinary(buf []byte, offset int) ([]byte, []byte, error) {
	e.encodesUntilFailure--
	if e.encodesUntilFailure == 0 {
		return nil, nil, errInjected
	}
	return e.DeterministicBinaryEncoder.EncodeBinary(buf, offset)
}

// fakeMessageReader is a reader that returns the same message for every
// object.
type fakeMessageReader[TMessage any] struct {
	message TMessage
}

func (r fakeMessageReader[TMessage]) ReadObject(context.Context, model_core.Decodable[object.LocalReference]) (model_core.Message[TMessage, object.LocalReference], error) {
	return model_core.NewSimpleMessage[object.LocalReference](r.message), nil
}

func (fakeMessageReader[TMessage]) GetDecodingParametersSizeBytes() int {
	return 0
}

func TestTargetRegistrarLeaks(t *testing.T) {
	// Definitions of targets and macro instances are built while
	// finalizing the TargetRegistrar and extracting targets from
	// it. If building any of these fails, all reference metadata
	// that was created up to that point should be discarded.
	type metadata = *model_core.LeakCheckingReferenceMetadata[model_core.NoopReferenceMetadata]

	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bzlFileBuiltins, buildFileBuiltins := model_starlark.GetBuiltins[object.LocalReference, metadata]()
	chunkingParameters := util.Must(chunking.NewParameters(1024, 8*1024, object.SHA256V1ReferenceFormat))
	canonicalPackage := util.Must(label.NewCanonicalPackage("@@main+//foo"))

	stringListAttrs := map[label.StarlarkIdentifier]*model_starlark.Attr[object.LocalReference, metadata]{}
	for _, name := range []string{"a", "b"} {
		stringListAttrs[util.Must(label.NewStarlarkIdentifier(name))] = model_starlark.NewAttr[object.LocalReference, metadata](
			model_starlark.NewStringListAttrType[object.LocalReference, metadata](true),
			eval.NewList(nil),
			true,
		)
	}
	ruleIdentifier := util.Must(label.NewCanonicalStarlarkIdentifier("@@rules+//:defs.bzl%my_test"))
	myTest := model_starlark.NewRule(
		&ruleIdentifier,
		model_starlark.NewStarlarkRuleDefinition[object.LocalReference, metadata](
			stringListAttrs,
			/* buildSetting = */ nil,
			/* cfg = */ nil,
			/* execGroups = */ nil,
			/* implementation = */ nil,
			/* initializer = */ nil,
			/* provides = */ nil,
			model_starlark_pb.Rule_Definition_TEST,
			/* subrules = */ nil,
		),
	)
	flagIdentifier := util.Must(label.NewCanonicalStarlarkIdentifier("@@rules+//:defs.bzl%my_flag"))
	myFlag := model_starlark.NewRule(
		&flagIdentifier,
		model_starlark.NewStarlarkRuleDefinition[object.LocalReference, metadata](
			/* attrs = */ nil,
			model_starlark.NewBuildSetting(model_starlark.NewStringListBuildSettingType[object.LocalReference, metadata](false), true),
			/* cfg = */ nil,
			/* execGroups = */ nil,
			/* implementation = */ nil,
			/* initializer = */ nil,
			/* provides = */ nil,
			model_starlark_pb.Rule_Definition_NON_EXECUTABLE,
			/* subrules = */ nil,
		),
	)
	macroIdentifier := util.Must(label.NewCanonicalStarlarkIdentifier("@@rules+//:defs.bzl%my_macro"))
	myMacro := model_starlark.NewMacro(
		&macroIdentifier,
		model_starlark.NewStarlarkMacroDefinition[object.LocalReference, metadata](stringListAttrs, nil, false),
	)

	// Use lists that are large enough to be stored in separate
	// objects, so that definitions contain references.
	newList := func(format string) eval.Value {
		var elements []eval.Value
		for i := range 50 {
			elements = append(elements, eval.String(fmt.Sprintf(format, i)))
		}
		return eval.NewList(elements)
	}
	stringsA, stringsB := newList("a%d"+strings.Repeat("x", 50)), newList("b%d"+strings.Repeat("x", 50))
	labels := newList("//p%d" + strings.Repeat("x", 50) + ":__pkg__")
	constraints := newList("//c%d" + strings.Repeat("x", 50))

	// The package inherits a visibility from repo() that is stored
	// in a separate object.
	defaultInheritableAttrs := model_core.NewMessage(
		model_core.MustBuildView[model_starlark_pb.InheritableAttrsView]((&model_starlark_pb.InheritableAttrsBuilder{}).
			SetVisibility((&model_starlark_pb.PackageGroupBuilder{}).
				SetTree((&model_starlark_pb.PackageGroup_SubpackagesBuilder{}).
					SetOverrides((&model_core_spill_pb.SpillableListBuilder[model_starlark_pb.PackageGroup_SubpackagesView, model_starlark_pb.PackageGroup_PackageNodeView]{}).
						SetSpilled((&model_core_pb.DecodableReferenceBuilder{}).
							SetReference(new(model_core_pb.Reference(0))).Build()).Build()).Build()).Build())),
		object.OutgoingReferencesList[object.LocalReference]{
			object.MustNewSHA256V1LocalReference("629db2c2c2a8ae9445ffed22cbf2f3b5a89d7062a7eb4cbdf369217b10e99838", 1337, 0, 0, 0),
		},
	)
	// Contents of the visibility, as observed when adding packages
	// to it. It is large enough to be stored in separate objects.
	var overrides []*model_starlark_pb.PackageGroup_PackageNodeBuilder
	for i := range 50 {
		overrides = append(overrides, (&model_starlark_pb.PackageGroup_PackageNodeBuilder{}).
			SetLeaf((&model_starlark_pb.PackageGroup_PackageBuilder{}).
				SetComponent(fmt.Sprintf("repo%02d+", i)).
				SetIncludePackage(true).
				SetSubpackages((&model_starlark_pb.PackageGroup_SubpackagesBuilder{}).Build()).Build()))
	}
	overridesList := (&list_pb.ListBuilder[model_starlark_pb.PackageGroup_PackageNodeView]{}).
		SetElements(protorecord.BuildAll(overrides))
	valueReaders := &model_starlark.ValueReaders[object.LocalReference]{
		PackageGroupPackage: fakeMessageReader[list_pb.ListView[model_starlark_pb.PackageGroup_PackageNodeView]]{
			message: model_core.MustBuildView[list_pb.ListView[model_starlark_pb.PackageGroup_PackageNodeView]](overridesList),
		},
		PackageGroupSubpackages: fakeMessageReader[model_starlark_pb.PackageGroup_SubpackagesView]{
			message: model_core.MustBuildView[model_starlark_pb.PackageGroup_SubpackagesView]((&model_starlark_pb.PackageGroup_SubpackagesBuilder{}).
				SetOverrides((&model_core_spill_pb.SpillableListBuilder[model_starlark_pb.PackageGroup_SubpackagesView, model_starlark_pb.PackageGroup_PackageNodeView]{}).
					SetInline(overridesList.Build()).Build())),
		},
	}

	native := bzlFileBuiltins["native"].(eval.HasAttrs)
	getNative := func(name string) eval.Value {
		return util.Must(native.Attr(newTestThread(t), name))
	}
	name := func(value string) eval.NamedArg {
		return eval.NamedArg{Name: "name", Value: eval.String(value)}
	}
	actual := eval.NamedArg{Name: "actual", Value: eval.String("//:actual")}
	visibility := eval.NamedArg{Name: "visibility", Value: labels}
	attrA := eval.NamedArg{Name: "a", Value: stringsA}
	attrB := eval.NamedArg{Name: "b", Value: stringsB}
	constraintsArg := eval.NamedArg{Name: "target_compatible_with", Value: constraints}
	type call struct {
		function eval.Value
		kwargs   []eval.NamedArg
	}
	calls := []call{
		// Without "visibility", so that the default is used.
		{getNative("alias"), []eval.NamedArg{name("alias1"), actual, constraintsArg}},
		{myTest, []eval.NamedArg{name("test1"), attrA, attrB, constraintsArg, {Name: "args", Value: stringsA}}},
		{myMacro, []eval.NamedArg{name("macro1"), attrA, attrB}},
		{myMacro, []eval.NamedArg{name("macro1_nested1"), attrA, attrB}},
		// With "visibility".
		{getNative("alias"), []eval.NamedArg{name("alias2"), actual, constraintsArg, visibility}},
		{getNative("exports_files"), []eval.NamedArg{{Name: "srcs", Value: eval.NewList([]eval.Value{eval.String("file")})}, visibility}},
		{getNative("label_setting"), []eval.NamedArg{name("label_setting"), {Name: "build_setting_default", Value: eval.String("//:actual")}, visibility}},
		{getNative("test_suite"), []eval.NamedArg{name("test_suite"), visibility}},
		{myFlag, []eval.NamedArg{name("flag"), {Name: "build_setting_default", Value: stringsA}, visibility}},
		{myTest, []eval.NamedArg{name("test2"), attrA, attrB, visibility}},
		{myMacro, []eval.NamedArg{name("macro1_nested2"), attrA, attrB, visibility}},
		{myMacro, []eval.NamedArg{name("macro2"), attrA, attrB, visibility}},
	}
	// declareAndExtract declares all targets and macro instances,
	// finalizes the TargetRegistrar and extracts everything.
	declareAndExtract := func(t *testing.T, callPackage bool, encoder model_encoding.DeterministicBinaryEncoder, objectManager model_core.ObjectManager[object.LocalReference, metadata]) error {
		targetRegistrar := model_starlark.NewTargetRegistrar[object.LocalReference, metadata](
			ctx,
			model_starlark.NewValueCreators[metadata](chunkingParameters.GetReferenceFormat(), encoder),
			newTestSuiteTestCreator[metadata](chunkingParameters.GetReferenceFormat(), encoder),
			chunkingParameters,
			objectManager,
			valueReaders,
			defaultInheritableAttrs,
		)
		defer targetRegistrar.Discard()

		valueEncodingOptions := &model_starlark.ValueEncodingOptions[object.LocalReference, metadata]{
			Context:                  ctx,
			ObjectCreators:           model_starlark.NewValueCreators[metadata](chunkingParameters.GetReferenceFormat(), encoder),
			ObjectManager:            objectManager,
			ObjectChunkingParameters: chunkingParameters,
		}
		thread := newTestThread(t)
		thread.SetLocal(model_starlark.TargetRegistrarKey, targetRegistrar)
		thread.SetLocal(model_starlark.CanonicalPackageKey, canonicalPackage)
		thread.SetLocal(model_starlark.LabelResolverKey, NewMockLabelResolver(ctrl))
		thread.SetLocal(model_starlark.ValueEncodingOptionsKey, valueEncodingOptions)
		for _, c := range calls {
			if _, err := eval.Call(thread, c.function, eval.Args{Named: c.kwargs}); err != nil {
				return err
			}
		}
		if callPackage {
			// package() may only be called from within a file.
			if _, err := execBzlFile(
				thread,
				util.Must(label.NewCanonicalLabel("@@main+//foo:BUILD.bazel")),
				"package(default_visibility = labels)",
				map[string]eval.Value{
					"labels":  labels,
					"package": buildFileBuiltins["package"],
				},
			); err != nil {
				return err
			}
		}
		if err := targetRegistrar.Finalize(canonicalPackage, valueEncodingOptions); err != nil {
			return err
		}
		for _, name := range targetRegistrar.GetTargetNames() {
			definition, err := targetRegistrar.GetAndRemoveTarget(name)
			if err != nil {
				return err
			}
			definition.Discard()
		}
		// Only extract one of the macro expansion contexts. The
		// other one should be released by Discard().
		macroExpansionContext := targetRegistrar.GetAndRemoveMacroExpansionContext("macro1")
		macroExpansionContext.Discard()
		return nil
	}

	for packageName, callPackage := range map[string]bool{
		"WithoutPackage": false,
		"WithPackage":    true,
	} {
		// Let each of the attempts to encode or capture an
		// object fail, until all of them succeed.
		for failureName, newFailure := range map[string]func(attempt int) (*failingEncoder, *failingObjectManager){
			"Encode": func(attempt int) (*failingEncoder, *failingObjectManager) {
				return &failingEncoder{encodesUntilFailure: attempt}, &failingObjectManager{}
			},
			"Capture": func(attempt int) (*failingEncoder, *failingObjectManager) {
				return &failingEncoder{}, &failingObjectManager{capturesUntilFailure: attempt}
			},
		} {
			t.Run(packageName+"/"+failureName, func(t *testing.T) {
				for attempt := 1; ; attempt++ {
					encoder, baseObjectManager := newFailure(attempt)
					encoder.DeterministicBinaryEncoder = model_encoding.NewChainedDeterministicBinaryEncoder(nil)
					objectManager := model_core.NewLeakCheckingObjectManager[object.LocalReference, model_core.NoopReferenceMetadata](baseObjectManager, true)
					err := declareAndExtract(t, callPackage, encoder, objectManager)
					require.Zero(t, objectManager.GetCurrentValidMetadataCount(), "attempt %d: %s", attempt, objectManager.FormatLeaks())
					if err == nil {
						// Ensure that the definitions
						// are large enough to require
						// the creation of many objects.
						require.Greater(t, attempt, 40)
						break
					}
					require.ErrorContains(t, err, errInjected.Error())
				}
			})
		}
	}
}
