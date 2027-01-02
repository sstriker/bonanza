package fetch

import (
	"context"
	"io"
	"net/http"

	"bonanza.build/pkg/encoding/protorecord"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type httpFetcher struct {
	client *http.Client
}

// NewHTTPFetcher creates a Fetcher that is capable of fetching files
// via HTTP and HTTPS.
func NewHTTPFetcher(client *http.Client) Fetcher {
	return &httpFetcher{
		client: client,
	}
}

func (f *httpFetcher) Fetch(ctx context.Context, url string, headers protorecord.RepeatedMessage[model_fetch_pb.Target_HeaderView]) (io.ReadCloser, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, util.StatusWrapWithCode(err, codes.InvalidArgument, "Failed to create HTTP request")
	}
	for entry := range headers.Values() {
		req.Header.Set(entry.GetName(), entry.GetValue())
	}

	resp, err := f.client.Do(req)
	if err != nil {
		return nil, 0, util.StatusWrapWithCode(err, codes.Unavailable, "Failed to perform HTTP request")
	}

	if resp.StatusCode == http.StatusOK {
		return resp.Body, resp.ContentLength, nil
	}
	resp.Body.Close()
	return nil, 0, status.Errorf(getHTTPErrorCode(resp.StatusCode), "Received unexpected HTTP response %#v", resp.Status)
}

// getHTTPErrorCode converts the status code of an unsuccessful HTTP
// response to a gRPC status code. The responses that are considered to
// be transient are the same as the ones that Bazel retries.
func getHTTPErrorCode(statusCode int) codes.Code {
	switch statusCode {
	case http.StatusNotFound:
		return codes.NotFound
	case http.StatusForbidden, http.StatusRequestTimeout, http.StatusTooManyRequests:
		// Some hosting services temporarily return 403 while
		// under load.
		return codes.Unavailable
	case http.StatusNotImplemented, http.StatusHTTPVersionNotSupported:
		return codes.Internal
	default:
		if statusCode >= 500 {
			return codes.Unavailable
		}
		return codes.Internal
	}
}
