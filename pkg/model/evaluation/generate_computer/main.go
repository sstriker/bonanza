package main

import (
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"os"
	"slices"
	"strings"
)

type computerDefinition struct {
	Functions    map[string]functionDefinition `json:"functions"`
	GoPackage    string                        `json:"goPackage"`
	ProtoPackage string                        `json:"protoPackage"`
	// Tiers of the frontier: groups of key types whose keys are
	// never nested into the graphlets of their parents, listed from
	// the bottom of the build graph to the top.
	FrontierTiers []frontierTierDefinition `json:"frontierTiers"`
}

type frontierTierDefinition struct {
	Name string `json:"name"`
	// The stop sets of the deep entries of keys in this tier, each
	// being a list of names of tiers, ordered from coarse to fine.
	DeepStopSets [][]string `json:"deepStopSets"`
}

type functionDefinition struct {
	KeyContainsReferences bool
	DependsOn             []string `json:"dependsOn"`
	ObjectType            *objectTypeDefinition
	// Whether the function reports progress while evaluating keys,
	// using a message named ${functionName}.Progress.
	HasProgress bool `json:"hasProgress"`
	// If set, the name of the tier of the frontier to which the
	// function's key type belongs. Keys of such types are never
	// nested into the graphlets of their parents.
	FrontierTier string `json:"frontierTier"`
	// Whether the values of the function are never stored in the
	// evaluation cache, but computed whenever they are needed.
	// Only pure functions may be declared never cached.
	NeverCached bool `json:"neverCached"`
	// If set, the function is not pure: its value does not only
	// depend on its key and the values of its dependencies (e.g.,
	// because it executes commands or fetches files). The value
	// describes why.
	Impure string `json:"impure"`
}

// validateComputerDefinition checks that the definition of a computer
// is consistent.
func validateComputerDefinition(computerDefinition *computerDefinition) error {
	// Whether the tiers themselves are valid is checked by
	// evaluation.NewFrontier().
	frontierTiers := map[string]struct{}{}
	for _, frontierTier := range computerDefinition.FrontierTiers {
		frontierTiers[frontierTier.Name] = struct{}{}
	}
	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		functionDefinition := computerDefinition.Functions[functionName]
		for _, dependencyName := range functionDefinition.DependsOn {
			if _, ok := computerDefinition.Functions[dependencyName]; !ok {
				return fmt.Errorf("function %s depends on unknown function %s", functionName, dependencyName)
			}
		}
		if frontierTier := functionDefinition.FrontierTier; frontierTier != "" {
			if _, ok := frontierTiers[frontierTier]; !ok {
				return fmt.Errorf("function %s belongs to unknown frontier tier %#v", functionName, frontierTier)
			}
		}
		if functionDefinition.NeverCached {
			if functionDefinition.Impure != "" {
				return fmt.Errorf("function %s cannot be never cached, as it is not pure: %s", functionName, functionDefinition.Impure)
			}
			if impureFunctionName := getHoistedImpureFunction(computerDefinition, functionName); impureFunctionName != "" {
				return fmt.Errorf("function %s cannot be never cached, as its parents would then look up the results of impure function %s, which is not part of the frontier, whenever they are looked up themselves", functionName, impureFunctionName)
			}
		}
	}
	return nil
}

// getHoistedImpureFunction returns the name of an impure function that
// is not part of the frontier, on which a function that is never
// cached depends, either directly or through other functions that are
// never cached. Keys whose values are never cached are hoisted by their
// parents, meaning that the parents would look up the results of such
// a function whenever they are looked up themselves. An empty string is
// returned if no such function exists.
func getHoistedImpureFunction(computerDefinition *computerDefinition, functionName string) string {
	seen := map[string]struct{}{functionName: {}}
	pending := []string{functionName}
	for len(pending) > 0 {
		currentName := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for _, dependencyName := range computerDefinition.Functions[currentName].DependsOn {
			if _, ok := seen[dependencyName]; ok {
				continue
			}
			seen[dependencyName] = struct{}{}
			dependency := computerDefinition.Functions[dependencyName]
			if dependency.FrontierTier == "" {
				if dependency.Impure != "" {
					return dependencyName
				}
				if dependency.NeverCached {
					pending = append(pending, dependencyName)
				}
			}
		}
	}
	return ""
}

func getMessageName(s string) string {
	return strings.ReplaceAll(s, "HTTP", "Http")
}

// getKeyType returns the type of the key of a function. If isPatched
// is set, the type is the one used to request the value of a function.
// Otherwise, it is the type provided to the function computing the
// value, which is a view.
func (fd functionDefinition) getKeyType(functionName string, isPatched bool) string {
	if !isPatched {
		if fd.KeyContainsReferences {
			return fmt.Sprintf("model_core.Message[pb.%s_KeyView, TReference]", getMessageName(functionName))
		}
		return fmt.Sprintf("pb.%s_KeyView", getMessageName(functionName))
	}
	if fd.KeyContainsReferences {
		return fmt.Sprintf("model_core.PatchedMessage[*pb.%s_KeyBuilder, TMetadata]", getMessageName(functionName))
	}
	return fmt.Sprintf("*pb.%s_KeyBuilder", getMessageName(functionName))
}

func (fd functionDefinition) keyToPatchedMessage(functionName string) string {
	if fd.KeyContainsReferences {
		return fmt.Sprintf("model_core.NewPatchedMessage(model_core.NewTopLevelAny(keyMessageType%s, key.Message), key.Patcher)", functionName)
	}
	return fmt.Sprintf("model_core.NewSimplePatchedMessage[TMetadata](model_core.NewTopLevelAny(keyMessageType%s, key))", functionName)
}

func (fd functionDefinition) typedKeyToArgument(functionName string) string {
	if fd.KeyContainsReferences {
		return fmt.Sprintf("%s{Message: typedKey, OutgoingReferences: key.OutgoingReferences}", fd.getKeyType(functionName, false))
	}
	return "typedKey"
}

type objectTypeDefinition struct {
	Imports map[string]string `json:"imports"`
	Type    string            `json:"type"`

	// Constraint that the type places on TReference, if any. This is
	// used to declare the type parameters of getter interfaces.
	ReferenceConstraint string `json:"referenceConstraint"`
}

// getObjectGetterMethod returns the signature of the method that is
// used to obtain the object derived from the value of a function.
func (fd functionDefinition) getObjectGetterMethod(functionName string) string {
	return fmt.Sprintf(
		"Get%sObject(key %s) (%s, bool)",
		functionName,
		fd.getKeyType(functionName, true),
		fd.ObjectType.Type,
	)
}

// getTypeParameters returns the type parameters of a getter interface
// containing a given method, both in the form used to declare the
// interface (e.g., "[TReference any]") and to instantiate it (e.g.,
// "[TReference]"). Only type parameters that are used by the method
// are included. Constraints are as liberal as possible, so that the
// interfaces can also be used by helper functions that are not specific
// to a type of reference.
func getTypeParameters(method, referenceConstraint string) (declaration, arguments string) {
	var declarations, names []string
	if strings.Contains(method, "TReference") {
		declarations = append(declarations, "TReference "+referenceConstraint)
		names = append(names, "TReference")
	}
	if strings.Contains(method, "TMetadata") {
		declarations = append(declarations, "TMetadata model_core.ReferenceMetadata")
		names = append(names, "TMetadata")
	}
	if len(names) == 0 {
		return "", ""
	}
	return "[" + strings.Join(declarations, ", ") + "]", "[" + strings.Join(names, ", ") + "]"
}

// getValueGetterMethod returns the signature of the method that is
// used to obtain the value of a function.
func (fd functionDefinition) getValueGetterMethod(functionName string) string {
	return fmt.Sprintf(
		"Get%sValue(key %s) model_core.Message[pb.%s_ValueView, TReference]",
		functionName,
		fd.getKeyType(functionName, true),
		getMessageName(functionName),
	)
}

// getValueGetterTypeParameters returns the type parameters of the
// interface for obtaining the value of a function.
func (fd functionDefinition) getValueGetterTypeParameters(functionName string) (declaration, arguments string) {
	return getTypeParameters(fd.getValueGetterMethod(functionName), "any")
}

// getObjectGetterTypeParameters returns the type parameters of the
// interface for obtaining the object derived from the value of a
// function.
func (fd functionDefinition) getObjectGetterTypeParameters(functionName string) (declaration, arguments string) {
	referenceConstraint := "any"
	if fd.ObjectType.ReferenceConstraint != "" {
		referenceConstraint = fd.ObjectType.ReferenceConstraint
	}
	return getTypeParameters(fd.getObjectGetterMethod(functionName), referenceConstraint)
}

func main() {
	computerDefinitionData, err := os.ReadFile(os.Args[1])
	if err != nil {
		log.Fatal("Failed to read computer definition: ", err)
	}
	var computerDefinition computerDefinition
	if err := json.Unmarshal(computerDefinitionData, &computerDefinition); err != nil {
		log.Fatal("Failed to unmarshal computer definition: ", err)
	}
	if err := validateComputerDefinition(&computerDefinition); err != nil {
		log.Fatal("Invalid computer definition: ", err)
	}

	fmt.Printf("package %s\n", computerDefinition.GoPackage)

	imports := map[string]string{}
	for _, functionDefinition := range computerDefinition.Functions {
		if objectType := functionDefinition.ObjectType; objectType != nil {
			for shortName, importPath := range objectType.Imports {
				imports[shortName] = importPath
			}
		}
	}
	fmt.Printf("import (\n")
	fmt.Printf("\t\"context\"\n")
	fmt.Printf("\t\"fmt\"\n")
	fmt.Printf("\t\"bonanza.build/pkg/encoding/protorecord\"\n")
	fmt.Printf("\t\"bonanza.build/pkg/model/evaluation\"\n")
	fmt.Printf("\t\"bonanza.build/pkg/storage/object\"\n")
	fmt.Printf("\tmodel_core \"bonanza.build/pkg/model/core\"\n")
	fmt.Printf("\tmessagetype_pb \"bonanza.build/pkg/proto/encoding/protorecord/messagetype\"\n")
	fmt.Printf("\tmodel_core_pb \"bonanza.build/pkg/proto/model/core\"\n")
	fmt.Printf("\tpb %#v\n", computerDefinition.ProtoPackage)
	for _, shortName := range slices.Sorted(maps.Keys(imports)) {
		fmt.Printf("\t%s %#v\n", shortName, imports[shortName])
	}
	fmt.Printf(")\n")

	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		functionDefinition := computerDefinition.Functions[functionName]
		if functionDefinition.KeyContainsReferences {
			fmt.Printf(
				"type Patched%sKey[TMetadata model_core.ReferenceMetadata] = model_core.PatchedMessage[*pb.%s_KeyBuilder, TMetadata]\n",
				functionName,
				getMessageName(functionName),
			)
		}
		fmt.Printf(
			"type Patched%sValue[TMetadata model_core.ReferenceMetadata] = model_core.PatchedMessage[*pb.%s_ValueBuilder, TMetadata]\n",
			functionName,
			getMessageName(functionName),
		)
	}

	fmt.Printf("type Computer[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {\n")
	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		functionDefinition := computerDefinition.Functions[functionName]
		fmt.Printf(
			"\tCompute%sValue(context.Context, %s, %sEnvironment[TReference, TMetadata]) (Patched%sValue[TMetadata], error)\n",
			functionName,
			functionDefinition.getKeyType(functionName, false),
			functionName,
			functionName,
		)
		if objectType := functionDefinition.ObjectType; objectType != nil {
			fmt.Printf(
				"\tCompute%sObject(model_core.Message[pb.%s_ValueView, TReference]) (%s, error)\n",
				functionName,
				getMessageName(functionName),
				objectType.Type,
			)
		}
	}
	fmt.Printf("}\n")

	// Interfaces containing a single method for obtaining the value
	// of a function. These can be used by helper functions that
	// only depend on a small number of functions.
	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		functionDefinition := computerDefinition.Functions[functionName]
		valueTypeParametersDeclaration, _ := functionDefinition.getValueGetterTypeParameters(functionName)
		fmt.Printf("type %sValueGetter%s interface {\n", functionName, valueTypeParametersDeclaration)
		fmt.Printf("\t%s\n", functionDefinition.getValueGetterMethod(functionName))
		fmt.Printf("}\n")
		if functionDefinition.ObjectType != nil {
			objectTypeParametersDeclaration, _ := functionDefinition.getObjectGetterTypeParameters(functionName)
			fmt.Printf("type %sObjectGetter%s interface {\n", functionName, objectTypeParametersDeclaration)
			fmt.Printf("\t%s\n", functionDefinition.getObjectGetterMethod(functionName))
			fmt.Printf("}\n")
		}
	}

	// Interfaces containing a single method for reporting the
	// progress of evaluating a key. Method names include the name
	// of the function, so that helper functions can depend on the
	// ability to report progress for multiple functions.
	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		if computerDefinition.Functions[functionName].HasProgress {
			fmt.Printf("type %sProgressReporter interface {\n", functionName)
			fmt.Printf("\tReport%sProgress(progress *pb.%s_ProgressBuilder)\n", functionName, getMessageName(functionName))
			fmt.Printf("}\n")
		}
	}

	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		fmt.Printf("type %sEnvironment[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {\n", functionName)
		functionDefinition := computerDefinition.Functions[functionName]
		if functionDefinition.HasProgress {
			fmt.Printf("\t%sProgressReporter\n", functionName)
		}
		for _, dependencyName := range slices.Sorted(slices.Values(functionDefinition.DependsOn)) {
			dependencyDefinition := computerDefinition.Functions[dependencyName]
			_, valueTypeArguments := dependencyDefinition.getValueGetterTypeParameters(dependencyName)
			fmt.Printf("\t%sValueGetter%s\n", dependencyName, valueTypeArguments)
			if dependencyDefinition.ObjectType != nil {
				_, objectTypeArguments := dependencyDefinition.getObjectGetterTypeParameters(dependencyName)
				fmt.Printf("\t%sObjectGetter%s\n", dependencyName, objectTypeArguments)
			}
		}
		fmt.Printf("\tmodel_core.ObjectManager[TReference, TMetadata]\n")
		fmt.Printf("}\n")
	}

	fmt.Printf("type typedEnvironment[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {\n")
	fmt.Printf("\tevaluation.Environment[TReference, TMetadata]\n")
	fmt.Printf("}\n")
	// Marshal computed values from builders and read dependency values as views.
	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		fmt.Printf("var valueViewUnmarshaler%s = model_core.EraseUnmarshaler(model_core.NewViewUnmarshaler[pb.%s_ValueView]())\n", functionName, getMessageName(functionName))
	}
	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		functionDefinition := computerDefinition.Functions[functionName]
		fmt.Printf(
			"func (e *typedEnvironment[TReference, TMetadata]) Get%sValue(key %s) model_core.Message[pb.%s_ValueView, TReference] {\n",
			functionName,
			functionDefinition.getKeyType(functionName, true),
			getMessageName(functionName),
		)
		fmt.Printf("\tm := e.Environment.GetValue(%s, valueViewUnmarshaler%s)\n", functionDefinition.keyToPatchedMessage(functionName), functionName)
		fmt.Printf("\tif !m.IsSet() {\n")
		fmt.Printf("\t\treturn model_core.Message[pb.%s_ValueView, TReference]{}\n", getMessageName(functionName))
		fmt.Printf("\t}\n")
		fmt.Printf("\treturn model_core.Message[pb.%s_ValueView, TReference]{\n", getMessageName(functionName))
		fmt.Printf("\t\tMessage: m.Message.(pb.%s_ValueView),\n", getMessageName(functionName))
		fmt.Printf("\t\tOutgoingReferences: m.OutgoingReferences,\n")
		fmt.Printf("\t}\n")
		fmt.Printf("}\n")
		if objectType := functionDefinition.ObjectType; objectType != nil {
			fmt.Printf(
				"func (e *typedEnvironment[TReference, TMetadata]) Get%sObject(key %s) (%s, bool) {\n",
				functionName,
				functionDefinition.getKeyType(functionName, true),
				objectType.Type,
			)
			fmt.Printf("\tv, ok := e.Environment.GetObject(%s)\n", functionDefinition.keyToPatchedMessage(functionName))
			fmt.Printf("\tif !ok {\n")
			fmt.Printf("\t\treturn nil, false\n")
			fmt.Printf("\t}\n")
			fmt.Printf("\treturn v.(%s), true\n", objectType.Type)
			fmt.Printf("}\n")
		}
	}

	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		if computerDefinition.Functions[functionName].HasProgress {
			fmt.Printf(
				"func (e *typedEnvironment[TReference, TMetadata]) Report%sProgress(progress *pb.%s_ProgressBuilder) {\n",
				functionName,
				getMessageName(functionName),
			)
			fmt.Printf("\te.Environment.ReportProgress(progress)\n")
			fmt.Printf("}\n")
		}
	}

	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		fmt.Printf("var keyMessageType%s = (pb.%s_KeyView{}).Type()\n", functionName, getMessageName(functionName))
		fmt.Printf("var keyMessageName%s = messagetype_pb.Name(keyMessageType%s)\n", functionName, functionName)
	}
	// The tiers of the frontier, containing the key types of the
	// functions that belong to them.
	fmt.Printf("// FrontierTiers contains the tiers of the frontier, as declared in\n")
	fmt.Printf("// the definition of the computer.\n")
	fmt.Printf("var FrontierTiers = []evaluation.FrontierTier{\n")
	for _, frontierTier := range computerDefinition.FrontierTiers {
		fmt.Printf("\t{\n")
		fmt.Printf("\t\tName: %#v,\n", frontierTier.Name)
		fmt.Printf("\t\tKeyTypes: []string{\n")
		for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
			if computerDefinition.Functions[functionName].FrontierTier == frontierTier.Name {
				fmt.Printf("\t\t\tkeyMessageName%s,\n", functionName)
			}
		}
		fmt.Printf("\t\t},\n")
		if len(frontierTier.DeepStopSets) > 0 {
			fmt.Printf("\t\tDeepStopSets: [][]string{\n")
			for _, stopSet := range frontierTier.DeepStopSets {
				fmt.Printf("\t\t\t{")
				for i, tierName := range stopSet {
					if i > 0 {
						fmt.Printf(", ")
					}
					fmt.Printf("%#v", tierName)
				}
				fmt.Printf("},\n")
			}
			fmt.Printf("\t\t},\n")
		}
		fmt.Printf("\t},\n")
	}
	fmt.Printf("}\n")

	// Key types of functions whose values are never cached.
	fmt.Printf("// NeverCachedKeyTypes contains the key types of functions whose\n")
	fmt.Printf("// values are never stored in the evaluation cache.\n")
	fmt.Printf("var NeverCachedKeyTypes = []string{\n")
	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		if computerDefinition.Functions[functionName].NeverCached {
			fmt.Printf("\tkeyMessageName%s,\n", functionName)
		}
	}
	fmt.Printf("}\n")

	// Key types of functions that are not pure.
	fmt.Printf("// ImpureKeyTypes contains the key types of functions whose values\n")
	fmt.Printf("// do not only depend on their keys and the values of their\n")
	fmt.Printf("// dependencies.\n")
	fmt.Printf("var ImpureKeyTypes = []string{\n")
	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		if computerDefinition.Functions[functionName].Impure != "" {
			fmt.Printf("\tkeyMessageName%s,\n", functionName)
		}
	}
	fmt.Printf("}\n")

	fmt.Printf("type typedComputer[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {\n")
	fmt.Printf("\tbase Computer[TReference, TMetadata]\n")
	fmt.Printf("}\n")
	fmt.Printf("func NewTypedComputer[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](base Computer[TReference, TMetadata]) evaluation.Computer[TReference, TMetadata] {\n")
	fmt.Printf("\treturn &typedComputer[TReference, TMetadata]{base: base}\n")
	fmt.Printf("}\n")

	fmt.Printf("func (c *typedComputer[TReference, TMetadata]) ComputeValue(ctx context.Context, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], e evaluation.Environment[TReference, TMetadata]) (model_core.PatchedMessage[protorecord.Built[protorecord.Message], TMetadata], error) {\n")
	fmt.Printf("\ttypedE := typedEnvironment[TReference, TMetadata]{Environment: e}\n")
	fmt.Printf("\tkeyTypeName := key.Message.GetType().String()\n")
	fmt.Printf("\tswitch keyTypeName {\n")
	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		functionDefinition := computerDefinition.Functions[functionName]
		fmt.Printf("\tcase keyMessageName%s:\n", functionName)
		fmt.Printf("\t\tkeyView, err := model_core.NewViewUnmarshaler[pb.%s_KeyView]().Unmarshal(key.Message.GetValue(), key.OutgoingReferences.GetDegree())\n", getMessageName(functionName))
		fmt.Printf("\t\tif err != nil { return model_core.PatchedMessage[protorecord.Built[protorecord.Message], TMetadata]{}, fmt.Errorf(\"failed to decode key %%s: %%w\", keyTypeName, err) }\n")
		fmt.Printf("\t\ttypedKey := keyView\n")
		fmt.Printf("\t\tm, err := c.base.Compute%sValue(ctx, %s, &typedE)\n", functionName, functionDefinition.typedKeyToArgument(functionName))
		fmt.Printf("\t\treturn model_core.NewPatchedMessage(protorecord.UntypedMessage(m.Message.Build()), m.Patcher), err\n")
	}
	fmt.Printf("\tdefault:\n")
	fmt.Printf("\t\treturn model_core.PatchedMessage[protorecord.Built[protorecord.Message], TMetadata]{}, fmt.Errorf(\"unrecognized key type %%q\", keyTypeName)\n")
	fmt.Printf("\t}\n")
	fmt.Printf("}\n")

	fmt.Printf("func (c *typedComputer[TReference, TMetadata]) ComputeObject(keyTypeName string, value model_core.TopLevelMessage[[]byte, TReference]) (any, error) {\n")
	fmt.Printf("\tswitch keyTypeName {\n")
	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		if computerDefinition.Functions[functionName].ObjectType != nil {
			fmt.Printf("\tcase keyMessageName%s:\n", functionName)
			fmt.Printf("\t\ttypedValue, err := model_core.NewViewUnmarshaler[pb.%s_ValueView]().Unmarshal(value.Message, value.OutgoingReferences.GetDegree())\n", getMessageName(functionName))
			fmt.Printf("\t\tif err != nil {\n")
			fmt.Printf("\t\t\treturn nil, err\n")
			fmt.Printf("\t\t}\n")
			fmt.Printf("\t\treturn c.base.Compute%sObject(model_core.Message[pb.%s_ValueView, TReference]{Message: typedValue, OutgoingReferences: value.OutgoingReferences})\n", functionName, getMessageName(functionName))
		}
	}
	fmt.Printf("\tdefault:\n")
	fmt.Printf("\t\tpanic(\"key type has no object\")\n")
	fmt.Printf("\t}\n")
	fmt.Printf("}\n")
}
