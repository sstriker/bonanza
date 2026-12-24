package archive_test

import (
	"context"
	"crypto/ed25519"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	model_archive "bonanza.build/pkg/model/archive"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/dag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/object/bar"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// memoryStorage is a simple in-memory storage backend.
type memoryStorage struct {
	lock    sync.Mutex
	objects map[object.LocalReference]*object.Contents
	tags    map[tag.Key]tag.SignedValue
}

func newMemoryStorage() *memoryStorage {
	return &memoryStorage{
		objects: map[object.LocalReference]*object.Contents{},
		tags:    map[tag.Key]tag.SignedValue{},
	}
}

func (s *memoryStorage) add(payload string, children ...object.LocalReference) object.LocalReference {
	contents := object.MustNewContents(object_pb.ReferenceFormat_SHA256_V1, children, []byte(payload))
	s.objects[contents.LocalReference] = contents
	return contents.LocalReference
}

func (s *memoryStorage) DownloadObject(ctx context.Context, reference object.LocalReference) (*object.Contents, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if contents, ok := s.objects[reference]; ok {
		return contents, nil
	}
	return nil, status.Error(codes.NotFound, "Object not found")
}

func (s *memoryStorage) UploadDAG(ctx context.Context, reference object.LocalReference, walker dag.ObjectContentsWalker) error {
	contents, children, err := walker.GetContents(ctx)
	if err != nil {
		return err
	}
	for i, child := range children {
		if err := s.UploadDAG(ctx, contents.GetOutgoingReference(i), child); err != nil {
			return err
		}
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	s.objects[reference] = contents
	return nil
}

func (s *memoryStorage) UploadTaggedDAG(ctx context.Context, namespace struct{}, key tag.Key, signedValue tag.SignedValue, walker dag.ObjectContentsWalker) error {
	if err := s.UploadDAG(ctx, signedValue.Value.Reference, walker); err != nil {
		return err
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	s.tags[key] = signedValue
	return nil
}

func newTag(t *testing.T, seed, hash byte, reference object.LocalReference, keepFirst bool) model_archive.Tag {
	privateKey := ed25519.NewKeyFromSeed(append(make([]byte, 31), seed))
	key := tag.Key{
		SignaturePublicKey: [ed25519.PublicKeySize]byte(privateKey.Public().(ed25519.PublicKey)),
		Hash:               [32]byte{hash},
	}
	value := tag.Value{
		Reference: reference,
		Timestamp: time.Unix(1766044800, 123456789).UTC(),
		KeepFirst: keepFirst,
	}
	signedValue, err := value.Sign(privateKey, key.Hash)
	require.NoError(t, err)
	return model_archive.Tag{
		Key:         key,
		SignedValue: signedValue,
	}
}

func export(t *testing.T, storage *memoryStorage, manifest *model_archive.Manifest) string {
	path := filepath.Join(t.TempDir(), "archive.bar")
	f, err := os.Create(path)
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, model_archive.Export(t.Context(), f, storage, object.SHA256V1ReferenceFormat, manifest, object.Unlimited, semaphore.NewWeighted(10)))
	return path
}

func openReader(t *testing.T, path string) *bar.Reader {
	f, err := os.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	fileInfo, err := f.Stat()
	require.NoError(t, err)
	reader, err := bar.NewReader(f, fileInfo.Size())
	require.NoError(t, err)
	return reader
}

func TestExportAndImport(t *testing.T) {
	source := newMemoryStorage()
	shared := source.add("shared")
	root1 := source.add("root1", shared)
	root2 := source.add("root2", root1)
	root3 := source.add("root3", shared)
	manifest := &model_archive.Manifest{
		Tags: []model_archive.Tag{
			newTag(t, 1, 2, root1, false),
			newTag(t, 1, 1, root2, false),
			// Claims are signed with keep_first set, which
			// the archive must preserve.
			newTag(t, 2, 1, root1, true),
		},
		UntaggedRoots: []object.LocalReference{
			root3,
			shared,
		},
	}
	path := export(t, source, manifest)
	reader := openReader(t, path)

	t.Run("Canonical", func(t *testing.T) {
		// The order in which tags and roots are provided should
		// have no effect on the output.
		reversed := &model_archive.Manifest{
			Tags:          slices.Clone(manifest.Tags),
			UntaggedRoots: slices.Clone(manifest.UntaggedRoots),
		}
		slices.Reverse(reversed.Tags)
		slices.Reverse(reversed.UntaggedRoots)
		expected, err := os.ReadFile(path)
		require.NoError(t, err)
		actual, err := os.ReadFile(export(t, source, reversed))
		require.NoError(t, err)
		require.Equal(t, expected, actual)
	})

	t.Run("Manifest", func(t *testing.T) {
		contents, err := reader.DownloadObject(t.Context(), reader.GetRootReference())
		require.NoError(t, err)
		parsed, err := model_archive.NewManifestFromContents(contents)
		require.NoError(t, err)
		require.ElementsMatch(t, manifest.Tags, parsed.Tags)
		require.ElementsMatch(t, manifest.UntaggedRoots, parsed.UntaggedRoots)
	})

	t.Run("Import", func(t *testing.T) {
		// The manifest itself should not end up in storage.
		destination := newMemoryStorage()
		require.NoError(t, model_archive.Import(t.Context(), reader, destination, 2))
		require.Equal(t, source.objects, destination.objects)
		expectedTags := map[tag.Key]tag.SignedValue{}
		for _, tag := range manifest.Tags {
			expectedTags[tag.Key] = tag.SignedValue
		}
		require.Equal(t, expectedTags, destination.tags)
	})
}

func TestImportUnknownRootType(t *testing.T) {
	// Archives may contain arbitrary DAGs. Only ones that have a
	// manifest can be imported.
	storage := newMemoryStorage()
	root := storage.add("\x00")
	f, err := os.Create(filepath.Join(t.TempDir(), "archive.bar"))
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, bar.Write(t.Context(), f, storage, root, object.Unlimited, semaphore.NewWeighted(1)))
	err = model_archive.Import(t.Context(), openReader(t, f.Name()), newMemoryStorage(), 1)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestManifestDuplicates(t *testing.T) {
	storage := newMemoryStorage()
	root := storage.add("root")
	_, err := (&model_archive.Manifest{
		UntaggedRoots: []object.LocalReference{
			root,
			root,
		},
	}).ToContents(object.SHA256V1ReferenceFormat)
	testutil.RequireEqualStatus(t, status.Errorf(codes.InvalidArgument, "Multiple untagged roots have reference %s", root), err)

	_, err = (&model_archive.Manifest{
		Tags: []model_archive.Tag{newTag(t, 1, 1, root, false), newTag(t, 1, 1, root, false)},
	}).ToContents(object.SHA256V1ReferenceFormat)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestManifestInvalidSignature(t *testing.T) {
	storage := newMemoryStorage()
	invalidTag := newTag(t, 1, 1, storage.add("root"), false)
	invalidTag.SignedValue.Signature[0] ^= 1
	contents, err := (&model_archive.Manifest{Tags: []model_archive.Tag{invalidTag}}).ToContents(object.SHA256V1ReferenceFormat)
	require.NoError(t, err)
	_, err = model_archive.NewManifestFromContents(contents)
	testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Invalid tag at index 0: Invalid signature"), err)
}
