package grpc

import (
	"context"

	object_pb "bonanza.build/pkg/proto/storage/object"
	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

type updater struct {
	client                       tag_pb.UpdaterClient
	leaseValidationContextSource object.LeaseValidationContextSource
}

// NewUpdater creates a tag updater that forwards all requests to update
// tags to a storage shard using gRPC. This is used by storage
// frontends.
//
// Lease validation contexts obtained from leaseValidationContextSource
// are attached to all requests. These allow storage shards to detect
// that leases of tags are invalid.
func NewUpdater(client tag_pb.UpdaterClient, leaseValidationContextSource object.LeaseValidationContextSource) tag.Updater[object.Namespace, []byte] {
	return &updater{
		client:                       client,
		leaseValidationContextSource: leaseValidationContextSource,
	}
}

func newUpdateTagRequest(namespace object.Namespace, key tag.Key, value tag.SignedValue, lease []byte) (*tag_pb.UpdateTagRequest, error) {
	keyMessage, err := key.ToProto()
	if err != nil {
		return nil, util.StatusWrap(err, "Failed to marshal key")
	}
	return tag_pb.UpdateTagRequest_builder{
		Namespace:   namespace.ToProto(),
		Key:         keyMessage,
		SignedValue: value.ToProto(),
		Lease:       lease,
	}.Build(), nil
}

func (d *updater) UpdateTag(ctx context.Context, namespace object.Namespace, key tag.Key, value tag.SignedValue, lease []byte) error {
	request, err := newUpdateTagRequest(namespace, key, value, lease)
	if err != nil {
		return err
	}
	_, err = object.CallWithLeaseValidationContext(
		ctx,
		d.leaseValidationContextSource,
		func(leaseValidationContext *object_pb.LeaseValidationContext) (*emptypb.Empty, error) {
			request.SetLeaseValidationContext(leaseValidationContext)
			return d.client.UpdateTag(ctx, request)
		},
	)
	return err
}

func (d *updater) ClaimTag(ctx context.Context, namespace object.Namespace, key tag.Key, value tag.SignedValue, lease []byte) (tag.SignedValue, error) {
	var badSignedValue tag.SignedValue
	request, err := newUpdateTagRequest(namespace, key, value, lease)
	if err != nil {
		return badSignedValue, err
	}
	response, err := object.CallWithLeaseValidationContext(
		ctx,
		d.leaseValidationContextSource,
		func(leaseValidationContext *object_pb.LeaseValidationContext) (*tag_pb.ClaimTagResponse, error) {
			request.SetLeaseValidationContext(leaseValidationContext)
			return d.client.ClaimTag(ctx, request)
		},
	)
	if err != nil {
		return badSignedValue, err
	}

	// Storage shards tend to keep the claim that was provided. As
	// its signature is already known to be valid, only verify the
	// signatures of other claims.
	keptMessage := response.GetSignedValue()
	if proto.Equal(keptMessage, request.GetSignedValue()) {
		return value, nil
	}
	kept, err := tag.NewSignedValueFromProto(keptMessage, namespace.ReferenceFormat, key)
	if err != nil {
		return badSignedValue, util.StatusWrapWithCode(err, codes.Internal, "Received invalid signed value from server")
	}
	return kept, nil
}
