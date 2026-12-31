package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	messagetype_pb "bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func newTestKey(keyType interface {
	Type() protorecord.Built[messagetype_pb.TypeView]
}, key protorecord.PayloadBuilder,
) model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, model_core.CreatedObjectTree] {
	return model_core.NewSimpleTopLevelMessage[model_core.CreatedObjectTree](
		protorecord.ToView(model_core.NewTopLevelAny(keyType.Type(), key)),
	)
}

func TestNarrowedFrom(t *testing.T) {
	ctrl := gomock.NewController(t)
	computer := model_analysis.NewTypedComputer(newBaseComputerTester(ctrl).computer)

	sourceTreeKey := func(path string) model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, model_core.CreatedObjectTree] {
		return newTestKey(model_analysis_pb.SourceTree_KeyView{}, (&model_analysis_pb.SourceTree_KeyBuilder{}).SetPath(path))
	}
	keyReference := func(key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, model_core.CreatedObjectTree]) object.LocalReference {
		return util.Must(model_core.ComputeTopLevelMessageReference(key, object.SHA256V1ReferenceFormat))
	}

	t.Run("PathInsideRepo", func(t *testing.T) {
		// A path is narrowed from its parent directory, whose
		// key is the one that computing the path requests.
		for path, parentPath := range map[string]string{
			"myrepo+/dir/file": "myrepo+/dir",
			"myrepo+/dir":      "myrepo+",
		} {
			key := sourceTreeKey(path)
			require.True(t, computer.GetKeyProperties(key).IsTree, path)
			parent, ok := computer.NarrowedFrom(key)
			require.True(t, ok, path)
			require.Equal(t, keyReference(sourceTreeKey(parentPath)), keyReference(parent), path)
		}
	})

	t.Run("NotNarrowed", func(t *testing.T) {
		// The roots of repos are fetched, and paths on the repo
		// platform are captured.
		for _, path := range []string{
			"myrepo+",
			"copied_from_repo_platform/usr/bin",
		} {
			key := sourceTreeKey(path)
			require.True(t, computer.GetKeyProperties(key).IsTree, path)
			_, ok := computer.NarrowedFrom(key)
			require.False(t, ok, path)
		}
	})

	t.Run("OtherFunctions", func(t *testing.T) {
		key := newTestKey(model_analysis_pb.Package_KeyView{}, (&model_analysis_pb.Package_KeyBuilder{}).SetLabel("@@a+//b"))
		require.False(t, computer.GetKeyProperties(key).IsTree)
		_, ok := computer.NarrowedFrom(key)
		require.False(t, ok)
	})

	t.Run("FootprintLeaves", func(t *testing.T) {
		require.True(t, computer.GetKeyProperties(newTestKey(model_analysis_pb.FilesInPackage_KeyView{}, (&model_analysis_pb.FilesInPackage_KeyBuilder{}).SetPackage("@@a+//b"))).IsFootprintLeaf)
		require.True(t, computer.GetKeyProperties(newTestKey(model_analysis_pb.PackagesAtAndBelow_KeyView{}, (&model_analysis_pb.PackagesAtAndBelow_KeyBuilder{}).SetBasePackage("@@a+//b"))).IsFootprintLeaf)
		require.False(t, computer.GetKeyProperties(newTestKey(model_analysis_pb.Package_KeyView{}, (&model_analysis_pb.Package_KeyBuilder{}).SetLabel("@@a+//b"))).IsFootprintLeaf)
		require.False(t, computer.GetKeyProperties(sourceTreeKey("myrepo+/dir")).IsFootprintLeaf)
	})
}
