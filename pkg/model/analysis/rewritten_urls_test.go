package analysis_test

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestRewrittenUrls(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	type part = protorecord.Built[model_analysis_pb.DownloaderConfig_Rewrite_ReplacementPartView]
	literal := func(s string) part {
		return (&model_analysis_pb.DownloaderConfig_Rewrite_ReplacementPartBuilder{}).SetLiteral(s).Build()
	}
	captureGroup := func(index uint32) part {
		return (&model_analysis_pb.DownloaderConfig_Rewrite_ReplacementPartBuilder{}).SetCaptureGroup(index).Build()
	}
	rewrite := func(pattern string, replacement ...part) protorecord.Built[model_analysis_pb.DownloaderConfig_RewriteView] {
		return (&model_analysis_pb.DownloaderConfig_RewriteBuilder{}).
			SetPattern(`\A(?:` + pattern + `)\z`).
			SetReplacement(protorecord.BuildRepeatedMessage(replacement...)).
			Build()
	}
	compute := func(downloaderConfig *model_analysis_pb.DownloaderConfigBuilder, urls ...string) (model_core.PatchedMessage[*model_analysis_pb.RewrittenUrls_ValueBuilder, model_core.CreatedObjectTree], error) {
		e := NewMockRewrittenUrlsEnvironmentForTesting(ctrl)
		e.EXPECT().GetRegisteredDownloaderConfigValue(eqKey(&model_analysis_pb.RegisteredDownloaderConfig_KeyBuilder{})).
			Return(newBuilderView[model_analysis_pb.RegisteredDownloaderConfig_ValueView](func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredDownloaderConfig_ValueBuilder {
				return (&model_analysis_pb.RegisteredDownloaderConfig_ValueBuilder{}).SetDownloaderConfig(downloaderConfig.Build())
			}))
		return bct.computer.ComputeRewrittenUrlsValue(
			ctx,
			testBuilderView[model_analysis_pb.RewrittenUrls_KeyView](
				(&model_analysis_pb.RewrittenUrls_KeyBuilder{}).SetUrls(protorecord.BuildRepeatedString(urls...)),
			),
			e,
		)
	}
	requireURLs := func(t *testing.T, want []string, downloaderConfig *model_analysis_pb.DownloaderConfigBuilder, urls ...string) {
		t.Helper()
		got, err := compute(downloaderConfig, urls...)
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RewrittenUrls_ValueBuilder {
			return (&model_analysis_pb.RewrittenUrls_ValueBuilder{}).SetUrls(protorecord.BuildRepeatedString(want...))
		}, got)
	}

	t.Run("MissingDependency", func(t *testing.T) {
		e := NewMockRewrittenUrlsEnvironmentForTesting(ctrl)
		e.EXPECT().GetRegisteredDownloaderConfigValue(gomock.Any()).
			Return(model_core.Message[model_analysis_pb.RegisteredDownloaderConfig_ValueView, model_core.CreatedObjectTree]{})

		_, err := bct.computer.ComputeRewrittenUrlsValue(ctx, model_analysis_pb.RewrittenUrls_KeyView{}, e)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("NoRules", func(t *testing.T) {
		requireURLs(
			t,
			[]string{"https://example.com/a", "http://example.com/a"},
			&model_analysis_pb.DownloaderConfigBuilder{},
			"https://example.com/a", "http://example.com/a",
		)
	})

	t.Run("Rewrite", func(t *testing.T) {
		// All rewrites whose pattern matches the full URL should
		// be applied. The scheme should only be added if absent.
		// Duplicate results should be removed.
		requireURLs(
			t,
			[]string{
				"https://mirror.bazel.build/github.com/a.zip",
				"http://example.com/a.zip",
				"http://github.com/a.zip",
				"https://unrelated.com/github.com/b.zip",
				"ftp://github.com/c.zip",
			},
			(&model_analysis_pb.DownloaderConfigBuilder{}).SetRewrites(protorecord.BuildRepeatedMessage(
				rewrite("(github.com)/(.*)", literal("https://mirror.bazel.build/"), captureGroup(1), literal("/"), captureGroup(2)),
				rewrite("(github.com)/(.*)", literal("example.com/"), captureGroup(2)),
				rewrite("github.com/(.*)", literal("http://example.com/"), captureGroup(1)),
				rewrite("github.com", literal("partial.com")),
				rewrite("github.com/(x)?.*", captureGroup(0), captureGroup(1)),
			)),
			"http://github.com/a.zip", "https://unrelated.com/github.com/b.zip", "ftp://github.com/c.zip",
		)
	})

	t.Run("RewriteHostCase", func(t *testing.T) {
		// Patterns should be matched against the lowercase host.
		// Other parts of the URL are case sensitive.
		requireURLs(
			t,
			[]string{"https://mirror.com/Bob:Secret@github.com:80/A.zip?B@C"},
			(&model_analysis_pb.DownloaderConfigBuilder{}).SetRewrites(protorecord.BuildRepeatedMessage(
				rewrite("(.*@github.com:80/A.*)", literal("mirror.com/"), captureGroup(1)),
			)),
			"https://Bob:Secret@GitHub.com:80/A.zip?B@C",
		)
	})

	t.Run("RewriteURLEncode", func(t *testing.T) {
		requireURLs(
			t,
			[]string{"https://mirror.com/a%2520b/%C3%A9(1),+%3Fc"},
			(&model_analysis_pb.DownloaderConfigBuilder{}).SetRewrites(protorecord.BuildRepeatedMessage(
				rewrite(
					"github.com/(.*)",
					literal("mirror.com/"),
					(&model_analysis_pb.DownloaderConfig_Rewrite_ReplacementPartBuilder{}).SetUrlEncodedCaptureGroup(1).Build(),
				),
			)),
			"https://github.com/a%20b/\u00e9(1),+?c",
		)
	})

	t.Run("Block", func(t *testing.T) {
		// Subdomains should be blocked as well. Hosts that are
		// allowed take precedence. Blocking should take place
		// after rewriting.
		requireURLs(
			t,
			[]string{
				"https://good.example.com/a",
				"https://very.good.example.com/a",
				"https://notexample.com/a",
				"file:///example.com",
			},
			(&model_analysis_pb.DownloaderConfigBuilder{}).
				SetRewrites(protorecord.BuildRepeatedMessage(rewrite("github.com/(.*)", literal("example.com/"), captureGroup(1)))).
				SetAllowedHosts(protorecord.BuildRepeatedString("good.example.com")).
				SetBlockedHosts(protorecord.BuildRepeatedString("[::1]", "example.com")),
			"http://[::1]/a",
			"http://[::1]:8080/a",
			"https://example.com/a",
			"HTTPS://Example.COM/a",
			"https://user:password@example.com:8080/a",
			"https://bad.example.com/a",
			"https://good.example.com/a",
			"https://very.good.example.com/a",
			"https://notexample.com/a",
			"https://github.com/a",
			"file:///example.com",
		)
	})

	t.Run("BlockNonASCII", func(t *testing.T) {
		// When downloading, hosts are normalized. This should
		// not make it possible to access hosts that are blocked.
		for _, url := range []string{
			"https://\uff47ithub.com/a",
			"https://%EF%BD%87ithub.com/a",
		} {
			requireURLs(t, []string{url}, &model_analysis_pb.DownloaderConfigBuilder{}, url)
			_, err := compute(
				(&model_analysis_pb.DownloaderConfigBuilder{}).SetBlockedHosts(protorecord.BuildRepeatedString("github.com")),
				url,
			)
			require.ErrorContains(t, err, "as it is not in Punycode form")
		}
	})

	t.Run("BlockAll", func(t *testing.T) {
		downloaderConfig := (&model_analysis_pb.DownloaderConfigBuilder{}).
			SetAllowedHosts(protorecord.BuildRepeatedString("example.com")).
			SetBlockAllHosts(true).
			SetAllBlockedMessage("Ask Bob")
		requireURLs(t, []string{"https://example.com/a"}, downloaderConfig, "https://github.com/a", "https://example.com/a")

		value, err := compute(downloaderConfig, "https://github.com/a")
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RewrittenUrls_ValueBuilder {
			return (&model_analysis_pb.RewrittenUrls_ValueBuilder{}).SetAllBlockedMessage("Ask Bob")
		}, value)
	})

	t.Run("InvalidResult", func(t *testing.T) {
		_, err := compute(
			(&model_analysis_pb.DownloaderConfigBuilder{}).SetRewrites(protorecord.BuildRepeatedMessage(
				rewrite(".*", literal("example.com:port/")),
			)),
			"https://github.com/a",
		)
		require.ErrorContains(t, err, "invalid URL \"https://example.com:port/\"")
	})
}

func TestHTTPFileContentsRewritten(t *testing.T) {
	// The action should contain the rewritten URLs, while other
	// properties of the target should be retained.
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	newTarget := func(url string) protorecord.Built[model_fetch_pb.TargetView] {
		return (&model_fetch_pb.TargetBuilder{}).
			SetUrls(protorecord.BuildRepeatedString(url)).
			SetIntegrity((&model_fetch_pb.SubresourceIntegrityBuilder{}).
				SetHashAlgorithm(model_fetch_pb.SubresourceIntegrity_SHA256).
				SetHash(make([]byte, 32)).
				Build()).
			SetHeaders(protorecord.BuildRepeatedMessage(
				(&model_fetch_pb.Target_HeaderBuilder{}).SetName("Accept").SetValue("*/*").Build(),
			)).
			Build()
	}
	privateKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	publicKey, err := x509.MarshalPKIXPublicKey(privateKey.PublicKey())
	require.NoError(t, err)
	actionEncoders := bct.newActionEncoders()
	expectedAction, err := actionEncoders.Creators.FetchAction.CreateObject(
		model_core.NewSimplePatchedMessage[model_core.CreatedObjectTree](
			(&model_fetch_pb.ActionBuilder{}).SetTarget(newTarget("https://mirror.com/a")).Build(),
		),
	)
	require.NoError(t, err)

	e := NewMockHTTPFileContentsEnvironmentForTesting(ctrl)
	e.EXPECT().GetActionEncodersValue(gomock.Any()).
		Return(newBuilderView[model_analysis_pb.ActionEncoders_ValueView](func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ActionEncoders_ValueBuilder {
			return &model_analysis_pb.ActionEncoders_ValueBuilder{}
		}))
	e.EXPECT().GetActionEncodersObject(gomock.Any()).Return(actionEncoders, true)
	e.EXPECT().GetRegisteredFetchPlatformValue(gomock.Any()).
		Return(newBuilderView[model_analysis_pb.RegisteredFetchPlatform_ValueView](func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredFetchPlatform_ValueBuilder {
			return (&model_analysis_pb.RegisteredFetchPlatform_ValueBuilder{}).SetFetchPlatformPkixPublicKey(publicKey)
		})).
		Times(2)
	e.EXPECT().GetFileCreationParametersValue(gomock.Any()).
		Return(newBuilderView[model_analysis_pb.FileCreationParameters_ValueView](func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.FileCreationParameters_ValueBuilder {
			return &model_analysis_pb.FileCreationParameters_ValueBuilder{}
		}))
	e.EXPECT().GetRewrittenUrlsValue(gomock.Any()).
		Return(newBuilderView[model_analysis_pb.RewrittenUrls_ValueView](func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RewrittenUrls_ValueBuilder {
			return (&model_analysis_pb.RewrittenUrls_ValueBuilder{}).SetUrls(protorecord.BuildRepeatedString("https://mirror.com/a"))
		}))
	errStop := errors.New("action created")
	e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, createdObject model_core.CreatedObject[model_core.CreatedObjectTree]) (model_core.CreatedObjectTree, error) {
			require.Equal(t, expectedAction.Value.GetLocalReference(), createdObject.GetLocalReference())
			return model_core.CreatedObjectTree{}, errStop
		})

	_, err = bct.computer.ComputeHTTPFileContentsValue(
		ctx,
		newBuilderView[model_analysis_pb.HttpFileContents_KeyView](func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.HttpFileContents_KeyBuilder {
			return (&model_analysis_pb.HttpFileContents_KeyBuilder{}).
				SetFetchOptions((&model_analysis_pb.HttpFetchOptionsBuilder{}).
					SetTarget(newTarget("https://github.com/a")).
					Build())
		}),
		e,
	)
	require.ErrorIs(t, err, errStop)
}

func TestHTTPFileContentsBlocked(t *testing.T) {
	// If access to all URLs is blocked, no attempt should be made to
	// download the file.
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	compute := func(allowFail bool, allBlockedMessage string) (model_core.PatchedMessage[*model_analysis_pb.HttpFileContents_ValueBuilder, model_core.CreatedObjectTree], error) {
		e := NewMockHTTPFileContentsEnvironmentForTesting(ctrl)
		e.EXPECT().GetActionEncodersValue(gomock.Any()).
			Return(newBuilderView[model_analysis_pb.ActionEncoders_ValueView](func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ActionEncoders_ValueBuilder {
				return &model_analysis_pb.ActionEncoders_ValueBuilder{}
			}))
		e.EXPECT().GetActionEncodersObject(gomock.Any()).
			Return(&model_analysis.ActionEncoders[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{}, true)
		e.EXPECT().GetRegisteredFetchPlatformValue(gomock.Any()).
			Return(newBuilderView[model_analysis_pb.RegisteredFetchPlatform_ValueView](func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredFetchPlatform_ValueBuilder {
				return &model_analysis_pb.RegisteredFetchPlatform_ValueBuilder{}
			})).
			Times(2)
		e.EXPECT().GetFileCreationParametersValue(gomock.Any()).
			Return(newBuilderView[model_analysis_pb.FileCreationParameters_ValueView](func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.FileCreationParameters_ValueBuilder {
				return &model_analysis_pb.FileCreationParameters_ValueBuilder{}
			}))
		e.EXPECT().GetRewrittenUrlsValue(eqKey((&model_analysis_pb.RewrittenUrls_KeyBuilder{}).
			SetUrls(protorecord.BuildRepeatedString("https://example.com/a")))).
			Return(newBuilderView[model_analysis_pb.RewrittenUrls_ValueView](func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RewrittenUrls_ValueBuilder {
				return (&model_analysis_pb.RewrittenUrls_ValueBuilder{}).SetAllBlockedMessage(allBlockedMessage)
			}))
		return bct.computer.ComputeHTTPFileContentsValue(
			ctx,
			newBuilderView[model_analysis_pb.HttpFileContents_KeyView](func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.HttpFileContents_KeyBuilder {
				return (&model_analysis_pb.HttpFileContents_KeyBuilder{}).
					SetFetchOptions((&model_analysis_pb.HttpFetchOptionsBuilder{}).
						SetTarget((&model_fetch_pb.TargetBuilder{}).
							SetUrls(protorecord.BuildRepeatedString("https://example.com/a")).
							Build()).
						SetAllowFail(allowFail).
						Build())
			}),
			e,
		)
	}

	_, err := compute(false, "")
	require.EqualError(t, err, "configured URL rewriter blocked all URLs: [\"https://example.com/a\"]")
	_, err = compute(false, "Ask Bob")
	require.EqualError(t, err, "configured URL rewriter blocked all URLs: [\"https://example.com/a\"] - Ask Bob")

	value, err := compute(true, "Ask Bob")
	require.NoError(t, err)
	requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.HttpFileContents_ValueBuilder {
		return &model_analysis_pb.HttpFileContents_ValueBuilder{}
	}, value)
}
