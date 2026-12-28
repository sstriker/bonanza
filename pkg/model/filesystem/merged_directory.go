package filesystem

import (
	"context"
	"maps"
	"slices"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// MergeConflictPolicy determines how CreateMergedDirectory() resolves
// conflicts between directories that are merged.
type MergeConflictPolicy int

const (
	// MergeConflictPolicyError causes conflicts to be reported as
	// errors. Files and symbolic links having the same name are only
	// considered to be conflicting if they differ. Directories
	// having the same name are merged.
	MergeConflictPolicyError MergeConflictPolicy = iota

	// MergeConflictPolicyKeepFirst causes conflicts to be resolved
	// by retaining the file, symbolic link or directory that was
	// merged first.
	MergeConflictPolicyKeepFirst

	// MergeConflictPolicyOverlay merges directories like the layers
	// of an OCI image, the one merged first being the top layer.
	// For every name, the entry of the topmost layer is retained.
	// If it is a directory, it is merged with the directories of
	// lower layers having the same name, up to the first layer in
	// which the name is not a directory.
	MergeConflictPolicyOverlay
)

// OverlayWhiteouts contains the whiteouts of a layer that is merged
// using MergeConflictPolicyOverlay, which delete entries of the layers
// below it, and the directories of the layer for which it contains no
// entry. They are stored in the shape of the directory hierarchy of the
// layer.
type OverlayWhiteouts struct {
	isOpaque    bool
	isImplicit  bool
	names       map[path.Component]struct{}
	directories map[path.Component]*OverlayWhiteouts
}

func (w *OverlayWhiteouts) getOrCreateDirectory(directoryPath path.ComponentPath) *OverlayWhiteouts {
	for _, component := range directoryPath {
		wChild, ok := w.directories[component]
		if !ok {
			if w.directories == nil {
				w.directories = map[path.Component]*OverlayWhiteouts{}
			}
			wChild = &OverlayWhiteouts{}
			w.directories[component] = wChild
		}
		w = wChild
	}
	return w
}

// AddWhiteout deletes the file, symbolic link or directory at a given
// path, relative to the root of the layer, from the layers below it.
func (w *OverlayWhiteouts) AddWhiteout(directoryPath path.ComponentPath, name path.Component) {
	wDirectory := w.getOrCreateDirectory(directoryPath)
	if wDirectory.names == nil {
		wDirectory.names = map[path.Component]struct{}{}
	}
	wDirectory.names[name] = struct{}{}
}

// AddOpaqueDirectory deletes all entries contained in a directory at a
// given path, relative to the root of the layer, from the layers below
// it.
func (w *OverlayWhiteouts) AddOpaqueDirectory(directoryPath path.ComponentPath) {
	w.getOrCreateDirectory(directoryPath).isOpaque = true
}

// AddImplicitDirectory records that the layer contains no entry for the
// directory at a given path, relative to the root of the layer, as it
// was only created to hold other entries. Container runtimes write the
// contents of such a directory through a symbolic link that a lower
// layer contains at the same path, as opposed to replacing it.
func (w *OverlayWhiteouts) AddImplicitDirectory(directoryPath path.ComponentPath) {
	w.getOrCreateDirectory(directoryPath).isImplicit = true
}

// getDirectory returns the whiteouts of a child directory. As
// whiteouts are optional, nil is accepted and returned.
func (w *OverlayWhiteouts) getDirectory(name path.Component) *OverlayWhiteouts {
	if w == nil {
		return nil
	}
	return w.directories[name]
}

type mergedDirectorySourceKind int

const (
	// The contents of a directory referenced by a
	// DirectoryReference.
	mergedDirectorySourceReference mergedDirectorySourceKind = iota
	// The contents of a directory, provided in literal form.
	mergedDirectorySourceContents
	// A child directory of a directory, identified by its index.
	mergedDirectorySourceChild
	// A directory that is created explicitly.
	mergedDirectorySourceExplicitDirectory
	// A file or symbolic link that is added explicitly.
	mergedDirectorySourceExplicitLeaf
)

// mergedDirectorySource is one of the inputs of a MergedDirectory.
type mergedDirectorySource[TReference object.BasicReference] struct {
	kind mergedDirectorySourceKind

	// For mergedDirectorySourceReference.
	reference model_core.Message[model_filesystem_pb.DirectoryReferenceView, TReference]

	// For mergedDirectorySourceContents, the contents of the
	// directory. For mergedDirectorySourceChild, the contents of the
	// parent directory, and the index of the child directory.
	contents   model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], TReference]
	childIndex uint64

	// For mergedDirectorySourceExplicitDirectory and
	// mergedDirectorySourceExplicitLeaf.
	name      path.Component
	directory *MergedDirectory[TReference]
	leaf      model_core.Message[model_filesystem_pb.DirectoryLeaf_NodeView, TReference]

	// For sources that are stored and merged as a layer, the
	// whiteouts applying to the directory, if any.
	whiteouts *OverlayWhiteouts
}

// mergedDirectorySourceIdentity is used to deduplicate sources of a
// MergedDirectory. Directories stored in separate objects are
// identified by their reference. Directories provided in literal form
// are identified by the location of their entries in memory, as
// identical views obtained from the same object share the same
// underlying data.
//
// Sources that are layers with whiteouts are only identical if their
// whiteouts are, as the whiteouts of a layer apply to the layers below
// it. For layers without whiteouts, only the topmost one is retained,
// as all of its entries take precedence over the identical ones below.
type mergedDirectorySourceIdentity struct {
	reference  object.LocalReference
	entries    protorecord.RepeatedIdentity
	isChild    bool
	childIndex uint64
	whiteouts  *OverlayWhiteouts
}

// MergedDirectory is a directory hierarchy that is formed by merging
// existing directories into it, and by explicitly creating
// directories and files. Merging is performed lazily. Instead of
// loading the contents of directories as they are merged, the sources
// of each directory are recorded. Contents are only loaded when
// CreateMergedDirectory() is called, and only for directories that
// have multiple distinct sources.
//
// Sources are deduplicated. Merging a directory that has already been
// merged is cheap.
type MergedDirectory[TReference object.BasicReference] struct {
	sources             []mergedDirectorySource[TReference]
	identities          map[mergedDirectorySourceIdentity]struct{}
	explicitDirectories map[path.Component]*MergedDirectory[TReference]
}

func (d *MergedDirectory[TReference]) addSource(source mergedDirectorySource[TReference], identity *mergedDirectorySourceIdentity) {
	if identity != nil {
		if _, ok := d.identities[*identity]; ok {
			return
		}
		if d.identities == nil {
			d.identities = map[mergedDirectorySourceIdentity]struct{}{}
		}
		d.identities[*identity] = struct{}{}
	}
	d.sources = append(d.sources, source)
}

// MergeDirectoryReference merges the contents of a directory referenced
// by a DirectoryReference into the directory.
func (d *MergedDirectory[TReference]) MergeDirectoryReference(directoryReference model_core.Message[model_filesystem_pb.DirectoryReferenceView, TReference]) error {
	return d.MergeOverlayLayer(directoryReference, nil)
}

// MergeOverlayLayer merges the contents of a directory referenced by a
// DirectoryReference into the directory, as the layer below the ones
// that were merged before. Its whiteouts delete entries of the layers
// that are merged after it, regardless of the policy with which the
// directory is created.
func (d *MergedDirectory[TReference]) MergeOverlayLayer(directoryReference model_core.Message[model_filesystem_pb.DirectoryReferenceView, TReference], whiteouts *OverlayWhiteouts) error {
	reference := directoryReference.Message.GetReference()
	if !reference.IsSet() {
		// Empty directory. Its whiteouts still apply to the
		// layers below it.
		if whiteouts != nil {
			d.addSource(mergedDirectorySource[TReference]{
				kind:      mergedDirectorySourceContents,
				whiteouts: whiteouts,
			}, &mergedDirectorySourceIdentity{
				whiteouts: whiteouts,
			})
		}
		return nil
	}
	flattenedReference, err := model_core.FlattenDecodableReference(model_core.Nested(directoryReference, reference))
	if err != nil {
		return err
	}
	d.addSource(mergedDirectorySource[TReference]{
		kind:      mergedDirectorySourceReference,
		reference: directoryReference,
		whiteouts: whiteouts,
	}, &mergedDirectorySourceIdentity{
		reference: flattenedReference.Value.GetLocalReference(),
		whiteouts: whiteouts,
	})
	return nil
}

// MergeDirectoryContents merges the contents of a directory, provided
// in literal form, into the directory.
func (d *MergedDirectory[TReference]) MergeDirectoryContents(contents model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], TReference]) {
	if contents.Message.IsEmpty() {
		// Empty directory.
		return
	}
	d.addSource(mergedDirectorySource[TReference]{
		kind:     mergedDirectorySourceContents,
		contents: contents,
	}, &mergedDirectorySourceIdentity{
		entries: contents.Message.Identity(),
	})
}

func (d *MergedDirectory[TReference]) mergeChild(parent model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], TReference], childIndex uint64, whiteouts *OverlayWhiteouts) {
	d.addSource(mergedDirectorySource[TReference]{
		kind:       mergedDirectorySourceChild,
		contents:   parent,
		childIndex: childIndex,
		whiteouts:  whiteouts,
	}, &mergedDirectorySourceIdentity{
		entries:    parent.Message.Identity(),
		isChild:    true,
		childIndex: childIndex,
		whiteouts:  whiteouts,
	})
}

// GetOrCreateDirectory returns a subdirectory of the directory that is
// created explicitly. Repeated calls for the same name return the same
// subdirectory. If any of the directories merged into this directory
// also contain an entry having this name, it is subject to the
// conflict resolution policy.
func (d *MergedDirectory[TReference]) GetOrCreateDirectory(name path.Component) *MergedDirectory[TReference] {
	if child, ok := d.explicitDirectories[name]; ok {
		return child
	}
	child := &MergedDirectory[TReference]{}
	if d.explicitDirectories == nil {
		d.explicitDirectories = map[path.Component]*MergedDirectory[TReference]{}
	}
	d.explicitDirectories[name] = child
	d.addSource(mergedDirectorySource[TReference]{
		kind:      mergedDirectorySourceExplicitDirectory,
		name:      name,
		directory: child,
	}, nil)
	return child
}

// AddFile adds a file to the directory. If any of the directories
// merged into this directory also contain an entry having this name,
// it is subject to the conflict resolution policy.
func (d *MergedDirectory[TReference]) AddFile(name path.Component, properties model_core.Message[model_filesystem_pb.FilePropertiesView, TReference]) {
	builder := (&model_filesystem_pb.DirectoryLeaf_NodeBuilder{}).
		SetName(name.String()).
		SetFile(protorecord.NewEmbedded(properties.Message, func(oldIndex int) *int { return &oldIndex }))
	d.addSource(mergedDirectorySource[TReference]{
		kind: mergedDirectorySourceExplicitLeaf,
		name: name,
		leaf: model_core.Nested(properties, protorecord.ToView(builder.Build())),
	}, nil)
}

// AddSymlink adds a symbolic link to the directory. The target is
// stored in normalized form, so that symbolic links can be compared
// for equality. If any of the directories merged into this directory
// also contain an entry having this name, it is subject to the
// conflict resolution policy.
func (d *MergedDirectory[TReference]) AddSymlink(name path.Component, target path.Parser) error {
	targetBuilder, scopeWalker := path.EmptyBuilder.Join(path.VoidScopeWalker)
	if err := path.Resolve(target, scopeWalker); err != nil {
		return util.StatusWrap(err, "Failed to resolve target")
	}
	builder := (&model_filesystem_pb.DirectoryLeaf_NodeBuilder{}).
		SetName(name.String()).
		SetSymlink((&model_filesystem_pb.SymlinkPropertiesBuilder{}).SetTarget(targetBuilder.GetUNIXString()).Build())
	d.addSource(mergedDirectorySource[TReference]{
		kind: mergedDirectorySourceExplicitLeaf,
		name: name,
		leaf: model_core.NewSimpleMessage[TReference](protorecord.ToView(builder.Build())),
	}, nil)
	return nil
}

// mergedDirectoryOccurrence is an entry having a given name that is
// contained in one of the sources of a MergedDirectory.
type mergedDirectoryOccurrence[TReference object.BasicReference] struct {
	leaf model_core.Message[model_filesystem_pb.DirectoryLeaf_NodeView, TReference]

	// For directories contained in sources that are stored, the
	// contents of the parent directory and the index of the
	// directory.
	parent     model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], TReference]
	childIndex uint64

	// For directories that are created explicitly.
	explicitDirectory *MergedDirectory[TReference]

	// For directories contained in layers, the whiteouts of the
	// layer that apply to the directory.
	whiteouts *OverlayWhiteouts
}

func (o *mergedDirectoryOccurrence[TReference]) isDirectory() bool {
	return o.explicitDirectory != nil || o.parent.IsSet()
}

type mergedDirectoryCreator[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	context    context.Context
	reader     model_parser.MessageObjectReader[TReference, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]]
	parameters *DirectoryCreationParameters
	capturer   model_core.ObjectCapturer[TReference, TMetadata]
	policy     MergeConflictPolicy
}

// CreateMergedDirectory creates the B-trees of the directories
// contained in a MergedDirectory, and returns the top level of the
// B-tree of its root directory.
//
// Directories that only have a single source are not loaded, and are
// embedded into the resulting directory hierarchy as is. Directories
// having multiple sources are merged by loading the nodes of each
// source, recursing into directories that are present in multiple
// sources.
func CreateMergedDirectory[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	reader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]],
	parameters *DirectoryCreationParameters,
	capturer model_core.ObjectCapturer[TReference, TMetadata],
	policy MergeConflictPolicy,
	d *MergedDirectory[TReference],
) (CreatedDirectory[TMetadata], error) {
	c := mergedDirectoryCreator[TReference, TMetadata]{
		context:    ctx,
		reader:     reader,
		parameters: parameters,
		capturer:   capturer,
		policy:     policy,
	}
	return c.create(d, nil)
}

// loadSource loads the contents of a source that is stored.
func (c *mergedDirectoryCreator[TReference, TMetadata]) loadSource(source *mergedDirectorySource[TReference]) (model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], TReference], error) {
	switch source.kind {
	case mergedDirectorySourceReference:
		return DirectoryDereference(c.context, c.reader, source.reference)
	case mergedDirectorySourceContents:
		return source.contents, nil
	case mergedDirectorySourceChild:
		return DirectoryGetChild(c.context, c.reader, source.contents, source.childIndex)
	default:
		panic("source is not stored")
	}
}

func (c *mergedDirectoryCreator[TReference, TMetadata]) create(d *MergedDirectory[TReference], dPath *path.Trace) (CreatedDirectory[TMetadata], error) {
	// If the directory only has a single source that is stored,
	// it can be embedded as is.
	if len(d.sources) == 1 {
		switch source := &d.sources[0]; source.kind {
		case mergedDirectorySourceReference:
			contents, err := c.loadSource(source)
			if err != nil {
				return CreatedDirectory[TMetadata]{}, util.StatusWrapf(err, "Failed to load directory %#v", dPath.GetUNIXString())
			}
			createdDirectory, err := NewCreatedDirectoryFromReferencedView(source.reference.Message, contents, c.capturer)
			if err != nil {
				return CreatedDirectory[TMetadata]{}, util.StatusWrapf(err, "Invalid directory %#v", dPath.GetUNIXString())
			}
			return createdDirectory, nil
		case mergedDirectorySourceContents, mergedDirectorySourceChild:
			contents, err := c.loadSource(source)
			if err != nil {
				return CreatedDirectory[TMetadata]{}, util.StatusWrapf(err, "Failed to load directory %#v", dPath.GetUNIXString())
			}
			createdDirectory, err := NewCreatedDirectoryFromView(contents, c.capturer)
			if err != nil {
				return CreatedDirectory[TMetadata]{}, util.StatusWrapf(err, "Invalid directory %#v", dPath.GetUNIXString())
			}
			return *createdDirectory, nil
		}
	}

	// Gather the entries of all sources, grouped by name and in
	// the order in which the sources were provided. Skip the
	// entries that whiteouts of higher layers delete.
	occurrences := map[path.Component][]mergedDirectoryOccurrence[TReference]{}
	var whiteoutNames map[path.Component]struct{}
	isWhiteout := func(name path.Component) bool {
		_, ok := whiteoutNames[name]
		return ok
	}
GatherSources:
	for i := range d.sources {
		switch source := &d.sources[i]; source.kind {
		case mergedDirectorySourceReference, mergedDirectorySourceContents, mergedDirectorySourceChild:
			contents, err := c.loadSource(source)
			if err != nil {
				return CreatedDirectory[TMetadata]{}, util.StatusWrapf(err, "Failed to load directory %#v", dPath.GetUNIXString())
			}
			var errIter error
			childIndex := uint64(0)
			for node := range DirectoryAllNodes(c.context, c.reader, contents, &errIter) {
				name, ok := path.NewComponent(node.Message.GetName())
				if !ok {
					return CreatedDirectory[TMetadata]{}, status.Errorf(codes.InvalidArgument, "Directory %#v contains a node with invalid name %#v", dPath.GetUNIXString(), node.Message.GetName())
				}
				var occurrence mergedDirectoryOccurrence[TReference]
				if node.Message.WhichKind() == model_filesystem_pb.DirectoryLeaf_Node_Directory_case {
					occurrence.parent = contents
					occurrence.childIndex = childIndex
					occurrence.whiteouts = source.whiteouts.getDirectory(name)
					childIndex++
				} else {
					occurrence.leaf = node
				}
				if !isWhiteout(name) {
					occurrences[name] = append(occurrences[name], occurrence)
				}
			}
			if errIter != nil {
				return CreatedDirectory[TMetadata]{}, util.StatusWrapf(errIter, "Failed to load directory %#v", dPath.GetUNIXString())
			}
			if source.whiteouts != nil {
				if source.whiteouts.isOpaque {
					break GatherSources
				}
				for name := range source.whiteouts.names {
					if whiteoutNames == nil {
						whiteoutNames = map[path.Component]struct{}{}
					}
					whiteoutNames[name] = struct{}{}
				}
			}
		case mergedDirectorySourceExplicitDirectory:
			if !isWhiteout(source.name) {
				occurrences[source.name] = append(occurrences[source.name], mergedDirectoryOccurrence[TReference]{
					explicitDirectory: source.directory,
				})
			}
		case mergedDirectorySourceExplicitLeaf:
			if !isWhiteout(source.name) {
				occurrences[source.name] = append(occurrences[source.name], mergedDirectoryOccurrence[TReference]{
					leaf: source.leaf,
				})
			}
		}
	}

	names := slices.SortedFunc(maps.Keys(occurrences), func(a, b path.Component) int {
		return strings.Compare(a.String(), b.String())
	})

	nodes := make([]DirectoryNode[TMetadata], 0, len(names))
	createdDirectories := make([]CreatedDirectory[TMetadata], 0, len(names))
	defer func() {
		// Discard nodes and subdirectories if creation fails
		// before they are handed over to CreateDirectory().
		for i := range nodes {
			nodes[i].leaf.Discard()
		}
		for i := range createdDirectories {
			createdDirectories[i].Discard()
		}
	}()
	for _, name := range names {
		nameOccurrences := occurrences[name]
		childPath := dPath.Append(name)
		if nameOccurrences[0].isDirectory() {
			// Merge all directories having this name. When
			// merging layers, a file or symbolic link hides
			// the directories in the layers below it.
			var child MergedDirectory[TReference]
			onlyImplicitDirectories := true
		MergeOccurrences:
			for _, occurrence := range nameOccurrences {
				if occurrence.explicitDirectory != nil {
					onlyImplicitDirectories = false
					for _, source := range occurrence.explicitDirectory.sources {
						child.addExistingSource(source)
					}
				} else if occurrence.parent.IsSet() {
					if occurrence.whiteouts == nil || !occurrence.whiteouts.isImplicit {
						onlyImplicitDirectories = false
					}
					child.mergeChild(occurrence.parent, occurrence.childIndex, occurrence.whiteouts)
				} else {
					switch c.policy {
					case MergeConflictPolicyError:
						return CreatedDirectory[TMetadata]{}, status.Errorf(codes.InvalidArgument, "Directory %#v conflicts with a file or symbolic link", childPath.GetUNIXString())
					case MergeConflictPolicyKeepFirst:
						// Skip the file or symbolic
						// link, and merge the
						// directories on either side
						// of it.
					case MergeConflictPolicyOverlay:
						// TODO: Merge the contents of
						// directories for which the
						// layers above contain no entry
						// into the target of the
						// symbolic link, as container
						// runtimes do.
						if onlyImplicitDirectories && occurrence.leaf.Message.WhichKind() == model_filesystem_pb.DirectoryLeaf_Node_Symlink_case {
							return CreatedDirectory[TMetadata]{}, status.Errorf(codes.Unimplemented, "Directory %#v has no entry of its own in the layers containing it, meaning its contents need to be placed in the target of the symbolic link of a lower layer, which is not supported", childPath.GetUNIXString())
						}
						break MergeOccurrences
					default:
						panic("unknown merge conflict policy")
					}
				}
			}
			createdDirectory, err := c.create(&child, childPath)
			if err != nil {
				return CreatedDirectory[TMetadata]{}, err
			}
			createdDirectories = append(createdDirectories, createdDirectory)
			nodes = append(nodes, NewSubdirectoryDirectoryNode(name.String(), &createdDirectories[len(createdDirectories)-1]))
		} else {
			// Use the first file or symbolic link having
			// this name. If conflicts are not permitted,
			// all other entries must be identical to it.
			first := &nameOccurrences[0]
			if c.policy == MergeConflictPolicyError {
				for _, occurrence := range nameOccurrences[1:] {
					if occurrence.isDirectory() {
						return CreatedDirectory[TMetadata]{}, status.Errorf(codes.InvalidArgument, "Directory %#v conflicts with a file or symbolic link", childPath.GetUNIXString())
					}
					if !model_core.ViewsEqual(first.leaf, occurrence.leaf) {
						return CreatedDirectory[TMetadata]{}, status.Errorf(codes.InvalidArgument, "Conflicting files or symbolic links at %#v", childPath.GetUNIXString())
					}
				}
			}
			node, err := NewDirectoryNodeFromView(first.leaf, c.capturer)
			if err != nil {
				return CreatedDirectory[TMetadata]{}, util.StatusWrapf(err, "Invalid node %#v", childPath.GetUNIXString())
			}
			nodes = append(nodes, node)
		}
	}

	createdDirectory, err := CreateDirectory(c.context, c.parameters, c.capturer, nodes)
	nodes, createdDirectories = nil, nil
	if err != nil {
		return CreatedDirectory[TMetadata]{}, util.StatusWrapf(err, "Failed to create directory %#v", dPath.GetUNIXString())
	}
	return createdDirectory, nil
}

// addExistingSource adds a source that was previously added to another
// MergedDirectory, recomputing its identity.
func (d *MergedDirectory[TReference]) addExistingSource(source mergedDirectorySource[TReference]) {
	switch source.kind {
	case mergedDirectorySourceReference:
		// Errors were already reported when the source was
		// added originally.
		_ = d.MergeOverlayLayer(source.reference, source.whiteouts)
	case mergedDirectorySourceContents:
		d.addSource(source, &mergedDirectorySourceIdentity{
			entries:   source.contents.Message.Identity(),
			whiteouts: source.whiteouts,
		})
	case mergedDirectorySourceChild:
		d.mergeChild(source.contents, source.childIndex, source.whiteouts)
	case mergedDirectorySourceExplicitDirectory:
		// Explicit directories having the same name are merged
		// when the directory is created.
		d.addSource(source, nil)
	case mergedDirectorySourceExplicitLeaf:
		d.addSource(source, nil)
	}
}
