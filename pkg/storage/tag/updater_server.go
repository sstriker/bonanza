package tag

import (
	"context"

	"bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/protobuf/types/known/emptypb"
)

type updaterServer struct {
	updater          Updater[object.Namespace, []byte]
	clusterWatermark *object.Watermark
	verifySignatures bool
}

// NewUpdaterServer creates a gRPC server that is capable of creating or
// updating existing tags contained in the tag store. This is used by
// storage shards to accept updates from storage frontends.
//
// Requests are required to contain a lease validation context, which
// is processed by clusterWatermark.
//
// If verifySignatures is false, signatures of values are not verified
// before they are stored. This means that any party that is able to
// reach this server is able to store values that clients reject.
func NewUpdaterServer(updater Updater[object.Namespace, []byte], clusterWatermark *object.Watermark, verifySignatures bool) tag.UpdaterServer {
	return &updaterServer{
		updater:          updater,
		clusterWatermark: clusterWatermark,
		verifySignatures: verifySignatures,
	}
}

func (s *updaterServer) UpdateTag(ctx context.Context, request *tag.UpdateTagRequest) (*emptypb.Empty, error) {
	if err := s.clusterWatermark.ProcessLeaseValidationContext(request.GetLeaseValidationContext()); err != nil {
		return nil, util.StatusWrap(err, "Invalid lease validation context")
	}

	namespace, err := object.NewNamespace(request.GetNamespace())
	if err != nil {
		return nil, util.StatusWrap(err, "Invalid namespace")
	}

	key, err := NewKeyFromProto(request.GetKey())
	if err != nil {
		return nil, util.StatusWrap(err, "Invalid key")
	}

	var signedValue SignedValue
	if s.verifySignatures {
		signedValue, err = NewSignedValueFromProto(request.GetSignedValue(), namespace.ReferenceFormat, key)
	} else {
		signedValue, err = NewSignedValueFromProtoWithoutVerification(request.GetSignedValue(), namespace.ReferenceFormat)
	}
	if err != nil {
		return nil, util.StatusWrap(err, "Invalid signed value")
	}

	if err := s.updater.UpdateTag(ctx, namespace, key, signedValue, request.GetLease()); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}
