package analysis

import (
	"context"
	"errors"
	"fmt"

	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (baseComputer[TReference, TMetadata]) ComputeFilePropertiesValue(ctx context.Context, key model_analysis_pb.FileProperties_KeyView, e FilePropertiesEnvironment[TReference, TMetadata]) (PatchedFilePropertiesValue[TMetadata], error) {
	canonicalRepo, err := label.NewCanonicalRepo(key.GetCanonicalRepo())
	if err != nil {
		return PatchedFilePropertiesValue[TMetadata]{}, fmt.Errorf("invalid canonical repo: %w", err)
	}

	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	sourceTree := e.GetSourceTreeValue((&model_analysis_pb.SourceTree_KeyBuilder{}).
		SetPath(canonicalRepo.String()))
	if !gotDirectoryReaders || !sourceTree.IsSet() {
		return PatchedFilePropertiesValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// Resolve the path of the file within the source tree of the
	// repo, which also contains any files in other repos that
	// symbolic links may point to.
	filePath := canonicalRepo.String()
	if p := key.GetPath(); p != "" {
		filePath += "/" + p
	}
	componentWalker := newSourceTreeComponentWalker(ctx, directoryReaders.DirectoryEntries, sourceTree)
	if err := path.Resolve(
		path.UNIXFormat.NewParser(filePath),
		path.NewLoopDetectingScopeWalker(path.NewRelativeScopeWalker(componentWalker)),
	); err != nil {
		if status.Code(err) == codes.NotFound {
			return model_core.NewSimplePatchedMessage[TMetadata](
				&model_analysis_pb.FileProperties_ValueBuilder{},
			), nil
		}
		return PatchedFilePropertiesValue[TMetadata]{}, fmt.Errorf("failed to resolve path: %w", err)
	}

	fileProperties := componentWalker.GetCurrentFileProperties()
	if !fileProperties.IsSet() {
		return PatchedFilePropertiesValue[TMetadata]{}, errors.New("path resolves to a directory, while a file was expected")
	}
	patchedFileProperties := model_core.Patch(e, fileProperties)
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.FileProperties_ValueBuilder{}).SetExists(patchedFileProperties.Message),
		patchedFileProperties.Patcher,
	), nil
}
