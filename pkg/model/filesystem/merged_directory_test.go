package filesystem_test

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_chunking_pb "bonanza.build/pkg/proto/model/chunking"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/storage/object"

	bb_path "github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// createdObjectTreeCapturer is an ObjectCapturer that uses
// CreatedObjectTree both as the reference and metadata type.
type createdObjectTreeCapturer struct{}

func (createdObjectTreeCapturer) CaptureCreatedObject(ctx context.Context, createdObject model_core.CreatedObject[model_core.CreatedObjectTree]) (model_core.CreatedObjectTree, error) {
	return model_core.CreatedObjectTree(createdObject), nil
}

func (createdObjectTreeCapturer) CaptureExistingObject(reference model_core.CreatedObjectTree) model_core.CreatedObjectTree {
	return reference
}

func (createdObjectTreeCapturer) ReferenceObject(entry model_core.MetadataEntry[model_core.CreatedObjectTree]) model_core.CreatedObjectTree {
	return entry.Metadata
}

// countingObjectReader wraps createdObjectReader, counting the number
// of objects that are read.
type countingObjectReader struct {
	reads int
}

func (r *countingObjectReader) ReadObject(ctx context.Context, reference model_core.CreatedObjectTree) (model_core.Message[[]byte, model_core.CreatedObjectTree], error) {
	r.reads++
	return createdObjectReader{}.ReadObject(ctx, reference)
}

// mergedDirectoryTester contains the state that is shared by the tests
// of MergedDirectory.
type mergedDirectoryTester struct {
	t          *testing.T
	ctx        context.Context
	parameters *model_filesystem.DirectoryCreationParameters
	objects    *countingObjectReader
	reader     model_parser.MessageObjectReader[model_core.CreatedObjectTree, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]]
}

func newMergedDirectoryTester(t *testing.T) *mergedDirectoryTester {
	parameters, err := model_filesystem.NewDirectoryCreationParameters(
		protorecord.ToView(
			(&model_filesystem_pb.DirectoryCreationParametersBuilder{}).
				SetAccess((&model_filesystem_pb.DirectoryAccessParametersBuilder{}).Build()).
				SetDirectoriesParameters((&model_chunking_pb.ParametersBuilder{}).
					SetMinimumSizeBytes(1024).
					SetHorizonSizeBytes(8*1024).Build()).
				Build(),
		),
		object.SHA256V1ReferenceFormat,
		model_encoding.NewBinaryEncoderFactory(true),
	)
	require.NoError(t, err)
	objects := &countingObjectReader{}
	return &mergedDirectoryTester{
		t:          t,
		ctx:        context.Background(),
		parameters: parameters,
		objects:    objects,
		reader: model_parser.LookupParsedObjectReader(
			model_parser.NewParsedObjectPoolIngester[model_core.CreatedObjectTree](
				/* pool = */ nil,
				objects,
			),
			model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]](),
		),
	}
}

// testTree describes a directory hierarchy. Keys are names. Values are
// either a nested testTree (directories), "file", "executable" or
// "-> target" (symbolic links).
type testTree map[string]any

// create the B-tree of a directory described by a testTree.
func (mt *mergedDirectoryTester) create(tree testTree) model_filesystem.CreatedDirectory[model_core.CreatedObjectTree] {
	names := make([]string, 0, len(tree))
	for name := range tree {
		names = append(names, name)
	}
	sort.Strings(names)

	var children []model_filesystem.CreatedDirectory[model_core.CreatedObjectTree]
	for _, name := range names {
		if child, ok := tree[name].(testTree); ok {
			children = append(children, mt.create(child))
		}
	}
	var nodes []model_filesystem.DirectoryNode[model_core.CreatedObjectTree]
	childIndex := 0
	for _, name := range names {
		switch value := tree[name].(type) {
		case testTree:
			nodes = append(nodes, model_filesystem.NewSubdirectoryDirectoryNode(name, &children[childIndex]))
			childIndex++
		case string:
			if target, ok := strings.CutPrefix(value, "-> "); ok {
				nodes = append(nodes, model_filesystem.NewSymlinkDirectoryNode[model_core.CreatedObjectTree](name, target))
			} else {
				nodes = append(nodes, model_filesystem.NewFileDirectoryNode(
					name,
					value == "executable",
					model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], model_core.CreatedObjectTree]{},
				))
			}
		}
	}
	createdDirectory, err := model_filesystem.CreateDirectory(mt.ctx, mt.parameters, createdObjectTreeCapturer{}, nodes)
	require.NoError(mt.t, err)
	return createdDirectory
}

// contents returns the top level of the B-tree of a directory described
// by a testTree, in literal form.
func (mt *mergedDirectoryTester) contents(tree testTree) model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], model_core.CreatedObjectTree] {
	createdDirectory := mt.create(tree)
	return mt.toView(createdDirectory)
}

// directoryEntriesFromData parses the top level of a directory's
// B-tree that is stored in a List<DirectoryEntry> message.
func directoryEntriesFromData(t *testing.T, data []byte) protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView] {
	entries, err := model_core.NewViewUnmarshaler[list_pb.ListView[model_filesystem_pb.DirectoryEntryView]]().Unmarshal(data, protorecord.UnknownLinkTableSize)
	require.NoError(t, err)
	return entries.GetElements()
}

// toView converts the top level of the B-tree of a directory that was
// created to views, which is the form in which directories are
// accessed when read from storage.
func (mt *mergedDirectoryTester) toView(createdDirectory model_filesystem.CreatedDirectory[model_core.CreatedObjectTree]) model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], model_core.CreatedObjectTree] {
	m := createdDirectory.GetContents()
	_, metadata := m.Patcher.SortAndSetReferences()
	data := util.Must(protorecord.Marshal(protorecord.BuildPayload[protorecord.Message](m.Message)))
	return model_core.NewMessage(directoryEntriesFromData(mt.t, data), object.OutgoingReferencesList[model_core.CreatedObjectTree](metadata))
}

// reference returns a DirectoryReference of a directory described by a
// testTree, whose top level is stored in a separate object.
func (mt *mergedDirectoryTester) reference(tree testTree) model_core.Message[model_filesystem_pb.DirectoryReferenceView, model_core.CreatedObjectTree] {
	createdDirectory := mt.create(tree)
	directoryReference, err := createdDirectory.CaptureDirectoryReference(mt.ctx, mt.parameters, createdObjectTreeCapturer{})
	require.NoError(mt.t, err)
	message, metadata := model_core.SortAndSetReferences(model_core.BuildPatched(directoryReference))
	return model_core.NewMessage(
		message.Message,
		object.OutgoingReferencesList[model_core.CreatedObjectTree](metadata),
	)
}

// flatten converts the result of CreateMergedDirectory() to a testTree.
func (mt *mergedDirectoryTester) flatten(createdDirectory model_filesystem.CreatedDirectory[model_core.CreatedObjectTree]) testTree {
	return mt.flattenContents(mt.toView(createdDirectory))
}

func (mt *mergedDirectoryTester) flattenContents(contents model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], model_core.CreatedObjectTree]) testTree {
	tree := testTree{}
	var errIter error
	for node := range model_filesystem.DirectoryAllNodes(mt.ctx, mt.reader, contents, &errIter) {
		name := node.Message.GetName()
		switch node.Message.WhichKind() {
		case model_filesystem_pb.DirectoryLeaf_Node_File_case:
			if node.Message.GetFile().GetIsExecutable() {
				tree[name] = "executable"
			} else {
				tree[name] = "file"
			}
		case model_filesystem_pb.DirectoryLeaf_Node_Symlink_case:
			tree[name] = "-> " + node.Message.GetSymlink().GetTarget()
		}
	}
	require.NoError(mt.t, errIter)
	for node, child := range model_filesystem.DirectoryAllChildren(mt.ctx, mt.reader, contents, &errIter) {
		directoriesCount, err := model_filesystem.GetDirectoryDirectoriesCount(child.Message)
		require.NoError(mt.t, err)
		require.Equal(mt.t, node.Message.GetDirectory().GetDirectoriesCount(), directoriesCount, "Directories count of %#v", node.Message.GetName())
		tree[node.Message.GetName()] = mt.flattenContents(child)
	}
	require.NoError(mt.t, errIter)
	return tree
}

func (mt *mergedDirectoryTester) merge(policy model_filesystem.MergeConflictPolicy, d *model_filesystem.MergedDirectory[model_core.CreatedObjectTree]) (testTree, error) {
	createdDirectory, err := model_filesystem.CreateMergedDirectory(mt.ctx, mt.reader, mt.parameters, createdObjectTreeCapturer{}, policy, d)
	if err != nil {
		return nil, err
	}
	return mt.flatten(createdDirectory), nil
}

func TestMergedDirectory(t *testing.T) {
	treeA := testTree{
		"common": testTree{
			"from_a.txt": "file",
			"both.txt":   "file",
			"nested":     testTree{"a.txt": "file"},
		},
		"only_a":  testTree{"x": "file"},
		"link":    "-> common/from_a.txt",
		"top.txt": "file",
	}
	treeB := testTree{
		"common": testTree{
			"from_b.txt": "file",
			"both.txt":   "executable",
			"nested":     testTree{"b.txt": "file"},
		},
		"only_b":  testTree{"y": "file"},
		"top.txt": testTree{"z": "file"},
	}

	t.Run("Empty", func(t *testing.T) {
		mt := newMergedDirectoryTester(t)
		tree, err := mt.merge(model_filesystem.MergeConflictPolicyError, &model_filesystem.MergedDirectory[model_core.CreatedObjectTree]{})
		require.NoError(t, err)
		require.Equal(t, testTree{}, tree)
	})

	t.Run("SingleSource", func(t *testing.T) {
		// A directory with a single source should be embedded
		// as is.
		mt := newMergedDirectoryTester(t)
		var d model_filesystem.MergedDirectory[model_core.CreatedObjectTree]
		require.NoError(t, d.MergeDirectoryReference(mt.reference(treeA)))
		tree, err := mt.merge(model_filesystem.MergeConflictPolicyError, &d)
		require.NoError(t, err)
		require.Equal(t, treeA, tree)
	})

	t.Run("KeepFirst", func(t *testing.T) {
		// Directories should be merged recursively. Conflicts
		// should be resolved by keeping the entry that was
		// merged first.
		mt := newMergedDirectoryTester(t)
		var d model_filesystem.MergedDirectory[model_core.CreatedObjectTree]
		require.NoError(t, d.MergeDirectoryReference(mt.reference(treeA)))
		d.MergeDirectoryContents(mt.contents(treeB))
		tree, err := mt.merge(model_filesystem.MergeConflictPolicyKeepFirst, &d)
		require.NoError(t, err)
		require.Equal(t, testTree{
			"common": testTree{
				"from_a.txt": "file",
				"from_b.txt": "file",
				"both.txt":   "file",
				"nested":     testTree{"a.txt": "file", "b.txt": "file"},
			},
			"only_a":  testTree{"x": "file"},
			"only_b":  testTree{"y": "file"},
			"link":    "-> common/from_a.txt",
			"top.txt": "file",
		}, tree)
	})

	t.Run("ErrorOnDifferentFiles", func(t *testing.T) {
		mt := newMergedDirectoryTester(t)
		var d model_filesystem.MergedDirectory[model_core.CreatedObjectTree]
		d.MergeDirectoryContents(mt.contents(testTree{"dir": testTree{"f": "file"}}))
		d.MergeDirectoryContents(mt.contents(testTree{"dir": testTree{"f": "executable"}}))
		_, err := mt.merge(model_filesystem.MergeConflictPolicyError, &d)
		require.ErrorContains(t, err, `Conflicting files or symbolic links at "dir/f"`)
	})

	t.Run("ErrorDiscardsCreatedNodes", func(t *testing.T) {
		// Entries that were created before a conflict is
		// detected should be discarded, so that no metadata
		// is leaked. Directory "a" is large enough that its
		// B-tree refers to other objects.
		mt := newMergedDirectoryTester(t)
		large := testTree{}
		for i := 0; i < 500; i++ {
			large[fmt.Sprintf("dir%04d", i)] = testTree{"one": "file"}
		}
		var d model_filesystem.MergedDirectory[model_core.CreatedObjectTree]
		d.GetOrCreateDirectory(bb_path.MustNewComponent("a")).MergeDirectoryContents(mt.contents(large))
		d.MergeDirectoryContents(mt.contents(testTree{"z": "file"}))
		d.MergeDirectoryContents(mt.contents(testTree{"z": "executable"}))
		objectManager := model_core.NewLeakCheckingObjectManager[model_core.CreatedObjectTree, model_core.CreatedObjectTree](createdObjectTreeCapturer{}, true)
		_, err := model_filesystem.CreateMergedDirectory(mt.ctx, mt.reader, mt.parameters, objectManager, model_filesystem.MergeConflictPolicyError, &d)
		require.ErrorContains(t, err, `Conflicting files or symbolic links at "z"`)
		require.Zero(t, objectManager.GetCurrentValidMetadataCount(), objectManager.FormatLeaks())
	})

	t.Run("ErrorOnFileAndDirectory", func(t *testing.T) {
		mt := newMergedDirectoryTester(t)
		var d model_filesystem.MergedDirectory[model_core.CreatedObjectTree]
		d.MergeDirectoryContents(mt.contents(testTree{"x": "file"}))
		d.MergeDirectoryContents(mt.contents(testTree{"x": testTree{"y": "file"}}))
		_, err := mt.merge(model_filesystem.MergeConflictPolicyError, &d)
		require.ErrorContains(t, err, `Directory "x" conflicts with a file or symbolic link`)
	})

	t.Run("InvalidName", func(t *testing.T) {
		// Directories that are loaded from storage may be
		// malformed. Names that are not valid pathname
		// components should cause an error to be returned.
		for _, name := range []string{"", ".", "..", "a/b"} {
			for _, value := range []any{"file", testTree{"x": "file"}} {
				mt := newMergedDirectoryTester(t)
				var d model_filesystem.MergedDirectory[model_core.CreatedObjectTree]
				d.MergeDirectoryContents(mt.contents(testTree{"dir": testTree{name: value}}))
				d.MergeDirectoryContents(mt.contents(testTree{"dir": testTree{"valid": "file"}}))
				_, err := mt.merge(model_filesystem.MergeConflictPolicyKeepFirst, &d)
				testutil.RequireEqualStatus(t, status.Errorf(codes.InvalidArgument, "Directory \"dir\" contains a node with invalid name %#v", name), err)
			}
		}
	})

	t.Run("IdenticalFilesAndSymlinks", func(t *testing.T) {
		// Identical files and symbolic links should not be
		// considered conflicts.
		mt := newMergedDirectoryTester(t)
		var d model_filesystem.MergedDirectory[model_core.CreatedObjectTree]
		d.MergeDirectoryContents(mt.contents(testTree{"f": "executable", "l": "-> a/b", "only1": "file"}))
		d.MergeDirectoryContents(mt.contents(testTree{"f": "executable", "l": "-> a/b", "only2": "file"}))
		tree, err := mt.merge(model_filesystem.MergeConflictPolicyError, &d)
		require.NoError(t, err)
		require.Equal(t, testTree{"f": "executable", "l": "-> a/b", "only1": "file", "only2": "file"}, tree)
	})

	t.Run("Deduplication", func(t *testing.T) {
		// Merging a directory that was already merged should
		// not cause it to be loaded again.
		mt := newMergedDirectoryTester(t)
		referenceA, referenceB := mt.reference(treeA), mt.reference(treeB)

		var d1 model_filesystem.MergedDirectory[model_core.CreatedObjectTree]
		require.NoError(t, d1.MergeDirectoryReference(referenceA))
		require.NoError(t, d1.MergeDirectoryReference(referenceB))
		tree1, err := mt.merge(model_filesystem.MergeConflictPolicyKeepFirst, &d1)
		require.NoError(t, err)
		reads1 := mt.objects.reads

		var d2 model_filesystem.MergedDirectory[model_core.CreatedObjectTree]
		require.NoError(t, d2.MergeDirectoryReference(referenceA))
		require.NoError(t, d2.MergeDirectoryReference(referenceB))
		require.NoError(t, d2.MergeDirectoryReference(referenceA))
		tree2, err := mt.merge(model_filesystem.MergeConflictPolicyKeepFirst, &d2)
		require.NoError(t, err)
		require.Equal(t, tree1, tree2)
		require.Equal(t, reads1, mt.objects.reads-reads1)
	})

	t.Run("Explicit", func(t *testing.T) {
		// Directories and files can be created explicitly.
		// These follow the same precedence rules as directories
		// that are merged.
		mt := newMergedDirectoryTester(t)
		var d model_filesystem.MergedDirectory[model_core.CreatedObjectTree]
		external := d.GetOrCreateDirectory(bb_path.MustNewComponent("external"))
		repo := external.GetOrCreateDirectory(bb_path.MustNewComponent("repo+"))
		require.NoError(t, repo.MergeDirectoryReference(mt.reference(treeA)))
		properties := model_core.NewSimpleMessage[model_core.CreatedObjectTree](protorecord.ToView((&model_filesystem_pb.FilePropertiesBuilder{}).SetIsExecutable(true).Build()))
		repo.AddFile(bb_path.MustNewComponent("top.txt"), properties)
		repo.AddFile(bb_path.MustNewComponent("extra.txt"), properties)
		require.NoError(t, repo.AddSymlink(bb_path.MustNewComponent("extra_link"), bb_path.UNIXFormat.NewParser("a//b/./c")))
		d.MergeDirectoryContents(mt.contents(testTree{
			"external": testTree{"other+": testTree{"o": "file"}},
		}))
		require.Same(t, external, d.GetOrCreateDirectory(bb_path.MustNewComponent("external")))

		tree, err := mt.merge(model_filesystem.MergeConflictPolicyKeepFirst, &d)
		require.NoError(t, err)
		expectedRepo := testTree{}
		for name, value := range treeA {
			expectedRepo[name] = value
		}
		expectedRepo["extra.txt"] = "executable"
		expectedRepo["extra_link"] = "-> a/b/c"
		require.Equal(t, testTree{
			"external": testTree{
				"repo+":  expectedRepo,
				"other+": testTree{"o": "file"},
			},
		}, tree)
	})

	t.Run("LargeDirectories", func(t *testing.T) {
		// Directories whose B-trees contain parent nodes
		// should be merged correctly. This requires locating
		// the contents of subdirectories across objects.
		mt := newMergedDirectoryTester(t)
		tree1, tree2, expected := testTree{}, testTree{}, testTree{}
		for i := 0; i < 500; i++ {
			name := fmt.Sprintf("dir%04d", i)
			tree1[name] = testTree{"one": "file"}
			expectedChild := testTree{"one": "file"}
			if i%3 == 0 {
				tree2[name] = testTree{"two": "file"}
				expectedChild["two"] = "file"
			}
			expected[name] = expectedChild
		}
		contents1 := mt.contents(tree1)
		sawParent := false
		for entry := range contents1.Message.Values() {
			if entry.GetParent().IsSet() {
				sawParent = true
			}
		}
		require.True(t, sawParent)

		var d model_filesystem.MergedDirectory[model_core.CreatedObjectTree]
		d.MergeDirectoryContents(contents1)
		d.MergeDirectoryContents(mt.contents(tree2))
		tree, err := mt.merge(model_filesystem.MergeConflictPolicyError, &d)
		require.NoError(t, err)
		require.Equal(t, expected, tree)
	})
}

// testLayer describes a layer that is merged using
// MergeConflictPolicyOverlay.
type testLayer struct {
	tree                testTree
	whiteouts           []string
	opaqueDirectories   []string
	implicitDirectories []string
}

// mergeLayers merges layers using MergeConflictPolicyOverlay, the first
// one being the top layer.
func (mt *mergedDirectoryTester) mergeLayers(layers ...testLayer) testTree {
	tree, err := mt.tryMergeLayers(layers...)
	require.NoError(mt.t, err)
	return tree
}

// parsePath parses a relative UNIX pathname of a whiteout, such as
// "a/b", into its components.
func (mt *mergedDirectoryTester) parsePath(p string) bb_path.ComponentPath {
	forwardPath, componentWalker := bb_path.ForwardPath{}.Join(bb_path.VoidComponentWalker)
	require.NoError(mt.t, bb_path.Resolve(bb_path.UNIXFormat.NewParser(p), bb_path.NewRelativeScopeWalker(componentWalker)))
	return forwardPath.ToComponentPath()
}

// tryMergeLayers is identical to mergeLayers, except that it returns
// any error that occurs while creating the merged directory.
func (mt *mergedDirectoryTester) tryMergeLayers(layers ...testLayer) (testTree, error) {
	var d model_filesystem.MergedDirectory[model_core.CreatedObjectTree]
	for _, layer := range layers {
		var whiteouts *model_filesystem.OverlayWhiteouts
		if len(layer.whiteouts) > 0 || len(layer.opaqueDirectories) > 0 || len(layer.implicitDirectories) > 0 {
			whiteouts = &model_filesystem.OverlayWhiteouts{}
			for _, whiteout := range layer.whiteouts {
				whiteoutPath := mt.parsePath(whiteout)
				whiteouts.AddWhiteout(whiteoutPath[:len(whiteoutPath)-1], whiteoutPath[len(whiteoutPath)-1])
			}
			for _, opaqueDirectory := range layer.opaqueDirectories {
				whiteouts.AddOpaqueDirectory(mt.parsePath(opaqueDirectory))
			}
			for _, implicitDirectory := range layer.implicitDirectories {
				whiteouts.AddImplicitDirectory(mt.parsePath(implicitDirectory))
			}
		}
		require.NoError(mt.t, d.MergeOverlayLayer(mt.reference(layer.tree), whiteouts))
	}
	return mt.merge(model_filesystem.MergeConflictPolicyOverlay, &d)
}

func TestMergedDirectoryOverlay(t *testing.T) {
	t.Run("TopmostWins", func(t *testing.T) {
		// Files and symbolic links of higher layers take
		// precedence. Directories are merged.
		mt := newMergedDirectoryTester(t)
		require.Equal(t, testTree{
			"etc": testTree{"hostname": "executable", "passwd": "file", "group": "file"},
			"bin": "-> usr/bin",
		}, mt.mergeLayers(
			testLayer{tree: testTree{"etc": testTree{"hostname": "executable"}, "bin": "-> usr/bin"}},
			testLayer{tree: testTree{"etc": testTree{"hostname": "file", "passwd": "file"}, "bin": testTree{"sh": "file"}}},
			testLayer{tree: testTree{"etc": testTree{"group": "file"}}},
		))
	})

	t.Run("Whiteout", func(t *testing.T) {
		// A whiteout deletes the entry from all lower layers,
		// but not from its own layer.
		mt := newMergedDirectoryTester(t)
		require.Equal(t, testTree{
			"etc": testTree{"shadow": "file"},
			"opt": "file",
		}, mt.mergeLayers(
			testLayer{tree: testTree{"etc": testTree{}}},
			testLayer{tree: testTree{"etc": testTree{}, "opt": "file"}, whiteouts: []string{"etc/passwd", "opt"}},
			testLayer{tree: testTree{"etc": testTree{"passwd": "file", "shadow": "file"}}},
			testLayer{tree: testTree{"etc": testTree{"passwd": "executable"}, "opt": testTree{"x": "file"}}},
		))
	})

	t.Run("WhiteoutOfDirectory", func(t *testing.T) {
		// A whiteout of a directory deletes all of its
		// contents, including those of lower layers.
		mt := newMergedDirectoryTester(t)
		require.Equal(t, testTree{
			"usr": testTree{"share": testTree{"doc": testTree{"new": "file"}}},
		}, mt.mergeLayers(
			testLayer{tree: testTree{"usr": testTree{"share": testTree{"doc": testTree{"new": "file"}}}}},
			testLayer{tree: testTree{"usr": testTree{"share": testTree{}}}, whiteouts: []string{"usr/share/doc"}},
			testLayer{tree: testTree{"usr": testTree{"share": testTree{"doc": testTree{"old": "file"}}}}},
		))
	})

	t.Run("OpaqueDirectory", func(t *testing.T) {
		// An opaque directory hides the contents of the same
		// directory in all lower layers, but not its own.
		mt := newMergedDirectoryTester(t)
		require.Equal(t, testTree{
			"var": testTree{
				"cache": testTree{"b": "file", "c": "file"},
				"log":   testTree{"x": "file", "y": "file"},
			},
		}, mt.mergeLayers(
			testLayer{tree: testTree{"var": testTree{"cache": testTree{"c": "file"}}}},
			testLayer{tree: testTree{"var": testTree{"cache": testTree{"b": "file"}, "log": testTree{"y": "file"}}}, opaqueDirectories: []string{"var/cache"}},
			testLayer{tree: testTree{"var": testTree{"cache": testTree{"a": "file"}, "log": testTree{"x": "file"}}}},
		))
	})

	t.Run("OpaqueRootDirectory", func(t *testing.T) {
		mt := newMergedDirectoryTester(t)
		require.Equal(t, testTree{
			"a": "file",
			"b": "file",
		}, mt.mergeLayers(
			testLayer{tree: testTree{"a": "file"}},
			testLayer{tree: testTree{"b": "file"}, opaqueDirectories: []string{""}},
			testLayer{tree: testTree{"c": "file"}},
		))
	})

	t.Run("FileReplacingDirectory", func(t *testing.T) {
		mt := newMergedDirectoryTester(t)
		require.Equal(t, testTree{
			"lib": "-> usr/lib",
		}, mt.mergeLayers(
			testLayer{tree: testTree{"lib": "-> usr/lib"}},
			testLayer{tree: testTree{"lib": testTree{"libc.so": "file"}}},
		))
	})

	t.Run("DirectoryReplacingSymlink", func(t *testing.T) {
		// A directory for which the layer contains an entry
		// replaces a symbolic link of a lower layer.
		mt := newMergedDirectoryTester(t)
		require.Equal(t, testTree{
			"lib": testTree{"foo.so": "file"},
			"usr": testTree{"lib": testTree{"libc.so": "file"}},
		}, mt.mergeLayers(
			testLayer{tree: testTree{"lib": testTree{"foo.so": "file"}}},
			testLayer{tree: testTree{"lib": "-> usr/lib", "usr": testTree{"lib": testTree{"libc.so": "file"}}}},
		))
	})

	t.Run("ImplicitDirectoryOverSymlink", func(t *testing.T) {
		// Container runtimes write the contents of a directory
		// for which the layer contains no entry through the
		// symbolic link of a lower layer (e.g., "lib" pointing
		// to "usr/lib" in images with a merged /usr). As this
		// is not supported, merging should fail, as opposed to
		// hiding the contents of the target.
		mt := newMergedDirectoryTester(t)
		for _, upperLayers := range [][]testLayer{
			{{tree: testTree{"lib": testTree{"foo.so": "file"}}, implicitDirectories: []string{"lib"}}},
			{{tree: testTree{"lib": testTree{}}, whiteouts: []string{"lib/libc.so"}, implicitDirectories: []string{"lib"}}},
			{
				{tree: testTree{"lib": testTree{"foo.so": "file"}}, implicitDirectories: []string{"lib"}},
				{tree: testTree{"lib": testTree{"bar.so": "file"}}, implicitDirectories: []string{"lib"}},
			},
		} {
			_, err := mt.tryMergeLayers(append(upperLayers, testLayer{tree: testTree{"lib": "-> usr/lib", "usr": testTree{"lib": testTree{"libc.so": "file"}}}})...)
			testutil.RequireEqualStatus(t, status.Error(codes.Unimplemented, "Directory \"lib\" has no entry of its own in the layers containing it, meaning its contents need to be placed in the target of the symbolic link of a lower layer, which is not supported"), err)
		}

		// If a layer contains an entry for the directory, the
		// layers above it are merged into it.
		require.Equal(t, testTree{
			"lib": testTree{"foo.so": "file", "bar.so": "file"},
		}, mt.mergeLayers(
			testLayer{tree: testTree{"lib": testTree{"foo.so": "file"}}, implicitDirectories: []string{"lib"}},
			testLayer{tree: testTree{"lib": testTree{"bar.so": "file"}}},
			testLayer{tree: testTree{"lib": "-> usr/lib"}},
		))

		// Implicit directories are merged with directories of
		// lower layers like any other.
		require.Equal(t, testTree{
			"lib": testTree{"foo.so": "file", "libc.so": "file"},
		}, mt.mergeLayers(
			testLayer{tree: testTree{"lib": testTree{"foo.so": "file"}}, implicitDirectories: []string{"lib"}},
			testLayer{tree: testTree{"lib": testTree{"libc.so": "file"}}},
		))
	})

	t.Run("DirectoryOverFileOverDirectory", func(t *testing.T) {
		// A file in a middle layer hides the directory of the
		// bottom layer. Unlike MergeConflictPolicyKeepFirst,
		// its contents must not reappear.
		mt := newMergedDirectoryTester(t)
		layers := []testLayer{
			{tree: testTree{"x": testTree{"top": "file"}}},
			{tree: testTree{"x": "file"}},
			{tree: testTree{"x": testTree{"bottom": "file"}}},
		}
		require.Equal(t, testTree{
			"x": testTree{"top": "file"},
		}, mt.mergeLayers(layers...))
	})

	t.Run("WhiteoutInEmptyLayer", func(t *testing.T) {
		// A layer whose only entry is a whiteout has an empty
		// root directory. Its whiteouts still apply.
		mt := newMergedDirectoryTester(t)
		require.Equal(t, testTree{
			"b": "file",
		}, mt.mergeLayers(
			testLayer{tree: testTree{}, whiteouts: []string{"a"}},
			testLayer{tree: testTree{"a": "file", "b": "file"}},
		))
	})

	t.Run("WhiteoutDeepInDirectory", func(t *testing.T) {
		// A layer whose only entry is a whiteout deep inside a
		// directory only contains that directory and its
		// parents, which ArchiveContents creates for it. The
		// whiteout must be applied in the directory of the
		// lower layer.
		mt := newMergedDirectoryTester(t)
		require.Equal(t, testTree{
			"usr": testTree{
				"include": testTree{"stdio.h": "file"},
				"lib":     testTree{"libc.so": "file"},
			},
		}, mt.mergeLayers(
			testLayer{tree: testTree{"usr": testTree{"include": testTree{}}}, whiteouts: []string{"usr/include/stdint.h"}},
			testLayer{tree: testTree{"usr": testTree{
				"include": testTree{"stdint.h": "file", "stdio.h": "file"},
				"lib":     testTree{"libc.so": "file"},
			}}},
		))
		require.Equal(t, testTree{
			"usr": testTree{
				"include": testTree{},
				"lib":     testTree{"libc.so": "file"},
			},
		}, mt.mergeLayers(
			testLayer{tree: testTree{"usr": testTree{"include": testTree{}}}, opaqueDirectories: []string{"usr/include"}},
			testLayer{tree: testTree{"usr": testTree{
				"include": testTree{"stdint.h": "file", "stdio.h": "file"},
				"lib":     testTree{"libc.so": "file"},
			}}},
		))
	})

	t.Run("IdenticalLayersWithWhiteouts", func(t *testing.T) {
		// Identical directories are deduplicated, except if
		// they have different whiteouts, which apply to the
		// layers below them.
		mt := newMergedDirectoryTester(t)
		require.Equal(t, testTree{
			"a": "file",
		}, mt.mergeLayers(
			testLayer{tree: testTree{"a": "file"}},
			testLayer{tree: testTree{"a": "file"}, whiteouts: []string{"b"}},
			testLayer{tree: testTree{"b": "file"}},
		))
	})

	t.Run("UntouchedSubtreeIsNotLoaded", func(t *testing.T) {
		// Directories that only a single layer contains are
		// embedded without loading their children, as they
		// are when merging without whiteouts.
		large := testTree{}
		for i := 0; i < 500; i++ {
			large[fmt.Sprintf("dir%04d", i)] = testTree{"one": "file"}
		}
		readsForPolicy := func(policy model_filesystem.MergeConflictPolicy, whiteouts *model_filesystem.OverlayWhiteouts) int {
			mt := newMergedDirectoryTester(t)
			top := mt.reference(testTree{"etc": testTree{"hostname": "file"}})
			bottom := mt.reference(testTree{"etc": testTree{"passwd": "file"}, "usr": large})
			reads := mt.objects.reads
			var d model_filesystem.MergedDirectory[model_core.CreatedObjectTree]
			require.NoError(t, d.MergeOverlayLayer(top, whiteouts))
			require.NoError(t, d.MergeOverlayLayer(bottom, nil))
			_, err := model_filesystem.CreateMergedDirectory(mt.ctx, mt.reader, mt.parameters, createdObjectTreeCapturer{}, policy, &d)
			require.NoError(t, err)
			return mt.objects.reads - reads
		}
		whiteouts := &model_filesystem.OverlayWhiteouts{}
		whiteouts.AddWhiteout(bb_path.ComponentPath{bb_path.MustNewComponent("etc")}, bb_path.MustNewComponent("passwd"))
		keepFirstReads := readsForPolicy(model_filesystem.MergeConflictPolicyKeepFirst, nil)
		require.Less(t, keepFirstReads, 10)
		require.Equal(t, keepFirstReads, readsForPolicy(model_filesystem.MergeConflictPolicyOverlay, whiteouts))
	})

	t.Run("WhiteoutsApplyUnderEveryPolicy", func(t *testing.T) {
		// Whiteouts are applied whenever they are provided.
		// The policy only decides how the remaining entries
		// are merged.
		for _, policy := range []model_filesystem.MergeConflictPolicy{
			model_filesystem.MergeConflictPolicyError,
			model_filesystem.MergeConflictPolicyKeepFirst,
			model_filesystem.MergeConflictPolicyOverlay,
		} {
			mt := newMergedDirectoryTester(t)
			whiteouts := &model_filesystem.OverlayWhiteouts{}
			whiteouts.AddWhiteout(nil, bb_path.MustNewComponent("b"))
			var d model_filesystem.MergedDirectory[model_core.CreatedObjectTree]
			require.NoError(t, d.MergeOverlayLayer(mt.reference(testTree{"a": "file"}), whiteouts))
			require.NoError(t, d.MergeOverlayLayer(mt.reference(testTree{"b": "file"}), nil))
			tree, err := mt.merge(policy, &d)
			require.NoError(t, err)
			require.Equal(t, testTree{"a": "file"}, tree)
		}
	})
}
