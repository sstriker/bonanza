package graphanalysis

import (
	"context"
	"sync"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_encoding "bonanza.build/pkg/model/encoding"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	messagetype_pb "bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_graphanalysis_pb "bonanza.build/pkg/proto/model/evaluation/graphanalysis"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/object/bar"

	"github.com/buildbarn/bb-storage/pkg/util"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	recordingArchiveManifestMessageType     = (model_graphanalysis_pb.RecordingArchiveManifestView{}).Type()
	recordingArchiveManifestMessageTypeName = messagetype_pb.Name(recordingArchiveManifestMessageType)

	// recordingArchiveParentsLimit is the maximum number of parent
	// objects and their combined size to hold on to while traversing
	// recordings. As the objects are already in memory, this only
	// needs to be large enough to permit writing the archive.
	recordingArchiveParentsLimit = object.NewLimit(object_pb.Limit_builder{
		Count:     10000,
		SizeBytes: 1 << 26,
	}.Build())
)

// recordingArchiveWriteConcurrency is the maximum number of objects to
// write to the archive in parallel.
const recordingArchiveWriteConcurrency = 10

type recordingArchiveEntry struct {
	name               string
	recordingReference model_core.Decodable[object.LocalReference]
}

// RecordingArchiveWriter can be used to store a series of recordings in
// a Bonanza Archive (BAR). Objects that recordings have in common are
// only stored once.
//
// All objects are held in memory until the archive is written.
type RecordingArchiveWriter struct {
	chunkingParameters chunking.Parameters
	keysCreator        RecordedKeysCreator[model_core.NoopReferenceMetadata]
	recordingCreator   model_core.DeterministicMessageObjectCreator[model_core.NoopReferenceMetadata, model_graphanalysis_pb.RecordingView]
	manifestCreator    model_core.DeterministicMessageObjectCreator[model_core.NoopReferenceMetadata, model_core_pb.TopLevelAnyView]

	objects recordingArchiveObjects
	entries []recordingArchiveEntry
}

// NewRecordingArchiveWriter creates a RecordingArchiveWriter that does
// not contain any recordings. The provided encoder is applied to all
// objects, except for the manifest.
func NewRecordingArchiveWriter(referenceFormat object.ReferenceFormat, encoder model_encoding.DeterministicBinaryEncoder, chunkingParameters chunking.Parameters) *RecordingArchiveWriter {
	return &RecordingArchiveWriter{
		chunkingParameters: chunkingParameters,
		keysCreator:        model_core.NewDeterministicMessageObjectCreator[model_core.NoopReferenceMetadata, list_pb.ListView[model_graphanalysis_pb.RecordedKeysView]](referenceFormat, encoder),
		recordingCreator:   model_core.NewDeterministicMessageObjectCreator[model_core.NoopReferenceMetadata, model_graphanalysis_pb.RecordingView](referenceFormat, encoder),
		manifestCreator: model_core.NewDeterministicMessageObjectCreator[model_core.NoopReferenceMetadata, model_core_pb.TopLevelAnyView](
			referenceFormat,
			model_encoding.NewChainedDeterministicBinaryEncoder(nil),
		),
		objects: recordingArchiveObjects{
			objects: map[object.LocalReference]*object.Contents{},
		},
	}
}

// Append a recording of the outcomes of an evaluation to the archive.
// Evaluations need to be provided in the order in which they were
// performed.
func (w *RecordingArchiveWriter) Append(ctx context.Context, name string, outcomes *Outcomes) error {
	recording, err := NewRecording(
		ctx,
		outcomes,
		btree.Options[model_core.NoopReferenceMetadata]{
			Capturer:           &w.objects,
			ChunkingParameters: w.chunkingParameters,
		},
		w.keysCreator,
	)
	if err != nil {
		return util.StatusWrap(err, "Failed to create recording")
	}
	capturedRecording, err := w.recordingCreator.WriteObject(ctx, &w.objects, model_core.BuildPatched(recording))
	if err != nil {
		return util.StatusWrap(err, "Failed to create and capture recording object")
	}
	w.entries = append(w.entries, recordingArchiveEntry{
		name:               name,
		recordingReference: model_core.CopyDecodable(capturedRecording, capturedRecording.Value.LocalReference),
	})
	return nil
}

// Write all recordings that were appended to a file, which must be
// empty.
func (w *RecordingArchiveWriter) Write(ctx context.Context, f bar.WritableFile) error {
	capturedManifest, err := w.manifestCreator.WriteObject(
		ctx,
		&w.objects,
		model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.NoopReferenceMetadata]) protorecord.Built[model_core_pb.TopLevelAnyView] {
			entries := make([]protorecord.Built[model_graphanalysis_pb.RecordingArchiveManifest_EntryView], 0, len(w.entries))
			for _, entry := range w.entries {
				entries = append(entries, (&model_graphanalysis_pb.RecordingArchiveManifest_EntryBuilder{}).
					SetName(entry.name).
					SetRecordingReference(patcher.AddDecodableReference(model_core.CopyDecodable(
						entry.recordingReference,
						model_core.MetadataEntry[model_core.NoopReferenceMetadata]{
							LocalReference: entry.recordingReference.Value,
						},
					)).Build()).
					Build())
			}
			return model_core.NewTopLevelAny(
				recordingArchiveManifestMessageType,
				(&model_graphanalysis_pb.RecordingArchiveManifestBuilder{}).
					SetEntries(protorecord.BuildRepeatedMessage(entries...)).
					Build(),
			)
		}),
	)
	if err != nil {
		return util.StatusWrap(err, "Failed to create and capture manifest object")
	}
	return bar.Write(
		ctx,
		f,
		&w.objects,
		capturedManifest.Value.LocalReference,
		recordingArchiveParentsLimit,
		semaphore.NewWeighted(recordingArchiveWriteConcurrency),
	)
}

// recordingArchiveObjects holds the objects that are going to be stored
// in an archive.
type recordingArchiveObjects struct {
	lock    sync.Mutex
	objects map[object.LocalReference]*object.Contents
}

var (
	_ model_core.CreatedObjectCapturer[model_core.NoopReferenceMetadata] = (*recordingArchiveObjects)(nil)
	_ object.Downloader[object.LocalReference]                           = (*recordingArchiveObjects)(nil)
)

func (o *recordingArchiveObjects) CaptureCreatedObject(ctx context.Context, createdObject model_core.CreatedObject[model_core.NoopReferenceMetadata]) (model_core.NoopReferenceMetadata, error) {
	o.lock.Lock()
	defer o.lock.Unlock()
	o.objects[createdObject.Contents.GetLocalReference()] = createdObject.Contents
	return model_core.NoopReferenceMetadata{}, nil
}

func (o *recordingArchiveObjects) DownloadObject(ctx context.Context, reference object.LocalReference) (*object.Contents, error) {
	o.lock.Lock()
	defer o.lock.Unlock()
	contents, ok := o.objects[reference]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Object with reference %s was not captured", reference)
	}
	return contents, nil
}
