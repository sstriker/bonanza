package analysis

import (
	"slices"
	"testing"

	model_core "bonanza.build/pkg/model/core"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/stretchr/testify/require"
)

func TestGetRepoPlatformSourceTreeKeyPath(t *testing.T) {
	for _, testCase := range []struct {
		repoPlatformName string
		hostPath         path.ComponentPath
		expected         string
	}{
		{"linux", path.ComponentPath{path.MustNewComponent("usr"), path.MustNewComponent("lib")}, "copied_from_repo_platform/linux/usr/lib"},
		// Each repo platform has a directory of its own.
		{"macos", path.ComponentPath{path.MustNewComponent("usr"), path.MustNewComponent("lib")}, "copied_from_repo_platform/macos/usr/lib"},
		{"linux arm+", path.ComponentPath{path.MustNewComponent("usr"), path.MustNewComponent("lib")}, "copied_from_repo_platform/linux arm+/usr/lib"},
	} {
		keyPath := getRepoPlatformSourceTreeKeyPath(path.MustNewComponent(testCase.repoPlatformName), testCase.hostPath)
		require.Equal(t, testCase.expected, keyPath.GetUNIXString(), testCase)
	}
}

func TestGetRepoPlatformAbsolutePath(t *testing.T) {
	for _, testCase := range []struct {
		hostPath path.ComponentPath
		expected string
	}{
		{path.ComponentPath{}, "/"},
		{path.ComponentPath{path.MustNewComponent("a"), path.MustNewComponent("b")}, "/a/b"},
	} {
		require.Equal(t, testCase.expected, getRepoPlatformAbsolutePath(testCase.hostPath))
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
	var uncapturedSymlinkPaths []path.ComponentPath
	require.NoError(t, findUncapturedRepoPlatformSymlinks(
		jdk,
		&changeTrackingDirectoryLoadOptions[model_core.CreatedObjectTree]{context: t.Context()},
		jdkPath.ToComponentPath(),
		0,
		&uncapturedSymlinkPaths,
	))
	var uncapturedSymlinkPathStrs []string
	for _, p := range uncapturedSymlinkPaths {
		uncapturedSymlinkPathStrs = append(uncapturedSymlinkPathStrs, p.GetUNIXString())
	}
	slices.Sort(uncapturedSymlinkPathStrs)
	require.Equal(t, []string{
		"usr/lib/jvm/java-21-openjdk-amd64/docs",
		"usr/lib/jvm/java-21-openjdk-amd64/lib/libatk-wrapper.so",
		"usr/lib/jvm/java-21-openjdk-amd64/lib/security",
		"usr/lib/jvm/java-21-openjdk-amd64/lib/src.zip",
	}, uncapturedSymlinkPathStrs)
}
