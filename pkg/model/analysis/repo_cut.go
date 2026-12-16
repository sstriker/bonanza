package analysis

import (
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
)

// sourceTreeKeyTypeName is the name of the key type of SourceTree, as
// used by the frontier.
const sourceTreeKeyTypeName = "bonanza.model.analysis.SourceTree.Key"

// sourceTreeRepoCut is the RepoCut of the global frontier (perf-int
// §18f). The walks of cuts pass through SourceTree keys of directories
// inside repos whose contents are not provided by the client. These
// keys are computed by narrowing the value of the parent directory
// (narrowSourceTree()), meaning that their values are a function of
// the value of the root directory of the repo. The cut then contains
// the root of the repo, as opposed to every directory in it.
//
// Repos of modules that are part of the build specification (the root
// module and modules having local overrides) keep one key per
// directory, as edits happen there. Files copied from repo platforms
// are captured as opposed to narrowed, and are not passed through
// either.
type sourceTreeRepoCut struct{}

func (sourceTreeRepoCut) GetName() string {
	return "SourceTree narrowed in non-local repos"
}

func (sourceTreeRepoCut) GetSpecificationKey() model_core_pb.TopLevelAnyView {
	return protorecord.ToView(model_core.NewTopLevelAny(keyMessageTypeBuildSpecification, &model_analysis_pb.BuildSpecification_KeyBuilder{}))
}

func (sourceTreeRepoCut) NewClassifier(specification []byte, degree int) (evaluation.RepoCutClassifier, error) {
	buildSpecification, err := model_core.NewViewUnmarshaler[model_analysis_pb.BuildSpecification_ValueView]().Unmarshal(specification, degree)
	if err != nil {
		return nil, err
	}
	localModules := map[string]struct{}{}
	for module := range buildSpecification.GetModules().Values() {
		localModules[module.GetName()] = struct{}{}
	}
	return func(keyTypeName string, key model_core_pb.TopLevelAnyView, degree int) bool {
		if keyTypeName != sourceTreeKeyTypeName {
			return false
		}
		sourceTreeKey, err := model_core.NewViewUnmarshaler[model_analysis_pb.SourceTree_KeyView]().Unmarshal(key.GetValue(), degree)
		if err != nil {
			return false
		}
		return isSourceTreeNarrowedInNonLocalRepo(sourceTreeKey.GetPath(), localModules)
	}, nil
}

// isSourceTreeNarrowedInNonLocalRepo returns whether the SourceTree
// key of a given path is computed by narrowing the value of its parent
// directory, inside a repo whose contents are not provided by the
// client. This mirrors ComputeSourceTreeValue().
func isSourceTreeNarrowedInNonLocalRepo(keyPath string, localModules map[string]struct{}) bool {
	repoName, _, isNested := strings.Cut(keyPath, "/")
	if !isNested {
		// The root directory of a repo.
		return false
	}
	if _, ok := getRepoPlatformNameFromCopiedFromRepoPlatformName(repoName); ok {
		// Captured from a repo platform.
		return false
	}
	canonicalRepo, err := label.NewCanonicalRepo(repoName)
	if err != nil {
		return false
	}
	if _, _, ok := canonicalRepo.GetModuleExtension(); ok {
		// Repos declared by module extensions are fetched.
		return true
	}
	moduleInstance := canonicalRepo.GetModuleInstance()
	if _, ok := moduleInstance.GetModuleVersion(); ok {
		return true
	}
	_, isLocal := localModules[moduleInstance.GetModule().String()]
	return !isLocal
}
