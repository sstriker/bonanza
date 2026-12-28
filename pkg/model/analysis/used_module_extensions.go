package analysis

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"bonanza.build/pkg/dotbazel"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"
)

type usedModuleExtension[TMetadata model_core.ReferenceMetadata] struct {
	identifier string
	message    *model_analysis_pb.ModuleExtensionBuilder
	users      map[label.ModuleInstance]*moduleExtensionUser[TMetadata]
	// Users in the order in which they were first encountered.
	// They are only added to the message once their tag classes
	// are known.
	orderedUsers []*moduleExtensionUser[TMetadata]
}

type moduleExtensionUser[TMetadata model_core.ReferenceMetadata] struct {
	message *model_analysis_pb.ModuleExtension_UserBuilder
	// Tags of each tag class, in the order in which they were
	// declared.
	tagClasses map[string][]model_core.PatchedMessage[protorecord.Built[model_analysis_pb.ModuleExtension_TagView], TMetadata]
}

type usedModuleExtensionProxy[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	handler       *usedModuleExtensionExtractingModuleDotBazelHandler[TReference, TMetadata]
	user          *moduleExtensionUser[TMetadata]
	devDependency bool
}

func (p *usedModuleExtensionProxy[TReference, TMetadata]) Tag(thread *eval.Thread, className string, attrs map[string]eval.Value) error {
	fieldsBuilder, err := model_starlark.EncodeStructFields(thread, attrs, p.handler.valueEncodingOptions)
	if err != nil {
		return err
	}
	meu := p.user
	meu.tagClasses[className] = append(
		meu.tagClasses[className],
		model_core.NewPatchedMessage(
			(&model_analysis_pb.ModuleExtension_TagBuilder{}).
				SetIsDevDependency(p.devDependency).
				SetAttrs(fieldsBuilder.Message.Build()).Build(),
			fieldsBuilder.Patcher,
		),
	)
	return nil
}

func (usedModuleExtensionProxy[TReference, TMetadata]) UseRepo(repos map[label.ApparentRepo]label.ApparentRepo) error {
	return nil
}

// OverrideRepo is called when override_repo() is invoked. Overrides do
// not affect how module extensions are invoked. They are applied by
// ComputeModuleExtensionRepoOverridesValue() instead.
func (usedModuleExtensionProxy[TReference, TMetadata]) OverrideRepo(repos map[label.ApparentRepo]label.ApparentRepo) error {
	return nil
}

// InjectRepo is called when inject_repo() is invoked. Similar to
// OverrideRepo(), this has no effect on how module extensions are
// invoked.
func (usedModuleExtensionProxy[TReference, TMetadata]) InjectRepo(repos map[label.ApparentRepo]label.ApparentRepo) error {
	return nil
}

type usedModuleExtensionExtractingModuleDotBazelHandler[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	labelResolver         label.Resolver
	moduleInstance        label.ModuleInstance
	isRoot                bool
	ignoreDevDependencies bool
	usedModuleExtensions  map[label.ModuleExtension]*usedModuleExtension[TMetadata]
	valueEncodingOptions  *model_starlark.ValueEncodingOptions[TReference, TMetadata]
}

func (usedModuleExtensionExtractingModuleDotBazelHandler[TReference, TMetadata]) BazelDep(name label.Module, version *label.ModuleVersion, repoName *label.ApparentRepo, devDependency bool) error {
	return nil
}

func (usedModuleExtensionExtractingModuleDotBazelHandler[TReference, TMetadata]) FlagAlias(name string, starlarkFlag label.ApparentLabel) error {
	return nil
}

func (usedModuleExtensionExtractingModuleDotBazelHandler[TReference, TMetadata]) Module(name label.Module, repoName label.ApparentRepo, bazelCompatibility []string) error {
	return nil
}

func (usedModuleExtensionExtractingModuleDotBazelHandler[TReference, TMetadata]) RegisterExecutionPlatforms(platformTargetPatterns []label.ApparentTargetPattern, devDependency bool) error {
	return nil
}

func (usedModuleExtensionExtractingModuleDotBazelHandler[TReference, TMetadata]) RegisterToolchains(toolchainTargetPatterns []label.ApparentTargetPattern, devDependency bool) error {
	return nil
}

func (h *usedModuleExtensionExtractingModuleDotBazelHandler[TReference, TMetadata]) UseExtension(extensionBzlFile label.ApparentLabel, extensionName label.StarlarkIdentifier, devDependency, isolate bool) (dotbazel.ModuleExtensionProxy, error) {
	if devDependency && h.ignoreDevDependencies {
		return dotbazel.NullModuleExtensionProxy, nil
	}

	// Look up the module extension properties, so that we obtain
	// the canonical identifier of the Starlark module_extension
	// declaration.
	canonicalExtensionBzlFile, err := label.Canonicalize(h.labelResolver, h.moduleInstance.GetBareCanonicalRepo(), extensionBzlFile)
	if err != nil {
		return nil, err
	}
	moduleExtensionIdentifier := canonicalExtensionBzlFile.AppendStarlarkIdentifier(extensionName)
	moduleExtensionName := moduleExtensionIdentifier.ToModuleExtension()
	moduleExtensionIdentifierStr := moduleExtensionIdentifier.String()

	ume, ok := h.usedModuleExtensions[moduleExtensionName]
	if ok {
		// Safety belt: module extension names contain a hash
		// of the .bzl file in which they are declared. Prevent
		// collisions of this hash from causing multiple module
		// extensions to declare repos with the same name.
		if moduleExtensionIdentifierStr != ume.identifier {
			return nil, fmt.Errorf(
				"module extension declarations %#v and %#v have colliding names, meaning they would both declare repos with prefix %#v",
				moduleExtensionIdentifierStr,
				ume.identifier,
				moduleExtensionName.String(),
			)
		}
	} else {
		ume = &usedModuleExtension[TMetadata]{
			identifier: moduleExtensionIdentifierStr,
			message:    (&model_analysis_pb.ModuleExtensionBuilder{}).SetIdentifier(moduleExtensionIdentifierStr),
			users:      map[label.ModuleInstance]*moduleExtensionUser[TMetadata]{},
		}
		h.usedModuleExtensions[moduleExtensionName] = ume
	}
	if h.isRoot && !devDependency {
		ume.message.SetRootModuleHasNonDevDependency(true)
	}

	meu, ok := ume.users[h.moduleInstance]
	if !ok {
		meu = &moduleExtensionUser[TMetadata]{
			message: (&model_analysis_pb.ModuleExtension_UserBuilder{}).
				SetModuleInstance(h.moduleInstance.String()).
				SetIsRoot(h.isRoot),
			tagClasses: map[string][]model_core.PatchedMessage[protorecord.Built[model_analysis_pb.ModuleExtension_TagView], TMetadata]{},
		}
		ume.users[h.moduleInstance] = meu
		ume.orderedUsers = append(ume.orderedUsers, meu)
	}

	return &usedModuleExtensionProxy[TReference, TMetadata]{
		handler:       h,
		user:          meu,
		devDependency: devDependency,
	}, nil
}

func (usedModuleExtensionExtractingModuleDotBazelHandler[TReference, TMetadata]) UseRepoRule(repoRuleBzlFile label.ApparentLabel, repoRuleName label.StarlarkIdentifier) (dotbazel.RepoRuleProxy, error) {
	return func(thread *eval.Thread, name label.ApparentRepo, devDependency bool, attrs map[string]eval.Value) error {
		return nil
	}, nil
}

func (c *baseComputer[TReference, TMetadata]) ComputeUsedModuleExtensionsValue(ctx context.Context, key model_analysis_pb.UsedModuleExtensions_KeyView, e UsedModuleExtensionsEnvironment[TReference, TMetadata]) (PatchedUsedModuleExtensionsValue[TMetadata], error) {
	analysisEncoders, gotAnalysisEncoders := getAnalysisEncoders(e)
	starlarkValueEncoders, gotStarlarkValueEncoders := getStarlarkValueEncoders(e)

	if !gotAnalysisEncoders || !gotStarlarkValueEncoders {
		return PatchedUsedModuleExtensionsValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	valueEncodingOptionsFactory, err := c.newValueEncodingOptionsFactory(e, starlarkValueEncoders)
	if err != nil {
		return PatchedUsedModuleExtensionsValue[TMetadata]{}, err
	}

	labelResolver := newLabelResolver(e)
	usedModuleExtensions := map[label.ModuleExtension]*usedModuleExtension[TMetadata]{}
	// Tags hold the references to objects containing their attrs
	// until they are added to the value. These need to be
	// discarded if evaluation fails.
	defer func() {
		for _, ume := range usedModuleExtensions {
			for _, meu := range ume.orderedUsers {
				for _, tags := range meu.tagClasses {
					for _, tag := range tags {
						tag.Discard()
					}
				}
			}
		}
	}()
	isRoot := true
	if err := c.visitModuleDotBazelFilesBreadthFirst(ctx, e, func(moduleInstance label.ModuleInstance, ignoreDevDependencies bool) dotbazel.ChildHandler {
		h := &usedModuleExtensionExtractingModuleDotBazelHandler[TReference, TMetadata]{
			labelResolver:         labelResolver,
			moduleInstance:        moduleInstance,
			isRoot:                isRoot,
			ignoreDevDependencies: ignoreDevDependencies,
			usedModuleExtensions:  usedModuleExtensions,
			valueEncodingOptions:  valueEncodingOptionsFactory.newValueEncodingOptions(ctx, nil),
		}
		isRoot = false
		return h
	}); err != nil {
		return PatchedUsedModuleExtensionsValue[TMetadata]{}, err
	}

	// Store all module extensions in a B-tree sorted by name, as
	// many module extensions may be used.
	treeBuilder := btree.NewBuilder(
		ctx,
		c.btreeOptions(e),
		analysisEncoders.Creators.UsedModuleExtensionsModuleExtension,
		btree.Summarizer[model_analysis_pb.ModuleExtensionView, model_analysis_pb.ModuleExtensionListSummaryView, label.ModuleExtension](moduleExtensionListSummarizer{}),
	)
	defer treeBuilder.Discard()
	for _, name := range slices.SortedFunc(
		maps.Keys(usedModuleExtensions),
		func(a, b label.ModuleExtension) int { return strings.Compare(a.String(), b.String()) },
	) {
		// Sort and populate tag classes of each module
		// extension user, and add the users to the module
		// extension.
		ume := usedModuleExtensions[name]
		if err := treeBuilder.PushLeaf(
			model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) protorecord.Built[model_analysis_pb.ModuleExtensionView] {
				users := make([]protorecord.Built[model_analysis_pb.ModuleExtension_UserView], 0, len(ume.orderedUsers))
				for _, meu := range ume.orderedUsers {
					tagClasses := make([]protorecord.Built[model_analysis_pb.ModuleExtension_TagClassView], 0, len(meu.tagClasses))
					for _, tagClassName := range slices.Sorted(maps.Keys(meu.tagClasses)) {
						tags := make([]protorecord.Built[model_analysis_pb.ModuleExtension_TagView], 0, len(meu.tagClasses[tagClassName]))
						for _, tag := range meu.tagClasses[tagClassName] {
							tags = append(tags, tag.Merge(patcher))
						}
						tagClasses = append(tagClasses, (&model_analysis_pb.ModuleExtension_TagClassBuilder{}).
							SetName(tagClassName).
							SetTags(protorecord.BuildRepeatedMessage(tags...)).
							Build())
					}
					users = append(users, meu.message.SetTagClasses(protorecord.BuildRepeatedMessage(tagClasses...)).Build())
				}
				return ume.message.SetUsers(protorecord.BuildRepeatedMessage(users...)).Build()
			}),
			name,
		); err != nil {
			return PatchedUsedModuleExtensionsValue[TMetadata]{}, err
		}
	}
	moduleExtensionsList, err := treeBuilder.FinalizeList()
	if err != nil {
		return PatchedUsedModuleExtensionsValue[TMetadata]{}, err
	}

	return model_core.NewPatchedMessage(
		(&model_analysis_pb.UsedModuleExtensions_ValueBuilder{}).SetModuleExtensions(btree.BuildAll(moduleExtensionsList.Message)),
		moduleExtensionsList.Patcher,
	), nil
}

// moduleExtensionListSummarizer is the summarizer of B-trees of type
// UsedModuleExtensions.Value.ModuleExtensionNode, whose parent nodes
// hold the name of the first module extension contained in them.
//
// The name of a module extension is not stored in its leaf. It is
// derived from the canonical Starlark identifier of the
// module_extension() object, which may fail.
type moduleExtensionListSummarizer struct{}

var _ btree.Summarizer[model_analysis_pb.ModuleExtensionView, model_analysis_pb.ModuleExtensionListSummaryView, label.ModuleExtension] = moduleExtensionListSummarizer{}

func (moduleExtensionListSummarizer) Combine(children []label.ModuleExtension) (label.ModuleExtension, error) {
	return children[0], nil
}

func (moduleExtensionListSummarizer) Build(firstModuleExtension label.ModuleExtension) protorecord.Built[model_analysis_pb.ModuleExtensionListSummaryView] {
	return (&model_analysis_pb.ModuleExtensionListSummaryBuilder{}).
		SetFirstModuleExtension(firstModuleExtension.String()).
		Build()
}

func (moduleExtensionListSummarizer) LeafFromView(leaf model_analysis_pb.ModuleExtensionView) (label.ModuleExtension, error) {
	identifier, err := label.NewCanonicalStarlarkIdentifier(leaf.GetIdentifier())
	if err != nil {
		return label.ModuleExtension{}, fmt.Errorf("invalid module extension Starlark identifier %#v: %w", leaf.GetIdentifier(), err)
	}
	return identifier.ToModuleExtension(), nil
}

func (moduleExtensionListSummarizer) ParentFromView(summary model_analysis_pb.ModuleExtensionListSummaryView) (label.ModuleExtension, error) {
	firstModuleExtension, err := label.NewModuleExtension(summary.GetFirstModuleExtension())
	if err != nil {
		return label.ModuleExtension{}, fmt.Errorf("invalid module extension %#v: %w", summary.GetFirstModuleExtension(), err)
	}
	return firstModuleExtension, nil
}

// UsedModuleExtensionsEnvironmentForTesting is used to generate mocks
// for testing ComputeUsedModuleExtensionsValue().
type UsedModuleExtensionsEnvironmentForTesting UsedModuleExtensionsEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
