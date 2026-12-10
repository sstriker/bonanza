package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/reflection"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_parser "bonanza.build/pkg/model/parser"
	"bonanza.build/pkg/model/render"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	messagetype_pb "bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_core_spill_pb "bonanza.build/pkg/proto/model/core/spill"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/eviction"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeStorage is a simple in-memory object store, in which objects are
// stored without applying any encoding.
type fakeStorage map[object.LocalReference]*object.Contents

func (fs fakeStorage) DownloadObject(ctx context.Context, reference object.GlobalReference) (*object.Contents, error) {
	if contents, ok := fs[reference.LocalReference]; ok {
		return contents, nil
	}
	return nil, status.Error(codes.NotFound, "Object not found")
}

type (
	fakePatcher    = model_core.ReferencePatcher[model_core.NoopReferenceMetadata]
	fakeAny        = model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]
	fakeEvaluation struct {
		key          fakeAny
		value        protorecord.PayloadBuilder
		dependencies []fakeEvaluation
		// Whether evaluations of dependencies are not nested into
		// the graphlet.
		hoisted bool
	}
)

var fakeCapturer = model_core.ExistingObjectCapturerFunc[object.LocalReference, model_core.NoopReferenceMetadata](
	func(object.LocalReference) model_core.NoopReferenceMetadata {
		return model_core.NoopReferenceMetadata{}
	},
)

func fakeStorageStore[TView messagetype_pb.TemplateArgument[TView]](t *testing.T, fs fakeStorage, message model_core.PatchedMessage[protorecord.Built[TView], model_core.NoopReferenceMetadata]) object.LocalReference {
	created, err := model_core.NewDeterministicMessageObjectCreator[model_core.NoopReferenceMetadata, TView](
		object.SHA256V1ReferenceFormat,
		model_encoding.NewChainedDeterministicBinaryEncoder(nil),
	).CreateObject(message)
	require.NoError(t, err)
	reference := created.Value.GetLocalReference()
	fs[reference] = created.Value.Contents
	return reference
}

func (fs fakeStorage) newConfiguration(t *testing.T, settings ...string) object.LocalReference {
	overrides := make([]protorecord.Built[model_starlark_pb.BuildSettingOverrideListView], 0, len(settings))
	for _, setting := range settings {
		label, value, _ := strings.Cut(setting, "=")
		overrides = append(overrides, (&model_starlark_pb.BuildSettingOverrideListBuilder{}).
			SetLeaf((&model_starlark_pb.BuildSettingOverrideBuilder{}).
				SetLabel(label).
				SetValue((&model_starlark_pb.ValueBuilder{}).SetStr((&model_filesystem_pb.MaybeInlineFileContentsBuilder{}).SetContentsInline([]byte(value)).Build()).Build()).
				Build()).
			Build())
	}
	return fakeStorageStore(t, fs, model_core.NewSimplePatchedMessage[model_core.NoopReferenceMetadata](
		(&list_pb.ListBuilder[model_starlark_pb.BuildSettingOverrideListView]{}).
			SetElements(protorecord.BuildRepeatedMessage(overrides...)).
			Build(),
	))
}

func newFakeAny(t *testing.T, builder func(patcher *fakePatcher) protorecord.Built[model_core_pb.TopLevelAnyView]) fakeAny {
	key, _ := model_core.SortAndSetReferences(model_core.MustBuildPatchedMessage(builder))
	return key
}

func newFakeTransitionKey(t *testing.T, label string, configuration object.LocalReference) fakeAny {
	return newFakeAny(t, func(patcher *fakePatcher) protorecord.Built[model_core_pb.TopLevelAnyView] {
		return model_core.NewTopLevelAny(
			(model_analysis_pb.TargetIncomingEdgeTransition_KeyView{}).Type(),
			(&model_analysis_pb.TargetIncomingEdgeTransition_KeyBuilder{}).
				SetLabel(label).
				SetConfigurationReference((&model_core_pb.DecodableReferenceBuilder{}).
					SetReference(patcher.AddReference(model_core.MetadataEntry[model_core.NoopReferenceMetadata]{LocalReference: configuration})).
					Build()),
		)
	})
}

func newFakeCompletionKey(t *testing.T, label string) fakeAny {
	return newFakeAny(t, func(patcher *fakePatcher) protorecord.Built[model_core_pb.TopLevelAnyView] {
		return model_core.NewTopLevelAny(
			(model_analysis_pb.TargetCompletion_KeyView{}).Type(),
			(&model_analysis_pb.TargetCompletion_KeyBuilder{}).SetLabel(label),
		)
	})
}

func newFakeCompletionValue(outputGroups ...string) protorecord.PayloadBuilder {
	return (&model_analysis_pb.TargetCompletion_ValueBuilder{}).
		SetProvidedOutputGroups(protorecord.BuildRepeatedString(outputGroups...))
}

func (e *fakeEvaluation) getKeyReference() object.LocalReference {
	return util.Must(model_core.ComputeTopLevelMessageReference(e.key, object.SHA256V1ReferenceFormat))
}

func newFakeEvaluations(patcher *fakePatcher, evaluations []fakeEvaluation) protorecord.Built[protorecord.RepeatedMessage[model_evaluation_pb.EvaluationsView]] {
	evaluations = slices.Clone(evaluations)
	slices.SortFunc(evaluations, func(a, b fakeEvaluation) int {
		return bytes.Compare(a.getKeyReference().GetRawReference(), b.getKeyReference().GetRawReference())
	})
	built := make([]protorecord.Built[model_evaluation_pb.EvaluationsView], 0, len(evaluations))
	for _, e := range evaluations {
		evaluation := &model_evaluation_pb.EvaluationBuilder{}
		if e.value != nil {
			evaluation.SetValue((&model_core_pb.OpaqueBuilder{}).
				SetValue(util.Must(protorecord.Marshal(protorecord.BuildPayload[protorecord.Message](e.value)))).
				Build())
		}
		graphlet := &model_evaluation_pb.GraphletBuilder{}
		if len(e.dependencies) > 0 {
			keys := make([]protorecord.Built[model_evaluation_pb.KeysView], 0, len(e.dependencies))
			for _, dependency := range e.dependencies {
				keys = append(keys, (&model_evaluation_pb.KeysBuilder{}).
					SetLeaf(model_core.EmbedTopLevelAny(patcher, fakeCapturer, dependency.key).Build()).
					Build())
			}
			evaluation.SetDirectVariableDependencyKeys(
				(&model_core_spill_pb.SpillableListBuilder[model_evaluation_pb.EvaluationView, model_evaluation_pb.KeysView]{}).
					SetInline((&list_pb.ListBuilder[model_evaluation_pb.KeysView]{}).
						SetElements(protorecord.BuildRepeatedMessage(keys...)).
						Build()).
					Build(),
			)
		}
		if len(e.dependencies) > 0 && !e.hoisted {
			graphlet.SetDependencyEvaluations(
				(&model_core_spill_pb.SpillableListBuilder[model_evaluation_pb.GraphletView, model_evaluation_pb.EvaluationsView]{}).
					SetInline((&list_pb.ListBuilder[model_evaluation_pb.EvaluationsView]{}).
						SetElements(newFakeEvaluations(patcher, e.dependencies)).
						Build()).
					Build(),
			)
		}
		built = append(built, (&model_evaluation_pb.EvaluationsBuilder{}).
			SetLeaf((&model_evaluation_pb.EvaluatedKeyBuilder{}).
				SetKeyReference(e.getKeyReference().GetRawReference()).
				SetGraphlet(graphlet.
					SetEvaluation((&model_core_spill_pb.SpillableBuilder[model_evaluation_pb.GraphletView, model_evaluation_pb.EvaluationView]{}).
						SetInline(evaluation.Build()).
						Build()).
					Build()).
				Build()).
			Build())
	}
	return protorecord.BuildRepeatedMessage(built...)
}

func (fs fakeStorage) newOutcomes(t *testing.T, evaluations ...fakeEvaluation) string {
	return model_core.DecodableLocalReferenceToString(model_core.Decodable[object.LocalReference]{
		Value: fakeStorageStore(t, fs, model_core.MustBuildPatchedMessage(func(patcher *fakePatcher) protorecord.Built[list_pb.ListView[model_evaluation_pb.EvaluationsView]] {
			return (&list_pb.ListBuilder[model_evaluation_pb.EvaluationsView]{}).
				SetElements(newFakeEvaluations(patcher, evaluations)).
				Build()
		})),
	})
}

var htmlTagRegexp = regexp.MustCompile(`<[^>]*>`)

func TestDiffPages(t *testing.T) {
	storage := fakeStorage{}
	server := httptest.NewServer(newFakeBrowser(storage))
	defer server.Close()

	configurationTarget := storage.newConfiguration(t, "@@a+//:mode=fastbuild", "@@a+//:platform=target")
	configurationExec := storage.newConfiguration(t, "@@a+//:mode=fastbuild", "@@a+//:platform=exec")
	newConfigurationTarget := storage.newConfiguration(t, "@@a+//:mode=opt", "@@a+//:platform=target")
	newConfigurationExec := storage.newConfiguration(t, "@@a+//:mode=opt", "@@a+//:platform=exec")

	// Two builds having a different configuration. The value of
	// //:leaf changes, even though its key does not.
	getURL := func(outcomes string, key fakeAny) string {
		return server.URL + "/evaluation/-/SHA256_V1/" + outcomes + "/" + base64.RawURLEncoding.EncodeToString(model_core.MarshalTopLevelMessage(key))
	}
	emptyValue := &model_analysis_pb.TargetIncomingEdgeTransition_ValueBuilder{}
	outcomesA := storage.newOutcomes(t, fakeEvaluation{
		key:   newFakeCompletionKey(t, "@@a+//:root_a"),
		value: newFakeCompletionValue("default", "old_group"),
		dependencies: []fakeEvaluation{
			{key: newFakeTransitionKey(t, "@@a+//:lib", configurationTarget), value: emptyValue},
			{key: newFakeTransitionKey(t, "@@a+//:lib", configurationExec), value: emptyValue},
			{key: newFakeCompletionKey(t, "@@a+//:leaf"), value: newFakeCompletionValue("before")},
			{key: newFakeCompletionKey(t, "@@a+//:same"), value: newFakeCompletionValue("same")},
		},
	})
	outcomesB := storage.newOutcomes(t, fakeEvaluation{
		key:   newFakeCompletionKey(t, "@@a+//:root_b"),
		value: newFakeCompletionValue("default", "new_group"),
		dependencies: []fakeEvaluation{
			{key: newFakeTransitionKey(t, "@@a+//:lib", newConfigurationExec), value: emptyValue},
			{key: newFakeTransitionKey(t, "@@a+//:lib", newConfigurationTarget), value: emptyValue},
			{key: newFakeCompletionKey(t, "@@a+//:leaf"), value: newFakeCompletionValue("after")},
			{key: newFakeCompletionKey(t, "@@a+//:same"), value: newFakeCompletionValue("same")},
		},
	})

	get := func(url string) (string, string) {
		response, err := http.Get(url)
		require.NoError(t, err)
		defer response.Body.Close()
		var body bytes.Buffer
		_, err = body.ReadFrom(response.Body)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, response.StatusCode, body.String())
		return response.Request.URL.String(), body.String()
	}
	post := func(form url.Values) (*http.Response, string) {
		response, err := http.PostForm(server.URL+"/evaluation_diff/-/SHA256_V1/"+outcomesA, form)
		require.NoError(t, err)
		defer response.Body.Close()
		var body bytes.Buffer
		_, err = body.ReadFrom(response.Body)
		require.NoError(t, err)
		return response, body.String()
	}
	getText := func(html string) string {
		_, body, _ := strings.Cut(html, "<body>")
		return strings.ReplaceAll(htmlTagRegexp.ReplaceAllString(body, ""), "&#34;", `"`)
	}
	keyA := base64.RawURLEncoding.EncodeToString(model_core.MarshalTopLevelMessage(newFakeCompletionKey(t, "@@a+//:root_a")))

	// The evaluation page should offer the possibility to compare it
	// with another build.
	_, body := get(getURL(outcomesA, newFakeCompletionKey(t, "@@a+//:root_a")))
	require.Contains(t, body, "../../../../evaluation_diff/-/SHA256_V1/"+outcomesA)
	require.NotContains(t, body, `class="alert alert-error`)

	// Encryption keys that are part of the URL should be discarded.
	response, body := post(url.Values{
		"key":   {keyA},
		"other": {getURL(outcomesB, newFakeCompletionKey(t, "@@a+//:root_b")) + "?format=json#encoders=secret"},
	})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	require.NotContains(t, response.Request.URL.String(), "secret")
	require.NotContains(t, body, `class="alert alert-error`)
	text := getText(body)
	require.Contains(t, text, "old_group")
	require.Contains(t, text, "new_group")
	require.Contains(t, text, "Different values (1)")
	require.Contains(t, text, "Different keys, but identical values (2)")
	require.Contains(t, text, "Identical (1)")
	require.Equal(t, 3, strings.Count(body, "<details open>"))
	require.Equal(t, 3, strings.Count(body, "<details"))
	require.NotContains(t, text, "Only part of the")
	require.NotContains(t, text, "originates")

	// The buttons next to the titles of the references should link to
	// pages that don't display any differences.
	followViewButtons := func(pageURL *url.URL, body, expectedPath string) {
		viewButtons := regexp.MustCompile(`<a class="btn btn-primary btn-sm" href="([^"]*)">View</a>`).FindAllStringSubmatch(body, -1)
		require.Len(t, viewButtons, 2)
		require.NotEqual(t, viewButtons[0][1], viewButtons[1][1])
		for _, link := range viewButtons {
			target, err := pageURL.Parse(strings.ReplaceAll(link[1], "&amp;", "&"))
			require.NoError(t, err)
			require.True(t, strings.HasPrefix(target.Path, expectedPath), target.Path)
			_, targetBody := get(target.String())
			require.NotContains(t, targetBody, `class="alert alert-error`)
		}
	}
	followViewButtons(response.Request.URL, body, "/evaluation/")

	// Keys of the same target should have been paired in such a way
	// that the platform remains the same. Follow the links to the
	// pages displaying the differences between configurations.
	links := regexp.MustCompile(`href="(\.\./\.\./\.\./object_diff/[^"]*)"`).FindAllStringSubmatch(body, -1)
	require.Len(t, links, 2)
	for _, link := range links {
		target, err := response.Request.URL.Parse(strings.ReplaceAll(link[1], "&amp;", "&"))
		require.NoError(t, err)
		_, objectBody := get(target.String())
		require.NotContains(t, objectBody, `class="alert alert-error`)
		objectText := getText(objectBody)
		require.Contains(t, objectText, "fastbuild")
		require.Contains(t, objectText, "opt")
		require.Contains(t, objectText, "fastbuildopt")
		require.Equal(t, 1, strings.Count(objectBody, `class="message-diff-modified"`))
		require.Equal(t, 1, strings.Count(objectBody, ` message-diff-first"`))
		require.Equal(t, 1, strings.Count(objectBody, ` message-diff-second"`))
		followViewButtons(target, objectBody, "/object/")
	}

	// Objects can also be compared by starting at an object page,
	// provided that their types are the same.
	objectSuffix := "/" + url.PathEscape(configurationObjectType)
	getObjectPath := func(reference object.LocalReference, suffix string) string {
		return "/-/SHA256_V1/" + model_core.DecodableLocalReferenceToString(model_core.Decodable[object.LocalReference]{Value: reference}) + suffix
	}
	_, objectBody := get(server.URL + "/object" + getObjectPath(configurationTarget, objectSuffix))
	require.Contains(t, objectBody, "../../../../object_diff"+getObjectPath(configurationTarget, ""))
	for other, expectedCode := range map[string]int{
		getObjectPath(configurationExec, "")[len("/-/SHA256_V1/"):]:                                  http.StatusOK,
		server.URL + "/object" + getObjectPath(configurationExec, objectSuffix) + "#encoders=secret": http.StatusOK,
		server.URL + "/object" + getObjectPath(configurationExec, "/foo.Bar"):                        http.StatusBadRequest,
	} {
		objectResponse, err := http.PostForm(server.URL+"/object_diff"+getObjectPath(configurationTarget, objectSuffix), url.Values{"other": {other}})
		require.NoError(t, err)
		var objectDiffBody bytes.Buffer
		_, err = objectDiffBody.ReadFrom(objectResponse.Body)
		require.NoError(t, err)
		require.NoError(t, objectResponse.Body.Close())
		require.Equal(t, expectedCode, objectResponse.StatusCode, objectDiffBody.String())
		if expectedCode == http.StatusOK {
			require.NotContains(t, objectResponse.Request.URL.String(), "secret")
			require.NotContains(t, objectDiffBody.String(), `class="alert alert-error`)
			require.Contains(t, objectDiffBody.String(), `class="message-diff-modified"`)
		}
	}

	// Follow the link to the dependency whose value changed. As there
	// is nothing below it that changed, it should be reported as being
	// the origin.
	dependencyLink := regexp.MustCompile(`href="(\?[^"]*)">↗`).FindStringSubmatch(body)
	require.NotNil(t, dependencyLink)
	target, err := response.Request.URL.Parse(strings.ReplaceAll(dependencyLink[1], "&amp;", "&"))
	require.NoError(t, err)
	_, body = get(target.String())
	require.NotContains(t, body, `class="alert alert-error`)
	text = getText(body)
	require.Contains(t, text, "//:leaf")
	require.Contains(t, text, "before")
	require.Contains(t, text, "after")
	require.Contains(t, text, "originates")

	// Dependencies whose keys and values are identical should be
	// reported as such, even if their transitive dependencies differ.
	// This should not depend on whether evaluations are nested or
	// hoisted.
	newLeaf := func(value string) fakeEvaluation {
		return fakeEvaluation{
			key:   newFakeCompletionKey(t, "@@a+//:leaf"),
			value: newFakeCompletionValue(value),
			dependencies: []fakeEvaluation{
				{key: newFakeCompletionKey(t, "@@a+//:input"), value: newFakeCompletionValue(value)},
			},
		}
	}
	newMiddle := func(leaf fakeEvaluation, hoisted bool) fakeEvaluation {
		return fakeEvaluation{
			key: newFakeCompletionKey(t, "@@a+//:root_a"),
			dependencies: []fakeEvaluation{
				{
					key:          newFakeCompletionKey(t, "@@a+//:middle"),
					value:        newFakeCompletionValue("same"),
					dependencies: []fakeEvaluation{leaf},
					hoisted:      hoisted,
				},
			},
			value: newFakeCompletionValue("same"),
		}
	}
	for _, hoisted := range []bool{false, true} {
		getOutcomes := func(value string) string {
			leaf := newLeaf(value)
			evaluations := []fakeEvaluation{newMiddle(leaf, hoisted)}
			if hoisted {
				evaluations = append(evaluations, leaf)
			}
			return storage.newOutcomes(t, evaluations...)
		}
		response, err := http.PostForm(
			server.URL+"/evaluation_diff/-/SHA256_V1/"+getOutcomes("before"),
			url.Values{"key": {keyA}, "other": {getOutcomes("after")}},
		)
		require.NoError(t, err)
		var nestedBody bytes.Buffer
		_, err = nestedBody.ReadFrom(response.Body)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.NotContains(t, nestedBody.String(), `class="alert alert-error`)
		require.Contains(t, nestedBody.String(), "Identical (1)")
	}

	// If only a reference is provided, the same key is looked up.
	response, body = post(url.Values{"key": {keyA}, "other": {outcomesA}})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	require.NotContains(t, body, `class="alert alert-error`)
	require.Contains(t, body, "old_group")
	response, body = post(url.Values{"key": {keyA}, "other": {outcomesB}})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	require.Contains(t, body, "key is not part of the build")

	// Invalid input.
	for _, other := range []string{"", "hello", server.URL + "/evaluation/foo", server.URL + "/evaluation/other/SHA256_V1/" + outcomesB + "/" + keyA} {
		response, _ = post(url.Values{"key": {keyA}, "other": {other}})
		require.Equal(t, http.StatusBadRequest, response.StatusCode)
	}
	response, _ = post(url.Values{"key": {"!"}, "other": {outcomesA}})
	require.Equal(t, http.StatusOK, response.StatusCode)
}

// newFile creates an object containing the contents of a file.
func (fs fakeStorage) newFile(t *testing.T, contents string) object.LocalReference {
	return fakeStorageStore(t, fs, model_core.NewSimplePatchedMessage[model_core.NoopReferenceMetadata](
		(&wellknown.BytesValueBuilder{}).SetValue([]byte(contents)).Build(),
	))
}

// newDirectory creates an object containing a directory, given the names
// and contents of its files.
func (fs fakeStorage) newDirectory(t *testing.T, files ...[2]string) object.LocalReference {
	return fakeStorageStore(t, fs, model_core.MustBuildPatchedMessage(func(patcher *fakePatcher) protorecord.Built[list_pb.ListView[model_filesystem_pb.DirectoryEntryView]] {
		entries := make([]protorecord.Built[model_filesystem_pb.DirectoryEntryView], 0, len(files))
		for _, file := range files {
			entries = append(entries, (&model_filesystem_pb.DirectoryEntryBuilder{}).
				SetLeaf((&model_filesystem_pb.DirectoryLeafBuilder{}).
					SetNode((&model_filesystem_pb.DirectoryLeaf_NodeBuilder{}).
						SetName(file[0]).
						SetFile((&model_filesystem_pb.FilePropertiesBuilder{}).
							SetContents((&model_filesystem_pb.FileContentsBuilder{}).
								SetLeaf((&model_filesystem_pb.FilePartBuilder{}).
									SetChunkReference((&model_core_pb.DecodableReferenceBuilder{}).
										SetReference(patcher.AddReference(model_core.MetadataEntry[model_core.NoopReferenceMetadata]{LocalReference: fs.newFile(t, file[1])})).
										Build()).
									SetStats((&model_filesystem_pb.FileContentsStatsBuilder{}).
										SetTotalSizeBytes(uint64(len(file[1]))).
										Build()).
									Build()).
								Build()).
							Build()).
						Build()).
					Build()).
				Build())
		}
		return (&list_pb.ListBuilder[model_filesystem_pb.DirectoryEntryView]{}).
			SetElements(protorecord.BuildRepeatedMessage(entries...)).
			Build()
	}))
}

// newDependencyBorderOutcomes creates the outcomes of two builds, having
// dependencies that were removed, added, changed and left as is.
func (fs fakeStorage) newDependencyBorderOutcomes(t *testing.T) (string, string, string) {
	root := newFakeCompletionKey(t, "@@a+//:root")
	newOutcomes := func(value string, extra fakeEvaluation) string {
		return fs.newOutcomes(t, fakeEvaluation{
			key:   root,
			value: newFakeCompletionValue(value),
			dependencies: []fakeEvaluation{
				{key: newFakeCompletionKey(t, "@@a+//:changed"), value: newFakeCompletionValue(value)},
				{key: newFakeCompletionKey(t, "@@a+//:same"), value: newFakeCompletionValue("same")},
				extra,
			},
		})
	}
	return base64.RawURLEncoding.EncodeToString(model_core.MarshalTopLevelMessage(root)),
		newOutcomes("before", fakeEvaluation{
			key:   newFakeCompletionKey(t, "@@a+//:removed"),
			value: newFakeCompletionValue("removed"),
		}),
		newOutcomes("after", fakeEvaluation{
			key:   newFakeTransitionKey(t, "@@a+//:added", fs.newConfiguration(t, "@@a+//:mode=opt")),
			value: &model_analysis_pb.TargetIncomingEdgeTransition_ValueBuilder{},
		})
}

func TestRenderDiffTotals(t *testing.T) {
	for expected, diff := range map[string]render.Diff{
		"No visible changes": {},
		"1 deletion(-)":      {RemovedCount: 1},
		"3 insertions(+)":    {AddedCount: 3},
		"2 deletions(-), 1 change(~), 12 insertions(+)": {RemovedCount: 2, ModifiedCount: 1, AddedCount: 12},
	} {
		var sb strings.Builder
		require.NoError(t, renderDiffTotals(&diff).Render(&sb))
		require.Equal(t, expected, htmlTagRegexp.ReplaceAllString(sb.String(), ""))
	}
}

func TestValueDiffState(t *testing.T) {
	storage := fakeStorage{}
	server := httptest.NewServer(newFakeBrowser(storage))
	defer server.Close()

	key := newFakeCompletionKey(t, "@@a+//:root")
	encodedKey := base64.RawURLEncoding.EncodeToString(model_core.MarshalTopLevelMessage(key))
	before, after := newFakeCompletionValue("before"), newFakeCompletionValue("after")
	for name, testCase := range map[string]struct {
		valueA, valueB protorecord.PayloadBuilder
		expected       string
	}{
		"Different":  {before, after, "1 change(~)"},
		"Identical":  {before, before, ""},
		"OnlyFirst":  {before, nil, "Only succeeded in the first build"},
		"OnlySecond": {nil, after, "Only succeeded in the second build"},
		"Neither":    {nil, nil, "Failed in both builds"},
	} {
		t.Run(name, func(t *testing.T) {
			outcomesA := storage.newOutcomes(t, fakeEvaluation{key: key, value: testCase.valueA})
			outcomesB := storage.newOutcomes(t, fakeEvaluation{key: key, value: testCase.valueB})
			response, err := http.Get(server.URL + "/evaluation_diff/-/SHA256_V1/" + outcomesA + "?" + url.Values{"key": {encodedKey}, "other": {outcomesB}, "other_key": {encodedKey}}.Encode())
			require.NoError(t, err)
			var body bytes.Buffer
			_, err = body.ReadFrom(response.Body)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Equal(t, http.StatusOK, response.StatusCode, body.String())
			require.NotContains(t, body.String(), `class="alert alert-error`)

			_, value, ok := strings.Cut(body.String(), ">Value</h2>")
			require.True(t, ok)
			value, _, ok = strings.Cut(value, ">Dependencies</h2>")
			require.True(t, ok)
			for _, state := range []string{"1 change(~)", "Only succeeded in the first build", "Only succeeded in the second build", "Failed in both builds"} {
				require.Equal(t, state == testCase.expected, strings.Contains(value, state), state)
			}
			require.Equal(t, testCase.valueA != nil, strings.Contains(value, "before"))
			require.Equal(t, testCase.valueB == after, strings.Contains(value, "after"))
		})
	}
}

// newDependencyValueOutcomes creates the outcomes of two builds, having
// a dependency whose value differs slightly, and one whose value differs
// a lot.
func (fs fakeStorage) newDependencyValueOutcomes(t *testing.T) (string, string, string) {
	root := newFakeCompletionKey(t, "@@a+//:root")
	newOutcomes := func(value string) string {
		var manyGroups []string
		for i := range 20 {
			manyGroups = append(manyGroups, fmt.Sprintf("long_%s_%d", value, i))
		}
		return fs.newOutcomes(t, fakeEvaluation{
			key:   root,
			value: newFakeCompletionValue("same"),
			dependencies: []fakeEvaluation{
				{key: newFakeCompletionKey(t, "@@a+//:short"), value: newFakeCompletionValue("short_" + value)},
				{key: newFakeCompletionKey(t, "@@a+//:long"), value: newFakeCompletionValue(manyGroups...)},
			},
		})
	}
	return base64.RawURLEncoding.EncodeToString(model_core.MarshalTopLevelMessage(root)), newOutcomes("before"), newOutcomes("after")
}

func TestDependencyValues(t *testing.T) {
	storage := fakeStorage{}
	server := httptest.NewServer(newFakeBrowser(storage))
	defer server.Close()

	key, outcomesA, outcomesB := storage.newDependencyValueOutcomes(t)
	response, err := http.Get(server.URL + "/evaluation_diff/-/SHA256_V1/" + outcomesA + "?" + url.Values{"key": {key}, "other": {outcomesB}, "other_key": {key}}.Encode())
	require.NoError(t, err)
	var body bytes.Buffer
	_, err = body.ReadFrom(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())

	// Differences between values should be displayed if they are
	// short. For others, only the number of lines should be shown.
	_, dependencies, ok := strings.Cut(body.String(), ">Dependencies</h2>")
	require.True(t, ok)
	text := htmlTagRegexp.ReplaceAllString(dependencies, "")
	require.Contains(t, text, "Value: 1 change(~)")
	require.Contains(t, text, "short_beforeshort_after")
	require.Equal(t, 2, strings.Count(text, "Value: "))
	require.NotContains(t, text, "long_")
}

func TestDependencyBorders(t *testing.T) {
	storage := fakeStorage{}
	server := httptest.NewServer(newFakeBrowser(storage))
	defer server.Close()

	key, outcomesA, outcomesB := storage.newDependencyBorderOutcomes(t)
	response, err := http.Get(server.URL + "/evaluation_diff/-/SHA256_V1/" + outcomesA + "?" + url.Values{"key": {key}, "other": {outcomesB}, "other_key": {key}}.Encode())
	require.NoError(t, err)
	var body bytes.Buffer
	_, err = body.ReadFrom(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())

	// Every card should have a border corresponding to the way in
	// which the dependency differs.
	_, dependencies, ok := strings.Cut(body.String(), ">Dependencies</h2>")
	require.True(t, ok)
	cards := regexp.MustCompile(`(?s)<div class="block card [^"]* overflow-x-auto( [a-z-]+)?">.*?@@a\+//:([a-z]+)`).FindAllStringSubmatch(dependencies, -1)
	borders := map[string]string{}
	for _, card := range cards {
		borders[card[2]] = strings.TrimSpace(card[1])
	}
	require.Equal(t, map[string]string{
		"added":   "message-diff-second",
		"changed": "message-diff-changed",
		"removed": "message-diff-first",
		"same":    "",
	}, borders)
}

func TestDirectoryDiff(t *testing.T) {
	// Names of files whose contents differ should link to a page that
	// displays the differences.
	storage := fakeStorage{}
	server := httptest.NewServer(newFakeBrowser(storage))
	defer server.Close()

	toString := func(reference object.LocalReference) string {
		return model_core.DecodableLocalReferenceToString(model_core.Decodable[object.LocalReference]{Value: reference})
	}
	directoryA := storage.newDirectory(t, [2]string{"changed.txt", "before"}, [2]string{"same.txt", "same"})
	directoryB := storage.newDirectory(t, [2]string{"changed.txt", "after!"}, [2]string{"same.txt", "same"})
	objectType := messagetype_pb.Name((list_pb.ListView[model_filesystem_pb.DirectoryEntryView]{}).Type())
	response, err := http.Get(server.URL + "/object_diff/-/SHA256_V1/" + toString(directoryA) + "/" + url.PathEscape(objectType) + "?other=" + toString(directoryB))
	require.NoError(t, err)
	var body bytes.Buffer
	_, err = body.ReadFrom(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())

	require.NotContains(t, body.String(), "[different reference]")
	links := regexp.MustCompile(`<a class="link link-accent message-diff-reference" href="([^"]*)">([^<]*)</a>`).FindAllStringSubmatch(body.String(), -1)
	require.Len(t, links, 1)
	require.Equal(t, "changed.txt", links[0][2])
	require.Contains(t, links[0][1], "/object_diff/-/SHA256_V1/"+toString(storage.newFile(t, "before"))+"/google.protobuf.BytesValue?")
	require.Contains(t, links[0][1], "other="+toString(storage.newFile(t, "after!")))
}

func newFakeBrowser(storage fakeStorage) http.Handler {
	mux := http.NewServeMux()
	NewBrowserService(
		nil,
		storage,
		model_parser.NewParsedObjectPool(eviction.NewLRUSet[model_parser.ParsedObjectEvictionKey](), 1000, 1<<20),
		util.Must(reflection.NewRegistry(
			model_analysis_pb.AnalysisFileDescriptor,
			model_core_pb.CoreFileDescriptor,
			model_encoding_pb.EncodingFileDescriptor,
			model_evaluation_pb.EvaluationFileDescriptor,
			model_starlark_pb.StarlarkFileDescriptor,
		)),
	).RegisterHandlers(mux)
	return mux
}
