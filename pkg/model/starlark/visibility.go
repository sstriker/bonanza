package starlark

import (
	"context"
	"fmt"

	"bonanza.build/pkg/encoding/protorecord"
	pg_label "bonanza.build/pkg/label"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/starlark/syntax"
	"bonanza.build/pkg/starlark/unpack"
	"bonanza.build/pkg/storage/object"
)

// MacroVisibility is the value of the "visibility" argument that is
// provided to the implementation function of a symbolic macro. It is
// opaque, as its only purpose is to be forwarded to the targets and
// macro instances declared by the macro. As the implementation function
// only has access to the visibility of the macro instance that is being
// expanded, the actual visibility is tracked by TargetRegistrar.
type MacroVisibility struct{}

var _ eval.Value = MacroVisibility{}

// Repr writes the representation of a Starlark macro visibility
// object.
func (MacroVisibility) Repr(_ *eval.Thread, p *eval.Printer) error {
	p.WriteString("<visibility>")
	return nil
}

// Type returns the type name of Starlark macro visibility objects.
func (MacroVisibility) Type() string {
	return "visibility"
}

// Truth returns whether a Starlark macro visibility object is "truthy"
// or "falsy". These objects are always "truthy".
func (MacroVisibility) Truth(*eval.Thread) (bool, error) {
	return true, nil
}

// visibilityArgument contains the value of a "visibility" argument that
// is provided to a function that declares a target or macro instance,
// or of the default visibility that is provided to repo() or package().
// It is nil if no visibility is provided explicitly.
type visibilityArgument[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	getPackageGroup(ctx context.Context, creators *ValueCreators[TMetadata], chunkingParameters chunking.Parameters, objectCapturer model_core.ObjectCapturer[TReference, TMetadata]) (model_core.PatchedMessage[protorecord.Built[model_starlark_pb.PackageGroupView], TMetadata], error)
}

// publicVisibilityArgument is the value of a "visibility" argument that
// is set to ["//visibility:public"].
type publicVisibilityArgument[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct{}

func (publicVisibilityArgument[TReference, TMetadata]) getPackageGroup(context.Context, *ValueCreators[TMetadata], chunking.Parameters, model_core.ObjectCapturer[TReference, TMetadata]) (model_core.PatchedMessage[protorecord.Built[model_starlark_pb.PackageGroupView], TMetadata], error) {
	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_starlark_pb.PackageGroupBuilder{}).
			SetTree((&model_starlark_pb.PackageGroup_SubpackagesBuilder{}).SetIncludeSubpackages(true).Build()).
			Build(),
	), nil
}

// specificVisibilityArgument is the value of a "visibility" argument
// that is set to a list of labels of packages and package groups. The
// list is empty if the visibility is private. This is the case if it is
// set to [] or ["//visibility:private"], or if none of the labels refer
// to a repo that exists.
type specificVisibilityArgument[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	labels []pg_label.CanonicalLabel
}

func (v specificVisibilityArgument[TReference, TMetadata]) getPackageGroup(ctx context.Context, creators *ValueCreators[TMetadata], chunkingParameters chunking.Parameters, objectCapturer model_core.ObjectCapturer[TReference, TMetadata]) (model_core.PatchedMessage[protorecord.Built[model_starlark_pb.PackageGroupView], TMetadata], error) {
	group, err := NewPackageGroupFromVisibility[TMetadata](ctx, v.labels, creators, chunkingParameters, objectCapturer)
	if err != nil {
		return model_core.PatchedMessage[protorecord.Built[model_starlark_pb.PackageGroupView], TMetadata]{}, err
	}
	return model_core.BuildPatched(group), nil
}

// labelListVisibilityUnpackerInto is an unpacker for visibilities that
// are provided in the form of a list of labels.
//
// Only the strings "//visibility:private" and "//visibility:public"
// have a special meaning. Other labels having the same package path and
// target name (e.g., "@repo//visibility:public") refer to an actual
// target. This includes Label objects, as these always refer to a
// target in a specific repo.
type labelListVisibilityUnpackerInto[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	labelUnpackerInto unpack.UnpackerInto[pg_label.ResolvedLabel]

	// If set, the package to which the target or macro instance is
	// always visible, in addition to the packages that are provided
	// explicitly. For macro instances this is the package from
	// which the macro is called. For targets and macro instances
	// declared within symbolic macros this is the package
	// containing the macro's definition.
	//
	// As this package is combined with the ones that are provided,
	// "//visibility:private" and "//visibility:public" may also be
	// combined with other labels.
	callerPackage *pg_label.CanonicalPackage
}

func (ui labelListVisibilityUnpackerInto[TReference, TMetadata]) UnpackInto(thread *eval.Thread, v eval.Value, dst *visibilityArgument[TReference, TMetadata]) error {
	var elements []eval.Value
	if err := unpack.List(unpack.Any).UnpackInto(thread, v, &elements); err != nil {
		return err
	}
	isPublic := false
	labels := make([]pg_label.CanonicalLabel, 0, len(elements)+1)
	for i, element := range elements {
		if s, ok, err := eval.AsString(thread, element); err != nil {
			return fmt.Errorf("at index %d: %w", i, err)
		} else if ok && (s == "//visibility:private" || s == "//visibility:public") {
			if len(elements) > 1 && ui.callerPackage == nil {
				return fmt.Errorf("%s may not be combined with other labels", s)
			}
			if s == "//visibility:public" {
				isPublic = true
			}
			continue
		}

		var resolvedLabel pg_label.ResolvedLabel
		if err := ui.labelUnpackerInto.UnpackInto(thread, element, &resolvedLabel); err != nil {
			return fmt.Errorf("at index %d: %w", i, err)
		}
		canonicalLabel, err := resolvedLabel.AsCanonical()
		if err != nil {
			// Label points to an invalid repo. For
			// consistency with Bazel, discard the entry.
			//
			// TODO: Maybe we should record that this
			// happened as part of the resulting
			// PackageGroup? That way we can improve
			// visibility related error messages to state
			// that this may be caused by invalid labels.
			continue
		}
		labels = append(labels, canonicalLabel)
	}

	if isPublic {
		*dst = publicVisibilityArgument[TReference, TMetadata]{}
		return nil
	}
	if ui.callerPackage != nil {
		labels = append(labels, ui.callerPackage.AppendTargetName(visibilityPackageTargetName))
	}
	*dst = specificVisibilityArgument[TReference, TMetadata]{labels: labels}
	return nil
}

func (ui labelListVisibilityUnpackerInto[TReference, TMetadata]) Canonicalize(thread *eval.Thread, v eval.Value) (eval.Value, error) {
	var visibility visibilityArgument[TReference, TMetadata]
	if err := ui.UnpackInto(thread, v, &visibility); err != nil {
		return nil, err
	}
	return v, nil
}

func (labelListVisibilityUnpackerInto[TReference, TMetadata]) GetConcatenationOperator() syntax.Token {
	return 0
}

// macroVisibilityArgument is the value of a "visibility" argument that
// is provided within a symbolic macro. It corresponds to the visibility
// that was provided to the macro's implementation function.
type macroVisibilityArgument[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	valueReaders      *ValueReaders[TReference]
	visibility        model_core.Message[model_starlark_pb.PackageGroupView, TReference]
	definitionPackage pg_label.CanonicalPackage
}

func (v macroVisibilityArgument[TReference, TMetadata]) getPackageGroup(ctx context.Context, creators *ValueCreators[TMetadata], chunkingParameters chunking.Parameters, objectCapturer model_core.ObjectCapturer[TReference, TMetadata]) (model_core.PatchedMessage[protorecord.Built[model_starlark_pb.PackageGroupView], TMetadata], error) {
	// Targets and macro instances declared by symbolic macros are
	// always visible to the package containing the macro's
	// definition.
	return AddPackageToPackageGroup(ctx, v.valueReaders, v.visibility, v.definitionPackage, creators, chunkingParameters, objectCapturer)
}

// macroVisibilityUnpackerInto is an unpacker for visibilities that are
// provided within symbolic macros. In addition to lists of labels, these
// can be set to the visibility that was provided to the macro's
// implementation function.
type macroVisibilityUnpackerInto[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	macroVisibility       macroVisibilityArgument[TReference, TMetadata]
	labelListUnpackerInto labelListVisibilityUnpackerInto[TReference, TMetadata]
}

func (ui macroVisibilityUnpackerInto[TReference, TMetadata]) UnpackInto(thread *eval.Thread, v eval.Value, dst *visibilityArgument[TReference, TMetadata]) error {
	switch v.(type) {
	case eval.NoneType:
		*dst = nil
		return nil
	case MacroVisibility:
		*dst = ui.macroVisibility
		return nil
	default:
		return ui.labelListUnpackerInto.UnpackInto(thread, v, dst)
	}
}

func (ui macroVisibilityUnpackerInto[TReference, TMetadata]) Canonicalize(thread *eval.Thread, v eval.Value) (eval.Value, error) {
	var visibility visibilityArgument[TReference, TMetadata]
	if err := ui.UnpackInto(thread, v, &visibility); err != nil {
		return nil, err
	}
	return v, nil
}

func (macroVisibilityUnpackerInto[TReference, TMetadata]) GetConcatenationOperator() syntax.Token {
	return 0
}
