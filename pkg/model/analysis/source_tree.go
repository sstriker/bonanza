package analysis

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

func (c *baseComputer[TReference, TMetadata]) ComputeSourceTreeValue(ctx context.Context, key model_analysis_pb.SourceTree_KeyView, e SourceTreeEnvironment[TReference, TMetadata]) (PatchedSourceTreeValue[TMetadata], error) {
	keyPath := key.GetPath()
	if strings.Contains(keyPath, "/") {
		// TODO: Add support for paths inside repos.
		return PatchedSourceTreeValue[TMetadata]{}, errors.New("source trees of paths inside repos are not supported yet")
	}
	canonicalRepo, err := label.NewCanonicalRepo(keyPath)
	if err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("invalid canonical repo: %w", err)
	}
	return c.fetchCanonicalRepo(ctx, canonicalRepo, e)
}

// newSourceTreeComponentWalker creates a ComponentWalker that can be
// used to resolve paths within the root directory of a SourceTree
// value. As the root directory of a SourceTree value is closed, any
// attempt to resolve paths above it is an error.
func newSourceTreeComponentWalker[TReference object.BasicReference](
	ctx context.Context,
	directoryEntriesReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]],
	sourceTree model_core.Message[model_analysis_pb.SourceTree_ValueView, TReference],
) *model_filesystem.DirectoryComponentWalker[TReference] {
	return model_filesystem.NewDirectoryComponentWalker[TReference](
		ctx,
		directoryEntriesReader,
		func() (path.ComponentWalker, error) {
			return nil, errors.New("path resolves to a location above the root of the source tree")
		},
		model_core.Message[model_filesystem_pb.DirectoryReferenceView, TReference]{},
		[]model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], TReference]{
			model_core.Nested(sourceTree, sourceTree.Message.GetRootDirectory()),
		},
	)
}
