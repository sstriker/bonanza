package build

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

// rewriteReplacementToken matches the parts of the second argument of a
// "rewrite" directive that are not literal text: "urlencode($1)", "$1",
// both of which may be surrounded by "${...}", and characters that are
// escaped using a backslash.
var rewriteReplacementToken = regexp.MustCompile(`\$\{urlencode\(\$(\d+)\)\}|urlencode\(\$(\d+)\)|\$\{(\d+)\}|\$(\d+)|\\(.)`)

// parseRewriteReplacement parses the second argument of a "rewrite"
// directive.
func parseRewriteReplacement(pattern *regexp.Regexp, replacement string) ([]protorecord.Built[model_analysis_pb.DownloaderConfig_Rewrite_ReplacementPartView], error) {
	var parts []protorecord.Built[model_analysis_pb.DownloaderConfig_Rewrite_ReplacementPartView]
	var literal strings.Builder
	flushLiteral := func() {
		if literal.Len() > 0 {
			parts = append(parts, (&model_analysis_pb.DownloaderConfig_Rewrite_ReplacementPartBuilder{}).
				SetLiteral(literal.String()).
				Build())
			literal.Reset()
		}
	}
	appendLiteral := func(s string) error {
		if strings.Contains(s, "urlencode(") {
			return errors.New("invalid urlencode() syntax")
		}
		literal.WriteString(s)
		return nil
	}

	for {
		match := rewriteReplacementToken.FindStringSubmatchIndex(replacement)
		if match == nil {
			if err := appendLiteral(replacement); err != nil {
				return nil, err
			}
			flushLiteral()
			return parts, nil
		}
		if err := appendLiteral(replacement[:match[0]]); err != nil {
			return nil, err
		}
		getSubmatch := func(index int) string {
			if start := match[2*index]; start >= 0 {
				return replacement[start:match[2*index+1]]
			}
			return ""
		}
		if escapedCharacter := getSubmatch(5); escapedCharacter != "" {
			literal.WriteString(escapedCharacter)
		} else {
			urlEncodedGroup := getSubmatch(1) + getSubmatch(2)
			groupStr := urlEncodedGroup + getSubmatch(3) + getSubmatch(4)
			group, err := strconv.ParseUint(groupStr, 10, 32)
			if err != nil || group > uint64(pattern.NumSubexp()) {
				return nil, fmt.Errorf("pattern does not have a capture group with index %s", groupStr)
			}
			flushLiteral()
			part := &model_analysis_pb.DownloaderConfig_Rewrite_ReplacementPartBuilder{}
			if urlEncodedGroup != "" {
				part.SetUrlEncodedCaptureGroup(uint32(group))
			} else {
				part.SetCaptureGroup(uint32(group))
			}
			parts = append(parts, part.Build())
		}
		replacement = replacement[match[1]:]
	}
}

// downloaderConfigParser accumulates the directives in the files that
// are provided to --downloader_config.
type downloaderConfigParser struct {
	rewrites          []protorecord.Built[model_analysis_pb.DownloaderConfig_RewriteView]
	allowedHosts      map[string]struct{}
	blockedHosts      map[string]struct{}
	blockAllHosts     bool
	allBlockedMessage string
}

func newDownloaderConfigParser() *downloaderConfigParser {
	return &downloaderConfigParser{
		allowedHosts: map[string]struct{}{},
		blockedHosts: map[string]struct{}{},
	}
}

// parse the contents of a single file.
func (p *downloaderConfigParser) parse(contents string) error {
	lineNumber := 0
	for line := range strings.Lines(contents) {
		lineNumber++
		fields := strings.Fields(line)
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		switch directive := fields[0]; directive {
		case "allow", "block":
			if len(fields) != 2 {
				return fmt.Errorf("line %d: only the host name is allowed after %#v", lineNumber, directive)
			}
			host := strings.ToLower(fields[1])
			if directive == "allow" {
				p.allowedHosts[host] = struct{}{}
			} else if host == "*" {
				p.blockAllHosts = true
			} else {
				p.blockedHosts[host] = struct{}{}
			}
		case "rewrite":
			if len(fields) != 3 {
				return fmt.Errorf("line %d: only the matching pattern and rewrite pattern are allowed after \"rewrite\"", lineNumber)
			}
			if _, err := regexp.Compile(fields[1]); err != nil {
				return fmt.Errorf("line %d: invalid pattern: %w", lineNumber, err)
			}
			pattern, err := regexp.Compile(`\A(?:` + fields[1] + `)\z`)
			if err != nil {
				return fmt.Errorf("line %d: pattern cannot be anchored: %w", lineNumber, err)
			}
			replacement, err := parseRewriteReplacement(pattern, fields[2])
			if err != nil {
				return fmt.Errorf("line %d: invalid rewrite pattern %#v: %w", lineNumber, fields[2], err)
			}
			p.rewrites = append(p.rewrites, (&model_analysis_pb.DownloaderConfig_RewriteBuilder{}).
				SetPattern(pattern.String()).
				SetReplacement(protorecord.BuildRepeatedMessage(replacement...)).
				Build())
		case "all_blocked_message":
			if len(fields) == 1 {
				return fmt.Errorf("line %d: \"all_blocked_message\" must be followed by a message", lineNumber)
			}
			if p.allBlockedMessage != "" {
				return fmt.Errorf("line %d: at most one \"all_blocked_message\" directive is allowed", lineNumber)
			}
			p.allBlockedMessage = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), directive))
		default:
			return fmt.Errorf("line %d: unknown directive %#v", lineNumber, directive)
		}
	}
	return nil
}

// finalize returns the configuration that combines the directives of all
// files that were parsed.
func (p *downloaderConfigParser) finalize() *model_analysis_pb.DownloaderConfigBuilder {
	return (&model_analysis_pb.DownloaderConfigBuilder{}).
		SetRewrites(protorecord.BuildRepeatedMessage(p.rewrites...)).
		SetAllowedHosts(protorecord.BuildRepeatedString(slices.Sorted(maps.Keys(p.allowedHosts))...)).
		SetBlockedHosts(protorecord.BuildRepeatedString(slices.Sorted(maps.Keys(p.blockedHosts))...)).
		SetBlockAllHosts(p.blockAllHosts).
		SetAllBlockedMessage(p.allBlockedMessage)
}

// readDownloaderConfig reads the files that are provided to
// --downloader_config. If no files are provided, URLs are not
// rewritten. Like in Bazel, this can also be achieved by providing an
// empty path, regardless of which other files are provided.
func readDownloaderConfig(configPaths []string, workspacePath path.Parser) (*model_analysis_pb.DownloaderConfigBuilder, error) {
	parser := newDownloaderConfigParser()
	if slices.Contains(configPaths, "") {
		return parser.finalize(), nil
	}

	// Like Bazel, resolve relative paths against the workspace, as
	// opposed to the current working directory.
	workspacePathBuilder, scopeWalker := path.EmptyBuilder.Join(path.VoidScopeWalker)
	if err := path.Resolve(workspacePath, scopeWalker); err != nil {
		return nil, fmt.Errorf("failed to resolve workspace path: %w", err)
	}
	for _, configPath := range configPaths {
		configPathBuilder, scopeWalker := workspacePathBuilder.Join(path.VoidScopeWalker)
		if err := path.Resolve(path.LocalFormat.NewParser(configPath), scopeWalker); err != nil {
			return nil, fmt.Errorf("failed to resolve path %#v: %w", configPath, err)
		}
		configPathStr, err := path.LocalFormat.GetString(configPathBuilder)
		if err != nil {
			return nil, fmt.Errorf("failed to convert path %#v: %w", configPath, err)
		}
		contents, err := os.ReadFile(configPathStr)
		if err != nil {
			return nil, err
		}
		if err := parser.parse(string(contents)); err != nil {
			return nil, fmt.Errorf("%s: %w", configPathStr, err)
		}
	}
	return parser.finalize(), nil
}
