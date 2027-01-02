package starlark

import (
	"context"
	"fmt"

	"bonanza.build/pkg/dotbazel"
	"bonanza.build/pkg/encoding/protorecord"
	pg_label "bonanza.build/pkg/label"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/starlark/unpack"
	"bonanza.build/pkg/storage/object"
)

// NewDefaultInheritableAttrsBuilder builds the inherited defaults used
// when neither repo() nor package() has provided any.
func NewDefaultInheritableAttrsBuilder() *model_starlark_pb.InheritableAttrsBuilder {
	return (&model_starlark_pb.InheritableAttrsBuilder{}).SetVisibility((&model_starlark_pb.PackageGroupBuilder{}).SetTree((&model_starlark_pb.PackageGroup_SubpackagesBuilder{}).Build()).Build())
}

// ParseRepoDotBazel parses a REPO.bazel file, and returns the default
// inheritable attributes that are provided to repo(). If the file does
// not call repo(), the attributes returned by
// NewDefaultInheritableAttrsBuilder() are used. The repo() function may
// only be invoked once. Calls to ignore_directories() are discarded.
//
// Labels provided as strings are resolved using the label resolver that
// is stored in the thread under LabelResolverKey.
func ParseRepoDotBazel[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	thread *eval.Thread,
	contents string,
	filename pg_label.CanonicalLabel,
	creators *ValueCreators[TMetadata],
	chunkingParameters chunking.Parameters,
	objectCapturer model_core.ObjectCapturer[TReference, TMetadata],
) (model_core.PatchedMessage[*model_starlark_pb.InheritableAttrsBuilder, TMetadata], error) {
	var defaultAttrs model_core.PatchedMessage[*model_starlark_pb.InheritableAttrsBuilder, TMetadata]
	if err := dotbazel.ParseRepo(
		thread,
		contents,
		filename,
		dotbazel.DiscardCall,
		func(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
			if defaultAttrs.IsSet() {
				return nil, fmt.Errorf("%s: function can only be invoked once", b.Name())
			}
			newDefaultAttrs, err := getDefaultInheritableAttrs[TReference, TMetadata](
				thread.Context(),
				thread,
				b,
				args,
				model_core.NewSimpleMessage[TReference](protorecord.ToView(NewDefaultInheritableAttrsBuilder().Build())),
				creators,
				chunkingParameters,
				objectCapturer,
			)
			if err != nil {
				return nil, err
			}
			defaultAttrs = newDefaultAttrs
			return eval.None, nil
		},
	); err != nil {
		// Evaluation may fail after repo() has been called.
		defaultAttrs.Discard()
		return model_core.PatchedMessage[*model_starlark_pb.InheritableAttrsBuilder, TMetadata]{}, err
	}
	if !defaultAttrs.IsSet() {
		return model_core.NewSimplePatchedMessage[TMetadata](NewDefaultInheritableAttrsBuilder()), nil
	}
	return defaultAttrs, nil
}

// getDefaultInheritableAttrs parses the arguments provided to
// REPO.bazel's repo() function or BUILD.bazel's package() function.
//
// The value of "licenses" is ignored. Unlike Bazel, we don't validate it
// or expose it through query and the "licenses" attribute of targets.
// It has been superseded by "default_package_metadata".
func getDefaultInheritableAttrs[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	thread *eval.Thread,
	b *eval.Builtin,
	args eval.Args,
	previousInheritableAttrs model_core.Message[model_starlark_pb.InheritableAttrsView, TReference],
	creators *ValueCreators[TMetadata],
	chunkingParameters chunking.Parameters,
	objectCapturer model_core.ObjectCapturer[TReference, TMetadata],
) (model_core.PatchedMessage[*model_starlark_pb.InheritableAttrsBuilder, TMetadata], error) {
	if len(args.Positional) > 0 {
		return model_core.PatchedMessage[*model_starlark_pb.InheritableAttrsBuilder, TMetadata]{}, fmt.Errorf("%s: got %d positional arguments, want 0", b.Name(), len(args.Positional))
	}

	// Arguments that are pointers are inherited if they are not
	// provided.
	var applicableLicenses *[]string
	deprecation := previousInheritableAttrs.Message.GetDeprecation()
	var packageMetadata *[]string
	testOnly := previousInheritableAttrs.Message.GetTestonly()
	var visibility visibilityArgument[TReference, TMetadata]
	canonicalPackage, err := CurrentFilePackage(thread)
	if err != nil {
		return model_core.PatchedMessage[*model_starlark_pb.InheritableAttrsBuilder, TMetadata]{}, err
	}
	labelUnpackerInto := NewLabelOrStringUnpackerInto[TReference, TMetadata](canonicalPackage)
	labelStringListUnpackerInto := unpack.List(unpack.Stringer(labelUnpackerInto))
	var features []string
	var licenses []string
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"default_applicable_licenses?", unpack.Bind(&applicableLicenses, unpack.Pointer(labelStringListUnpackerInto)),
		"default_deprecation?", unpack.Bind(&deprecation, unpack.String),
		"default_package_metadata?", unpack.Bind(&packageMetadata, unpack.Pointer(labelStringListUnpackerInto)),
		"default_testonly?", unpack.Bind(&testOnly, unpack.Bool),
		"default_visibility?", unpack.Bind[visibilityArgument[TReference, TMetadata]](&visibility, labelListVisibilityUnpackerInto[TReference, TMetadata]{labelUnpackerInto: labelUnpackerInto}),
		"features?", unpack.Bind(&features, unpack.List(unpack.String)),
		"licenses?", unpack.Bind(&licenses, unpack.List(unpack.String)),
	); err != nil {
		return model_core.PatchedMessage[*model_starlark_pb.InheritableAttrsBuilder, TMetadata]{}, err
	}

	// default_applicable_licenses is an alias for default_package_metadata.
	if applicableLicenses != nil {
		if packageMetadata != nil {
			return model_core.PatchedMessage[*model_starlark_pb.InheritableAttrsBuilder, TMetadata]{}, fmt.Errorf("%s: default_applicable_licenses and default_package_metadata are mutually exclusive", b.Name())
		}
		packageMetadata = applicableLicenses
	}
	if packageMetadata == nil {
		packageMetadata = new(previousInheritableAttrs.Message.GetPackageMetadata().ToSlice())
	}

	// Features provided to package() are merged on top of the
	// ones provided to repo().
	previousFeatures, err := NewFeatureSet(
		previousInheritableAttrs.Message.GetEnabledFeatures().ToSlice(),
		previousInheritableAttrs.Message.GetDisabledFeatures().ToSlice(),
	)
	if err != nil {
		return model_core.PatchedMessage[*model_starlark_pb.InheritableAttrsBuilder, TMetadata]{}, fmt.Errorf("%s: %w", b.Name(), err)
	}
	mergedFeatures := previousFeatures.Merge(ParseFeatures(features))

	patcher := model_core.NewReferencePatcher[TMetadata]()
	var visibilityPackageGroup protorecord.Built[model_starlark_pb.PackageGroupView]
	if visibility != nil {
		group, err := visibility.getPackageGroup(ctx, creators, chunkingParameters, objectCapturer)
		if err != nil {
			return model_core.PatchedMessage[*model_starlark_pb.InheritableAttrsBuilder, TMetadata]{}, err
		}
		visibilityPackageGroup = group.Merge(patcher)
	} else {
		visibilityPackageGroup = model_core.Patch(objectCapturer, model_core.Nested(previousInheritableAttrs, previousInheritableAttrs.Message.GetVisibility())).Merge(patcher)
	}

	return model_core.NewPatchedMessage(
		(&model_starlark_pb.InheritableAttrsBuilder{}).
			SetDeprecation(deprecation).
			SetDisabledFeatures(protorecord.BuildRepeatedString(mergedFeatures.GetDisabled()...)).
			SetEnabledFeatures(protorecord.BuildRepeatedString(mergedFeatures.GetEnabled()...)).
			SetPackageMetadata(protorecord.BuildRepeatedString(*packageMetadata...)).
			SetTestonly(testOnly).
			SetVisibility(visibilityPackageGroup),
		patcher,
	), nil
}
