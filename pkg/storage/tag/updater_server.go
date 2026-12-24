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
}

// NewUpdaterServer creates a gRPC server that is capable of creating or
// updating existing tags contained in the tag store. This is used by
// storage shards to accept updates from storage frontends.
//
// Requests are required to contain a lease validation context, which
// is processed by clusterWatermark.
func NewUpdaterServer(updater Updater[object.Namespace, []byte], clusterWatermark *object.Watermark) tag.UpdaterServer {
	return &updaterServer{
		updater:          updater,
		clusterWatermark: clusterWatermark,
	}
}

// parseUpdateTagRequest validates and parses the fields of an
// UpdateTagRequest.
func (s *updaterServer) parseUpdateTagRequest(request *tag.UpdateTagRequest) (object.Namespace, Key, SignedValue, error) {
	if err := s.clusterWatermark.ProcessLeaseValidationContext(request.GetLeaseValidationContext()); err != nil {
		return object.Namespace{}, Key{}, SignedValue{}, util.StatusWrap(err, "Invalid lease validation context")
	}

	namespace, err := object.NewNamespace(request.GetNamespace())
	if err != nil {
		return object.Namespace{}, Key{}, SignedValue{}, util.StatusWrap(err, "Invalid namespace")
	}

	key, err := NewKeyFromProto(request.GetKey())
	if err != nil {
		return object.Namespace{}, Key{}, SignedValue{}, util.StatusWrap(err, "Invalid key")
	}

	signedValue, err := NewSignedValueFromProto(request.GetSignedValue(), namespace.ReferenceFormat, key)
	if err != nil {
		return object.Namespace{}, Key{}, SignedValue{}, util.StatusWrap(err, "Invalid signed value")
	}
	return namespace, key, signedValue, nil
}

func (s *updaterServer) UpdateTag(ctx context.Context, request *tag.UpdateTagRequest) (*emptypb.Empty, error) {
	namespace, key, signedValue, err := s.parseUpdateTagRequest(request)
	if err != nil {
		return nil, err
	}
	if err := s.updater.UpdateTag(ctx, namespace, key, signedValue, request.GetLease()); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

func (s *updaterServer) ClaimTag(ctx context.Context, request *tag.UpdateTagRequest) (*tag.ClaimTagResponse, error) {
	namespace, key, signedValue, err := s.parseUpdateTagRequest(request)
	if err != nil {
		return nil, err
	}
	kept, err := s.updater.ClaimTag(ctx, namespace, key, signedValue, request.GetLease())
	if err != nil {
		return nil, err
	}
	return tag.ClaimTagResponse_builder{
		SignedValue: kept.ToProto(),
	}.Build(), nil
}
