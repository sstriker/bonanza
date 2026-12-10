package build

import (
	"encoding/base64"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

// defaultRepoPlatformName is the name of the repo platform on which
// module extensions and repository rules are evaluated.
const defaultRepoPlatformName = "default"

// repoPlatform holds the properties of a repo platform, as provided
// through the --repo_platform* flags.
type repoPlatform struct {
	name              string
	execPKIXPublicKey []byte
	osArch            string
	osName            string
	// Environment variables that take precedence over the ones
	// provided through --repo_env.
	environment map[string]string
}

// repoPlatformFlags holds the values of all flags that declare repo
// platforms or set their properties.
type repoPlatformFlags struct {
	// --repo_platform_exec_pkix_public_key, of shape <name>=<key>.
	execPKIXPublicKeys []string
	// --repo_platform_os_arch and --repo_platform_os_name, of shape
	// <name>=<value>.
	osArch []string
	osName []string
	// --repo_platform_env, of shape <name>=<variable>[=<value>].
	environment []string
}

// getRepoPlatforms converts the values of the --repo_platform* flags
// to a list of repo platforms that is sorted by name. A repo platform
// exists if any flag names it. The default repo platform always
// exists.
//
// Names of repo platforms are used as pathname components, as files
// captured from a repo platform are placed in a directory named after
// it.
//
// If a property of a repo platform is provided multiple times, the
// last value wins.
func getRepoPlatforms(flags repoPlatformFlags, lookupEnv func(string) (string, bool)) ([]repoPlatform, error) {
	platforms := map[string]*repoPlatform{
		defaultRepoPlatformName: {name: defaultRepoPlatformName},
	}
	// getPlatform splits a flag value at the first "=", and returns
	// the repo platform named by the part before it.
	getPlatform := func(flagName, flag, shape string) (*repoPlatform, string, error) {
		name, value, ok := strings.Cut(flag, "=")
		if !ok {
			return nil, "", fmt.Errorf("--%s=%s is not of shape %s", flagName, flag, shape)
		}
		if _, ok := path.NewComponent(name); !ok {
			return nil, "", fmt.Errorf("--%s=%s: repo platform name %#v is not a valid pathname component", flagName, flag, name)
		}
		if name == noneRepoPlatformName {
			return nil, "", fmt.Errorf("--%s=%s: repo platform %#v is built in, and cannot be given properties", flagName, flag, name)
		}
		platform, ok := platforms[name]
		if !ok {
			platform = &repoPlatform{name: name}
			platforms[name] = platform
		}
		return platform, value, nil
	}

	for _, flag := range flags.execPKIXPublicKeys {
		platform, key, err := getPlatform("repo_platform_exec_pkix_public_key", flag, "<name>=<PKIX public key>")
		if err != nil {
			return nil, err
		}
		// Keys may contain "=" due to base64 padding, which is
		// why the value is split at the first "=".
		if platform.execPKIXPublicKey, err = base64.StdEncoding.DecodeString(key); err != nil {
			return nil, fmt.Errorf("--repo_platform_exec_pkix_public_key=%s: failed to base64 decode PKIX public key: %w", flag, err)
		}
		if len(platform.execPKIXPublicKey) == 0 {
			return nil, fmt.Errorf("--repo_platform_exec_pkix_public_key=%s: PKIX public key is empty", flag)
		}
	}

	for _, property := range []struct {
		flagName string
		flags    []string
		field    func(*repoPlatform) *string
	}{
		{"repo_platform_os_arch", flags.osArch, func(p *repoPlatform) *string { return &p.osArch }},
		{"repo_platform_os_name", flags.osName, func(p *repoPlatform) *string { return &p.osName }},
	} {
		for _, flag := range property.flags {
			platform, value, err := getPlatform(property.flagName, flag, "<name>=<value>")
			if err != nil {
				return nil, err
			}
			*property.field(platform) = value
		}
	}

	environmentFlags := map[*repoPlatform][]string{}
	for _, flag := range flags.environment {
		platform, variable, err := getPlatform("repo_platform_env", flag, "<name>=<variable>[=<value>]")
		if err != nil {
			return nil, err
		}
		environmentFlags[platform] = append(environmentFlags[platform], variable)
	}
	for platform, variables := range environmentFlags {
		var err error
		if platform.environment, err = getRepoEnvironment(variables, lookupEnv); err != nil {
			return nil, fmt.Errorf("--repo_platform_env of repo platform %#v: %w", platform.name, err)
		}
	}

	sortedPlatforms := make([]repoPlatform, 0, len(platforms))
	for _, name := range slices.Sorted(maps.Keys(platforms)) {
		sortedPlatforms = append(sortedPlatforms, *platforms[name])
	}
	return sortedPlatforms, nil
}
