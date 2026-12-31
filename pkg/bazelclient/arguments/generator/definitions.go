// Copyright The Bazel Authors. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package main

var enumTypes = map[string][]string{
	"Color": {
		"yes",
		"no",
		"auto",
	},
	"HelpVerbosity": {
		"long",
		"medium",
		"short",
	},
	"LockfileMode": {
		"off",
		"update",
		"refresh",
		"error",
	},
	"MessageFormat": {
		"pretty",
		"json",
	},
	"OrderOutput": {
		"auto",
		"deps",
		"full",
		"no",
	},
	"TestOutput": {
		"summary",
		"errors",
		"all",
		"streamed",
	},
	"QueryOutput": {
		"build",
		"label",
		"label_kind",
		"package",
		"proto",
		"streamed_proto",
	},
}

var startupFlags = []flag{
	{
		longName:    "bazelrc",
		description: "The location of the user .bazelrc file containing default values of Bazel options. /dev/null indicates that all further `--bazelrc`s will be ignored, which is useful to disable the search for a user rc file, e.g. in release builds. This option can also be specified multiple times. E.g. with `--bazelrc=x.rc --bazelrc=y.rc --bazelrc=/dev/null --bazelrc=z.rc`, 1) x.rc and y.rc are read. 2) z.rc is ignored due to the prior /dev/null. If unspecified, Bazel uses the first .bazelrc file it finds in the following two locations: the workspace directory, then the user's home directory. Note: command line options will always supersede any option in bazelrc.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "home_rc",
		description: "Whether or not to look for the home bazelrc file at $HOME/.bazelrc.",
		flagType: boolFlagType{
			defaultValue: true,
		},
	},
	{
		longName:    "ignore_all_rc_files",
		description: "Disables all rc files, regardless of the values of other rc-modifying flags, even if these flags come later in the list of startup options.",
		flagType: boolFlagType{
			defaultValue: false,
		},
	},
	{
		longName:    "system_rc",
		description: "Whether or not to look for the system-wide bazelrc.",
		flagType: boolFlagType{
			defaultValue: true,
		},
	},
	{
		longName:    "workspace_rc",
		description: "Whether or not to look for the workspace bazelrc file at $workspace/.bazelrc.",
		flagType: boolFlagType{
			defaultValue: true,
		},
	},
}

var commonFlags = []flag{
	{
		longName:    "action_credential_hosts",
		description: "Names hosts for which the commands of build actions having a given mnemonic may obtain credentials from the worker, in the form of <mnemonic>=<host>[,<host>...]. Like Bazel's --strategy, the mnemonic is the only thing that identifies the actions, and any rule may create actions with any mnemonic. Unlike --strategy, the mnemonic is required, and there is no counterpart of --strategy_regexp. If a mnemonic is provided multiple times, the last value wins. The results of actions depend on whether the build may obtain credentials for each of the hosts listed, and so do the outputs built from them. Requires --credential_service.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "browser_url",
		description: "URL at which the Bonanza Browser service is hosted. This causes command line output to contain clickable links to the Bonanza Browser service.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "build_request_id",
		description: "Unique identifier, in UUID format, for the build being run.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "color",
		description: "Use terminal controls to colorize output.",
		flagType: enumFlagType{
			enumType:     "Color",
			defaultValue: "auto",
		},
	},
	{
		longName:    "credential_helper",
		description: "Configures a credential helper conforming to the Credential Helper Specification, in the form [scope=]path, to use for obtaining credentials for connections to the remote cache, remote executor and credential service. The scope is a host name, optionally prefixed with \"*.\" to also match its subdomains. Helpers for a more specific scope take precedence, and a helper without a scope applies to all other endpoints. The path may be absolute, start with %workspace%, or be looked up through $PATH. May be specified multiple times.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "credential_helper_cache_duration",
		description: "How long to cache credentials for if the credential helper doesn't return an expiration time.",
		flagType:    stringFlagType{defaultValue: "30m"},
	},
	{
		longName:    "credential_helper_timeout",
		description: "Configures the timeout for a credential helper. Credential helpers failing to respond within this timeout will fail the invocation.",
		flagType:    stringFlagType{defaultValue: "10s"},
	},
	{
		longName:    "credential_host",
		description: "Name of a host for which credentials are obtained from the credential helper configured for it (see --credential_helper) if it returns any, or otherwise read from the user's .netrc file (located through $NETRC, or at ~/.netrc), and handed to the credential service, which only gives them to workers that its policy permits to receive them. Credentials are never sent to the builder, nor placed in actions. May be provided multiple times. Requires --credential_service.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "credential_service",
		description: "A URI of a bonanza_credential_service endpoint, from which a grant is obtained that the build carries. Workers present the grant to obtain credentials for the hosts they access. The supported schemas are grpcs (grpc with TLS enabled), unix (local UNIX sockets) and grpc to loopback addresses, as the user's credentials are sent to it.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "enable_platform_specific_config",
		description: "If true, Bazel picks up host-OS-specific config lines from bazelrc files. For example, if the host OS is Linux and you run bazel build, Bazel picks up lines starting with build:linux. Supported OS identifiers are linux, macos, windows, freebsd, and openbsd. Enabling this flag is equivalent to using --config=linux on Linux, --config=windows on Windows, etc.",
		flagType: boolFlagType{
			defaultValue: false,
		},
	},
	{
		longName:    "ignore_dev_dependency",
		description: "If true, Bazel ignores `bazel_dep` and `use_extension` declared as `dev_dependency` in the MODULE.bazel of the root module. Note that, those dev dependencies are always ignored in the MODULE.bazel if it's not the root module regardless of the value of this flag.",
		flagType: boolFlagType{
			defaultValue: false,
		},
	},
	{
		longName:    "invocation_id",
		description: "Unique identifier, in UUID format, for the command being run.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "lockfile_mode",
		description: "Specifies how and whether or not to use the lockfile. Valid values are `update` to use the lockfile and update it if there are changes, `refresh` to additionally refresh mutable information (yanked versions and previously missing modules) from remote registries from time to time, `error` to use the lockfile but throw an error if it's not up-to-date, or `off` to neither read from or write to the lockfile.",
		flagType: enumFlagType{
			enumType:     "LockfileMode",
			defaultValue: "update",
		},
	},
	{
		longName:    "message_format",
		description: "Format in which messages, such as evaluation keys, are displayed. Valid values are `pretty` to display messages using a syntax that is specific to their type where possible (e.g., Starlark values are displayed using Starlark syntax), or `json` to always display them as JSON.",
		flagType: enumFlagType{
			enumType:     "MessageFormat",
			defaultValue: "pretty",
		},
	},
	{
		longName:    "override_module",
		description: "Override a module with a local path in the form of <module name>=<path>. If the given path is an absolute path, it will be used as it is. If the given path is a relative path, it is relative to the current working directory. If the given path starts with '%workspace%, it is relative to the workspace root, which is the output of `bazel info workspace`. If the given path is empty, then remove any previous overrides.",
		flagType:    keyedPathListFlagType{},
	},
	{
		longName:    "registry",
		description: "Specifies the registries to use to locate Bazel module dependencies. The order is important: modules will be looked up in earlier registries first, and only fall back to later registries when they're missing from the earlier ones.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "remote_cache",
		description: "A URI of a bonanza_storage_frontend endpoint. The supported schemas are grpc, grpcs (grpc with TLS enabled) and unix (local UNIX sockets). Specify grpc:// or unix: schema to disable TLS.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "remote_cache_compression",
		description: "If enabled, compress the contents of files using canonical Zstandard prior to uploading them to storage.",
		flagType: boolFlagType{
			defaultValue: true,
		},
	},
	{
		longName:    "remote_encryption_seed",
		description: "A base64 encoded secret from which the keys that are used to encrypt objects prior to uploading them to storage are derived. A separate key is derived for each kind of object (e.g., files, directories, analysis results). The secret must be at least 16 bytes in size, but 32 random bytes are recommended, which can be generated by running 'head -c 32 /dev/urandom | base64'.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "remote_executor",
		description: "A URI of a bonanza_scheduler endpoint. The supported schemas are grpc, grpcs (grpc with TLS enabled) and unix (local UNIX sockets). Specify grpc:// or unix: schema to disable TLS.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "remote_executor_builder_pkix_public_key",
		description: "The PKIX public key of the bonanza_builder processes to which to send builds.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "remote_executor_client_private_key",
		description: "Path of a file containing an elliptic-curve private key that is used to encrypt build requests that are submitted to bonanza_scheduler. If the given path starts with '%workspace%', it is relative to the workspace root.",
		flagType:    pathFlagType{},
	},
	{
		longName:    "remote_executor_client_certificate_chain",
		description: "Path of a file containing a certificate chain that corresponds to the elliptic-curve private key that is used to encrypt build requests that are submitted to bonanza_scheduler. If the given path starts with '%workspace%', it is relative to the workspace root.",
		flagType:    pathFlagType{},
	},
	{
		longName:    "remote_executor_fetcher_pkix_public_key",
		description: "The PKIX public key of the bonanza_fetcher processes to which to send requests to fetch Bazel module dependencies and files needed by repository rules.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "remote_executor_graph_analyzer_pkix_public_key",
		description: "The PKIX public key of the bonanza_graph_analyzer processes to which to send requests to analyze the build graphs of previous builds.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "remote_hoisted_keys_file",
		description: "Path of a file containing the keys that should be hoisted, which controls how the results of builds are partitioned into cacheable units. Keys that are listed are cached individually, while all others are cached as part of the keys depending on them. This file can be created using the 'train-hoisted-keys' command, which writes to the same path. If the given path starts with '%workspace%', it is relative to the workspace root, and treated as empty outside of a workspace. If the file does not exist or the path is empty, builds proceed as if the file contains no keys. If the file contains no keys, only keys whose values are provided as part of the build are cached individually, in addition to keys whose results are tall. If the file contains a 'footprint-source-keys' line, which training writes if footprints pay off for the workspace, builds compare the footprints of keys to obtain their results without looking up the keys they depend on.",
		flagType: pathFlagType{
			stringFlagType: stringFlagType{
				defaultValue: "%workspace%/.bonanza/hoisted_keys",
			},
		},
	},
	{
		longName:    "remote_instance_name",
		description: "Value to pass as instance_name in the remote execution API.",
		flagType:    stringFlagType{},
	},
	{
		longName:    "repo_credential_hosts",
		description: "Names hosts for which the commands that module extensions and repository rules run through execute() may obtain credentials from the worker, in the form of [<rule>=]<host>[,<host>...]. <rule> is either the canonical Starlark identifier of a single module extension or repository rule (e.g., \"@@bazel_tools+//tools/build_defs/repo:git.bzl%git_repository\"), or just its name (e.g., \"git_repository\"), which applies to all module extensions and repository rules having that name, including those of dependencies. Prefer the former, as it prevents dependencies from obtaining credentials by declaring a rule having the same name. They may still do so by using the rule itself, if its attributes can make it run commands (e.g., patch_cmds of git_repository). The identifier takes precedence over the name, which takes precedence over the value without <rule>, which applies to all module extensions and repository rules, including those of dependencies. As identifiers contain the canonical name of a repo, they need to be updated if that repo is renamed (e.g., by using multiple versions of a module); if they are not, the value for the name or the one without <rule> applies. Without such a value, commands may not obtain credentials for any host. Lists of hosts are not merged: if a rule is provided multiple times, the last value wins, and an empty list gives a rule no hosts. The results of commands depend on whether the build may obtain credentials for each of the hosts listed, so listing fewer hosts lets more results be shared. Hosts that are only accessed through download() need not be listed. Requires --credential_service.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "repo_env",
		description: "Specifies an environment variable to provide to module extensions and repository rules, in the form of <name>=<value>. If only a name is given, the value is taken from the environment of bonanza_bazel. Module extensions and repository rules see these both through getenv() and repository_os.environ, and in the commands they run. Like in Bazel, they are provided to all of them, regardless of the repo platform on which they are evaluated, provided that it is declared through --repo_platform. Variables provided through --repo_platform_env and the ones stored in the configuration of the container image of a repo platform (see --repo_platform_container_image) take precedence. No other environment variables are provided.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "repo_platform",
		description: "Declares a repo platform on which module extensions and repository rules can be evaluated. None are built in. The other --repo_platform_* flags provide its properties, and can only be provided for repo platforms that are declared through this flag. Names of repo platforms are used as pathname components, meaning they cannot be empty, \".\" or \"..\", and cannot contain slashes. The repo platforms on which module extensions and repository rules are evaluated are controlled by --repo_strategy. A repo platform for which no --repo_platform_exec_pkix_public_key is provided has no workers. Unlike Bazel, in which module extensions and repository rules always observe the host on which Bazel runs, the results of the ones evaluated on such a repo platform don't depend on the contents of any host. On it, unless it has a container image (see --repo_platform_container_image), paths outside the input root (\"/input_root\") don't exist, which() returns None, and running a command, reading or listing such a path, or leaving a symbolic link to it in a repo fails. This flag may be provided multiple times, also for the same repo platform.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "repo_platform_container_image",
		description: "The container image that provides the file system of a repo platform, in the form of <name>=docker://<registry>/<repository>@sha256:<digest>. The repo platform must be declared through --repo_platform. Paths outside the input root (\"/input_root\") are then resolved in the image, without running commands on a worker, and module extensions and repository rules only depend on the parts of the image they look at. The digest is required, as tags are mutable. The environment variables stored in the configuration of the image are provided as well. They take precedence over --repo_env, and --repo_platform_env takes precedence over them, one variable at a time. If the image is an image index, the entry is chosen using --repo_platform_os_name and --repo_platform_os_arch. A repo platform with a container image can't have workers yet. This flag may be provided multiple times. If it is provided multiple times for the same repo platform, the last one wins.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "repo_platform_env",
		description: "Specifies an environment variable that module extensions and repository rules observe on a single repo platform, in the form of <name>=<variable>=<value>. It takes precedence over a variable provided through --repo_env, which applies to all repo platforms, and over one stored in the configuration of the container image of the repo platform. If only <name>=<variable> is given, the value is taken from the environment of bonanza_bazel. If it is not set there, the flag is ignored, meaning that a variable stored in the image or provided through --repo_env remains in place. Unlike Bazel, which only has --repo_env, this lets repo platforms differ in variables such as PATH. This flag may be provided multiple times.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "repo_platform_exec_pkix_public_key",
		description: "The PKIX public key of the workers of a repo platform that are used to execute commands as part of module extensions and repository rules, in the form of <name>=<base64 encoded key>. The repo platform must be declared through --repo_platform. The key cannot be empty: without this flag, the repo platform has no workers. This flag may be provided multiple times. If it is provided multiple times for the same repo platform, the last one wins.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "repo_platform_os_arch",
		description: "The name of the architecture of the workers of a repo platform, as announced via repository_os.arch, in the form of <name>=<value>. This should match the value of the \"os.arch\" Java property converted to lower case (e.g., \"aarch64\" for ARM64, \"amd64\" for x86-64, \"x86\" for x86-32). It must be provided together with --repo_platform_os_name. If neither is provided, the architecture stored in the configuration of the container image of the repo platform is announced (see --repo_platform_container_image), unless the image is an image index, whose entry is chosen using this flag. Otherwise, reading repository_os.arch fails. This flag may be provided multiple times. If it is provided multiple times for the same repo platform, the last one wins.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "repo_platform_os_name",
		description: "The name of the operating system of the workers of a repo platform, as announced via repository_os.name, in the form of <name>=<value>. This should match the value of the \"os.name\" Java property converted to lower case (e.g., \"linux\", \"mac os x\", \"windows 10\"). It must be provided together with --repo_platform_os_arch. If neither is provided, the operating system stored in the configuration of the container image of the repo platform is announced (see --repo_platform_container_image), unless the image is an image index, whose entry is chosen using this flag. Otherwise, reading repository_os.name fails. This flag may be provided multiple times. If it is provided multiple times for the same repo platform, the last one wins.",
		flagType:    stringListFlagType{},
	},
	{
		longName:    "repo_strategy",
		description: "Specifies the repo platform on which module extensions and repository rules are evaluated, in the form of [<rule>=]<platform>. <rule> is the name of a module extension as provided to use_extension(), or of the global to which the result of repository_rule() was assigned (e.g., \"git_repository\"), and applies to all module extensions and repository rules having that name. Without <rule>, the repo platform applies to everything for which no other value is provided. <platform> is the name of a repo platform that is declared through --repo_platform. There is no default repo platform: if no value without <rule> is provided, module extensions and repository rules for which no other value is provided fail. Like Bazel's --strategy, this flag may be provided multiple times, and if it is provided multiple times for the same rule, the last one wins. Unlike --strategy, a value without <rule> sets the default, for which Bazel has a separate flag, --spawn_strategy.",
		flagType:    stringListFlagType{},
	},
}

var commands = map[string]command{
	"build": {
		ancestor: "common",
		flags: []flag{
			{
				longName:    "aspects",
				description: "Comma-separated list of aspects to be applied to top-level targets. Aspects are specified in the form <bzl-file-label>%<aspect_name>, for example '//tools:my_def.bzl%my_aspect'.",
				flagType:    stringListFlagType{},
			},
			{
				longName:    "aspects_parameters",
				description: "Specifies the values of the command-line aspects parameters. Each parameter value is specified via <param_name>=<param_value>, for example 'my_param=my_val'. Parameters apply to all aspects that have a public attr with the same name.",
				flagType:    stringListFlagType{},
			},
			{
				longName:    "build_tag_filters",
				description: "Specifies a comma-separated list of tags. Each tag can be optionally preceded with '-' to specify excluded tags. Only those targets will be built that contain at least one included tag and do not contain any excluded tags.",
				flagType:    stringFlagType{},
			},
			{
				longName:    "embed_label",
				description: "Embed source control revision or release label in binary.",
				flagType:    stringFlagType{},
			},
			{
				longName:    "extra_default_output_groups",
				description: "A list of comma-separated output group names to treat as part of the default set of output groups. Unlike --output_groups=+foo, which is always built, an extra default output group is only built when the default set is: it is omitted if --output_groups contains an unprefixed group, and can be removed with --output_groups=-foo. No error is reported if they are absent from a top-level target or aspect.",
				flagType:    stringListFlagType{},
			},
			{
				longName:    "host_platform",
				description: "The label of a platform rule that describes the host system. If --platforms is not provided, it is also used as the target platform.",
				flagType: stringFlagType{
					defaultValue: "@platforms//host",
				},
			},
			{
				longName:    "incompatible_fail_on_unknown_output_groups",
				description: "If true, building explicitly requested output groups that are not present on any top-level target or aspect fails the build.",
				flagType: boolFlagType{
					defaultValue: false,
				},
			},
			{
				longName:    "keep_going",
				shortName:   "k",
				description: "Continue as much as possible after an error. While the target that failed and those that depend on it cannot be analyzed, other prerequisites of these targets can be.",
				flagType: boolFlagType{
					defaultValue: false,
				},
			},
			{
				longName:    "output_groups",
				description: "A list of comma-separated output group names, each of which optionally prefixed by a + or a -. A group prefixed by + is added to the default set of output groups, while a group prefixed by - is removed from the default set. If at least one group is not prefixed, the default set of output groups is omitted.",
				flagType:    stringListFlagType{},
			},
			{
				longName:    "platforms",
				description: "The labels of the platform rules describing the target platforms for the current command.",
				flagType:    stringFlagType{},
			},
			{
				longName:    "workspace_status_command",
				description: "A command invoked at the beginning of the build to provide status information about the workspace in the form of key/value pairs.",
				flagType:    stringFlagType{},
			},
		},
		takesArguments: true,
	},
	"clean": {
		ancestor: "build",
	},
	"download-outputs": {
		// Inherit from "build" for the same reason as
		// "export-archive".
		ancestor:       "build",
		takesArguments: true,
	},
	"export-archive": {
		// Inherit from "build", so that flags for accessing
		// storage that are specified for builds in .bazelrc
		// files apply to this command as well.
		ancestor: "build",
		flags: []flag{
			{
				longName:    "root",
				description: "The reference of the root object of a DAG to export, in base64url encoded form without padding. Decoding parameters that follow references in logs and URLs (i.e., \".\" and anything after it) must be omitted. This option can be specified multiple times.",
				flagType:    stringListFlagType{},
			},
			{
				longName:    "tag",
				description: "A tag to export in the form of <signature public key>:<key hash>, together with the DAG that it references. Both parts must be in base64url encoded form without padding, and the public key must be in PKIX, ASN.1 DER form. This option can be specified multiple times.",
				flagType:    stringListFlagType{},
			},
		},
		takesArguments: true,
	},
	"help": {
		ancestor: "common",
		flags: []flag{
			{
				longName:    "help_verbosity",
				description: "Select the verbosity of the help command.",
				flagType: enumFlagType{
					enumType:     "HelpVerbosity",
					defaultValue: "medium",
				},
			},
			{
				longName:    "long",
				shortName:   "l",
				description: "Show full description of each option, instead of just its name.",
				flagType: expansionFlagType{
					expandsTo: []string{
						"--help_verbosity=long",
					},
				},
			},
			{
				longName:    "short",
				description: "Show only the names of the options, not their types or meanings.",
				flagType: expansionFlagType{
					expandsTo: []string{
						"--help_verbosity=short",
					},
				},
			},
		},
		takesArguments: true,
	},
	"import-archive": {
		// Inherit from "build" for the same reason as
		// "export-archive".
		ancestor:       "build",
		takesArguments: true,
	},
	"info": {
		ancestor: "build",
		flags: []flag{
			{
				longName:    "show_make_env",
				description: "Include the \"Make\" environment in the output.",
				flagType:    boolFlagType{},
			},
		},
		takesArguments: true,
	},
	"license": {
		ancestor: "common",
	},
	"query": {
		ancestor: "common",
		flags: []flag{
			{
				longName:    "implicit_deps",
				description: "If enabled, implicit dependencies will be included in the dependency graph over which the query operates. An implicit dependency is one that is not explicitly specified in the BUILD file but added by Bazel.",
				flagType: boolFlagType{
					defaultValue: true,
				},
			},
			{
				longName:    "order_output",
				description: "Output the results unordered (no), dependency-ordered (deps), or fully ordered (full). The default is 'auto', meaning that results are output in lexicographical order, except for somepath(), whose results are output dependency-ordered. Unlike Bazel, 'deps' yields the same order as 'full'.",
				flagType: enumFlagType{
					enumType:     "OrderOutput",
					defaultValue: "auto",
				},
			},
			{
				longName:    "output",
				description: "The format in which the query results should be printed. Allowed values for query are: build, label, label_kind, package, proto and streamed_proto.",
				flagType: enumFlagType{
					enumType:     "QueryOutput",
					defaultValue: "label",
				},
			},
		},
		takesArguments: true,
	},
	"print-mount-configuration": {
		// Inherit from "build" for the same reason as
		// "export-archive".
		ancestor:       "build",
		takesArguments: true,
	},
	"record-build-graphs": {
		// Inherit from "build" for the same reason as
		// "export-archive".
		ancestor:       "build",
		takesArguments: true,
	},
	"run": {
		ancestor: "build",
		flags: []flag{
			{
				longName:    "run_under",
				description: "Prefix to insert before the executables for the 'test' and 'run' commands. If the value is 'foo -bar', and the execution command line is 'test_binary -baz', then the final command line is 'foo -bar test_binary -baz'.This can also be a label to an executable target. Some examples are: 'valgrind', 'strace', 'strace -c', 'valgrind --quiet --num-callers=20', '//package:target', '//package:target --options'.",
				flagType:    stringFlagType{},
			},
		},
		takesArguments: true,
	},
	"test": {
		ancestor: "build",
		flags: []flag{
			{
				longName:    "test_output",
				description: "Specifies desired output mode. Valid values are 'summary' to output only test status summary, 'errors' to also print test logs for failed tests, 'all' to print logs for all tests and 'streamed', which behaves like 'all'.",
				flagType: enumFlagType{
					enumType:     "TestOutput",
					defaultValue: "summary",
				},
			},
			{
				longName:    "test_tag_filters",
				description: "Specifies a comma-separated list of test tags. Each tag can be optionally preceded with '-' to specify excluded tags. Only those test targets will be executed that contain at least one included tag and do not contain any excluded tags.",
				flagType:    stringFlagType{},
			},
		},
		takesArguments: true,
	},
	"train-hoisted-keys": {
		// Inherit from "build" for the same reason as
		// "export-archive".
		ancestor: "build",
		flags: []flag{
			{
				longName:    "maximum_hoisted_keys",
				description: "The maximum number of keys to hoist. As every build needs to look up all of these, this limits how many lookups are performed by a build without any changes. Lowering it makes such builds faster, at the cost of reusing fewer results if there are changes.",
				flagType: uint32FlagType{
					defaultValue: 1000,
				},
			},
		},
		takesArguments: true,
	},
	"version": {
		ancestor: "common",
		flags: []flag{
			{
				longName:    "gnu_format",
				description: "If set, write the version to stdout using the conventions described in the GNU standards.",
				flagType:    boolFlagType{},
			},
		},
	},
}
