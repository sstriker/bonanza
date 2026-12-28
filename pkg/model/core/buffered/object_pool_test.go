package buffered_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/buffered"
	dag_pb "bonanza.build/pkg/proto/storage/dag"
	object_pb "bonanza.build/pkg/proto/storage/object"
	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/eviction"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpc_status "google.golang.org/grpc/status"

	"go.uber.org/mock/gomock"
)

// testClock is a clock whose current time is set by tests.
type testClock struct {
	clock.Clock
	now atomic.Int64
}

func (c *testClock) Now() time.Time {
	return time.Unix(c.now.Load(), 0)
}

var testNamespace = object.Namespace{
	InstanceName:    util.Must(object.NewInstanceName("hello")),
	ReferenceFormat: object.SHA256V1ReferenceFormat,
}

// objectPoolHarness holds an ObjectPool for which SendQueuedObjects()
// is running in the background. Tests act as the server by reading
// requests and injecting responses through channels.
//
// As the pool calls Send() and Recv() from separate goroutines, the
// mocked stream is backed by channels, as opposed to having tests set
// up an ordered list of expectations. This ensures that Recv() blocks
// until the test provides the next response.
type objectPoolHarness struct {
	t             *testing.T
	pool          *buffered.ObjectPool
	objectManager model_core.ObjectManager[buffered.Reference, buffered.ReferenceMetadata]
	requests      chan *dag_pb.UploadDagsRequest
	responses     chan *dag_pb.UploadDagsResponse
	cancel        context.CancelFunc
	errChan       chan error

	// Monitor of the objects that are captured.
	monitor *MockCreatedObjectMonitor
}

// newObjectPoolHarness creates an ObjectPool and calls
// SendQueuedObjects(). The handshake is performed after
// beforeHandshake is called. This allows tests to capture objects
// before any of them are sent, making the order in which DAGs are
// initiated deterministic.
func newObjectPoolHarness(t *testing.T, ctrl *gomock.Controller, limit object.Limit, maximumUnfinalizedDAGsCount uint32, beforeHandshake func(h *objectPoolHarness)) *objectPoolHarness {
	pool := buffered.NewObjectPool(limit, eviction.NewLRUSet[object.LocalReference]())
	h := &objectPoolHarness{
		t:             t,
		pool:          pool,
		objectManager: buffered.NewObjectManager(pool),
		requests:      make(chan *dag_pb.UploadDagsRequest),
		responses:     make(chan *dag_pb.UploadDagsResponse, 100),
		errChan:       make(chan error, 1),
		monitor:       NewMockCreatedObjectMonitor(ctrl),
	}

	stream := NewMockUploader_UploadDagsClient(ctrl)
	var streamCtx context.Context
	client := NewMockUploaderClient(ctrl)
	client.EXPECT().UploadDags(gomock.Any()).DoAndReturn(
		func(ctx context.Context, opts ...grpc.CallOption) (dag_pb.Uploader_UploadDagsClient, error) {
			streamCtx = ctx
			return stream, nil
		},
	)
	stream.EXPECT().Send(gomock.Any()).DoAndReturn(
		func(request *dag_pb.UploadDagsRequest) error {
			select {
			case h.requests <- request:
				return nil
			case <-streamCtx.Done():
				return util.StatusFromContext(streamCtx)
			}
		},
	).AnyTimes()
	stream.EXPECT().Recv().DoAndReturn(
		func() (*dag_pb.UploadDagsResponse, error) {
			select {
			case response := <-h.responses:
				return response, nil
			case <-streamCtx.Done():
				return nil, util.StatusFromContext(streamCtx)
			}
		},
	).AnyTimes()

	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go func() {
		h.errChan <- pool.SendQueuedObjects(ctx, client, testNamespace)
	}()

	testutil.RequireEqualProto(t, dag_pb.UploadDagsRequest_builder{
		Handshake: dag_pb.UploadDagsRequest_Handshake_builder{
			Namespace: object_pb.Namespace_builder{
				InstanceName:    "hello",
				ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
			}.Build(),
		}.Build(),
	}.Build(), h.expectRequest())

	if beforeHandshake != nil {
		beforeHandshake(h)
	}

	h.respond(dag_pb.UploadDagsResponse_builder{
		Handshake: dag_pb.UploadDagsResponse_Handshake_builder{
			MaximumUnfinalizedDagsCount: maximumUnfinalizedDAGsCount,
		}.Build(),
	}.Build())
	return h
}

func (h *objectPoolHarness) capture(contents *object.Contents) buffered.Reference {
	metadataEntry, err := model_core.CreatedObject[buffered.ReferenceMetadata]{
		Contents: contents,
		Monitor:  h.monitor,
	}.Capture(context.Background(), h.objectManager)
	require.NoError(h.t, err)
	return h.objectManager.ReferenceObject(metadataEntry)
}

func (h *objectPoolHarness) expectRequest() *dag_pb.UploadDagsRequest {
	select {
	case request := <-h.requests:
		return request
	case <-time.After(10 * time.Second):
		h.t.Fatal("Timed out waiting for request")
		return nil
	}
}

func (h *objectPoolHarness) expectNoRequest() {
	select {
	case request := <-h.requests:
		h.t.Fatalf("Received unexpected request: %v", request)
	case <-time.After(100 * time.Millisecond):
	}
}

func (h *objectPoolHarness) expectInitiateDAG(rootReference object.LocalReference) {
	testutil.RequireEqualProto(h.t, dag_pb.UploadDagsRequest_builder{
		InitiateDag: dag_pb.UploadDagsRequest_InitiateDag_builder{
			RootReference: rootReference.GetRawReference(),
		}.Build(),
	}.Build(), h.expectRequest())
}

func (h *objectPoolHarness) requestAndExpectContents(lowestReferenceIndex uint64, contents *object.Contents) {
	h.monitor.EXPECT().ReportWritten(contents.GetSizeBytes())
	h.respond(dag_pb.UploadDagsResponse_builder{
		RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
			LowestReferenceIndex: lowestReferenceIndex,
		}.Build(),
	}.Build())
	testutil.RequireEqualProto(h.t, dag_pb.UploadDagsRequest_builder{
		ProvideObjectContents: dag_pb.UploadDagsRequest_ProvideObjectContents_builder{
			LowestReferenceIndex: lowestReferenceIndex,
			ObjectContents:       contents.GetFullData(),
		}.Build(),
	}.Build(), h.expectRequest())
}

func (h *objectPoolHarness) finalizeObject(lowestReferenceIndex uint64, additionalReferenceIndices uint32, s *status.Status) {
	h.respond(dag_pb.UploadDagsResponse_builder{
		FinalizeObject: dag_pb.UploadDagsResponse_FinalizeObject_builder{
			LowestReferenceIndex:       lowestReferenceIndex,
			AdditionalReferenceIndices: additionalReferenceIndices,
			Status:                     s,
		}.Build(),
	}.Build())
}

func (h *objectPoolHarness) respond(response *dag_pb.UploadDagsResponse) {
	h.responses <- response
}

func (h *objectPoolHarness) requireWritten(reference buffered.Reference) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	exportedReference, err := buffered.ObjectExporter.ExportReference(ctx, reference)
	require.NoError(h.t, err)
	require.Equal(h.t, reference.LocalReference, exportedReference)
}

func (h *objectPoolHarness) requireNotWritten(reference buffered.Reference) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_, err := buffered.ObjectExporter.ExportReference(ctx, reference)
	require.Equal(h.t, codes.DeadlineExceeded, grpc_status.Code(err))
}

// close terminates SendQueuedObjects() gracefully.
func (h *objectPoolHarness) close() {
	h.cancel()
	require.NoError(h.t, <-h.errChan)
}

// notFoundBoundResolver is a BoundResolver for which no tags exist,
// standing in for storage.
type notFoundBoundResolver struct{}

func (notFoundBoundResolver) ResolveTag(ctx context.Context, keyHash [sha256.Size]byte) (buffered.Reference, error) {
	return buffered.Reference{}, grpc_status.Error(codes.NotFound, "Tag not found")
}

func (h *objectPoolHarness) finalizeTag(rootReferenceIndex uint64) {
	h.respond(dag_pb.UploadDagsResponse_builder{
		FinalizeTag: dag_pb.UploadDagsResponse_FinalizeTag_builder{
			RootReferenceIndex: rootReferenceIndex,
		}.Build(),
	}.Build())
}

func mustNewContents(references []object.LocalReference, payload string) *object.Contents {
	// Outgoing references of objects need to be sorted.
	references = slices.Clone(references)
	slices.SortFunc(references, func(a, b object.LocalReference) int {
		return bytes.Compare(a.GetRawReference(), b.GetRawReference())
	})
	return object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, references, []byte(payload))
}

func TestObjectPool(t *testing.T) {
	ctrl := gomock.NewController(t)

	leaf1 := mustNewContents(nil, "Leaf 1")
	leaf2 := mustNewContents(nil, "Leaf 2")
	parent := mustNewContents([]object.LocalReference{leaf1.LocalReference, leaf2.LocalReference}, "Parent")

	t.Run("SingleObject", func(t *testing.T) {
		// Capturing an object should cause it to be uploaded.
		// While uploading, it should be readable from the pool.
		var reference buffered.Reference
		baseObjectReader := NewMockObjectReaderForTesting(ctrl)
		h := newObjectPoolHarness(t, ctrl, object.Unlimited, 10, func(h *objectPoolHarness) {
			reference = h.capture(leaf1)
		})
		objectReader := buffered.NewObjectReader(baseObjectReader, h.pool)

		m, err := objectReader.ReadObject(context.Background(), reference)
		require.NoError(t, err)
		require.Equal(t, []byte("Leaf 1"), m.Message)

		h.expectInitiateDAG(leaf1.LocalReference)
		h.requestAndExpectContents(0, leaf1)
		h.requireNotWritten(reference)
		h.finalizeObject(0, 0, nil)
		h.requireWritten(reference)

		// After writing, the object remains cached.
		m, err = objectReader.ReadObject(context.Background(), reference)
		require.NoError(t, err)
		require.Equal(t, []byte("Leaf 1"), m.Message)

		h.expectNoRequest()
		h.close()
	})

	t.Run("ParentCoversQueuedChildren", func(t *testing.T) {
		// If uploading can't keep up, multiple objects will be
		// queued. The highest object should be used as the
		// root of the DAG. Its children should be removed from
		// the queue as soon as they are assigned a reference
		// index.
		var leaf1Reference, leaf2Reference, parentReference buffered.Reference
		h := newObjectPoolHarness(t, ctrl, object.Unlimited, 1, func(h *objectPoolHarness) {
			leaf1Reference = h.capture(leaf1)
			leaf2Reference = h.capture(leaf2)
			parentReference = h.capture(parent)
		})

		h.expectInitiateDAG(parent.LocalReference)
		h.requestAndExpectContents(0, parent)
		h.expectNoRequest()

		// Children are assigned reference indices in the
		// order in which they appear in the parent.
		firstChild, firstChildReference := leaf1, leaf1Reference
		secondChild, secondChildReference := leaf2, leaf2Reference
		if parent.GetOutgoingReference(0) != leaf1.LocalReference {
			firstChild, firstChildReference = leaf2, leaf2Reference
			secondChild, secondChildReference = leaf1, leaf1Reference
		}
		h.requestAndExpectContents(1, firstChild)
		h.requestAndExpectContents(2, secondChild)
		h.finalizeObject(1, 0, nil)
		h.requireWritten(firstChildReference)
		h.requireNotWritten(parentReference)
		h.finalizeObject(2, 0, nil)
		h.requireWritten(secondChildReference)
		h.finalizeObject(0, 0, nil)
		h.requireWritten(parentReference)

		// The children should not be uploaded separately.
		h.expectNoRequest()
		h.close()
	})

	t.Run("RequestObjectChildren", func(t *testing.T) {
		// The server may request that the children of an
		// object are assigned reference indices, without the
		// object's contents being sent. Only objects whose
		// contents are sent should be reported as written.
		var leaf1Reference, leaf2Reference, parentReference buffered.Reference
		h := newObjectPoolHarness(t, ctrl, object.Unlimited, 1, func(h *objectPoolHarness) {
			leaf1Reference = h.capture(leaf1)
			leaf2Reference = h.capture(leaf2)
			parentReference = h.capture(parent)
		})

		h.expectInitiateDAG(parent.LocalReference)
		h.respond(dag_pb.UploadDagsResponse_builder{
			RequestObjectChildren: dag_pb.UploadDagsResponse_RequestObjectChildren_builder{
				LowestReferenceIndex: 0,
			}.Build(),
		}.Build())
		testutil.RequireEqualProto(t, dag_pb.UploadDagsRequest_builder{
			ProvideObjectChildren: dag_pb.UploadDagsRequest_ProvideObjectChildren_builder{
				LowestReferenceIndex: 0,
			}.Build(),
		}.Build(), h.expectRequest())

		// Both children are assigned reference indices. Only
		// the second child is absent.
		firstChildReference := leaf1Reference
		secondChild, secondChildReference := leaf2, leaf2Reference
		if parent.GetOutgoingReference(1) != leaf2.LocalReference {
			firstChildReference = leaf2Reference
			secondChild, secondChildReference = leaf1, leaf1Reference
		}
		h.finalizeObject(1, 0, nil)
		h.requireWritten(firstChildReference)
		h.requestAndExpectContents(2, secondChild)
		h.finalizeObject(2, 0, nil)
		h.requireWritten(secondChildReference)
		h.finalizeObject(0, 0, nil)
		h.requireWritten(parentReference)
		h.close()
	})

	t.Run("ParentAlreadyExists", func(t *testing.T) {
		// If the server reports that the root of a DAG already
		// exists, its children are also known to exist. Any
		// queued children should be marked as written, without
		// initiating separate DAGs for them.
		var leaf1Reference, leaf2Reference, parentReference buffered.Reference
		h := newObjectPoolHarness(t, ctrl, object.Unlimited, 1, func(h *objectPoolHarness) {
			leaf1Reference = h.capture(leaf1)
			leaf2Reference = h.capture(leaf2)
			parentReference = h.capture(parent)
		})

		h.expectInitiateDAG(parent.LocalReference)
		h.finalizeObject(0, 0, nil)
		h.requireWritten(parentReference)
		h.requireWritten(leaf1Reference)
		h.requireWritten(leaf2Reference)

		h.expectNoRequest()
		h.close()
	})

	t.Run("CollapsedReferenceIndices", func(t *testing.T) {
		// Two parents share the same child. The server may
		// acknowledge both reference indices of the child
		// using a single FinalizeObject message. One of the
		// three DAGs that may be unfinalized is reserved for
		// claims.
		parent1 := mustNewContents([]object.LocalReference{leaf1.LocalReference}, "Parent 1")
		parent2 := mustNewContents([]object.LocalReference{leaf1.LocalReference}, "Parent 2")
		first, second := parent1, parent2
		if first.LocalReference.CompareByHeight(second.LocalReference) < 0 {
			first, second = second, first
		}

		var leaf1Reference, firstReference, secondReference buffered.Reference
		h := newObjectPoolHarness(t, ctrl, object.Unlimited, 3, func(h *objectPoolHarness) {
			leaf1Reference = h.capture(leaf1)
			firstReference = h.capture(first)
			secondReference = h.capture(second)
		})

		h.expectInitiateDAG(first.LocalReference)
		h.expectInitiateDAG(second.LocalReference)
		h.requestAndExpectContents(0, first)
		h.requestAndExpectContents(1, second)
		h.requestAndExpectContents(2, leaf1)
		h.finalizeObject(2, 1, nil)
		h.requireWritten(leaf1Reference)
		h.finalizeObject(0, 0, nil)
		h.finalizeObject(1, 0, nil)
		h.requireWritten(firstReference)
		h.requireWritten(secondReference)

		h.expectNoRequest()
		h.close()
	})

	t.Run("PartiallyCollapsedReferenceIndices", func(t *testing.T) {
		// If the server acknowledges fewer reference indices
		// than known, it should still be able to refer to the
		// remaining ones by their lowest index.
		parent1 := mustNewContents([]object.LocalReference{leaf1.LocalReference}, "Parent 1")
		parent2 := mustNewContents([]object.LocalReference{leaf1.LocalReference}, "Parent 2")
		first, second := parent1, parent2
		if first.LocalReference.CompareByHeight(second.LocalReference) < 0 {
			first, second = second, first
		}

		h := newObjectPoolHarness(t, ctrl, object.Unlimited, 3, func(h *objectPoolHarness) {
			h.capture(leaf1)
			h.capture(first)
			h.capture(second)
		})

		h.expectInitiateDAG(first.LocalReference)
		h.expectInitiateDAG(second.LocalReference)
		h.requestAndExpectContents(0, first)
		h.requestAndExpectContents(1, second)
		h.finalizeObject(2, 0, nil)
		h.finalizeObject(3, 0, nil)
		h.finalizeObject(0, 0, nil)
		h.finalizeObject(1, 0, nil)

		// Sending a FinalizeObject for an index that has
		// already been finalized should cause a failure.
		h.finalizeObject(3, 0, nil)
		require.Equal(t, codes.Internal, grpc_status.Code(<-h.errChan))
	})

	t.Run("FailedFinalizeObject", func(t *testing.T) {
		// If the server fails to write an object,
		// SendQueuedObjects() should return an error. Objects
		// that have not been written should remain unwritten,
		// and the pool should no longer accept objects.
		var reference buffered.Reference
		h := newObjectPoolHarness(t, ctrl, object.Unlimited, 10, func(h *objectPoolHarness) {
			reference = h.capture(leaf1)
		})

		h.expectInitiateDAG(leaf1.LocalReference)
		h.finalizeObject(0, 0, grpc_status.New(codes.Unavailable, "Storage offline").Proto())
		err := <-h.errChan
		require.Equal(t, codes.Unavailable, grpc_status.Code(err))
		require.Contains(t, err.Error(), "Storage offline")

		h.requireNotWritten(reference)

		_, err = model_core.CreatedObject[buffered.ReferenceMetadata]{
			Contents: leaf2,
			Monitor:  h.monitor,
		}.Capture(context.Background(), h.objectManager)
		require.Equal(t, codes.Unavailable, grpc_status.Code(err))
	})

	t.Run("RequestForObjectNotInPool", func(t *testing.T) {
		// Objects that are not in the pool are expected to exist
		// in storage. If the server requests the contents of
		// such an object, this should cause an error, as opposed
		// to reading it from storage or cancelling the upload.
		h := newObjectPoolHarness(t, ctrl, object.Unlimited, 10, func(h *objectPoolHarness) {
			h.capture(parent)
		})

		h.expectInitiateDAG(parent.LocalReference)
		h.requestAndExpectContents(0, parent)
		h.respond(dag_pb.UploadDagsResponse_builder{
			RequestObjectContents: dag_pb.UploadDagsResponse_RequestObjectContents_builder{
				LowestReferenceIndex: 1,
			}.Build(),
		}.Build())
		err := <-h.errChan
		require.Equal(t, codes.Internal, grpc_status.Code(err))
		require.ErrorContains(t, err, "Server requested the contents of object with reference ")
		require.ErrorContains(t, err, ", even though this object was expected to exist")
	})

	t.Run("CaptureLimitAndEviction", func(t *testing.T) {
		// If the pool is full and none of the objects have
		// been written, capturing should block. Once objects
		// have been written, they can be evicted.
		baseObjectReader := NewMockObjectReaderForTesting(ctrl)
		var leaf1Reference buffered.Reference
		h := newObjectPoolHarness(t, ctrl, object.NewLimit(object_pb.Limit_builder{
			Count:     1,
			SizeBytes: 1000,
		}.Build()), 10, func(h *objectPoolHarness) {
			leaf1Reference = h.capture(leaf1)
		})
		objectReader := buffered.NewObjectReader(baseObjectReader, h.pool)

		h.expectInitiateDAG(leaf1.LocalReference)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		_, err := model_core.CreatedObject[buffered.ReferenceMetadata]{
			Contents: leaf2,
			Monitor:  h.monitor,
		}.Capture(ctx, h.objectManager)
		cancel()
		require.Equal(t, codes.DeadlineExceeded, grpc_status.Code(err))

		h.finalizeObject(0, 0, nil)
		h.requireWritten(leaf1Reference)

		// Capturing leaf2 should now succeed, evicting leaf1.
		leaf2Reference := h.capture(leaf2)
		h.expectInitiateDAG(leaf2.LocalReference)

		// Reading leaf1 should now go to storage.
		baseObjectReader.EXPECT().ReadObject(gomock.Any(), leaf1.LocalReference).
			Return(model_core.NewMessage([]byte("Leaf 1"), object.OutgoingReferencesList[object.LocalReference]{}), nil)
		m, err := objectReader.ReadObject(context.Background(), leaf1Reference)
		require.NoError(t, err)
		require.Equal(t, []byte("Leaf 1"), m.Message)

		h.requestAndExpectContents(1, leaf2)
		h.finalizeObject(1, 0, nil)
		h.requireWritten(leaf2Reference)
		h.close()
	})

	t.Run("EvictionSetTouching", func(t *testing.T) {
		// Reading an object that has been written to storage
		// should touch it in the eviction set. With LRU, this
		// causes another object to be evicted first.
		baseObjectReader := NewMockObjectReaderForTesting(ctrl)
		first, second := leaf1, leaf2
		if first.LocalReference.CompareByHeight(second.LocalReference) < 0 {
			first, second = second, first
		}
		var firstReference, secondReference buffered.Reference
		h := newObjectPoolHarness(t, ctrl, object.NewLimit(object_pb.Limit_builder{
			Count:     2,
			SizeBytes: 1000,
		}.Build()), 1, func(h *objectPoolHarness) {
			firstReference = h.capture(first)
			secondReference = h.capture(second)
		})
		objectReader := buffered.NewObjectReader(baseObjectReader, h.pool)

		h.expectInitiateDAG(first.LocalReference)
		h.finalizeObject(0, 0, nil)
		h.requireWritten(firstReference)
		h.expectInitiateDAG(second.LocalReference)
		h.finalizeObject(1, 0, nil)
		h.requireWritten(secondReference)

		// Touch the object that was written first.
		_, err := objectReader.ReadObject(context.Background(), firstReference)
		require.NoError(t, err)

		// Capturing another object should evict the object
		// that was written second.
		leaf3 := mustNewContents(nil, "Leaf 3")
		h.capture(leaf3)
		h.expectInitiateDAG(leaf3.LocalReference)

		_, err = objectReader.ReadObject(context.Background(), firstReference)
		require.NoError(t, err)
		baseObjectReader.EXPECT().ReadObject(gomock.Any(), second.LocalReference).
			Return(model_core.NewMessage(second.GetPayload(), object.OutgoingReferencesList[object.LocalReference]{}), nil)
		_, err = objectReader.ReadObject(context.Background(), secondReference)
		require.NoError(t, err)
		h.close()
	})

	t.Run("ObjectTooLarge", func(t *testing.T) {
		pool := buffered.NewObjectPool(object.NewLimit(object_pb.Limit_builder{
			Count:     10,
			SizeBytes: 3,
		}.Build()), eviction.NewLRUSet[object.LocalReference]())
		_, err := model_core.CreatedObject[buffered.ReferenceMetadata]{
			Contents: leaf1,
			Monitor:  NewMockCreatedObjectMonitor(ctrl),
		}.Capture(context.Background(), buffered.NewObjectManager(pool))
		require.Equal(t, codes.InvalidArgument, grpc_status.Code(err))
	})

	t.Run("UpdateTag", func(t *testing.T) {
		// Tags should be created asynchronously through the
		// same stream. FlushTags() should only complete after
		// receiving FinalizeTag.
		h := newObjectPoolHarness(t, ctrl, object.Unlimited, 10, nil)
		privateKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
		tagUpdater := buffered.NewTagBoundUpdater(h.pool, privateKey, clock.SystemClock)

		require.NoError(t, h.pool.FlushTags(context.Background()))

		var keyHash [32]byte
		keyHash[0] = 42
		require.NoError(t, tagUpdater.UpdateTag(context.Background(), keyHash, buffered.Reference{
			LocalReference: leaf1.LocalReference,
		}))

		request := h.expectRequest()
		initiateDAG := request.GetInitiateDag()
		require.NotNil(t, initiateDAG)
		require.Equal(t, leaf1.LocalReference.GetRawReference(), initiateDAG.GetRootReference())
		require.Equal(t, keyHash[:], initiateDAG.GetRootTag().GetKey().GetHash())

		errChan := make(chan error, 1)
		go func() {
			errChan <- h.pool.FlushTags(context.Background())
		}()

		h.finalizeObject(0, 0, nil)
		select {
		case err := <-errChan:
			t.Fatalf("FlushTags() returned before FinalizeTag was received: %v", err)
		case <-time.After(10 * time.Millisecond):
		}

		h.respond(dag_pb.UploadDagsResponse_builder{
			FinalizeTag: dag_pb.UploadDagsResponse_FinalizeTag_builder{
				RootReferenceIndex: 0,
			}.Build(),
		}.Build())
		require.NoError(t, <-errChan)
		h.close()
	})

	t.Run("TagSignedWhenSent", func(t *testing.T) {
		// Values of tags should be signed when they are sent,
		// as opposed to when they are requested, so that time
		// spent waiting for permission to initiate another DAG
		// does not make them appear older than they are.
		h := newObjectPoolHarness(t, ctrl, object.Unlimited, 1, nil)
		privateKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
		clock := &testClock{}
		clock.now.Store(1000)
		tagUpdater := buffered.NewTagBoundUpdater(h.pool, privateKey, clock)

		h.capture(leaf2)
		h.expectInitiateDAG(leaf2.LocalReference)
		require.NoError(t, tagUpdater.UpdateTag(context.Background(), [32]byte{}, buffered.Reference{
			LocalReference: leaf1.LocalReference,
		}))
		h.expectNoRequest()

		clock.now.Store(2000)
		h.finalizeObject(0, 0, nil)
		rootTag := h.expectRequest().GetInitiateDag().GetRootTag()
		require.Equal(t, int64(2000), rootTag.GetTimestamp().GetSeconds())
		h.close()
	})

	t.Run("UnfinalizedTag", func(t *testing.T) {
		// A tag that waits for permission to initiate another
		// DAG should resolve to its root, without asking
		// storage. Once it is finalized, storage is asked.
		h := newObjectPoolHarness(t, ctrl, object.Unlimited, 1, nil)
		privateKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
		tagUpdater := buffered.NewTagBoundUpdater(h.pool, privateKey, clock.SystemClock)
		tagResolver := buffered.NewTagBoundResolver(notFoundBoundResolver{}, h.pool)
		var keyHash [32]byte
		keyHash[0] = 42

		h.capture(leaf2)
		h.expectInitiateDAG(leaf2.LocalReference)
		require.NoError(t, tagUpdater.UpdateTag(context.Background(), keyHash, buffered.Reference{
			LocalReference: leaf1.LocalReference,
		}))
		h.expectNoRequest()

		reference, err := tagResolver.ResolveTag(context.Background(), keyHash)
		require.NoError(t, err)
		require.Equal(t, leaf1.LocalReference, reference.LocalReference)

		// Other tags are resolved through storage.
		_, err = tagResolver.ResolveTag(context.Background(), [32]byte{})
		require.Equal(t, codes.NotFound, grpc_status.Code(err))

		h.finalizeObject(0, 0, nil)
		require.Equal(t, keyHash[:], h.expectRequest().GetInitiateDag().GetRootTag().GetKey().GetHash())
		reference, err = tagResolver.ResolveTag(context.Background(), keyHash)
		require.NoError(t, err)
		require.Equal(t, leaf1.LocalReference, reference.LocalReference)

		h.finalizeObject(1, 0, nil)
		h.finalizeTag(1)
		require.NoError(t, h.pool.FlushTags(context.Background()))
		_, err = tagResolver.ResolveTag(context.Background(), keyHash)
		require.Equal(t, codes.NotFound, grpc_status.Code(err))
		h.close()
	})

	t.Run("UnfinalizedTagUpdatedTwice", func(t *testing.T) {
		// If a tag is updated once more before it is finalized,
		// it should resolve to the latest root, also after the
		// first update is finalized.
		h := newObjectPoolHarness(t, ctrl, object.Unlimited, 10, nil)
		privateKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
		tagUpdater := buffered.NewTagBoundUpdater(h.pool, privateKey, clock.SystemClock)
		tagResolver := buffered.NewTagBoundResolver(notFoundBoundResolver{}, h.pool)
		var keyHash, otherKeyHash [32]byte
		keyHash[0] = 42
		otherKeyHash[0] = 43

		for i, update := range []struct {
			keyHash   [32]byte
			reference object.LocalReference
		}{
			{keyHash, leaf1.LocalReference},
			{keyHash, leaf2.LocalReference},
			{otherKeyHash, leaf1.LocalReference},
		} {
			require.NoError(t, tagUpdater.UpdateTag(context.Background(), update.keyHash, buffered.Reference{
				LocalReference: update.reference,
			}))
			initiateDAG := h.expectRequest().GetInitiateDag()
			require.Equal(t, update.reference.GetRawReference(), initiateDAG.GetRootReference(), i)
			require.Equal(t, update.keyHash[:], initiateDAG.GetRootTag().GetKey().GetHash(), i)
		}
		reference, err := tagResolver.ResolveTag(context.Background(), keyHash)
		require.NoError(t, err)
		require.Equal(t, leaf2.LocalReference, reference.LocalReference)

		// Finalize the first update of the tag, followed by the
		// other tag. Once the other tag is finalized, both have
		// been processed.
		h.finalizeObject(0, 1, nil)
		h.finalizeTag(0)
		h.finalizeTag(2)
		require.Eventually(t, func() bool {
			_, err := tagResolver.ResolveTag(context.Background(), otherKeyHash)
			return grpc_status.Code(err) == codes.NotFound
		}, 10*time.Second, time.Millisecond)
		reference, err = tagResolver.ResolveTag(context.Background(), keyHash)
		require.NoError(t, err)
		require.Equal(t, leaf2.LocalReference, reference.LocalReference)

		h.finalizeObject(1, 0, nil)
		h.finalizeTag(1)
		require.NoError(t, h.pool.FlushTags(context.Background()))
		_, err = tagResolver.ResolveTag(context.Background(), keyHash)
		require.Equal(t, codes.NotFound, grpc_status.Code(err))
		h.close()
	})

	t.Run("FailedFinalizeTag", func(t *testing.T) {
		// Failures to create tags should be reported by
		// SendQueuedObjects(), and cause FlushTags() to fail.
		// Tags that were not finalized should be resolved
		// through storage afterwards.
		h := newObjectPoolHarness(t, ctrl, object.Unlimited, 10, nil)
		privateKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
		tagUpdater := buffered.NewTagBoundUpdater(h.pool, privateKey, clock.SystemClock)
		tagResolver := buffered.NewTagBoundResolver(notFoundBoundResolver{}, h.pool)

		require.NoError(t, tagUpdater.UpdateTag(context.Background(), [32]byte{}, buffered.Reference{
			LocalReference: leaf1.LocalReference,
		}))
		require.NotNil(t, h.expectRequest().GetInitiateDag())

		h.finalizeObject(0, 0, nil)
		h.respond(dag_pb.UploadDagsResponse_builder{
			FinalizeTag: dag_pb.UploadDagsResponse_FinalizeTag_builder{
				RootReferenceIndex: 0,
				Status:             grpc_status.New(codes.PermissionDenied, "Invalid signature").Proto(),
			}.Build(),
		}.Build())

		err := <-h.errChan
		require.Equal(t, codes.PermissionDenied, grpc_status.Code(err))
		require.Contains(t, err.Error(), "Invalid signature")

		require.Equal(t, codes.PermissionDenied, grpc_status.Code(h.pool.FlushTags(context.Background())))
		require.Equal(t, codes.PermissionDenied, grpc_status.Code(tagUpdater.UpdateTag(context.Background(), [32]byte{}, buffered.Reference{
			LocalReference: leaf1.LocalReference,
		})))
		_, err = tagResolver.ResolveTag(context.Background(), [32]byte{})
		require.Equal(t, codes.NotFound, grpc_status.Code(err))
	})
	t.Run("ClaimTag", func(t *testing.T) {
		// Claims are written with keep_first set, and the
		// caller waits for storage to report which value the
		// tag holds.
		h := newObjectPoolHarness(t, ctrl, object.Unlimited, 10, nil)
		privateKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
		tagUpdater := buffered.NewTagBoundUpdater(h.pool, privateKey, clock.SystemClock)
		var keyHash [32]byte
		keyHash[0] = 42

		// A claim that is kept.
		reference := h.capture(leaf1)
		h.expectInitiateDAG(leaf1.LocalReference)
		type result struct {
			reference buffered.Reference
			err       error
		}
		results := make(chan result, 1)
		go func() {
			kept, err := tagUpdater.ClaimTag(context.Background(), keyHash, reference)
			results <- result{reference: kept, err: err}
		}()
		rootTag := h.expectRequest().GetInitiateDag().GetRootTag()
		require.True(t, rootTag.GetKeepFirst())
		h.requestAndExpectContents(0, leaf1)
		h.finalizeObject(0, 1, nil)
		h.respond(dag_pb.UploadDagsResponse_builder{
			FinalizeTag: dag_pb.UploadDagsResponse_FinalizeTag_builder{
				RootReferenceIndex: 1,
				SignedValue: tag_pb.SignedValue_builder{
					Value: tag_pb.Value_builder{
						Reference: leaf1.LocalReference.GetRawReference(),
						Timestamp: rootTag.GetTimestamp(),
						KeepFirst: true,
					}.Build(),
					Signature: rootTag.GetSignature(),
				}.Build(),
			}.Build(),
		}.Build())
		r := <-results
		require.NoError(t, r.err)
		require.Equal(t, reference, r.reference)

		// A claim that loses to one that was stored before.
		// The reference of the stored claim is returned.
		otherValue := tag.Value{
			Reference: leaf2.LocalReference,
			Timestamp: time.Unix(1000, 0),
			KeepFirst: true,
		}
		otherSignedValue, err := otherValue.Sign(privateKey, keyHash)
		require.NoError(t, err)
		go func() {
			kept, err := tagUpdater.ClaimTag(context.Background(), keyHash, reference)
			results <- result{reference: kept, err: err}
		}()
		require.True(t, h.expectRequest().GetInitiateDag().GetRootTag().GetKeepFirst())
		h.finalizeObject(2, 0, nil)
		h.respond(dag_pb.UploadDagsResponse_builder{
			FinalizeTag: dag_pb.UploadDagsResponse_FinalizeTag_builder{
				RootReferenceIndex: 2,
				SignedValue:        otherSignedValue.ToProto(),
			}.Build(),
		}.Build())
		r = <-results
		require.NoError(t, r.err)
		require.Equal(t, leaf2.LocalReference, r.reference.LocalReference)
		require.NoError(t, h.pool.FlushTags(context.Background()))
		h.close()
	})

	t.Run("ClaimTagPrioritized", func(t *testing.T) {
		// A claim is sent before tags and objects that are
		// queued, and is not blocked by DAGs of objects
		// occupying all other slots.
		h := newObjectPoolHarness(t, ctrl, object.Unlimited, 2, nil)
		privateKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
		tagUpdater := buffered.NewTagBoundUpdater(h.pool, privateKey, clock.SystemClock)

		h.capture(leaf1)
		h.expectInitiateDAG(leaf1.LocalReference)
		h.capture(leaf2)
		require.NoError(t, tagUpdater.UpdateTag(context.Background(), [32]byte{1}, buffered.Reference{
			LocalReference: leaf1.LocalReference,
		}))
		h.expectNoRequest()

		go tagUpdater.ClaimTag(context.Background(), [32]byte{2}, buffered.Reference{
			LocalReference: leaf1.LocalReference,
		})
		require.True(t, h.expectRequest().GetInitiateDag().GetRootTag().GetKeepFirst())
		h.close()
	})

	t.Run("ClaimTagStreamFailure", func(t *testing.T) {
		// If the stream fails, callers waiting for claims are
		// woken up with the error.
		h := newObjectPoolHarness(t, ctrl, object.Unlimited, 10, nil)
		privateKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
		tagUpdater := buffered.NewTagBoundUpdater(h.pool, privateKey, clock.SystemClock)

		errs := make(chan error, 2)
		for i := range 2 {
			go func() {
				_, err := tagUpdater.ClaimTag(context.Background(), [32]byte{byte(i)}, buffered.Reference{
					LocalReference: leaf1.LocalReference,
				})
				errs <- err
			}()
		}
		require.NotNil(t, h.expectRequest().GetInitiateDag())
		h.finalizeObject(0, 0, grpc_status.New(codes.Internal, "Disk on fire").Proto())
		for range 2 {
			require.Equal(t, codes.Internal, grpc_status.Code(<-errs))
		}
		require.Equal(t, codes.Internal, grpc_status.Code(<-h.errChan))
	})
}
