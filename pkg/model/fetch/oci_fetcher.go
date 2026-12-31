package fetch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ociManifestMediaTypes are the media types of manifests that are
// accepted when fetching a manifest from a registry: image indexes and
// image manifests, both in the OCI and the Docker formats.
var ociManifestMediaTypes = strings.Join([]string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}, ", ")

// OCIRegistryMirror is a server that serves the contents of an OCI
// registry, such as a pull-through cache.
type OCIRegistryMirror struct {
	// Host name of the mirror, optionally followed by a port number.
	Host string
	// Path that is inserted before the name of the repository, for
	// mirrors that serve a registry under a project (e.g.,
	// "proxy-dockerhub" yields "/v2/proxy-dockerhub/library/ubuntu/...").
	// Empty if none.
	RepositoryPrefix string
}

type ociFetcher struct {
	mirrors     map[string][]OCIRegistryMirror
	httpFetcher httpFetcher
}

// NewOCIFetcher creates a Fetcher that is capable of fetching manifests
// and blobs from OCI registries (e.g., Docker Hub, GitHub Container
// Registry), using the registry API that is described in the OCI
// Distribution Specification. URLs have one of the following shapes:
//
//	oci://${registry}/${repository}/manifests/sha256:${hex}
//	oci://${registry}/${repository}/blobs/sha256:${hex}
//
// Contents are only addressed by digest, and reading them fails if
// they don't match it. Mirrors can therefore be configured in the
// fetcher, keyed by the host of the registry, without changing the
// actions that clients create or the contents they obtain. They are
// tried in order, before the registry itself.
//
// Requests are sent over HTTPS in the same way as the HTTP fetcher
// sends them, meaning that token challenges of registries are answered
// and credentials are obtained in the same way. Credentials are only
// obtained for the registry, and not for mirrors.
//
// https://github.com/opencontainers/distribution-spec/blob/main/spec.md
func NewOCIFetcher(mirrors map[string][]OCIRegistryMirror, client *http.Client) Fetcher {
	return &ociFetcher{
		mirrors:     mirrors,
		httpFetcher: httpFetcher{client: client},
	}
}

func (f *ociFetcher) Fetch(ctx context.Context, rawURL string, headers protorecord.RepeatedMessage[model_fetch_pb.Target_HeaderView], credentials CredentialSource) (io.ReadCloser, int64, error) {
	// Parse the URL into the registry, the repository, the kind of
	// object and its digest.
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return nil, 0, util.StatusWrapWithCode(err, codes.InvalidArgument, "Invalid URL")
	}
	if parsedURL.Host == "" || parsedURL.RawQuery != "" || parsedURL.Fragment != "" || parsedURL.User != nil {
		return nil, 0, status.Errorf(codes.InvalidArgument, "URL %#v is not of shape oci://${registry}/${repository}/{manifests,blobs}/sha256:${hex}", rawURL)
	}
	remainder, digestHex, ok := strings.Cut(parsedURL.Path, "/sha256:")
	if !ok || len(digestHex) != 64 || strings.ToLower(digestHex) != digestHex {
		return nil, 0, status.Errorf(codes.InvalidArgument, "URL %#v does not end with a SHA-256 digest", rawURL)
	}
	digest, err := hex.DecodeString(digestHex)
	if err != nil {
		return nil, 0, status.Errorf(codes.InvalidArgument, "URL %#v does not end with a SHA-256 digest", rawURL)
	}
	slash := strings.LastIndexByte(remainder, '/')
	if slash < 0 {
		return nil, 0, status.Errorf(codes.InvalidArgument, "URL %#v does not contain a repository", rawURL)
	}
	repository, kind := strings.TrimPrefix(remainder[:slash], "/"), remainder[slash+1:]
	if kind != "manifests" && kind != "blobs" {
		return nil, 0, status.Errorf(codes.InvalidArgument, "URL %#v refers to neither a manifest nor a blob", rawURL)
	}
	for component := range strings.SplitSeq(repository, "/") {
		if component == "" || component == "." || component == ".." {
			return nil, 0, status.Errorf(codes.InvalidArgument, "URL %#v contains an invalid repository name", rawURL)
		}
	}

	registryHost := parsedURL.Host
	endpoints := append(slices.Clone(f.mirrors[registryHost]), OCIRegistryMirror{Host: registryHost})

	// Try all endpoints in order. Only return the body of the
	// first successful response. Any other response causes the
	// next endpoint to be tried, so that a failing mirror or a
	// rate limit doesn't fail the fetch. As the body is returned
	// while it is being read, contents that don't match the digest
	// fail the fetch instead.
	//
	// TODO: Retain tokens obtained from registries, so that each
	// manifest or blob doesn't cost a request for a token. Tokens
	// would need to be keyed by the credentials with which they
	// were obtained.
	var endpointErrors []error
	allNotFound := true
	for i, endpoint := range endpoints {
		endpointRepository := repository
		if endpoint.RepositoryPrefix != "" {
			endpointRepository = endpoint.RepositoryPrefix + "/" + repository
		}
		endpointURL := (&url.URL{
			Scheme: "https",
			Host:   endpoint.Host,
			Path:   fmt.Sprintf("/v2/%s/%s/sha256:%s", endpointRepository, kind, digestHex),
		}).String()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointURL, nil)
		if err != nil {
			return nil, 0, util.StatusWrapWithCode(err, codes.InvalidArgument, "Failed to create HTTP request")
		}
		for entry := range headers.Values() {
			req.Header.Set(entry.GetName(), entry.GetValue())
		}
		if kind == "manifests" {
			req.Header.Set("Accept", ociManifestMediaTypes)
		}
		isRegistry := i == len(endpoints)-1
		endpointCredentials := EmptyCredentialSource
		if isRegistry {
			endpointCredentials = credentials
		}
		body, sizeBytes, err := f.httpFetcher.fetchRequest(req, endpointCredentials)
		if err == nil {
			return &digestVerifyingReader{
				ReadCloser:  body,
				hasher:      sha256.New(),
				digest:      digest,
				endpointURL: endpointURL,
			}, sizeBytes, nil
		}
		if isRegistry && (errors.As(err, &credentialsError{}) || errors.As(err, &credentialsRejectedError{}) || errors.As(err, &accessDeniedError{})) {
			// Credentials for the registry could not be
			// obtained or were rejected, or the registry
			// denied access. Return the error as is, so
			// that no result is stored that depends on the
			// credentials, and the builder can explain how
			// to provide credentials.
			return nil, 0, err
		}
		if status.Code(err) != codes.NotFound {
			allNotFound = false
		}
		endpointErrors = append(endpointErrors, util.StatusWrapf(err, "Endpoint %#v", endpointURL))
	}
	code := codes.Internal
	if allNotFound {
		code = codes.NotFound
	}
	return nil, 0, status.Error(code, status.Convert(util.StatusFromMultiple(endpointErrors)).Message())
}

// digestVerifyingReader computes the SHA-256 hash of the body of a
// response while it is read, and fails at the end if it does not match
// the digest in the URL.
type digestVerifyingReader struct {
	io.ReadCloser
	hasher      hash.Hash
	digest      []byte
	endpointURL string
}

func (r *digestVerifyingReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.hasher.Write(p[:n])
	if err == io.EOF {
		if sum := r.hasher.Sum(nil); !bytes.Equal(sum, r.digest) {
			return n, status.Errorf(codes.InvalidArgument, "Endpoint %#v returned contents with SHA-256 hash %s, while %s was expected", r.endpointURL, hex.EncodeToString(sum), hex.EncodeToString(r.digest))
		}
	}
	return n, err
}
