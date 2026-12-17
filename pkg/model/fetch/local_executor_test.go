package fetch_test

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	"bonanza.build/pkg/model/fetch"
	model_parser "bonanza.build/pkg/model/parser"
	model_chunking_pb "bonanza.build/pkg/proto/model/chunking"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	remoteworker_pb "bonanza.build/pkg/proto/remoteworker"
	"bonanza.build/pkg/storage/dag"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/pool"
	"github.com/buildbarn/bb-storage/pkg/blockdevice"
	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/eviction"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLocalExecutorGrantWithoutCredentialService(t *testing.T) {
	// A fetcher that cannot obtain credentials should reject
	// actions that carry a grant, instead of fetching without
	// credentials and returning a result that would be cached
	// under the keys of builds that have access.
	executor := fetch.NewLocalExecutor(nil, nil, nil, nil, nil, fetch.UnavailableCredentialSourceFactory, model_encoding.NewBinaryEncoderFactory(false), clock.SystemClock)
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
	executor := fetch.NewLocalExecutor(nil, nil, nil, nil, nil, fetch.UnavailableCredentialSourceFactory, model_encoding.NewBinaryEncoderFactory(false), clock.SystemClock)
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

// fakeObjectDownloader serves objects from a map.
type fakeObjectDownloader map[object.LocalReference]*object.Contents

func (d fakeObjectDownloader) DownloadObject(ctx context.Context, reference object.GlobalReference) (*object.Contents, error) {
	if contents, ok := d[reference.LocalReference]; ok {
		return contents, nil
	}
	return nil, status.Error(codes.NotFound, "Object not found")
}

// discardingDAGUploader accepts any upload of an untagged DAG without
// storing it.
type discardingDAGUploader struct {
	dag.Uploader[object.InstanceName, object.GlobalReference]
}

func (discardingDAGUploader) UploadDAG(ctx context.Context, rootReference object.GlobalReference, rootObjectContentsWalker dag.ObjectContentsWalker) error {
	rootObjectContentsWalker.Discard()
	return nil
}

// credentialSourceFactoryFunc creates the same CredentialSource for
// every action.
type credentialSourceFactoryFunc func(url *url.URL) (http.Header, error)

func (f credentialSourceFactoryFunc) NewCredentialSource(grant []byte, hosts []string) (fetch.CredentialSource, error) {
	return credentialSourceFunc(f), nil
}

func TestLocalExecutorCredentialsRejected(t *testing.T) {
	// A mirror that rejects the build's credentials, followed by
	// a public server.
	mirror := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer mirror.Close()
	public := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/present" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte("Hello"))
	}))
	defer public.Close()
	mirrorURL, err := url.Parse(mirror.URL)
	require.NoError(t, err)

	blockDevice, sectorSizeBytes, sectorCount, err := blockdevice.NewBlockDeviceFromFile(filepath.Join(t.TempDir(), "file_pool"), 1<<20, true)
	require.NoError(t, err)
	// Windows doesn't allow files that are still mapped to be
	// removed along with the temporary directory.
	defer func() { require.NoError(t, blockDevice.Close()) }()
	actionObjects := fakeObjectDownloader{}
	executor := fetch.NewLocalExecutor(
		actionObjects,
		model_parser.NewParsedObjectPool(eviction.NewLRUSet[model_parser.ParsedObjectEvictionKey](), 1000, 1<<20),
		discardingDAGUploader{},
		fetch.NewHTTPFetcher(mirror.Client()),
		pool.NewBlockDeviceBackedFilePool(blockDevice, pool.NewBitmapSectorAllocator(uint32(sectorCount)), sectorSizeBytes),
		credentialSourceFactoryFunc(func(u *url.URL) (http.Header, error) {
			if u.Host == mirrorURL.Host {
				return http.Header{"Authorization": {"Bearer expired-token"}}, nil
			}
			return nil, nil
		}),
		model_encoding.NewBinaryEncoderFactory(true),
		clock.SystemClock,
	)
	execute := func(path string, integrity *model_fetch_pb.SubresourceIntegrityBuilder) (remoteworker_pb.CurrentState_Completed_Result, error) {
		target := (&model_fetch_pb.TargetBuilder{}).
			SetUrls(protorecord.BuildRepeatedString(mirror.URL+path, public.URL+path))
		if integrity != nil {
			target.SetIntegrity(integrity.Build())
		}
		created, err := model_core.NewDeterministicMessageObjectCreator[model_core.NoopReferenceMetadata, model_fetch_pb.ActionView](
			object.SHA256V1ReferenceFormat,
			model_encoding.NewChainedDeterministicBinaryEncoder(nil),
		).CreateObject(model_core.NewSimplePatchedMessage[model_core.NoopReferenceMetadata](
			(&model_fetch_pb.ActionBuilder{}).
				SetFileCreationParameters((&model_filesystem_pb.FileCreationParametersBuilder{}).
					SetAccess((&model_filesystem_pb.FileAccessParametersBuilder{}).Build()).
					SetChunkParameters((&model_chunking_pb.ParametersBuilder{}).
						SetMinimumSizeBytes(1 << 16).
						SetHorizonSizeBytes(1 << 19).Build()).
					SetFileContentsListParameters((&model_chunking_pb.ParametersBuilder{}).
						SetMinimumSizeBytes(1 << 12).
						SetHorizonSizeBytes(8 << 12).Build()).
					Build()).
				SetTarget(target.Build()).
				Build(),
		))
		require.NoError(t, err)
		actionReference := created.Value.GetLocalReference()
		actionObjects[actionReference] = created.Value.Contents
		decodableActionReference := model_core.CopyDecodable(created, actionReference)
		_, _, resultCode, err := executor.Execute(
			context.Background(),
			&model_executewithstorage.NamespacedAction{
				Namespace: object.Namespace{ReferenceFormat: object.SHA256V1ReferenceFormat},
				Action: model_executewithstorage.Action[object.LocalReference]{
					Reference:       &decodableActionReference,
					Type:            util.Must(protorecord.NewKey(model_fetch_pb.ActionView{}.Type())),
					CredentialGrant: []byte("grant"),
					CredentialHosts: []string{"example.com"},
				},
			},
			time.Minute,
			make(chan *model_core.Decodable[object.LocalReference], 100),
		)
		return resultCode, err
	}

	t.Run("PublicSuccess", func(t *testing.T) {
		// Like in Bazel, the next URL is tried. If it provides
		// the file, that is the result.
		resultCode, err := execute("/present", nil)
		require.NoError(t, err)
		require.Equal(t, remoteworker_pb.CurrentState_Completed_SUCCEEDED, resultCode)
	})

	t.Run("PublicNotFound", func(t *testing.T) {
		// If no URL provides the file, the result would depend
		// on whether the credentials were valid. Unlike Bazel,
		// the execution fails instead of returning a result, so
		// that nothing is cached and allow_fail doesn't apply.
		_, err := execute("/missing", nil)
		testutil.RequireEqualStatus(t, status.Errorf(codes.PermissionDenied, "Failed to download file \"%s/missing\": Received HTTP response \"403 Forbidden\" for \"%s/missing\", which was sent with credentials", mirror.URL, mirror.URL), err)
	})

	t.Run("PublicHashMismatch", func(t *testing.T) {
		// The URL that rejected the credentials may have
		// provided the expected file, so a file with another
		// hash fails the execution as well.
		_, err := execute("/present", (&model_fetch_pb.SubresourceIntegrityBuilder{}).
			SetHashAlgorithm(model_fetch_pb.SubresourceIntegrity_SHA256).
			SetHash(make([]byte, sha256.Size)))
		testutil.RequireEqualStatus(t, status.Errorf(codes.PermissionDenied, "Failed to download file \"%s/present\": Received HTTP response \"403 Forbidden\" for \"%s/present\", which was sent with credentials", mirror.URL, mirror.URL), err)
	})
}
