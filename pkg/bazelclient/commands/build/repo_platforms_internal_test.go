package build

import (
	"encoding/base64"
	"strings"
	"testing"

	"bonanza.build/pkg/model/oci"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

func TestGetRepoPlatforms(t *testing.T) {
	key := func(s string) string {
		return base64.StdEncoding.EncodeToString([]byte(s))
	}

	noVariables := map[string]string{}
	noNames := map[string]struct{}{}
	lookupEnv := func(name string) (string, bool) {
		value, ok := map[string]string{"CLIENT": "from client"}[name]
		return value, ok
	}

	t.Run("NoFlags", func(t *testing.T) {
		// No repo platforms are built in.
		platforms, err := getRepoPlatforms(repoPlatformFlags{}, map[string]string{"A": "1"}, lookupEnv)
		require.NoError(t, err)
		require.Empty(t, platforms)
	})

	t.Run("Declared", func(t *testing.T) {
		// Repo platforms are returned sorted by name. Keys may
		// contain "=", as names can't. If no key is provided,
		// the repo platform has no workers. Names may be any
		// pathname component, and may be declared repeatedly.
		platforms, err := getRepoPlatforms(repoPlatformFlags{
			names:              []string{"macos", "linux", "none", "riscv host+", "linux"},
			execPKIXPublicKeys: []string{"macos=" + key("macos key!"), "linux=" + key("linux key"), "riscv host+=" + key("riscv key")},
			osArch:             []string{"linux=amd64", "macos=aarch64"},
			osName:             []string{"linux=linux", "macos=mac os x"},
		}, noVariables, lookupEnv)
		require.NoError(t, err)
		require.Equal(t, []repoPlatform{
			{name: path.MustNewComponent("linux"), execPKIXPublicKey: []byte("linux key"), osArch: "amd64", osName: "linux", environment: noVariables, platformEnvironmentNames: noNames},
			{name: path.MustNewComponent("macos"), execPKIXPublicKey: []byte("macos key!"), osArch: "aarch64", osName: "mac os x", environment: noVariables, platformEnvironmentNames: noNames},
			{name: path.MustNewComponent("none"), environment: noVariables, platformEnvironmentNames: noNames},
			{name: path.MustNewComponent("riscv host+"), execPKIXPublicKey: []byte("riscv key"), environment: noVariables, platformEnvironmentNames: noNames},
		}, platforms)
	})

	t.Run("LastWins", func(t *testing.T) {
		platforms, err := getRepoPlatforms(repoPlatformFlags{
			names:              []string{"linux", "macos"},
			execPKIXPublicKeys: []string{"macos=" + key("old"), "linux=" + key("old"), "macos=" + key("new"), "linux=" + key("new")},
			osArch:             []string{"linux=x86", "linux=amd64", "macos=amd64", "macos=aarch64"},
			osName:             []string{"linux=freebsd", "linux=linux", "macos=macos"},
		}, noVariables, lookupEnv)
		require.NoError(t, err)
		require.Equal(t, []repoPlatform{
			{name: path.MustNewComponent("linux"), execPKIXPublicKey: []byte("new"), osArch: "amd64", osName: "linux", environment: noVariables, platformEnvironmentNames: noNames},
			{name: path.MustNewComponent("macos"), execPKIXPublicKey: []byte("new"), osArch: "aarch64", osName: "macos", environment: noVariables, platformEnvironmentNames: noNames},
		}, platforms)
	})

	t.Run("ContainerImage", func(t *testing.T) {
		// Container images are parsed by the client, so that
		// different spellings of the same image are equal.
		digest := strings.Repeat("0123456789abcdef", 4)
		platforms, err := getRepoPlatforms(repoPlatformFlags{
			names:           []string{"alpine", "debian"},
			containerImages: []string{"debian=docker://debian:13@sha256:" + digest, "alpine=docker://public.ecr.aws/docker/library/alpine@sha256:" + digest},
		}, noVariables, lookupEnv)
		require.NoError(t, err)
		alpine := util.Must(oci.ParseImageReference("docker://public.ecr.aws/docker/library/alpine@sha256:" + digest))
		debian := util.Must(oci.ParseImageReference("docker://registry-1.docker.io/library/debian@sha256:" + digest))
		require.Equal(t, []repoPlatform{
			{name: path.MustNewComponent("alpine"), containerImage: &alpine, environment: noVariables, defaultEnvironment: noVariables, platformEnvironmentNames: noNames},
			{name: path.MustNewComponent("debian"), containerImage: &debian, environment: noVariables, defaultEnvironment: noVariables, platformEnvironmentNames: noNames},
		}, platforms)
	})

	t.Run("Environment", func(t *testing.T) {
		// Variables of --repo_env should be propagated to all
		// repo platforms. The ones of --repo_platform_env only
		// apply to a single one, and take precedence. Without a
		// value, they are obtained from the client, and ignored
		// if not set.
		repoEnvironment := map[string]string{"PATH": "/usr/bin", "UNSET": "global", "CLIENT": "global"}
		platforms, err := getRepoPlatforms(repoPlatformFlags{
			names:              []string{"linux", "macos", "windows"},
			execPKIXPublicKeys: []string{"linux=" + key("linux key"), "macos=" + key("macos key"), "windows=" + key("windows key")},
			environment: []string{
				"windows=PATH=C:\\Old",
				"windows=PATH=C:\\Windows;C:\\a=b",
				"windows=CLIENT",
				"windows=UNSET",
				"windows=EMPTY=",
				"macos=EXTRA=1",
			},
		}, repoEnvironment, lookupEnv)
		require.NoError(t, err)
		require.Equal(t, []repoPlatform{
			{
				name:                     path.MustNewComponent("linux"),
				execPKIXPublicKey:        []byte("linux key"),
				environment:              map[string]string{"PATH": "/usr/bin", "UNSET": "global", "CLIENT": "global"},
				platformEnvironmentNames: noNames,
			},
			{
				name:                     path.MustNewComponent("macos"),
				execPKIXPublicKey:        []byte("macos key"),
				environment:              map[string]string{"PATH": "/usr/bin", "UNSET": "global", "CLIENT": "global", "EXTRA": "1"},
				platformEnvironmentNames: map[string]struct{}{"EXTRA": {}},
			},
			{
				name:                     path.MustNewComponent("windows"),
				execPKIXPublicKey:        []byte("windows key"),
				environment:              map[string]string{"PATH": "C:\\Windows;C:\\a=b", "UNSET": "global", "CLIENT": "from client", "EMPTY": ""},
				platformEnvironmentNames: map[string]struct{}{"PATH": {}, "CLIENT": {}, "EMPTY": {}},
			},
		}, platforms)
		require.Equal(t, map[string]string{"PATH": "/usr/bin", "UNSET": "global", "CLIENT": "global"}, repoEnvironment)
	})

	t.Run("EnvironmentWithContainerImage", func(t *testing.T) {
		// On a repo platform with a container image, the
		// environment of the image takes precedence over
		// --repo_env. The variables of --repo_env are thus kept
		// apart from the ones of --repo_platform_env, leaving out
		// the ones that --repo_platform_env overrides.
		digest := strings.Repeat("0123456789abcdef", 4)
		repoEnvironment := map[string]string{"PATH": "/usr/bin", "HOME": "/home/user"}
		platforms, err := getRepoPlatforms(repoPlatformFlags{
			names:           []string{"linux"},
			containerImages: []string{"linux=docker://debian@sha256:" + digest},
			environment:     []string{"linux=HOME=/root", "linux=LANG=C"},
		}, repoEnvironment, lookupEnv)
		require.NoError(t, err)
		debian := util.Must(oci.ParseImageReference("docker://debian@sha256:" + digest))
		require.Equal(t, []repoPlatform{
			{
				name:                     path.MustNewComponent("linux"),
				containerImage:           &debian,
				environment:              map[string]string{"HOME": "/root", "LANG": "C"},
				defaultEnvironment:       map[string]string{"PATH": "/usr/bin"},
				platformEnvironmentNames: map[string]struct{}{"HOME": {}, "LANG": {}},
			},
		}, platforms)
		require.Equal(t, map[string]string{"PATH": "/usr/bin", "HOME": "/home/user"}, repoEnvironment)
	})

	t.Run("Invalid", func(t *testing.T) {
		for _, testCase := range []struct {
			flags repoPlatformFlags
			err   string
		}{
			{repoPlatformFlags{names: []string{"macos"}, execPKIXPublicKeys: []string{"macos"}}, "--repo_platform_exec_pkix_public_key=macos is not of shape <name>=<value>"},
			{repoPlatformFlags{names: []string{"macos"}, execPKIXPublicKeys: []string{"macos=???"}}, "--repo_platform_exec_pkix_public_key=macos=???: failed to base64 decode PKIX public key: illegal base64 data at input byte 0"},
			// Repo platforms without workers have no public
			// key, as opposed to an empty one.
			{repoPlatformFlags{names: []string{"none"}, execPKIXPublicKeys: []string{"none="}}, "--repo_platform_exec_pkix_public_key=none=: PKIX public key is empty; leave out this flag for a repo platform without workers"},
			{repoPlatformFlags{names: []string{"mac/os"}}, "--repo_platform=mac/os: repo platform name \"mac/os\" is not a valid pathname component"},
			{repoPlatformFlags{names: []string{""}}, "--repo_platform=: repo platform name \"\" is not a valid pathname component"},
			{repoPlatformFlags{names: []string{"."}}, "--repo_platform=.: repo platform name \".\" is not a valid pathname component"},
			{repoPlatformFlags{names: []string{".."}}, "--repo_platform=..: repo platform name \"..\" is not a valid pathname component"},
			// Only --repo_platform declares a repo platform,
			// so that a typo in its name is reported.
			{
				repoPlatformFlags{names: []string{"linx"}, osName: []string{"linux=linux"}},
				"--repo_platform_os_name=linux=linux: repo platform \"linux\" is not declared; use --repo_platform=linux to declare it",
			},
			{repoPlatformFlags{execPKIXPublicKeys: []string{"linux=" + key("k")}}, "--repo_platform_exec_pkix_public_key=linux=aw==: repo platform \"linux\" is not declared; use --repo_platform=linux to declare it"},
			{repoPlatformFlags{osArch: []string{"linux=amd64"}}, "--repo_platform_os_arch=linux=amd64: repo platform \"linux\" is not declared; use --repo_platform=linux to declare it"},
			{repoPlatformFlags{environment: []string{"linux=PATH=/bin"}}, "--repo_platform_env=linux=PATH=/bin: repo platform \"linux\" is not declared; use --repo_platform=linux to declare it"},
			{repoPlatformFlags{names: []string{"linux"}, environment: []string{"linux==1"}}, "--repo_platform_env=linux==1: environment variable name of \"=1\" is empty"},
			{repoPlatformFlags{osName: []string{"linux"}}, "--repo_platform_os_name=linux is not of shape <name>=<value>"},
			// The operating system is announced as a whole.
			{
				repoPlatformFlags{names: []string{"linux"}, osArch: []string{"linux=amd64"}},
				"repo platform \"linux\" announces only one of repository_os.arch and repository_os.name; provide both --repo_platform_os_arch=linux=<value> and --repo_platform_os_name=linux=<value>, or neither",
			},
			{
				repoPlatformFlags{names: []string{"linux"}, osArch: []string{"linux=amd64", "linux="}, osName: []string{"linux=linux"}},
				"repo platform \"linux\" announces only one of repository_os.arch and repository_os.name; provide both --repo_platform_os_arch=linux=<value> and --repo_platform_os_name=linux=<value>, or neither",
			},
			{repoPlatformFlags{osName: []string{"=linux"}}, "--repo_platform_os_name==linux: repo platform name \"\" is not a valid pathname component"},
			{repoPlatformFlags{osArch: []string{".=amd64"}}, "--repo_platform_os_arch=.=amd64: repo platform name \".\" is not a valid pathname component"},
			// Container images are pinned by digest, and come
			// from a registry.
			{
				repoPlatformFlags{names: []string{"linux"}, containerImages: []string{"linux=docker://gcr.io/p/img:latest"}},
				"--repo_platform_container_image=linux=docker://gcr.io/p/img:latest: the image names tag \"latest\" without a digest; write docker://gcr.io/p/img@sha256:<hex>",
			},
			{
				repoPlatformFlags{names: []string{"linux"}, containerImages: []string{"linux=gcr.io/p/img@sha256:" + strings.Repeat("0", 64)}},
				"--repo_platform_container_image=linux=gcr.io/p/img@sha256:" + strings.Repeat("0", 64) + ": the image does not start with \"docker://\"",
			},
			{
				repoPlatformFlags{containerImages: []string{"linux=docker://ubuntu@sha256:" + strings.Repeat("0", 64)}},
				"--repo_platform_container_image=linux=docker://ubuntu@sha256:" + strings.Repeat("0", 64) + ": repo platform \"linux\" is not declared; use --repo_platform=linux to declare it",
			},
		} {
			_, err := getRepoPlatforms(testCase.flags, noVariables, lookupEnv)
			require.EqualError(t, err, testCase.err)
		}
	})
}
