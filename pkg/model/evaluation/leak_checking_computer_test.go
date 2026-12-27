package evaluation_test

import (
	"context"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/reflection"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type leakCheckingTestMetadata = *model_core.LeakCheckingReferenceMetadata[model_core.NoopReferenceMetadata]

// leakCheckingTestComputer captures an object, leaks its reference
// metadata and fails with a given error.
type leakCheckingTestComputer struct {
	model_evaluation.Computer[object.LocalReference, leakCheckingTestMetadata]
	err error
}

func (c leakCheckingTestComputer) ComputeValue(ctx context.Context, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference], e model_evaluation.Environment[object.LocalReference, leakCheckingTestMetadata]) (model_core.PatchedMessage[protorecord.Built[protorecord.Message], leakCheckingTestMetadata], error) {
	e.CaptureExistingObject(object.MustNewSHA256V1LocalReference("185e3ff1d1d2c9fd0a5b27bf4c9fe3f3a1f5f4f2f1a4d8c2b6e0a9d7c5b3a191", 100, 0, 0, 0))
	return model_core.PatchedMessage[protorecord.Built[protorecord.Message], leakCheckingTestMetadata]{}, c.err
}

// leakCheckingTestEnvironment provides the object management that the
// leak checking computer forwards to the environment.
type leakCheckingTestEnvironment struct {
	model_evaluation.Environment[object.LocalReference, model_core.NoopReferenceMetadata]
}

func (leakCheckingTestEnvironment) CaptureExistingObject(reference object.LocalReference) model_core.NoopReferenceMetadata {
	return model_core.NoopReferenceMetadata{}
}

func TestLeakCheckingComputer(t *testing.T) {
	registry := util.Must(reflection.NewRegistry(wellknown.WrappersFileDescriptor))

	t.Run("MissingDependency", func(t *testing.T) {
		// RecursiveComputer only retries keys whose error is
		// ErrMissingDependency, so the error should still be
		// one.
		computer := model_evaluation.NewLeakCheckingComputer[object.LocalReference, model_core.NoopReferenceMetadata](
			leakCheckingTestComputer{err: model_evaluation.ErrMissingDependency},
			registry,
			object.SHA256V1ReferenceFormat,
			/* captureStackTraces = */ false,
		)
		_, err := computer.ComputeValue(context.Background(), cacheTestKey(1), leakCheckingTestEnvironment{})
		require.ErrorIs(t, err, model_evaluation.ErrMissingDependency)
		require.EqualError(t, err, "leaked 1 metadata values after failing with error: missing dependency")
	})

	t.Run("StatusCode", func(t *testing.T) {
		// The error should keep its status code, and still
		// report the leak.
		computer := model_evaluation.NewLeakCheckingComputer[object.LocalReference, model_core.NoopReferenceMetadata](
			leakCheckingTestComputer{err: status.Error(codes.InvalidArgument, "Invalid key")},
			registry,
			object.SHA256V1ReferenceFormat,
			/* captureStackTraces = */ false,
		)
		_, err := computer.ComputeValue(context.Background(), cacheTestKey(1), leakCheckingTestEnvironment{})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.EqualError(t, err, "leaked 1 metadata values after failing with error: rpc error: code = InvalidArgument desc = Invalid key")
	})
}
