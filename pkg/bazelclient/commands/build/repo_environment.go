package build

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"
)

// getRepoEnvironment converts the values of --repo_env, or those of
// --repo_platform_env for a single repo platform, to a map of
// environment variables. Values without a "=" refer to variables in the
// environment of the client, which are ignored if not set. If a
// variable is provided multiple times, the last value wins.
func getRepoEnvironment(flags []string, lookupEnv func(string) (string, bool)) (map[string]string, error) {
	environment := map[string]string{}
	for _, flag := range flags {
		name, value, hasValue := strings.Cut(flag, "=")
		if name == "" {
			return nil, fmt.Errorf("environment variable name of %#v is empty", flag)
		}
		if !hasValue {
			var ok bool
			if value, ok = lookupEnv(name); !ok {
				continue
			}
		}
		if !utf8.ValidString(name) || !utf8.ValidString(value) {
			return nil, fmt.Errorf("environment variable %#v is not valid UTF-8", name)
		}
		environment[name] = value
	}
	return environment, nil
}

// secretVariable is an environment variable whose name suggests that it
// holds credentials.
type secretVariable struct {
	// Description of the flag through which it was provided.
	flag string
	name string
}

// getSecretVariables returns the environment variables that look like
// they hold credentials, and are stored as part of the build.
//
// The client propagates the variables provided through --repo_env to
// every repo platform. These are only returned once, and only if there
// is a repo platform that doesn't override them.
func getSecretVariables(repoEnvironment map[string]string, repoPlatforms []repoPlatform, repoPlatformEnvFlags []string, lookupEnv func(string) (string, bool)) ([]secretVariable, error) {
	propagated := map[string]struct{}{}
	var platformVariables []secretVariable
	for _, repoPlatform := range repoPlatforms {
		var flags []string
		for _, flag := range repoPlatformEnvFlags {
			if variable, ok := strings.CutPrefix(flag, repoPlatform.name.String()+"="); ok {
				flags = append(flags, variable)
			}
		}
		environment, err := getRepoEnvironment(flags, lookupEnv)
		if err != nil {
			return nil, err
		}
		for _, name := range slices.Sorted(maps.Keys(environment)) {
			if looksLikeSecret(name) {
				platformVariables = append(platformVariables, secretVariable{
					flag: "--repo_platform_env of repo platform " + repoPlatform.name.String(),
					name: name,
				})
			}
		}
		for name := range repoEnvironment {
			if _, ok := environment[name]; !ok && looksLikeSecret(name) {
				propagated[name] = struct{}{}
			}
		}
	}

	var variables []secretVariable
	for _, name := range slices.Sorted(maps.Keys(propagated)) {
		variables = append(variables, secretVariable{flag: "--repo_env", name: name})
	}
	return append(variables, platformVariables...), nil
}

// secretNameParts are the parts of names of environment variables that
// indicate that they hold credentials.
var secretNameParts = map[string]struct{}{
	"AUTH":        {},
	"CREDENTIAL":  {},
	"CREDENTIALS": {},
	"KEY":         {},
	"KEYS":        {},
	"PASSWD":      {},
	"PASSWORD":    {},
	"SECRET":      {},
	"SECRETS":     {},
	"TOKEN":       {},
	"TOKENS":      {},
}

// secretNameSuffixes are suffixes of parts of names of environment
// variables that indicate that they hold credentials, such as in
// ACCESSTOKEN or APIKEY.
var secretNameSuffixes = []string{"APIKEY", "PASSWORD", "SECRET", "TOKEN"}

// locationNameParts are the last parts of names of environment
// variables that hold the location of credentials, not the credentials
// themselves, such as SSH_KEY_PATH.
var locationNameParts = map[string]struct{}{
	"DIR":  {},
	"FILE": {},
	"PATH": {},
}

// looksLikeSecret returns true if the name of an environment variable
// suggests that it holds credentials, such as GITHUB_TOKEN,
// AWS_SECRET_ACCESS_KEY or githubToken.
func looksLikeSecret(name string) bool {
	// Split the name into parts at characters other than letters
	// and digits, and where a lower case letter is followed by an
	// upper case letter.
	var parts []string
	start := 0
	for i, r := range name {
		isAlphanumeric := r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9'
		if !isAlphanumeric || (r >= 'A' && r <= 'Z' && i > 0 && name[i-1] >= 'a' && name[i-1] <= 'z') {
			if start < i {
				parts = append(parts, strings.ToUpper(name[start:i]))
			}
			start = i
			if !isAlphanumeric {
				start = i + 1
			}
		}
	}
	if start < len(name) {
		parts = append(parts, strings.ToUpper(name[start:]))
	}

	if len(parts) == 0 {
		return false
	}
	if _, ok := locationNameParts[parts[len(parts)-1]]; ok {
		return false
	}
	for _, part := range parts {
		if _, ok := secretNameParts[part]; ok {
			return true
		}
		for _, suffix := range secretNameSuffixes {
			if strings.HasSuffix(part, suffix) {
				return true
			}
		}
	}
	return false
}
