package fetch_test

import (
	"context"
	"testing"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	"bonanza.build/pkg/model/fetch"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLocalExecutorGrantWithoutCredentialService(t *testing.T) {
	// A fetcher that cannot obtain credentials should reject
	// actions that carry a grant, instead of fetching without
	// credentials and returning a result that would be cached
	// under the keys of builds that have access.
	executor := fetch.NewLocalExecutor(nil, nil, nil, nil, nil, nil, model_encoding.NewBinaryEncoderFactory(false), clock.SystemClock)
	_, _, _, err := executor.Execute(
		context.Background(),
		&model_executewithstorage.NamespacedAction{
			Action: model_executewithstorage.Action[object.LocalReference]{
				Type:            util.Must(protorecord.NewKey(model_fetch_pb.ActionView{}.Type())),
				CredentialGrant: []byte("grant"),
				CredentialHosts: []string{"example.com"},
			},
		},
		time.Minute,
		nil,
	)
	testutil.RequireEqualStatus(t, status.Error(codes.FailedPrecondition, "This fetcher cannot obtain credentials, as it is not configured with a credential service"), err)
}

func TestLocalExecutorGrantWithoutHosts(t *testing.T) {
	// A grant is only of use together with the hosts for which it
	// may be used.
	executor := fetch.NewLocalExecutor(nil, nil, nil, nil, nil, nil, model_encoding.NewBinaryEncoderFactory(false), clock.SystemClock)
	_, _, _, err := executor.Execute(
		context.Background(),
		&model_executewithstorage.NamespacedAction{
			Action: model_executewithstorage.Action[object.LocalReference]{
				Type:            util.Must(protorecord.NewKey(model_fetch_pb.ActionView{}.Type())),
				CredentialGrant: []byte("grant"),
			},
		},
		time.Minute,
		nil,
	)
	testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "A credential grant and the hosts for which it may be used must be provided together"), err)
}
