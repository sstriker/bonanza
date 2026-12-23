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
}

type functionDefinition struct {
	KeyContainsReferences bool
	DependsOn             []string `json:"dependsOn"`
	ObjectType            *objectTypeDefinition
	// Whether the function reports progress while evaluating keys,
	// using a message named ${functionName}.Progress.
	HasProgress bool `json:"hasProgress"`
	// If set, the function is not pure: its value does not only
	// depend on its key and the values of its dependencies (e.g.,
	// because it executes commands or fetches files). The value
	// describes why. Different evaluations of the same key may
	// therefore yield different values.
	Impure string `json:"impure"`
	// Whether the computer provides a Compare${functionName}Outcomes()
	// method for comparing values. This is needed if values also
	// record how an outcome was obtained, or if they can describe
	// failures. May only be set for functions that are not pure.
	ComparesOutcomes bool `json:"comparesOutcomes"`
	// If set, the function reduces values of a function that is not
	// pure to their outcome (e.g., the exit code and outputs of an
	// action), leaving out how they were obtained (e.g., which worker
	// executed the action, and how long it took). The value names
	// that function, which must be one of its dependencies and
	// compare outcomes.
	//
	// If values of the function that is not pure describe the same
	// outcome, evaluations may adopt the value that another
	// evaluation wrote first. This is only sound if all functions
	// depending on it reduce it to the same value. No other functions
	// may thus depend on it.
	OutcomeOf string `json:"outcomeOf"`
	// Whether the function does little more than extracting data
	// from the values of its dependencies, meaning that there is no
	// point in caching the values it computes.
	//
	// If not set, whether this is the case depends on the key. The
	// computer then needs to provide a method named
	// Is${functionName}Lookup() that decides this.
	IsLookup *bool `json:"isLookup"`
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

	describedOutcomes := map[string]struct{}{}
	for _, functionDefinition := range computerDefinition.Functions {
		if outcomeOf := functionDefinition.OutcomeOf; outcomeOf != "" {
			describedOutcomes[outcomeOf] = struct{}{}
		}
	}
	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		functionDefinition := computerDefinition.Functions[functionName]
		if functionDefinition.ComparesOutcomes && functionDefinition.Impure == "" {
			log.Fatalf("Function %s is pure, meaning there is no need to compare outcomes", functionName)
		}
		if outcomeOf := functionDefinition.OutcomeOf; outcomeOf != "" {
			if functionDefinition.Impure != "" {
				log.Fatalf("Function %s is not pure, meaning it cannot describe outcomes of function %s", functionName, outcomeOf)
			}
			if !computerDefinition.Functions[outcomeOf].ComparesOutcomes {
				log.Fatalf("Function %s describes outcomes of function %s, which does not compare outcomes or does not exist", functionName, outcomeOf)
			}
			if !slices.Contains(functionDefinition.DependsOn, outcomeOf) {
				log.Fatalf("Function %s describes outcomes of function %s, but does not depend on it", functionName, outcomeOf)
			}
		}
		for _, dependencyName := range functionDefinition.DependsOn {
			if _, ok := describedOutcomes[dependencyName]; ok && functionDefinition.OutcomeOf != dependencyName {
				log.Fatalf("Function %s depends on function %s, whose outcomes are described by another function", functionName, dependencyName)
			}
		}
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
		if functionDefinition.ComparesOutcomes {
			fmt.Printf(
				"\tCompare%sOutcomes(context.Context, %s, model_core.Message[pb.%s_ValueView, TReference], model_core.Message[pb.%s_ValueView, TReference], %sEnvironment[TReference, TMetadata]) (evaluation.OutcomeComparison, error)\n",
				functionName,
				functionDefinition.getKeyType(functionName, false),
				getMessageName(functionName),
				getMessageName(functionName),
				functionName,
			)
		}
		if functionDefinition.IsLookup == nil {
			fmt.Printf("\t// Is%sLookup returns whether computing the value of a given\n", functionName)
			fmt.Printf("\t// key is trivial, meaning that it should not be cached. If the\n")
			fmt.Printf("\t// result does not depend on the key, set \"isLookup\" in the\n")
			fmt.Printf("\t// definition of the computer instead of implementing this method.\n")
			fmt.Printf(
				"\tIs%sLookup(%s) bool\n",
				functionName,
				functionDefinition.getKeyType(functionName, false),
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

	// Key types of functions that are not pure.
	fmt.Printf("// ImpureKeyTypes contains the types of keys of functions that are\n")
	fmt.Printf("// not pure, meaning that different evaluations of the same key may\n")
	fmt.Printf("// yield different values.\n")
	fmt.Printf("var ImpureKeyTypes = []messagetype_pb.TypeView{\n")
	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		if computerDefinition.Functions[functionName].Impure != "" {
			fmt.Printf("\tprotorecord.ToView(keyMessageType%s),\n", functionName)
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

	fmt.Printf("func (c *typedComputer[TReference, TMetadata]) CompareOutcomes(ctx context.Context, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], own, kept model_core.TopLevelMessage[[]byte, TReference], e evaluation.Environment[TReference, TMetadata]) (evaluation.OutcomeComparison, error) {\n")
	fmt.Printf("\tkeyTypeName := key.Message.GetType().String()\n")
	fmt.Printf("\tswitch keyTypeName {\n")
	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		functionDefinition := computerDefinition.Functions[functionName]
		if functionDefinition.ComparesOutcomes {
			fmt.Printf("\tcase keyMessageName%s:\n", functionName)
			fmt.Printf("\t\ttypedKey, err := model_core.NewViewUnmarshaler[pb.%s_KeyView]().Unmarshal(key.Message.GetValue(), key.OutgoingReferences.GetDegree())\n", getMessageName(functionName))
			fmt.Printf("\t\tif err != nil {\n")
			fmt.Printf("\t\t\treturn evaluation.OutcomeDifferent, fmt.Errorf(\"failed to decode key %%s: %%w\", keyTypeName, err)\n")
			fmt.Printf("\t\t}\n")
			fmt.Printf("\t\ttypedOwn, err := model_core.NewViewUnmarshaler[pb.%s_ValueView]().Unmarshal(own.Message, own.OutgoingReferences.GetDegree())\n", getMessageName(functionName))
			fmt.Printf("\t\tif err != nil {\n")
			fmt.Printf("\t\t\treturn evaluation.OutcomeDifferent, err\n")
			fmt.Printf("\t\t}\n")
			fmt.Printf("\t\ttypedKept, err := model_core.NewViewUnmarshaler[pb.%s_ValueView]().Unmarshal(kept.Message, kept.OutgoingReferences.GetDegree())\n", getMessageName(functionName))
			fmt.Printf("\t\tif err != nil {\n")
			fmt.Printf("\t\t\treturn evaluation.OutcomeDifferent, err\n")
			fmt.Printf("\t\t}\n")
			fmt.Printf(
				"\t\treturn c.base.Compare%sOutcomes(ctx, %s, model_core.Message[pb.%s_ValueView, TReference]{Message: typedOwn, OutgoingReferences: own.OutgoingReferences}, model_core.Message[pb.%s_ValueView, TReference]{Message: typedKept, OutgoingReferences: kept.OutgoingReferences}, &typedEnvironment[TReference, TMetadata]{Environment: e})\n",
				functionName,
				functionDefinition.typedKeyToArgument(functionName),
				getMessageName(functionName),
				getMessageName(functionName),
			)
		}
	}
	fmt.Printf("\tdefault:\n")
	fmt.Printf("\t\t// Values of other functions only describe\n")
	fmt.Printf("\t\t// outcomes. Different values thus describe\n")
	fmt.Printf("\t\t// different outcomes.\n")
	fmt.Printf("\t\treturn evaluation.OutcomeDifferent, nil\n")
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

	fmt.Printf("func (c *typedComputer[TReference, TMetadata]) IsLookup(key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) bool {\n")
	fmt.Printf("\tswitch key.Message.GetType().String() {\n")
	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		functionDefinition := computerDefinition.Functions[functionName]
		if isLookup := functionDefinition.IsLookup; isLookup == nil {
			fmt.Printf("\tcase keyMessageName%s:\n", functionName)
			fmt.Printf("\t\ttypedKey, err := model_core.NewViewUnmarshaler[pb.%s_KeyView]().Unmarshal(key.Message.GetValue(), key.OutgoingReferences.GetDegree())\n", getMessageName(functionName))
			fmt.Printf("\t\treturn err == nil && c.base.Is%sLookup(%s)\n", functionName, functionDefinition.typedKeyToArgument(functionName))
		} else if *isLookup {
			fmt.Printf("\tcase keyMessageName%s:\n", functionName)
			fmt.Printf("\t\treturn true\n")
		}
	}
	fmt.Printf("\tdefault:\n")
	fmt.Printf("\t\treturn false\n")
	fmt.Printf("\t}\n")
	fmt.Printf("}\n")
}
