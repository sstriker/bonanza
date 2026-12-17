package fetch

import (
	"context"
	"errors"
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

func (f *httpFetcher) Fetch(ctx context.Context, url string, headers protorecord.RepeatedMessage[model_fetch_pb.Target_HeaderView], credentials CredentialSource) (io.ReadCloser, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, util.StatusWrapWithCode(err, codes.InvalidArgument, "Failed to create HTTP request")
	}
	for entry := range headers.Values() {
		req.Header.Set(entry.GetName(), entry.GetValue())
	}

	client := f.client
	if credentials != nil {
		// Obtain credentials for each request that is sent,
		// including requests that follow redirects, as each of
		// them may be sent to a different host.
		clientWithCredentials := *f.client
		clientWithCredentials.Transport = &credentialAddingRoundTripper{
			base:        f.client.Transport,
			credentials: credentials,
		}
		client = &clientWithCredentials
	}
	resp, err := client.Do(req)
	if err != nil {
		var credentialsErr credentialsError
		if errors.As(err, &credentialsErr) {
			return nil, 0, credentialsErr
		}
		return nil, 0, util.StatusWrapfWithCode(err, codes.Internal, "Failed to download file %#v", url)
	}

	switch resp.StatusCode {
	case http.StatusOK:
		return resp.Body, resp.ContentLength, nil
	case http.StatusNotFound:
		return nil, 0, status.Error(codes.NotFound, "File not found")
	case http.StatusUnauthorized, http.StatusForbidden:
		resp.Body.Close()
		return nil, 0, accessDeniedError{statusCode: resp.StatusCode, status: resp.Status}
	default:
		return nil, 0, status.Errorf(codes.Internal, "Received unexpected HTTP response %#v", resp.Status)
	}
}

// accessDeniedError is returned by httpFetcher if the server responds
// with HTTP 401 or 403. Such errors are reported with gRPC status codes
// UNAUTHENTICATED and PERMISSION_DENIED in the result of the fetch, so
// that the builder can explain how to provide credentials. Failures to
// obtain credentials from the credential service are not reported this
// way.
type accessDeniedError struct {
	statusCode int
	status     string
}

func (e accessDeniedError) GRPCStatus() *status.Status {
	code := codes.PermissionDenied
	if e.statusCode == http.StatusUnauthorized {
		code = codes.Unauthenticated
	}
	return status.Newf(code, "Received HTTP response %#v", e.status)
}

func (e accessDeniedError) Error() string {
	return e.GRPCStatus().Err().Error()
}

// credentialsError is returned by credentialAddingRoundTripper if
// credentials cannot be obtained. It allows the error to be
// distinguished from transport errors, so that its code is preserved
// and the fetch fails instead of trying other URLs.
type credentialsError struct {
	url string
	err error
}

func (e credentialsError) GRPCStatus() *status.Status {
	return status.Convert(util.StatusWrapf(e.err, "Failed to obtain credentials for %#v", e.url))
}

func (e credentialsError) Error() string {
	return e.GRPCStatus().Err().Error()
}

// credentialAddingRoundTripper adds credentials to each request that
// is sent through it. Credentials are only obtained for requests sent
// over HTTPS, also after a redirect, so that they are never sent in
// plain text.
type credentialAddingRoundTripper struct {
	base        http.RoundTripper
	credentials CredentialSource
}

func (rt *credentialAddingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	if req.URL.Scheme != "https" {
		return base.RoundTrip(req)
	}
	headers, err := rt.credentials.GetCredentials(req.Context(), req.URL)
	if err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, credentialsError{url: req.URL.String(), err: err}
	}
	if len(headers) > 0 {
		// Round trippers may not modify the request they are
		// provided, so add the headers to a copy.
		req = req.Clone(req.Context())
		for name, values := range headers {
			req.Header[http.CanonicalHeaderKey(name)] = values
		}
	}
	return base.RoundTrip(req)
}
