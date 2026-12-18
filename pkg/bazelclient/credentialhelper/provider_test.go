package credentialhelper_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"bonanza.build/pkg/bazelclient/credentialhelper"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// helperEnvironmentVariable is set when the test binary is run as a
// credential helper, as opposed to running the tests.
const helperEnvironmentVariable = "BONANZA_TEST_CREDENTIAL_HELPER"

// helperBehavior describes how a credential helper created by
// writeHelper responds to requests.
type helperBehavior struct {
	// Response that is written to stdout.
	Response string `json:"response"`
	// Message that is written to stderr.
	Stderr string `json:"stderr"`
	// Exit code of the helper.
	ExitCode int `json:"exit_code"`
	// Whether the helper never responds.
	Hang bool `json:"hang"`
	// Time to wait before responding.
	Delay time.Duration `json:"delay"`
	// If set, the helper leaves a process behind that holds on to
	// its standard output, and writes its process ID to this file.
	ChildPID string `json:"child_pid"`
	// File to which a line is appended for every request.
	Counter string `json:"counter"`
}

// childEnvironmentVariable is set when the test binary is run as a
// process that a credential helper leaves behind.
const childEnvironmentVariable = "BONANZA_TEST_CREDENTIAL_HELPER_CHILD"

// TestMain either runs the tests, acts as a credential helper, or acts
// as a process that a credential helper leaves behind.
//
// Credential helpers are copies of the test binary, so that the tests
// don't depend on a shell or on the format of scripts that the
// operating system can execute. Each copy behaves as described by a
// file next to it.
func TestMain(m *testing.M) {
	if os.Getenv(childEnvironmentVariable) != "" {
		time.Sleep(10 * time.Second)
		os.Exit(0)
	}
	if os.Getenv(helperEnvironmentVariable) != "" {
		os.Exit(runHelper())
	}
	// Copies of the test binary that are run by the code under
	// test inherit this, as no environment is provided to them.
	os.Setenv(helperEnvironmentVariable, "1")
	os.Exit(m.Run())
}

func runHelper() int {
	executable, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	data, err := os.ReadFile(executable + ".json")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	var behavior helperBehavior
	if err := json.Unmarshal(data, &behavior); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}

	// Only accept requests that comply with the Credential Helper
	// Specification.
	if os.Args[len(os.Args)-1] != "get" {
		fmt.Fprintf(os.Stderr, "unexpected arguments %#v\n", os.Args[1:])
		return 2
	}
	var request struct {
		URI string `json:"uri"`
	}
	if err := json.NewDecoder(os.Stdin).Decode(&request); err != nil || request.URI == "" {
		fmt.Fprintf(os.Stderr, "invalid request: %v\n", err)
		return 2
	}

	if behavior.Counter != "" {
		f, err := os.OpenFile(behavior.Counter, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		_, err = f.WriteString("x\n")
		if err2 := f.Close(); err == nil {
			err = err2
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
	}
	if behavior.Hang {
		time.Sleep(time.Hour)
	}
	time.Sleep(behavior.Delay)
	if behavior.ChildPID != "" {
		child := exec.Command(executable)
		child.Env = append(os.Environ(), childEnvironmentVariable+"=1")
		child.Stdout = os.Stdout
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		if err := os.WriteFile(behavior.ChildPID, []byte(strconv.Itoa(child.Process.Pid)), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
	}
	fmt.Fprint(os.Stderr, behavior.Stderr)
	fmt.Print(behavior.Response)
	return behavior.ExitCode
}

// executableName returns the name under which a file can be executed
// by the operating system.
func executableName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// writeHelper creates a credential helper with the provided behavior,
// and returns its path.
func writeHelper(t *testing.T, directory, name string, behavior helperBehavior) string {
	executable, err := os.Executable()
	require.NoError(t, err)
	source, err := os.Open(executable)
	require.NoError(t, err)
	defer source.Close()

	helper := filepath.Join(directory, executableName(name))
	destination, err := os.OpenFile(helper, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	require.NoError(t, err)
	_, err = io.Copy(destination, source)
	require.NoError(t, err)
	require.NoError(t, destination.Close())

	data, err := json.Marshal(behavior)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(helper+".json", data, 0o644))
	return helper
}

// writeCountingHelper creates a credential helper that returns a fixed
// response, and records how often it was invoked.
func writeCountingHelper(t *testing.T, directory, name, response string) (string, string) {
	counter := filepath.Join(directory, name+".count")
	helper := writeHelper(t, directory, name, helperBehavior{
		Response: response,
		Counter:  counter,
	})
	return helper, counter
}

// newProvider creates a Provider with Bazel's default timeout and
// cache duration.
func newProvider(t *testing.T, values []string, workspacePath path.Parser) (*credentialhelper.Provider, error) {
	return credentialhelper.NewProviderFromFlags(values, 10*time.Second, 30*time.Minute, workspacePath, clock.SystemClock)
}

func invocations(t *testing.T, counter string) int {
	data, err := os.ReadFile(counter)
	if os.IsNotExist(err) {
		return 0
	}
	require.NoError(t, err)
	return len(data) / 2
}

func TestProvider(t *testing.T) {
	directory := t.TempDir()
	exactHelper, _ := writeCountingHelper(t, directory, "exact", `{"headers":{"Authorization":["Bearer exact"]}}`)
	wildcardHelper, _ := writeCountingHelper(t, directory, "wildcard", `{"headers":{"Authorization":["Bearer wildcard"]}}`)
	defaultHelper, _ := writeCountingHelper(t, directory, "default", `{"headers":{"Authorization":["Bearer default"]}}`)

	provider, err := newProvider(
		t,
		[]string{
			"credentials.example.com=" + exactHelper,
			"*.example.com=" + wildcardHelper,
			defaultHelper,
		},
		path.LocalFormat.NewParser(directory),
	)
	require.NoError(t, err)

	for uri, expected := range map[string]string{
		// Exact matches take precedence over wildcards.
		"grpcs://credentials.example.com:8443": "Bearer exact",
		// Wildcards match subdomains, and the domain itself.
		"grpcs://a.b.example.com": "Bearer wildcard",
		"grpcs://example.com":     "Bearer wildcard",
		// Anything else uses the default helper.
		"grpcs://example.org": "Bearer default",
		"unix:///tmp/socket":  "Bearer default",
	} {
		u, err := url.Parse(uri)
		require.NoError(t, err)
		headers, err := provider.GetHeaders(t.Context(), u)
		require.NoError(t, err, uri)
		require.Equal(t, map[string][]string{"Authorization": {expected}}, headers, uri)
	}
}

func TestProviderNonASCIIHost(t *testing.T) {
	directory := t.TempDir()
	helper, counter := writeCountingHelper(t, directory, "helper", `{"headers":{"Authorization":["Bearer default"]}}`)

	// Scopes containing non-ASCII characters are rejected, as
	// lower-casing them may yield another host than the one that
	// is connected to.
	_, err := newProvider(t, []string{"pyp\u0130.org=" + helper}, nil)
	require.EqualError(t, err, fmt.Sprintf("invalid --credential_helper=%#v: scope is not an ASCII host name", "pyp\u0130.org="+helper))

	// No helper, not even the default one, is used for such hosts.
	provider, err := newProvider(t, []string{helper}, nil)
	require.NoError(t, err)
	headers, err := provider.GetHeaders(t.Context(), &url.URL{Scheme: "grpcs", Host: "pyp\u0130.org"})
	require.NoError(t, err)
	require.Empty(t, headers)
	require.Equal(t, 0, invocations(t, counter))
}

func TestProviderNoHelper(t *testing.T) {
	provider, err := newProvider(t, nil, path.LocalFormat.NewParser(t.TempDir()))
	require.NoError(t, err)
	headers, err := provider.GetHeaders(t.Context(), &url.URL{Scheme: "grpcs", Host: "example.com"})
	require.NoError(t, err)
	require.Empty(t, headers)
}

func TestProviderCaching(t *testing.T) {
	directory := t.TempDir()
	uri := &url.URL{Scheme: "grpcs", Host: "example.com"}

	t.Run("UntilExpiration", func(t *testing.T) {
		expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		helper, counter := writeCountingHelper(t, directory, "expiring", `{"headers":{"Authorization":["Bearer token"]},"expires":"`+expires+`"}`)
		provider, err := newProvider(t, []string{helper}, path.LocalFormat.NewParser(directory))
		require.NoError(t, err)
		for range 3 {
			_, err := provider.GetHeaders(t.Context(), uri)
			require.NoError(t, err)
		}
		require.Equal(t, 1, invocations(t, counter))
	})

	t.Run("Concurrent", func(t *testing.T) {
		// Requests that are made while the helper runs should
		// wait for its response, instead of running it again.
		counter := filepath.Join(directory, "concurrent.count")
		helper := writeHelper(t, directory, "concurrent", helperBehavior{
			Response: `{"headers":{"Authorization":["Bearer token"]}}`,
			Counter:  counter,
			Delay:    time.Second,
		})
		provider, err := newProvider(t, []string{helper}, path.LocalFormat.NewParser(directory))
		require.NoError(t, err)
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				headers, err := provider.GetHeaders(t.Context(), uri)
				assert.NoError(t, err)
				assert.Equal(t, map[string][]string{"Authorization": {"Bearer token"}}, headers)
			})
		}
		wg.Wait()
		require.Equal(t, 1, invocations(t, counter))
	})

	t.Run("ConcurrentFailure", func(t *testing.T) {
		// Requests that wait for a helper that fails should
		// receive its error, instead of running it again.
		counter := filepath.Join(directory, "concurrentfailure.count")
		helper := writeHelper(t, directory, "concurrentfailure", helperBehavior{
			Stderr:   "Not logged in",
			ExitCode: 1,
			Counter:  counter,
			Delay:    time.Second,
		})
		provider, err := newProvider(t, []string{helper}, path.LocalFormat.NewParser(directory))
		require.NoError(t, err)
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				_, err := provider.GetHeaders(t.Context(), uri)
				assert.ErrorContains(t, err, "Not logged in")
			})
		}
		wg.Wait()
		require.Equal(t, 1, invocations(t, counter))

		// Subsequent requests run the helper again.
		_, err = provider.GetHeaders(t.Context(), uri)
		require.ErrorContains(t, err, "Not logged in")
		require.Equal(t, 2, invocations(t, counter))
	})

	t.Run("BeyondCacheDuration", func(t *testing.T) {
		// Like in Bazel, the cache duration only applies if
		// the helper returns no expiration time.
		expires := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
		helper, counter := writeCountingHelper(t, directory, "longlived", `{"headers":{"Authorization":["Bearer token"]},"expires":"`+expires+`"}`)
		provider, err := credentialhelper.NewProviderFromFlags([]string{helper}, 10*time.Second, 0, path.LocalFormat.NewParser(directory), clock.SystemClock)
		require.NoError(t, err)
		for range 3 {
			_, err := provider.GetHeaders(t.Context(), uri)
			require.NoError(t, err)
		}
		require.Equal(t, 1, invocations(t, counter))
	})

	t.Run("CacheDuration", func(t *testing.T) {
		// Without an expiration time, credentials are cached
		// for the cache duration, which is zero here.
		helper, counter := writeCountingHelper(t, directory, "noexpiry", `{"headers":{"Authorization":["Bearer token"]}}`)
		provider, err := credentialhelper.NewProviderFromFlags([]string{helper}, 10*time.Second, 0, path.LocalFormat.NewParser(directory), clock.SystemClock)
		require.NoError(t, err)
		for range 3 {
			_, err := provider.GetHeaders(t.Context(), uri)
			require.NoError(t, err)
		}
		require.Equal(t, 3, invocations(t, counter))
	})

	t.Run("Expired", func(t *testing.T) {
		// Credentials that have already expired are obtained
		// again for every request.
		helper, counter := writeCountingHelper(t, directory, "expired", `{"headers":{"Authorization":["Bearer token"]},"expires":"2000-01-01T00:00:00Z"}`)
		provider, err := newProvider(t, []string{helper}, path.LocalFormat.NewParser(directory))
		require.NoError(t, err)
		for range 3 {
			_, err := provider.GetHeaders(t.Context(), uri)
			require.NoError(t, err)
		}
		require.Equal(t, 3, invocations(t, counter))
	})
}

func TestProviderFailingHelper(t *testing.T) {
	directory := t.TempDir()
	helper := writeHelper(t, directory, "failing", helperBehavior{
		Stderr:   "no token available\n",
		ExitCode: 1,
	})
	provider, err := newProvider(t, []string{helper}, path.LocalFormat.NewParser(directory))
	require.NoError(t, err)
	_, err = provider.GetHeaders(t.Context(), &url.URL{Scheme: "grpcs", Host: "example.com"})
	require.ErrorContains(t, err, "no token available")
}

func TestNewProviderFromFlagsWorkspace(t *testing.T) {
	directory := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(directory, "tools"), 0o755))
	writeCountingHelper(t, filepath.Join(directory, "tools"), "helper", `{"headers":{"X-Workspace":["yes"]}}`)
	provider, err := newProvider(t, []string{"%workspace%/tools/" + executableName("helper")}, path.LocalFormat.NewParser(directory))
	require.NoError(t, err)
	headers, err := provider.GetHeaders(t.Context(), &url.URL{Scheme: "grpcs", Host: "example.com"})
	require.NoError(t, err)
	require.Equal(t, map[string][]string{"X-Workspace": {"yes"}}, headers)
}

func TestNewProviderFromFlagsNoWorkspace(t *testing.T) {
	// Outside of a workspace, helpers relative to the workspace
	// can't be resolved, and fail when used. Other helpers can
	// still be used.
	directory := t.TempDir()
	helper, _ := writeCountingHelper(t, directory, "helper", `{"headers":{"X-Absolute":["yes"]}}`)
	provider, err := newProvider(t, []string{
		"workspace.example.com=%workspace%/tools/helper",
		"absolute.example.com=" + helper,
	}, nil)
	require.NoError(t, err)

	_, err = provider.GetHeaders(t.Context(), &url.URL{Scheme: "grpcs", Host: "workspace.example.com"})
	require.EqualError(t, err, "credential helper \"%workspace%/tools/helper\" for \"grpcs://workspace.example.com\" is relative to the workspace, but the command is not run inside a workspace")

	headers, err := provider.GetHeaders(t.Context(), &url.URL{Scheme: "grpcs", Host: "absolute.example.com"})
	require.NoError(t, err)
	require.Equal(t, map[string][]string{"X-Absolute": {"yes"}}, headers)
}

// killProcess kills the process whose ID is stored in a file.
func killProcess(t *testing.T, pidPath string) {
	data, err := os.ReadFile(pidPath)
	require.NoError(t, err)
	pid, err := strconv.Atoi(string(data))
	require.NoError(t, err)
	process, err := os.FindProcess(pid)
	require.NoError(t, err)
	require.NoError(t, process.Kill())
	// Only Windows allows waiting for processes that are not
	// children, which is also where it matters that the process
	// is gone.
	process.Wait()
}

func TestProviderHelperLeavesChild(t *testing.T) {
	// A helper that exits while a process that it started still
	// holds on to its output should not block the request until
	// that process exits. Its response should be used.
	directory := t.TempDir()
	childPID := filepath.Join(directory, "leavechild.pid")
	helper := writeHelper(t, directory, "leavechild", helperBehavior{
		Response: `{"headers":{"Authorization":["Bearer token"]}}`,
		ChildPID: childPID,
	})
	// Windows doesn't allow executables of running processes to be
	// removed along with the temporary directory.
	t.Cleanup(func() { killProcess(t, childPID) })
	provider, err := newProvider(t, []string{helper}, path.LocalFormat.NewParser(directory))
	require.NoError(t, err)
	start := time.Now()
	headers, err := provider.GetHeaders(t.Context(), &url.URL{Scheme: "grpcs", Host: "example.com"})
	require.NoError(t, err)
	require.Equal(t, map[string][]string{"Authorization": {"Bearer token"}}, headers)
	require.Less(t, time.Since(start), 5*time.Second)
}

func TestProviderTimeout(t *testing.T) {
	directory := t.TempDir()
	helper := writeHelper(t, directory, "hanging", helperBehavior{Hang: true})
	provider, err := credentialhelper.NewProviderFromFlags([]string{helper}, 100*time.Millisecond, 30*time.Minute, path.LocalFormat.NewParser(directory), clock.SystemClock)
	require.NoError(t, err)
	start := time.Now()
	_, err = provider.GetHeaders(t.Context(), &url.URL{Scheme: "grpcs", Host: "example.com"})
	elapsed := time.Since(start)
	// The helper should have been started, and terminated once
	// the timeout expired, well before it would have exited on its
	// own.
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	require.GreaterOrEqual(t, elapsed, 100*time.Millisecond)
	require.Less(t, elapsed, time.Minute)
}

func TestParseDuration(t *testing.T) {
	for value, expected := range map[string]time.Duration{
		"0":     0,
		"10s":   10 * time.Second,
		"30m":   30 * time.Minute,
		"2h":    2 * time.Hour,
		"1d":    24 * time.Hour,
		"500ms": 500 * time.Millisecond,
		"7ns":   7,
	} {
		d, err := credentialhelper.ParseDuration(value)
		require.NoError(t, err, value)
		require.Equal(t, expected, d, value)
	}
	// Like in Bazel, only a single unit is accepted.
	for _, value := range []string{"", "10", "1h30m", "-1s", "1.5s", "10 s"} {
		_, err := credentialhelper.ParseDuration(value)
		require.Error(t, err, value)
	}
}
