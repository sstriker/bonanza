package object_test

import (
	"testing"

	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

type traversableObject struct {
	object.LocalReference
	hasUnfinalizedParents bool
}

func (o traversableObject) HasUnfinalizedParents() bool {
	return o.hasUnfinalizedParents
}

func TestTraversalQueue(t *testing.T) {
	q := object.NewTraversalQueue[traversableObject](object.NewLimit(object_pb.Limit_builder{
		Count:     10,
		SizeBytes: 1000,
	}.Build()))
	requireDequeue := func(expected traversableObject) {
		t.Helper()
		actual, ok := q.TryDequeue()
		require.True(t, ok)
		require.Equal(t, expected, actual)
	}
	requireNoDequeue := func() {
		t.Helper()
		_, ok := q.TryDequeue()
		require.False(t, ok)
	}

	require.True(t, q.IsEmpty())
	requireNoDequeue()

	// Dequeue an object that uses up most of the capacity.
	parent := traversableObject{LocalReference: object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000001", 600, 4, 1, 400)}
	q.Enqueue(parent)
	requireDequeue(parent)

	// Enqueue objects both with and without parents. The first one
	// does not fit, even if the capacity for the children of the
	// object above is released. The same holds for child3.
	largeRoot := traversableObject{LocalReference: object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000002", 500, 1, 1, 0)}
	smallRoot := traversableObject{LocalReference: object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000003", 50, 2, 1, 40)}
	child1 := traversableObject{LocalReference: object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000004", 90, 3, 1, 100), hasUnfinalizedParents: true}
	child2 := traversableObject{LocalReference: object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000005", 100, 3, 1, 100), hasUnfinalizedParents: true}
	child3 := traversableObject{LocalReference: object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000006", 400, 3, 1, 100), hasUnfinalizedParents: true}
	child4 := traversableObject{LocalReference: object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000007", 95, 3, 1, 100), hasUnfinalizedParents: true}
	q.Enqueue(child3)
	q.Enqueue(child2)
	q.Enqueue(child1)
	q.Enqueue(smallRoot)
	q.Enqueue(largeRoot)

	// As long as an operation is in progress, no objects may
	// overtake the first one.
	requireNoDequeue()

	// Once there are no more operations, objects with parents may
	// overtake it if they fit. This should not be done for objects
	// without parents, as those would delay the first one without
	// causing any capacity to be released.
	q.ReleaseChildren(parent.LocalReference)
	overtakingObjects := map[traversableObject]struct{}{}
	for range 2 {
		o, ok := q.TryDequeue()
		require.True(t, ok)
		overtakingObjects[o] = struct{}{}
	}
	require.Equal(t, map[traversableObject]struct{}{
		child1: {},
		child2: {},
	}, overtakingObjects)
	requireNoDequeue()

	// Process the children, followed by writing the parent. As the
	// latter is an operation as well, no objects may overtake the
	// first one while it is in progress, even if they fit.
	complete := func(o traversableObject) {
		q.ReleaseChildren(o.LocalReference)
		q.ReleaseParent(o.LocalReference)
	}
	complete(child1)
	q.StartWriting()
	complete(child2)
	q.Enqueue(child4)
	requireNoDequeue()
	q.FinishWriting()
	q.ReleaseParent(parent.LocalReference)

	// All other objects should be dequeued in the regular order.
	requireDequeue(largeRoot)
	complete(largeRoot)
	requireDequeue(smallRoot)
	requireDequeue(child4)
	requireDequeue(child3)
	require.True(t, q.IsEmpty())
}
