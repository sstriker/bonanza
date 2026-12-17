package credentialhelper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"bonanza.build/pkg/credentials"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

// workspacePrefix is the prefix of paths of credential helpers that are
// relative to the workspace.
const workspacePrefix = "%workspace%/"

var durationPattern = regexp.MustCompile("^([0-9]+)(d|h|m|s|ms|ns)$")

// ParseDuration parses the value of --credential_helper_timeout or
// --credential_helper_cache_duration. Like Bazel, it only accepts a
// number followed by a single unit, or "0".
func ParseDuration(value string) (time.Duration, error) {
	if value == "0" {
		return 0, nil
	}
	match := durationPattern.FindStringSubmatch(value)
	if match == nil {
		return 0, fmt.Errorf("illegal duration %#v", value)
	}
	n, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("illegal duration %#v: %w", value, err)
	}
	unit := map[string]time.Duration{
		"d":  24 * time.Hour,
		"h":  time.Hour,
		"m":  time.Minute,
		"s":  time.Second,
		"ms": time.Millisecond,
		"ns": time.Nanosecond,
	}[match[2]]
	return time.Duration(n) * unit, nil
}

// Provider of credentials for URIs, obtained from credential helpers
// configured through --credential_helper. Credential helpers implement
// the Credential Helper Specification
// (https://github.com/EngFlow/credential-helper-spec).
type Provider struct {
	clock         clock.Clock
	timeout       time.Duration
	cacheDuration time.Duration
	// Directory in which helpers run. If empty, they run in the
	// current working directory.
	workingDirectory string
	defaultHelper    string
	hostHelpers      map[string]string
	suffixHelpers    map[string]string

	lock  sync.Mutex
	cache map[cacheKey]*cacheEntry
}

type cacheKey struct {
	helper string
	uri    string
}

// cacheEntry holds the response of a credential helper. Concurrent
// requests for the same key wait for the helper that is already
// running, instead of running it once more.
type cacheEntry struct {
	// Closed once the fields below are set.
	ready chan struct{}

	headers    map[string][]string
	expiration time.Time
	err        error
}

// NewProviderFromFlags creates a Provider for the values of
// --credential_helper, which have the form [scope=]path. Like in
// Bazel, a scope is either a host name, or a host name prefixed with
// "*.", which matches the host and all of its subdomains. Helpers
// without a scope are used for all other URIs. A path starting with
// %workspace% is relative to the workspace, and a path without slashes
// is looked up through $PATH. Like in Bazel, helpers run in the
// workspace directory. A nil workspace path indicates that the command
// is not run inside a workspace, in which case helpers run in the
// current working directory, and helpers relative to %workspace% fail
// when used. Helpers that don't respond within the timeout
// fail. Credentials are cached until the expiration time the helper
// returns, or for the cache duration if it returns none.
func NewProviderFromFlags(values []string, timeout, cacheDuration time.Duration, workspacePath path.Parser, clock clock.Clock) (*Provider, error) {
	p := &Provider{
		clock:         clock,
		timeout:       timeout,
		cacheDuration: cacheDuration,
		hostHelpers:   map[string]string{},
		suffixHelpers: map[string]string{},
		cache:         map[cacheKey]*cacheEntry{},
	}
	var workspaceBuilder *path.Builder
	if workspacePath != nil {
		var scopeWalker path.ScopeWalker
		workspaceBuilder, scopeWalker = path.EmptyBuilder.Join(path.VoidScopeWalker)
		if err := path.Resolve(workspacePath, scopeWalker); err != nil {
			return nil, fmt.Errorf("failed to resolve workspace path: %w", err)
		}
		var err error
		p.workingDirectory, err = path.LocalFormat.GetString(workspaceBuilder)
		if err != nil {
			return nil, fmt.Errorf("failed to stringify workspace path: %w", err)
		}
	}
	for _, value := range values {
		scope, helper, hasScope := strings.Cut(value, "=")
		if !hasScope {
			scope, helper = "", value
		}
		if helper == "" {
			return nil, fmt.Errorf("invalid --credential_helper=%#v: no path to a helper provided", value)
		}
		if relativeHelper, ok := strings.CutPrefix(helper, workspacePrefix); ok && workspaceBuilder != nil {
			helperPath, scopeWalker := workspaceBuilder.Join(path.NewRelativeScopeWalker(path.VoidComponentWalker))
			if err := path.Resolve(path.LocalFormat.NewParser(relativeHelper), scopeWalker); err != nil {
				return nil, fmt.Errorf("invalid --credential_helper=%#v: %w", value, err)
			}
			var err error
			helper, err = path.LocalFormat.GetString(helperPath)
			if err != nil {
				return nil, fmt.Errorf("invalid --credential_helper=%#v: %w", value, err)
			}
		}
		if !hasScope {
			p.defaultHelper = helper
			continue
		}
		// Host names are case insensitive.
		canonicalScope, ok := credentials.CanonicalHost(scope)
		if !ok {
			return nil, fmt.Errorf("invalid --credential_helper=%#v: scope is not an ASCII host name", value)
		}
		if domain, ok := strings.CutPrefix(canonicalScope, "*."); ok {
			p.suffixHelpers[domain] = helper
		} else {
			p.hostHelpers[canonicalScope] = helper
		}
	}
	return p, nil
}

// GetTimeout returns the maximum amount of time a credential helper
// may take to respond.
func (p *Provider) GetTimeout() time.Duration {
	return p.timeout
}

// findHelper returns the path of the credential helper to use for a
// given host, using the same precedence as Bazel: a helper for the
// exact host, followed by a wildcard helper for the closest parent
// domain, followed by the default helper. Unlike Bazel, no helper is
// used for hosts containing non-ASCII characters, not even the default
// one, as the host that is connected to may differ from the one that
// credentials are obtained for.
func (p *Provider) findHelper(host string) string {
	if host == "" {
		// URIs like unix:// have no host, in which case only
		// the default helper applies.
		return p.defaultHelper
	}
	host, ok := credentials.CanonicalHost(host)
	if !ok {
		return ""
	}
	if helper, ok := p.hostHelpers[host]; ok {
		return helper
	}
	for domain := host; ; {
		if helper, ok := p.suffixHelpers[domain]; ok {
			return helper
		}
		_, parent, ok := strings.Cut(domain, ".")
		if !ok {
			return p.defaultHelper
		}
		domain = parent
	}
}

// HasHelper returns whether a credential helper is configured for a
// given URI.
func (p *Provider) HasHelper(uri *url.URL) bool {
	return p.findHelper(uri.Hostname()) != ""
}

// getCredentialsResponse is the response of the "get" command of a
// credential helper.
type getCredentialsResponse struct {
	Headers map[string][]string `json:"headers"`
	Expires string              `json:"expires"`
}

// GetHeaders returns the headers that need to be attached to requests
// to a given URI, as returned by the credential helper configured for
// its host. If no helper is configured, no headers are returned.
func (p *Provider) GetHeaders(ctx context.Context, uri *url.URL) (map[string][]string, error) {
	helper := p.findHelper(uri.Hostname())
	if helper == "" {
		return nil, nil
	}
	if strings.HasPrefix(helper, workspacePrefix) {
		// NewProviderFromFlags() only leaves these paths in
		// place if no workspace path was provided.
		return nil, fmt.Errorf("credential helper %#v for %#v is relative to the workspace, but the command is not run inside a workspace", helper, uri.String())
	}

	key := cacheKey{helper: helper, uri: uri.String()}
	now := p.clock.Now()
	p.lock.Lock()
	entry, ok := p.cache[key]
	if ok {
		select {
		case <-entry.ready:
			if entry.err == nil && now.Before(entry.expiration) {
				p.lock.Unlock()
				return entry.headers, nil
			}
			ok = false
		default:
			// The helper is already running.
		}
	}
	if !ok {
		// Run the helper in the background, so that callers
		// that are canceled don't cancel it for the others that
		// wait for its response. Its runtime is bounded by the
		// timeout of helpers.
		entry = &cacheEntry{ready: make(chan struct{})}
		p.cache[key] = entry
		go func() {
			headers, expiration, err := p.runHelper(context.WithoutCancel(ctx), helper, key.uri, now)
			p.lock.Lock()
			entry.headers, entry.expiration, entry.err = headers, expiration, err
			if err != nil && p.cache[key] == entry {
				// Let subsequent calls run the helper
				// again.
				delete(p.cache, key)
			}
			close(entry.ready)
			p.lock.Unlock()
		}()
	}
	p.lock.Unlock()

	select {
	case <-entry.ready:
		return entry.headers, entry.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// runHelper runs a credential helper to obtain the headers for a URI,
// and the time until which they may be cached.
func (p *Provider) runHelper(ctx context.Context, helper, uri string, now time.Time) (map[string][]string, time.Time, error) {
	request, err := json.Marshal(map[string]string{"uri": uri})
	if err != nil {
		return nil, time.Time{}, err
	}
	ctxWithTimeout, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	cmd := exec.CommandContext(ctxWithTimeout, helper, "get")
	cmd.Dir = p.workingDirectory
	// Don't let processes that the helper leaves behind, holding
	// on to its output, delay the response or keep it from timing
	// out.
	cmd.WaitDelay = time.Second
	cmd.Stdin = bytes.NewReader(request)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	// A helper that exited successfully, while processes that it
	// left behind still hold on to its output, has responded.
	if err := cmd.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return nil, time.Time{}, fmt.Errorf("credential helper %#v failed for %#v: %w: %s", helper, uri, err, strings.TrimSpace(stderr.String()))
	}
	var response getCredentialsResponse
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		return nil, time.Time{}, fmt.Errorf("credential helper %#v returned an invalid response for %#v: %w", helper, uri, err)
	}

	expiration := now.Add(p.cacheDuration)
	if response.Expires != "" {
		expiration, err = time.Parse(time.RFC3339, response.Expires)
		if err != nil {
			return nil, time.Time{}, fmt.Errorf("credential helper %#v returned an invalid expiration time for %#v: %w", helper, uri, err)
		}
	}
	return response.Headers, expiration, nil
}
