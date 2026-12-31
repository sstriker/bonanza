package analysis

import (
	"context"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
)

func (baseComputer[TReference, TMetadata]) ComputeAnalysisEncodersValue(ctx context.Context, key model_analysis_pb.AnalysisEncoders_KeyView, e AnalysisEncodersEnvironment[TReference, TMetadata]) (PatchedAnalysisEncodersValue[TMetadata], error) {
	buildSpecification := e.GetBuildSpecificationValue(&model_analysis_pb.BuildSpecification_KeyBuilder{})
	if !buildSpecification.IsSet() {
		return PatchedAnalysisEncodersValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	patcher := model_core.NewReferencePatcher[TMetadata]()
	value := &model_analysis_pb.AnalysisEncoders_ValueBuilder{}
	value.SetAnalysisEncoders(model_core.Patch(e, model_core.Nested(buildSpecification, buildSpecification.Message.GetAnalysisEncoders())).Merge(patcher))
	return model_core.NewPatchedMessage(value, patcher), nil
}

// Readers contains ObjectReaders that can be used to follow
// references to objects that are created by analysis functions.
type Readers[TReference any] struct {
	Args                                   model_parser.MessageObjectReader[TReference, list_pb.ListView[model_analysis_pb.TargetActionDefinition_ArgsNodeView]]
	FormattedValues                        model_parser.MessageObjectReader[TReference, list_pb.ListView[model_analysis_pb.Args_FormattedValuesNodeView]]
	AspectParameters                       model_parser.MessageObjectReader[TReference, model_starlark_pb.Struct_FieldsView]
	BuildSettingOverride                   model_parser.MessageObjectReader[TReference, list_pb.ListView[model_starlark_pb.BuildSettingOverrideListView]]
	ConfiguredTargetAction                 model_parser.MessageObjectReader[TReference, list_pb.ListView[model_analysis_pb.ConfiguredTarget_Value_ActionNodeView]]
	ConfiguredTargetOutput                 model_parser.MessageObjectReader[TReference, list_pb.ListView[model_analysis_pb.ConfiguredTarget_Value_OutputNodeView]]
	MacroExpansionContextEntry             model_parser.MessageObjectReader[TReference, list_pb.ListView[model_starlark_pb.MacroExpansionContextListView]]
	MacroInstanceEntry                     model_parser.MessageObjectReader[TReference, list_pb.ListView[model_starlark_pb.MacroExpansionContext_Definition_MacroInstanceNodeView]]
	ModuleExtensionRepoMappingValueMapping model_parser.MessageObjectReader[TReference, list_pb.ListView[model_analysis_pb.ModuleExtensionRepoMapping_Value_RepoMappingNodeView]]
	ModuleExtensionReposValueRepo          model_parser.MessageObjectReader[TReference, list_pb.ListView[model_analysis_pb.ModuleExtensionRepos_Value_RepoNodeView]]
	ModuleExtensionTagClassTag             model_parser.MessageObjectReader[TReference, list_pb.ListView[model_analysis_pb.ModuleExtension_TagClass_TagNodeView]]
	PackageValueTarget                     model_parser.MessageObjectReader[TReference, list_pb.ListView[model_analysis_pb.TargetListView]]
	Path                                   model_parser.MessageObjectReader[TReference, list_pb.ListView[model_analysis_pb.PathNodeView]]
	RegisteredToolchain                    model_parser.MessageObjectReader[TReference, list_pb.ListView[model_analysis_pb.RegisteredToolchainNodeView]]
	RegisteredToolchainType                model_parser.MessageObjectReader[TReference, list_pb.ListView[model_analysis_pb.RegisteredToolchainTypeNodeView]]
	RepoName                               model_parser.MessageObjectReader[TReference, list_pb.ListView[model_analysis_pb.RepoNameListView]]
	TargetActionDefinition                 model_parser.MessageObjectReader[TReference, model_analysis_pb.TargetActionDefinitionView]
	TargetDependencies                     model_parser.MessageObjectReader[TReference, list_pb.ListView[model_analysis_pb.TargetDependenciesListView]]
	TargetFilesToRun                       model_parser.MessageObjectReader[TReference, model_analysis_pb.TargetFilesToRun_ValueView]
	TargetLabel                            model_parser.MessageObjectReader[TReference, list_pb.ListView[model_analysis_pb.TargetLabelListView]]
	TestSuiteTest                          model_parser.MessageObjectReader[TReference, list_pb.ListView[model_starlark_pb.TestSuite_TestNodeView]]
	UsedModuleExtensionsModuleExtension    model_parser.MessageObjectReader[TReference, list_pb.ListView[model_analysis_pb.UsedModuleExtensions_Value_ModuleExtensionNodeView]]
}

// Creators contains MessageObjectCreators that can be used to create
// objects that are created by analysis functions.
type Creators[TMetadata model_core.ReferenceMetadata] struct {
	Args                                   model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.TargetActionDefinition_ArgsNodeView]]
	FormattedValues                        model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.Args_FormattedValuesNodeView]]
	AspectParameters                       model_core.DeterministicMessageObjectCreator[TMetadata, model_starlark_pb.Struct_FieldsView]
	BuildSettingOverride                   model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_starlark_pb.BuildSettingOverrideListView]]
	ConfiguredTargetAction                 model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.ConfiguredTarget_Value_ActionNodeView]]
	ConfiguredTargetOutput                 model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.ConfiguredTarget_Value_OutputNodeView]]
	ModuleExtensionRepoMappingValueMapping model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.ModuleExtensionRepoMapping_Value_RepoMappingNodeView]]
	ModuleExtensionReposValueRepo          model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.ModuleExtensionRepos_Value_RepoNodeView]]
	ModuleExtensionTagClassTag             model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.ModuleExtension_TagClass_TagNodeView]]
	PackageValueTarget                     model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.TargetListView]]
	Path                                   model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.PathNodeView]]
	QueryTarget                            model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.QueryTargetListView]]
	RegisteredToolchain                    model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.RegisteredToolchainNodeView]]
	RegisteredToolchainType                model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.RegisteredToolchainTypeNodeView]]
	RepoName                               model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.RepoNameListView]]
	TargetActionDefinition                 model_core.DeterministicMessageObjectCreator[TMetadata, model_analysis_pb.TargetActionDefinitionView]
	TargetDependencies                     model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.TargetDependenciesListView]]
	TargetFilesToRun                       model_core.DeterministicMessageObjectCreator[TMetadata, model_analysis_pb.TargetFilesToRun_ValueView]
	TargetLabel                            model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.TargetLabelListView]]
	TestSuiteTest                          model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_starlark_pb.TestSuite_TestNodeView]]
	UsedModuleExtensionsModuleExtension    model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.UsedModuleExtensions_Value_ModuleExtensionNodeView]]
}

// Encoders contains readers and creators for accessing and creating
// objects that are created by analysis functions.
type Encoders[TReference any, TMetadata model_core.ReferenceMetadata] struct {
	Readers  Readers[TReference]
	Creators Creators[TMetadata]
}

func (c *baseComputer[TReference, TMetadata]) ComputeAnalysisEncodersObject(value model_core.Message[model_analysis_pb.AnalysisEncoders_ValueView, TReference]) (*Encoders[TReference, TMetadata], error) {
	encoder, err := c.binaryEncoderFactory.NewDeterministicBinaryEncoder(
		value.Message.GetAnalysisEncoders(),
		uint32(c.referenceFormat.GetMaximumObjectSizeBytes()),
	)
	if err != nil {
		return nil, err
	}
	encodedObjectParser := model_parser.NewEncodedObjectParser[TReference](encoder)
	return &Encoders[TReference, TMetadata]{
		Readers: Readers[TReference]{
			Args: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_analysis_pb.TargetActionDefinition_ArgsNodeView]](),
				),
			),
			FormattedValues: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_analysis_pb.Args_FormattedValuesNodeView]](),
				),
			),
			AspectParameters: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, model_starlark_pb.Struct_FieldsView](),
				),
			),
			BuildSettingOverride: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_starlark_pb.BuildSettingOverrideListView]](),
				),
			),
			ConfiguredTargetAction: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_analysis_pb.ConfiguredTarget_Value_ActionNodeView]](),
				),
			),
			ConfiguredTargetOutput: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_analysis_pb.ConfiguredTarget_Value_OutputNodeView]](),
				),
			),
			MacroExpansionContextEntry: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_starlark_pb.MacroExpansionContextListView]](),
				),
			),
			MacroInstanceEntry: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_starlark_pb.MacroExpansionContext_Definition_MacroInstanceNodeView]](),
				),
			),
			ModuleExtensionRepoMappingValueMapping: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_analysis_pb.ModuleExtensionRepoMapping_Value_RepoMappingNodeView]](),
				),
			),
			ModuleExtensionReposValueRepo: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_analysis_pb.ModuleExtensionRepos_Value_RepoNodeView]](),
				),
			),
			ModuleExtensionTagClassTag: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_analysis_pb.ModuleExtension_TagClass_TagNodeView]](),
				),
			),
			PackageValueTarget: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_analysis_pb.TargetListView]](),
				),
			),
			Path: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_analysis_pb.PathNodeView]](),
				),
			),
			RegisteredToolchain: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_analysis_pb.RegisteredToolchainNodeView]](),
				),
			),
			RegisteredToolchainType: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_analysis_pb.RegisteredToolchainTypeNodeView]](),
				),
			),
			RepoName: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_analysis_pb.RepoNameListView]](),
				),
			),
			TargetActionDefinition: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, model_analysis_pb.TargetActionDefinitionView](),
				),
			),
			TargetDependencies: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_analysis_pb.TargetDependenciesListView]](),
				),
			),
			TargetFilesToRun: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, model_analysis_pb.TargetFilesToRun_ValueView](),
				),
			),
			TargetLabel: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_analysis_pb.TargetLabelListView]](),
				),
			),
			TestSuiteTest: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_starlark_pb.TestSuite_TestNodeView]](),
				),
			),
			UsedModuleExtensionsModuleExtension: model_parser.LookupParsedObjectReader(
				c.parsedObjectPoolIngester,
				model_parser.NewChainedObjectParser(
					encodedObjectParser,
					model_parser.NewProtoObjectParser[TReference, list_pb.ListView[model_analysis_pb.UsedModuleExtensions_Value_ModuleExtensionNodeView]](),
				),
			),
		},
		Creators: Creators[TMetadata]{
			Args:                                   model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.TargetActionDefinition_ArgsNodeView]](c.referenceFormat, encoder),
			FormattedValues:                        model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.Args_FormattedValuesNodeView]](c.referenceFormat, encoder),
			AspectParameters:                       model_core.NewDeterministicMessageObjectCreator[TMetadata, model_starlark_pb.Struct_FieldsView](c.referenceFormat, encoder),
			BuildSettingOverride:                   model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_starlark_pb.BuildSettingOverrideListView]](c.referenceFormat, encoder),
			ConfiguredTargetAction:                 model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.ConfiguredTarget_Value_ActionNodeView]](c.referenceFormat, encoder),
			ConfiguredTargetOutput:                 model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.ConfiguredTarget_Value_OutputNodeView]](c.referenceFormat, encoder),
			ModuleExtensionRepoMappingValueMapping: model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.ModuleExtensionRepoMapping_Value_RepoMappingNodeView]](c.referenceFormat, encoder),
			ModuleExtensionReposValueRepo:          model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.ModuleExtensionRepos_Value_RepoNodeView]](c.referenceFormat, encoder),
			ModuleExtensionTagClassTag:             model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.ModuleExtension_TagClass_TagNodeView]](c.referenceFormat, encoder),
			PackageValueTarget:                     model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.TargetListView]](c.referenceFormat, encoder),
			Path:                                   model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.PathNodeView]](c.referenceFormat, encoder),
			QueryTarget:                            model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.QueryTargetListView]](c.referenceFormat, encoder),
			RegisteredToolchain:                    model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.RegisteredToolchainNodeView]](c.referenceFormat, encoder),
			RegisteredToolchainType:                model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.RegisteredToolchainTypeNodeView]](c.referenceFormat, encoder),
			RepoName:                               model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.RepoNameListView]](c.referenceFormat, encoder),
			TargetActionDefinition:                 model_core.NewDeterministicMessageObjectCreator[TMetadata, model_analysis_pb.TargetActionDefinitionView](c.referenceFormat, encoder),
			TargetDependencies:                     model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.TargetDependenciesListView]](c.referenceFormat, encoder),
			TargetFilesToRun:                       model_core.NewDeterministicMessageObjectCreator[TMetadata, model_analysis_pb.TargetFilesToRun_ValueView](c.referenceFormat, encoder),
			TargetLabel:                            model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.TargetLabelListView]](c.referenceFormat, encoder),
			TestSuiteTest:                          model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_starlark_pb.TestSuite_TestNodeView]](c.referenceFormat, encoder),
			UsedModuleExtensionsModuleExtension:    model_core.NewDeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_analysis_pb.UsedModuleExtensions_Value_ModuleExtensionNodeView]](c.referenceFormat, encoder),
		},
	}, nil
}

// getAnalysisEncoders returns readers and creators for accessing and
// creating objects that are created by analysis functions. If they are
// not available yet, ok is set to false.
func getAnalysisEncoders[TReference any, TMetadata model_core.ReferenceMetadata](e AnalysisEncodersObjectGetter[TReference, TMetadata]) (*Encoders[TReference, TMetadata], bool) {
	return e.GetAnalysisEncodersObject(&model_analysis_pb.AnalysisEncoders_KeyBuilder{})
}

// getAnalysisReaders returns readers that can be used to follow
// references to objects that are created by analysis functions. If they
// are not available yet, ok is set to false.
func getAnalysisReaders[TReference any, TMetadata model_core.ReferenceMetadata](e AnalysisEncodersObjectGetter[TReference, TMetadata]) (*Readers[TReference], bool) {
	encoders, ok := getAnalysisEncoders(e)
	if !ok {
		return nil, false
	}
	return &encoders.Readers, true
}
