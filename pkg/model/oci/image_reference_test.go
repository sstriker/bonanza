package oci_test

import (
	"encoding/hex"
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/model/oci"

	"github.com/stretchr/testify/require"
)

func TestParseImageReference(t *testing.T) {
	digest := strings.Repeat("0123456789abcdef", 4)

	t.Run("Valid", func(t *testing.T) {
		for _, testCase := range []struct {
			value      string
			registry   string
			repository string
		}{
			{"docker://docker.io/freedesktopsdk/sdk:25.08@sha256:" + digest, "registry-1.docker.io", "freedesktopsdk/sdk"},
			{"docker://ubuntu@sha256:" + digest, "registry-1.docker.io", "library/ubuntu"},
			{"docker://docker.io/ubuntu@sha256:" + digest, "registry-1.docker.io", "library/ubuntu"},
			{"docker://index.docker.io/library/ubuntu:24.04@sha256:" + digest, "registry-1.docker.io", "library/ubuntu"},
			{"docker://gcr.io/p/img@sha256:" + digest, "gcr.io", "p/img"},
			{"docker://public.ecr.aws/docker/library/alpine:3.21@sha256:" + digest, "public.ecr.aws", "docker/library/alpine"},
			{"docker://localhost/img@sha256:" + digest, "localhost", "img"},
			{"docker://registry.example.com:5000/a/b/c:v1.2@sha256:" + digest, "registry.example.com:5000", "a/b/c"},
			{"docker://localhost:5000/img@sha256:" + digest, "localhost:5000", "img"},
			{"docker://GHCR.io/p/img@sha256:" + digest, "ghcr.io", "p/img"},
			{"docker://Docker.IO/ubuntu@sha256:" + digest, "registry-1.docker.io", "library/ubuntu"},
			{"docker://[::1]:5000/img@sha256:" + digest, "[::1]:5000", "img"},
			{"docker://[fe80::1]/img@sha256:" + digest, "[fe80::1]", "img"},
			{"docker://my-registry.example.com:443/img@sha256:" + digest, "my-registry.example.com:443", "img"},
			{"docker://gcr.io/a.b/c_d/e__f/g-h/i---j/k9@sha256:" + digest, "gcr.io", "a.b/c_d/e__f/g-h/i---j/k9"},
			{"docker://gcr.io/p/img:_V1.2-rc@sha256:" + digest, "gcr.io", "p/img"},
			{"docker://gcr.io/p/img:" + strings.Repeat("t", 128) + "@sha256:" + digest, "gcr.io", "p/img"},
		} {
			built, err := oci.ParseImageReference(testCase.value)
			require.NoError(t, err, testCase.value)
			reference := protorecord.ToView(built)
			require.Equal(t, testCase.registry, reference.GetRegistry(), testCase.value)
			require.Equal(t, testCase.repository, reference.GetRepository(), testCase.value)
			require.Equal(t, digest, hex.EncodeToString(reference.GetManifestSha256()), testCase.value)
		}
	})

	t.Run("Invalid", func(t *testing.T) {
		for _, testCase := range []struct {
			value string
			err   string
		}{
			{"", "the image does not start with \"docker://\""},
			{"gcr.io/p/img@sha256:" + digest, "the image does not start with \"docker://\""},
			{"oci-layout://images:builder", "the image does not start with \"docker://\""},
			{"docker://gcr.io/p/img:latest", "the image names tag \"latest\" without a digest; write docker://gcr.io/p/img@sha256:<hex>"},
			{"docker://gcr.io/p/img", "the image has no digest; write docker://gcr.io/p/img@sha256:<hex>"},
			{"docker://localhost:5000/img", "the image has no digest; write docker://localhost:5000/img@sha256:<hex>"},
			{"docker://gcr.io/p/img@sha256:0123", "the digest of the image is not 64 lowercase hexadecimal digits"},
			{"docker://gcr.io/p/img@sha256:" + strings.ToUpper(digest), "the digest of the image is not 64 lowercase hexadecimal digits"},
			{"docker://gcr.io/p/Img@sha256:" + digest, "the image names invalid repository \"p/Img\""},
			{"docker://gcr.io/p//img@sha256:" + digest, "the image names invalid repository \"p//img\""},
			{"docker://gcr.io/p/img:@sha256:" + digest, "the image names invalid tag \"\""},
			{"docker://gcr.io/p/img:.v1@sha256:" + digest, "the image names invalid tag \".v1\""},
			{"docker://gcr.io/p/img:-v1@sha256:" + digest, "the image names invalid tag \"-v1\""},
			{"docker://gcr.io/p/img:v+1@sha256:" + digest, "the image names invalid tag \"v+1\""},
			{"docker://gcr.io/p/img:" + strings.Repeat("t", 129) + "@sha256:" + digest, "the image names invalid tag \"" + strings.Repeat("t", 129) + "\""},
			{"docker://Ubuntu@sha256:" + digest, "the image names invalid repository \"library/Ubuntu\""},
			{"docker://gcr.io/p/a___b@sha256:" + digest, "the image names invalid repository \"p/a___b\""},
			{"docker://gcr.io/p/a._b@sha256:" + digest, "the image names invalid repository \"p/a._b\""},
			{"docker://gcr.io/p/a..b@sha256:" + digest, "the image names invalid repository \"p/a..b\""},
			{"docker://gcr.io/p/-a@sha256:" + digest, "the image names invalid repository \"p/-a\""},
			{"docker://gcr.io/p/a-@sha256:" + digest, "the image names invalid repository \"p/a-\""},
			{"docker://gcr.io/p/img/@sha256:" + digest, "the image names invalid repository \"p/img/\""},
			{"docker://a.b?x/img@sha256:" + digest, "the image names invalid registry \"a.b?x\""},
			{"docker://a.b#x/img@sha256:" + digest, "the image names invalid registry \"a.b#x\""},
			{"docker://user@a.b/img@sha256:" + digest, "the image names invalid registry \"user@a.b\""},
			{"docker://-a.b/img@sha256:" + digest, "the image names invalid registry \"-a.b\""},
			{"docker://a..b/img@sha256:" + digest, "the image names invalid registry \"a..b\""},
			{"docker://a.b:port/img@sha256:" + digest, "the image names invalid registry \"a.b:port\""},
			{"docker://a.b:/img@sha256:" + digest, "the image names invalid registry \"a.b:\""},
			{"docker://a-.b/img@sha256:" + digest, "the image names invalid registry \"a-.b\""},
			{"docker://a_b.c/img@sha256:" + digest, "the image names invalid registry \"a_b.c\""},
			{"docker://[::g]:5000/img@sha256:" + digest, "the image names invalid registry \"[::g]:5000\""},
			{"docker://[::1/img@sha256:" + digest, "the image names invalid registry \"[::1\""},
		} {
			_, err := oci.ParseImageReference(testCase.value)
			require.EqualError(t, err, testCase.err, testCase.value)
		}
	})
}
