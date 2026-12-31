package analysis_test

import (
	"archive/tar"
	"fmt"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

// testRepoPlatformImageEntries is the contents of a small image, which
// contains the symbolic links that are commonly found in images of
// Linux distributions.
var testRepoPlatformImageEntries = []testArchiveEntry{
	{name: "bin", typeflag: tar.TypeSymlink, linkname: "usr/bin"},
	{name: "usr/bin/sh", typeflag: tar.TypeReg, mode: 0o755, body: "#!"},
	{name: "usr/bin/cc", typeflag: tar.TypeSymlink, linkname: "gcc"},
	{name: "usr/bin/gcc", typeflag: tar.TypeSymlink, linkname: "/usr/lib/gcc/gcc-15"},
	{name: "usr/bin/README", typeflag: tar.TypeReg, mode: 0o644, body: "not a program"},
	{name: "usr/lib/gcc/gcc-15", typeflag: tar.TypeReg, mode: 0o755, body: "ELF"},
	{name: "usr/lib/up", typeflag: tar.TypeSymlink, linkname: "../../../../etc"},
	{name: "usr/local/bin/", typeflag: tar.TypeDir},
	{name: "etc/os-release", typeflag: tar.TypeReg, mode: 0o644, body: "ID=test"},
	{name: "etc/mtab", typeflag: tar.TypeSymlink, linkname: "../proc/self/mounts"},
	{name: "etc/dangling", typeflag: tar.TypeSymlink, linkname: "missing"},
	{name: "etc/loop1", typeflag: tar.TypeSymlink, linkname: "loop2"},
	{name: "etc/loop2", typeflag: tar.TypeSymlink, linkname: "loop1"},
	{name: "etc/null", typeflag: tar.TypeSymlink, linkname: "/dev/null"},
	// Directories that the sandbox mounts are hidden by its own.
	{name: "dev/sda", typeflag: tar.TypeReg, body: "disk"},
	{name: "proc/cpuinfo", typeflag: tar.TypeReg, body: "cpu"},
	{name: "tmp/leftover", typeflag: tar.TypeReg, body: "old"},
}

// newTestRepoPlatformRootValue returns the value of RepoPlatformRoot for
// an image containing the provided entries.
func (bct *baseComputerTester) newTestRepoPlatformRootValue(t *testing.T, ctrl *gomock.Controller, entries []testArchiveEntry) model_core.Message[model_analysis_pb.RepoPlatformRoot_ValueView, model_core.CreatedObjectTree] {
	archiveContents := bct.computeArchiveContents(t.Context(), t, ctrl, model_analysis_pb.ExtractOptions_TAR, newTestTarball(t, newNopCompressor, entries), true)
	require.NoError(t, archiveContents.err)
	archiveContentsValue := model_core.Unpatch(createdObjectTreeCapturer{}, model_core.BuildPatched(archiveContents.value)).Decay()
	return testMessageBuilderView[model_analysis_pb.RepoPlatformRoot_ValueView](model_core.Nested(archiveContentsValue, (&model_analysis_pb.RepoPlatformRoot_ValueBuilder{}).
		SetRoot(protorecord.NewEmbedded(archiveContentsValue.Message.GetContents(), func(oldIndex int) *int { return &oldIndex }))))
}

func TestRepoPlatformImagePath(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)
	root := bct.newTestRepoPlatformRootValue(t, ctrl, testRepoPlatformImageEntries)

	computeRepoPlatformImagePath := func(t *testing.T, p string) (model_core.Message[model_analysis_pb.RepoPlatformImagePath_ValueView, model_core.CreatedObjectTree], error) {
		e := NewMockRepoPlatformImagePathEnvironmentForTesting(ctrl)
		e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).
			Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{
				DirectoryEntries: newTestDirectoryEntriesReader(bct),
			}, true)
		e.EXPECT().GetRepoPlatformRootValue(eqKey((&model_analysis_pb.RepoPlatformRoot_KeyBuilder{}).SetRepoPlatformName("linux"))).
			Return(root)
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(createdObjectTreeCapturer{}.CaptureExistingObject).AnyTimes()
		value, err := bct.computer.ComputeRepoPlatformImagePathValue(
			ctx,
			testBuilderView[model_analysis_pb.RepoPlatformImagePath_KeyView](
				(&model_analysis_pb.RepoPlatformImagePath_KeyBuilder{}).
					SetRepoPlatformName("linux").
					SetPath(p),
			),
			e,
		)
		if err != nil {
			return model_core.Message[model_analysis_pb.RepoPlatformImagePath_ValueView, model_core.CreatedObjectTree]{}, err
		}
		return model_core.Unpatch(createdObjectTreeCapturer{}, model_core.BuildPatched(value)).Decay(), nil
	}
	// requirePath requires that a path resolves to a node of a
	// given kind and real path. The type of the kind is not
	// exported, meaning it is compared by name.
	requirePath := func(t *testing.T, p string, node fmt.Stringer, realPath string) model_core.Message[model_analysis_pb.RepoPlatformImagePath_ValueView, model_core.CreatedObjectTree] {
		t.Helper()
		v, err := computeRepoPlatformImagePath(t, p)
		require.NoError(t, err, p)
		require.Equal(t, node.String(), v.Message.WhichNode().String(), p)
		if node.String() != model_analysis_pb.RepoPlatformImagePath_Value_Nonexistent_case.String() {
			require.Equal(t, realPath, v.Message.GetRealPath(), p)
		}
		return v
	}

	t.Run("MissingDependency", func(t *testing.T) {
		e := NewMockRepoPlatformImagePathEnvironmentForTesting(ctrl)
		e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).
			Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{}, true)
		e.EXPECT().GetRepoPlatformRootValue(gomock.Any()).
			Return(model_core.Message[model_analysis_pb.RepoPlatformRoot_ValueView, model_core.CreatedObjectTree]{})
		_, err := bct.computer.ComputeRepoPlatformImagePathValue(
			ctx,
			testBuilderView[model_analysis_pb.RepoPlatformImagePath_KeyView](
				(&model_analysis_pb.RepoPlatformImagePath_KeyBuilder{}).SetRepoPlatformName("linux").SetPath("etc"),
			),
			e,
		)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("FilesAndDirectories", func(t *testing.T) {
		v := requirePath(t, "etc/os-release", model_analysis_pb.RepoPlatformImagePath_Value_File_case, "etc/os-release")
		require.False(t, v.Message.GetFile().GetIsExecutable())
		require.True(t, v.Message.GetFile().GetContents().IsSet())
		requirePath(t, "usr/local/bin", model_analysis_pb.RepoPlatformImagePath_Value_Directory_case, "usr/local/bin")
		requirePath(t, "", model_analysis_pb.RepoPlatformImagePath_Value_Directory_case, "")
		requirePath(t, "etc/missing", model_analysis_pb.RepoPlatformImagePath_Value_Nonexistent_case, "")
		// A file used as a directory does not exist.
		requirePath(t, "etc/os-release/x", model_analysis_pb.RepoPlatformImagePath_Value_Nonexistent_case, "")
	})

	t.Run("SymbolicLinks", func(t *testing.T) {
		// Relative and absolute targets, in the last and in a
		// middle component.
		requirePath(t, "bin/sh", model_analysis_pb.RepoPlatformImagePath_Value_File_case, "usr/bin/sh")
		v := requirePath(t, "bin/cc", model_analysis_pb.RepoPlatformImagePath_Value_File_case, "usr/lib/gcc/gcc-15")
		require.True(t, v.Message.GetFile().GetIsExecutable())
		requirePath(t, "bin", model_analysis_pb.RepoPlatformImagePath_Value_Directory_case, "usr/bin")
		// ".." above the root directory yields the root
		// directory, as it does in the sandbox.
		requirePath(t, "usr/lib/up/os-release", model_analysis_pb.RepoPlatformImagePath_Value_File_case, "etc/os-release")
		// Dangling symbolic links and loops don't exist.
		requirePath(t, "etc/dangling", model_analysis_pb.RepoPlatformImagePath_Value_Nonexistent_case, "")
		requirePath(t, "etc/loop1", model_analysis_pb.RepoPlatformImagePath_Value_Nonexistent_case, "")
	})

	t.Run("Sandbox", func(t *testing.T) {
		// The directories that the sandbox mounts take the
		// place of those of the image, whatever it contains.
		requirePath(t, "dev/null", model_analysis_pb.RepoPlatformImagePath_Value_SandboxDevice_case, "dev/null")
		requirePath(t, "dev/pts", model_analysis_pb.RepoPlatformImagePath_Value_SandboxDirectory_case, "dev/pts")
		requirePath(t, "dev/ptmx", model_analysis_pb.RepoPlatformImagePath_Value_SandboxDevice_case, "dev/pts/ptmx")
		requirePath(t, "dev/sda", model_analysis_pb.RepoPlatformImagePath_Value_Nonexistent_case, "")
		for _, p := range []string{"tmp", "proc", "sys"} {
			requirePath(t, p, model_analysis_pb.RepoPlatformImagePath_Value_SandboxDirectory_case, p)
		}
		requirePath(t, "tmp/leftover", model_analysis_pb.RepoPlatformImagePath_Value_Nonexistent_case, "")
		// Nothing exists below /proc and /sys, as these
		// contain the kernel's state of the worker. This also
		// applies to symbolic links of the image pointing there.
		requirePath(t, "proc/cpuinfo", model_analysis_pb.RepoPlatformImagePath_Value_Nonexistent_case, "")
		requirePath(t, "etc/mtab", model_analysis_pb.RepoPlatformImagePath_Value_Nonexistent_case, "")
		requirePath(t, "dev/stdin", model_analysis_pb.RepoPlatformImagePath_Value_Nonexistent_case, "")
		// Symbolic links of the image may point to devices.
		requirePath(t, "etc/null", model_analysis_pb.RepoPlatformImagePath_Value_SandboxDevice_case, "dev/null")
	})

	t.Run("InvalidPath", func(t *testing.T) {
		for _, p := range []string{"usr/../etc", "./etc", "/etc", "etc/", "usr//bin"} {
			_, err := computeRepoPlatformImagePath(t, p)
			require.Error(t, err, p)
		}
	})
}
