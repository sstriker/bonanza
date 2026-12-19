package archive

import (
	"bytes"
	"crypto/ed25519"
	"slices"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	messagetype_pb "bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	model_archive_pb "bonanza.build/pkg/proto/model/archive"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	manifestMessageType     = (model_archive_pb.ManifestView{}).Type()
	manifestMessageTypeName = messagetype_pb.Name(manifestMessageType)
)

// Tag whose DAG is contained in a backup.
type Tag struct {
	Key         tag.Key
	SignedValue tag.SignedValue
}

// Manifest of a backup, listing the DAGs that it contains.
type Manifest struct {
	Tags []Tag
	// Roots of DAGs that should be part of the backup, without having
	// a tag that references them.
	UntaggedRoots []object.LocalReference
}

// NewManifestFromContents extracts the manifest from the root object of
// an archive. The signatures of all tags are validated.
func NewManifestFromContents(contents *object.Contents) (*Manifest, error) {
	degree := contents.GetDegree()
	topLevelAny, err := protorecord.Parse[model_core_pb.TopLevelAnyView](contents.GetPayload(), degree)
	if err != nil {
		return nil, util.StatusWrapWithCode(err, codes.InvalidArgument, "Failed to parse top-level message")
	}
	if typeName := topLevelAny.GetType().String(); typeName != manifestMessageTypeName {
		return nil, status.Errorf(codes.InvalidArgument, "Root object contains a message of type %#v, while %#v was expected", typeName, manifestMessageTypeName)
	}
	message, err := protorecord.Parse[model_archive_pb.ManifestView](topLevelAny.GetValue(), degree)
	if err != nil {
		return nil, util.StatusWrapWithCode(err, codes.InvalidArgument, "Failed to parse manifest")
	}

	var manifest Manifest
	for i, tagMessage := range message.GetTags().All() {
		t, err := newTagFromView(model_core.NewMessage[model_archive_pb.Manifest_TagView, object.LocalReference](tagMessage, contents))
		if err != nil {
			return nil, util.StatusWrapf(err, "Invalid tag at index %d", i)
		}
		if i > 0 && manifest.Tags[i-1].Key.Compare(t.Key) >= 0 {
			return nil, status.Errorf(codes.InvalidArgument, "Tags at indices %d and %d are not properly sorted", i-1, i)
		}
		manifest.Tags = append(manifest.Tags, t)
	}
	for i, rootIndex := range message.GetUntaggedRoots().All() {
		root := contents.GetOutgoingReference(int(rootIndex))
		if i > 0 && compareRoots(manifest.UntaggedRoots[i-1], root) >= 0 {
			return nil, status.Errorf(codes.InvalidArgument, "Untagged roots at indices %d and %d are not properly sorted", i-1, i)
		}
		manifest.UntaggedRoots = append(manifest.UntaggedRoots, root)
	}
	return &manifest, nil
}

func newTagFromView(m model_core.Message[model_archive_pb.Manifest_TagView, object.LocalReference]) (Tag, error) {
	key, err := tag.NewKeyFromView(m.Message.GetKey())
	if err != nil {
		return Tag{}, util.StatusWrap(err, "Invalid key")
	}
	rootIndex, err := model_core.GetIndexFromReference(m.Message.GetRoot())
	if err != nil {
		return Tag{}, util.StatusWrap(err, "Invalid root")
	}
	timestamp, ok := m.Message.GetTimestamp().Time()
	if !ok {
		return Tag{}, status.Error(codes.InvalidArgument, "Invalid timestamp")
	}
	value := tag.Value{
		Reference: m.OutgoingReferences.GetOutgoingReference(rootIndex),
		Timestamp: timestamp,
	}
	if epochMessage := m.Message.GetEpoch(); epochMessage.IsSet() {
		epoch, ok := epochMessage.Time()
		if !ok || epoch.Before(time.Unix(0, 0)) {
			return Tag{}, status.Error(codes.InvalidArgument, "Invalid epoch")
		}
		value.Epoch = &epoch
	}
	signature := m.Message.GetSignature()
	if len(signature) != ed25519.SignatureSize {
		return Tag{}, status.Errorf(codes.InvalidArgument, "Signature is %d bytes in size, while %d bytes were expected", len(signature), ed25519.SignatureSize)
	}
	signedValue, err := key.VerifySignature(
		value,
		(*[ed25519.SignatureSize]byte)(signature),
	)
	if err != nil {
		return Tag{}, err
	}
	return Tag{
		Key:         key,
		SignedValue: signedValue,
	}, nil
}

// compareRoots compares roots by the binary form of their references.
func compareRoots(a, b object.LocalReference) int {
	return bytes.Compare(a.GetRawReference(), b.GetRawReference())
}

// ToContents converts the manifest to an object that can be used as the
// root of an archive. The resulting object does not depend on the order
// in which tags and untagged roots are listed.
func (m *Manifest) ToContents(referenceFormat object.ReferenceFormat) (*object.Contents, error) {
	tags := slices.SortedFunc(slices.Values(m.Tags), func(a, b Tag) int { return a.Key.Compare(b.Key) })
	for i := 1; i < len(tags); i++ {
		if tags[i-1].Key == tags[i].Key {
			return nil, status.Errorf(codes.InvalidArgument, "Multiple tags have key hash %x", tags[i].Key.Hash)
		}
	}
	untaggedRoots := slices.SortedFunc(slices.Values(m.UntaggedRoots), compareRoots)
	for i := 1; i < len(untaggedRoots); i++ {
		if untaggedRoots[i-1] == untaggedRoots[i] {
			return nil, status.Errorf(codes.InvalidArgument, "Multiple untagged roots have reference %s", untaggedRoots[i])
		}
	}

	createdObject, err := model_core.MarshalAndEncodeDeterministic(
		model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.NoopReferenceMetadata]) protorecord.Built[model_core_pb.TopLevelAnyView] {
			addRoot := func(root object.LocalReference) *model_core_pb.Reference {
				return patcher.AddReference(model_core.MetadataEntry[model_core.NoopReferenceMetadata]{
					LocalReference: root,
				})
			}
			tagMessages := make([]protorecord.Built[model_archive_pb.Manifest_TagView], 0, len(tags))
			for _, t := range tags {
				tagMessage := (&model_archive_pb.Manifest_TagBuilder{}).
					SetKey(t.Key.ToBuilder().Build()).
					SetRoot(addRoot(t.SignedValue.Value.Reference)).
					SetTimestamp(wellknown.NewTimestampBuilderFromTime(t.SignedValue.Value.Timestamp).Build()).
					SetSignature(t.SignedValue.Signature[:])
				if epoch := t.SignedValue.Value.Epoch; epoch != nil {
					tagMessage.SetEpoch(wellknown.NewTimestampBuilderFromTime(*epoch).Build())
				}
				tagMessages = append(tagMessages, tagMessage.Build())
			}
			untaggedRootReferences := make([]*model_core_pb.Reference, 0, len(untaggedRoots))
			for _, root := range untaggedRoots {
				untaggedRootReferences = append(untaggedRootReferences, addRoot(root))
			}
			return model_core.NewTopLevelAny(
				manifestMessageType,
				(&model_archive_pb.ManifestBuilder{}).
					SetTags(protorecord.BuildRepeatedMessage(tagMessages...)).
					SetUntaggedRoots(protorecord.BuildRepeatedLink(untaggedRootReferences...)).
					Build(),
			)
		}),
		referenceFormat,
		model_encoding.NewChainedDeterministicBinaryEncoder(nil),
	)
	if err != nil {
		return nil, util.StatusWrap(err, "Failed to create manifest object")
	}
	return createdObject.Value.Contents, nil
}
