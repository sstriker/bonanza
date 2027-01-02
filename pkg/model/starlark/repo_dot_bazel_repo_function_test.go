package starlark_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	"bonanza.build/pkg/label"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

// parseRepoDotBazel parses the REPO.bazel file of repo @@foo+.
func parseRepoDotBazel[TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	encoder model_encoding.DeterministicBinaryEncoder,
	contents string,
	objectCapturer model_core.ObjectCapturer[object.LocalReference, TMetadata],
	labelResolver label.Resolver,
) (model_core.PatchedMessage[*model_starlark_pb.InheritableAttrsBuilder, TMetadata], error) {
	thread := eval.NewThread(ctx, eval.Universe())
	thread.SetLocal(model_starlark.LabelResolverKey, labelResolver)

	return model_starlark.ParseRepoDotBazel(
		thread,
		contents,
		util.Must(label.NewCanonicalLabel("@@foo+//:REPO.bazel")),
		model_starlark.NewValueCreators[TMetadata](util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1)), encoder),
		util.Must(chunking.NewParameters(1024, 8*1024, util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1)))),
		objectCapturer,
	)
}

func TestParseRepoDotBazel(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)

	encoder := NewMockDeterministicBinaryEncoder(ctrl)
	encoder.EXPECT().GetDecodingParametersSizeBytes().Return(0).AnyTimes()

	t.Run("Empty", func(t *testing.T) {
		// If no calls to repo() are made, the resulting
		// attributes should be identical to the constant
		// message value we provide.
		labelResolver := NewMockLabelResolver(ctrl)

		defaultAttrs, err := parseRepoDotBazel(
			ctx,
			encoder,
			"",
			model_core.ObjectManager[object.LocalReference, model_core.ReferenceMetadata](nil),
			labelResolver,
		)
		require.NoError(t, err)
		protorecordtest.RequireEqual(t, (&model_starlark_pb.InheritableAttrsBuilder{}).
			SetVisibility((&model_starlark_pb.PackageGroupBuilder{}).
				SetTree((&model_starlark_pb.PackageGroup_SubpackagesBuilder{}).Build()).Build()), defaultAttrs.Message)
	})

	t.Run("NoArguments", func(t *testing.T) {
		// It should be valid to call repo() without any
		// arguments. In that case the returned attributes
		// should also be equal to the default.
		labelResolver := NewMockLabelResolver(ctrl)

		defaultAttrs, err := parseRepoDotBazel(
			ctx,
			encoder,
			"repo()",
			model_core.ObjectManager[object.LocalReference, model_core.ReferenceMetadata](nil),
			labelResolver,
		)
		require.NoError(t, err)
		protorecordtest.RequireEqual(t, (&model_starlark_pb.InheritableAttrsBuilder{}).
			SetVisibility((&model_starlark_pb.PackageGroupBuilder{}).
				SetTree((&model_starlark_pb.PackageGroup_SubpackagesBuilder{}).Build()).Build()), defaultAttrs.Message)
	})

	t.Run("IgnoreDirectories", func(t *testing.T) {
		// Calls to ignore_directories() should have no effect
		// on the default inheritable attributes.
		labelResolver := NewMockLabelResolver(ctrl)

		defaultAttrs, err := parseRepoDotBazel(
			ctx,
			encoder,
			`ignore_directories([".git"])`,
			model_core.ObjectManager[object.LocalReference, model_core.ReferenceMetadata](nil),
			labelResolver,
		)
		require.NoError(t, err)
		protorecordtest.RequireEqual(t, (&model_starlark_pb.InheritableAttrsBuilder{}).
			SetVisibility((&model_starlark_pb.PackageGroupBuilder{}).
				SetTree((&model_starlark_pb.PackageGroup_SubpackagesBuilder{}).Build()).Build()), defaultAttrs.Message)
	})

	t.Run("RedundantCalls", func(t *testing.T) {
		// Calling repo() times is not permitted.
		labelResolver := NewMockLabelResolver(ctrl)

		_, err := parseRepoDotBazel(
			ctx,
			encoder,
			"repo()\nrepo()",
			model_core.ObjectManager[object.LocalReference, model_core.ReferenceMetadata](nil),
			labelResolver,
		)
		require.EqualError(t, err, "repo: function can only be invoked once")
	})

	t.Run("ApplicableLicensesAndPackageMetadata", func(t *testing.T) {
		// default_applicable_licenses is an alias of
		// default_package_metadata. It's not possible to
		// provide both arguments at once.
		labelResolver := NewMockLabelResolver(ctrl)

		_, err := parseRepoDotBazel(
			ctx,
			encoder,
			`repo(
				default_applicable_licenses = ["//:license"],
				default_package_metadata = ["//:metadata"],
			)`,
			model_core.ObjectManager[object.LocalReference, model_core.ReferenceMetadata](nil),
			labelResolver,
		)
		require.EqualError(t, err, "repo: default_applicable_licenses and default_package_metadata are mutually exclusive")
	})

	t.Run("AllArguments", func(t *testing.T) {
		// Example invocation where all supported arguments are
		// provided. The value of "licenses" should be ignored.
		objectManager := NewMockObjectManagerForTesting(ctrl)
		objectManager.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).AnyTimes()
		labelResolver := NewMockLabelResolver(ctrl)

		defaultAttrs, err := parseRepoDotBazel(
			ctx,
			encoder,
			`repo(
				default_deprecation = "All code in this repository is deprecated.",
				default_package_metadata = ["//:metadata"],
				default_testonly = True,
				default_visibility = [
					"//somepackage:__pkg__",
				],
				licenses = ["notice"],
			)`,
			objectManager,
			labelResolver,
		)
		require.NoError(t, err)
		protorecordtest.RequireEqual(t, (&model_starlark_pb.InheritableAttrsBuilder{}).
			SetDeprecation("All code in this repository is deprecated.").
			SetPackageMetadata(protorecord.BuildRepeatedString("@@foo+//:metadata")).
			SetTestonly(true).
			SetVisibility((&model_starlark_pb.PackageGroupBuilder{}).
				SetTree(newSubpackages(
					false,
					newPackage("foo+", false, newSubpackages(
						false,
						newPackage("somepackage", true, newSubpackages(false)),
					)),
				)).Build()), defaultAttrs.Message)
	})

	t.Run("FailureAfterRepo", func(t *testing.T) {
		// If evaluation fails after repo() has been called, the
		// attributes provided to it should be discarded. Use a
		// default visibility that is large enough to be stored
		// in separate objects, so that they contain references.
		encoder := model_encoding.NewChainedDeterministicBinaryEncoder(nil)
		objectManager := model_core.NewLeakCheckingObjectManager[object.LocalReference, model_core.NoopReferenceMetadata](discardingObjectManager{}, true)
		var contents strings.Builder
		contents.WriteString("repo(default_visibility = [\n")
		for i := range 100 {
			fmt.Fprintf(&contents, "    \"//package%d:__pkg__\",\n", i)
		}
		contents.WriteString("])\n")

		defaultAttrs, err := parseRepoDotBazel(ctx, encoder, contents.String(), objectManager, NewMockLabelResolver(ctrl))
		require.NoError(t, err)
		require.NotZero(t, objectManager.GetCurrentValidMetadataCount())
		defaultAttrs.Discard()
		require.Zero(t, objectManager.GetCurrentValidMetadataCount(), objectManager.FormatLeaks())

		_, err = parseRepoDotBazel(ctx, encoder, contents.String()+"repo()\n", objectManager, NewMockLabelResolver(ctrl))
		require.EqualError(t, err, "repo: function can only be invoked once")
		require.Zero(t, objectManager.GetCurrentValidMetadataCount(), objectManager.FormatLeaks())
	})
}
