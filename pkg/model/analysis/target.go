package analysis

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
)

func (*baseComputer[TReference, TMetadata]) lookupTargetDefinitionInTargetList(ctx context.Context, analysisReaders *Readers[TReference], targetList model_core.Message[protorecord.RepeatedMessage[model_analysis_pb.TargetListView], TReference], targetName label.TargetName) (model_core.Message[model_starlark_pb.Target_DefinitionView, TReference], error) {
	targetNameStr := targetName.String()
	target, err := btree.Find(
		ctx,
		analysisReaders.PackageValueTarget,
		targetList,
		targetListSummarizer{},
		func(target model_starlark_pb.TargetView) int {
			return strings.Compare(targetNameStr, target.GetName())
		},
		func(summary targetListSummary) int {
			return strings.Compare(targetNameStr, summary.firstName)
		},
	)
	if err != nil {
		return model_core.Message[model_starlark_pb.Target_DefinitionView, TReference]{}, err
	}
	if !target.IsSet() {
		return model_core.Message[model_starlark_pb.Target_DefinitionView, TReference]{}, nil
	}

	definition := target.Message.GetDefinition()
	if !definition.IsSet() {
		return model_core.Message[model_starlark_pb.Target_DefinitionView, TReference]{}, errors.New("target does not have a definition")
	}
	return model_core.Nested(target, definition), nil
}

// findMacroInstanceContainingTarget returns the name suffix of the
// macro instance whose namespace may contain a target that is not
// declared by a package or macro instance itself. The name suffix of
// the target is its name, without the name of the macro instance
// whose value of Package is provided. The name suffix of the macro
// instance is a prefix of it, and is returned as a slice of it. If no
// macro instance's namespace contains the target, the target does not
// exist and false is returned.
//
// Callers of macros may declare targets in the namespace of the
// macro instance. The macro instance may then not declare targets
// having the same name. This means that the macro instance only
// needs to be expanded if the caller does not declare the target.
//
// The namespaces of the macro expansion contexts yielded by a package
// or macro instance are disjoint and contiguous. The only macro
// instance whose namespace may contain the target's name is therefore
// the one whose name suffix precedes it.
func findMacroInstanceContainingTarget[TReference any](ctx context.Context, analysisReaders *Readers[TReference], packageValue model_core.Message[model_analysis_pb.Package_ValueView, TReference], targetNameSuffix string) (string, bool, error) {
	var precedingNameSuffix string
	hasPrecedingNameSuffix := false
	if _, err := btree.Find(
		ctx,
		analysisReaders.MacroExpansionContextEntry,
		model_core.Nested(packageValue, packageValue.Message.GetMacroExpansionContexts()),
		model_starlark.MacroExpansionContextListSummarizer,
		func(leaf model_starlark_pb.MacroExpansionContextView) int {
			leafNameSuffix := leaf.GetNameSuffix()
			r := model_starlark.CompareMacroInstanceNames(targetNameSuffix, leafNameSuffix)
			if r >= 0 {
				precedingNameSuffix = leafNameSuffix
				hasPrecedingNameSuffix = true
			}
			return r
		},
		func(firstKey string) int {
			return model_starlark.CompareMacroInstanceNames(targetNameSuffix, firstKey)
		},
	); err != nil {
		return "", false, err
	}
	if !hasPrecedingNameSuffix || !model_starlark.IsValidMacroDeclarationName(precedingNameSuffix, targetNameSuffix) {
		return "", false, nil
	}
	return targetNameSuffix[:len(precedingNameSuffix)], true, nil
}

// walkMacroInstancesToTarget visits the top level of a target's
// package, followed by the macro instances along the path to the
// target, as described by findMacroInstanceContainingTarget(), until
// visitLevel reports that it found the target. visitLevel is called
// with the name of the macro instance, which is empty for the top
// level of the package, and gains one name suffix per level. Unless it
// found the target, it returns the value of Package of that macro
// instance, so that the walk can continue. If no macro instance along
// the path may contain the target, the target does not exist, and nil
// is returned.
func walkMacroInstancesToTarget[TReference any](ctx context.Context, analysisReaders *Readers[TReference], targetName label.TargetName, visitLevel func(macroInstanceName []string) (model_core.Message[model_analysis_pb.Package_ValueView, TReference], bool, error)) error {
	targetNameStr := targetName.String()
	var macroInstanceName []string
	macroInstanceNameLength := 0
	for {
		packageValue, found, err := visitLevel(macroInstanceName)
		if err != nil || found {
			return err
		}
		nameSuffix, ok, err := findMacroInstanceContainingTarget(ctx, analysisReaders, packageValue, targetNameStr[macroInstanceNameLength:])
		if err != nil || !ok {
			return err
		}
		macroInstanceName = append(macroInstanceName, nameSuffix)
		macroInstanceNameLength += len(nameSuffix)
	}
}

// lookupTargetDefinitionInPackage obtains the definition of a target
// from the values of Package of the target's package, only expanding
// the macro instances along the path to the target. If the target does
// not exist, a message that is not set is returned.
func (c *baseComputer[TReference, TMetadata]) lookupTargetDefinitionInPackage(ctx context.Context, e PackageValueGetter[TReference], analysisReaders *Readers[TReference], targetLabel label.CanonicalLabel) (model_core.Message[model_starlark_pb.Target_DefinitionView, TReference], error) {
	canonicalPackage := targetLabel.GetCanonicalPackage().String()
	targetName := targetLabel.GetTargetName()
	var definition model_core.Message[model_starlark_pb.Target_DefinitionView, TReference]
	err := walkMacroInstancesToTarget(ctx, analysisReaders, targetName, func(macroInstanceName []string) (model_core.Message[model_analysis_pb.Package_ValueView, TReference], bool, error) {
		packageValue := e.GetPackageValue((&model_analysis_pb.Package_KeyBuilder{}).
			SetLabel(canonicalPackage).
			SetMacroInstanceName(protorecord.BuildRepeatedString(macroInstanceName...)))
		if !packageValue.IsSet() {
			return model_core.Message[model_analysis_pb.Package_ValueView, TReference]{}, false, evaluation.ErrMissingDependency
		}
		var err error
		definition, err = c.lookupTargetDefinitionInTargetList(ctx, analysisReaders, model_core.Nested(packageValue, packageValue.Message.GetTargets()), targetName)
		return packageValue, definition.IsSet(), err
	})
	return definition, err
}

func (c *baseComputer[TReference, TMetadata]) ComputeTargetValue(ctx context.Context, key model_analysis_pb.Target_KeyView, e TargetEnvironment[TReference, TMetadata]) (PatchedTargetValue[TMetadata], error) {
	analysisReaders, gotAnalysisReaders := getAnalysisReaders(e)

	targetLabel, err := label.NewCanonicalLabel(key.GetLabel())
	if err != nil {
		return PatchedTargetValue[TMetadata]{}, fmt.Errorf("invalid target label: %w", err)
	}
	if !gotAnalysisReaders {
		return PatchedTargetValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	definition, err := c.lookupTargetDefinitionInPackage(ctx, e, analysisReaders, targetLabel)
	if err != nil {
		return PatchedTargetValue[TMetadata]{}, err
	}
	if !definition.IsSet() {
		// Target does not exist.
		return model_core.NewSimplePatchedMessage[TMetadata](&model_analysis_pb.Target_ValueBuilder{}), nil
	}
	patchedDefinition := model_core.Patch(e, definition)
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.Target_ValueBuilder{}).SetDefinition(patchedDefinition.Message),
		patchedDefinition.Patcher,
	), nil
}

// TargetEnvironmentForTesting is used to generate mocks for testing
// ComputeTargetValue().
type TargetEnvironmentForTesting TargetEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
