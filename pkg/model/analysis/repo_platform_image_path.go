package analysis

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	model_starlark "bonanza.build/pkg/model/starlark"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

// repoPlatformSandboxDirectory is a directory that the sandbox in which
// commands of a repo platform with a container image run provides,
// regardless of what the image contains at that location.
type repoPlatformSandboxDirectory struct {
	directories map[path.Component]*repoPlatformSandboxDirectory
	devices     map[path.Component]struct{}
	symlinks    map[path.Component]string
}

// getNames returns the names of the entries of the directory, sorted
// alphabetically.
func (d *repoPlatformSandboxDirectory) getNames() []path.Component {
	return slices.SortedFunc(
		func(yield func(path.Component) bool) {
			for name := range d.directories {
				if !yield(name) {
					return
				}
			}
			for name := range d.devices {
				if !yield(name) {
					return
				}
			}
			for name := range d.symlinks {
				if !yield(name) {
					return
				}
			}
		},
		func(a, b path.Component) int { return strings.Compare(a.String(), b.String()) },
	)
}

// repoPlatformSandboxDirectories are the directories that the sandbox
// mounts at the top level of the root directory, with the contents they
// have when a command starts. The kernel's files below /proc and /sys
// are not part of them, as these differ between workers.
//
// TODO: Share this with the runner once commands of repo platforms
// with a container image run in the image, so that both agree on what
// the sandbox mounts.
var repoPlatformSandboxDirectories = map[path.Component]*repoPlatformSandboxDirectory{
	path.MustNewComponent("dev"): {
		directories: map[path.Component]*repoPlatformSandboxDirectory{
			path.MustNewComponent("pts"): {
				devices: map[path.Component]struct{}{
					path.MustNewComponent("ptmx"): {},
				},
			},
			path.MustNewComponent("shm"): {},
		},
		devices: map[path.Component]struct{}{
			path.MustNewComponent("full"):    {},
			path.MustNewComponent("null"):    {},
			path.MustNewComponent("random"):  {},
			path.MustNewComponent("tty"):     {},
			path.MustNewComponent("urandom"): {},
			path.MustNewComponent("zero"):    {},
		},
		symlinks: map[path.Component]string{
			path.MustNewComponent("fd"):     "/proc/self/fd",
			path.MustNewComponent("ptmx"):   "pts/ptmx",
			path.MustNewComponent("stderr"): "/proc/self/fd/2",
			path.MustNewComponent("stdin"):  "/proc/self/fd/0",
			path.MustNewComponent("stdout"): "/proc/self/fd/1",
		},
	},
	path.MustNewComponent("proc"): {},
	path.MustNewComponent("sys"):  {},
	path.MustNewComponent("tmp"):  {},
}

// repoPlatformImageDirectory is a directory in the file system of a
// repo platform with a container image: either a directory of the
// image, or one that the sandbox provides.
type repoPlatformImageDirectory[TReference any] struct {
	stored  storedDirectory[TReference]
	sandbox *repoPlatformSandboxDirectory
	isRoot  bool
}

// repoPlatformImageFile is a file in the file system of a repo
// platform with a container image: either a file of the image, or a
// device that the sandbox provides.
type repoPlatformImageFile[TReference any] struct {
	stored   storedFile[TReference]
	isDevice bool
}

// repoPlatformImageResolverBackend is an implementation of
// symlinkFollowingResolverBackend that looks up nodes in the file system
// of a repo platform with a container image. At the top level of the
// root directory, the directories that the sandbox mounts take the
// place of the ones of the image. As symbolic links are resolved by the
// resolver, this also applies to symbolic links in the image that point
// into them, such as /etc/mtab pointing to ../proc/self/mounts.
type repoPlatformImageResolverBackend[TReference any] struct {
	storedBackend storedDirectoryResolverBackend[TReference]
}

func (b *repoPlatformImageResolverBackend[TReference]) lookupNode(d repoPlatformImageDirectory[TReference], name path.Component) (symlinkFollowingResolverNode[repoPlatformImageDirectory[TReference], repoPlatformImageFile[TReference]], bool, error) {
	sandbox := d.sandbox
	if d.isRoot {
		if sandboxChild, ok := repoPlatformSandboxDirectories[name]; ok {
			return symlinkFollowingResolverNode[repoPlatformImageDirectory[TReference], repoPlatformImageFile[TReference]]{
				kind:      symlinkFollowingResolverNodeKindDirectory,
				directory: repoPlatformImageDirectory[TReference]{sandbox: sandboxChild},
			}, true, nil
		}
	}
	if sandbox != nil {
		if sandboxChild, ok := sandbox.directories[name]; ok {
			return symlinkFollowingResolverNode[repoPlatformImageDirectory[TReference], repoPlatformImageFile[TReference]]{
				kind:      symlinkFollowingResolverNodeKindDirectory,
				directory: repoPlatformImageDirectory[TReference]{sandbox: sandboxChild},
			}, true, nil
		}
		if _, ok := sandbox.devices[name]; ok {
			return symlinkFollowingResolverNode[repoPlatformImageDirectory[TReference], repoPlatformImageFile[TReference]]{
				kind: symlinkFollowingResolverNodeKindFile,
				file: repoPlatformImageFile[TReference]{isDevice: true},
			}, true, nil
		}
		if target, ok := sandbox.symlinks[name]; ok {
			return symlinkFollowingResolverNode[repoPlatformImageDirectory[TReference], repoPlatformImageFile[TReference]]{
				kind:          symlinkFollowingResolverNodeKindSymlink,
				symlinkTarget: path.UNIXFormat.NewParser(target),
			}, true, nil
		}
		return symlinkFollowingResolverNode[repoPlatformImageDirectory[TReference], repoPlatformImageFile[TReference]]{}, false, nil
	}

	node, ok, err := b.storedBackend.lookupNode(d.stored, name)
	if err != nil || !ok {
		return symlinkFollowingResolverNode[repoPlatformImageDirectory[TReference], repoPlatformImageFile[TReference]]{}, ok, err
	}
	return symlinkFollowingResolverNode[repoPlatformImageDirectory[TReference], repoPlatformImageFile[TReference]]{
		kind:          node.kind,
		directory:     repoPlatformImageDirectory[TReference]{stored: node.directory},
		file:          repoPlatformImageFile[TReference]{stored: node.file},
		symlinkTarget: node.symlinkTarget,
	}, true, nil
}

// parseRepoPlatformImagePath parses a path in the image of a repo
// platform, as used by the keys of RepoPlatformImagePath and
// RepoPlatformImagePathType. The empty string refers to the root
// directory. Paths that are not in normal form are rejected, so that
// every path has a single key.
func parseRepoPlatformImagePath(p string) (path.ComponentPath, error) {
	forwardPath, err := parseForwardPath(p, path.NewRelativeScopeWalker)
	if err != nil {
		return nil, err
	}
	components := forwardPath.ToComponentPath()
	if getRepoPlatformImagePathString(components) != p {
		return nil, errors.New("path is not in normal form")
	}
	return components, nil
}

// getRepoPlatformImagePathString converts a path in the image of a
// repo platform to the form used by the keys of RepoPlatformImagePath
// and RepoPlatformImagePathType.
func getRepoPlatformImagePathString(p path.ComponentPath) string {
	if len(p) == 0 {
		return ""
	}
	return p.GetUNIXString()
}

// parseRepoPlatformImageBarePath parses a path in the image of a repo
// platform, in the form used by the keys of RepoPlatformImagePath, and
// returns the absolute path at which commands in the sandbox observe
// it.
func parseRepoPlatformImageBarePath(p string) (*model_starlark.BarePath, error) {
	components, err := parseRepoPlatformImagePath(p)
	if err != nil {
		return nil, err
	}
	var barePath *model_starlark.BarePath
	for _, component := range components {
		barePath = barePath.Append(component)
	}
	return barePath, nil
}

func (baseComputer[TReference, TMetadata]) ComputeRepoPlatformImagePathValue(ctx context.Context, key model_analysis_pb.RepoPlatformImagePath_KeyView, e RepoPlatformImagePathEnvironment[TReference, TMetadata]) (PatchedRepoPlatformImagePathValue[TMetadata], error) {
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	root := e.GetRepoPlatformRootValue((&model_analysis_pb.RepoPlatformRoot_KeyBuilder{}).SetRepoPlatformName(key.GetRepoPlatformName()))
	if !gotDirectoryReaders || !root.IsSet() {
		return PatchedRepoPlatformImagePathValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	imagePath, err := parseRepoPlatformImagePath(key.GetPath())
	if err != nil {
		return PatchedRepoPlatformImagePathValue[TMetadata]{}, fmt.Errorf("invalid path %#v: %w", key.GetPath(), err)
	}

	rootDirectory, err := model_filesystem.DirectoryDereference(ctx, directoryReaders.DirectoryEntries, model_core.Nested(root, root.Message.GetRoot()))
	if err != nil {
		return PatchedRepoPlatformImagePathValue[TMetadata]{}, fmt.Errorf("failed to load root directory: %w", err)
	}

	// Walk the path, following symbolic links. Absolute targets of
	// symbolic links are resolved against the root directory of the
	// image, and ".." in the root directory yields the root
	// directory, as they do for processes in the sandbox. Symbolic
	// link loops cause resolution to fail like any other path that
	// does not exist.
	r := newSymlinkFollowingResolver[repoPlatformImageDirectory[TReference], repoPlatformImageFile[TReference]](
		&repoPlatformImageResolverBackend[TReference]{
			storedBackend: storedDirectoryResolverBackend[TReference]{
				context:                ctx,
				directoryEntriesReader: directoryReaders.DirectoryEntries,
			},
		},
		repoPlatformImageDirectory[TReference]{
			stored: rootDirectory,
			isRoot: true,
		},
	)
	r.allowAbsolutePaths = true
	r.clampAboveRoot = true
	if err := r.resolve(imagePath); err != nil {
		if isDanglingSymlinkError(err) {
			return model_core.NewSimplePatchedMessage[TMetadata](
				(&model_analysis_pb.RepoPlatformImagePath_ValueBuilder{}).SetNonexistent((&wellknown.EmptyBuilder{}).Build()),
			), nil
		}
		return PatchedRepoPlatformImagePathValue[TMetadata]{}, err
	}

	value := &model_analysis_pb.RepoPlatformImagePath_ValueBuilder{}
	value.SetRealPath(getRepoPlatformImagePathString(r.getRealPath().ToComponentPath()))
	patcher := model_core.NewReferencePatcher[TMetadata]()
	if f, ok := r.getFile(); ok {
		if f.isDevice {
			value.SetSandboxDevice((&wellknown.EmptyBuilder{}).Build())
		} else {
			value.SetFile(model_core.Patch(e, f.stored).Merge(patcher))
		}
	} else if d := r.getCurrentDirectory(); d.sandbox != nil {
		value.SetSandboxDirectory((&wellknown.EmptyBuilder{}).Build())
	} else {
		value.SetDirectory(
			(&list_pb.ListBuilder[model_filesystem_pb.DirectoryEntryView]{}).
				SetElements(model_core.Patch(e, d.stored).Merge(patcher)).
				Build(),
		)
	}
	return model_core.NewPatchedMessage(value, patcher), nil
}

// dotDotSplittingComponentWalker is an implementation of
// path.ComponentWalker that splits a path at its ".." components,
// without resolving anything.
type dotDotSplittingComponentWalker struct {
	segments []path.ComponentPath
	current  path.ComponentPath
}

func (cw *dotDotSplittingComponentWalker) OnDirectory(name path.Component) (path.GotDirectoryOrSymlink, error) {
	cw.current = append(cw.current, name)
	return path.GotDirectory{Child: cw}, nil
}

func (cw *dotDotSplittingComponentWalker) OnTerminal(name path.Component) (*path.GotSymlink, error) {
	cw.current = append(cw.current, name)
	return nil, nil
}

func (cw *dotDotSplittingComponentWalker) OnUp() (path.ComponentWalker, error) {
	cw.segments = append(cw.segments, cw.current)
	cw.current = nil
	return cw, nil
}

// cleanRepoPlatformImagePath removes ".." components from an absolute
// path in the image of a repo platform. As the components preceding
// them may be symbolic links, these are resolved physically: the
// components preceding each ".." are resolved through
// RepoPlatformImagePath, after which the last component of the real
// path is dropped. Components following the last ".." are not
// resolved, meaning that symbolic links contained in them are left in
// place. Like on the repo platform, "/.." resolves to "/".
//
// If the path does not exist, or if a ".." follows a component that
// is not a directory, false is returned.
func cleanRepoPlatformImagePath[TReference any](e RepoPlatformImagePathValueGetter[TReference], repoPlatformName string, p path.Parser) (path.ComponentPath, bool, error) {
	var splitter dotDotSplittingComponentWalker
	if err := path.Resolve(p, path.NewAbsoluteScopeWalker(&splitter)); err != nil {
		return nil, false, err
	}
	if len(splitter.segments) == 0 {
		return splitter.current, true, nil
	}

	realPath := slices.Clone(splitter.segments[0])
	for _, segment := range append(splitter.segments[1:], splitter.current) {
		if len(realPath) > 0 {
			imagePath := e.GetRepoPlatformImagePathValue(
				(&model_analysis_pb.RepoPlatformImagePath_KeyBuilder{}).
					SetRepoPlatformName(repoPlatformName).
					SetPath(getRepoPlatformImagePathString(realPath)),
			)
			if !imagePath.IsSet() {
				return nil, false, evaluation.ErrMissingDependency
			}
			switch imagePath.Message.WhichNode() {
			case model_analysis_pb.RepoPlatformImagePath_Value_Directory_case, model_analysis_pb.RepoPlatformImagePath_Value_SandboxDirectory_case:
			case model_analysis_pb.RepoPlatformImagePath_Value_Nonexistent_case, model_analysis_pb.RepoPlatformImagePath_Value_File_case, model_analysis_pb.RepoPlatformImagePath_Value_SandboxDevice_case:
				// Like on the repo platform, ".." can only
				// follow a directory.
				return nil, false, nil
			default:
				return nil, false, fmt.Errorf("path %#v resolves to an unknown type of node", getRepoPlatformImagePathString(realPath))
			}
			resolvedPath, err := parseRepoPlatformImagePath(imagePath.Message.GetRealPath())
			if err != nil {
				return nil, false, fmt.Errorf("invalid real path %#v: %w", imagePath.Message.GetRealPath(), err)
			}
			realPath = resolvedPath
			if len(realPath) > 0 {
				realPath = realPath[:len(realPath)-1]
			}
		}
		realPath = append(realPath, segment...)
	}
	return realPath, true, nil
}

// readRepoPlatformImageDirectoryNames returns the names of the entries
// of a directory in the image of a repo platform, as returned by
// RepoPlatformImagePath, sorted alphabetically.
func readRepoPlatformImageDirectoryNames[TReference any](
	ctx context.Context,
	directoryEntriesReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]],
	imagePath model_core.Message[model_analysis_pb.RepoPlatformImagePath_ValueView, TReference],
) ([]path.Component, error) {
	switch imagePath.Message.WhichNode() {
	case model_analysis_pb.RepoPlatformImagePath_Value_Directory_case:
		var names []path.Component
		var errIter error
		for node := range model_filesystem.DirectoryAllNodes(ctx, directoryEntriesReader, model_core.Nested(imagePath, imagePath.Message.GetDirectory().GetElements()), &errIter) {
			name, ok := path.NewComponent(node.Message.GetName())
			if !ok {
				return nil, fmt.Errorf("invalid filename %#v", node.Message.GetName())
			}
			names = append(names, name)
		}
		if errIter != nil {
			return nil, errIter
		}
		return names, nil
	case model_analysis_pb.RepoPlatformImagePath_Value_SandboxDirectory_case:
		sandboxPath, err := parseRepoPlatformImagePath(imagePath.Message.GetRealPath())
		if err != nil {
			return nil, err
		}
		d := &repoPlatformSandboxDirectory{directories: repoPlatformSandboxDirectories}
		for _, component := range sandboxPath {
			var ok bool
			if d, ok = d.directories[component]; !ok {
				return nil, fmt.Errorf("unknown directory %#v provided by the sandbox", imagePath.Message.GetRealPath())
			}
		}
		return d.getNames(), nil
	default:
		return nil, errors.New("not a directory")
	}
}

// RepoPlatformImagePathEnvironmentForTesting is used to generate mocks
// for testing ComputeRepoPlatformImagePathValue().
type RepoPlatformImagePathEnvironmentForTesting RepoPlatformImagePathEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
