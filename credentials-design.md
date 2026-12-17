# Credentials

Status: draft, pass 3. Everything is decided unless marked as a
proposal. Proposals and open questions are `[B1]` to `[B4]` (see "Open
questions"). "Not built yet" marks what the pull request still has to
add (see "Still to build").

Builds need credentials to download from private hosts, to clone
private Git repositories, to pull from private registries and, for some
build actions, to publish or sign. Bonanza stores actions, evaluation
keys and results, and shares them between everyone who uses the same
encryption seed. Credentials must therefore never be part of them.

This document describes how a build obtains credentials without them
passing through the builder or storage, how results obtained with
credentials stay private, and how a project declares which of them may
be disclosed.

## Rules the design keeps

1. **Never in actions, keys or storage.** Credentials are not placed in
   the arguments or environment of a command, in a fetch target, in the
   build specification, or in any evaluation key or value.
2. **Handed out when the request is made**, by the fetcher or worker
   that makes it, one host at a time. An action names at most the
   hosts it needs.
3. **Only to the workers that need them.** The credential service
   decides per host which workers may receive credentials.
4. **A client may disconnect** after it submitted the build.
5. **Short-lived.** Grants expire, and the signed statements derived
   from them expire within minutes.
6. **Private unless declared otherwise.** Everything computed with
   credentials, and everything computed from it, is only reused by
   builds with the same access. The exception is a result the project
   declared a disclosure boundary, which only a build with access can
   publish.
7. **No credentials, no service.** A build that needs no credentials
   never contacts the credential service.

## Changes to `.proto` and `.pr` files

### `pkg/proto/credentials/credentials.proto` (new)

| Item | Purpose |
|---|---|
| `CreateGrant(host_credentials, lifetime)` | Called by the client before it submits a build. Returns `grant` (32 random bytes), `expiration_time`, and a signed `authorization`. |
| `RenewAuthorization(grant)` (not built yet) | Called by the builder while a build uses credentials. Returns a new signed `authorization`. |
| `RevokeGrant(grant)` (not built yet) | Ends a grant before it expires. Anyone who holds the grant may call it. |
| `GetCredentials(grant, uri)` | Called by a fetcher or worker for every URI it is about to access. Returns HTTP headers and `expires`. |
| `message Authorization` | Statement signed by the service (Ed25519): the hosts the build may obtain credentials for, and an expiration time. No secrets. |
| `service CommandCredentials` | Offered by a worker to its command, on a UNIX socket. Its `GetCredentials(uri)` carries no grant. |

Secret fields are marked `debug_redact`. Host names are in lower case
everywhere. The builder rejects an `Authorization` with fields it
doesn't know (not built yet), so that a later service can say more
about a host.

### Model

| Item | Meaning |
|---|---|
| `executewithstorage.Action.credential_grant = 5`, `credential_hosts = 6` | The grant, and the hosts the command may obtain credentials for. Only in the encrypted request to the worker. Not stored, not part of any key. |
| `analysis.CredentialAuthorization` | The signed `Authorization`. The client always provides it as an override, also without a grant, so that all builds override the same keys. |
| `analysis.CredentialHostAccess` | Keyed by host. Whether the build may obtain credentials for the host. Everything that uses them depends on it. |
| `analysis.ExecuteRequest.credential_hosts = 4` (not built yet) | Host names, no secrets. Part of the key of `ActionResult` and `RawActionResult`. |
| `RepoCredentialHosts`, `ActionCredentialHosts` and their `BuildSpecification` fields (not built yet) | Lookups from a repository rule or module extension, and from a mnemonic, to hosts. Built like `RepoStrategy`. |
| `BuildSpecification.credential_not_found_hosts` (not built yet) | Only read when an error is formatted. |
| The mnemonic of an action, and whether it is a boundary (not built yet) | Neither is stored on `main`. |
| `analysis.DisclosedActionResult` (not built yet, proposal) | The result of a boundary action, cached without its access dependencies. |
| `command.Result.requested_credential_hosts = 7` | Every host the command asked credentials for, including refused ones. |

### Configuration

| File | Change |
|---|---|
| `bonanza_credential_service.proto` (new) | `grpc_servers`, `maximum_grant_lifetime`, `host_policies`, `netrc_path`, `authorization_signing_private_key`. Not built yet: `authorization_lifetime`, `builder_authorizer`. |
| `bonanza_builder.proto` | `credential_authorization_pkix_public_keys = 25`. Not built yet: `credential_service_grpc_client`. |
| `bonanza_fetcher.proto`, `bonanza_worker.proto` | `credential_service_grpc_client` (14, 10). Worker: `credential_helper_path = 17`. |

All are optional.

## The parts

| Part | Identity | Holds |
|---|---|---|
| Client (`bonanza_bazel`) | A token from `--credential_helper`, sent as gRPC metadata. | The user's credentials for `--credential_host` hosts, the grant. |
| Credential service | The root of trust. | Grants (by SHA-256, in memory), credentials handed in with a grant or read from `netrc_path`, the signing key. |
| Builder | Its own token or TLS client certificate, which passes `builder_authorizer` and no `worker_authorizer`. | The grant and current statement of each build in flight, in memory. Never credentials. |
| Fetcher, worker | Token or TLS client certificate. | The grant of the action, and the credentials it requests, while it uses them. |
| Command | None. It reaches the worker through a socket in its build directory. | The credentials it requests. Never the grant. |

The service implements no identity providers. It uses bb-storage's
authentication policies (JSON Web Tokens checked against a JWKS, TLS
client certificates) and authorizers. It is always a process of its
own, also for a single user: the builder must never hold credentials.

## A build, end to end

1. **The client identifies itself.** `--credential_helper=[scope=]path`
   selects a helper (Credential Helper Specification). Its headers are
   attached to calls to the remote cache, the remote executor and the
   credential service.
2. **The client collects the user's own credentials.** For every
   `--credential_host`, it asks the helper configured for that host,
   and otherwise reads `~/.netrc` (or `$NETRC`).
3. **The client creates a grant.** `CreateGrant` hands these
   credentials to the service, never to the builder. The service
   records who created the grant, and signs an `Authorization` for the
   hosts for which credentials exist and the creator passes the host
   policy's `build_authorizer`.
4. **The client submits the build.** The grant travels in the
   encrypted request to the builder. The `Authorization` is the
   override of `CredentialAuthorization`.
5. **The builder checks access per host.** `CredentialHostAccess(host)`
   looks the host up in the statement. Only if the host is listed does
   the statement have to be valid: signed by a configured key, and not
   expired.
6. **A fetch depends on that check** for the host of each of its URLs.
   If any is authorized, the builder attaches the grant to the fetch
   action.
7. **The fetcher asks for credentials for every request**, including
   mirrors and redirect targets. Each host only receives its own.
8. **The service decides.** The grant must exist and not be expired;
   credentials must exist for the host (otherwise the request is sent
   without); a host policy must list the host; the creator of the
   grant must pass `build_authorizer`; the caller must pass
   `worker_authorizer`.
9. **Commands obtain credentials through their worker** (see
   "Commands"), and **the builder revokes the grant when the build
   ends** (not built yet).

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
  runs unreviewed code with the same `repository`. Needed for
  credentials that publish or sign, and for hosts upstream of a
  disclosure boundary.

Builds started by a scheduler use the token of a service account.
Policies check `iss`, `aud` and `sub`.

**`bonanza_github_actions_credential_helper` (not built yet)** is a
helper for `--credential_helper`. For the URI of the credential
service it requests a token from GitHub with that URI as audience, and
returns it as an `Authorization: Bearer` header. For any other URI it
returns nothing. The token lives for minutes, which is enough: the
service records the claims when the grant is created.

**Tested in Bonanza's own CI (not built yet), in the `main` workflow
only.** A job with `id-token: write` starts the service with GitHub's
JWKS, made-up credentials for two hosts and two policies (one requires
the repository the job runs in, one another), and calls `CreateGrant`
through the helper. The statement must list the first host only, and a
call without the helper must be refused. The pull request workflow is
not changed. The description of the pull request asks the maintainer
whether pull request runs should get `id-token: write`.

## Private results and disclosure boundaries

### Private results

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
- "File does not exist" answers are covered the same way. Knowing the
  URL and checksum of a private file is not enough to get it from the
  cache.
- A client that overrides `CredentialHostAccess` directly shares no
  results with builds that don't: the set of overridden keys is part
  of every cache tag. Read in the code, not tested.

The host is the unit of access. A policy must not permit two builds
with different rights on one host. Finer access (a class per tenant, a
path prefix) can be added later in the `CredentialHostAccess` value,
because builders reject statements with unknown fields.

### Disclosure boundaries (not built yet)

A **disclosure boundary** is an action whose result the project
declares may be disclosed to anyone, such as a binary built from
private sources.

1. **The project declares it in its build graph**, not the operator of
   the service and not a flag. Proposal `[B2]`:
   `tags = ["disclosure-boundary"]` on a target of the root module.
   Every action of that target is a boundary action. The tag is
   ignored in other modules.
2. **The access a boundary needs** is the access to every credentialed
   host upstream of it, back to the nearest earlier boundary: every
   `CredentialHostAccess` its inputs depend on, and its own
   `credential_hosts`. The result of an earlier boundary carries no
   access.
3. **Only a build with that access computes it.** The builder runs a
   boundary action only if every needed host was answered yes. It
   stores the result under the private key and under the disclosed
   key. Only successful results are published.
4. **The disclosed key leaves the access out**, so any build can read
   the result. A private input counts through what defines it (URL
   and checksum, commit, command), not through its content.
5. **A build without that access never computes it.** It uses the
   disclosed result if there is one. Otherwise it fails, and names the
   target and the hosts it lacks, also if those hosts are public.
6. **Downstream is public again**, unless it also depends on private
   results that passed no boundary.

Consequences:

- **Governance is a process on the build definition.** Adding the tag
  is a decision to disclose, and needs review to match. The builder
  cannot tell a reviewed tag from an unreviewed one, so policies of
  hosts upstream of a boundary must refuse builds of unreviewed code
  (`ref`, `event_name`): a build with access that includes a change
  adding the tag publishes.
- **Changing the definition changes the key.** A build without access
  only reads results of definitions that a build with access built.
- **A dependency cannot declare a boundary** in its own module. It has
  two indirect ways. A macro the project calls creates targets in the
  project's package, and can tag them. A tool or rule that a boundary
  action runs decides what the published outputs contain, out of that
  action's inputs. It cannot publish results of untagged targets.
- **"Has the credentials" means** passing `build_authorizer` for
  every needed host (weakest point 1).
- **Unpinned inputs.** If a private input is defined by a branch, or a
  URL without checksum, the disclosed key doesn't change when the
  content does. Builds without access get the last published result.
- **The builder is the only enforcement.** Until storage enforces
  access, separate keys are all there is. Anyone with the encryption
  seed can read every private result and write a disclosed entry.

Limit `[B1]`: a build without access has to analyse the boundary
target to reach its action. It cannot if the target depends on a
private repository, whose packages and providers are private too.

## Lifetimes, renewal and revocation

| Thing | Lifetime | Ends early when |
|---|---|---|
| Identity token of the client | Minutes (CI) to hours | Not needed after `CreateGrant`. |
| Grant | The build's execution timeout (24 hours), capped by `maximum_grant_lifetime` | `RevokeGrant`, or the service restarts. |
| Signed statement | `authorization_lifetime`, proposed default 5 minutes | It is not renewed. |
| Credentials handed to a fetcher or worker | Until `expires`, at most the grant | Each request asks again. |

**Renewal (not built yet).** Only the builder uses statements, so the
builder renews them.

1. The statement the client provides is the first one, and the only
   one that is stored.
2. A build *uses credentials* from the first time
   `CredentialHostAccess` answers yes. Before that answer the builder
   makes sure it holds a valid statement.
3. From then on it calls `RenewAuthorization(grant)` at half the
   lifetime, as itself. The service requires `builder_authorizer`,
   evaluates the policies again for the creator of the grant, and
   signs a statement for the hosts that remain.

A build that never looks up a listed host causes no such call.

A yes cannot be taken back, because results that depend on it have
been reused. The build is therefore failed, with an error that names
the host, when a renewed statement no longer lists a host the build
was answered yes for, when the grant is not known (expired, revoked,
service restarted), or when the builder is not permitted. If the
service cannot be reached, the builder retries while the current
statement is valid. Hosts a renewal adds are not used by that build.

Results stored while access was valid stay, keyed by access. Withdrawn
access takes effect at the service at once, and on cached results
within one `authorization_lifetime`. The clocks of service and
builders must agree to well within that.

**Revocation.**

| | Who | Ends | Status |
|---|---|---|---|
| Holder | Anyone who holds the grant: the client when the user interrupts the build, the builder when the build ends. | That grant. | `RevokeGrant(grant)`, in this pull request. |
| Operator | An identity that passes an operator authorizer. | All grants of one creator, selected by the recorded claims. | Designed, future work. Until then: restart the service, which ends all grants. |

- A client that merely disconnects revokes nothing. The builder does
  at the end, so a grant doesn't outlive its build.
- After revocation `GetCredentials` is refused at once, and builds
  that use the grant fail at their next renewal.
- A worker could revoke the grant of its action. That stops one
  build, which a worker can do anyway.
- Claims are recorded when the grant is created. A user removed at the
  identity provider keeps existing grants until they end. The operator
  path is for that.

## Credentials from Starlark

`download()` no longer places `Authorization`, `Cookie` and
`Proxy-Authorization` headers in the fetch target, which is part of the
stored `HttpFileContents` key. `auth` is not used either. Unlike Bazel,
in which `http_archive` reads the user's `.netrc` through the
repository context and passes it on as `auth`, such credentials are
dropped: they would be stored. The call does not fail, because most
rules pass `auth` unconditionally and most downloads are public.

When the download fails, the error names the remedy (not built yet):

```
https://pkg.example.org/a.tar.gz: 401 Unauthorized. The build has no
credentials for pkg.example.org. Credentials passed to download() are
not used; provide --credential_host=pkg.example.org
```

| Status | The hint is added if |
|---|---|
| 401, 403 | The build has no access to the host. The last sentence only if the call provided credentials. With access, the error says the credentials were refused. |
| 404 | The host is listed in `--credential_not_found_hosts`, and credentials from Starlark were dropped for this request. |

`--credential_not_found_hosts=<host>` (proposed name) is a repeatable
client flag for hosts that answer 404 for private files. The default
is `github.com`. Proposal: giving the flag replaces the default.
Neither the list nor the fact that credentials were dropped is part of
the fetch target, so no key changes.

## Commands

### Step 1: the worker serves credentials to its command (built)

For an action that carries a grant, the worker creates `credentials/`
in the build directory of the command, while the command runs:

- `credentials/socket` (`BONANZA_CREDENTIAL_SOCKET`), on which it
  serves `CommandCredentials`.
- `credentials/bin/` in front of `PATH`, with
  `bonanza_credential_helper` (Credential Helper Specification, and a
  `git` mode) and `docker-credential-bonanza`.
- `credential.helper` through `GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_<n>`
  and `GIT_CONFIG_VALUE_<n>`, which still applies when a command
  isolates `HOME`. Schemes other than `Basic` need Git 2.46.
- `DOCKER_CONFIG` with `{"credsStore": "bonanza"}`. Only `Basic`. A
  refused registry is accessed anonymously.

For each request the worker lowers the case of the host, ignores the
port, records the host, refuses hosts the action doesn't list, and
otherwise calls `GetCredentials` as itself. A command that asks for
more than 1000 distinct hosts fails, so the recorded list is complete.

### Step 2: repository rules and module extensions (not built yet)

`--repo_credential_hosts=[<rule>=]<host>[,<host>...]` lists the hosts
for which the commands of a repository rule or module extension may
obtain credentials. The pull request is stacked on #87, and `<rule>` is
matched by the code that matches `--repo_strategy`:

| `<rule>` | Matches |
|---|---|
| A canonical Starlark identifier, such as `@@bazel_tools+//tools/build_defs/repo:git.bzl%git_repository` | That module extension or repository rule only. |
| A bare name, such as `git_repository` | Every rule or extension with that name, in any module. |
| Absent | The default for all rules and extensions. Without it the default is no hosts. |

- The identifier wins over the name, and the name over the default.
  Lists are not merged. The last entry for a rule wins. An empty list
  gives a rule no hosts.
- The form without a rule gives the hosts to the commands of every
  rule, including those of third-party modules. Its safety rests on
  the host policy and on review of dependencies, not on the flag.

When a rule calls `execute()`, its `ExecuteRequest` gets the hosts of
`RepoCredentialHosts(<identifier>)`, and `RawActionResult` depends on
`CredentialHostAccess(host)` for each. The result is keyed by the
action, including its host list, and by the access to each host. The
builder sends the worker the authorized hosts, and the grant if there
is at least one. Commands of rules without hosts keep their keys.

A command that lists a host depends on access to it even if it never
asks, so listing fewer hosts shares more. Hosts only used by
`download()` need no entry.

### Step 3: build actions (not built yet)

`--action_credential_hosts=<mnemonic>=<host>[,<host>...]` does the same
for build actions with that mnemonic. The mnemonic is the only thing
that identifies them, as with Bazel's `--strategy`. It is required,
and there is no counterpart of `--strategy_regexp`. A mnemonic is
chosen by whoever writes the rule, and any module can use any
mnemonic.

Outputs of such an action, and everything built from them, are private
until they pass a disclosure boundary.

## What each part can obtain if compromised

| Compromised, or acting in bad faith | Can | Cannot |
|---|---|---|
| Client | Obtain the user's own credentials, and whatever the user's identity is permitted. | Obtain credentials for hosts the identity is not permitted. |
| Builder | Direct fetchers and workers to use the grants of builds in flight, renew and revoke them, serve any cached result to any build, publish anything as a boundary result. | Obtain credentials. Its identity passes no `worker_authorizer`. |
| Fetcher, or a worker a policy permits | Obtain credentials for the hosts its policy permits, for grants it has seen, until those end. | Obtain credentials for other hosts. |
| Code of a repository rule or build action | Obtain the credentials for the hosts its action lists, while the grant is valid. On workers that don't isolate commands: also those of commands running at the same time. | Obtain the grant, or credentials for hosts its action doesn't list. |
| A module that defines a rule with a listed bare name, any rule if the default is used, or an action with a listed mnemonic | The same, for the hosts listed. Any dependency of the build can do this. | Anything if the flags use canonical identifiers, which only exist for repository rules and module extensions. |
| Whoever can change the build definition that a build with access builds | Make that build publish whatever a tagged target's actions can read. | Publish without a build with access. Read private results. |
| A dependency that tags its own targets | Nothing: the tag only counts in the root module. Through a macro or a tool it is the row above. | Declare a boundary on its own. |
| A build without access | Read disclosed results of definitions that a build with access built. | Compute or publish a boundary. Reuse private results. |
| A client that passes the policy of a host without rights on it | Reuse private results for that host, and publish boundaries downstream of it. | Obtain the credentials of others. |
| Storage, or anyone with the encryption seed | Read every cached result, private ones included. Write disclosed entries. Read the first statement of other builds, valid for minutes. | Obtain credentials or grants. None are stored. |
| Credential service | Everything it holds and its backends issue. | Nothing beyond that. |

Credentials that can publish or sign should not be given to build
actions of builds that include unreviewed code. The policy can express
this (`ref`, `event_name`); the flags cannot.

## Limits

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
  expiry are handed out until the grant expires (TODO).

## Unlike Bazel, Git and Docker

- Unlike Bazel, whose `--credential_helper` also provides credentials
  for downloads, a helper only identifies the client and provides the
  credentials of `--credential_host` hosts. It gets the root URL of
  the host, not the URL that is downloaded.
- Unlike Bazel, which doesn't consult `~/.netrc` for a host that has a
  helper, `~/.netrc` is used if the helper returns nothing.
- Unlike Bazel, credentials that Starlark passes to `download()` are
  not used, and commands get to use a helper.
- Unlike Bazel, whose remote cache serves any result to anyone who can
  read it, results obtained with credentials are private until a
  disclosure boundary.
- Unlike a helper in Git's configuration files, this one cannot be
  placed first, and refuses hosts the action doesn't list.
- Unlike Docker, which reads `$DOCKER_CONFIG/config.json` in the
  process that needs credentials, rules_oci reads it through the
  repository context. The user's own `config.json` then needs
  `"credsStore": "bonanza"`.

## Not part of this change

- Login flows in the client. A credential helper does this, as with
  Bazel.
- Authorization of builds and quotas on the scheduler and storage.
- Storage-level enforcement. It needs storage to check identities, or
  encryption keys per access set.
- Operator revocation, backends behind `GetCredentials` (vaults, token
  exchange, GitHub App tokens), renewing grants.
- `id-token: write` for pull requests. For the maintainer to decide.
- `ssh-agent` (later, with its own socket protocol), `gpg-agent`,
  signing keys. A signing service can use the same grants.

## Still to build

The three draft pull requests contain steps 1 to 8 of "A build, end to
end" and step 1 of "Commands". The single pull request adds:

- Lower case for hosts everywhere. Today only the worker does it, so
  `--credential_host=Example.org` and a URL on `example.org` don't
  match.
- Rejecting an `Authorization` with unknown fields, and only requiring
  a valid statement for hosts it lists.
- Renewal: `RenewAuthorization`, `authorization_lifetime`,
  `builder_authorizer`.
- `RevokeGrant` for holders.
- Step 2, including the default without a rule. Stacked on #87.
- Step 3, including the mnemonic in the analysis data model.
- The hints on 401, 403 and 404, and `--credential_not_found_hosts`.
- The GitHub Actions helper and its job in the `main` workflow.
- Disclosure boundaries, if `[B4]` says so.
- This document, replacing `docs/command_credentials.md`.

## Decisions taken

| | Decision |
|---|---|
| Q1 | Results computed with credentials are private, keyed by access. The project declares disclosure boundaries in its build graph. A boundary is an action. Only a build with the needed access computes and publishes it. Governance is a process on edits to the build definition. |
| Q2 | Stacked on #87. `--repo_credential_hosts` uses the matcher of `--repo_strategy`, bare names included. |
| Q3 | Build actions are identified by mnemonic only. |
| Q4 | Credentials from Starlark are dropped. A 401 or 403 names the host and `--credential_host`. |
| Q5 | Statements are short-lived and renewed by the builder, under its own identity. |
| Q6 | A GitHub Actions helper is part of the pull request, tested in Bonanza's CI. |
| Q7 | Only the service's configuration decides which pools receive credentials. |
| Q8 | The service is always its own process. |
| N1 | Holder and operator revocation are both designed. Only holder `RevokeGrant` is built now. |
| N2 | The helper test runs in the `main` workflow only. The description asks the maintainer about pull requests. |
| N3 | A 404 gets the hint only for `--credential_not_found_hosts` (default `github.com`), and only if credentials from Starlark were dropped for that request. |
| N4 | `--repo_credential_hosts` without a rule is the default for all rules, as with `--repo_strategy`. |

## Open questions

| | Question | Options |
|---|---|---|
| B1 | A build without access cannot analyse a boundary target that depends on a private repository, so it never reaches the action. | (a) Boundaries only help where analysis needs no credentials, such as step 3 actions. (b) Also disclose the analysis result of the tagged target, which makes its providers public. This document assumes (a). |
| B2 | How a boundary is declared. | Proposed: `tags = ["disclosure-boundary"]`, root module only. Alternatives: an execution requirement set by the rule (lets a dependency's rule declare), or a list of labels in one file of the root module (easier to guard with code owners). |
| B3 | Who may publish. | (a) Any build with the needed access, as written. (b) A separate `publish_authorizer` per host policy, so that only builds of a protected branch publish while others still share private results. |
| B4 | Are boundaries part of this pull request? | They need the disclosed key, which is new in the cache. Without them everything is private, which is safe. |

## Weakest points

1. **The policy is the gate, not the credentials.** A build has access
   to a host if credentials exist and its creator passes
   `build_authorizer`. The service cannot tell whether credentials are
   valid. A client that passes the policy can hand in made-up
   credentials, reuse private results of others, and now also publish
   boundaries downstream. The policy must be as strict as access to
   the host itself.
2. **A boundary discloses on the word of the build definition.**
   Whoever gets a tag, a macro or a tool into a build with access
   decides what becomes public, and publishing cannot be undone. The
   protection is review, and a policy that refuses unreviewed code.
   Bonanza enforces neither (`[B3]`).
3. **Nothing is enforced below the builder.** Anyone with the
   encryption seed reads private results and can write disclosed
   entries. A compromised builder can do both for any build.
4. **The disclosed key was not checked against the cache.** It must
   leave out access without leaving out what identifies the result.
   Unpinned private inputs already make it serve stale results. If it
   is wrong, a boundary serves the result of another definition.
5. **Boundaries may not reach the common case.** Private repositories
   make analysis private, and a boundary action is only reached after
   analysis (`[B1]`). Such projects get privacy, not disclosure.
6. **Hosts are coarse.** Two tenants with different rights on one host
   share its private results if both pass its policy. Finer access
   relies on builders rejecting unknown fields from the first release.
7. **Names can be claimed, by decision.** Bare rule names, the default
   without a rule, and mnemonics give credentials to code the user did
   not name. For build actions there is no strict form.
8. **Renewal stops a build; it does not undo one.** What was reused,
   stored or published within one `authorization_lifetime` after
   access was withdrawn stays.
9. **Revocation is still narrow.** Holders revoke their own grant.
   Removing a user means restarting the service until the operator
   path exists.
10. **The service is a dependency of long builds.** An outage longer
    than `authorization_lifetime` fails every build that looked up a
    listed host, also if everything came from the cache.
11. **Redirects are not part of the key.** A result obtained with
    credentials for a redirect target is keyed by access to the
    original host only, and a boundary doesn't count that host.
12. **The expiry check uses the clock inside a computation.** Whether
    a cached `CredentialHostAccess` value is reused by a later build
    that presents the same statement after it expired was not checked.
13. **A GitHub token says which repository, not which code.** Policies
    that check only `repository` trust every branch.
14. **The 404 hint is a list.** Other hosts, and downloads that passed
    no credentials, fail with a bare 404.
15. **Commands on shared workers** are protected by a deployment rule,
    not by the worker.

Not verified: that bb-storage's JWT policy accepts the RS256 keys of
GitHub's JWKS (the demo's tokens are EdDSA). This affects the CI test,
not the design.
