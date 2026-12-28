package analysis

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"slices"
	"testing"
	"time"

	"bonanza.build/pkg/credentials"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	credentials_pb "bonanza.build/pkg/proto/credentials"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// credentialTestEnvironment records the keys of credential related
// values that are requested.
type credentialTestEnvironment struct {
	moduleOrRepositoryContextEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

	access              map[string]bool
	requestedHosts      []string
	repoCredentialHosts []string
	requestedRules      []string
}

func (e *credentialTestEnvironment) GetCredentialHostAccessValue(key *model_analysis_pb.CredentialHostAccess_KeyBuilder) model_core.Message[model_analysis_pb.CredentialHostAccess_ValueView, model_core.CreatedObjectTree] {
	host := testView[model_analysis_pb.CredentialHostAccess_KeyView](key).GetHost()
	e.requestedHosts = append(e.requestedHosts, host)
	authorized, ok := e.access[host]
	if !ok {
		return model_core.Message[model_analysis_pb.CredentialHostAccess_ValueView, model_core.CreatedObjectTree]{}
	}
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](
		testView[model_analysis_pb.CredentialHostAccess_ValueView]((&model_analysis_pb.CredentialHostAccess_ValueBuilder{}).SetAuthorized(authorized)),
	)
}

func (e *credentialTestEnvironment) GetRepoCredentialHostsValue(key *model_analysis_pb.RepoCredentialHosts_KeyBuilder) model_core.Message[model_analysis_pb.RepoCredentialHosts_ValueView, model_core.CreatedObjectTree] {
	e.requestedRules = append(e.requestedRules, testView[model_analysis_pb.RepoCredentialHosts_KeyView](key).GetCanonicalStarlarkIdentifier())
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](
		testView[model_analysis_pb.RepoCredentialHosts_ValueView]((&model_analysis_pb.RepoCredentialHosts_ValueBuilder{}).SetHosts(protorecord.BuildRepeatedString(e.repoCredentialHosts...))),
	)
}

// testView converts a builder to a view of the same message.
func testView[TView model_core.ViewParser[TView]](builder protorecord.PayloadBuilder) TView {
	return util.Must(protorecord.Parse[TView](util.Must(protorecord.Marshal(protorecord.BuildPayload[protorecord.Message](builder))), protorecord.UnknownLinkTableSize))
}

func TestGetCredentialHostAccess(t *testing.T) {
	newComputer := func(grant []byte) *baseComputer[model_core.CreatedObjectTree, model_core.CreatedObjectTree] {
		return &baseComputer[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
			credentialGrant: grant,
		}
	}

	t.Run("NoHosts", func(t *testing.T) {
		e := &credentialTestEnvironment{}
		grant, hosts, ok := newComputer([]byte("grant")).getCredentialHostAccess(e, slices.Values([]string(nil)))
		require.True(t, ok)
		require.Nil(t, grant)
		require.Empty(t, hosts)
		require.Empty(t, e.requestedHosts)
	})

	t.Run("NotAuthorized", func(t *testing.T) {
		// The grant is only sent to fetchers and workers if
		// the build may obtain credentials for a host.
		e := &credentialTestEnvironment{access: map[string]bool{"example.com": false}}
		grant, hosts, ok := newComputer([]byte("grant")).getCredentialHostAccess(e, slices.Values([]string{"example.com"}))
		require.True(t, ok)
		require.Nil(t, grant)
		require.Empty(t, hosts)
		require.Equal(t, []string{"example.com"}, e.requestedHosts)
	})

	t.Run("Authorized", func(t *testing.T) {
		// Access to every host is requested, so that the caller
		// depends on all of them.
		e := &credentialTestEnvironment{access: map[string]bool{
			"example.com": false,
			"github.com":  true,
		}}
		grant, hosts, ok := newComputer([]byte("grant")).getCredentialHostAccess(e, slices.Values([]string{"example.com", "github.com"}))
		require.True(t, ok)
		require.Equal(t, []byte("grant"), grant)
		require.Equal(t, []string{"github.com"}, hosts)
		require.Equal(t, []string{"example.com", "github.com"}, e.requestedHosts)
	})

	t.Run("MissingDependency", func(t *testing.T) {
		e := &credentialTestEnvironment{access: map[string]bool{"github.com": true}}
		grant, _, ok := newComputer([]byte("grant")).getCredentialHostAccess(e, slices.Values([]string{"example.com", "github.com"}))
		require.False(t, ok)
		require.Nil(t, grant)
		require.Equal(t, []string{"example.com", "github.com"}, e.requestedHosts)
	})
}

// credentialAuthorizationTestEnvironment provides the statement of the
// credential service that the client provided.
type credentialAuthorizationTestEnvironment struct {
	CredentialHostAccessEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

	authorization []byte
	signature     []byte
}

func (e *credentialAuthorizationTestEnvironment) GetCredentialAuthorizationValue(key *model_analysis_pb.CredentialAuthorization_KeyBuilder) model_core.Message[model_analysis_pb.CredentialAuthorization_ValueView, model_core.CreatedObjectTree] {
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](
		testView[model_analysis_pb.CredentialAuthorization_ValueView](
			(&model_analysis_pb.CredentialAuthorization_ValueBuilder{}).
				SetAuthorization(e.authorization).
				SetSignature(e.signature),
		),
	)
}

// unusedCredentialsClient is a client of the credential service for
// tests whose statements are valid, meaning that they are not renewed.
// Calling any of its methods panics.
type unusedCredentialsClient struct {
	credentials_pb.CredentialsClient
}

func TestComputeCredentialHostAccessValue(t *testing.T) {
	// The statement is validated when the build starts, so that
	// CredentialHostAccess only needs to look the host up.
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	grant := []byte("grant")
	grantSHA256 := sha256.Sum256(grant)
	statement := util.Must(proto.Marshal(credentials_pb.Authorization_builder{
		Hosts:          []string{"example.com", "github.com"},
		ExpirationTime: timestamppb.New(time.Now().Add(time.Hour)),
		GrantSha256:    grantSHA256[:],
	}.Build()))
	signature := ed25519.Sign(privateKey, statement)
	buildAuthorization, err := credentials.NewGRPCBuildAuthorizationFactory(unusedCredentialsClient{}, []ed25519.PublicKey{publicKey}, clock.SystemClock).NewBuildAuthorization(context.Background(), grant, statement, signature)
	require.NoError(t, err)
	c := &baseComputer[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
		credentialGrant:    grant,
		buildAuthorization: buildAuthorization,
	}
	compute := func(host string, e *credentialAuthorizationTestEnvironment) (bool, error) {
		value, err := c.ComputeCredentialHostAccessValue(
			context.Background(),
			testView[model_analysis_pb.CredentialHostAccess_KeyView]((&model_analysis_pb.CredentialHostAccess_KeyBuilder{}).SetHost(host)),
			e,
		)
		if err != nil {
			return false, err
		}
		return testView[model_analysis_pb.CredentialHostAccess_ValueView](value.Message).GetAuthorized(), nil
	}

	t.Run("NoStatement", func(t *testing.T) {
		// Builds without a grant provide an empty statement.
		authorized, err := compute("github.com", &credentialAuthorizationTestEnvironment{})
		require.NoError(t, err)
		require.False(t, authorized)
	})

	t.Run("Listed", func(t *testing.T) {
		authorized, err := compute("github.com", &credentialAuthorizationTestEnvironment{authorization: statement, signature: signature})
		require.NoError(t, err)
		require.True(t, authorized)
	})

	t.Run("NotListed", func(t *testing.T) {
		authorized, err := compute("gitlab.com", &credentialAuthorizationTestEnvironment{authorization: statement, signature: signature})
		require.NoError(t, err)
		require.False(t, authorized)
	})

	t.Run("UpperCaseHost", func(t *testing.T) {
		_, err := compute("GitHub.com", &credentialAuthorizationTestEnvironment{authorization: statement, signature: signature})
		require.EqualError(t, err, "host \"GitHub.com\" is not a lower case ASCII host name")
	})
}

func TestGetCredentialAuthorizationOverride(t *testing.T) {
	keyReference := util.Must(model_core.ComputeTopLevelMessageReference(
		model_core.NewSimpleTopLevelMessage[object.LocalReference](model_core.PackAny(
			model_analysis_pb.CredentialAuthorization_KeyView{}.Type(),
			&model_analysis_pb.CredentialAuthorization_KeyBuilder{},
		)),
		object.SHA256V1ReferenceFormat,
	))

	t.Run("Missing", func(t *testing.T) {
		// Every client provides the override, so that all
		// builds override the same keys.
		_, _, err := getCredentialAuthorizationOverride[object.LocalReference](object.SHA256V1ReferenceFormat, nil)
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "The client did not provide the credential authorization of the build as an override"), err)
	})

	t.Run("Present", func(t *testing.T) {
		value := util.Must(protorecord.Marshal(protorecord.BuildPayload[protorecord.Message](
			(&model_analysis_pb.CredentialAuthorization_ValueBuilder{}).
				SetAuthorization([]byte("statement")).
				SetSignature([]byte("signature")),
		)))
		authorization, signature, err := getCredentialAuthorizationOverride(object.SHA256V1ReferenceFormat, map[object.LocalReference]model_core.TopLevelMessage[[]byte, object.LocalReference]{
			keyReference: model_core.NewSimpleTopLevelMessage[object.LocalReference](value),
		})
		require.NoError(t, err)
		require.Equal(t, []byte("statement"), authorization)
		require.Equal(t, []byte("signature"), signature)
	})
}

func TestGetURLHosts(t *testing.T) {
	require.Equal(
		t,
		[]string{"github.com", "mirror.example.com"},
		slices.Collect(getURLHosts(slices.Values([]string{
			"https://GitHub.com/a.tar.gz",
			"https://mirror.example.com:8443/a.tar.gz",
			"https://github.com/b.tar.gz",
			"file:///a.tar.gz",
			"://invalid",
		}))),
	)
}

func TestModuleOrRepositoryContextCredentialHosts(t *testing.T) {
	identifier := util.Must(label.NewCanonicalStarlarkIdentifier("@@bazel_tools+//tools/build_defs/repo:git.bzl%git_repository"))

	t.Run("NoHosts", func(t *testing.T) {
		// Without hosts listed for the rule, the keys of its
		// commands are the same for every build.
		e := &credentialTestEnvironment{}
		mrc := &moduleOrRepositoryContext[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
			computer:    &baseComputer[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{},
			environment: e,
			identifier:  identifier,
		}
		require.NoError(t, mrc.maybeGetCredentialHosts())
		require.Empty(t, mrc.credentialHosts)
		require.Equal(t, []string{identifier.String()}, e.requestedRules)
	})

	t.Run("Hosts", func(t *testing.T) {
		e := &credentialTestEnvironment{repoCredentialHosts: []string{"git.example.org", "github.com"}}
		mrc := &moduleOrRepositoryContext[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
			computer:    &baseComputer[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{},
			environment: e,
			identifier:  identifier,
		}
		require.NoError(t, mrc.maybeGetCredentialHosts())
		require.NoError(t, mrc.maybeGetCredentialHosts())
		require.Equal(t, []string{"git.example.org", "github.com"}, mrc.credentialHosts)
		require.Equal(t, []string{identifier.String()}, e.requestedRules)
	})
}

func TestGetUnusedCredentialHosts(t *testing.T) {
	const url = "https://github.com/acme/private/archive/v1.tar.gz"
	const mirrorURL = "https://mirror.example.org/v1.tar.gz"
	urls := []string{url, mirrorURL}
	auth := map[string]map[string]string{
		url: {"type": "pattern", "pattern": "Bearer <password>", "password": "secret"},
	}

	require.Empty(t, getUnusedCredentialHosts(urls, nil, map[string]string{"Accept": "application/json"}))
	// Credentials for URLs that aren't downloaded don't count.
	require.Empty(t, getUnusedCredentialHosts([]string{mirrorURL}, auth, nil))
	require.Equal(t, []string{"github.com"}, getUnusedCredentialHosts(urls, auth, nil))
	// Headers are sent to every URL.
	require.Equal(t, []string{"github.com", "mirror.example.org"}, getUnusedCredentialHosts(urls, nil, map[string]string{"authorization": "Bearer secret"}))
	// URLs may contain user information.
	require.Equal(t, []string{"gitlab.example.org"}, getUnusedCredentialHosts([]string{"https://user:secret@gitlab.example.org/a.tar.gz"}, nil, nil))
	require.Equal(t, []string{"https://gitlab.example.org/a.tar.gz"}, stripURLCredentials([]string{"https://user:secret@gitlab.example.org/a.tar.gz"}))
}

func TestGetDownloadHeaders(t *testing.T) {
	t.Run("Sent", func(t *testing.T) {
		// Headers that can't carry credentials are sent, with
		// canonical names in sorted order. Credential headers
		// are left out, as they would be stored.
		headers, err := getDownloadHeaders(map[string]string{
			"accept":               "application/json",
			"Authorization":        "Bearer secret",
			"Range":                "bytes=0-1023",
			"X-GitHub-Api-Version": "2022-11-28",
		})
		require.NoError(t, err)
		view := testView[model_fetch_pb.TargetView]((&model_fetch_pb.TargetBuilder{}).SetHeaders(headers)).GetHeaders()
		require.Equal(t, 3, view.Len())
		require.Equal(t, "Accept", view.At(0).GetName())
		require.Equal(t, "Range", view.At(1).GetName())
		require.Equal(t, "X-Github-Api-Version", view.At(2).GetName())
	})

	t.Run("Duplicate", func(t *testing.T) {
		_, err := getDownloadHeaders(map[string]string{
			"Accept": "application/json",
			"accept": "text/plain",
		})
		require.EqualError(t, err, "header \"Accept\" is provided multiple times")
	})

	t.Run("Other", func(t *testing.T) {
		// Other headers may carry credentials, such as GitLab's
		// PRIVATE-TOKEN. They are neither sent nor dropped.
		_, err := getDownloadHeaders(map[string]string{"PRIVATE-TOKEN": "secret"})
		require.EqualError(t, err, "header \"PRIVATE-TOKEN\" is not sent, as it may carry credentials that would be stored. Only Accept, Accept-Encoding, Accept-Language, Cache-Control, If-Modified-Since, If-None-Match, Range, User-Agent, X-Github-Api-Version are sent; provide credentials through --credential_host")
	})
}

func TestGetActionCredentialHosts(t *testing.T) {
	actionCredentialHosts := testView[model_analysis_pb.ActionCredentialHosts_ValueView](
		(&model_analysis_pb.ActionCredentialHosts_ValueBuilder{}).
			SetEntries(protorecord.BuildRepeatedMessage(
				(&model_analysis_pb.ActionCredentialHostsEntryBuilder{}).
					SetMnemonic("OCIPush").
					SetHosts(protorecord.BuildRepeatedString("registry.example.org")).
					Build(),
				(&model_analysis_pb.ActionCredentialHostsEntryBuilder{}).
					SetMnemonic("SignBinary").
					SetHosts(protorecord.BuildRepeatedString("kms.example.org", "time.example.org")).
					Build(),
			)),
	).GetEntries()
	require.Equal(t, []string{"kms.example.org", "time.example.org"}, getActionCredentialHosts(actionCredentialHosts, "SignBinary"))
	// Actions with other mnemonics, or none, may not obtain
	// credentials for any host.
	require.Empty(t, getActionCredentialHosts(actionCredentialHosts, "CppCompile"))
	require.Empty(t, getActionCredentialHosts(actionCredentialHosts, ""))
}
