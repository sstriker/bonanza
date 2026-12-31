package analysis

import (
	"context"
	"fmt"
	"strings"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (c *baseComputer[TReference, TMetadata]) ComputeOciImageConfigValue(ctx context.Context, key model_analysis_pb.OciImageConfig_KeyView, e OciImageConfigEnvironment[TReference, TMetadata]) (PatchedOciImageConfigValue[TMetadata], error) {
	imageManifest := key.GetImageManifest()
	actionEncoders, gotActionEncoders := e.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	fileReader, gotFileReader := e.GetFileAccessParametersObject(&model_analysis_pb.FileAccessParameters_KeyBuilder{})
	manifestFile := e.GetHTTPFileContentsValue(getOCIFileContentsKey[TMetadata](imageManifest, "manifests", imageManifest.GetManifestSha256()))
	if !gotActionEncoders || !gotFileReader || !manifestFile.IsSet() {
		return PatchedOciImageConfigValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	manifestDescription := getOCIManifestDescription(imageManifest)
	manifest, err := readOCIImageManifest(ctx, fileReader, manifestFile, manifestDescription)
	if err != nil {
		return PatchedOciImageConfigValue[TMetadata]{}, err
	}
	if manifest.Config == nil {
		return PatchedOciImageConfigValue[TMetadata]{}, fmt.Errorf("%s does not refer to a configuration", manifestDescription)
	}
	configSHA256, err := manifest.Config.getSHA256()
	if err != nil {
		return PatchedOciImageConfigValue[TMetadata]{}, fmt.Errorf("%s: configuration: %w", manifestDescription, err)
	}

	configFile := e.GetHTTPFileContentsValue(getOCIFileContentsKey[TMetadata](imageManifest, "blobs", configSHA256))
	if !configFile.IsSet() {
		return PatchedOciImageConfigValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	configDescription := "configuration of " + manifestDescription
	var config struct {
		ociPlatform
		Config struct {
			Env []string `json:"Env"`
		} `json:"config"`
	}
	if err := readOCIJSON(ctx, fileReader, configFile, configDescription, &config); err != nil {
		return PatchedOciImageConfigValue[TMetadata]{}, err
	}

	// Store the environment variables sorted by name, so that they
	// can be looked up and merged with the ones of a repo platform.
	// If a name is listed multiple times, the last value is
	// retained.
	environment := map[string]string{}
	for _, entry := range config.Config.Env {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || name == "" {
			return PatchedOciImageConfigValue[TMetadata]{}, fmt.Errorf("%s: environment variable %#v is not of the form <name>=<value>", configDescription, entry)
		}
		environment[name] = value
	}
	environmentList, err := convertDictToEnvironmentVariableList(ctx, environment, &actionEncoders.Creators, c.referenceFormat, e)
	if err != nil {
		return PatchedOciImageConfigValue[TMetadata]{}, fmt.Errorf("%s: %w", configDescription, err)
	}

	patcher := model_core.NewReferencePatcher[TMetadata]()
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.OciImageConfig_ValueBuilder{}).
			SetPlatform(config.build()).
			SetEnvironmentVariables(environmentList.Merge(patcher)),
		patcher,
	), nil
}

// OciImageConfigEnvironmentForTesting is used to generate mocks for
// testing ComputeOciImageConfigValue().
type OciImageConfigEnvironmentForTesting OciImageConfigEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
