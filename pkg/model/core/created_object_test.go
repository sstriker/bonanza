package core_test

import (
	"context"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/dag"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestCreatedObjectWalkers(t *testing.T) {
	// Objects should be reported as being written when their
	// contents are requested from a walker, but not when the walker
	// is discarded.
	ctx := context.Background()

	child := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, nil, []byte("Child"))
	parent := object.MustNewContents(
		object_pb.ReferenceFormat_SHA256_V1,
		[]object.LocalReference{child.GetLocalReference()},
		[]byte("Parent"),
	)

	newWalkers := map[string]func(t *testing.T, parentMonitor, childMonitor model_core.CreatedObjectMonitor) dag.ObjectContentsWalker{
		"WalkableCreatedObjectCapturer": func(t *testing.T, parentMonitor, childMonitor model_core.CreatedObjectMonitor) dag.ObjectContentsWalker {
			childWalker, err := model_core.WalkableCreatedObjectCapturer.CaptureCreatedObject(ctx, model_core.CreatedObject[dag.ObjectContentsWalker]{
				Contents: child,
				Monitor:  childMonitor,
			})
			require.NoError(t, err)
			parentWalker, err := model_core.WalkableCreatedObjectCapturer.CaptureCreatedObject(ctx, model_core.CreatedObject[dag.ObjectContentsWalker]{
				Contents: parent,
				Metadata: []dag.ObjectContentsWalker{childWalker},
				Monitor:  parentMonitor,
			})
			require.NoError(t, err)
			return parentWalker
		},
		"CreatedObjectTree": func(t *testing.T, parentMonitor, childMonitor model_core.CreatedObjectMonitor) dag.ObjectContentsWalker {
			return model_core.CreatedObjectTree{
				Contents: parent,
				Metadata: []model_core.CreatedObjectTree{{
					Contents: child,
					Monitor:  childMonitor,
				}},
				Monitor: parentMonitor,
			}.ToObjectContentsWalker()
		},
	}
	for name, newWalker := range newWalkers {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			parentMonitor := NewMockCreatedObjectMonitor(ctrl)
			childMonitor := NewMockCreatedObjectMonitor(ctrl)

			newWalker(t, parentMonitor, childMonitor).Discard()

			parentMonitor.EXPECT().ReportWritten(len(parent.GetFullData())).Times(2)
			parentContents, childWalkers, err := newWalker(t, parentMonitor, childMonitor).GetContents(ctx)
			require.NoError(t, err)
			require.Equal(t, parent, parentContents)
			require.Len(t, childWalkers, 1)
			childWalkers[0].Discard()

			_, childWalkers, err = newWalker(t, parentMonitor, childMonitor).GetContents(ctx)
			require.NoError(t, err)
			require.Len(t, childWalkers, 1)
			childMonitor.EXPECT().ReportWritten(len(child.GetFullData()))
			childContents, grandchildWalkers, err := childWalkers[0].GetContents(ctx)
			require.NoError(t, err)
			require.Equal(t, child, childContents)
			require.Empty(t, grandchildWalkers)
		})
	}
}
