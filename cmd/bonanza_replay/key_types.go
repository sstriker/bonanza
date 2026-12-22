package main

import (
	"fmt"
	"slices"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/model/analysis/keytypes"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"
)

// keyTypes provides access to the types of the keys of the analysis
// computer, using the KEY_TYPE references that recordings contain.
type keyTypes struct {
	byReference map[uint64]*keytypes.KeyType
	byName      map[string]uint64
}

func newKeyTypes() (*keyTypes, error) {
	referenceFormat, err := object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1)
	if err != nil {
		return nil, err
	}
	kt := &keyTypes{
		byReference: make(map[uint64]*keytypes.KeyType, len(keytypes.KeyTypes)),
		byName:      make(map[string]uint64, len(keytypes.KeyTypes)),
	}
	for i := range keytypes.KeyTypes {
		keyType := &keytypes.KeyTypes[i]
		reference, err := model_evaluation.NewKeyTypeReference(protorecord.ToView(keyType.Type), referenceFormat)
		if err != nil {
			return nil, fmt.Errorf("key type %s: %w", keyType.Name, err)
		}
		kt.byReference[uint64(reference)] = keyType
		kt.byName[keyType.Name] = uint64(reference)
	}
	return kt, nil
}

// getReferences returns the KEY_TYPE references of key types, given
// their names.
func (kt *keyTypes) getReferences(names []string) ([]uint64, error) {
	references := make([]uint64, 0, len(names))
	for _, name := range names {
		reference, ok := kt.byName[name]
		if !ok {
			return nil, fmt.Errorf("unknown key type %#v", name)
		}
		references = append(references, reference)
	}
	return references, nil
}

// getTypeIndex returns the index of the KEY_TYPE references in the
// outcomes of a build, or -1 if they are absent.
func getTypeIndex(outcomes *graphanalysis.Outcomes) int {
	return slices.Index(outcomes.KeyReferenceTypes, model_evaluation_pb.KeyReferenceType_KEY_TYPE)
}

// getName returns the name of the type of a key of a build.
func (kt *keyTypes) getName(outcomes *graphanalysis.Outcomes, typeIndex int, key graphanalysis.Key) string {
	outcome, ok := outcomes.Keys[key]
	if !ok || typeIndex < 0 {
		return "?"
	}
	reference := outcome.KeyReferences[typeIndex]
	if keyType, ok := kt.byReference[reference]; ok {
		return keyType.Name
	}
	return fmt.Sprintf("type_%016x", reference)
}

// newTypeMatcher returns a function that returns whether a key is of
// one of the provided types.
func (kt *keyTypes) newTypeMatcher(names []string) (func(outcomes *graphanalysis.Outcomes, key graphanalysis.Key) bool, error) {
	references, err := kt.getReferences(names)
	if err != nil {
		return nil, err
	}
	return func(outcomes *graphanalysis.Outcomes, key graphanalysis.Key) bool {
		typeIndex := getTypeIndex(outcomes)
		return typeIndex >= 0 && slices.Contains(references, outcomes.Keys[key].KeyReferences[typeIndex])
	}, nil
}

// isLookup returns whether computing the value of a key is trivial,
// meaning that builders neither write nor look up its value.
//
// For most key types this follows from computer.json. Where the
// computer decides this per key, recordings don't contain enough
// information to make the same decision, as they only contain
// references of keys. It is then approximated from the types of the
// dependencies of the key:
//
//   - SourceTree keys of nested paths are obtained from the SourceTree
//     of their parent directory.
//   - TargetProviders keys without aspects are obtained from
//     ConfiguredTarget, while ones with aspects depend on
//     ConfiguredAspect.
//
// Recordings of builds performed before the Starlark work of incoming
// edge transitions was moved into RuleTargetIncomingEdgeTransition
// contain TargetIncomingEdgeTransition keys that perform that work.
// These are recognized by their dependencies on Starlark encoders, and
// are not considered to be lookups, as builds now write the value of
// the RuleTargetIncomingEdgeTransition key instead.
func (kt *keyTypes) isLookup(outcomes *graphanalysis.Outcomes, key graphanalysis.Key) bool {
	typeIndex := getTypeIndex(outcomes)
	if typeIndex < 0 {
		return false
	}
	outcome := outcomes.Keys[key]
	keyType, ok := kt.byReference[outcome.KeyReferences[typeIndex]]
	if !ok {
		return false
	}
	dependsOn := func(names ...string) int {
		count := 0
		for _, dependency := range outcome.Dependencies {
			if slices.Contains(names, kt.getName(outcomes, typeIndex, dependency)) {
				count++
			}
		}
		return count
	}
	switch keyType.IsLookup {
	case keytypes.Lookup:
		if keyType.Name == "TargetIncomingEdgeTransition" &&
			dependsOn("RuleUsageIncomingEdgeTransition") > 0 &&
			dependsOn("AnalysisEncoders", "BuiltinsModuleNames", "StarlarkValueEncoders") > 0 {
			return false
		}
		return true
	case keytypes.LookupPerKey:
		switch keyType.Name {
		case "SourceTree":
			return dependsOn("SourceTree") == 1 &&
				dependsOn("SourceTree", "DirectoryAccessParameters", "DirectoryCreationParameters") == len(outcome.Dependencies)
		case "TargetProviders":
			return dependsOn("ConfiguredAspect") == 0
		}
	}
	return false
}
