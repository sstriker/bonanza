package endpoint

import (
	"os"
	"runtime"
	"strconv"

	"bonanza.build/pkg/credentials/helper"

	runner_pb "github.com/buildbarn/bb-remote-execution/pkg/proto/runner"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"

	"google.golang.org/protobuf/types/known/emptypb"
)

// getDefaultPath returns the search path that is used by execvp() and
// shells if PATH is not set. Windows has no such search path.
func getDefaultPath() string {
	if runtime.GOOS == "windows" {
		return ""
	}
	return "/usr/bin:/bin"
}

// addEnvironmentVariables adds the environment variables to those of a
// command that let it, and the tools that it runs, obtain credentials
// from an endpoint that was started for the build directory having the
// provided name.
//
// None of the environment variables contain credentials. They only
// tell tools to run bonanza_credential_helper, and tell it where the
// endpoint is located.
func addEnvironmentVariables(environmentVariables map[string]*runner_pb.StringTemplate, buildDirectoryName path.Component) {
	endpointDirectoryPath := (*path.Trace)(nil).Append(buildDirectoryName).Append(DirectoryName)
	// The suffix always uses "/" as a separator, like the paths
	// that are provided to the runner.
	newPathTemplate := func(name path.Component, suffix string) *runner_pb.StringTemplate {
		return &runner_pb.StringTemplate{
			Parts: []*runner_pb.StringTemplate_Part{{
				Directive: &runner_pb.StringTemplate_Part_BuildDirectoryAbsolutePath{
					BuildDirectoryAbsolutePath: &emptypb.Empty{},
				},
				Suffix: "/" + endpointDirectoryPath.Append(name).GetUNIXString() + suffix,
			}},
		}
	}

	// Location of the socket, used by bonanza_credential_helper.
	environmentVariables[helper.SocketEnvironmentVariable] = newPathTemplate(SocketName, "")

	// Let bonanza_credential_helper and docker-credential-bonanza
	// be found. This also makes the former usable as a Bazel
	// credential helper.
	// Entries of PATH are separated by semicolons on Windows.
	listSeparator := string(os.PathListSeparator)
	if existingPath, ok := environmentVariables["PATH"]; ok {
		searchPath := newPathTemplate(HelperDirectoryName, listSeparator+existingPath.GetPrefix())
		searchPath.Parts = append(searchPath.Parts, existingPath.GetParts()...)
		environmentVariables["PATH"] = searchPath
	} else if defaultPath := getDefaultPath(); defaultPath != "" {
		environmentVariables["PATH"] = newPathTemplate(HelperDirectoryName, listSeparator+defaultPath)
	} else {
		environmentVariables["PATH"] = newPathTemplate(HelperDirectoryName, "")
	}

	// Let Git use the helper, without writing any configuration
	// file. If the command already provides configuration options
	// to Git this way, append to them.
	//
	// Unlike a credential helper that is configured by a user,
	// this one comes last: Git first consults the helpers listed
	// in its configuration files, if any.
	gitConfigCount := 0
	gitConfigCountValid := true
	if existingCount, ok := environmentVariables["GIT_CONFIG_COUNT"]; ok && (existingCount.GetPrefix() != "" || len(existingCount.GetParts()) > 0) {
		count, err := strconv.ParseUint(existingCount.GetPrefix(), 10, 31)
		if err == nil && len(existingCount.GetParts()) == 0 {
			gitConfigCount = int(count)
		} else {
			// Git fails if GIT_CONFIG_COUNT is malformed.
			// Leave it up to Git to report this.
			gitConfigCountValid = false
		}
	}
	if gitConfigCountValid {
		index := strconv.Itoa(gitConfigCount)
		environmentVariables["GIT_CONFIG_COUNT"] = &runner_pb.StringTemplate{Prefix: strconv.Itoa(gitConfigCount + 1)}
		environmentVariables["GIT_CONFIG_KEY_"+index] = &runner_pb.StringTemplate{Prefix: "credential.helper"}
		environmentVariables["GIT_CONFIG_VALUE_"+index] = &runner_pb.StringTemplate{Prefix: "!" + HelperName + " git"}
	}

	// Let Docker clients use the helper for all registries, unless
	// the command provides its own configuration.
	if _, ok := environmentVariables["DOCKER_CONFIG"]; !ok {
		environmentVariables["DOCKER_CONFIG"] = newPathTemplate(DockerConfigDirectoryName, "")
	}
}
