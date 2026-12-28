package analysis

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

// repositoryOSArchitectures lists the names of architectures announced
// through repository_os.arch, which are those of Java's "os.arch"
// property, together with the architectures and variants of OCI images
// to which they correspond. Where several names correspond to the same
// platform, the first one is preferred.
var repositoryOSArchitectures = []struct {
	arch     string
	platform ociPlatform
}{
	{"aarch64", ociPlatform{Architecture: "arm64", Variant: "v8"}},
	{"amd64", ociPlatform{Architecture: "amd64"}},
	{"x86_64", ociPlatform{Architecture: "amd64"}},
	{"arm", ociPlatform{Architecture: "arm", Variant: "v7"}},
	{"x86", ociPlatform{Architecture: "386"}},
	{"i386", ociPlatform{Architecture: "386"}},
	{"ppc64le", ociPlatform{Architecture: "ppc64le"}},
	{"riscv64", ociPlatform{Architecture: "riscv64"}},
	{"s390x", ociPlatform{Architecture: "s390x"}},
}

// getOCIPlatform returns the platform of the entry of an OCI image
// index that corresponds to an operating system announced through
// repository_os. If there is none, false is returned.
func getOCIPlatform(operatingSystem model_analysis_pb.RepoPlatform_OperatingSystemView) (ociPlatform, bool) {
	if operatingSystem.GetName() == "linux" {
		for _, entry := range repositoryOSArchitectures {
			if entry.arch == operatingSystem.GetArch() {
				platform := entry.platform
				platform.OS = "linux"
				return platform, true
			}
		}
	}
	return ociPlatform{}, false
}

// getRepositoryOSArchs returns the names of the architectures announced
// through repository_os.arch that correspond to the platform of an OCI
// image, the preferred one first. As when choosing an entry of an image
// index, a platform without a variant corresponds to any variant.
func getRepositoryOSArchs(platform *ociPlatform) []string {
	var archs []string
	if platform.OS == "linux" {
		for _, entry := range repositoryOSArchitectures {
			candidate := entry.platform
			candidate.OS = "linux"
			if platform.matches(&candidate) {
				archs = append(archs, entry.arch)
			}
		}
	}
	return archs
}

// getImageManifest returns the image manifest of the container image of
// a repo platform. If the image is an image index of which no entry is
// chosen, it returns an error that explains how to choose one. As
// --repo_platform_os_name and --repo_platform_os_arch take the names of
// Java's "os.name" and "os.arch" properties, as opposed to those of
// OCI, the error lists the values that choose each entry.
func getImageManifest(repoPlatformName string, operatingSystem model_analysis_pb.RepoPlatform_OperatingSystemView, imageManifest model_analysis_pb.OciImageManifest_ValueView) (model_analysis_pb.OciImageReferenceView, error) {
	switch imageManifest.WhichManifest() {
	case model_analysis_pb.OciImageManifest_Value_ImageManifest_case:
		return imageManifest.GetImageManifest(), nil
	case model_analysis_pb.OciImageManifest_Value_IndexPlatforms_case:
		var entries []string
		for platformMessage := range imageManifest.GetIndexPlatforms().GetPlatforms().Values() {
			platform := newOCIPlatform(platformMessage)
			if archs := getRepositoryOSArchs(&platform); len(archs) > 0 {
				entries = append(entries, fmt.Sprintf("%s (linux, %s)", &platform, strings.Join(archs, " or ")))
			} else {
				entries = append(entries, fmt.Sprintf("%s (no corresponding values)", &platform))
			}
		}
		entriesDescription := "it has no entries"
		if len(entries) > 0 {
			entriesDescription = "values for its entries: " + strings.Join(entries, ", ")
		}
		problem := fmt.Sprintf(", whose entry can only be chosen by providing --repo_platform_os_name=%[1]s=<value> and --repo_platform_os_arch=%[1]s=<value>", repoPlatformName)
		if operatingSystem.IsSet() {
			problem = fmt.Sprintf(" without an entry for --repo_platform_os_name=%[1]s=%[2]s and --repo_platform_os_arch=%[1]s=%[3]s", repoPlatformName, operatingSystem.GetName(), operatingSystem.GetArch())
		}
		return model_analysis_pb.OciImageReferenceView{}, fmt.Errorf(
			"the container image of repo platform %#v is an image index%s, which take the names of Java's \"os.name\" and \"os.arch\" properties; %s",
			repoPlatformName,
			problem,
			entriesDescription,
		)
	default:
		return model_analysis_pb.OciImageReferenceView{}, errors.New("unknown OCI image manifest type")
	}
}

// getRepoPlatformImageManifest returns the image manifest of the
// container image of a repo platform, which MUST have one. If the image
// is an image index, the entry is chosen using the operating system
// that the repo platform announces.
func getRepoPlatformImageManifest[TReference any](e OciImageManifestValueGetter[TReference], repoPlatformName string, repoPlatform model_analysis_pb.RepoPlatformView) (model_analysis_pb.OciImageReferenceView, error) {
	operatingSystem := repoPlatform.GetOperatingSystem()
	imageManifestKey := (&model_analysis_pb.OciImageManifest_KeyBuilder{}).
		SetImage(protorecord.NewEmbedded(repoPlatform.GetContainerImage(), noReferences))
	if platform, ok := getOCIPlatform(operatingSystem); ok {
		imageManifestKey.SetPlatform(platform.build())
	}
	imageManifest := e.GetOciImageManifestValue(imageManifestKey)
	if !imageManifest.IsSet() {
		return model_analysis_pb.OciImageReferenceView{}, evaluation.ErrMissingDependency
	}
	return getImageManifest(repoPlatformName, operatingSystem, imageManifest.Message)
}

type getRepoPlatformImageConfigEnvironment[TReference any] interface {
	OciImageConfigValueGetter[TReference]
	OciImageManifestValueGetter[TReference]
}

// getRepoPlatformImageConfig returns the configuration of the container
// image of a repo platform, which MUST have one.
func getRepoPlatformImageConfig[TReference any](e getRepoPlatformImageConfigEnvironment[TReference], repoPlatformName string, repoPlatform model_analysis_pb.RepoPlatformView) (model_core.Message[model_analysis_pb.OciImageConfig_ValueView, TReference], error) {
	imageManifest, err := getRepoPlatformImageManifest(e, repoPlatformName, repoPlatform)
	if err != nil {
		return model_core.Message[model_analysis_pb.OciImageConfig_ValueView, TReference]{}, err
	}
	imageConfig := e.GetOciImageConfigValue(
		(&model_analysis_pb.OciImageConfig_KeyBuilder{}).
			SetImageManifest(protorecord.NewEmbedded(imageManifest, noReferences)),
	)
	if !imageConfig.IsSet() {
		return model_core.Message[model_analysis_pb.OciImageConfig_ValueView, TReference]{}, evaluation.ErrMissingDependency
	}
	return imageConfig, nil
}

func (baseComputer[TReference, TMetadata]) ComputeRepoPlatformOperatingSystemValue(ctx context.Context, key model_analysis_pb.RepoPlatformOperatingSystem_KeyView, e RepoPlatformOperatingSystemEnvironment[TReference, TMetadata]) (PatchedRepoPlatformOperatingSystemValue[TMetadata], error) {
	repoPlatformName := key.GetRepoPlatformName()
	repoPlatformValue := e.GetRegisteredRepoPlatformValue((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName(repoPlatformName))
	if !repoPlatformValue.IsSet() {
		return PatchedRepoPlatformOperatingSystemValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	repoPlatform := repoPlatformValue.Message.GetRepoPlatform()
	operatingSystem := repoPlatform.GetOperatingSystem()
	if operatingSystem.IsSet() {
		return model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_analysis_pb.RepoPlatformOperatingSystem_ValueBuilder {
			return (&model_analysis_pb.RepoPlatformOperatingSystem_ValueBuilder{}).SetOperatingSystem(
				model_core.Patch(e, model_core.Nested(repoPlatformValue, operatingSystem)).Merge(patcher),
			)
		}), nil
	}
	if !repoPlatform.GetContainerImage().IsSet() {
		return model_core.NewSimplePatchedMessage[TMetadata](
			(&model_analysis_pb.RepoPlatformOperatingSystem_ValueBuilder{}).SetNotAnnounced((&wellknown.EmptyBuilder{}).Build()),
		), nil
	}

	// The repo platform does not announce an operating system, but
	// it has a container image. Use the operating system and
	// architecture stored in the configuration of the image.
	imageConfig, err := getRepoPlatformImageConfig(e, repoPlatformName, repoPlatform)
	if err != nil {
		return PatchedRepoPlatformOperatingSystemValue[TMetadata]{}, err
	}

	// Announce the preferred name of the architecture. As the
	// variant of the image need not be set, ARM without a variant
	// is treated as ARMv7, like container runtimes do. A variant
	// without a name of its own (e.g., amd64/v3) is announced
	// using the name of its architecture.
	platform := newOCIPlatform(imageConfig.Message.GetPlatform())
	archs := getRepositoryOSArchs(&platform)
	if len(archs) == 0 && platform.Variant != "" {
		platformWithoutVariant := platform
		platformWithoutVariant.Variant = ""
		archs = getRepositoryOSArchs(&platformWithoutVariant)
	}
	if len(archs) == 0 {
		// Announce no operating system, so that reading
		// repository_os fails with an error that names the
		// platform of the image.
		return model_core.NewSimplePatchedMessage[TMetadata](
			(&model_analysis_pb.RepoPlatformOperatingSystem_ValueBuilder{}).SetUnsupportedImagePlatform(platform.build()),
		), nil
	}
	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.RepoPlatformOperatingSystem_ValueBuilder{}).SetOperatingSystem(
			(&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).
				SetArch(archs[0]).
				SetName(platform.OS).
				Build(),
		),
	), nil
}

// RepoPlatformOperatingSystemEnvironmentForTesting is used to generate
// mocks for testing ComputeRepoPlatformOperatingSystemValue().
type RepoPlatformOperatingSystemEnvironmentForTesting RepoPlatformOperatingSystemEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
