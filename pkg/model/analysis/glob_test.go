package analysis_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/glob"
	model_analysis "bonanza.build/pkg/model/analysis"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/eviction"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"golang.org/x/sync/semaphore"

	"go.uber.org/mock/gomock"
)

func TestGlob(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	file := func(name string) *testFileNode {
		return &testFileNode{Name: name, Properties: &model_filesystem_pb.FilePropertiesBuilder{}}
	}

	analysisEncoders := bct.newAnalysisEncoders()

	compute := func(t *testing.T, packageName string, filesInPackage []*model_filesystem_pb.DirectoryEntryBuilder, includes []string, includeDirectories bool) (model_analysis.PatchedGlobValue[model_core.CreatedObjectTree], error) {
		e := NewMockGlobEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(analysisEncoders, true)
		e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).DoAndReturn(createdObjectTreeCapturer{}.CaptureCreatedObject).AnyTimes()
		e.EXPECT().GetDirectoryAccessParametersObject(
			eqKey(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{}),
		).Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{
			DirectoryEntries: model_parser.LookupParsedObjectReader(
				bct.parsedObjectPoolIngester,
				model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]](),
			),
		}, true)
		e.EXPECT().GetFilesInPackageValue(
			eqKey((&model_analysis_pb.FilesInPackage_KeyBuilder{}).SetPackage(packageName)),
		).Return(newBuilderView[model_analysis_pb.FilesInPackage_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.FilesInPackage_ValueBuilder {
			return setTestMessages(&model_analysis_pb.FilesInPackage_ValueBuilder{}, filesInPackage, (*model_analysis_pb.FilesInPackage_ValueBuilder).SetRootDirectory)
		}))
		return bct.computer.ComputeGlobValue(
			ctx,
			testBuilderView[model_analysis_pb.Glob_KeyView]((&model_analysis_pb.Glob_KeyBuilder{}).
				SetPackage(packageName).
				SetPattern(util.Must(glob.NewNFAFromPatterns(includes, nil)).Bytes()).
				SetIncludeDirectories(includeDirectories)),
			e,
		)
	}

	// requireMatchedPaths checks that the matched paths are stored
	// as leaves of the root of the B-tree, without referencing any
	// objects, which is the case for lists that are smaller than
	// the minimum object size.
	requireMatchedPaths := func(t *testing.T, value model_analysis.PatchedGlobValue[model_core.CreatedObjectTree], err error, want []string) {
		t.Helper()
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.Glob_ValueBuilder {
			return setTestPathNodes(&model_analysis_pb.Glob_ValueBuilder{}, want, (*model_analysis_pb.Glob_ValueBuilder).SetMatchedPaths)
		}, value)
		value.Discard()
	}

	// Value of FilesInPackage for package "@@myrepo+//pkg". It
	// contains a nested package, and symbolic links pointing to
	// locations outside of the package.
	filesInPackage := func() []*model_filesystem_pb.DirectoryEntryBuilder {
		return withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", withDirectories(
				newTestDirectory(&testLeaves{
					Files: []*testFileNode{file("file_outside.txt")},
				}),
				directoryNode("pkg", withDirectories(
					newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("BUILD"), file("a.txt")},
						Symlinks: []*testSymlinkNode{
							{Name: "self", Target: "."},
							{Name: "to_file", Target: "../file_outside.txt"},
							{Name: "to_nested", Target: "nested"},
							{Name: "to_nested_deeper", Target: "nested/deeper"},
							{Name: "to_other", Target: "../../otherrepo+/dir"},
						},
					}),
					directoryNode("nested", withDirectories(
						newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("BUILD.bazel")},
						}),
						directoryNode("deeper", newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("d.txt")},
						})),
					)),
					directoryNode("sub", newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("b.txt")},
					})),
				)),
			)),
			directoryNode("otherrepo+", withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("dir", withDirectories(
					newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("e.txt")},
					}),
					directoryNode("pkg2", newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("BUILD")},
					})),
				)),
			)),
		)
	}

	t.Run("Recursive", func(t *testing.T) {
		// Symbolic links should be followed, even if they point
		// to locations outside the package. Directories that
		// are packages should not be traversed, regardless of
		// whether they are reached through symbolic links.
		value, err := compute(t, "@@myrepo+//pkg", filesInPackage(), []string{"**/*.txt"}, false)
		requireMatchedPaths(t, value, err, []string{
			"a.txt",
			"sub/b.txt",
			"to_nested_deeper/d.txt",
			"to_other/e.txt",
		})
	})

	t.Run("IncludeDirectories", func(t *testing.T) {
		// Directories that are packages should not be matched.
		value, err := compute(t, "@@myrepo+//pkg", filesInPackage(), []string{"*"}, true)
		requireMatchedPaths(t, value, err, []string{
			"BUILD",
			"a.txt",
			"sub",
			"to_file",
			"to_nested_deeper",
			"to_other",
		})
	})

	t.Run("SymlinkedPackageDirectory", func(t *testing.T) {
		// If the package directory is a symbolic link, ".."
		// should resolve relative to its target.
		value, err := compute(t, "@@myrepo+//pkg", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", withDirectories(
				newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{
						{Name: "pkg", Target: "real/pkg"},
					},
				}),
				directoryNode("real", withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("pkg", newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("BUILD")},
						Symlinks: []*testSymlinkNode{
							{Name: "up", Target: ".."},
						},
					})),
					directoryNode("stuff", newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("x.txt")},
					})),
				)),
			)),
		), []string{"**"}, false)
		requireMatchedPaths(t, value, err, []string{
			"BUILD",
			"up/stuff/x.txt",
		})
	})

	t.Run("Cycle", func(t *testing.T) {
		// Symbolic links pointing to one of their parent
		// directories would cause infinite expansion.
		_, err := compute(t, "@@myrepo+//pkg", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("myrepo+", withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("pkg", withDirectories(
					newTestDirectory(&testLeaves{
						Files: []*testFileNode{file("BUILD")},
					}),
					directoryNode("sub", newTestDirectory(&testLeaves{
						Symlinks: []*testSymlinkNode{
							{Name: "loop", Target: "../../other"},
						},
					})),
				)),
				directoryNode("other", newTestDirectory(&testLeaves{
					Symlinks: []*testSymlinkNode{
						{Name: "back", Target: "../pkg/sub"},
					},
				})),
			)),
		), []string{"**"}, false)
		require.EqualError(t, err, "directory \"sub/loop/back\" resolves to one of its parent directories, causing infinite symbolic link expansion")
	})

	t.Run("DanglingSymlinks", func(t *testing.T) {
		// Just like Bazel, glob() should skip symbolic links
		// whose targets do not exist, instead of failing. This
		// includes targets that traverse missing directories
		// or regular files.
		filesInPackage := func() []*model_filesystem_pb.DirectoryEntryBuilder {
			return withDirectories(
				newTestDirectory(emptyLeaves),
				directoryNode("myrepo+", withDirectories(
					newTestDirectory(emptyLeaves),
					directoryNode("pkg", withDirectories(
						newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("BUILD")},
						}),
						directoryNode("lib", newTestDirectory(&testLeaves{
							Files: []*testFileNode{file("real.so")},
							Symlinks: []*testSymlinkNode{
								{Name: "dangling.so", Target: "missing.so"},
								{Name: "missing_dir.so", Target: "../missing/dir/target.so"},
								{Name: "through_file.so", Target: "real.so/target.so"},
							},
						})),
					)),
				)),
			)
		}

		t.Run("Files", func(t *testing.T) {
			value, err := compute(t, "@@myrepo+//pkg", filesInPackage(), []string{"lib/**"}, false)
			requireMatchedPaths(t, value, err, []string{
				"lib/real.so",
			})
		})

		t.Run("IncludeDirectories", func(t *testing.T) {
			value, err := compute(t, "@@myrepo+//pkg", filesInPackage(), []string{"**"}, true)
			requireMatchedPaths(t, value, err, []string{
				"BUILD",
				"lib",
				"lib/real.so",
			})
		})
	})

	t.Run("MaximumObjectSize", func(t *testing.T) {
		// A glob matching 33,000 paths of 88 bytes, whose
		// list of paths would exceed the maximum object size if
		// stored in the value itself. The paths should be
		// spread out across multiple objects.
		rootDirectory, paths := newGlobTestPackage(33000, strings.Repeat("x", 66))
		require.Len(t, paths[0], 88)
		require.Greater(t, int(protorecord.BuildRepeatedString(paths...).SizeBytes()), object.SHA256V1ReferenceFormat.GetMaximumObjectSizeBytes())

		value, err := compute(t, "@@myrepo+//pkg", rootDirectory, []string{"**/*.h"}, false)
		require.NoError(t, err)
		m := requireMultipleObjects[model_analysis_pb.Glob_ValueView](t, value)
		require.Equal(t, paths, readTestPathNodes(t, &analysisEncoders.Readers, model_core.Nested(m, m.Message.GetMatchedPaths())))
	})

	t.Run("Object", func(t *testing.T) {
		// Packages request the matched paths every time they
		// are evaluated. They should only be read from storage
		// once, except if doing so fails.
		rootDirectory, paths := newGlobTestPackage(3000, strings.Repeat("x", 66))
		value, err := compute(t, "@@myrepo+//pkg", rootDirectory, []string{"**/*.h"}, false)
		require.NoError(t, err)
		matchedPaths, err := bct.computer.ComputeGlobObject(requireMultipleObjects[model_analysis_pb.Glob_ValueView](t, value))
		require.NoError(t, err)

		pathReader := &countingPathReader{
			MessageObjectReader: analysisEncoders.Readers.Path,
			err:                 errors.New("storage offline"),
		}
		analysisReaders := analysisEncoders.Readers
		analysisReaders.Path = pathReader
		_, err = matchedPaths.Get(ctx, &analysisReaders)
		require.ErrorContains(t, err, "storage offline")

		pathReader.err = nil
		pathReader.readsCount = 0
		wantPaths := make([]eval.Value, 0, len(paths))
		for _, path := range paths {
			wantPaths = append(wantPaths, eval.String(path))
		}
		gotPaths, err := matchedPaths.Get(ctx, &analysisReaders)
		require.NoError(t, err)
		require.Equal(t, wantPaths, gotPaths)
		readsCount := pathReader.readsCount
		require.Positive(t, readsCount)

		gotPaths, err = matchedPaths.Get(ctx, &analysisReaders)
		require.NoError(t, err)
		require.Equal(t, wantPaths, gotPaths)
		require.Equal(t, readsCount, pathReader.readsCount)
	})

	t.Run("NonExistentPackage", func(t *testing.T) {
		_, err := compute(t, "@@myrepo+//pkg", newTestDirectory(emptyLeaves), []string{"**"}, false)
		require.ErrorContains(t, err, "failed to resolve package directory")
	})
}

// countingPathReader is a decorator for the reader of objects of
// B-trees of type PathNode that keeps track of the number of objects
// that are read. Reads can be made to fail by setting err.
type countingPathReader struct {
	model_parser.MessageObjectReader[model_core.CreatedObjectTree, list_pb.ListView[model_analysis_pb.PathNodeView]]
	readsCount int
	err        error
}

func (r *countingPathReader) ReadObject(ctx context.Context, reference model_core.Decodable[model_core.CreatedObjectTree]) (model_core.Message[list_pb.ListView[model_analysis_pb.PathNodeView], model_core.CreatedObjectTree], error) {
	r.readsCount++
	if r.err != nil {
		return model_core.Message[list_pb.ListView[model_analysis_pb.PathNodeView], model_core.CreatedObjectTree]{}, r.err
	}
	return r.MessageObjectReader.ReadObject(ctx, reference)
}

// newGlobTestPackage returns the root directory of FilesInPackage for
// package "@@myrepo+//pkg", containing a given number of files below
// directory "include". As directories are stored inline, the files are
// spread out across directories of 100 files each. The paths of the
// files relative to the package are returned in sorted order.
func newGlobTestPackage(filesCount int, fileNamePrefix string) ([]*model_filesystem_pb.DirectoryEntryBuilder, []string) {
	var directories []testDirectoryNode
	var paths []string
	for first := 0; first < filesCount; first += 100 {
		directoryName := fmt.Sprintf("d%04d", first/100)
		var files []*testFileNode
		for i := first; i < min(first+100, filesCount); i++ {
			fileName := fmt.Sprintf("%s%06d.h", fileNamePrefix, i)
			files = append(files, &testFileNode{Name: fileName, Properties: &model_filesystem_pb.FilePropertiesBuilder{}})
			paths = append(paths, "include/"+directoryName+"/"+fileName)
		}
		directories = append(directories, directoryNode(directoryName, newTestDirectory(&testLeaves{Files: files})))
	}
	return withDirectories(
		newTestDirectory(emptyLeaves),
		directoryNode("myrepo+", withDirectories(
			newTestDirectory(emptyLeaves),
			directoryNode("pkg", withDirectories(
				newTestDirectory(&testLeaves{
					Files: []*testFileNode{{Name: "BUILD", Properties: &model_filesystem_pb.FilePropertiesBuilder{}}},
				}),
				directoryNode("include", withDirectories(newTestDirectory(emptyLeaves), directories...)),
			)),
		)),
	), paths
}

// globBenchmarkEnvironment provides the dependencies of Glob to
// BenchmarkGlob, without the overhead of matching calls against the
// expectations of a mock.
type globBenchmarkEnvironment struct {
	*MockGlobEnvironmentForTesting
	analysisEncoders *model_analysis.Encoders[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
	directoryReaders *model_analysis.DirectoryReaders[model_core.CreatedObjectTree]
	filesInPackage   model_core.Message[model_analysis_pb.FilesInPackage_ValueView, model_core.CreatedObjectTree]
}

func (e *globBenchmarkEnvironment) GetAnalysisEncodersObject(*model_analysis_pb.AnalysisEncoders_KeyBuilder) (*model_analysis.Encoders[model_core.CreatedObjectTree, model_core.CreatedObjectTree], bool) {
	return e.analysisEncoders, true
}

func (globBenchmarkEnvironment) CaptureCreatedObject(ctx context.Context, createdObject model_core.CreatedObject[model_core.CreatedObjectTree]) (model_core.CreatedObjectTree, error) {
	return createdObjectTreeCapturer{}.CaptureCreatedObject(ctx, createdObject)
}

func (e *globBenchmarkEnvironment) GetDirectoryAccessParametersObject(*model_analysis_pb.DirectoryAccessParameters_KeyBuilder) (*model_analysis.DirectoryReaders[model_core.CreatedObjectTree], bool) {
	return e.directoryReaders, true
}

func (e *globBenchmarkEnvironment) GetFilesInPackageValue(*model_analysis_pb.FilesInPackage_KeyBuilder) model_core.Message[model_analysis_pb.FilesInPackage_ValueView, model_core.CreatedObjectTree] {
	return e.filesInPackage
}

// BenchmarkGlob measures the time it takes to compute the value of
// Glob, and to read the matched paths from it, for a varying number of
// matched paths. It also reports the storage occupied by the value.
func BenchmarkGlob(b *testing.B) {
	ctrl, ctx := gomock.WithContext(b.Context(), b)

	// Use the chunking parameters of bonanza_bazel, and cache
	// parsed objects like bonanza_builder.
	parsedObjectPoolIngester := model_parser.NewParsedObjectPoolIngester(
		model_parser.NewParsedObjectPool(eviction.NewLRUSet[model_parser.ParsedObjectEvictionKey](), 1<<20, 1<<30),
		createdObjectReader{},
	)
	computer := model_analysis.NewBaseComputer[model_core.CreatedObjectTree, model_core.CreatedObjectTree](
		parsedObjectPoolIngester,
		object.SHA256V1ReferenceFormat,
		util.Must(chunking.NewParameters(8*1024, 8*8*1024, object.SHA256V1ReferenceFormat)),
		nil,
		nil,
		nil,
		nil,
		semaphore.NewWeighted(1),
		model_encoding.NewBinaryEncoderFactory(true),
	)
	directoryReaders := &model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{
		DirectoryEntries: model_parser.LookupParsedObjectReader(
			parsedObjectPoolIngester,
			model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]](),
		),
	}
	key := testBuilderView[model_analysis_pb.Glob_KeyView]((&model_analysis_pb.Glob_KeyBuilder{}).
		SetPackage("@@myrepo+//pkg").
		SetPattern(util.Must(glob.NewNFAFromPatterns([]string{"include/**/*.h"}, nil)).Bytes()))

	analysisEncoders := util.Must(computer.ComputeAnalysisEncodersObject(
		model_core.NewSimpleMessage[model_core.CreatedObjectTree](
			testBuilderView[model_analysis_pb.AnalysisEncoders_ValueView](&model_analysis_pb.AnalysisEncoders_ValueBuilder{}),
		),
	))
	for _, pathsCount := range []int{10, 100, 1000, 10000, 60000} {
		rootDirectory, paths := newGlobTestPackage(pathsCount, "source_file_")
		e := &globBenchmarkEnvironment{
			MockGlobEnvironmentForTesting: NewMockGlobEnvironmentForTesting(ctrl),
			analysisEncoders:              analysisEncoders,
			directoryReaders:              directoryReaders,
			filesInPackage: newBuilderView[model_analysis_pb.FilesInPackage_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.FilesInPackage_ValueBuilder {
				return setTestMessages(&model_analysis_pb.FilesInPackage_ValueBuilder{}, rootDirectory, (*model_analysis_pb.FilesInPackage_ValueBuilder).SetRootDirectory)
			}),
		}

		b.Run(fmt.Sprintf("Compute/%d", pathsCount), func(b *testing.B) {
			for b.Loop() {
				value := util.Must(computer.ComputeGlobValue(ctx, key, e))
				value.Discard()
			}
		})

		// Read the matched paths from the value, as if it were
		// just loaded from storage.
		value := util.Must(computer.ComputeGlobValue(ctx, key, e))
		_, metadata := value.Patcher.SortAndSetReferences()
		data := util.Must(protorecord.Marshal(protorecord.BuildPayload[protorecord.Message](value.Message)))
		outgoingReferences := object.OutgoingReferencesList[model_core.CreatedObjectTree](metadata)
		readMatchedPaths := func() []string {
			view := util.Must(protorecord.Parse[model_analysis_pb.Glob_ValueView](data, len(metadata)))
			var matchedPaths []string
			var errIter error
			for matchedPath := range btree.AllLeaves(ctx, analysisEncoders.Readers.Path, model_core.NewMessage(view.GetMatchedPaths(), outgoingReferences), &errIter) {
				matchedPaths = append(matchedPaths, matchedPath.Message.GetValue())
			}
			require.NoError(b, errIter)
			return matchedPaths
		}
		require.Equal(b, paths, readMatchedPaths())

		// Also report how much storage the value occupies, as
		// the size of the value itself and the number and total
		// size of the objects it references.
		objectsCount, objectsSizeBytes := 0, 0
		var addObjects func(objects []model_core.CreatedObjectTree)
		addObjects = func(objects []model_core.CreatedObjectTree) {
			for _, o := range objects {
				objectsCount++
				objectsSizeBytes += o.GetSizeBytes()
				addObjects(o.Metadata)
			}
		}
		addObjects(metadata)
		b.Run(fmt.Sprintf("Read/%d", pathsCount), func(b *testing.B) {
			for b.Loop() {
				readMatchedPaths()
			}
			b.ReportMetric(float64(len(data)), "value-bytes")
			b.ReportMetric(float64(objectsCount), "objects")
			b.ReportMetric(float64(objectsSizeBytes), "object-bytes")
		})
	}
}
