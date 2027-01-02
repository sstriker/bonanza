package analysis

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"bonanza.build/pkg/dotbazel"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

// repositoryRuleOutputsEnvironment contains the functions that are
// needed to build targets that attributes of repository rules refer to.
// These are not available to module extensions, as analyzing targets
// requires that all module extensions have been evaluated.
type repositoryRuleOutputsEnvironment[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	getFileRootDirectoryEnvironment[TReference, TMetadata]
	getProviderFromVisibleConfiguredTargetEnvironment[TReference, TMetadata]
	getSourceFilePropertiesEnvironment[TReference]
	StarlarkValueEncodersObjectGetter[TReference, TMetadata]
	TargetValueGetter[TReference]
}

// repositoryRuleOutputs allows labels contained in the attributes of a
// repository rule (e.g., "build_file" of http_archive()) to refer to
// targets, instead of source files. If such a target has a single
// output, it is accessible at the location at which a source file with
// that label would reside.
//
// Bazel cannot provide this, as it fetches all repos that a build needs
// before executing any actions. For Bonanza these are merely nodes in
// the same graph. Repos that depend on themselves are reported as
// cyclic dependencies.
//
// This is limited to labels contained in attributes, so that the
// targets on which a repo depends are known without evaluating it.
type repositoryRuleOutputs[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	environment repositoryRuleOutputsEnvironment[TReference, TMetadata]
	// Labels contained in attributes, using the path at which a
	// source file with that label resides as the key.
	targets map[string]label.CanonicalLabel
	// Paths of targets that have been converted to paths by the
	// repository rule. Commands may access these.
	addedPaths map[string]*model_starlark.BarePath
}

// newRepositoryRuleOutputs creates a repositoryRuleOutputs for a
// repository rule that is invoked with the provided attributes.
func newRepositoryRuleOutputs[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	thread *eval.Thread,
	e repositoryRuleOutputsEnvironment[TReference, TMetadata],
	attrs map[string]any,
) (*repositoryRuleOutputs[TReference, TMetadata], error) {
	targets := map[string]label.CanonicalLabel{}
	for name, value := range attrs {
		if err := model_starlark.VisitLabels(thread, value.(eval.Value), nil, func(l label.ResolvedLabel) error {
			// Labels referring to repos that don't exist
			// cannot be accessed.
			if canonicalLabel, err := l.AsCanonical(); err == nil {
				targets[canonicalLabel.GetExternalRelativePath().GetUNIXString()] = canonicalLabel
			}
			return nil
		}); err != nil {
			return nil, fmt.Errorf("attribute %#v: %w", name, err)
		}
	}
	return &repositoryRuleOutputs[TReference, TMetadata]{
		environment: e,
		targets:     targets,
		addedPaths:  map[string]*model_starlark.BarePath{},
	}, nil
}

// getTarget returns the target whose output contains the provided path,
// if it were built, and the path of that output.
func (o *repositoryRuleOutputs[TReference, TMetadata]) getTarget(components path.ComponentPath) (label.CanonicalLabel, path.ComponentPath, bool) {
	for i := 2; i <= len(components); i++ {
		if target, ok := o.targets[components[:i].GetUNIXString()]; ok {
			return target, components[:i], true
		}
	}
	return label.CanonicalLabel{}, nil, false
}

// hasTarget returns whether a label refers to a target that may have an
// output. Repository rules may also be provided labels of optional files
// that don't exist. Packages containing these may not exist either.
func (o *repositoryRuleOutputs[TReference, TMetadata]) hasTarget(ctx context.Context, target label.CanonicalLabel) (bool, error) {
	hasPackage := false
	for _, buildFileName := range dotbazel.BuildTargetNames {
		buildFileProperties, err := getSourceFileProperties(ctx, o.environment, target.GetCanonicalPackage().AppendTargetName(buildFileName))
		if err != nil {
			return false, err
		}
		if buildFileProperties.IsSet() {
			hasPackage = true
			break
		}
	}
	if !hasPackage {
		return false, nil
	}

	targetValue := o.environment.GetTargetValue((&model_analysis_pb.Target_KeyBuilder{}).
		SetLabel(target.String()))
	if !targetValue.IsSet() {
		return false, evaluation.ErrMissingDependency
	}
	definition := targetValue.Message.GetDefinition()
	return definition.IsSet() && definition.WhichKind() != model_starlark_pb.Target_Definition_SourceFileTarget_case, nil
}

// maybeLoadOutput ensures that a path inside another repo is present in
// the input root if it is not a source file, but the output of a target
// that is referenced by an attribute of the repository rule. It must be
// called after attempting to load the path from the repo.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeLoadOutput(p *model_starlark.BarePath) error {
	if mrc.outputs == nil {
		return nil
	}
	components := p.GetRelativeTo(mrc.externalPath)
	target, targetPath, ok := mrc.outputs.getTarget(components)
	if !ok {
		return nil
	}
	for _, existingPath := range []path.ComponentPath{components, targetPath} {
		parent, err := mrc.lookupExternalDirectory(existingPath[:len(existingPath)-1])
		if err != nil {
			return err
		}
		if parent != nil {
			if err := parent.maybeLoadContents(mrc.directoryLoadOptions); err != nil {
				return err
			}
			if parent.hasChild(existingPath[len(existingPath)-1]) {
				return nil
			}
		}
	}

	// Prefer source files. These may reside in a directory that is
	// reached through a symbolic link, meaning it is not sufficient
	// to check whether they are present in the input root.
	sourceTree := mrc.environment.GetSourceTreeValue((&model_analysis_pb.SourceTree_KeyBuilder{}).
		SetPath(targetPath.GetUNIXString()))
	if !sourceTree.IsSet() {
		return evaluation.ErrMissingDependency
	}
	r := newStoredDirectoryResolver(
		mrc.context,
		mrc.directoryReaders.DirectoryEntries,
		model_core.Nested(sourceTree, sourceTree.Message.GetRootDirectory()),
	)
	if err := r.resolve(targetPath); err == nil {
		return nil
	} else if !isDanglingSymlinkError(err) {
		return err
	}

	hasTarget, err := mrc.outputs.hasTarget(mrc.context, target)
	if err != nil {
		return err
	}
	if !hasTarget {
		return nil
	}
	if err := mrc.loadOutput(target, targetPath); err != nil {
		if errors.Is(err, evaluation.ErrMissingDependency) {
			return err
		}
		return fmt.Errorf("target %#v: %w", target.String(), err)
	}
	return nil
}

// loadAddedOutputs builds all targets whose paths have been obtained by
// the repository rule. This needs to be done prior to executing
// commands, as it cannot be determined which files are accessed by them.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) loadAddedOutputs() error {
	if mrc.outputs == nil {
		return nil
	}
	missingDependencies := false
	for _, key := range slices.Sorted(maps.Keys(mrc.outputs.addedPaths)) {
		if err := mrc.maybeLoadOutput(mrc.outputs.addedPaths[key]); err != nil {
			if !errors.Is(err, evaluation.ErrMissingDependency) {
				return err
			}
			missingDependencies = true
		}
	}
	if missingDependencies {
		return evaluation.ErrMissingDependency
	}
	return nil
}

// loadOutput builds a target, and places its only output at a given
// path in the external/ directory of the input root.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) loadOutput(target label.CanonicalLabel, targetPath path.ComponentPath) error {
	// Repos don't have a configuration. The target is therefore
	// built using an empty one, meaning that all build settings have
	// their default values. Like for source files that repository
	// rules access, the visibility of the target is not considered.
	e := mrc.outputs.environment
	defaultInfoFields, _, err := getProviderFromVisibleConfiguredTarget(
		e,
		target.GetCanonicalPackage().String(),
		target.String(),
		model_core.NewSimpleMessage[TReference](model_core_pb.DecodableReferenceView{}),
		defaultInfoProviderIdentifier,
	)
	if err != nil {
		return err
	}
	valueReaders, gotValueReaders := getStarlarkValueReaders(e)
	if !gotValueReaders {
		return evaluation.ErrMissingDependency
	}

	files, err := model_starlark.GetStructFieldValue(mrc.context, valueReaders.ListView, defaultInfoFields, "files")
	if err != nil {
		return fmt.Errorf("field \"files\" of DefaultInfo: %w", err)
	}
	depset := files.Message.GetDepset()
	if !depset.IsSet() {
		return errors.New("field \"files\" of DefaultInfo is not a depset")
	}
	var output *fileRootDirectory[TReference]
	var errIter error
	for element := range model_starlark.AllListLeafElementsSkippingDuplicateParents(
		mrc.context,
		valueReaders.ListView,
		model_core.Nested(files, depset.GetElements()),
		map[model_core.Decodable[object.LocalReference]]struct{}{},
		&errIter,
	) {
		if output != nil {
			return errors.New("target has multiple outputs, while repository rules can only access targets having exactly one")
		}
		d, err := getFileRootDirectory(
			mrc.context,
			e,
			mrc.directoryReaders.DirectoryEntries,
			model_core.Nested(element, element.Message.GetFile()),
			model_analysis_pb.DirectoryLayout_INPUT_ROOT,
		)
		if err != nil {
			return err
		}
		output = &d
	}
	if errIter != nil {
		return errIter
	}
	if output == nil {
		return errors.New("target has no outputs, while repository rules can only access targets having exactly one")
	}

	// Extract the output from bazel-out/.
	r := newStoredDirectoryResolver(mrc.context, mrc.directoryReaders.DirectoryEntries, output.contents)
	if err := r.resolve(output.filePath); err != nil {
		return fmt.Errorf("cannot resolve %#v: %w", output.filePath.GetUNIXString(), err)
	}
	directory := &changeTrackingDirectory[TReference, TMetadata]{}
	name := targetPath[len(targetPath)-1]
	if fileProperties, isFile := r.getFile(); isFile {
		f, err := newChangeTrackingFileFromFileProperties[TReference, TMetadata](fileProperties)
		if err != nil {
			return err
		}
		directory.setFileSimple(name, f)
	} else {
		outputDirectory := &changeTrackingDirectory[TReference, TMetadata]{}
		if err := outputDirectory.setContents(r.getCurrentDirectory(), mrc.directoryLoadOptions); err != nil {
			return err
		}
		if err := checkNoEscapingSymlinks(outputDirectory, mrc.directoryLoadOptions, nil, 0); err != nil {
			return err
		}
		directory.setDirectorySimple(name, outputDirectory)
	}

	// Place it among the source files of its package. These are
	// still loaded on demand.
	for i := len(targetPath) - 1; i > 0; i-- {
		var sourceTreePath *path.Trace
		for _, component := range targetPath[:i] {
			sourceTreePath = sourceTreePath.Append(component)
		}
		directory.partialSourceTreePath = sourceTreePath
		parent := &changeTrackingDirectory[TReference, TMetadata]{}
		parent.setDirectorySimple(targetPath[i-1], directory)
		directory = parent
	}
	return mrc.mergeReposRootDirectory(directory)
}

// checkNoEscapingSymlinks returns an error if a directory contains
// symbolic links pointing to locations outside of it. These would no
// longer resolve to the same file if the directory were moved.
func checkNoEscapingSymlinks[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	d *changeTrackingDirectory[TReference, TMetadata],
	loadOptions *changeTrackingDirectoryLoadOptions[TReference],
	dPath *path.Trace,
	maximumEscapementLevels uint32,
) error {
	if d.maximumSymlinkEscapementLevelsAtMost(maximumEscapementLevels) {
		return nil
	}
	if err := d.maybeLoadContents(loadOptions); err != nil {
		return err
	}
	for name, target := range d.symlinks {
		escapementCounter := model_filesystem.NewEscapementCountingScopeWalker()
		if err := path.Resolve(target, escapementCounter); err != nil {
			return fmt.Errorf("failed to resolve symlink %#v: %w", dPath.Append(name).GetUNIXString(), err)
		}
		if levels := escapementCounter.GetLevels(); levels == nil || *levels > maximumEscapementLevels {
			return fmt.Errorf("symlink %#v points to a location outside the output directory", dPath.Append(name).GetUNIXString())
		}
	}
	for name, dChild := range d.directories {
		if err := checkNoEscapingSymlinks(dChild, loadOptions, dPath.Append(name), maximumEscapementLevels+1); err != nil {
			return err
		}
	}
	return nil
}
