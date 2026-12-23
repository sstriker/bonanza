package build

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/bazelclient/logging"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation/graphanalysis"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_core_spill_pb "bonanza.build/pkg/proto/model/core/spill"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newDirectoryEntryForTesting(node *model_filesystem_pb.DirectoryLeaf_NodeBuilder) protorecord.Built[model_filesystem_pb.DirectoryEntryView] {
	return (&model_filesystem_pb.DirectoryEntryBuilder{}).
		SetLeaf((&model_filesystem_pb.DirectoryLeafBuilder{}).SetNode(node.Build()).Build()).
		Build()
}

// newSubdirectoryForTesting returns the entries of a directory that
// contains a single subdirectory.
func newSubdirectoryForTesting(name string, entries ...protorecord.Built[model_filesystem_pb.DirectoryEntryView]) []protorecord.Built[model_filesystem_pb.DirectoryEntryView] {
	return []protorecord.Built[model_filesystem_pb.DirectoryEntryView]{
		(&model_filesystem_pb.DirectoryEntryBuilder{}).
			SetLeaf((&model_filesystem_pb.DirectoryLeafBuilder{}).
				SetDirectoryContents((&list_pb.ListBuilder[model_filesystem_pb.DirectoryEntryView]{}).
					SetElements(protorecord.BuildRepeatedMessage(entries...)).
					Build()).
				Build()).
			Build(),
		newDirectoryEntryForTesting((&model_filesystem_pb.DirectoryLeaf_NodeBuilder{}).
			SetName(name).
			SetDirectory((&model_filesystem_pb.DirectoryPropertiesBuilder{}).Build())),
	}
}

func newSymlinkForTesting(name, target string) protorecord.Built[model_filesystem_pb.DirectoryEntryView] {
	return newDirectoryEntryForTesting((&model_filesystem_pb.DirectoryLeaf_NodeBuilder{}).
		SetName(name).
		SetSymlink((&model_filesystem_pb.SymlinkPropertiesBuilder{}).SetTarget(target).Build()))
}

// newFileForTesting returns a file consisting of a single hole, as that
// doesn't require any chunks to be present in storage.
func newFileForTesting(name string, sizeBytes uint64, isExecutable bool) protorecord.Built[model_filesystem_pb.DirectoryEntryView] {
	properties := (&model_filesystem_pb.FilePropertiesBuilder{}).SetIsExecutable(isExecutable)
	if sizeBytes > 0 {
		properties.SetContents((&model_filesystem_pb.FileContentsBuilder{}).
			SetLeaf((&model_filesystem_pb.FilePartBuilder{}).
				SetHole((&wellknown.EmptyBuilder{}).Build()).
				SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).SetTotalSizeBytes(sizeBytes).Build()).
				Build()).
			Build())
	}
	return newDirectoryEntryForTesting((&model_filesystem_pb.DirectoryLeaf_NodeBuilder{}).
		SetName(name).
		SetFile(properties.Build()))
}

func newEntriesForTesting(entries ...protorecord.Built[model_filesystem_pb.DirectoryEntryView]) directoryEntries {
	return model_core.NewSimpleMessage[object.LocalReference](
		protorecord.ToView((&list_pb.ListBuilder[model_filesystem_pb.DirectoryEntryView]{}).
			SetElements(protorecord.BuildRepeatedMessage(entries...)).
			Build()).GetElements(),
	)
}

func newOutputsDownloaderForTesting(t *testing.T) (*outputsDownloader, string) {
	destinationPath := filepath.Join(t.TempDir(), "outputs")
	require.NoError(t, os.Mkdir(destinationPath, 0o777))
	destination, err := os.OpenRoot(destinationPath)
	require.NoError(t, err)
	t.Cleanup(func() { destination.Close() })
	return &outputsDownloader{
		logger:          logging.NewConsoleLogger(t.Output(), formatted.WritePlainText),
		referenceFormat: object.SHA256V1ReferenceFormat,
		outcomesReaders: &graphanalysis.OutcomesReaders[object.LocalReference]{},
		fileReader:      model_filesystem.NewFileReader[object.LocalReference](nil, nil, semaphore.NewWeighted(1)),
		destination:     destination,
		downloadedPaths: map[string]struct{}{},
	}, destinationPath
}

func TestOutputsDownloaderDownloadDirectory(t *testing.T) {
	t.Run("Success", func(t *testing.T) {
		// Outputs whose paths overlap should be merged. Files
		// that are part of multiple outputs should only be
		// written once.
		d, destinationPath := newOutputsDownloaderForTesting(t)
		shared := newFileForTesting("tool", 1000, true)
		require.NoError(t, d.downloadDirectory(t.Context(), newEntriesForTesting(
			newSubdirectoryForTesting("bin", newFileForTesting("empty", 0, false), shared)...,
		), "."))
		require.NoError(t, d.downloadDirectory(t.Context(), newEntriesForTesting(
			newSubdirectoryForTesting("bin", newSymlinkForTesting("link", "tool"), shared)...,
		), "."))

		data, err := os.ReadFile(filepath.Join(destinationPath, "bin", "link"))
		require.NoError(t, err)
		require.Equal(t, make([]byte, 1000), data)
		info, err := os.Stat(filepath.Join(destinationPath, "bin", "tool"))
		require.NoError(t, err)
		require.NotZero(t, info.Mode()&0o100)
		info, err = os.Stat(filepath.Join(destinationPath, "bin", "empty"))
		require.NoError(t, err)
		require.Zero(t, info.Size())
		require.Zero(t, info.Mode()&0o111)
	})

	t.Run("InvalidName", func(t *testing.T) {
		d, _ := newOutputsDownloaderForTesting(t)
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.InvalidArgument, "Directory \".\" contains an entry with invalid name \"../evil\""),
			d.downloadDirectory(t.Context(), newEntriesForTesting(newFileForTesting("../evil", 1, false)), "."),
		)
	})

	t.Run("SymlinkEscape", func(t *testing.T) {
		// Symbolic links created by one output must not cause
		// another one to be written outside the destination.
		d, destinationPath := newOutputsDownloaderForTesting(t)
		outside := t.TempDir()
		require.NoError(t, d.downloadDirectory(t.Context(), newEntriesForTesting(newSymlinkForTesting("dir", outside)), "."))
		require.Error(t, d.downloadDirectory(t.Context(), newEntriesForTesting(
			newSubdirectoryForTesting("dir", newFileForTesting("evil", 1, false))...,
		), "."))
		entries, err := os.ReadDir(outside)
		require.NoError(t, err)
		require.Empty(t, entries)
		target, err := os.Readlink(filepath.Join(destinationPath, "dir"))
		require.NoError(t, err)
		require.Equal(t, outside, target)
	})
}

func TestOutputsDownloaderFindOutputs(t *testing.T) {
	buildKey := model_core.PackAny(
		(model_analysis_pb.BuildResult_KeyView{}).Type(),
		(&model_analysis_pb.BuildResult_KeyBuilder{}).SetQuery("//..."),
	)
	newTargetKey := func(label string) model_core_pb.TopLevelAnyView {
		return model_core.PackAny(
			(model_analysis_pb.TargetCompletion_KeyView{}).Type(),
			(&model_analysis_pb.TargetCompletion_KeyBuilder{}).SetLabel(label),
		)
	}
	newFileKey := func(label string, layout model_analysis_pb.DirectoryLayout) model_core_pb.TopLevelAnyView {
		return model_core.PackAny(
			(model_analysis_pb.FileRoot_KeyView{}).Type(),
			(&model_analysis_pb.FileRoot_KeyBuilder{}).
				SetFile((&model_starlark_pb.FileBuilder{}).SetLabel(label).Build()).
				SetDirectoryLayout(layout),
		)
	}
	newFileValue := func(name string) protorecord.PayloadBuilder {
		return (&model_analysis_pb.FileRoot_ValueBuilder{}).
			SetRootDirectory(protorecord.BuildRepeatedMessage(newFileForTesting(name, 1, false)))
	}
	newKeys := func(keys ...model_core_pb.TopLevelAnyView) protorecord.Built[protorecord.RepeatedMessage[model_evaluation_pb.KeysView]] {
		built := make([]protorecord.Built[model_evaluation_pb.KeysView], 0, len(keys))
		for _, key := range keys {
			built = append(built, (&model_evaluation_pb.KeysBuilder{}).
				SetLeaf((&model_core_pb.AnyBuilder{}).SetValue(protorecord.NewEmbedded(key, noLinks)).Build()).
				Build())
		}
		return protorecord.BuildRepeatedMessage(built...)
	}
	// Creates the outcome of a key. If the value is nil, evaluation
	// of the key failed.
	newEvaluatedKey := func(key model_core_pb.TopLevelAnyView, value protorecord.PayloadBuilder, dependencies []model_core_pb.TopLevelAnyView, nested ...protorecord.Built[model_evaluation_pb.EvaluationsView]) protorecord.Built[model_evaluation_pb.EvaluationsView] {
		evaluation := (&model_evaluation_pb.EvaluationBuilder{}).
			SetDirectVariableDependencyKeys(
				(&model_core_spill_pb.SpillableListBuilder[model_evaluation_pb.EvaluationView, model_evaluation_pb.KeysView]{}).
					SetInline((&list_pb.ListBuilder[model_evaluation_pb.KeysView]{}).SetElements(newKeys(dependencies...)).Build()).
					Build(),
			)
		// Lists of evaluations are sorted by key reference.
		slices.SortFunc(nested, func(a, b protorecord.Built[model_evaluation_pb.EvaluationsView]) int {
			return bytes.Compare(
				protorecord.ToView(a).GetLeaf().GetKeyReference(),
				protorecord.ToView(b).GetLeaf().GetKeyReference(),
			)
		})
		if value != nil {
			evaluation.SetValue((&model_core_pb.OpaqueBuilder{}).
				SetValue(model_core.PackAny((model_core_pb.OpaqueView{}).Type(), value).GetValue()).
				Build())
		}
		return (&model_evaluation_pb.EvaluationsBuilder{}).
			SetLeaf((&model_evaluation_pb.EvaluatedKeyBuilder{}).
				SetKeyReference(util.Must(model_core.ComputeTopLevelMessageReference(
					model_core.NewSimpleTopLevelMessage[object.LocalReference](key),
					object.SHA256V1ReferenceFormat,
				)).GetRawReference()).
				SetGraphlet((&model_evaluation_pb.GraphletBuilder{}).
					SetEvaluation((&model_core_spill_pb.SpillableBuilder[model_evaluation_pb.GraphletView, model_evaluation_pb.EvaluationView]{}).
						SetInline(evaluation.Build()).
						Build()).
					SetDependencyEvaluations((&model_core_spill_pb.SpillableListBuilder[model_evaluation_pb.GraphletView, model_evaluation_pb.EvaluationsView]{}).
						SetInline((&list_pb.ListBuilder[model_evaluation_pb.EvaluationsView]{}).
							SetElements(protorecord.BuildRepeatedMessage(nested...)).
							Build()).
						Build()).
					Build()).
				Build()).
			Build()
	}
	findOutputs := func(t *testing.T, requestedKey model_core_pb.TopLevelAnyView, outcomes ...protorecord.Built[model_evaluation_pb.EvaluationsView]) (*buildOutputs, error) {
		d, _ := newOutputsDownloaderForTesting(t)
		action := protorecord.ToView((&model_evaluation_pb.ActionBuilder{}).SetRequestedKeys(newKeys(requestedKey)).Build())
		outcomesList := protorecord.ToView((&list_pb.ListBuilder[model_evaluation_pb.EvaluationsView]{}).
			SetElements(protorecord.BuildRepeatedMessage(outcomes...)).
			Build())
		return d.findOutputs(
			t.Context(),
			model_core.NewSimpleMessage[object.LocalReference](action.GetRequestedKeys()),
			model_core.NewSimpleMessage[object.LocalReference](outcomesList.GetElements()),
		)
	}
	target := newTargetKey("@@a+//:t")
	const inputRoot = model_analysis_pb.DirectoryLayout_INPUT_ROOT
	file1, file2 := newFileKey("@@a+//:f1", inputRoot), newFileKey("@@a+//:f2", inputRoot)
	runfile := newFileKey("@@a+//:f3", model_analysis_pb.DirectoryLayout_RUNFILES)
	buildValue := &model_analysis_pb.BuildResult_ValueBuilder{}
	targetValue := &model_analysis_pb.TargetCompletion_ValueBuilder{}

	t.Run("NestedAndHoisted", func(t *testing.T) {
		// The first file is nested in the graphlet of the
		// target, while the second is hoisted to that of the
		// build. Files that merely end up in runfiles
		// directories should be ignored.
		outputs, err := findOutputs(t, buildKey, newEvaluatedKey(
			buildKey, buildValue, []model_core_pb.TopLevelAnyView{target},
			newEvaluatedKey(file2, newFileValue("f2"), nil),
			newEvaluatedKey(
				target, targetValue, []model_core_pb.TopLevelAnyView{file1, file2, runfile},
				newEvaluatedKey(file1, newFileValue("f1"), nil),
			),
		))
		require.NoError(t, err)
		require.Zero(t, outputs.unavailable)
		require.Len(t, outputs.roots, 2)
		for i, name := range []string{"f1", "f2"} {
			require.Equal(t, name, outputs.roots[i].Message.At(0).GetLeaf().GetNode().GetName())
		}
	})

	t.Run("PartialResults", func(t *testing.T) {
		outputs, err := findOutputs(t, buildKey, newEvaluatedKey(
			buildKey, nil, []model_core_pb.TopLevelAnyView{target},
			newEvaluatedKey(
				target, nil, []model_core_pb.TopLevelAnyView{file1, file2},
				newEvaluatedKey(file1, newFileValue("f1"), nil),
				newEvaluatedKey(file2, nil, nil),
			),
		))
		require.NoError(t, err)
		require.Len(t, outputs.roots, 1)
		require.Equal(t, 1, outputs.unavailable)
	})

	t.Run("Mismatch", func(t *testing.T) {
		_, err := findOutputs(t, buildKey)
		testutil.RequireEqualStatus(t, status.Error(codes.NotFound, "Results do not contain the outcome of the build, which may be because the action belongs to a different build"), err)
		_, err = findOutputs(t, target)
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Action is not that of a build"), err)
	})
}
