# Credentials

Builds need credentials to download from private hosts, to clone
private Git repositories, to pull from private registries and, for some
build actions, to publish or sign. Bonanza stores actions, evaluation
keys and results, and shares them between everyone who uses the same
encryption seed. Credentials must therefore never be part of them.

This document describes how a build obtains credentials without them
passing through the builder or storage, and how results obtained with
credentials stay private.

## Rules the design keeps

1. **Never in actions, keys or storage.** Credentials are not placed in
   the arguments or environment of a command, in a fetch target, in the
   build specification, or in any evaluation key or value. What a
   command does with credentials it obtained is up to that command.
2. **Handed out when the request is made**, by the fetcher or worker
   that makes it, one host at a time. An action names at most the
   hosts it needs. Hosts are compared in lower case. Host names
   containing non-ASCII characters never receive credentials: HTTP
   clients map them through IDNA before connecting, which may yield
   another host than lower-casing does (`pypİ.org` lower-cases to
   `pypi.org`, but connects to `xn--pypi-twc.org`). Such names are
   rejected where they are configured: in `--credential_host`,
   `--credential_helper` scopes and host policies. Unlike Bazel, which
   accepts them, `.netrc` entries for such hosts are ignored.
3. **Only to the workers that need them.** The credential service
   decides per host which workers may receive credentials.
4. **No credentials from the client during the build.** The client hands
   them in before it submits the build. Fetchers and workers never need
   to contact it.
5. **Short-lived.** Grants expire, and the signed statements derived
   from them expire within minutes.
6. **Private.** Everything computed with credentials, and everything
   computed from it, is only reused by builds with the same access.
7. **No credentials, no service.** A build that needs no credentials
   never contacts the credential service, and evaluates the same keys
   as every other build without credentials.

## The parts

| Part | Identity | Holds |
|---|---|---|
| Client (`bonanza_bazel`) | A token from `--credential_helper`, sent as gRPC metadata. | The user's credentials for `--credential_host` hosts, the grant. |
| Credential service (`bonanza_credential_service`) | The root of trust. | Grants (by SHA-256, in memory), credentials handed in with a grant or read from `netrc_path`, the signing key. |
| Builder | Its own token or TLS client certificate, which passes `builder_authorizer` and no `worker_authorizer`. | The grant and current statement of each build in flight, in memory. Never credentials. |
| Fetcher, worker | Token or TLS client certificate. | The grant of the action, and the credentials it requests, while it uses them. |
| Command | None. It reaches the worker through a socket in its build directory. | The credentials it requests. Never the grant. |

The service implements no identity providers. It uses bb-storage's
authentication policies (JSON Web Tokens checked against a JWKS, TLS
client certificates) and authorizers. It is always a process of its
own, also for a single user: the builder must never hold credentials.
Fetchers and workers must be upgraded together with builders, as they
need to know about the grant and the hosts that actions carry.

Every connection that carries credentials, grants or the tokens of
helpers uses TLS, unless it connects to a UNIX socket or a loopback
address. Nothing falls back to plain text silently:

| Connection | Enforced by |
|---|---|
| Client to remote cache, remote executor and credential service | Calls fail if a helper provides headers for a `grpc://` endpoint other than a loopback address. `--credential_service` is refused if it would send credentials in plain text. |
| Builder, fetcher and worker to the credential service | They refuse to start if `credential_service_grpc_client` uses TCP without `tls` to a host other than a loopback address, or a proxy without `tls`. |
| The credential service's own servers | It refuses to start if a gRPC server uses neither TLS nor ALTS, unless it only listens on UNIX sockets (`listen_paths`) and loopback addresses, and if a relay endpoint fails the client check above. |
| Command to worker | A UNIX socket in the command's build directory. |

The service offers these calls (`pkg/proto/credentials`):

| Call | Purpose |
|---|---|
| `CreateGrant(host_credentials, lifetime)` | Called by the client before it submits a build. Returns `grant` (32 random bytes), its expiration time, and a signed `Authorization`. |
| `GetCredentials(grant, uri)` | Called by a fetcher or worker for every URI it is about to access. Returns HTTP headers and their expiration time. |
| `RenewAuthorization(grant)` | Called by the builder while a build that carries a grant runs. Returns a new signed `Authorization`. |
| `RevokeGrant(grant)` | Ends a grant before it expires. Anyone who holds the grant may call it. |

`Authorization` is a statement signed by the service (Ed25519): the
hosts the build may obtain credentials for, an expiration time, and the
SHA-256 hash of the grant it was issued for. It contains no secrets.
Builders reject statements with fields they don't know, so that a later
service can say more about a host. Host names are in lower case
everywhere.

Workers offer `CommandCredentials` to their commands, on a UNIX socket.
Its `GetCredentials(uri)` carries no grant.

## A build, end to end

1. **The client identifies itself.** `--credential_helper=[scope=]path`
   selects a helper (Credential Helper Specification). Its headers are
   attached to calls to the remote cache, the remote executor and the
   credential service.
2. **The client collects the user's own credentials.** For every
   `--credential_host`, it asks the helper configured for that host,
   and otherwise reads `~/.netrc` (or `$NETRC`), using the machine
   entry of the host or, like Bazel, the default entry.
3. **The client creates a grant.** `CreateGrant` hands these
   credentials to the service, never to the builder, over TLS or a
   UNIX socket (plain `grpc` only to loopback addresses). The service
   records who created the grant, and signs an `Authorization` for the
   hosts for which credentials exist and the creator passes the host
   policy's `build_authorizer`. The client warns about every
   `--credential_host` the statement leaves out. If it lists no hosts,
   the client revokes the grant and continues as a build without
   credentials.
4. **The client submits the build.** The grant travels in the
   encrypted request to the builder. The statement is the override of
   `CredentialAuthorization`, which every build provides, empty without
   a grant.
5. **The builder validates the statement when the build starts**,
   outside the evaluation graph: signed by a configured key, and
   issued for the grant of the build. If it expired while the client
   uploaded its sources or the build was queued, the builder renews it
   first. A statement that
   lists hosts requires a grant, and the other way around. Values that
   depend on the statement are reused based on its bytes alone, so a
   check inside the graph could be bypassed by replaying an old
   statement.
6. **The builder checks access per host.** `CredentialHostAccess(host)`
   looks the host up in the statement.
7. **A fetch depends on that check** for the host of each of its URLs.
   If any is authorized, the builder attaches the grant and the
   authorized hosts to the fetch action.
8. **The fetcher asks for credentials for HTTPS requests to those
   hosts**, including mirrors and redirects to them. Each host only
   receives its own. Requests to other hosts, such as the targets of
   redirects, and over plain HTTP are sent without credentials, and the
   service refuses to hand them out for plain HTTP.
9. **The service decides.** The grant must exist and not be expired;
   credentials must exist for the host (otherwise the request is sent
   without); a host policy must list the host; the creator of the
   grant must pass `build_authorizer`; the caller must pass
   `worker_authorizer`.
10. **Commands obtain credentials through their worker** (see
   "Commands"), and **the client revokes the grant when the build
   ends**, whatever its outcome.

Every build overrides the same keys, so whether a build has a grant
is decided in the graph, by `CredentialAuthorization`, and not by
anything outside it. Only values for which credential hosts are
involved depend on it: downloads, and commands for which
`--repo_credential_hosts` or `--action_credential_hosts` lists hosts.
Builds without credentials therefore share all values with each other,
and builds with a grant share with them every value that doesn't
depend on the access to a host. One exception: every build action
depends on the hosts of all mnemonics listed by
`--action_credential_hosts`, so that listing them causes no additional
evaluation round. Build actions of builds that set it are evaluated
again, though their commands are not executed again if their hosts
are unchanged.

### Host policies

```
host_policies: [{
  hosts: ["git.example.org", "*.pkg.example.org"],
  build_authorizer: ...,   // evaluated against the creator of the grant
  worker_authorizer: ...,  // evaluated against the fetcher or worker
}]
```

- The first policy that lists a host applies. Credentials for a host
  that no policy lists are never handed out.
- `*.example.org` matches subdomains, not `example.org` itself.
- Which pools may receive credentials for a host is decided here and
  nowhere else, by `worker_authorizer`. Pools declare nothing. A build
  can only narrow what its own commands may ask for.

### Which claims policies use

No code depends on the claims. Policies are JMESPath expressions in the
configuration of the service. For GitHub Actions, where a job with
`id-token: write` can request a token for an audience of its choice:

- `iss` and `aud`: only tokens of GitHub Actions, requested for this
  credential service.
- `repository`: which project builds. `repository_id` survives renames.
- `ref` and `event_name`, such as `refs/heads/main` and not
  `pull_request`: a pull request from a branch of the same repository
  runs unreviewed code with the same `repository`. This matters for
  credentials that publish or sign.

Builds started by a scheduler use the token of a service account.
Policies check `iss`, `aud` and `sub`.

`bonanza_github_actions_credential_helper` is a helper for
`--credential_helper`. For the URI of the credential service, taken
from `BONANZA_CREDENTIAL_SERVICE`, it requests a token from GitHub with
that URI as audience, and returns it as an `Authorization: Bearer`
header. For any other URI it returns nothing. The token lives for
minutes, which is enough: the service records the claims when the grant
is created. The `main` workflow of this repository tests it against
GitHub's JWKS.

## Private results

A result obtained with credentials must not be served to a build that
could not have obtained it.

- Every computation that may use credentials for a host depends on
  `CredentialHostAccess(host)`, which depends on the override
  `CredentialAuthorization`. Values that depend on an override are
  only reused by builds for which the dependency has the same value.
- A cached fetch, and everything derived from it (the repository,
  analysis results, outputs), is therefore private: keyed by the
  access to every credentialed host upstream of it.
- A build without access computes the result again, without
  credentials. If the host is public it succeeds, and a second copy is
  cached. If not, it fails as it would have without a cache.
- Conversely, no result is computed without the credentials an action
  was sent, as far as the worker can tell. A fetcher or worker that has
  no credential service rejects actions that carry a grant, and fails
  the execution, instead of returning a result, if it cannot obtain
  credentials for a host the action lists (the service is unavailable,
  the grant was revoked, the worker is not permitted). A fetcher also
  fails the execution if a host rejects its credentials with HTTP 401
  or 403, such as once they expired, and no other URL of the download
  provides the file.
- "File does not exist" answers are covered the same way. Knowing the
  URL and checksum of a private file is not enough to get it from the
  cache.

The host is the unit of access. A policy must not permit two builds
with different rights on one host. Finer access (a class per tenant, a
path prefix) can be added later in the `CredentialHostAccess` value,
because builders reject statements with unknown fields.

## Lifetimes, renewal and revocation

| Thing | Lifetime | Ends early when |
|---|---|---|
| Identity token of the client | Minutes (CI) to hours | Needed for `CreateGrant`, and for `RevokeGrant` when the build ends. The client runs the helper again once the token it returned has expired. |
| Grant | The build's execution timeout (24 hours), capped by `maximum_grant_lifetime` | `RevokeGrant`, or the service restarts. |
| Signed statement | `authorization_lifetime`, 5 minutes by default, capped by the grant | It is not renewed. |
| Credentials handed to a fetcher or worker | Until they expire, at most the grant | Each request asks again. |

**Renewal.** Only the builder uses statements, so the builder renews
them, using `credential_service_grpc_client`.

1. The statement the client provides is the first one, and the only
   one that is stored.
2. From the start of the build, the builder calls
   `RenewAuthorization(grant)` at half the lifetime, as itself. The
   service requires `builder_authorizer`, evaluates the policies again
   for the creator of the grant, and signs a statement for the hosts
   that remain.

Results that depend on the access to a host may be reused without the
build asking for it again. The builder can therefore not tell which
hosts a build relies on. The build is failed, with an error that names
the host, when a renewed statement no longer lists a host the first
one did, when the grant is not known (expired, revoked, service
restarted), or when the builder is not permitted. If the service
cannot be reached, the builder retries while the current statement is
valid. Hosts a renewal adds are not used by that build.
A builder needs `credential_service_grpc_client` if it trusts any
public keys, and the other way around.

Results stored while access was valid stay, keyed by access. Withdrawn
access takes effect at the service at once, and on cached results
within one `authorization_lifetime`. The clocks of service and
builders must agree to well within that.

**Revocation.** Anyone who holds a grant may revoke it with
`RevokeGrant`. The client does when the build ends, whatever its
outcome, and when the user interrupts it. Only the client knows when
the build has ended. A builder reports the completion of an
evaluation to the scheduler after it finished executing it, and if it
restarts under the same worker ID before doing so, the scheduler hands
it the same evaluation again (up to `WorkerTaskRetryCount` times),
which needs the grant. The builder therefore never revokes grants,
not even when its execution has finished. A client that merely
disconnects, or crashes, revokes nothing, and the grant remains valid
until it expires.

After revocation `GetCredentials` is refused at once, and builds that
use the grant fail at their next renewal.

Claims are recorded when the grant is created. A user removed at the
identity provider keeps existing grants until they end, unless the
host policies use a remote authorizer that stops permitting them, in
which case renewal removes the hosts and builds that use them fail. Ending all
grants of one creator is not supported; restarting the service ends all
grants.

## Credentials from Starlark

`download()` and `download_and_extract()` place headers in the fetch
target, which is part of the stored `HttpFileContents` key. Only
headers that can't carry credentials are sent: `Accept`,
`Accept-Encoding`, `Accept-Language`, `Cache-Control`,
`If-Modified-Since`, `If-None-Match`, `Range`, `User-Agent` and
`X-GitHub-Api-Version`. Unlike Bazel, any other header fails the call,
as it may carry credentials, such as GitLab's `PRIVATE-TOKEN`. Of the
rules that pass literal headers, Accept, Authorization, Range,
X-GitHub-Api-Version, User-Agent, Accept-Encoding and Cookie are the
ones in use.

`Authorization`, `Cookie` and `Proxy-Authorization` headers, `auth`
and the user information of URLs are not sent either, and the call
doesn't fail because of them. Many rules send tokens that grant no
access: rules_oci, rules_img, helm.bzl and rules_helm obtain anonymous
tokens from the token service of a registry and pass them on every
pull. Instead, the fetcher answers the challenge of a registry
(`WWW-Authenticate: Bearer realm=…`) itself, if it was received over
HTTPS: it obtains a token from the realm, over HTTPS only, and retries
once at the URL that issued the challenge. The token is only sent to the
host that issued the challenge, and is never stored. Credentials are
only sent to the realm if it is on the host that issued the challenge.
Otherwise they are only sent if the build has access to both hosts,
the realm is known to issue tokens for the registry (`auth.docker.io`
for `registry-1.docker.io`, `gitlab.com` for `registry.gitlab.com`),
and the token is only requested to pull. A registry the build has
access to can thus not obtain a token for another party with the
build's credentials. Sharing a domain is not enough, as tenants of
registry services such as `azurecr.io` do. They are only sent for the
realm's host, also if the realm redirects.

A realm on another host, such as Docker Hub's `auth.docker.io` for
`registry-1.docker.io`, is not one of the hosts of the URLs. As the
fetcher only sends credentials to the realms it knows, the builder
also depends on the access of the build to the known realm of each host
it fetches from, and passes it to the fetcher if the build may access
it. The fetch thus runs once. If the registry denies access after the
fetcher obtained a token without credentials, the fetcher reports the
realm's host. Private images on Docker Hub thus need
`--credential_host` for both hosts. If the build has access to neither,
the hint names the registry, and if it only has access to the
registry, the realm's host.

Other rules pass tokens that the user configured, such as in `~/.netrc`
or in an environment variable. If a server answers 401 or 403, the
error names the hosts the build has no credentials for, and how to
provide them:

```
Received HTTP response "401 Unauthorized". Credentials provided through
auth, headers or URLs are not used, as they would be stored. The build
has no credentials for pkg.example.org. Provide
--credential_host=pkg.example.org, or if it was provided, see the
warning of the client for why the credential service refused it
```

Hosts the build does have credentials for are not named: if their
servers reject those credentials and no other URL provides the file, the
fetcher fails the execution instead of returning a result. The hosts for
which Starlark code passed credentials are recorded in the key of the
fetch, without the credentials. If the build has no credentials for one
of these hosts, a 401 or 403 fails the call with this hint, naming these
hosts, even if `allow_fail` is set, so credentials are never dropped
silently. Without `allow_fail`, so do a 404, which hosts such as
github.com answer for files the client has no access to, and a checksum
mismatch, which a sign-in page served instead of the file causes. A
sign-in page that is downloaded without a checksum, or that fails
extraction, gets no hint.

The client warns about `--repo_env` and `--repo_platform_env`
variables whose names suggest credentials, such as `GITHUB_TOKEN`, as
their values are stored with the build.

## Commands

### The worker serves credentials to its command

For an action that carries a grant, the worker creates `credentials/`
in the build directory of the command, while the command runs:

| Path | Purpose |
|---|---|
| `credentials/socket` | UNIX socket on which the worker serves `CommandCredentials`. |
| `credentials/bin/bonanza_credential_helper` | The credential helper. |
| `credentials/bin/docker-credential-bonanza` | The same helper, under the name Docker clients expect. |
| `credentials/docker/config.json` | `{"credsStore": "bonanza"}`. |

It sets these environment variables, for such commands only:

| Variable | Value |
|---|---|
| `BONANZA_CREDENTIAL_SOCKET` | Path of the socket. |
| `PATH` | `credentials/bin` is placed in front. |
| `GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_<n>`, `GIT_CONFIG_VALUE_<n>` | `credential.helper` is set to `!bonanza_credential_helper git`, which still applies when a command isolates `HOME`. Options that the command already provides this way are kept. |
| `DOCKER_CONFIG` | `credentials/docker`, unless the command sets it. |

`bonanza_credential_helper` implements the Credential Helper
Specification (`bonanza_credential_helper get`), Git's credential helper
protocol (`bonanza_credential_helper git`; schemes other than `Basic`
need Git 2.46) and Docker's credential store protocol (only `Basic`; a
refused registry is accessed anonymously).

For each request the worker lowers the case of the host, ignores the
port, refuses URIs other than HTTPS and hosts the action doesn't list,
and otherwise calls `GetCredentials` as itself. Refusals only depend on
the hosts the action lists, which are those the build may access, and
on which the result is keyed. If `GetCredentials` fails, the command may
continue without credentials, so the worker fails the execution
instead of returning its result.

### Repository rules and module extensions

`--repo_credential_hosts=[<rule>=]<host>[,<host>...]` lists the hosts
for which the commands that a repository rule or module extension runs
through `execute()` may obtain credentials:

| `<rule>` | Matches |
|---|---|
| A canonical Starlark identifier, such as `@@bazel_tools+//tools/build_defs/repo:git.bzl%git_repository` | That module extension or repository rule only. |
| A bare name, such as `git_repository` | Every rule or extension with that name, in any module. |
| Absent | The default for all rules and extensions. Without it the default is no hosts. |

- The identifier wins over the name, and the name over the default.
  Lists are not merged. The last entry for a rule wins. An empty list
  gives a rule no hosts.
- Unlike `--repo_strategy`, which only accepts names, identifiers are
  accepted because any module can declare a rule named
  `git_repository`, and would be given the hosts listed for that name.
  Prefer identifiers.
- An identifier doesn't restrict who uses the rule. Any module can use
  the real `git_repository`, whose `patch_cmds` run commands that may
  obtain the credentials.
- An identifier contains the canonical name of a repo. If the repo is
  renamed, such as when multiple versions of the module are used, the
  entry no longer matches, and the one for the name or the default
  applies.
- The form without a rule gives the hosts to the commands of every
  rule, including those of third-party modules. Its safety rests on
  the host policy and on review of dependencies, not on the flag.

The `ExecuteRequest` of such a command lists the hosts of
`RepoCredentialHosts(<identifier>)`, and `RawActionResult` depends on
`CredentialHostAccess(host)` for each. The result is keyed by the
action, including its host list, and by the access to each host. The
builder sends the worker the authorized hosts, and the grant if there
is at least one.

A command that lists a host depends on access to it even if it never
asks, so listing fewer hosts shares more. Hosts only used by
`download()` need no entry.

### Build actions

`--action_credential_hosts=<mnemonic>=<host>[,<host>...]` does the same
for build actions with that mnemonic. The mnemonic is the only thing
that identifies them, as with Bazel's `--strategy`. It is required,
and there is no counterpart of `--strategy_regexp`. A mnemonic is
chosen by whoever writes the rule, and any module can use any
mnemonic. `TargetActionDefinition` stores the mnemonic, from which
`TargetActionResult` obtains the hosts through `ActionCredentialHosts`.

Outputs of such an action, and everything built from them, are
private.

## What each part can obtain if compromised

| Compromised, or acting in bad faith | Can | Cannot |
|---|---|---|
| Client | Obtain the user's own credentials, and whatever the user's identity is permitted. | Obtain credentials for hosts the identity is not permitted. |
| Builder | Direct fetchers and workers to use the grants of builds it runs or ran, until these expire, renew and revoke them, serve any cached result to any build. This includes having a worker run a command that discloses the credentials it obtains. | Obtain credentials from the credential service itself, as its identity passes no `worker_authorizer`, or use grants of builds it never ran. |
| Fetcher, or a worker a policy permits | Obtain credentials for the hosts its policy permits, for grants it has seen, until those end. | Obtain credentials for other hosts. |
| Code of a repository rule or build action | Obtain the credentials for the hosts its action lists, while the grant is valid. On workers that don't isolate commands: also those of commands running at the same time. | Obtain the grant, or credentials for hosts its action doesn't list. |
| A module that defines a rule with a listed bare name, any rule if the default is used, or an action with a listed mnemonic | The same, for the hosts listed. Any dependency of the build can do this. | Obtain anything by claiming a name if the flags use canonical identifiers, which only exist for repository rules and module extensions. It can still use the rule that is listed, and have it run commands if its attributes permit that, such as `patch_cmds` of `git_repository`. |
| A client that passes the policy of a host without rights on it | Reuse private results for that host. | Obtain the credentials of others. |
| Storage, or anyone with the encryption seed | Read every cached result, private ones included. Read the first statement of other builds, which is of no use without its grant. | Obtain credentials or grants, unless a command wrote the credentials it obtained to its output. |
| Credential service | Everything it holds and its backends issue. | Nothing beyond that. |

Credentials that can publish or sign should not be given to build
actions of builds that include unreviewed code. The policy can express
this (`ref`, `event_name`); the flags cannot.

## Limits

- **One trust level per encryption seed.** Private results are only
  kept apart by their keys, which the builder enforces. Storage
  enforces nothing: anyone with the encryption seed can read every
  private result.
- **The policy is the gate, not the credentials.** A build has access
  to a host if credentials exist and its creator passes
  `build_authorizer`. The service cannot tell whether credentials are
  valid. A client that passes the policy can hand in made-up
  credentials and reuse private results of others. The policy must be
  as strict as access to the host itself.
- **Hosts are coarse.** Two tenants with different rights on one host
  share its private results if both pass its policy.
- **Names can be claimed.** Bare rule names, the default without a
  rule, and mnemonics give credentials to code the user did not name.
  For build actions there is no strict form. Canonical identifiers of
  repository rules prevent this, but not that a dependency uses the
  rule that is listed.
- **Renewal stops a build; it does not undo one.** What was reused or
  stored within one `authorization_lifetime` after access was
  withdrawn stays.
- **The service is a dependency of long builds.** An outage longer
  than `authorization_lifetime` fails every build that carries a
  grant, also if everything came from the cache.
- **Commands must reach the socket.** A command that cannot reach the
  socket, such as when the runner chroots into the input root, behaves
  as if no credentials exist, and its result is returned.
- **Commands can store credentials.** The standard output, standard
  error and output files of a command are stored. A command that writes
  the credentials it obtained to them, such as in the configuration of a
  Git repository, discloses these to anyone with the encryption seed.
- **Tokens in URLs.** Credentials in query parameters of URLs passed
  to `download()`, such as presigned URLs, are stored as part of the
  key. They are not refused, as the URL is then the only way to access
  the file.
- **Redirects get no credentials** unless they lead to a host of the
  URLs of the download that the build has access to. The only other
  host that receives credentials is the authorization server that a
  registry among those hosts names in a challenge, if it runs on the
  registry's host, or is a known one for it, such as `auth.docker.io`,
  that the build has access to.
- **Rejected credentials are only recognized by status code.** If a
  host the fetcher sent credentials to answers with HTTP 401 or 403,
  the fetcher tries the next URL, like Bazel. If no URL provides the
  file, the execution fails instead of returning a result, so nothing
  is cached and `allow_fail` doesn't apply. This includes hosts that
  answer with 401 or 403 for a file that is missing, as object stores
  do when listing is not permitted. A host that answers with 404
  instead, as hosts that hide private files do, can't be told apart
  from one missing the file, and that answer is cached like any other.
  The same holds for commands: a `git clone` that fails because
  credentials were rejected yields a result like any other failure.
- **Later URLs are trusted after a rejection.** Without an integrity
  value, the file of a later URL is cached for builds with access if
  the credentials for an earlier URL were rejected, such as once a
  token expired, even if valid credentials would have yielded another
  file. Bazel behaves the same.
- **The default entry of `netrc_path` is shared.** It is handed out
  for every host that policies list by name and that has no machine
  entry, on behalf of every build, also for hosts where clients are
  expected to provide their own credentials.
- **A GitHub token says which repository, not which code.** Policies
  that check only `repository` trust every branch.
- **Commands must be isolated from each other.** On runners that run
  every command as the same user without namespaces, another command
  can find the socket. File modes don't help: the virtual file system
  reports every file as accessible. `credential_helper_path` should
  only be set on pools that isolate commands, and `worker_authorizer`
  should only permit those. Checking `SO_PEERCRED` is future work.
- **The socket path.** The mount of the build directories may not
  exceed about 47 bytes. If the runner chroots into the input root,
  commands cannot reach the socket.
- **Grants are kept in memory, in one instance.** Restarting the
  service ends all grants.
- **Grant lifetime.** Credentials a helper returned with an earlier
  expiry are handed out until the grant expires.

## Unlike Bazel, Git and Docker

- Unlike Bazel, which honours `allow_fail` for any failed download, a
  download for which a host rejected the credentials of the build and
  no other URL provided the file fails the build even if `allow_fail`
  is set, as the result would depend on whether the credentials were
  valid.
- Unlike Bazel, whose `--credential_helper` also provides credentials
  for downloads, a helper only identifies the client and provides the
  credentials of `--credential_host` hosts. It gets the root URL of
  the host, not the URL that is downloaded.
- Unlike Bazel, the headers of helpers are never sent in plain text
  over the network.
- Unlike Bazel, which doesn't consult `~/.netrc` for a host that has a
  helper, `~/.netrc` is used if the helper returns nothing.
- Unlike Bazel, which uses the default entry of `.netrc` for any host,
  the default entry of the service's `netrc_path` only applies to
  hosts that policies list by name, as statements list the hosts for
  which credentials exist.
- Unlike Bazel, credentials that Starlark passes to `download()` are
  not used. The fetcher answers token challenges of registries itself,
  and the build obtains other credentials through `--credential_host`.
  Commands get to use a helper.
- Unlike Bazel, whose remote cache serves any result to anyone who can
  read it, results obtained with credentials are private.
- Unlike a helper in Git's configuration files, this one cannot be
  placed first, and refuses hosts the action doesn't list.
- Unlike Docker, which reads `$DOCKER_CONFIG/config.json` in the
  process that needs credentials, rules_oci reads it through the
  repository context. The user's own `config.json` then needs
  `"credsStore": "bonanza"`.

## Future work

- **Disclosure boundaries.** Actions whose results the project
  declares may be disclosed to anyone, such as a binary built from
  private sources. Only a build with the access the action needs would
  compute it, and store it under a key that leaves the access out.
- **Encryption keys per access set**, issued by the credential service
  instead of derived from the encryption seed, so that storage, and
  anyone with the seed, can no longer read private results.
- **Outputs of disclosure boundaries written under public keys**, so
  that builds without access can read them.
- **A separate signing authority for disclosed entries**, so that the
  builder is not the only one vouching for them.
- Revoking all grants of one creator, backends behind `GetCredentials`
  (vaults, token exchange, GitHub App tokens), `ssh-agent`,
  `gpg-agent` and signing keys.
