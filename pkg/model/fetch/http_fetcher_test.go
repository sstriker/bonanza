package fetch_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/model/fetch"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"

	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestHTTPFetcher(t *testing.T) {
	var statusCode int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(statusCode)
		w.Write([]byte("Hello"))
	}))
	defer server.Close()
	fetcher := fetch.NewHTTPFetcher(server.Client())
	headers := protorecord.RepeatedMessage[model_fetch_pb.Target_HeaderView]{}

	t.Run("Success", func(t *testing.T) {
		statusCode = http.StatusOK
		body, sizeBytes, err := fetcher.Fetch(t.Context(), server.URL, headers)
		require.NoError(t, err)
		require.Equal(t, int64(5), sizeBytes)
		contents, err := io.ReadAll(body)
		require.NoError(t, err)
		require.Equal(t, "Hello", string(contents))
		require.NoError(t, body.Close())
	})

	t.Run("Failure", func(t *testing.T) {
		// Only failures that may be transient should be
		// reported as UNAVAILABLE.
		for failureStatusCode, expectedCode := range map[int]codes.Code{
			http.StatusBadRequest:              codes.Internal,
			http.StatusForbidden:               codes.Unavailable,
			http.StatusNotFound:                codes.NotFound,
			http.StatusRequestTimeout:          codes.Unavailable,
			http.StatusTooManyRequests:         codes.Unavailable,
			http.StatusInternalServerError:     codes.Unavailable,
			http.StatusNotImplemented:          codes.Internal,
			http.StatusBadGateway:              codes.Unavailable,
			http.StatusServiceUnavailable:      codes.Unavailable,
			http.StatusHTTPVersionNotSupported: codes.Internal,
		} {
			statusCode = failureStatusCode
			_, _, err := fetcher.Fetch(t.Context(), server.URL, headers)
			require.Equal(t, expectedCode, status.Code(err), failureStatusCode)
		}
	})

	t.Run("ConnectionFailure", func(t *testing.T) {
		server.Close()
		_, _, err := fetcher.Fetch(t.Context(), server.URL, headers)
		require.Equal(t, codes.Unavailable, status.Code(err))
	})
}
