package credentialhelper_test

import (
	"net/url"
	"testing"

	"bonanza.build/pkg/bazelclient/credentialhelper"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/stretchr/testify/require"
)

func TestIsTransportPrivate(t *testing.T) {
	for _, uri := range []string{"grpcs://cache.example.com", "unix:///run/cache.sock", "grpc://localhost:8980", "grpc://127.0.0.1:8980", "grpc://[::1]:8980"} {
		u, err := url.Parse(uri)
		require.NoError(t, err)
		require.True(t, credentialhelper.IsTransportPrivate(u), uri)
	}
	for _, uri := range []string{"grpc://cache.example.com:8980", "grpc://10.0.0.1:8980", "http://localhost"} {
		u, err := url.Parse(uri)
		require.NoError(t, err)
		require.False(t, credentialhelper.IsTransportPrivate(u), uri)
	}
}

func TestGRPCCredentials(t *testing.T) {
	directory := t.TempDir()
	helper, _ := writeCountingHelper(t, directory, "helper", `{"headers":{"Authorization":["Bearer token"]}}`)
	withHelper, err := newProvider(t, []string{"cache.example.com=" + helper}, path.LocalFormat.NewParser(directory))
	require.NoError(t, err)

	t.Run("PrivateTransport", func(t *testing.T) {
		metadata, err := credentialhelper.NewGRPCCredentials(withHelper, &url.URL{Scheme: "grpcs", Host: "cache.example.com"}).GetRequestMetadata(t.Context())
		require.NoError(t, err)
		require.Equal(t, map[string]string{"authorization": "Bearer token"}, metadata)
	})

	t.Run("PlainText", func(t *testing.T) {
		// Headers would be sent in plain text, which should
		// fail the call instead.
		_, err := credentialhelper.NewGRPCCredentials(withHelper, &url.URL{Scheme: "grpc", Host: "cache.example.com"}).GetRequestMetadata(t.Context())
		require.EqualError(t, err, "credential helper provides headers for \"grpc://cache.example.com\", which would be sent in plain text; use grpcs, unix, or grpc to a loopback address")
	})

	t.Run("PlainTextWithoutHeaders", func(t *testing.T) {
		// Calls for which no helper provides headers may use
		// any transport.
		metadata, err := credentialhelper.NewGRPCCredentials(withHelper, &url.URL{Scheme: "grpc", Host: "other.example.com"}).GetRequestMetadata(t.Context())
		require.NoError(t, err)
		require.Empty(t, metadata)
	})
}
