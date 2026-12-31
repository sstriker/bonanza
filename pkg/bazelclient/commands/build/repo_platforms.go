package build

import (
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/model/oci"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

// repoPlatform holds the properties of a repo platform, as provided
// through the --repo_platform_* flags.
type repoPlatform struct {
	name               path.Component
	containerImage     *protorecord.Built[model_analysis_pb.OciImageReferenceView]
	execPKIXPublicKey  []byte
	osArch             string
	osName             string
	environment        map[string]string
	defaultEnvironment map[string]string

	// Names of the variables in environment that are set through
	// --repo_platform_env, as opposed to propagated from --repo_env.
	platformEnvironmentNames map[string]struct{}
}

// repoPlatformFlags holds the values of all flags that declare repo
// platforms and set their properties. --repo_platform takes the name of
// a repo platform. All others are of shape <name>=<value>. For
// --repo_platform_env, the value is of shape <variable>[=<value>].
type repoPlatformFlags struct {
	names              []string // --repo_platform
	containerImages    []string // --repo_platform_container_image
	execPKIXPublicKeys []string // --repo_platform_exec_pkix_public_key
	osArch             []string // --repo_platform_os_arch
	osName             []string // --repo_platform_os_name
	environment        []string // --repo_platform_env
}

// getRepoPlatforms converts the values of the --repo_platform* flags to
// a list of repo platforms that is sorted by name. A repo platform is
// declared by --repo_platform, which may be provided multiple times for
// the same name. None are built in. A repo platform for which no PKIX
// public key is provided has no workers.
//
// The other flags can't declare repo platforms. A typo in a name would
// otherwise yield a repo platform that silently lacks a property,
// instead of an error.
//
// Names of repo platforms are used as pathname components, as files
// captured from a repo platform are placed in a directory named after
// it.
//
// If a property of a repo platform is provided multiple times, the
// last value wins. The architecture and the name of the operating
// system must either both be provided, or neither.
//
// The environment variables provided through --repo_env are propagated
// to all repo platforms. The ones provided through --repo_platform_env
// take precedence. If a repo platform has a container image, the ones
// stored in the configuration of the image are part of its
// environment. They take precedence over --repo_env, and
// --repo_platform_env takes precedence over them. The variables of
// --repo_env that --repo_platform_env doesn't override are then
// provided as its default environment instead.
func getRepoPlatforms(flags repoPlatformFlags, repoEnvironment map[string]string, lookupEnv func(string) (string, bool)) ([]repoPlatform, error) {
	platforms := map[path.Component]*repoPlatform{}
	for _, nameStr := range flags.names {
		name, ok := path.NewComponent(nameStr)
		if !ok {
			return nil, fmt.Errorf("--repo_platform=%s: repo platform name %#v is not a valid pathname component", nameStr, nameStr)
		}
		if _, ok := platforms[name]; !ok {
			platforms[name] = &repoPlatform{
				name:                     name,
				environment:              map[string]string{},
				platformEnvironmentNames: map[string]struct{}{},
			}
		}
	}

	for _, property := range []struct {
		flagName string
		flags    []string
		set      func(platform *repoPlatform, value string) error
	}{
		{
			"repo_platform_container_image",
			flags.containerImages,
			func(platform *repoPlatform, value string) error {
				containerImage, err := oci.ParseImageReference(value)
				if err != nil {
					return err
				}
				platform.containerImage = &containerImage
				return nil
			},
		},
		{
			"repo_platform_exec_pkix_public_key",
			flags.execPKIXPublicKeys,
			func(platform *repoPlatform, value string) (err error) {
				// A repo platform for which this flag is
				// left out has no workers, meaning an
				// empty key has no meaning.
				if value == "" {
					return errors.New("PKIX public key is empty; leave out this flag for a repo platform without workers")
				}
				if platform.execPKIXPublicKey, err = base64.StdEncoding.DecodeString(value); err != nil {
					return fmt.Errorf("failed to base64 decode PKIX public key: %w", err)
				}
				return nil
			},
		},
		{
			"repo_platform_os_arch",
			flags.osArch,
			func(platform *repoPlatform, value string) error {
				platform.osArch = value
				return nil
			},
		},
		{
			"repo_platform_os_name",
			flags.osName,
			func(platform *repoPlatform, value string) error {
				platform.osName = value
				return nil
			},
		},
		{
			"repo_platform_env",
			flags.environment,
			func(platform *repoPlatform, value string) error {
				environment, err := getRepoEnvironment([]string{value}, lookupEnv)
				if err != nil {
					return err
				}
				for name, value := range environment {
					platform.environment[name] = value
					platform.platformEnvironmentNames[name] = struct{}{}
				}
				return nil
			},
		},
	} {
		for _, flag := range property.flags {
			// Split at the first "=", as keys may contain "="
			// due to base64 padding.
			nameStr, value, ok := strings.Cut(flag, "=")
			if !ok {
				return nil, fmt.Errorf("--%s=%s is not of shape <name>=<value>", property.flagName, flag)
			}
			name, ok := path.NewComponent(nameStr)
			if !ok {
				return nil, fmt.Errorf("--%s=%s: repo platform name %#v is not a valid pathname component", property.flagName, flag, nameStr)
			}
			platform, ok := platforms[name]
			if !ok {
				return nil, fmt.Errorf("--%s=%s: repo platform %#v is not declared; use --repo_platform=%s to declare it", property.flagName, flag, nameStr, nameStr)
			}
			if err := property.set(platform, value); err != nil {
				return nil, fmt.Errorf("--%s=%s: %w", property.flagName, flag, err)
			}
		}
	}

	sortedPlatforms := make([]repoPlatform, 0, len(platforms))
	for _, name := range slices.SortedFunc(
		maps.Keys(platforms),
		func(a, b path.Component) int { return strings.Compare(a.String(), b.String()) },
	) {
		platform := platforms[name]
		if (platform.osArch == "") != (platform.osName == "") {
			return nil, fmt.Errorf("repo platform %#v announces only one of repository_os.arch and repository_os.name; provide both --repo_platform_os_arch=%s=<value> and --repo_platform_os_name=%s=<value>, or neither", name.String(), name, name)
		}
		defaultEnvironment := maps.Clone(repoEnvironment)
		maps.DeleteFunc(defaultEnvironment, func(name, _ string) bool {
			_, ok := platform.environment[name]
			return ok
		})
		if platform.containerImage == nil {
			maps.Copy(platform.environment, defaultEnvironment)
		} else {
			platform.defaultEnvironment = defaultEnvironment
		}
		sortedPlatforms = append(sortedPlatforms, *platform)
	}
	return sortedPlatforms, nil
}
