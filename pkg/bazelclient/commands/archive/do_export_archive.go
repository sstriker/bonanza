package archive

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"os"
	"strings"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/bazelclient/logging"
	"bonanza.build/pkg/crypto"
	model_archive "bonanza.build/pkg/model/archive"
	object_pb "bonanza.build/pkg/proto/storage/object"
	tag_pb "bonanza.build/pkg/proto/storage/tag"
	object_grpc "bonanza.build/pkg/storage/object/grpc"
	object_namespacemapping "bonanza.build/pkg/storage/object/namespacemapping"
	"bonanza.build/pkg/storage/tag"
	tag_grpc "bonanza.build/pkg/storage/tag/grpc"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// DoExportArchive implements the "bazel export-archive" command, which
// copies DAGs of objects and the tags referencing them from storage to a
// Bonanza Archive (BAR). See docs/bar_file_format.md for a description
// of the file format.
func DoExportArchive(args *arguments.ExportArchiveCommand, workspacePath path.Parser) {
	logger := logging.NewLoggerFromFlags(&args.CommonFlags)
	if len(args.Arguments) != 1 {
		logger.Fatal(formatted.Text("The \"export-archive\" command requires the path of the archive to create as its only argument"))
	}
	archivePath := args.Arguments[0]
	if err := exportArchive(
		newInterruptibleContext(),
		newStorageClientFromFlags(logger, &args.CommonFlags, workspacePath),
		archivePath,
		args.ExportArchiveFlags.Root,
		args.ExportArchiveFlags.Tag,
	); err != nil {
		logger.Fatal(formatted.Textf("Failed to export archive %#v: %s", archivePath, err))
	}
}

// parseTag parses the value of the --tag flag.
func parseTag(s string) (tag.Key, error) {
	publicKeyString, keyHashString, ok := strings.Cut(s, ":")
	if !ok {
		return tag.Key{}, status.Error(codes.InvalidArgument, "Missing \":\" separator")
	}
	pkixPublicKey, err := base64.RawURLEncoding.DecodeString(publicKeyString)
	if err != nil {
		return tag.Key{}, util.StatusWrapWithCode(err, codes.InvalidArgument, "Invalid signature public key")
	}
	publicKey, err := crypto.ParsePKIXEd25519PublicKey(pkixPublicKey)
	if err != nil {
		return tag.Key{}, util.StatusWrap(err, "Invalid signature public key")
	}
	keyHash, err := base64.RawURLEncoding.DecodeString(keyHashString)
	if err != nil {
		return tag.Key{}, util.StatusWrapWithCode(err, codes.InvalidArgument, "Invalid key hash")
	}
	if len(keyHash) != sha256.Size {
		return tag.Key{}, status.Errorf(codes.InvalidArgument, "Key hash is %d bytes in size, while %d bytes were expected", len(keyHash), sha256.Size)
	}
	return tag.Key{
		SignaturePublicKey: [ed25519.PublicKeySize]byte(publicKey),
		Hash:               [sha256.Size]byte(keyHash),
	}, nil
}

func exportArchive(ctx context.Context, sc *storageClient, archivePath string, roots, tags []string) error {
	if len(roots) == 0 && len(tags) == 0 {
		return status.Error(codes.InvalidArgument, "No DAGs to export were provided using --root or --tag")
	}

	var manifest model_archive.Manifest
	for _, s := range roots {
		rawRoot, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			return util.StatusWrapfWithCode(err, codes.InvalidArgument, "Invalid root %#v", s)
		}
		root, err := sc.namespace.NewLocalReference(rawRoot)
		if err != nil {
			return util.StatusWrapf(err, "Invalid root %#v", s)
		}
		manifest.UntaggedRoots = append(manifest.UntaggedRoots, root)
	}
	resolver := tag_grpc.NewResolver(tag_pb.NewResolverClient(sc.grpcClient), nil)
	for _, s := range tags {
		key, err := parseTag(s)
		if err != nil {
			return util.StatusWrapf(err, "Invalid tag %#v", s)
		}
		signedValue, err := tag.ResolveCompleteTag(ctx, resolver, sc.namespace, key, nil)
		if err != nil {
			return util.StatusWrapf(err, "Failed to resolve tag %#v", s)
		}
		manifest.Tags = append(manifest.Tags, model_archive.Tag{
			Key:         key,
			SignedValue: signedValue,
		})
	}

	// Refuse to overwrite existing files, as these may be the only
	// copy of a backup.
	f, err := os.OpenFile(archivePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
	if err != nil {
		return util.StatusWrap(err, "Failed to create archive")
	}
	err = model_archive.Export(
		ctx,
		f,
		object_namespacemapping.NewNamespaceAddingDownloader(
			object_grpc.NewDownloader(object_pb.NewDownloaderClient(sc.grpcClient)),
			sc.namespace,
		),
		sc.namespace.ReferenceFormat,
		&manifest,
		maximumParentsLimit,
		semaphore.NewWeighted(objectStoreConcurrency),
	)
	if closeErr := f.Close(); err == nil && closeErr != nil {
		err = util.StatusWrap(closeErr, "Failed to close archive")
	}
	if err != nil {
		os.Remove(archivePath)
		return err
	}
	return nil
}
