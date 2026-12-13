package analysis

import (
	"context"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

// fakeTestResultsGathererEnvironment is an implementation of
// testResultsGathererEnvironment that applies incoming edge
// transitions by looking them up in a map, and records the keys of
// TestResult that are requested.
type fakeTestResultsGathererEnvironment struct {
	// Output configurations of incoming edge transitions, keyed by
	// the reference of the input configuration.
	transitions map[object.LocalReference]model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]]

	// Labels and configurations of TestResult keys that were
	// requested.
	requestedTestResults []requestedTestResult
}

type requestedTestResult struct {
	label         string
	configuration object.LocalReference
}

func (fakeTestResultsGathererEnvironment) CaptureCreatedObject(ctx context.Context, createdObject model_core.CreatedObject[model_core.CreatedObjectTree]) (model_core.CreatedObjectTree, error) {
	return model_core.CreatedObjectTree(createdObject), nil
}

func (fakeTestResultsGathererEnvironment) CaptureExistingObject(reference model_core.CreatedObjectTree) model_core.CreatedObjectTree {
	return reference
}

func (fakeTestResultsGathererEnvironment) ReferenceObject(entry model_core.MetadataEntry[model_core.CreatedObjectTree]) model_core.CreatedObjectTree {
	return entry.Metadata
}

func (e *fakeTestResultsGathererEnvironment) GetTargetIncomingEdgeTransitionValue(key model_core.PatchedMessage[*model_analysis_pb.TargetIncomingEdgeTransition_KeyBuilder, model_core.CreatedObjectTree]) model_core.Message[model_analysis_pb.TargetIncomingEdgeTransition_ValueView, model_core.CreatedObjectTree] {
	keyView := model_core.Unpatch(e, model_core.BuildPatched(key)).Decay()
	inputConfiguration := util.Must(model_core.FlattenDecodableReference(model_core.Nested(keyView, keyView.Message.GetConfigurationReference())))
	outputConfiguration, ok := e.transitions[inputConfiguration.Value.GetLocalReference()]
	if !ok {
		panic("unexpected input configuration")
	}
	return model_core.Unpatch(e, model_core.BuildPatched(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetIncomingEdgeTransition_ValueBuilder {
		return (&model_analysis_pb.TargetIncomingEdgeTransition_ValueBuilder{}).
			SetOutputConfigurationReference(attachTestObject(patcher, outputConfiguration).Build())
	}))).Decay()
}

func (e *fakeTestResultsGathererEnvironment) GetTestResultValue(key model_core.PatchedMessage[*model_analysis_pb.TestResult_KeyBuilder, model_core.CreatedObjectTree]) model_core.Message[model_analysis_pb.TestResult_ValueView, model_core.CreatedObjectTree] {
	keyView := model_core.Unpatch(e, model_core.BuildPatched(key)).Decay()
	configuration := util.Must(model_core.FlattenDecodableReference(model_core.Nested(keyView, keyView.Message.GetConfigurationReference())))
	e.requestedTestResults = append(e.requestedTestResults, requestedTestResult{
		label:         keyView.Message.GetLabel(),
		configuration: configuration.Value.GetLocalReference(),
	})
	return model_core.Unpatch(e, model_core.BuildPatched(model_core.NewSimplePatchedMessage[model_core.CreatedObjectTree](
		(&model_analysis_pb.TestResult_ValueBuilder{}).
			SetStatus(model_analysis_pb.TestResult_Value_PASSED),
	))).Decay()
}

// newTestConfiguration creates an object containing a configuration
// that sets the target platform.
func newTestConfiguration(platform string) model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]] {
	return util.Must(
		model_core.NewDeterministicMessageObjectCreator[model_core.CreatedObjectTree, list_pb.ListView[model_starlark_pb.BuildSettingOverrideListView]](
			util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1)),
			model_encoding.NewChainedDeterministicBinaryEncoder(nil),
		).CreateObject(model_core.NewSimplePatchedMessage[model_core.CreatedObjectTree](
			(&list_pb.ListBuilder[model_starlark_pb.BuildSettingOverrideListView]{}).SetElements(protorecord.BuildAll([]*model_starlark_pb.BuildSettingOverrideListBuilder{
				(&model_starlark_pb.BuildSettingOverrideListBuilder{}).
					SetLeaf((&model_starlark_pb.BuildSettingOverrideBuilder{}).
						SetLabel("@@main+//platforms:" + platform).Build()),
			})).Build(),
		)),
	)
}

func attachTestObject(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree], createdObject model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]]) *model_core_pb.DecodableReferenceBuilder {
	return (&model_core_pb.DecodableReferenceBuilder{}).
		SetReference(patcher.AddReference(model_core.MetadataEntry[model_core.CreatedObjectTree]{
			LocalReference: createdObject.Value.GetLocalReference(),
			Metadata:       model_core.CreatedObjectTree(createdObject.Value),
		})).
		SetDecodingParameters(createdObject.GetDecodingParameters())
}

func TestTestResultsGatherer(t *testing.T) {
	configurationA := newTestConfiguration("a")
	configurationB := newTestConfiguration("b")
	configurationC := newTestConfiguration("c")
	newConfigurationReference := func(e *fakeTestResultsGathererEnvironment, configuration model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]]) model_core.Message[model_core_pb.DecodableReferenceView, model_core.CreatedObjectTree] {
		return model_core.Unpatch(e, model_core.BuildPatched(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_core_pb.DecodableReferenceBuilder {
			return attachTestObject(patcher, configuration)
		}))).Decay()
	}
	testLabel := util.Must(label.NewCanonicalLabel("@@main+//foo:test"))
	otherTestLabel := util.Must(label.NewCanonicalLabel("@@main+//foo:other_test"))

	t.Run("SameConfigurationAfterTransition", func(t *testing.T) {
		// If a test is reached through two configurations that
		// transition to the same configuration, it should only
		// be executed and reported once.
		e := &fakeTestResultsGathererEnvironment{
			transitions: map[object.LocalReference]model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]]{
				configurationA.Value.GetLocalReference(): configurationC,
				configurationB.Value.GetLocalReference(): configurationC,
			},
		}
		g := testResultsGatherer[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{environment: e}
		g.addTest(testLabel, newConfigurationReference(e, configurationA))
		g.addTest(testLabel, newConfigurationReference(e, configurationB))
		g.addTest(otherTestLabel, newConfigurationReference(e, configurationB))

		require.False(t, g.missingDependencies)
		require.Equal(t, []requestedTestResult{
			{label: "@@main+//foo:test", configuration: configurationC.Value.GetLocalReference()},
			{label: "@@main+//foo:other_test", configuration: configurationC.Value.GetLocalReference()},
		}, e.requestedTestResults)
		require.Len(t, g.results, 2)
	})

	t.Run("DifferentConfigurationsAfterTransition", func(t *testing.T) {
		// If the configurations remain different after the
		// transition, the test is executed in both.
		e := &fakeTestResultsGathererEnvironment{
			transitions: map[object.LocalReference]model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]]{
				configurationA.Value.GetLocalReference(): configurationA,
				configurationB.Value.GetLocalReference(): configurationC,
			},
		}
		g := testResultsGatherer[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{environment: e}
		g.addTest(testLabel, newConfigurationReference(e, configurationA))
		g.addTest(testLabel, newConfigurationReference(e, configurationB))

		require.False(t, g.missingDependencies)
		require.Equal(t, []requestedTestResult{
			{label: "@@main+//foo:test", configuration: configurationA.Value.GetLocalReference()},
			{label: "@@main+//foo:test", configuration: configurationC.Value.GetLocalReference()},
		}, e.requestedTestResults)
		require.Len(t, g.results, 2)
	})
}
