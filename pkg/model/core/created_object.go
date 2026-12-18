package core

import (
	"context"

	"bonanza.build/pkg/storage/dag"
	"bonanza.build/pkg/storage/object"
)

// CreatedObject holds the contents of an object that was created using
// ReferencePatcher. It also holds the metadata that was provided
// to ReferencePatcher.AddReference(), provided in the same order
// as the outgoing references of the created object.
//
// Monitor is notified of events in the lifetime of the object, such as
// it being written to storage. It is always set.
type CreatedObject[TMetadata ReferenceMetadata] struct {
	*object.Contents
	Metadata []TMetadata
	Monitor  CreatedObjectMonitor
}

// CreatedObjectMonitor is notified of events in the lifetime of created
// objects. A single monitor is typically shared by all objects of a
// given type, meaning it may be used to collect metrics per type.
type CreatedObjectMonitor interface {
	// ReportCreated is called by the code that creates an object,
	// after creating it.
	ReportCreated(sizeBytes int)

	// ReportWritten is called when the contents of an object are
	// written to storage, because storage did not have them yet.
	//
	// Implementations of dag.ObjectContentsWalker call this from
	// GetContents(), as they are not notified of the actual write.
	// This is an approximation, as dag.Uploader also calls
	// GetContents() if storage only requests the references of the
	// object's children, and as sending the contents may fail.
	ReportWritten(sizeBytes int)
}

// Capture the contents of a created object, returning the metadata of
// the object in the form of a MetadataEntry[TMetadata], which can be
// provided to ReferencePatcher.AddReference() to let a message
// refer to the object.
//
// Ownership of the metadata of the object's outgoing references is
// transferred to the capturer, even if capturing fails.
func (o CreatedObject[TMetadata]) Capture(ctx context.Context, capturer CreatedObjectCapturer[TMetadata]) (MetadataEntry[TMetadata], error) {
	capturedObject, err := capturer.CaptureCreatedObject(ctx, o)
	if err != nil {
		return MetadataEntry[TMetadata]{}, err
	}
	return MetadataEntry[TMetadata]{
		LocalReference: o.GetLocalReference(),
		Metadata:       capturedObject,
	}, nil
}

// Discard the metadata of the object's outgoing references. This can be
// used by implementations of CreatedObjectCapturer that don't retain
// the metadata, or that fail to capture the object.
func (o CreatedObject[TMetadata]) Discard() {
	for _, metadata := range o.Metadata {
		metadata.Discard()
	}
}

type createdObjectContentsWalker struct {
	dag.ObjectContentsWalker
	monitor CreatedObjectMonitor
}

// NewCreatedObjectContentsWalker creates an ObjectContentsWalker for an
// object that was just created, allowing it to be uploaded. The object
// is reported as being written when its contents are requested.
func NewCreatedObjectContentsWalker(createdObject CreatedObject[dag.ObjectContentsWalker]) dag.ObjectContentsWalker {
	return &createdObjectContentsWalker{
		ObjectContentsWalker: dag.NewSimpleObjectContentsWalker(createdObject.Contents, createdObject.Metadata),
		monitor:              createdObject.Monitor,
	}
}

func (w *createdObjectContentsWalker) GetContents(ctx context.Context) (*object.Contents, []dag.ObjectContentsWalker, error) {
	contents, walkers, err := w.ObjectContentsWalker.GetContents(ctx)
	if err != nil {
		return nil, nil, err
	}
	w.monitor.ReportWritten(len(contents.GetFullData()))
	return contents, walkers, nil
}

// CreatedObjectTree is CreatedObject applied recursively. Namely, it
// can hold the contents of a tree of objects that were created using
// ReferencePatcher in memory.
type CreatedObjectTree CreatedObject[CreatedObjectTree]

var (
	_ ReferenceMetadata         = CreatedObjectTree{}
	_ WalkableReferenceMetadata = CreatedObjectTree{}
	_ object.BasicReference     = CreatedObjectTree{}
)

// Discard any resources owned by the CreatedObjectTree.
func (CreatedObjectTree) Discard() {}

// ToObjectContentsWalker returns an ObjectContentsWalker that allows
// traversing all objects contained in the CreatedObjectTree.
func (t CreatedObjectTree) ToObjectContentsWalker() dag.ObjectContentsWalker {
	return &createdObjectTreeWalker{
		tree: &t,
	}
}

type createdObjectTreeWalker struct {
	tree *CreatedObjectTree
}

func (tw *createdObjectTreeWalker) GetContents(ctx context.Context) (*object.Contents, []dag.ObjectContentsWalker, error) {
	contents := tw.tree.Contents
	metadata := tw.tree.Metadata
	children := make([]dag.ObjectContentsWalker, 0, len(metadata))
	for i := range metadata {
		children = append(children, &createdObjectTreeWalker{
			tree: &metadata[i],
		})
	}

	tw.tree.Monitor.ReportWritten(len(contents.GetFullData()))
	tw.tree = nil
	return contents, children, nil
}

func (tw *createdObjectTreeWalker) Discard() {
	tw.tree = nil
}
