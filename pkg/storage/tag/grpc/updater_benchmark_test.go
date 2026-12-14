package grpc_test

import (
	"context"
	"crypto/ed25519"
	"testing"
	"time"

	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"
	"bonanza.build/pkg/storage/tag/grpc"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	grpc_go "google.golang.org/grpc"
)

// constantUpdaterClient is an UpdaterClient that always reports that the
// same value was kept.
type constantUpdaterClient struct {
	response *tag_pb.UpdateTagResponse
}

func (c constantUpdaterClient) UpdateTag(ctx context.Context, request *tag_pb.UpdateTagRequest, opts ...grpc_go.CallOption) (*tag_pb.UpdateTagResponse, error) {
	return c.response, nil
}

func BenchmarkUpdaterUpdateTag(b *testing.B) {
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(b, err)
	namespace := object.Namespace{
		InstanceName:    util.Must(object.NewInstanceName("hello/world")),
		ReferenceFormat: object.SHA256V1ReferenceFormat,
	}
	key := tag.Key{SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(publicKey)}
	newSignedValue := func(timestamp int64) tag.SignedValue {
		return util.Must((&tag.Value{
			Reference: object.MustNewSHA256V1LocalReference("915932ae3e36a2f395f6b033db694d1d31c128f94d08f2022d7c4b4f336bc541", 99543, 7, 40, 375665),
			Timestamp: time.Unix(timestamp, 0),
		}).Sign(privateKey, key.Hash))
	}
	provided, other := newSignedValue(1762286373), newSignedValue(1762286374)

	for name, kept := range map[string]tag.SignedValue{
		"KeptProvidedValue": provided,
		"KeptOtherValue":    other,
	} {
		b.Run(name, func(b *testing.B) {
			updater := grpc.NewUpdater(
				constantUpdaterClient{
					response: tag_pb.UpdateTagResponse_builder{
						SignedValue: kept.ToProto(),
						Complete:    true,
					}.Build(),
				},
				/* leaseValidationContextSource = */ nil,
			)
			b.ReportAllocs()
			for b.Loop() {
				if _, _, err := updater.UpdateTag(b.Context(), namespace, key, provided, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
