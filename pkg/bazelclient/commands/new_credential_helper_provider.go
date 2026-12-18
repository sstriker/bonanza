package commands

import (
	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/bazelclient/credentialhelper"
	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/bazelclient/logging"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

// NewCredentialHelperProviderFromFlags creates a provider for the
// credential helpers configured through --credential_helper,
// --credential_helper_timeout and --credential_helper_cache_duration.
// It is used by all commands that connect to remote services.
//
// Commands like "export-archive" may be run outside of a workspace, in
// which case workspacePath is nil. Helpers with an absolute path or a
// path that is looked up through $PATH can still be used, while
// helpers with a path relative to %workspace% fail when used.
func NewCredentialHelperProviderFromFlags(logger logging.Logger, commonFlags *arguments.CommonFlags, workspacePath path.Parser) *credentialhelper.Provider {
	var workspacePathString string
	if workspacePath != nil {
		workspaceBuilder, scopeWalker := path.EmptyBuilder.Join(path.VoidScopeWalker)
		if err := path.Resolve(workspacePath, scopeWalker); err != nil {
			logger.Fatal(formatted.Textf("Failed to resolve workspace path: %s", err))
		}
		var err error
		workspacePathString, err = path.LocalFormat.GetString(workspaceBuilder)
		if err != nil {
			logger.Fatal(formatted.Textf("Failed to obtain workspace path: %s", err))
		}
	}
	credentialHelperTimeout, err := credentialhelper.ParseDuration(commonFlags.CredentialHelperTimeout)
	if err != nil {
		logger.Fatal(formatted.Textf("Invalid --credential_helper_timeout: %s", err))
	}
	credentialHelperCacheDuration, err := credentialhelper.ParseDuration(commonFlags.CredentialHelperCacheDuration)
	if err != nil {
		logger.Fatal(formatted.Textf("Invalid --credential_helper_cache_duration: %s", err))
	}
	credentialHelpers, err := credentialhelper.NewProviderFromFlags(commonFlags.CredentialHelper, credentialHelperTimeout, credentialHelperCacheDuration, workspacePathString, clock.SystemClock)
	if err != nil {
		logger.Fatal(formatted.Text(err.Error()))
	}
	return credentialHelpers
}
