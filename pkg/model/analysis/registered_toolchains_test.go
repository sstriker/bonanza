package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

// newTestToolchainNode creates a leaf of a B-tree of toolchains.
func newTestToolchainNode(toolchain string) *model_analysis_pb.RegisteredToolchainNodeBuilder {
	return (&model_analysis_pb.RegisteredToolchainNodeBuilder{}).
		SetLeaf((&model_analysis_pb.RegisteredToolchainBuilder{}).
			SetToolchain(toolchain).Build())
}

// newTestToolchainTypeNode creates a leaf of a B-tree of toolchain
// types, containing one or more toolchains.
func newTestToolchainTypeNode(toolchainType string, toolchains ...*model_analysis_pb.RegisteredToolchainNodeBuilder) *model_analysis_pb.RegisteredToolchainTypeNodeBuilder {
	return (&model_analysis_pb.RegisteredToolchainTypeNodeBuilder{}).
		SetLeaf((&model_analysis_pb.RegisteredToolchainTypeBuilder{}).
			SetToolchainType(toolchainType).
			SetToolchains(protorecord.BuildAll(toolchains)).Build())
}

func TestRegisteredToolchains(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	newEnvironment := func() *MockRegisteredToolchainsEnvironmentForTesting {
		e := NewMockRegisteredToolchainsEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(func(reference model_core.CreatedObjectTree) model_core.CreatedObjectTree {
				return reference
			}).
			AnyTimes()
		e.EXPECT().GetRegisteredToolchainPatternsValue(
			eqKey(&model_analysis_pb.RegisteredToolchainPatterns_KeyBuilder{}),
		).Return(testMessageBuilderView[model_analysis_pb.RegisteredToolchainPatterns_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.RegisteredToolchainPatterns_ValueBuilder{}).
			SetTargetPatterns(protorecord.BuildRepeatedString("@@z+//:all", "@@a+//...")))))
		return e
	}
	expectPattern := func(e *MockRegisteredToolchainsEnvironmentForTesting, targetPattern string, value model_core.Message[model_analysis_pb.DeclaredToolchainsForPattern_ValueView, model_core.CreatedObjectTree]) {
		e.EXPECT().GetDeclaredToolchainsForPatternValue(
			eqKey((&model_analysis_pb.DeclaredToolchainsForPattern_KeyBuilder{}).SetTargetPattern(targetPattern)),
		).Return(value)
	}
	compute := func(e *MockRegisteredToolchainsEnvironmentForTesting) (model_core.PatchedMessage[*model_analysis_pb.RegisteredToolchains_ValueBuilder, model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeRegisteredToolchainsValue(
			ctx,
			testBuilderView[model_analysis_pb.RegisteredToolchains_KeyView](&model_analysis_pb.RegisteredToolchains_KeyBuilder{}),
			e,
		)
	}

	t.Run("MissingDependencies", func(t *testing.T) {
		// All target patterns should be requested, even if the
		// toolchains of some of them are not available yet.
		e := newEnvironment()
		expectPattern(e, "@@z+//:all", model_core.Message[model_analysis_pb.DeclaredToolchainsForPattern_ValueView, model_core.CreatedObjectTree]{})
		expectPattern(e, "@@a+//...", model_core.Message[model_analysis_pb.DeclaredToolchainsForPattern_ValueView, model_core.CreatedObjectTree]{})

		_, err := compute(e)
		require.ErrorIs(t, err, evaluation.ErrMissingDependency)
	})

	t.Run("Merge", func(t *testing.T) {
		// Toolchains of the same type should be listed in the
		// order in which the target patterns were registered.
		// Objects holding toolchains should be reused, without
		// being loaded. Types should be sorted.
		toolchainsObject := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[list_pb.ListView[model_analysis_pb.RegisteredToolchainNodeView]] {
			return (&list_pb.ListBuilder[model_analysis_pb.RegisteredToolchainNodeView]{}).SetElements(protorecord.BuildAll([]*model_analysis_pb.RegisteredToolchainNodeBuilder{
				newTestToolchainNode("@@z+//:toolchain1"),
				newTestToolchainNode("@@z+//:toolchain2"),
			})).Build()
		})
		newParent := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredToolchainNodeBuilder {
			return (&model_analysis_pb.RegisteredToolchainNodeBuilder{}).
				SetParent((&model_analysis_pb.RegisteredToolchainNode_ParentBuilder{}).
					SetReference(attachObject(patcher, toolchainsObject).Build()).Build())
		}
		e := newEnvironment()
		expectPattern(e, "@@z+//:all", newBuilderView[model_analysis_pb.DeclaredToolchainsForPattern_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.DeclaredToolchainsForPattern_ValueBuilder {
			return (&model_analysis_pb.DeclaredToolchainsForPattern_ValueBuilder{}).
				SetToolchainTypes(protorecord.BuildAll([]*model_analysis_pb.RegisteredToolchainTypeNodeBuilder{
					newTestToolchainTypeNode("@@t+//:type2", newParent(patcher), newTestToolchainNode("@@z+//:toolchain3")),
					newTestToolchainTypeNode("@@t+//:type3", newTestToolchainNode("@@z+//:toolchain4")),
				}))
		}))
		expectPattern(e, "@@a+//...", newBuilderView[model_analysis_pb.DeclaredToolchainsForPattern_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.DeclaredToolchainsForPattern_ValueBuilder {
			return (&model_analysis_pb.DeclaredToolchainsForPattern_ValueBuilder{}).
				SetToolchainTypes(protorecord.BuildAll([]*model_analysis_pb.RegisteredToolchainTypeNodeBuilder{
					newTestToolchainTypeNode("@@t+//:type1", newTestToolchainNode("@@a+//:toolchain1")),
					newTestToolchainTypeNode("@@t+//:type2", newTestToolchainNode("@@a+//:toolchain2")),
				}))
		}))

		value, err := compute(e)
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredToolchains_ValueBuilder {
			return (&model_analysis_pb.RegisteredToolchains_ValueBuilder{}).
				SetToolchainTypes(protorecord.BuildAll([]*model_analysis_pb.RegisteredToolchainTypeNodeBuilder{
					newTestToolchainTypeNode("@@t+//:type1", newTestToolchainNode("@@a+//:toolchain1")),
					newTestToolchainTypeNode("@@t+//:type2", newParent(patcher), newTestToolchainNode("@@z+//:toolchain3"), newTestToolchainNode("@@a+//:toolchain2")),
					newTestToolchainTypeNode("@@t+//:type3", newTestToolchainNode("@@z+//:toolchain4")),
				}))
		}, value)
	})
}
