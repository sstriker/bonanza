package analysis

import (
	"slices"
	"testing"

	model_core "bonanza.build/pkg/model/core"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/stretchr/testify/require"
)

func TestGetRepoPlatformSourceTreeKeyPath(t *testing.T) {
	for hostPath, expected := range map[string]string{
		"/usr/lib":             "copied_from_repo_platform/usr/lib",
		"/usr/lib/../bin/java": "copied_from_repo_platform/usr/lib/../bin/java",
		// Trailing slashes are not part of the key.
		"/etc/foo/": "copied_from_repo_platform/etc/foo",
	} {
		b, scopeWalker := path.EmptyBuilder.Join(path.VoidScopeWalker)
		require.NoError(t, path.Resolve(path.UNIXFormat.NewParser(hostPath), scopeWalker))
		keyPath, err := getRepoPlatformSourceTreeKeyPath(b)
		require.NoError(t, err, hostPath)
		require.Equal(t, expected, keyPath, hostPath)
	}
}

func TestGetRepoPlatformAbsolutePath(t *testing.T) {
	for _, testCase := range []struct {
		hostPath path.Parser
		expected string
	}{
		{path.ForwardPath{}, "/"},
		{path.NewForwardPath(path.MustNewComponent("a"), path.MustNewComponent("b")), "/a/b"},
		{path.UNIXFormat.NewParser("usr/lib/../bin/java"), "/usr/lib/../bin/java"},
	} {
		absolutePath, err := getRepoPlatformAbsolutePath(testCase.hostPath)
		require.NoError(t, err)
		require.Equal(t, testCase.expected, absolutePath)
	}
}

func TestFindUncapturedRepoPlatformSymlinks(t *testing.T) {
	// Layout of Debian's OpenJDK package. Symbolic links whose
	// targets ascend above the captured directory, or are
	// absolute, need to be captured separately. This includes
	// symbolic links that are dangling on the host.
	lib := &testChangeTrackingDirectory{}
	lib.setSymlinkSimple(newTestComponent("src.zip"), path.UNIXFormat.NewParser("../../openjdk-21/src.zip"))
	lib.setSymlinkSimple(newTestComponent("libatk-wrapper.so"), path.UNIXFormat.NewParser("../../../x86_64-linux-gnu/jni/libatk-wrapper.so"))
	lib.setSymlinkSimple(newTestComponent("security"), path.UNIXFormat.NewParser("/etc/java-21-openjdk/security"))
	lib.setSymlinkSimple(newTestComponent("release"), path.UNIXFormat.NewParser("../release"))
	jdk := &testChangeTrackingDirectory{}
	jdk.setSymlinkSimple(newTestComponent("docs"), path.UNIXFormat.NewParser("../../../share/doc/openjdk-21-jre-headless"))
	jdk.setSymlinkSimple(newTestComponent("release"), path.UNIXFormat.NewParser("RELEASE"))
	jdk.setFileSimple(newTestComponent("RELEASE"), newTestFile(t, "JAVA_VERSION=21", false))
	jdk.setDirectorySimple(newTestComponent("lib"), lib)

	jdkPath, err := parseForwardPath("usr/lib/jvm/java-21-openjdk-amd64", path.NewRelativeScopeWalker)
	require.NoError(t, err)
	var uncapturedSymlinkPaths []string
	require.NoError(t, findUncapturedRepoPlatformSymlinks(
		jdk,
		&changeTrackingDirectoryLoadOptions[model_core.CreatedObjectTree]{context: t.Context()},
		jdkPath,
		0,
		&uncapturedSymlinkPaths,
	))
	slices.Sort(uncapturedSymlinkPaths)
	require.Equal(t, []string{
		"/usr/lib/jvm/java-21-openjdk-amd64/docs",
		"/usr/lib/jvm/java-21-openjdk-amd64/lib/libatk-wrapper.so",
		"/usr/lib/jvm/java-21-openjdk-amd64/lib/security",
		"/usr/lib/jvm/java-21-openjdk-amd64/lib/src.zip",
	}, uncapturedSymlinkPaths)
}

func TestRewriteRepoPlatformSymlinkTarget(t *testing.T) {
	for _, testCase := range []struct {
		target    string
		depth     uint32
		newTarget string
		changed   bool
	}{
		// Relative targets that don't escape the root directory
		// should be left alone.
		{"foo", 0, "foo", false},
		{"../foo", 1, "../foo", false},
		{"../../bin/foo", 3, "../../bin/foo", false},
		{"a/../../b", 1, "a/../../b", false},

		// Absolute targets should be made relative to the root
		// directory.
		{"/etc/alternatives/java", 0, "etc/alternatives/java", true},
		{"/etc/alternatives/java", 3, "../../../etc/alternatives/java", true},
		{"/", 0, ".", true},
		{"/", 2, "../..", true},

		// As "/.." resolves to "/", leading ".." components
		// escaping the root directory should be dropped.
		{"../../foo", 1, "../foo", true},
		{"../..", 0, ".", true},
		{"/../foo", 2, "../../foo", true},
	} {
		newTarget, changed := rewriteRepoPlatformSymlinkTarget(testCase.target, testCase.depth)
		require.Equal(t, testCase.newTarget, newTarget, testCase)
		require.Equal(t, testCase.changed, changed, testCase)
	}
}
