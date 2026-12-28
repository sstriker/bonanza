package main

import (
	"encoding/json"
	"flag"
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
	// Whether the function does little more than extracting data
	// from the values of its dependencies, meaning that there is no
	// point in caching the values it computes.
	//
	// If not set, whether this is the case depends on the key. The
	// computer then needs to provide a method named
	// Is${functionName}Lookup() that decides this.
	IsLookup *bool `json:"isLookup"`
	// Whether the value of a key can differ between evaluations
	// whose dependencies have equal values (e.g., because it is the
	// result of executing an action). Values of such keys are
	// claimed in storage, so that all builds use the same one.
	IsImpure bool `json:"isImpure"`
	// For a function that is not pure, the function through which
	// all readers observe its values. Two values are the same if
	// the identifying function computes the same value for both.
	// The computer needs to provide a method named
	// Get${functionName}Identity() that computes it. If not set,
	// a value identifies itself.
	IdentifiedBy string `json:"identifiedBy"`
	// Whether the keys of the function are paths in a tree, where
	// the value of a path can be computed from the value of the
	// path containing it. The computer needs to provide a method
	// named Get${functionName}NarrowedFrom() that returns the key
	// of the containing path, if any. Keys of such functions may
	// not contain references.
	IsTree bool `json:"isTree"`
	// Whether the value of a key summarizes everything it read
	// (e.g., the contents of a directory), so that comparing the
	// value is cheaper than comparing what it read. Builds that use
	// footprints compare such keys by value.
	IsFootprintLeaf bool `json:"isFootprintLeaf"`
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

// printKeyTypesPackage prints the body of a package that lists the
// types of the keys of all functions, whether they are lookups or
// impure, and whether they play a role in footprints. Tools that
// analyze recordings of builds use it to identify keys and to determine
// which values builds write without depending on the computer, as
// recordings only contain the references of the types of keys.
func printKeyTypesPackage(computerDefinition *computerDefinition, packageName string) {
	fmt.Printf("package %s\n", packageName)
	fmt.Printf("import pb %#v\n", computerDefinition.ProtoPackage)
	fmt.Printf("// KeyTypes contains the types of the keys of all functions, sorted\n")
	fmt.Printf("// by name.\n")
	fmt.Printf("var KeyTypes = []KeyType{\n")
	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		functionDefinition := computerDefinition.Functions[functionName]
		lookupKind := "LookupPerKey"
		if v := functionDefinition.IsLookup; v != nil {
			lookupKind = "NotLookup"
			if *v {
				lookupKind = "Lookup"
			}
		}
		fmt.Printf(
			"\t{Name: %#v, Type: (pb.%s_KeyView{}).Type(), LookupKind: %s, IsImpure: %t, IsTree: %t, IsFootprintLeaf: %t},\n",
			functionName,
			getMessageName(functionName),
			lookupKind,
			functionDefinition.IsImpure,
			functionDefinition.IsTree,
			functionDefinition.IsFootprintLeaf,
		)
	}
	fmt.Printf("}\n")
}

func main() {
	keyTypesPackage := flag.String("key_types_package", "", "Instead of a computer, print a package with this name that lists the types of the keys of all functions")
	flag.Parse()
	computerDefinitionData, err := os.ReadFile(flag.Arg(0))
	if err != nil {
		log.Fatal("Failed to read computer definition: ", err)
	}
	var computerDefinition computerDefinition
	if err := json.Unmarshal(computerDefinitionData, &computerDefinition); err != nil {
		log.Fatal("Failed to unmarshal computer definition: ", err)
	}
	if *keyTypesPackage != "" {
		printKeyTypesPackage(&computerDefinition, *keyTypesPackage)
		return
	}

	checkImpureFunctions(computerDefinition.Functions)
	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		if functionDefinition := computerDefinition.Functions[functionName]; functionDefinition.IsTree && functionDefinition.KeyContainsReferences {
			log.Fatalf("Function %s is a tree, meaning its keys may not contain references", functionName)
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
		if identifiedBy := functionDefinition.IdentifiedBy; identifiedBy != "" {
			fmt.Printf("\t// Get%sIdentity computes the value of %s from a value\n", functionName, identifiedBy)
			fmt.Printf("\t// of %s. If it cannot be computed, the identity is\n", functionName)
			fmt.Printf("\t// unknown, and false is returned.\n")
			fmt.Printf(
				"\tGet%sIdentity(context.Context, %s, model_core.Message[pb.%s_ValueView, TReference], %sEnvironment[TReference, TMetadata]) (Patched%sValue[TMetadata], bool, error)\n",
				functionName,
				functionDefinition.getKeyType(functionName, false),
				getMessageName(functionName),
				functionName,
				identifiedBy,
			)
		}
		if functionDefinition.IsTree {
			fmt.Printf("\t// Get%sNarrowedFrom returns the key of the path that\n", functionName)
			fmt.Printf("\t// contains the path of a given key, if its value can be\n")
			fmt.Printf("\t// computed from the value of that key.\n")
			fmt.Printf(
				"\tGet%sNarrowedFrom(%s) (%s, bool)\n",
				functionName,
				functionDefinition.getKeyType(functionName, false),
				functionDefinition.getKeyType(functionName, true),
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

	printFunctionPredicate(computerDefinition.Functions, "IsImpure", func(functionName string, functionDefinition functionDefinition) bool {
		return functionDefinition.IsImpure
	})
	printFunctionPredicate(computerDefinition.Functions, "IsTreeKey", func(functionName string, functionDefinition functionDefinition) bool {
		return functionDefinition.IsTree
	})
	printFunctionPredicate(computerDefinition.Functions, "IsFootprintLeaf", func(functionName string, functionDefinition functionDefinition) bool {
		return functionDefinition.IsFootprintLeaf
	})

	fmt.Printf("func (c *typedComputer[TReference, TMetadata]) NarrowedFrom(key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) (model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], bool) {\n")
	fmt.Printf("\tswitch key.Message.GetType().String() {\n")
	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		if !computerDefinition.Functions[functionName].IsTree {
			continue
		}
		fmt.Printf("\tcase keyMessageName%s:\n", functionName)
		fmt.Printf("\t\ttypedKey, err := model_core.NewViewUnmarshaler[pb.%s_KeyView]().Unmarshal(key.Message.GetValue(), key.OutgoingReferences.GetDegree())\n", getMessageName(functionName))
		fmt.Printf("\t\tif err != nil {\n")
		fmt.Printf("\t\t\treturn model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]{}, false\n")
		fmt.Printf("\t\t}\n")
		fmt.Printf("\t\tnarrowedFrom, ok := c.base.Get%sNarrowedFrom(typedKey)\n", functionName)
		fmt.Printf("\t\tif !ok {\n")
		fmt.Printf("\t\t\treturn model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]{}, false\n")
		fmt.Printf("\t\t}\n")
		fmt.Printf("\t\treturn model_core.NewSimpleTopLevelMessage[TReference](protorecord.ToView(model_core.NewTopLevelAny(keyMessageType%s, narrowedFrom))), true\n", functionName)
	}
	fmt.Printf("\tdefault:\n")
	fmt.Printf("\t\treturn model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]{}, false\n")
	fmt.Printf("\t}\n")
	fmt.Printf("}\n")
	identifyingFunctions := map[string]struct{}{}
	for _, functionDefinition := range computerDefinition.Functions {
		if identifiedBy := functionDefinition.IdentifiedBy; identifiedBy != "" {
			identifyingFunctions[identifiedBy] = struct{}{}
		}
	}
	printFunctionPredicate(computerDefinition.Functions, "IdentifiesImpure", func(functionName string, functionDefinition functionDefinition) bool {
		_, ok := identifyingFunctions[functionName]
		return ok
	})

	fmt.Printf("func (c *typedComputer[TReference, TMetadata]) GetIdentity(ctx context.Context, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], value model_core.TopLevelMessage[[]byte, TReference], e evaluation.Environment[TReference, TMetadata]) (evaluation.IdentityKind, model_core.PatchedMessage[protorecord.Built[protorecord.Message], TMetadata], error) {\n")
	fmt.Printf("\tkeyTypeName := key.Message.GetType().String()\n")
	fmt.Printf("\tswitch keyTypeName {\n")
	for _, functionName := range slices.Sorted(maps.Keys(computerDefinition.Functions)) {
		functionDefinition := computerDefinition.Functions[functionName]
		if !functionDefinition.IsImpure {
			continue
		}
		fmt.Printf("\tcase keyMessageName%s:\n", functionName)
		if functionDefinition.IdentifiedBy == "" {
			fmt.Printf("\t\treturn evaluation.IdentityIsValue, model_core.PatchedMessage[protorecord.Built[protorecord.Message], TMetadata]{}, nil\n")
			continue
		}
		fmt.Printf("\t\ttypedKey, err := model_core.NewViewUnmarshaler[pb.%s_KeyView]().Unmarshal(key.Message.GetValue(), key.OutgoingReferences.GetDegree())\n", getMessageName(functionName))
		fmt.Printf("\t\tif err != nil {\n")
		fmt.Printf("\t\t\treturn evaluation.IdentityIsUnknown, model_core.PatchedMessage[protorecord.Built[protorecord.Message], TMetadata]{}, fmt.Errorf(\"failed to decode key %%s: %%w\", keyTypeName, err)\n")
		fmt.Printf("\t\t}\n")
		fmt.Printf("\t\ttypedValue, err := model_core.NewViewUnmarshaler[pb.%s_ValueView]().Unmarshal(value.Message, value.OutgoingReferences.GetDegree())\n", getMessageName(functionName))
		fmt.Printf("\t\tif err != nil {\n")
		fmt.Printf("\t\t\treturn evaluation.IdentityIsUnknown, model_core.PatchedMessage[protorecord.Built[protorecord.Message], TMetadata]{}, fmt.Errorf(\"failed to decode value of key %%s: %%w\", keyTypeName, err)\n")
		fmt.Printf("\t\t}\n")
		fmt.Printf(
			"\t\tm, known, err := c.base.Get%sIdentity(ctx, %s, model_core.Message[pb.%s_ValueView, TReference]{Message: typedValue, OutgoingReferences: value.OutgoingReferences}, &typedEnvironment[TReference, TMetadata]{Environment: e})\n",
			functionName,
			functionDefinition.typedKeyToArgument(functionName),
			getMessageName(functionName),
		)
		fmt.Printf("\t\tif err != nil || !known {\n")
		fmt.Printf("\t\t\treturn evaluation.IdentityIsUnknown, model_core.PatchedMessage[protorecord.Built[protorecord.Message], TMetadata]{}, err\n")
		fmt.Printf("\t\t}\n")
		fmt.Printf("\t\treturn evaluation.IdentityIsIdentifyingValue, model_core.NewPatchedMessage(protorecord.UntypedMessage(m.Message.Build()), m.Patcher), nil\n")
	}
	fmt.Printf("\tdefault:\n")
	fmt.Printf("\t\tpanic(\"key type is not impure\")\n")
	fmt.Printf("\t}\n")
	fmt.Printf("}\n")
}

// printFunctionPredicate prints a method of typedComputer that
// returns whether a key belongs to a function for which a predicate
// holds.
func printFunctionPredicate(functions map[string]functionDefinition, methodName string, predicate func(string, functionDefinition) bool) {
	fmt.Printf("func (c *typedComputer[TReference, TMetadata]) %s(key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference]) bool {\n", methodName)
	fmt.Printf("\tswitch key.Message.GetType().String() {\n")
	for _, functionName := range slices.Sorted(maps.Keys(functions)) {
		if predicate(functionName, functions[functionName]) {
			fmt.Printf("\tcase keyMessageName%s:\n", functionName)
			fmt.Printf("\t\treturn true\n")
		}
	}
	fmt.Printf("\tdefault:\n")
	fmt.Printf("\t\treturn false\n")
	fmt.Printf("\t}\n")
	fmt.Printf("}\n")
}

// checkImpureFunctions validates the declarations of functions that
// are not pure, and of the functions that identify their values.
//
// Values of an impure function are claimed by the builder that
// computes them, and keys depending on them are cached under the
// claim. This is only sound if:
//
//   - Values of impure functions are cached by value, meaning that they
//     are not lookups, and have dependencies.
//   - The claim of an impure key is a function of the key only, meaning
//     that impure functions do not depend on impure functions.
//   - All readers observe the values of an impure function through its
//     identifying function, which is therefore its only reader. As it
//     is computed from the value of the impure function, it is a
//     lookup.
func checkImpureFunctions(functions map[string]functionDefinition) {
	for _, functionName := range slices.Sorted(maps.Keys(functions)) {
		functionDefinition := functions[functionName]
		if !functionDefinition.IsImpure {
			if functionDefinition.IdentifiedBy != "" {
				log.Fatalf("Function %s is pure, meaning it cannot be identified by another function", functionName)
			}
			continue
		}
		if isLookup := functionDefinition.IsLookup; isLookup == nil || *isLookup {
			log.Fatalf("Function %s is not pure, meaning isLookup must be false", functionName)
		}
		if len(functionDefinition.DependsOn) == 0 {
			log.Fatalf("Function %s is not pure, meaning it must have dependencies", functionName)
		}

		visited := map[string]struct{}{}
		pending := slices.Clone(functionDefinition.DependsOn)
		for len(pending) > 0 {
			dependencyName := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			if _, ok := visited[dependencyName]; ok {
				continue
			}
			visited[dependencyName] = struct{}{}
			if functions[dependencyName].IsImpure {
				log.Fatalf("Function %s is not pure, and depends on function %s, which is not pure either", functionName, dependencyName)
			}
			pending = append(pending, functions[dependencyName].DependsOn...)
		}

		if identifiedBy := functionDefinition.IdentifiedBy; identifiedBy != "" {
			identifyingDefinition, ok := functions[identifiedBy]
			if !ok {
				log.Fatalf("Function %s is identified by function %s, which does not exist", functionName, identifiedBy)
			}
			if isLookup := identifyingDefinition.IsLookup; isLookup == nil || !*isLookup || identifyingDefinition.IsImpure {
				log.Fatalf("Function %s is identified by function %s, which must be a pure lookup", functionName, identifiedBy)
			}
			for _, readerName := range slices.Sorted(maps.Keys(functions)) {
				if slices.Contains(functions[readerName].DependsOn, functionName) != (readerName == identifiedBy) {
					log.Fatalf("Function %s is identified by function %s, which must be the only function that depends on it", functionName, identifiedBy)
				}
			}
		}
	}
}
