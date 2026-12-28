package analysis_test

import (
	"fmt"
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/glob"
	"bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestPackagesAtAndBelow(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)
	analysisEncoders := bct.newAnalysisEncoders()

	// packageDirectory creates a directory that contains a BUILD
	// file, followed by a number of child directories.
	buildFileLeaves := &testLeaves{
		Files: []*testFileNode{{
			Name:       "BUILD.bazel",
			Properties: &model_filesystem_pb.FilePropertiesBuilder{},
		}},
	}
	packageDirectory := func(children ...testDirectoryNode) []*model_filesystem_pb.DirectoryEntryBuilder {
		return withDirectories(newTestDirectory(buildFileLeaves), children...)
	}
	plainDirectory := func(children ...testDirectoryNode) []*model_filesystem_pb.DirectoryEntryBuilder {
		return withDirectories(newTestDirectory(emptyLeaves), children...)
	}

	// compute computes the packages below "@@main+//foo" for a
	// directory hierarchy where "foo" has the provided children.
	compute := func(t *testing.T, fooChildren []testDirectoryNode, includes, excludes []string) (analysis.PatchedPackagesAtAndBelowValue[model_core.CreatedObjectTree], error) {
		e := NewMockPackagesAtAndBelowEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(analysisEncoders, true)
		e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).DoAndReturn(createdObjectTreeCapturer{}.CaptureCreatedObject).AnyTimes()
		e.EXPECT().GetDirectoryAccessParametersObject(
			eqKey(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{}),
		).Return(&analysis.DirectoryReaders[model_core.CreatedObjectTree]{
			DirectoryEntries: model_parser.LookupParsedObjectReader(
				bct.parsedObjectPoolIngester,
				model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]](),
			),
		}, true)
		e.EXPECT().GetSourceTreeValue(
			eqKey((&model_analysis_pb.SourceTree_KeyBuilder{}).SetPath("main+/foo")),
		).Return(newBuilderView[model_analysis_pb.SourceTree_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.SourceTree_ValueBuilder {
			return setTestMessages(&model_analysis_pb.SourceTree_ValueBuilder{}, plainDirectory(
				directoryNode("main+", plainDirectory(
					directoryNode("foo", packageDirectory(fooChildren...)),
				)),
			), (*model_analysis_pb.SourceTree_ValueBuilder).SetRootDirectory)
		}))

		var pattern []byte
		if includes != nil {
			pattern = util.Must(glob.NewNFAFromPatterns(includes, excludes)).Bytes()
		}
		return bct.computer.ComputePackagesAtAndBelowValue(ctx, testBuilderView[model_analysis_pb.PackagesAtAndBelow_KeyView]((&model_analysis_pb.PackagesAtAndBelow_KeyBuilder{}).SetBasePackage("@@main+//foo").SetPattern(pattern)), e)
	}

	// requirePackagesBelowBasePackage checks that the paths of the
	// packages below the base package are stored as leaves of the
	// root of the B-tree, without referencing any objects, which is
	// the case for lists that are smaller than the minimum object
	// size.
	requirePackagesBelowBasePackage := func(t *testing.T, value analysis.PatchedPackagesAtAndBelowValue[model_core.CreatedObjectTree], err error, want []string) {
		t.Helper()
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.PackagesAtAndBelow_ValueBuilder {
			return setTestPathNodes((&model_analysis_pb.PackagesAtAndBelow_ValueBuilder{}).
				SetPackageAtBasePackage(true), want, (*model_analysis_pb.PackagesAtAndBelow_ValueBuilder).SetPackagesBelowBasePackage)
		}, value)
	}

	// Directory hierarchy below "@@main+//foo" containing packages
	// "a", "b/c", "b/d/e" and "x". "a/nested" is a package as well,
	// but it should not be returned, as it is contained in "a".
	fooChildren := []testDirectoryNode{
		directoryNode("a", packageDirectory(
			directoryNode("nested", packageDirectory()),
		)),
		directoryNode("b", plainDirectory(
			directoryNode("c", packageDirectory()),
			directoryNode("d", plainDirectory(
				directoryNode("e", packageDirectory()),
			)),
		)),
		directoryNode("x", packageDirectory()),
	}

	t.Run("NoPattern", func(t *testing.T) {
		// Providing a pattern is mandatory.
		_, err := compute(t, fooChildren, nil, nil)
		require.ErrorContains(t, err, "invalid pattern")
	})

	for name, testCase := range map[string]struct {
		includes []string
		excludes []string
		expected []string
	}{
		"All":            {includes: []string{"**"}, expected: []string{"a", "b/c", "b/d/e", "x"}},
		"SingleLevel":    {includes: []string{"*"}, expected: []string{"a", "x"}},
		"Prefix":         {includes: []string{"b/*"}, expected: []string{"b/c"}},
		"Exclude":        {includes: []string{"**"}, excludes: []string{"b/d/**"}, expected: []string{"a", "b/c", "x"}},
		"NestedPackage":  {includes: []string{"a/nested"}, expected: nil},
		"NoMatches":      {includes: []string{"y"}, expected: nil},
		"ExactDirectory": {includes: []string{"b/d/e"}, expected: []string{"b/d/e"}},
	} {
		t.Run(name, func(t *testing.T) {
			value, err := compute(t, fooChildren, testCase.includes, testCase.excludes)
			requirePackagesBelowBasePackage(t, value, err, testCase.expected)
		})
	}

	t.Run("Pruning", func(t *testing.T) {
		// Directories that cannot contain any matches should
		// not be inspected. Directory "broken" has invalid
		// contents, causing an error if it is inspected.
		children := append([]testDirectoryNode{
			directoryNode("broken", []*model_filesystem_pb.DirectoryEntryBuilder{{}}),
		}, fooChildren...)

		_, err := compute(t, children, []string{"**"}, nil)
		require.Error(t, err)

		value, err := compute(t, children, []string{"a", "b/**"}, nil)
		requirePackagesBelowBasePackage(t, value, err, []string{"a", "b/c", "b/d/e"})
	})

	t.Run("MaximumObjectSize", func(t *testing.T) {
		// 33,000 packages with paths of 88 bytes, whose list
		// of paths would exceed the maximum object size if
		// stored in the value itself. As directories are stored
		// inline, the packages are spread out across
		// directories of 100 packages each.
		var children []testDirectoryNode
		var want []string
		for first := 0; first < 33000; first += 100 {
			directoryName := fmt.Sprintf("d%04d", first/100)
			var packages []testDirectoryNode
			for i := first; i < first+100; i++ {
				packageName := fmt.Sprintf("%s%06d", strings.Repeat("x", 76), i)
				packages = append(packages, directoryNode(packageName, packageDirectory()))
				want = append(want, directoryName+"/"+packageName)
			}
			children = append(children, directoryNode(directoryName, plainDirectory(packages...)))
		}
		require.Len(t, want[0], 88)
		require.Greater(t, int(protorecord.BuildRepeatedString(want...).SizeBytes()), object.SHA256V1ReferenceFormat.GetMaximumObjectSizeBytes())

		value, err := compute(t, children, []string{"**"}, nil)
		require.NoError(t, err)
		m := requireMultipleObjects[model_analysis_pb.PackagesAtAndBelow_ValueView](t, value)
		require.True(t, m.Message.GetPackageAtBasePackage())
		require.Equal(t, want, readTestPathNodes(t, &analysisEncoders.Readers, model_core.Nested(m, m.Message.GetPackagesBelowBasePackage())))
	})
}
