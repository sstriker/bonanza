package grpc

import (
	"context"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type resolver struct {
	client                       tag_pb.ResolverClient
	leaseValidationContextSource object.LeaseValidationContextSource
	objectContentsSink           ObjectContentsSink
}

// ObjectContentsSink is called by resolvers created through
// NewResolverWithObjectContents() to provide the contents of objects
// that the server returned along with the tags referring to them.
type ObjectContentsSink func(reference object.GlobalReference, contents *object.Contents)

// NewResolver creates a tag resolver that forwards all requests to
// resolve tags to a remote server using gRPC.
//
// If leaseValidationContextSource is provided, its value is attached to
// all requests. This should only be done by storage frontends, as it
// allows storage shards to validate leases of objects against the
// watermark of the cluster they are part of.
func NewResolver(client tag_pb.ResolverClient, leaseValidationContextSource object.LeaseValidationContextSource) tag.Resolver[object.Namespace] {
	return &resolver{
		client:                       client,
		leaseValidationContextSource: leaseValidationContextSource,
	}
}

// NewResolverWithObjectContents creates a tag resolver that forwards
// requests to a storage frontend using gRPC, similar to NewResolver().
// In addition, it requests the contents of the objects referenced by
// tags that refer to complete graphs. These are provided to sink, so
// that the client does not need to download them separately.
func NewResolverWithObjectContents(client tag_pb.ResolverClient, sink ObjectContentsSink) tag.Resolver[object.Namespace] {
	return &resolver{
		client:             client,
		objectContentsSink: sink,
	}
}

func (d *resolver) ResolveTag(ctx context.Context, namespace object.Namespace, key tag.Key, minimumTimestamp *time.Time) (tag.SignedValue, bool, error) {
	keyMessage, err := key.ToProto()
	if err != nil {
		var badSignedValue tag.SignedValue
		return badSignedValue, false, util.StatusWrap(err, "Failed to marshal key")
	}
	var minimumTimestampMessage *timestamppb.Timestamp
	if minimumTimestamp != nil {
		minimumTimestampMessage = timestamppb.New(*minimumTimestamp)
	}

	request := tag_pb.ResolveTagRequest_builder{
		Namespace:             namespace.ToProto(),
		Key:                   keyMessage,
		MinimumTimestamp:      minimumTimestampMessage,
		IncludeObjectContents: d.objectContentsSink != nil,
	}.Build()
	response, err := object.CallWithLeaseValidationContext(
		ctx,
		d.leaseValidationContextSource,
		func(leaseValidationContext *object_pb.LeaseValidationContext) (*tag_pb.ResolveTagResponse, error) {
			request.SetLeaseValidationContext(leaseValidationContext)
			return d.client.ResolveTag(ctx, request)
		},
	)
	if err != nil {
		var badSignedValue tag.SignedValue
		return badSignedValue, false, err
	}

	signedValue, err := tag.NewSignedValueFromProto(response.GetSignedValue(), namespace.ReferenceFormat, key)
	if err != nil {
		var badSignedValue tag.SignedValue
		return badSignedValue, false, util.StatusWrapWithCode(err, codes.Internal, "Received invalid signed value from server")
	}
	if data := response.GetObjectContents(); len(data) > 0 && d.objectContentsSink != nil && response.GetComplete() {
		// Validate the contents against the reference contained
		// in the tag. Invalid contents are discarded, causing the
		// object to be downloaded separately.
		if contents, err := object.NewContentsFromFullData(signedValue.Value.Reference, data); err == nil {
			d.objectContentsSink(object.GlobalReference{
				InstanceName:   namespace.InstanceName,
				LocalReference: signedValue.Value.Reference,
			}, contents)
		}
	}
	return signedValue, response.GetComplete(), nil
}
