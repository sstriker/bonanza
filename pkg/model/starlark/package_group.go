package starlark

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	pg_label "bonanza.build/pkg/label"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/core/spill"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
)

var (
	// visibilityPackageTargetName is the target name that is used
	// in "visibility" labels to refer to all targets within a
	// single package (e.g., "//foo:__pkg__").
	visibilityPackageTargetName = util.Must(pg_label.NewTargetName("__pkg__"))
	// visibilitySubpackagesTargetName is the target name that is
	// used in "visibility" labels to refer to all targets within a
	// package and all of its subpackages (e.g.,
	// "//foo:__subpackages__").
	visibilitySubpackagesTargetName = util.Must(pg_label.NewTargetName("__subpackages__"))
)

// packageGroupNode is a simplified representation of the
// PackageGroup.Package and PackageGroup.Subpackages messages. It is
// used to construct new trees contained in PackageGroup.
type packageGroupNode struct {
	includePackage     bool
	includeSubpackages bool
	subpackages        map[string]*packageGroupNode
}

func (n *packageGroupNode) getOrCreate(name string) *packageGroupNode {
	if n.includeSubpackages {
		panic("attempted to look up node under node that already includes all children")
	}
	nSub, ok := n.subpackages[name]
	if !ok {
		nSub = &packageGroupNode{
			subpackages: map[string]*packageGroupNode{},
		}
		n.subpackages[name] = nSub
	}
	return nSub
}

// lookupPackage looks up the node that corresponds to a given canonical
// package name.
func (n *packageGroupNode) lookupPackage(canonicalPackage pg_label.CanonicalPackage) *packageGroupNode {
	nWalk := n.getOrCreate(canonicalPackage.GetCanonicalRepo().String())
	packagePath := canonicalPackage.GetPackagePath()
	for {
		if nWalk.includeSubpackages {
			return nil
		}
		if packagePath == "" {
			return nWalk
		}
		if split := strings.IndexByte(packagePath, '/'); split < 0 {
			nWalk = nWalk.getOrCreate(packagePath)
			packagePath = ""
		} else {
			nWalk = nWalk.getOrCreate(packagePath[:split])
			packagePath = packagePath[split+1:]
		}
	}
}

// packageGroupPackageNodeSummarizer is the summarizer of B-trees of
// type PackageGroup.PackageNode, whose parent nodes hold the component
// of the first package contained in them.
var packageGroupPackageNodeSummarizer = btree.FirstKeySummarizer[model_starlark_pb.PackageGroup_PackageView, model_starlark_pb.PackageGroupPackageNodeSummaryView, string]{
	LeafKey:   model_starlark_pb.PackageGroup_PackageView.GetComponent,
	ParentKey: model_starlark_pb.PackageGroupPackageNodeSummaryView.GetFirstComponent,
	BuildKey: func(firstComponent string) protorecord.Built[model_starlark_pb.PackageGroupPackageNodeSummaryView] {
		return (&model_starlark_pb.PackageGroupPackageNodeSummaryBuilder{}).SetFirstComponent(firstComponent).Build()
	},
}

// newPackageGroupBTreeOptions returns the options that are needed to
// construct the trees of package groups.
func newPackageGroupBTreeOptions[TMetadata model_core.ReferenceMetadata](chunkingParameters chunking.Parameters, objectCapturer model_core.CreatedObjectCapturer[TMetadata]) btree.Options[TMetadata] {
	return btree.Options[TMetadata]{
		Capturer:           objectCapturer,
		ChunkingParameters: chunkingParameters,
	}
}

// packageGroupNodeToBuilder converts the data contained in a tree of
// packageGroupNode to its builder counterpart. The overrides of each
// level are stored in a B-tree, whose root is spilled into a separate
// object if the level is large.
func packageGroupNodeToBuilder[TMetadata model_core.ReferenceMetadata](ctx context.Context, n *packageGroupNode, options btree.Options[TMetadata], creators *ValueCreators[TMetadata]) (model_core.PatchedMessage[*model_starlark_pb.PackageGroup_SubpackagesBuilder, TMetadata], error) {
	subpackages := model_core.NewSimplePatchedMessage[TMetadata](
		(&model_starlark_pb.PackageGroup_SubpackagesBuilder{}).SetIncludeSubpackages(n.includeSubpackages),
	)
	if len(n.subpackages) == 0 {
		return subpackages, nil
	}

	overridesBuilder := btree.NewBuilder(
		ctx,
		options,
		creators.PackageGroupPackage,
		btree.Summarizer[model_starlark_pb.PackageGroup_PackageView, model_starlark_pb.PackageGroupPackageNodeSummaryView, string](packageGroupPackageNodeSummarizer),
	)
	defer overridesBuilder.Discard()
	for _, component := range slices.Sorted(maps.Keys(n.subpackages)) {
		nChild := n.subpackages[component]
		childSubpackages, err := packageGroupNodeToBuilder(ctx, nChild, options, creators)
		if err != nil {
			return model_core.PatchedMessage[*model_starlark_pb.PackageGroup_SubpackagesBuilder, TMetadata]{}, err
		}
		if err := overridesBuilder.PushLeaf(
			model_core.NewPatchedMessage(
				(&model_starlark_pb.PackageGroup_PackageBuilder{}).
					SetComponent(component).
					SetIncludePackage(nChild.includePackage).
					SetSubpackages(childSubpackages.Message.Build()).
					Build(),
				childSubpackages.Patcher,
			),
			component,
		); err != nil {
			return model_core.PatchedMessage[*model_starlark_pb.PackageGroup_SubpackagesBuilder, TMetadata]{}, err
		}
	}
	overrides, err := overridesBuilder.FinalizeList()
	if err != nil {
		return model_core.PatchedMessage[*model_starlark_pb.PackageGroup_SubpackagesBuilder, TMetadata]{}, err
	}

	return spill.Build(
		ctx,
		spill.Options[TMetadata]{
			Capturer:         options.Capturer,
			MinimumSizeBytes: options.ChunkingParameters.GetMinimumSizeBytes(),
		},
		creators.PackageGroupSubpackages,
		subpackages,
		spill.NewListField(
			(*model_starlark_pb.PackageGroup_SubpackagesBuilder).SetOverrides,
			model_core.NewPatchedMessage(btree.BuildAll(overrides.Message), overrides.Patcher),
		),
	)
}

// NewPackageGroupFromVisibility generates a PackageGroup message based
// on a sequence of "visibility" labels provided to repo(), package(),
// or rule targets. Labels //visibility:private and //visibility:public
// are not supported, as these don't refer to actual targets.
func NewPackageGroupFromVisibility[TMetadata model_core.ReferenceMetadata](ctx context.Context, visibility []pg_label.CanonicalLabel, creators *ValueCreators[TMetadata], chunkingParameters chunking.Parameters, objectCapturer model_core.CreatedObjectCapturer[TMetadata]) (model_core.PatchedMessage[*model_starlark_pb.PackageGroupBuilder, TMetadata], error) {
	tree := packageGroupNode{
		subpackages: map[string]*packageGroupNode{},
	}
	var includePackageGroups []string

	for _, canonicalLabel := range visibility {
		canonicalPackage := canonicalLabel.GetCanonicalPackage()
		targetName := canonicalLabel.GetTargetName()
		switch targetName {
		case visibilityPackageTargetName:
			// Include a single package.
			if n := tree.lookupPackage(canonicalPackage); n != nil {
				n.includePackage = true
			}
		case visibilitySubpackagesTargetName:
			// Include a package and all of its children.
			if n := tree.lookupPackage(canonicalPackage); n != nil {
				*n = packageGroupNode{
					includePackage:     true,
					includeSubpackages: true,
				}
			}
		default:
			// Reference to another package group that
			// should be merged into this set of packages.
			includePackageGroups = append(includePackageGroups, canonicalLabel.String())
		}
	}

	treeBuilder, err := packageGroupNodeToBuilder(ctx, &tree, newPackageGroupBTreeOptions(chunkingParameters, objectCapturer), creators)
	if err != nil {
		return model_core.PatchedMessage[*model_starlark_pb.PackageGroupBuilder, TMetadata]{}, err
	}

	sort.Strings(includePackageGroups)
	return model_core.NewPatchedMessage(
		(&model_starlark_pb.PackageGroupBuilder{}).SetTree(treeBuilder.Message.Build()).SetIncludePackageGroups(protorecord.BuildRepeatedString(slices.Compact(includePackageGroups)...)),
		treeBuilder.Patcher,
	), nil
}

// LookupPackageGroupPackage looks up the package with a given
// component in a level of the tree of a package group. If no such
// package exists, a message that is not set is returned.
func LookupPackageGroupPackage[TReference any](
	ctx context.Context,
	readers *ValueReaders[TReference],
	subpackages model_core.Message[model_starlark_pb.PackageGroup_SubpackagesView, TReference],
	component string,
) (model_core.Message[model_starlark_pb.PackageGroup_PackageView, TReference], error) {
	overrides, err := spill.GetList(ctx, readers.PackageGroupSubpackages, subpackages, model_starlark_pb.PackageGroup_SubpackagesView.GetOverrides)
	if err != nil {
		return model_core.Message[model_starlark_pb.PackageGroup_PackageView, TReference]{}, fmt.Errorf("failed to load overrides: %w", err)
	}
	return btree.Find(
		ctx,
		readers.PackageGroupPackage,
		overrides,
		packageGroupPackageNodeSummarizer,
		func(leaf model_starlark_pb.PackageGroup_PackageView) int {
			return strings.Compare(component, leaf.GetComponent())
		},
		func(firstComponent string) int {
			return strings.Compare(component, firstComponent)
		},
	)
}

// decodePackageGroupNode converts a tree of packages stored in a
// PackageGroup message back to a tree of packageGroupNode, so that it
// can be modified.
func decodePackageGroupNode[TReference any](
	ctx context.Context,
	readers *ValueReaders[TReference],
	subpackages model_core.Message[model_starlark_pb.PackageGroup_SubpackagesView, TReference],
	includePackage bool,
) (*packageGroupNode, error) {
	n := &packageGroupNode{
		includePackage:     includePackage,
		includeSubpackages: subpackages.Message.GetIncludeSubpackages(),
		subpackages:        map[string]*packageGroupNode{},
	}

	overrides, err := spill.GetList(ctx, readers.PackageGroupSubpackages, subpackages, model_starlark_pb.PackageGroup_SubpackagesView.GetOverrides)
	if err != nil {
		return nil, fmt.Errorf("failed to load overrides: %w", err)
	}
	var errIter error
	for p := range btree.AllLeaves(ctx, readers.PackageGroupPackage, overrides, &errIter) {
		child, err := decodePackageGroupNode(ctx, readers, model_core.Nested(p, p.Message.GetSubpackages()), p.Message.GetIncludePackage())
		if err != nil {
			return nil, fmt.Errorf("package %#v: %w", p.Message.GetComponent(), err)
		}
		n.subpackages[p.Message.GetComponent()] = child
	}
	if errIter != nil {
		return nil, errIter
	}
	return n, nil
}

// GetTargetVisibility returns the package group that controls which
// packages may reference a target, as stored in the target's
// definition. Aliases and label settings are not followed, meaning
// that the visibility of the target itself is returned.
//
// False is returned for package groups, as they don't have a
// visibility of their own. False is also returned for predeclared
// output files, as their visibility is controlled by the rule target
// that owns them, which the caller needs to look up separately.
func GetTargetVisibility[TReference any](definition model_core.Message[model_starlark_pb.Target_DefinitionView, TReference]) (model_core.Message[model_starlark_pb.PackageGroupView, TReference], bool, error) {
	switch definition.Message.WhichKind() {
	case model_starlark_pb.Target_Definition_Alias_case:
		return model_core.Nested(definition, definition.Message.GetAlias().GetVisibility()), true, nil
	case model_starlark_pb.Target_Definition_LabelSetting_case:
		return model_core.Nested(definition, definition.Message.GetLabelSetting().GetVisibility()), true, nil
	case model_starlark_pb.Target_Definition_PackageGroup_case,
		model_starlark_pb.Target_Definition_PredeclaredOutputFileTarget_case:
		return model_core.Message[model_starlark_pb.PackageGroupView, TReference]{}, false, nil
	case model_starlark_pb.Target_Definition_RuleTarget_case:
		inheritableAttrs := definition.Message.GetRuleTarget().GetInheritableAttrs()
		if !inheritableAttrs.IsSet() {
			return model_core.Message[model_starlark_pb.PackageGroupView, TReference]{}, false, errors.New("rule target has no inheritable attrs")
		}
		return model_core.Nested(definition, inheritableAttrs.GetVisibility()), true, nil
	case model_starlark_pb.Target_Definition_SourceFileTarget_case:
		return model_core.Nested(definition, definition.Message.GetSourceFileTarget().GetVisibility()), true, nil
	case model_starlark_pb.Target_Definition_TestSuite_case:
		return model_core.Nested(definition, definition.Message.GetTestSuite().GetVisibility()), true, nil
	default:
		return model_core.Message[model_starlark_pb.PackageGroupView, TReference]{}, false, errors.New("invalid target type")
	}
}

// GetPackageGroupVisibilityLabels returns a sequence of "visibility"
// labels that denotes the same set of packages as a PackageGroup
// message. It is the inverse of NewPackageGroupFromVisibility(), except
// that the labels are normalized: they are sorted, and labels that are
// subsumed by others are omitted.
//
// Like in Bazel, //visibility:public and //visibility:private are
// returned without a repo, as they have the same meaning in every
// repo. All other labels are canonical.
func GetPackageGroupVisibilityLabels[TReference any](
	ctx context.Context,
	readers *ValueReaders[TReference],
	packageGroup model_core.Message[model_starlark_pb.PackageGroupView, TReference],
) ([]pg_label.AbsoluteLabel, error) {
	tree, err := decodePackageGroupNode(ctx, readers, model_core.Nested(packageGroup, packageGroup.Message.GetTree()), false)
	if err != nil {
		return nil, err
	}
	if tree.includeSubpackages {
		return []pg_label.AbsoluteLabel{visibilityPublicLabel}, nil
	}

	var labels []pg_label.AbsoluteLabel
	for _, repo := range slices.Sorted(maps.Keys(tree.subpackages)) {
		canonicalRepo, err := pg_label.NewCanonicalRepo(repo)
		if err != nil {
			return nil, fmt.Errorf("invalid canonical repo %#v: %w", repo, err)
		}
		labels, err = appendPackageGroupNodeVisibilityLabels(labels, canonicalRepo.GetRootPackage(), tree.subpackages[repo])
		if err != nil {
			return nil, err
		}
	}
	for includePackageGroup := range packageGroup.Message.GetIncludePackageGroups().Values() {
		canonicalLabel, err := pg_label.NewCanonicalLabel(includePackageGroup)
		if err != nil {
			return nil, fmt.Errorf("invalid package group label %#v: %w", includePackageGroup, err)
		}
		labels = append(labels, canonicalLabel.AsAbsolute())
	}
	if len(labels) == 0 {
		return []pg_label.AbsoluteLabel{visibilityPrivateLabel}, nil
	}
	return labels, nil
}

var (
	visibilityPublicLabel  = pg_label.MustNewAbsoluteLabel("//visibility:public")
	visibilityPrivateLabel = pg_label.MustNewAbsoluteLabel("//visibility:private")
)

// appendPackageGroupNodeVisibilityLabels appends "visibility" labels
// for a node in the tree of a package group, and all of its children.
func appendPackageGroupNodeVisibilityLabels(labels []pg_label.AbsoluteLabel, canonicalPackage pg_label.CanonicalPackage, n *packageGroupNode) ([]pg_label.AbsoluteLabel, error) {
	if n.includeSubpackages {
		// Package groups created from "visibility" labels can
		// only include all subpackages through __subpackages__,
		// which also includes the package itself.
		return append(labels, canonicalPackage.AppendTargetName(visibilitySubpackagesTargetName).AsAbsolute()), nil
	}
	if n.includePackage {
		labels = append(labels, canonicalPackage.AppendTargetName(visibilityPackageTargetName).AsAbsolute())
	}
	for _, component := range slices.Sorted(maps.Keys(n.subpackages)) {
		childPackage, err := canonicalPackage.AppendPackagePath(component)
		if err != nil {
			return nil, fmt.Errorf("invalid package name component %#v: %w", component, err)
		}
		labels, err = appendPackageGroupNodeVisibilityLabels(labels, childPackage, n.subpackages[component])
		if err != nil {
			return nil, err
		}
	}
	return labels, nil
}

// AddPackageToPackageGroup returns a copy of a PackageGroup message to
// which a single package has been added. If the package is already
// part of the package group, the original message is returned. Package
// groups that are not set are treated as being empty.
func AddPackageToPackageGroup[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	readers *ValueReaders[TReference],
	packageGroup model_core.Message[model_starlark_pb.PackageGroupView, TReference],
	canonicalPackage pg_label.CanonicalPackage,
	creators *ValueCreators[TMetadata],
	chunkingParameters chunking.Parameters,
	objectCapturer model_core.ObjectCapturer[TReference, TMetadata],
) (model_core.PatchedMessage[protorecord.Built[model_starlark_pb.PackageGroupView], TMetadata], error) {
	tree, err := decodePackageGroupNode(ctx, readers, model_core.Nested(packageGroup, packageGroup.Message.GetTree()), false)
	if err != nil {
		return model_core.PatchedMessage[protorecord.Built[model_starlark_pb.PackageGroupView], TMetadata]{}, err
	}
	if tree.includeSubpackages {
		// Package group is public.
		return model_core.Patch(objectCapturer, packageGroup), nil
	}
	n := tree.lookupPackage(canonicalPackage)
	if n == nil || n.includePackage {
		// Package is already part of the package group.
		return model_core.Patch(objectCapturer, packageGroup), nil
	}
	n.includePackage = true

	treeBuilder, err := packageGroupNodeToBuilder(ctx, tree, newPackageGroupBTreeOptions[TMetadata](chunkingParameters, objectCapturer), creators)
	if err != nil {
		return model_core.PatchedMessage[protorecord.Built[model_starlark_pb.PackageGroupView], TMetadata]{}, err
	}
	return model_core.NewPatchedMessage(
		(&model_starlark_pb.PackageGroupBuilder{}).
			SetTree(treeBuilder.Message.Build()).
			SetIncludePackageGroups(model_core.Patch(objectCapturer, model_core.Nested(packageGroup, packageGroup.Message.GetIncludePackageGroups())).Merge(treeBuilder.Patcher)).Build(),
		treeBuilder.Patcher,
	), nil
}

// ObjectManagerForTesting is used to generate mocks for
// NewPackageGroupFromVisibility()'s unit tests.
type ObjectManagerForTesting = model_core.ObjectManager[object.LocalReference, model_core.CreatedObjectTree]
