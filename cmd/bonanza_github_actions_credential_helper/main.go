package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"bonanza.build/pkg/credentials/githubactions"
)

// bonanza_github_actions_credential_helper is a credential helper for
// bonanza_bazel's --credential_helper, which lets builds that run in
// GitHub Actions identify themselves to a credential service using the
// OpenID Connect token of the job. The job needs the "id-token: write"
// permission, and environment variable BONANZA_CREDENTIAL_SERVICE needs
// to be set to the value of --credential_service.
//
// Host policies of the credential service can then check claims such
// as "repository", "ref" and "event_name" of the token.
func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	ctx, cancelTimeout := context.WithTimeout(ctx, time.Minute)
	defer cancelTimeout()

	if err := githubactions.Run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Getenv, http.DefaultClient); err != nil {
		fmt.Fprintf(os.Stderr, "bonanza_github_actions_credential_helper: %s\n", err)
		os.Exit(1)
	}
}
