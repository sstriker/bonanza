package analysis

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"iter"
	"net/url"
	"slices"
	"strings"

	"bonanza.build/pkg/crypto"
	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"
	"bonanza.build/pkg/remoteexecution"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

var fetchActionObjectType = util.Must(protorecord.NewKey(model_fetch_pb.ActionView{}.Type()))

func (c *baseComputer[TReference, TMetadata]) ComputeHTTPFileContentsValue(ctx context.Context, key model_analysis_pb.HttpFileContents_KeyView, e HTTPFileContentsEnvironment[TReference, TMetadata]) (PatchedHTTPFileContentsValue[TMetadata], error) {
	fetchOptions := key.GetFetchOptions()
	if !fetchOptions.IsSet() {
		return PatchedHTTPFileContentsValue[TMetadata]{}, errors.New("no fetch options provided")
	}
	target := fetchOptions.GetTarget()
	if !target.IsSet() {
		return PatchedHTTPFileContentsValue[TMetadata]{}, errors.New("no target provided")
	}

	// Depend on whether the build may use credentials for each of
	// the hosts that are accessed. The result of a fetch that used
	// credentials is then only reused by builds that may use them
	// as well, and so are any results derived from it. Builds that
	// may not use them fetch the file again, without credentials.
	credentialGrant, authorizedHosts, gotCredentialHostAccess := c.getCredentialHostAccess(e, getURLHosts(target.GetUrls().Values()))

	actionEncodersValue := e.GetActionEncodersValue(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	actionEncoders, gotActionEncoders := e.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	fetchPlatform := e.GetRegisteredFetchPlatformValue(&model_analysis_pb.RegisteredFetchPlatform_KeyBuilder{})
	fileCreationParametersValue := e.GetFileCreationParametersValue(&model_analysis_pb.FileCreationParameters_KeyBuilder{})
	registeredFetchPlatformValue := e.GetRegisteredFetchPlatformValue(&model_analysis_pb.RegisteredFetchPlatform_KeyBuilder{})
	if !actionEncodersValue.IsSet() ||
		!gotActionEncoders ||
		!fetchPlatform.IsSet() ||
		!fileCreationParametersValue.IsSet() ||
		!registeredFetchPlatformValue.IsSet() ||
		!gotCredentialHostAccess {
		return PatchedHTTPFileContentsValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	fetchPlatformECDHPublicKey, err := crypto.ParsePKIXECDHPublicKey(registeredFetchPlatformValue.Message.GetFetchPlatformPkixPublicKey())
	if err != nil {
		return PatchedHTTPFileContentsValue[TMetadata]{}, fmt.Errorf("invalid fetch platform PKIX public key: %w", err)
	}

	createdAction, err := actionEncoders.Creators.FetchAction.CreateObject(
		model_core.BuildPatched(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_fetch_pb.ActionBuilder {
			return (&model_fetch_pb.ActionBuilder{}).
				SetFileCreationParameters(model_core.Patch(e, model_core.Nested(fileCreationParametersValue, fileCreationParametersValue.Message.GetFileCreationParameters())).Merge(patcher)).
				SetTarget(protorecord.NewEmbedded(target, noReferences))
		})),
	)
	if err != nil {
		return PatchedHTTPFileContentsValue[TMetadata]{}, err
	}
	capturedAction, err := createdAction.Value.Capture(ctx, e)
	if err != nil {
		return PatchedHTTPFileContentsValue[TMetadata]{}, err
	}

	// Compute a stable fingerprint for this action. Assume that
	// only the URLs in the target to be fetched contribute to the
	// amount of time it takes to fulfil the request.
	stableFingerprint := sha256.Sum256(util.Must(protorecord.Marshal(model_core.NewTopLevelAny(
		model_fetch_pb.TargetView{}.Type(),
		(&model_fetch_pb.TargetBuilder{}).SetUrls(protorecord.NewEmbedded(target.GetUrls(), noReferences)),
	))))

	actionReference := model_core.CopyDecodable(
		createdAction,
		e.ReferenceObject(capturedAction),
	)
	runFetch := func(credentialHosts []string) (model_core.Message[model_fetch_pb.ResultView, TReference], error) {
		var resultReference *model_core.Decodable[TReference]
		var errExecution error
		var event model_fetch_pb.EventView
		for attempt, update := range runActionWithRetries(
			ctx,
			c.executionClient,
			fetchPlatformECDHPublicKey,
			&model_executewithstorage.Action[TReference]{
				Reference: &actionReference,
				Encoders:  actionEncodersValue.Message.GetActionEncoders(),
				Type:      fetchActionObjectType,

				CredentialGrant: credentialGrant,
				CredentialHosts: credentialHosts,
			},
			encryptedaction_pb.Action_AdditionalData_builder{
				StableFingerprint: stableFingerprint[:],
				ExecutionTimeout:  &durationpb.Duration{Seconds: 3600},
			}.Build(),
			&resultReference,
			&errExecution,
		) {
			// Report the number of bytes downloaded by the
			// fetcher that is currently executing the action.
			// The fetcher does not provide an event reference
			// if the event message is empty.
			if update.HasEvent || update.Stage == remoteexecution.ExecutionStageQueued {
				event = model_fetch_pb.EventView{}
			}
			if update.HasEvent && update.Event != nil {
				m, err := actionEncoders.Readers.FetchEvent.ReadObject(ctx, *update.Event)
				if err != nil {
					return model_core.Message[model_fetch_pb.ResultView, TReference]{}, fmt.Errorf("failed to read execution event: %w", err)
				}
				event = m.Message
			}
			e.ReportHTTPFileContentsProgress((&model_analysis_pb.HttpFileContents_ProgressBuilder{}).
				SetDownloaded((&model_evaluation_pb.ProgressCounterBuilder{}).
					SetCurrent(event.GetDownloadedSizeBytes()).
					SetTotal(event.GetTotalSizeBytes()).
					SetUnit(model_evaluation_pb.ProgressCounter_BYTES).Build()).
				SetExecution(newExecutionProgress(attempt, update).Build()))
		}
		if errExecution != nil {
			return model_core.Message[model_fetch_pb.ResultView, TReference]{}, errExecution
		}
		if resultReference == nil {
			return model_core.Message[model_fetch_pb.ResultView, TReference]{}, errors.New("fetcher did not return a result")
		}

		result, err := actionEncoders.Readers.FetchResult.ReadObject(ctx, *resultReference)
		if err != nil {
			return model_core.Message[model_fetch_pb.ResultView, TReference]{}, fmt.Errorf("failed to read completion event: %w", err)
		}
		return result, nil
	}

	result, err := runFetch(authorizedHosts)
	if err != nil {
		return PatchedHTTPFileContentsValue[TMetadata]{}, err
	}

	// Registries may let an authorization server on another host
	// hand out tokens, such as Docker Hub's auth.docker.io. The
	// fetcher only obtains credentials for it if the build may
	// access both hosts. As it is not one of the hosts of the URLs,
	// the fetcher reports it if access is denied. Retry with
	// credentials for it if the build may access it, so that the
	// result also depends on the access to it.
	credentialHosts := authorizedHosts
	hosts := slices.Collect(getURLHosts(target.GetUrls().Values()))
	if realmHosts := result.Message.GetRealmHostsWithoutCredentials(); realmHosts.Len() > 0 {
		_, authorizedRealmHosts, gotRealmHostAccess := c.getCredentialHostAccess(e, realmHosts.Values())
		if !gotRealmHostAccess {
			return PatchedHTTPFileContentsValue[TMetadata]{}, evaluation.ErrMissingDependency
		}
		for host := range realmHosts.Values() {
			if !slices.Contains(authorizedRealmHosts, host) {
				// Credentials for the host that
				// issued the challenge were not
				// refused, as the token was obtained
				// without credentials. Only name the
				// host of the authorization server.
				hosts = slices.DeleteFunc(hosts, func(host string) bool {
					return slices.Contains(authorizedHosts, host)
				})
			}
			if !slices.Contains(hosts, host) {
				hosts = append(hosts, host)
			}
		}
		if len(authorizedRealmHosts) > 0 {
			credentialHosts = slices.Concat(authorizedHosts, authorizedRealmHosts)
			result, err = runFetch(credentialHosts)
			if err != nil {
				return PatchedHTTPFileContentsValue[TMetadata]{}, err
			}
		}
	}

	switch result.Message.WhichOutcome() {
	case model_fetch_pb.Result_Success_case:
		success := model_core.Patch(e, model_core.Nested(result, result.Message.GetSuccess()))
		return model_core.NewPatchedMessage(
			(&model_analysis_pb.HttpFileContents_ValueBuilder{}).SetExists(success.Message),
			success.Patcher,
		), nil
	case model_fetch_pb.Result_Failure_case:
		if err := getFetchFailureError(
			status.ErrorProto(result.Message.GetFailure().ToProto()),
			fetchOptions.GetAllowFail(),
			hosts,
			credentialHosts,
			fetchOptions.GetUnusedCredentialHosts().ToSlice(),
		); err != nil {
			return PatchedHTTPFileContentsValue[TMetadata]{}, fmt.Errorf("failed to fetch file: %w", err)
		}
		return model_core.NewSimplePatchedMessage[TMetadata](
			&model_analysis_pb.HttpFileContents_ValueBuilder{},
		), nil
	default:
		return PatchedHTTPFileContentsValue[TMetadata]{}, errors.New("unknown fetch result type")
	}
}

// getURLHosts yields the hosts of a list of URLs in lower case, each
// of them once. URLs that cannot be parsed or have no host are
// skipped.
func getURLHosts(urls iter.Seq[string]) iter.Seq[string] {
	return func(yield func(string) bool) {
		seenHosts := map[string]struct{}{}
		for rawURL := range urls {
			parsedURL, err := url.Parse(rawURL)
			if err != nil {
				continue
			}
			host := strings.ToLower(parsedURL.Hostname())
			if _, ok := seenHosts[host]; ok || host == "" {
				continue
			}
			seenHosts[host] = struct{}{}
			if !yield(host) {
				return
			}
		}
	}
}

// getFetchFailureError returns the error to report for a failed
// fetch, or nil if the fetch yields no file instead. A fetch for which
// the server responded with HTTP 404 yields no file, and so does any
// failure if allow_fail is set.
//
// Credentials that Starlark code provided for hosts for which the build
// has none are not used. Failures that may be caused by this are
// reported with a hint, so that these credentials are never dropped
// silently: HTTP 401 and 403 even if allow_fail is set, and otherwise
// HTTP 404 and checksum mismatches, as servers may respond with a
// sign-in page.
func getFetchFailureError(err error, allowFail bool, hosts, authorizedHosts, starlarkCredentialHosts []string) error {
	var unusedCredentialHosts []string
	for _, host := range starlarkCredentialHosts {
		if !slices.Contains(authorizedHosts, host) {
			unusedCredentialHosts = append(unusedCredentialHosts, host)
		}
	}
	switch code := status.Code(err); {
	case code == codes.Unauthenticated || code == codes.PermissionDenied:
		if allowFail && len(unusedCredentialHosts) == 0 {
			return nil
		}
		return addCredentialsHint(err, hosts, authorizedHosts, unusedCredentialHosts)
	case allowFail || (code == codes.NotFound && len(unusedCredentialHosts) == 0):
		return nil
	case (code == codes.NotFound || code == codes.InvalidArgument) && len(unusedCredentialHosts) > 0:
		return addCredentialsHint(err, nil, authorizedHosts, unusedCredentialHosts)
	default:
		return err
	}
}

// addCredentialsHint adds an explanation of how to provide credentials
// to the error of a fetch that may have failed because of missing
// credentials. Hosts are those of the URLs that were fetched, and
// unusedCredentialHosts are those for which Starlark code provided
// credentials that were not used, while the build has none.
func addCredentialsHint(err error, hosts, authorizedHosts, unusedCredentialHosts []string) error {
	var hostsWithoutAccess, hostsWithAccess []string
	for _, host := range hosts {
		if slices.Contains(authorizedHosts, host) {
			hostsWithAccess = append(hostsWithAccess, host)
		} else {
			hostsWithoutAccess = append(hostsWithoutAccess, host)
		}
	}
	s := status.Convert(err)
	message := s.Message()
	if len(unusedCredentialHosts) > 0 {
		message += ". Credentials provided through auth, headers or URLs are not used, as they would be stored. " + formatNoCredentialsHint(unusedCredentialHosts)
	} else if len(hostsWithoutAccess) > 0 {
		message += ". " + formatNoCredentialsHint(hostsWithoutAccess)
	}
	if len(hostsWithAccess) > 0 {
		message += fmt.Sprintf(". The credentials of the build for %s were refused", strings.Join(hostsWithAccess, ", "))
	}
	return status.Error(s.Code(), message)
}

// formatNoCredentialsHint explains how to provide credentials for
// hosts for which the build has none. The builder can't tell whether
// the client didn't request them or the credential service refused
// them, but the client warns about the latter.
func formatNoCredentialsHint(hosts []string) string {
	if len(hosts) == 1 {
		return fmt.Sprintf("The build has no credentials for %s. Provide --credential_host=%s, or if it was provided, see the warning of the client for why the credential service refused it", hosts[0], hosts[0])
	}
	return fmt.Sprintf("The build has no credentials for %s. Provide --credential_host for those that require them, or if they were provided, see the warnings of the client for why the credential service refused them", strings.Join(hosts, ", "))
}
