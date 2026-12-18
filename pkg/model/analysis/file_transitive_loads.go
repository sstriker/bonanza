package analysis

import (
	"context"
	"errors"
	"fmt"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	"bonanza.build/pkg/starlark/syntax"
)

func (*baseComputer[TReference, TMetadata]) ComputeFileTransitiveLoadsValue(ctx context.Context, key model_analysis_pb.FileTransitiveLoads_KeyView, e FileTransitiveLoadsEnvironment[TReference, TMetadata]) (PatchedFileTransitiveLoadsValue[TMetadata], error) {
	fileLabel, err := label.NewCanonicalLabel(key.GetLabel())
	if err != nil {
		return PatchedFileTransitiveLoadsValue[TMetadata]{}, fmt.Errorf("invalid label: %w", err)
	}
	fileProperties, err := getSourceFileProperties(ctx, e, fileLabel)
	fileReader, gotFileReader := e.GetFileAccessParametersObject(&model_analysis_pb.FileAccessParameters_KeyBuilder{})
	if err != nil {
		return PatchedFileTransitiveLoadsValue[TMetadata]{}, err
	}
	if !gotFileReader {
		return PatchedFileTransitiveLoadsValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	if !fileProperties.IsSet() {
		return model_core.NewSimplePatchedMessage[TMetadata](&model_analysis_pb.FileTransitiveLoads_ValueBuilder{}), nil
	}

	contentsEntry, err := model_filesystem.NewFileContentsEntry(
		model_core.Nested(fileProperties, fileProperties.Message.GetContents()),
	)
	if err != nil {
		return PatchedFileTransitiveLoadsValue[TMetadata]{}, fmt.Errorf("invalid file contents: %w", err)
	}
	contents, err := fileReader.FileReadAll(ctx, contentsEntry, 1<<23)
	if err != nil {
		return PatchedFileTransitiveLoadsValue[TMetadata]{}, err
	}
	f, err := syntax.Parse(fileLabel.String(), contents, syntax.Options{})
	if err != nil {
		return PatchedFileTransitiveLoadsValue[TMetadata]{}, err
	}

	// Obtain the files that are loaded directly, and the files
	// that they load in turn. All of them are requested before
	// returning ErrMissingDependency.
	canonicalPackage := fileLabel.GetCanonicalPackage()
	transitiveLoads := labelSet{}
	missingDependencies := false
	for _, stmt := range f.Stmts {
		loadStmt, ok := stmt.(*syntax.LoadStmt)
		if !ok {
			continue
		}
		module, ok := loadStmt.Module.Value.(string)
		if !ok {
			return PatchedFileTransitiveLoadsValue[TMetadata]{}, errors.New("load() statement does not refer to a string")
		}
		loadLabel, err := canonicalizeLoadLabel(e, canonicalPackage, module)
		if err != nil {
			if errors.Is(err, evaluation.ErrMissingDependency) {
				missingDependencies = true
				continue
			}
			return PatchedFileTransitiveLoadsValue[TMetadata]{}, err
		}
		transitiveLoads[loadLabel] = struct{}{}

		loadedFile := e.GetFileTransitiveLoadsValue((&model_analysis_pb.FileTransitiveLoads_KeyBuilder{}).
			SetLabel(loadLabel.String()))
		if !loadedFile.IsSet() {
			missingDependencies = true
			continue
		}
		if !loadedFile.Message.GetExists() {
			return PatchedFileTransitiveLoadsValue[TMetadata]{}, fmt.Errorf("loaded file %#v does not exist", loadLabel.String())
		}
		for l := range loadedFile.Message.GetTransitiveLoads().Values() {
			canonicalLabel, err := label.NewCanonicalLabel(l)
			if err != nil {
				return PatchedFileTransitiveLoadsValue[TMetadata]{}, fmt.Errorf("invalid label %#v loaded by %#v: %w", l, loadLabel.String(), err)
			}
			transitiveLoads[canonicalLabel] = struct{}{}
		}
	}
	if missingDependencies {
		return PatchedFileTransitiveLoadsValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	transitiveLoadStrings := make([]string, 0, len(transitiveLoads))
	for _, l := range transitiveLoads.sorted() {
		transitiveLoadStrings = append(transitiveLoadStrings, l.String())
	}
	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.FileTransitiveLoads_ValueBuilder{}).
			SetExists(true).
			SetTransitiveLoads(protorecord.BuildRepeatedString(transitiveLoadStrings...)),
	), nil
}

// FileTransitiveLoadsEnvironmentForTesting is used to generate mocks
// for testing ComputeFileTransitiveLoadsValue().
type FileTransitiveLoadsEnvironmentForTesting FileTransitiveLoadsEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
