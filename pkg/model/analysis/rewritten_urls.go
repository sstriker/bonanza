package analysis

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

// hasHTTPScheme returns whether a URL has a scheme to which the URL
// rewriter applies. Schemes are case insensitive.
func hasHTTPScheme(url string) bool {
	scheme, _, ok := strings.Cut(url, "://")
	return ok && (strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https"))
}

// urlEncodePath percent encodes characters that are not permitted in
// paths of URLs. Slashes are preserved. This differs from
// url.PathEscape() in that characters such as "," and "(" are not
// encoded, which is consistent with Bazel.
func urlEncodePath(path string) string {
	var encoded strings.Builder
	for _, c := range []byte(path) {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			strings.IndexByte("-._~!$'()*,;&=@:+/", c) >= 0 {
			encoded.WriteByte(c)
		} else {
			fmt.Fprintf(&encoded, "%%%02X", c)
		}
	}
	return encoded.String()
}

// applyURLRewrites computes the URLs from which a file may be
// downloaded, given one of its HTTP or HTTPS URLs. If none of the
// patterns match, the original URL is returned.
func applyURLRewrites(rewrites protorecord.RepeatedMessage[model_analysis_pb.DownloaderConfig_RewriteView], originalURL string) ([]string, error) {
	// Patterns are matched against a URL whose host is lowercase.
	scheme, withoutScheme, _ := strings.Cut(originalURL, "://")
	authorityEnd := len(withoutScheme)
	if index := strings.IndexAny(withoutScheme, "/?#"); index >= 0 {
		authorityEnd = index
	}
	hostStart := strings.LastIndexByte(withoutScheme[:authorityEnd], '@') + 1
	withoutScheme = withoutScheme[:hostStart] +
		strings.ToLower(withoutScheme[hostStart:authorityEnd]) +
		withoutScheme[authorityEnd:]

	var rewrittenURLs []string
	for rewrite := range rewrites.Values() {
		pattern, err := regexp.Compile(rewrite.GetPattern())
		if err != nil {
			return nil, fmt.Errorf("invalid pattern %#v: %w", rewrite.GetPattern(), err)
		}
		match := pattern.FindStringSubmatch(withoutScheme)
		if match == nil {
			continue
		}
		getCaptureGroup := func(index uint32) (string, error) {
			if uint64(index) >= uint64(len(match)) {
				return "", fmt.Errorf("pattern %#v does not have a capture group with index %d", rewrite.GetPattern(), index)
			}
			return match[index], nil
		}

		var rewrittenURL strings.Builder
		for part := range rewrite.GetReplacement().Values() {
			switch part.WhichValue() {
			case model_analysis_pb.DownloaderConfig_Rewrite_ReplacementPart_Literal_case:
				rewrittenURL.WriteString(part.GetLiteral())
			case model_analysis_pb.DownloaderConfig_Rewrite_ReplacementPart_CaptureGroup_case:
				value, err := getCaptureGroup(part.GetCaptureGroup())
				if err != nil {
					return nil, err
				}
				rewrittenURL.WriteString(value)
			case model_analysis_pb.DownloaderConfig_Rewrite_ReplacementPart_UrlEncodedCaptureGroup_case:
				value, err := getCaptureGroup(part.GetUrlEncodedCaptureGroup())
				if err != nil {
					return nil, err
				}
				rewrittenURL.WriteString(urlEncodePath(value))
			default:
				return nil, fmt.Errorf("replacement of pattern %#v contains a part of an unknown type", rewrite.GetPattern())
			}
		}

		result := rewrittenURL.String()
		if !hasHTTPScheme(result) {
			result = scheme + "://" + result
		}
		if !slices.Contains(rewrittenURLs, result) {
			rewrittenURLs = append(rewrittenURLs, result)
		}
	}
	if len(rewrittenURLs) == 0 {
		return []string{originalURL}, nil
	}
	return rewrittenURLs, nil
}

// isInDomains returns whether a hostname is equal to, or is a subdomain
// of any of the domains in a list.
func isInDomains(hostname string, domains protorecord.RepeatedString) bool {
	for domain := range domains.Values() {
		if prefix, ok := strings.CutSuffix(hostname, domain); ok && (prefix == "" || strings.HasSuffix(prefix, ".")) {
			return true
		}
	}
	return false
}

func (baseComputer[TReference, TMetadata]) ComputeRewrittenUrlsValue(ctx context.Context, key model_analysis_pb.RewrittenUrls_KeyView, e RewrittenUrlsEnvironment[TReference, TMetadata]) (PatchedRewrittenUrlsValue[TMetadata], error) {
	registeredDownloaderConfig := e.GetRegisteredDownloaderConfigValue(&model_analysis_pb.RegisteredDownloaderConfig_KeyBuilder{})
	if !registeredDownloaderConfig.IsSet() {
		return PatchedRewrittenUrlsValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	downloaderConfig := registeredDownloaderConfig.Message.GetDownloaderConfig()
	var permittedURLs []string
	for originalURL := range key.GetUrls().Values() {
		// Like Bazel, leave URLs having other schemes alone.
		if !hasHTTPScheme(originalURL) {
			permittedURLs = append(permittedURLs, originalURL)
			continue
		}

		rewrittenURLs, err := applyURLRewrites(downloaderConfig.GetRewrites(), originalURL)
		if err != nil {
			return PatchedRewrittenUrlsValue[TMetadata]{}, fmt.Errorf("failed to rewrite URL %#v: %w", originalURL, err)
		}
		for _, rewrittenURL := range rewrittenURLs {
			parsedURL, err := url.Parse(rewrittenURL)
			if err != nil {
				return PatchedRewrittenUrlsValue[TMetadata]{}, fmt.Errorf("invalid URL %#v: %w", rewrittenURL, err)
			}
			// Like Bazel, don't strip the brackets
			// surrounding IPv6 addresses.
			hostname := strings.ToLower(strings.TrimSuffix(parsedURL.Host, ":"+parsedURL.Port()))
			if !isInDomains(hostname, downloaderConfig.GetAllowedHosts()) {
				if downloaderConfig.GetBlockAllHosts() || isInDomains(hostname, downloaderConfig.GetBlockedHosts()) {
					continue
				}

				// HTTP clients normalize hosts that
				// contain non-ASCII characters, meaning
				// that they may still refer to one that
				// is blocked.
				if downloaderConfig.GetBlockedHosts().Len() > 0 &&
					strings.ContainsFunc(hostname, func(r rune) bool { return r > unicode.MaxASCII }) {
					return PatchedRewrittenUrlsValue[TMetadata]{}, fmt.Errorf("cannot determine whether host %#v of URL %#v is blocked, as it is not in Punycode form", hostname, rewrittenURL)
				}
			}
			permittedURLs = append(permittedURLs, rewrittenURL)
		}
	}

	value := (&model_analysis_pb.RewrittenUrls_ValueBuilder{}).
		SetUrls(protorecord.BuildRepeatedString(permittedURLs...))
	if len(permittedURLs) == 0 {
		value.SetAllBlockedMessage(downloaderConfig.GetAllBlockedMessage())
	}
	return model_core.NewSimplePatchedMessage[TMetadata](value), nil
}

// RewrittenUrlsEnvironmentForTesting is used to generate mocks for
// testing ComputeRewrittenUrlsValue().
type RewrittenUrlsEnvironmentForTesting RewrittenUrlsEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
