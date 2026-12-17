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
// via HTTP and HTTPS. The Transport of the client must be set.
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

	// Obtain credentials for each request that is sent, including
	// requests that follow redirects, as each of them may be sent
	// to a different host.
	client := *f.client
	client.Transport = &credentialAddingRoundTripper{
		base:        f.client.Transport,
		credentials: credentials,
	}
	resp, err := client.Do(req)
	if err != nil {
		var credentialsErr credentialsError
		if errors.As(err, &credentialsErr) {
			return nil, 0, credentialsErr
		}
		var credentialsRejectedErr credentialsRejectedError
		if errors.As(err, &credentialsRejectedErr) {
			return nil, 0, credentialsRejectedErr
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
	return status.Newf(accessDeniedGRPCCode(e.statusCode), "Received HTTP response %#v", e.status)
}

func (e accessDeniedError) Error() string {
	return e.GRPCStatus().Err().Error()
}

// accessDeniedGRPCCode returns the gRPC status code that corresponds to an
// HTTP status code of 401 or 403.
func accessDeniedGRPCCode(statusCode int) codes.Code {
	if statusCode == http.StatusUnauthorized {
		return codes.Unauthenticated
	}
	return codes.PermissionDenied
}

// credentialsError is returned by credentialAddingRoundTripper if
// credentials cannot be obtained. It allows the error to be
// distinguished from transport errors, so that its code is preserved
// and the execution fails instead of other URLs being tried: the result
// would depend on the availability of the credential service, while
// being cached under the keys of builds that have access to the host.
type credentialsError struct {
	err error
}

func (e credentialsError) GRPCStatus() *status.Status {
	return status.Convert(e.err)
}

func (e credentialsError) Error() string {
	return e.GRPCStatus().Err().Error()
}

// credentialsRejectedError is returned by credentialAddingRoundTripper
// if a server responds with HTTP 401 or 403 to a request that was sent
// with credentials, for example because they expired. Like in Bazel,
// other URLs are tried. Unlike Bazel, if none provides the file, the
// execution fails instead of returning a result, even if the build
// permits the download to fail, as the result would depend on whether
// the credentials were valid.
type credentialsRejectedError struct {
	err error
}

func (e credentialsRejectedError) GRPCStatus() *status.Status {
	return status.Convert(e.err)
}

func (e credentialsRejectedError) Error() string {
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
	if req.URL.Scheme != "https" {
		return rt.base.RoundTrip(req)
	}
	headers, err := rt.credentials.GetCredentials(req.Context(), req.URL)
	if err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, credentialsError{err: util.StatusWrapf(err, "Failed to obtain credentials for %#v", req.URL.String())}
	}
	if len(headers) == 0 {
		return rt.base.RoundTrip(req)
	}

	// Round trippers may not modify the request they are provided,
	// so add the headers to a copy.
	req = req.Clone(req.Context())
	for name, values := range headers {
		req.Header[http.CanonicalHeaderKey(name)] = values
	}
	resp, err := rt.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		// The server rejected the credentials, for example
		// because they expired.
		resp.Body.Close()
		return nil, credentialsRejectedError{err: status.Errorf(accessDeniedGRPCCode(resp.StatusCode), "Received HTTP response %#v for %#v, which was sent with credentials", resp.Status, req.URL.String())}
	}
	return resp, nil
}
