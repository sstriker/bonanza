package tag

import (
	"context"

	"bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
)

type updaterServer struct {
	updater          Updater[object.Namespace, []byte]
	clusterWatermark *object.Watermark
}

// NewUpdaterServer creates a gRPC server that is capable of creating or
// updating existing tags contained in the tag store. This is used by
// storage shards to accept updates from storage frontends.
//
// Requests are required to contain a lease validation context, which
// is processed by clusterWatermark.
//
// The signatures of values are always verified before they are stored.
// Storage shards may trust the records they wrote on that basis, so
// this must not be made optional.
func NewUpdaterServer(updater Updater[object.Namespace, []byte], clusterWatermark *object.Watermark) tag.UpdaterServer {
	return &updaterServer{
		updater:          updater,
		clusterWatermark: clusterWatermark,
	}
}

func (s *updaterServer) UpdateTag(ctx context.Context, request *tag.UpdateTagRequest) (*tag.UpdateTagResponse, error) {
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

	signedValue, err := NewSignedValueFromProto(request.GetSignedValue(), namespace.ReferenceFormat, key)
	if err != nil {
		return nil, util.StatusWrap(err, "Invalid signed value")
	}

	kept, complete, err := s.updater.UpdateTag(ctx, namespace, key, signedValue, request.GetLease())
	if err != nil {
		return nil, err
	}
	response := &tag.UpdateTagResponse{}
	if kept.IsSet() {
		response.SetSignedValue(kept.ToProto())
		response.SetComplete(complete)
	}
	return response, nil
}
