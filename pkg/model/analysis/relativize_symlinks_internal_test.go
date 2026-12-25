package analysis

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/stretchr/testify/require"
)

// relativizeSymlinksTestEnvironment provides the values that
// relativizeSymlinks() requests, on a repo platform that has workers.
// Requesting any other value panics, as the embedded interface is nil.
type relativizeSymlinksTestEnvironment struct {
	moduleOrRepositoryContextEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

	hostPath           model_core.Message[model_analysis_pb.RepoPlatformHostPath_ValueView, model_core.CreatedObjectTree]
	requestedHostPaths []string
	sourceTree         model_core.Message[model_analysis_pb.SourceTree_ValueView, model_core.CreatedObjectTree]
	requestedPaths     []string
}

func (relativizeSymlinksTestEnvironment) GetRepoPlatformExecPkixPublicKeyValue(key *model_analysis_pb.RepoPlatformExecPkixPublicKey_KeyBuilder) model_core.Message[model_analysis_pb.RepoPlatformExecPkixPublicKey_ValueView, model_core.CreatedObjectTree] {
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](builderToView[model_analysis_pb.RepoPlatformExecPkixPublicKey_ValueView](
		(&model_analysis_pb.RepoPlatformExecPkixPublicKey_ValueBuilder{}).SetExecPkixPublicKey([]byte("key")),
	))
}

func (e *relativizeSymlinksTestEnvironment) GetRepoPlatformHostPathValue(key *model_analysis_pb.RepoPlatformHostPath_KeyBuilder) model_core.Message[model_analysis_pb.RepoPlatformHostPath_ValueView, model_core.CreatedObjectTree] {
	e.requestedHostPaths = append(e.requestedHostPaths, builderToView[model_analysis_pb.RepoPlatformHostPath_KeyView](key).GetAbsolutePath())
	return e.hostPath
}

func (e *relativizeSymlinksTestEnvironment) GetSourceTreeValue(key *model_analysis_pb.SourceTree_KeyBuilder) model_core.Message[model_analysis_pb.SourceTree_ValueView, model_core.CreatedObjectTree] {
	e.requestedPaths = append(e.requestedPaths, builderToView[model_analysis_pb.SourceTree_KeyView](key).GetPath())
	return e.sourceTree
}

func TestModuleOrRepositoryContextRelativizeSymlinks(t *testing.T) {
	var stableInputRootPath model_starlark.PathResolver
	require.NoError(t, path.Resolve(path.UNIXFormat.NewParser("/stable/root"), &stableInputRootPath))
	virtualRootScopeWalkerFactory, err := path.NewVirtualRootScopeWalkerFactory(stableInputRootPath.CurrentPath, nil)
	require.NoError(t, err)

	// Root directory of a repo platform containing /usr/bin/java,
	// on which /usr/lib is a directory. If libSymlink is set, /lib
	// is a symbolic link pointing to usr/lib.
	newRepoPlatformRootDirectory := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree], libSymlink bool) []protorecord.Built[model_filesystem_pb.DirectoryEntryView] {
		rootDirectory := []protorecord.Built[model_filesystem_pb.DirectoryEntryView]{
			testDirectoryContentsEntry(
				testDirectoryContentsEntry(
					(&model_filesystem_pb.DirectoryEntryBuilder{}).
						SetLeaf((&model_filesystem_pb.DirectoryLeafBuilder{}).
							SetNode((&model_filesystem_pb.DirectoryLeaf_NodeBuilder{}).
								SetName("java").
								SetFile(newTestFileProperties(patcher, "Hello", true).Build()).Build()).Build()).Build(),
				).Build(),
				testDirectoryContentsEntry().Build(),
				testDirectoryNodeEntry("bin", 0).Build(),
				testDirectoryNodeEntry("lib", 0).Build(),
			).Build(),
		}
		if libSymlink {
			rootDirectory = append(
				rootDirectory,
				(&model_filesystem_pb.DirectoryEntryBuilder{}).
					SetLeaf((&model_filesystem_pb.DirectoryLeafBuilder{}).
						SetNode((&model_filesystem_pb.DirectoryLeaf_NodeBuilder{}).
							SetName("lib").
							SetSymlink((&model_filesystem_pb.SymlinkPropertiesBuilder{}).
								SetTarget("usr/lib").Build()).Build()).Build()).Build(),
			)
		}
		return append(rootDirectory, testDirectoryNodeEntry("usr", 2).Build())
	}

	// relativizeSymlink creates a repo containing a symbolic link
	// having the provided target, and relativizes it. It returns
	// the paths for which RepoPlatformHostPath and SourceTree were
	// requested, and the new target of the symbolic link.
	relativizeSymlink := func(t *testing.T, libSymlink bool, target string) ([]string, []string, string) {
		repoComponent := newTestComponent("foo+")
		javaComponent := newTestComponent("java")
		repoDirectory := &testChangeTrackingDirectory{}
		require.NoError(t, repoDirectory.setSymlink(nil, javaComponent, path.UNIXFormat.NewParser(target)))
		externalDirectory := &testChangeTrackingDirectory{}
		externalDirectory.setDirectorySimple(repoComponent, repoDirectory)
		inputRootDirectory := &testChangeTrackingDirectory{}
		inputRootDirectory.setDirectorySimple(model_starlark.ComponentExternal, externalDirectory)

		e := &relativizeSymlinksTestEnvironment{
			hostPath: testMessageBuilderView[model_analysis_pb.RepoPlatformHostPath_ValueView](newTestMessage(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoPlatformHostPath_ValueBuilder {
				return (&model_analysis_pb.RepoPlatformHostPath_ValueBuilder{}).SetRootDirectory(protorecord.BuildRepeatedMessage(
					newRepoPlatformRootDirectory(patcher, libSymlink)...,
				))
			})),
			sourceTree: testMessageBuilderView[model_analysis_pb.SourceTree_ValueView](newTestMessage(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.SourceTree_ValueBuilder {
				return (&model_analysis_pb.SourceTree_ValueBuilder{}).SetRootDirectory(protorecord.BuildRepeatedMessage(
					testDirectoryContentsEntry(
						testDirectoryContentsEntry(newRepoPlatformRootDirectory(patcher, libSymlink)...).Build(),
						testDirectoryNodeEntry("linux", 1).Build(),
					).Build(),
					testDirectoryNodeEntry(copiedFromRepoPlatformName, 1).Build(),
				))
			})),
		}
		mrc := &moduleOrRepositoryContext[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
			context:          t.Context(),
			environment:      e,
			subdirectoryPath: path.ComponentPath{model_starlark.ComponentExternal, repoComponent},
			repoPlatformName: path.MustNewComponent("linux"),

			directoryCreationParameters: &model_filesystem.DirectoryCreationParameters{},
			directoryLoadOptions: &changeTrackingDirectoryLoadOptions[model_core.CreatedObjectTree]{
				context: t.Context(),
			},
			directoryReaders:              &DirectoryReaders[model_core.CreatedObjectTree]{},
			virtualRootScopeWalkerFactory: virtualRootScopeWalkerFactory,

			inputRootDirectory:    inputRootDirectory,
			loadedSourceTreePaths: map[string]struct{}{},
		}
		require.NoError(t, mrc.relativizeSymlinks(1))

		newTarget, scopeWalker := path.EmptyBuilder.Join(path.VoidScopeWalker)
		require.NoError(t, path.Resolve(repoDirectory.symlinks[javaComponent], scopeWalker))
		return e.requestedHostPaths, e.requestedPaths, newTarget.GetUNIXString()
	}

	t.Run("RepoPlatformPath", func(t *testing.T) {
		// Targets of symbolic links that refer to paths on the
		// repo platform should be rewritten to point into
		// copied_from_repo_platform, and SourceTree should be
		// requested for them directly.
		requestedHostPaths, requestedPaths, newTarget := relativizeSymlink(t, false, "/usr/bin/java")
		require.Empty(t, requestedHostPaths)
		require.Equal(t, []string{"copied_from_repo_platform/linux/usr/bin/java"}, requestedPaths)
		require.Equal(t, "../copied_from_repo_platform/linux/usr/bin/java", newTarget)
	})

	t.Run("RepoPlatformPathWithDotDotAfterDirectory", func(t *testing.T) {
		// Targets of symbolic links that refer to paths on the
		// repo platform may contain ".." components. As
		// SourceTree can't be requested for these, they should
		// be resolved by capturing the path, also if the
		// preceding component is a directory instead of a
		// symbolic link.
		requestedHostPaths, requestedPaths, newTarget := relativizeSymlink(t, false, "/usr/lib/../bin/java")
		require.Equal(t, []string{"/usr/lib/../bin/java"}, requestedHostPaths)
		require.Equal(t, []string{"copied_from_repo_platform/linux/usr/bin/java"}, requestedPaths)
		require.Equal(t, "../copied_from_repo_platform/linux/usr/bin/java", newTarget)
	})

	t.Run("RepoPlatformPathWithDotDotAfterSymlink", func(t *testing.T) {
		// ".." components should be resolved physically. As
		// /lib is a symbolic link to usr/lib, /lib/../bin/java
		// refers to /usr/bin/java, not /bin/java.
		requestedHostPaths, requestedPaths, newTarget := relativizeSymlink(t, true, "/lib/../bin/java")
		require.Equal(t, []string{"/lib/../bin/java"}, requestedHostPaths)
		require.Equal(t, []string{"copied_from_repo_platform/linux/usr/bin/java"}, requestedPaths)
		require.Equal(t, "../copied_from_repo_platform/linux/usr/bin/java", newTarget)
	})

	t.Run("RepoPlatformPathWithDotDotAboveRootDirectory", func(t *testing.T) {
		// Like on the repo platform, "/.." should resolve to
		// "/", so that the target does not escape
		// copied_from_repo_platform.
		requestedHostPaths, requestedPaths, newTarget := relativizeSymlink(t, false, "/usr/../../usr/bin/java")
		require.Equal(t, []string{"/usr/../../usr/bin/java"}, requestedHostPaths)
		require.Equal(t, []string{"copied_from_repo_platform/linux/usr/bin/java"}, requestedPaths)
		require.Equal(t, "../copied_from_repo_platform/linux/usr/bin/java", newTarget)
	})

	t.Run("RepoPlatformPathWithDotDotNonExistent", func(t *testing.T) {
		// If the path preceding a ".." component does not
		// exist, the target does not exist either. The symbolic
		// link should remain dangling, without capturing
		// anything else.
		requestedHostPaths, requestedPaths, newTarget := relativizeSymlink(t, false, "/missing/../usr/bin/java")
		require.Equal(t, []string{"/missing/../usr/bin/java"}, requestedHostPaths)
		require.Empty(t, requestedPaths)
		require.Equal(t, "java", newTarget)
	})
}
