# Bonanza on AWS: Phase 0 setup

This directory sets up the Phase 0 cluster from `bonanza-hosting-plan.md`
on AWS. Phase 0 works with today's Bonanza code:

- One **core host** runs the storage frontend, one storage shard (`a0`,
  without a second copy), the scheduler, three builders, the fetcher, the
  browser, Prometheus and bb_autoscaler. The shard keeps its data on an **EBS data volume**,
  so the cache survives when the host stops. The host **stops itself when
  idle** and starts again when CI or a developer runs `bonanza-up`.
- **Workers** are Spot instances in an Auto Scaling group that scales
  **0 → N → 0**. They keep everything on instance-store NVMe.
- Nothing listens on the internet. Clients reach the cluster through
  **SSM Session Manager** port forwarding. CI uses **GitHub Actions OIDC**,
  so there are no long-lived keys.
- **Cost brakes** are on by default (see [Cost brakes](#cost-brakes)).

> **Status:** deployed and in use since 2026-12-23 (one stack, without the
> GitHub OIDC roles). Not tried against real AWS yet: the budget kill
> switch, the GitHub workflows and the dev host.

## Contents

| Path | What it is |
|---|---|
| `deploy.sh` | Deploys or updates everything from an admin workstation. |
| `ops.sh` | Day-2 operations: status, health, start, stop, publish, roll, resize, rotate keys, kill-switch test, restore, teardown. |
| `cloudformation/bonanza.yaml` | The whole stack: network, bucket, IAM, OIDC, core host, data volume, workers, budget, kill switch, alarms. Includes the cloud-init user data. |
| `host/` | Per-boot setup scripts and systemd units. Shipped inside each release. |
| `config/` | Jsonnet configs for all services, derived from upstream `deployments/demo`. Shipped inside each release. |
| `release/` | `build-release.sh` (Bazel build and tarball) and `publish-release.sh` (upload, `current`, retention). |
| `client/bonanza-up` | Connects CI or a developer to the cluster. |
| `client/make-cloud-setup.sh`, `cloudformation/cloud-user.yaml` | Optional access for Claude Code cloud sessions. |
| `github/workflows/` | `bonanza-release.yml` (build and publish) and `bonanza-build.yml` (example CI job that builds with the cluster). |
| `dev.sh`, `cloudformation/dev-host.yaml` | Optional Claude Code development host for large checkouts ([Development host](#development-host-optional)). |
| `tools/` | Offline validation: `validate.sh`, `render_userdata.py`, `check-configs.sh`, `configcheck/`, `test-offline.sh`, `test-dev-host.sh`. |

In the Bonanza repository this directory belongs at `deployments/aws/`,
and the two workflows at `.github/workflows/`. The workflows use those
paths.

## How it fits together

```mermaid
flowchart LR
  subgraph Clients
    CI["GitHub Actions<br/>bonanza-up + bonanza_bazel"]
    Dev["Developer<br/>bonanza-up + bonanza_bazel"]
  end
  subgraph AWS["AWS account"]
    SSM["SSM Session Manager<br/>document &lt;stack&gt;-PortForward<br/>ports 8980, 8981, 9982 only"]
    PS[("SSM Parameter Store<br/>keys (SecureString)<br/>stack config")]
    S3[("S3 bucket<br/>releases/")]
    subgraph VPC["VPC: public subnets, no inbound rules"]
      Core["Core host (stops when idle)<br/>shards on EBS data volume<br/>frontend :8980, scheduler :8981 (loopback) / :8982<br/>builder, fetcher, browser, Prometheus,<br/>bb_autoscaler timer, idle watchdog"]
      ASG["Worker ASG (Spot, 0..N)<br/>bonanza_worker + bb_runner"]
    end
    BUD["Budget 100% → SNS → kill-switch Lambda"]
    ALM["Brakes Lambda every 15 min<br/>max uptime → stop, own budget check"]
  end
  CI -- OIDC role --> SSM
  Dev -- IAM / SSO --> SSM
  SSM --> Core
  ASG -- "8980, 8982" --> Core
  Core -- "SetDesiredCapacity" --> ASG
  Core -- "boot: release" --> S3
  ASG -- "boot: release" --> S3
  Core --> PS
  ASG --> PS
  BUD -. "max 0, stop + tag" .-> ASG
  BUD -.-> Core
  ALM -.-> Core
```

At every boot, each host runs `bonanza-bootstrap` (installed by cloud-init
from the template). It reads `s3://<bucket>/releases/current`, downloads
that release, checks its SHA-256, unpacks it, and runs the release's
`host/setup-core.sh` or `host/setup-worker.sh`. Those scripts mount the
disks, fetch the keys from Parameter Store, render the environment, install
the systemd units and start the services.

## Prerequisites

On the admin workstation:

- **AWS CLI v2**, signed in as an administrator of the account through
  IAM Identity Center (`aws sso login`), not as root. A new account with
  only a root login starts at [Step 0](#0-from-a-root-login-to-an-admin-identity).
  `deploy.sh` and `ops.sh` refuse root credentials.
- **Session Manager plugin** for the AWS CLI
  (<https://docs.aws.amazon.com/systems-manager/latest/userguide/session-manager-working-with-install-plugin.html>).
- **OpenSSL 1.1.1 or newer** (for X25519 and Ed25519 keys). macOS ships
  LibreSSL, which can't make these keys; use Homebrew's `openssl@3`.
- `jq`, `curl`, `bash` (3.2, as on macOS, is enough).
- To build a release locally (optional): Linux amd64, Bazel (bazelisk), Go
  1.24.7 or newer, git. Building in GitHub Actions needs none of this.

In AWS:

- Preferably a **dedicated account** for the cluster. The budget and the
  kill switch look at the spend of the **whole account**.
- **Spot vCPU quota.** Service Quotas → Amazon EC2 → "All Standard (A, C,
  D, H, I, M, R, T, Z) Spot Instance Requests". Request exactly
  `WorkerMaxSize × WorkerVcpus` (6 × 16 = **96**; the plan says 128, which
  leaves room for 8 workers). New accounts often start lower. This quota
  is a brake: AWS refuses anything beyond it.
- **On-Demand quota.** "Running On-Demand Standard (A, C, D, H, I, M, R, T,
  Z) instances" of at least 8 vCPUs for the core host (the plan suggests
  16).

## One-time inputs

| Input | Where | Default |
|---|---|---|
| Region | `--region` or `AWS_REGION` | your CLI profile's region |
| Stack name (also the SSM prefix and name prefix) | `--stack` | `bonanza` |
| Alert email | `--alert-email <budget-email>` | required on create |
| Monthly budget (USD, gross) | `--budget` | 150 |
| Worker maximum | `--worker-max` | 6 |
| GitHub repository for OIDC | `--github-repo <owner>/<repo>` | none (no CI roles) |
| Anything else | `--param Key=Value` (see the template's Parameters) | template defaults |

Useful `--param` keys: `IdleMinutes` (30), `CoreMaxUptimeHours` (12),
`WorkerMaxLifetimeMinutes` (360), `CoreInstanceType` (r6id.2xlarge),
`WorkerInstanceType1..3` (c6id.4xlarge, m6id.4xlarge, c5d.4xlarge),
`WorkerVcpus` (16), `DataVolumeGiB` (150, ours 250), `ShardsPerReplica` (1),
`GitHubEnvironment` (bonanza).

## Step by step

### 0. From a root login to an admin identity

Skip this if you already sign in to the account through IAM Identity
Center or as an IAM admin. Otherwise the account has only its **root
user**, which can do everything, can't be restricted, and shouldn't
run day-to-day work. Do the steps below once, as root, in the AWS
console, and then stop using root.

**Console only, and why.** Root has no access keys (and must not get
any), so as root there is no CLI on the workstation. MFA for root, the
billing-access switch and the first Identity Center admin need the
console. The CLI equivalents given below are for later changes by the
Identity Center admin; for 0.5–0.7 you can also run them in **AWS
CloudShell** (the `>_` icon in the console's top bar), which uses the
console session's credentials without creating access keys, if your
root session can open it.

**0.1 MFA on root.** Account menu (top right, your account name) →
**Security credentials** → **Multi-factor authentication (MFA)** →
**Assign MFA device**. Use a passkey/security key or an authenticator
app. Root-only, console-only.

**0.2 No root access keys.** Same page → **Access keys**: delete any
that exist. Never create one.

**0.3 Contacts.** Account menu → **Account** → **Alternate contacts** →
**Edit**: billing, operations and security contacts (a team address,
`<alerts address>`), so AWS notices about abuse or billing reach someone.
CLI equivalent (any admin, later): `aws account put-alternate-contact
--alternate-contact-type SECURITY --name ... --title ... --email-address
... --phone-number ...`.

**0.4 Billing access for IAM identities (root-only).** Account menu →
**Account** → **IAM user and role access to Billing information** →
**Edit** → **Activate IAM Access** → **Update**. Without it, no Identity
Center or IAM identity can open Billing, Budgets, Cost Explorer or
credits in the console, not even an administrator. There is no CLI or
API for this switch. While there: Billing and Cost Management → **Cost
Explorer** → open it once. That enables Cost Explorer, which Cost
Anomaly Detection (brake 5) builds on; its data appears within 24 hours.

**0.5 Enable IAM Identity Center** in the region you will deploy to:
switch the console to that region (top bar), then **IAM Identity
Center** → **Enable** → **Enable with AWS Organizations**. This creates
an AWS Organization with this account as its management account (free).
An "account instance" of Identity Center can't grant access to AWS
accounts, so the organization instance is the one you need. If the
account is already a member of someone else's organization, their
management account must do this instead.
CLI equivalent: `aws organizations create-organization --feature-set ALL`;
Identity Center itself is enabled in the console.

Then **Settings** → **Authentication** → **Multi-factor authentication**
→ **Configure**: prompt **Every time they sign in**, and **Require them
to register an MFA device at sign-in**.

**0.6 Permission sets.** IAM Identity Center → **Permission sets** →
**Create permission set**:

| Permission set | How | Session | Use |
|---|---|---|---|
| `AdministratorAccess` | **Predefined permission set** → AdministratorAccess | 1 hour | `deploy.sh`, `ops.sh`, emergencies |
| `BonanzaUser` (after step 2) | **Custom** → **Customer managed policies** → the name of the stack's `ClientAccessPolicy` (the last part of the `ClientAccessPolicyArn` output) | 8 hours | developers: `bonanza-up` only |

There is no separate, narrower "DeployBonanza" set. Deploying the stack
creates IAM roles and policies, so whoever can deploy it can give
themselves any permission; a narrower set would look safer without
being safer. Keep the admin set to the people who operate the stack,
with MFA and short sessions, and give everyone else `BonanzaUser`.
CLI equivalent: `aws sso-admin create-permission-set`,
`aws sso-admin attach-managed-policy-to-permission-set`
(`arn:aws:iam::aws:policy/AdministratorAccess`) and
`aws sso-admin attach-customer-managed-policy-reference-to-permission-set`.

**0.7 Your admin user.** IAM Identity Center → **Users** → **Add user**
(you get an invitation email; set a password and register MFA). Then
**AWS accounts** → select the account → **Assign users or groups** →
your user → `AdministratorAccess` → **Submit**. Note the **AWS access
portal URL** (Settings → Identity source).
CLI equivalent: `aws identitystore create-user` and
`aws sso-admin create-account-assignment`.

**0.8 The workstation.**

```bash
aws configure sso
#   SSO session name: bonanza
#   SSO start URL:    <AWS access portal URL>
#   SSO region:       <the region from 0.5>
#   then pick the account and AdministratorAccess,
#   CLI default region: <deploy region>, profile name: bonanza-admin
export AWS_PROFILE=bonanza-admin
aws sso login
aws sts get-caller-identity    # Arn: ...:assumed-role/AWSReservedSSO_AdministratorAccess_.../<you>
```

Credentials last for the session duration (1 hour) and renew with
`aws sso login`. `deploy.sh` is idempotent, so if a session expires
during a run, log in again and rerun it.

**0.9 Sign out of root.** Use root only for the root-only tasks AWS
lists, of which these may come up here: changing the account email, name
or root password; closing the account; changing or cancelling the AWS
Support plan; turning IAM access to Billing on or off (0.4); restoring
access when no administrator is left; and removing an S3 bucket policy
that denies everyone (this stack's policy doesn't). Applying AWS
credits, quotas, budgets and everything in this guide work as the
Identity Center admin once 0.4 is done.

*Cheaper alternative:* a single IAM user with MFA, no access keys, and
`aws sts get-session-token`/`aws configure` with short-lived
credentials. It works, but Identity Center is preferred: no long-lived
IAM password policy or keys to manage, MFA and session length set in
one place, and adding people later is a group assignment instead of a
new IAM user.

### 1. Put the files in the repository

Copy this directory to `deployments/aws/` in the Bonanza repository (or
fork) that CI runs from, and copy `github/workflows/*.yml` to
`.github/workflows/`. Commit and push to `main`.

### 2. Deploy the stack

From `deployments/aws/` on the admin workstation:

```bash
./deploy.sh --region eu-west-1 --alert-email <budget-email> --github-repo <owner>/<repo>
```

What it does, in order (each step is safe to repeat):

1. **Preflight.** Checks the tools and credentials. Checks that every
   worker type has `WorkerVcpus` vCPUs. Reads the Spot and On-Demand
   quotas and warns if they are too low. Picks two availability zones that
   offer the instance types. Finds an existing GitHub OIDC provider and an
   existing AWS services anomaly monitor (an account can have only one of
   each).
2. **Keys.** If none exist, generates all keys (same types as
   `deployments/demo`) and stores them in Parameter Store under
   `/<stack>/core`, `/<stack>/worker`, `/<stack>/client` (SecureString) and
   `/<stack>/public` (public keys and certificates). Keys never touch disk
   outside a private temporary directory.
3. **Stack.** Creates or updates the CloudFormation stack (5–10 minutes)
   and turns on termination protection.
4. **Release.** Publishes a release if you pass `--release DIR` or
   `--build-release CHECKOUT`. Otherwise it checks that one exists. On the
   first deploy there is none yet: see step 4.
5. **Health.** If a release exists: starts the core host, waits for SSM,
   and runs `host/health.sh` on it until it passes (up to 30 minutes; the
   first boot installs packages and formats the data volume).
6. **Next steps.** Prints the manual steps and the GitHub variables.

### 3. Confirm the alert subscription

AWS emails the alert address a link to confirm the SNS subscription.
Click it, or alert emails (maximum uptime, workers running, kill switch)
won't arrive. Budget and anomaly emails need no confirmation.

### 4. Publish the first release

Either in GitHub Actions (recommended):

1. **Environments first** (Settings → Environments → New environment).
   A workflow that names a missing environment makes GitHub create it
   with no protection, so create both before the variables below enable
   the workflows:
   - `bonanza`: **Required reviewers** (yourself and others), and
     **Prevent self-review**. The CI role trusts jobs in it.
   - `bonanza-release`: **Deployment branches and tags** → **Selected
     branches and tags** → add `main`. The release role trusts only jobs
     in this environment, and its releases run as root on every host.
     Add required reviewers too if pushes to `main` shouldn't publish on
     their own.
2. **OIDC subject format** (manual, needs repository admin rights). The
   roles trust tokens whose subject names both the environment and the
   branch, so that the release role depends on more than the
   environment's branch policy: `repo:<owner>/<repo>:environment:bonanza-release:ref:refs/heads/main`.
   Switch the repository to that format once:

   ```bash
   gh api -X PUT repos/<owner>/<repo>/actions/oidc/customization/sub \
     -F use_default=false -f 'include_claim_keys[]=repo' \
     -f 'include_claim_keys[]=context' -f 'include_claim_keys[]=ref'
   gh api repos/<owner>/<repo>/actions/oidc/customization/sub   # check
   ```

   Without it, both roles refuse GitHub's tokens (the default subject
   has no `:ref:` part). It changes the subject for every workflow in the
   repository that uses OIDC; other AWS roles trusting this repository
   need the same format.
3. Add these **variables** (Settings → Secrets and variables → Actions →
   Variables), with the values `deploy.sh` printed: `BONANZA_AWS_REGION`,
   `BONANZA_STACK`, `BONANZA_BUCKET`, `BONANZA_CI_ROLE_ARN`,
   `BONANZA_RELEASE_ROLE_ARN`. They are not secrets. Until they exist,
   both workflows skip their jobs.
4. Run the **bonanza-release** workflow (Actions → bonanza-release → Run
   workflow, on `main`). It also runs on every push to `main`.

Or from a Linux amd64 workstation with Bazel and Go:

```bash
./deploy.sh --build-release ~/src/bonanza          # build and publish
# or, with a release built earlier by release/build-release.sh:
./ops.sh publish /path/to/release-dir
```

The core host waits for a release at boot. Without one, the idle watchdog
stops it after `IdleMinutes`. Once a release is published, check:

```bash
./ops.sh start     # if the core host stopped meanwhile
./ops.sh health
```

### 5. Connect and build

On a developer machine (with AWS credentials that have the stack's
`ClientAccessPolicy`, see step 6):

```bash
deployments/aws/client/bonanza-up --region eu-west-1 --fetch-client ~/bin
~/bin/bonanza_bazel --bazelrc="$HOME/.cache/bonanza-aws/bonanza/bonanzarc" build //...
deployments/aws/client/bonanza-up --down     # when done
```

`--fetch-client` downloads the Linux amd64 `bonanza_bazel` of the
cluster's release. On macOS, build `bonanza_bazel` from the same commit
(`docs/building_bb_storage.md` upstream) and leave the flag out.

`bonanza-up` starts the core host if needed, forwards `localhost:8980` and
`localhost:8981` through SSM, waits until the services answer, and writes a
bazelrc with the client key, certificate, encryption seed and public keys.
`--browser` also forwards the browser on `localhost:9982`.

The tunnels close themselves after 30 minutes with nothing connected
(`--idle MINUTES`, 0 = never), so a forgotten `bonanza-up` doesn't keep
the core host running. `bonanza_bazel` stays connected while it runs, so
builds aren't cut off. AWS itself ends a session without traffic after 20
minutes, which broke the first long quiet build, so `bonanza-up` sends a
small request through each tunnel every 5 minutes while they are open.
Run `bonanza-up` again to reconnect.

The project you build must route actions to the workers. Its execution
platform needs `exec_properties = {"pkix_public_key": "<worker key>"}`;
`bonanza-up` prints the key. The bazelrc already
declares a repo platform named `workers` with the same key and selects it
with `--repo_strategy=workers`, so that module extensions and repository
rules run on the workers too.

### 6. Give people and CI access

- **CI:** `github/workflows/bonanza-build.yml` is an example job. It runs
  in the `bonanza` environment (step 4). The CI role trusts pushes to
  `main` and jobs in that environment, so a PR can only
  use the cluster after a reviewer approves it. A job that names the
  environment needs that approval on `main` too; to skip it for `main`,
  drop `environment:` for push events (the role also trusts
  `refs/heads/main`). The job uses `concurrency: bonanza-cluster` and
  `timeout-minutes: 60`. Don't use `pull_request_target` with these roles.
- **Claude Code cloud sessions:** `./ops.sh cloud-user` creates an IAM
  user with only that client policy and prints the manual steps. Its access key is
  stored at claude.ai/code as an "AWS SigV4" network secret, so sessions
  use it without seeing it; `client/make-cloud-setup.sh` prints the
  environment's setup script. Sessions can read the Bonanza client keys.
  The WebSocket of the SSM tunnel got through Anthropic's proxy in a
  test on 2026-12-23, but not with `ssmmessages.<region>.amazonaws.com` in
  the network secret (HTTP 400). Leave that host out: the tunnel needs no
  signature. `bonanza-connect --check` in a session tests it.
- **Developers:** attach the managed policy `ClientAccessPolicyArn` (a
  stack output) to their IAM user, group or SSO permission set. It allows
  exactly what `bonanza-up` needs: start the core host (unless the kill
  switch tagged it), port forwarding with the restricted session document,
  the client keys, and downloading `bonanza_bazel`.

## Verification

Run these after the first deploy. Each one checks one component.

| Check | How | Expected |
|---|---|---|
| Stack | `./ops.sh status` | Stack `CREATE_COMPLETE`/`UPDATE_COMPLETE`, workers `min=0 max=6 desired=0`, a release name. |
| Core host up | `./ops.sh health` | `OK: core services healthy, release <sha>`. It checks every unit, the ports 8980/8981/8982/9090, and that the scheduler exports the predeclared worker queue. |
| No inbound access | EC2 console → Security groups | The core group has only 8980 and 8982 from the worker group; the worker group has no inbound rules. |
| Client path | `client/bonanza-up` | "connected"; then `bonanza_bazel ... build` of a small target. |
| Scheduler sees workers after a build | Start a build with actions. Then `./ops.sh status` | `desired` rises within about a minute, `instances` follows within 2–4 minutes. On the core (`aws ssm start-session --target <core-id>`): `journalctl -u bonanza-autoscaler` shows `Desired number of workers: N`; `curl -s localhost:9985/metrics \| grep workers_created_total` counts the registered workers. |
| Scale back to zero | Wait about 5 minutes after the build | `desired=0`, then `instances=0`. |
| Worker lifetime | On a worker: `systemctl list-timers bonanza-max-lifetime*` | A timer due `WorkerMaxLifetimeMinutes` after boot. |
| Build user firewall | On a worker: `sudo iptables -S OUTPUT` | Two `--uid-owner` REJECT rules (metadata, core :8982). Behaviour checks: "First deploy", item 8. |
| Idle stop | Leave the cluster alone with no tunnels open | Within `IdleMinutes` + 5 minutes the core host is `stopped`. On its next boot, `journalctl -t bonanza-watchdog -b -1` shows "idle for 30 minutes ...: stopping". |
| Uptime backstop | `aws logs tail /aws/lambda/<stack>-kill-switch` | A run every 15 minutes. After `CoreMaxUptimeHours` since the core host's last start, it stops the host and emails. To test: `./deploy.sh --param CoreMaxUptimeHours=2` and keep a tunnel open for 2 hours. |
| Core stop → workers 0 | While workers run, `aws ec2 stop-instances --instance-ids <core-id>` | Within a minute `desired=0`; Lambda log `/aws/lambda/<stack>-kill-switch` shows the call. |
| Budget kill switch | `./ops.sh kill-test` (asks for the stack name), then `./ops.sh restore` | Within a minute: worker `max=0`, core host stopping and tagged `bonanza-killed=true`, an alert email. `bonanza-up` refuses to start the core host until `restore`. `restore` refuses while actual spend is at or over the budget. |
| Budget | Billing → Budgets → `<stack>-monthly` | Three alerts: 50% actual (email), 80% forecast (email; needs about 5 weeks of usage data), 100% actual (SNS + email). |
| Teardown | `./ops.sh teardown` | Stack gone, bucket gone, `/<stack>/` parameters gone. |

## Day-2 operations

All from `deployments/aws/` on the admin workstation. `--stack` and
`--region` work as for `deploy.sh`.

- **Publish a new release.** Push to `main` (the release workflow runs), or
  `./ops.sh publish DIR`. Hosts pick it up at their next start; the core
  host stops when idle, so that is usually soon. To switch now:
  `./ops.sh roll-core` (restarts the services on the new release, a few
  minutes of downtime) and `./ops.sh roll-workers` (terminates running
  workers; new ones use the new release). Publishing keeps the five newest
  releases and never deletes the one `releases/current` names.
- **Roll back.** Publish the old release again (`./ops.sh publish DIR`
  with its directory), or write its name into `releases/current`:
  `echo <name> | aws s3 cp - s3://<bucket>/releases/current`.
- **Change settings** (budget, idle time, worker maximum, instance types):
  run `./deploy.sh` again with new values. It only changes what differs.
  `IdleMinutes` lives only in SSM (the watchdog reads it at every run), so
  changing it doesn't touch the core host; `ShardsPerReplica` is read at
  every boot. Changing the core instance type stops and starts the core
  host. While the kill switch is engaged, `deploy.sh` still updates the
  stack but keeps the workers at 0 and doesn't start the core host.
- **Things the stack can't change in place.** `CoreAmiId`,
  `CoreRootVolumeGiB`, `CorePrivateIp`, the AZs and the VPC and subnet
  ranges would replace the core host. CloudFormation creates the
  replacement before deleting the old host, and the fixed private IP and
  the attached data volume make that fail, so `deploy.sh` refuses these
  changes. Instead: OS updates come from Ubuntu's unattended upgrades
  (security) or `sudo apt upgrade` on the host; grow the root volume with
  `aws ec2 modify-volume` on it (the partition grows at the next boot);
  for anything else, `./ops.sh teardown` and deploy again (the cache is
  lost, the keys are recreated).
- **Resize the data volume.** `./ops.sh resize-data 300` grows the volume
  through the stack (it runs `deploy.sh --param DataVolumeGiB=300`) and
  then the file system, online. The shards keep their size until you also
  pass `--relayout`: the core host then stops the shards, deletes their
  files (the cache) and starts them with the new size. EBS volumes can't
  shrink.
- **One copy of the data.** Releases before the single replica kept two
  copies (`a0`, `b0`) on the same volume. The first release without `b0`
  keeps `a0` and its data at the old size, and leaves the files of `b0`
  in place so that rolling back works. `./ops.sh relayout` then gives all
  of the space to `a0`: about 124 GB instead of 62 GB on the default
  volume. That empties the cache and interrupts running builds. This
  needs a Bonanza version whose storage frontend accepts an empty
  `shardsReplicaB`; others refuse to start.
- **More shards** (if one shard process is CPU-bound, plan §4.7):
  `./deploy.sh --param ShardsPerReplica=2`, then `./ops.sh roll-core`. This
  empties the cache.
- **Rotate keys.** `./ops.sh rotate-keys`: new keys in SSM, core host
  services restarted, workers replaced. Clients run `bonanza-up` again. The
  new encryption seed makes every client miss the cache once.
- **After the kill switch fired.** Find out why spend went over (Cost
  Explorer). AWS Budgets notifies only once per threshold per month, so
  `./ops.sh restore` refuses while actual spend is at or over the budget:
  raise it first with `./deploy.sh --budget N`. `restore` then removes the
  tag and sets the worker maximum back. The brakes Lambda also compares
  spend with the budget itself every 4 hours, so the kill switch stays
  armed for the rest of the month.
- **Stop now.** `./ops.sh stop` stops the services in order and then the
  instance.
- **Tear down everything.** `./ops.sh teardown`. It stops the core host,
  empties the bucket, deletes the stack (including the data volume, so the
  cache) and the keys. GitHub variables and an OIDC provider that existed
  before the stack stay.

## Development host (optional)

A separate machine to run Claude Code on, for codebases and builds too
big for cloud containers (LLVM-sized checkouts). It lives in the
cluster's VPC but in its own stack (`bonanza-dev`), and it has no access
to the cluster's keys, parameters or release bucket.

- **Machine:** m7i.4xlarge (16 vCPUs, 64 GiB), on-demand, Ubuntu 24.04.
- **Disk:** a 500 GiB encrypted gp3 volume at `/work`. User `dev` has
  its home there (`/work/home/dev`), so logins, caches and checkouts
  survive stops. The volume is formatted only the first time.
- **Access:** SSM only. No inbound ports, IMDSv2 required.
- **Installed tools:** git, gh, build-essential, clang, lld, cmake,
  ninja, ccache, python3, jq, unzip, tmux, the AWS CLI, bazelisk as
  `bazel` (Bazel 9.3.3 via `USE_BAZEL_FALLBACK_VERSION` in `~/.bazeliskrc`, unless a repository's `.bazelversion` says
  otherwise), Node.js LTS, and Claude Code (npm, in dev's home, so it
  can update itself).
- **Stops itself** after `IdleMinutes` (default 60) with no SSM session
  and no busy process (Claude Code, Bazel, git, compilers and linkers
  using CPU). An idle `claude remote-control` or an idle Bazel server
  doesn't keep it up.
- **Also stopped** `MaxUptimeHours` (default 14) after its last start,
  and whenever the cluster's budget kill switch fires (checked every
  15 minutes).

Everything below runs on your workstation from `deployments/aws/`,
signed in as in [Step 0](#0-from-a-root-login-to-an-admin-identity)
(`export AWS_PROFILE=bonanza-admin; aws sso login`). The cluster stack
must exist first (step 2 of "Step by step").

### D1. Deploy

```bash
./dev.sh deploy
```

It finds the cluster's VPC and a subnet whose AZ offers the instance
type, pins the current Ubuntu AMI, checks the On-Demand vCPU quota (the
core host's 8 plus this host's 16 = 24 vCPUs; request more in Service
Quotas if it warns), creates the stack (about 3 minutes), and waits for
the first-boot setup (another 5-10 minutes). It ends with
`claude --version`, the Bazel version and the size of `/work`.

Options: `./dev.sh deploy --param InstanceType=m7i.8xlarge`,
`--param DataVolumeGiB=1000`, `--param IdleMinutes=120`,
`--param MaxUptimeHours=10`. Run `deploy` again to change them;
`IdleMinutes` and `MaxUptimeHours` don't restart the host, and an
instance type change stops and starts it.

### D2. First login

```bash
./dev.sh connect
```

You get a shell as `dev` inside a tmux session named `main`. Detach with
`Ctrl-b d` (the session keeps running until the host stops), or stop
typing: after 30 minutes without a key press it detaches by itself, so
that a forgotten terminal doesn't keep the host up. `connect`
again re-attaches. `connect` starts the host first if it is stopped.

### D3. Claude Code login

On the host, run the one-time helper:

```bash
dev-setup
```

Its first step starts `claude`. Follow its login prompts (it shows a URL
to open in your browser), then type `/exit`. The login is stored in
`/work/home/dev`, so it survives stops.

### D4. GitHub

`dev-setup` continues with `gh auth login`. Use a **fine-grained
personal access token** (GitHub → Settings → Developer settings →
Fine-grained tokens), limited to the repositories you will work on,
with Contents and Pull requests read/write. Claude Code on this host
acts with this token, so keep its scope small and its expiry short.
`dev-setup` then runs `gh auth setup-git` and asks for your git name and
email.

### D5. Clone and build

`dev-setup` asks for repositories (`owner/repo`, one per line) and
clones them into `~/src`. Later, clone more with
`gh repo clone owner/repo ~/src/repo`. Build as usual, e.g.:

```bash
cd ~/src/bonanza && bazel build //...
```

Keep checkouts and caches under `/work` (your home already is): the root
disk is small and only holds the system.

### D6. Remote Control (optional; may not be available to you)

Claude Code's Remote Control can let a Claude Code session elsewhere
(the desktop app, claude.ai, a cloud session) work in a folder on this
host. Whether it shows up for **cloud** sessions depends on your plan
and Claude Code version; this guide can't promise it. Folders are
usually chosen in the Claude desktop app (Settings, Claude Code, Remote
Control) rather than from the cloud session. What is certain: **it must
be started on the host by you**; nothing else can start it.

1. Run it once by hand, so that you can answer its first-run questions
   (it may ask you to log in to claude.ai and to trust the folder):

   ```bash
   ./dev.sh connect
   cd ~/src/<repo>
   claude remote-control --help   # the options of your version; this guide doesn't list them
   claude remote-control
   ```

   Leave it running in its tmux window (`Ctrl-b c` opens another).
2. Check from the other side: in the cloud (or desktop) Claude Code
   session, ask Claude to list the folders on your computers it can use.
   If this host's folder is listed, ask it to use that folder; it
   requests access and you approve.
3. Optional, once step 1 works: a service that starts it at every boot.
   A template unit is in place:

   ```bash
   systemctl --user enable --now claude-remote-control@<repo>   # serves ~/src/<repo>
   systemctl --user status claude-remote-control@<repo>
   journalctl --user -u claude-remote-control@<repo>
   ```

   If your version needs options, add them to `ExecStart` in
   `~/.config/systemd/user/claude-remote-control@.service`, then
   `systemctl --user daemon-reload`. The service waits for `/work` at
   boot. The host still stops when idle: run `./dev.sh up` before a
   session that needs it.

**Fallback** (always works): `./dev.sh connect` and run `claude` on the
host, in tmux.

### D7. Daily use

```bash
./dev.sh up        # start (about 1-2 minutes)
./dev.sh connect   # shell in tmux
./dev.sh status    # state, since when, idle setting
./dev.sh admin-shell   # shell as ssm-user, with sudo (dev has none)
./dev.sh down      # stop now (or let it stop itself when idle)
```

For VS Code Remote-SSH, `git`/`scp` over SSH, or plain `ssh`:

```bash
./dev.sh ssh-config --key ~/.ssh/id_ed25519.pub >>~/.ssh/config
ssh bonanza-dev
```

`--key` installs your public key for `dev` (through SSM); the printed
block tunnels SSH through Session Manager, so no port is open. The
host must be running.

### D8. Costs (eu-west-1, approximate; check the AWS Pricing Calculator)

| Item | Price | Running | Stopped |
|---|---|---|---|
| m7i.4xlarge on-demand | ≈ $0.90/hour | 8 h/day, 20 days ≈ $145/month | $0 |
| `/work`, 500 GiB gp3 | ≈ $0.088/GiB-month | ≈ $44/month | ≈ $44/month |
| Root volume, 40 GiB gp3 | | ≈ $3.5/month | ≈ $3.5/month |
| Public IPv4 | $0.005/hour | ≈ $0.8/month at 8 h/day | $0 |
| Brakes Lambda, alarms | | ≈ $0.2/month | ≈ $0.2/month |

Stopped, it costs the volumes only, about $48/month. It counts toward
the cluster's monthly budget (the budget covers the whole account), so
raise `--budget` on the cluster if you use both. A smaller `/work`
(`--param DataVolumeGiB=200` on the first deploy) saves about $26/month;
it can grow later (`./dev.sh resize`) but never shrink.

### D9. Troubleshooting

User `dev` has no sudo. For the `sudo` commands below, open an admin
shell instead (`ssm-user`, which has sudo): `./dev.sh admin-shell`.

- **`connect` hangs or fails:** `./dev.sh status`. If it is running,
  wait a minute after `up` for SSM, or `./dev.sh down; ./dev.sh up`.
- **First-boot setup:** in `./dev.sh admin-shell`:
  `sudo cloud-init status --long`, `sudo journalctl -u dev-host-boot`,
  `sudo tail -n 50 /var/log/cloud-init-output.log`.
- **`claude: command not found`:** as `dev`, run `dev-setup` again (it
  installs Claude Code if missing); or in `./dev.sh admin-shell`,
  `sudo systemctl restart dev-host-boot`.
- **The host stopped while you were working:** after the next start, in
  `./dev.sh admin-shell`: `sudo journalctl -u dev-idle-watchdog -b -1`
  shows why (the previous boot's log). Raise `IdleMinutes`, or keep a
  `connect` session open (an open SSM session counts as activity). Long,
  quiet waits (a remote job, a download) don't count as activity.
- **The host stays up although nobody uses it:** CPU used by the listed
  processes (Claude Code, Bazel, git, compilers, ...) counts as
  activity, so a background job (a `bazel` build, a `claude` session
  still working) keeps it up; that is intended. VS Code server processes
  are ignored (their SSM session counts while connected). See what
  counted: `sudo journalctl -u dev-idle-watchdog`. `MaxUptimeHours`
  ends it in any case.
- **A failed first `deploy`:** run `./dev.sh deploy` again; it deletes
  the failed stack (which holds no data) and starts over. `./dev.sh
  teardown` also works on a failed stack.
- **The host stopped after many hours:** `MaxUptimeHours`; start it again
  with `./dev.sh up`, or raise the parameter.
- **`up` says the kill switch is engaged:** the cluster's budget was
  exceeded; see Day-2, "After the kill switch fired". Once the cluster
  is restored, `./dev.sh up` clears the tag and starts the host.
- **Disk full:** `./dev.sh resize 1000` grows `/work` online.
- **`deploy` refuses an `AmiId`, `SubnetId` or `RootVolumeGiB` change:**
  that would replace the instance, and the attached `/work` volume can't
  follow it in place. Update packages with `sudo apt upgrade` (in
  `./dev.sh admin-shell`) instead.

### D10. Teardown

```bash
./dev.sh teardown
```

It asks for the stack name, deletes the stack and the host, and prints
the snapshot it leaves. The `/work` volume itself is deleted, but
CloudFormation snapshots it first (`DeletionPolicy: Snapshot`).
CloudFormation can't both keep a volume and snapshot it, so the snapshot
is how your data is kept: it costs about $0.05 per GB of used data per
month. To restore it, create a volume from it
(`aws ec2 create-volume --snapshot-id <id> --availability-zone <az>`)
and attach it to an instance. When you no longer need it:

```bash
aws ec2 delete-snapshot --snapshot-id <snapshot-id>
```

The cluster is unaffected. `./ops.sh teardown` on the cluster does not
remove the dev host; tear it down first, as it uses the cluster's VPC.

### Development host: security notes

- Claude Code on this host acts with the GitHub credentials of user
  `dev`: use a fine-grained token limited to the repositories you need,
  and an expiry.
- The host has no access to cluster secrets. Its role (reachable by any
  process on the host, Claude Code included, through instance metadata)
  allows only the SSM agent and listing sessions; it explicitly denies every
  SSM parameter (including `/<cluster>/...` keys) and the cluster's
  bucket. It isn't in the cluster's security groups, so it can't reach
  the core host's ports either.
- No inbound ports; SSH works only through SSM with your IAM identity.
- `dev` has no sudo. Root never writes into `/work/home/dev` (dev
  controls that tree): setup and `ssh-config --key` write there as
  `dev`, and refuse symlinks for the SSH key file.
- Anyone who can start SSM sessions on it in this account can act as
  `dev`, including its GitHub and Claude Code logins.

## Costs

Approximate list prices for eu-west-1. Check the AWS Pricing Calculator.

| Item | Idle month | Typical month (plan §6) |
|---|---|---|
| Data volume, 150 GB gp3 | ≈ $13 | ≈ $13 |
| Core root volume, 30 GB gp3 | ≈ $2.6 | ≈ $2.6 |
| Core host r6id.2xlarge, ≈ $0.67/h | $0 | 60 h ≈ $40 |
| Workers c6id.4xlarge Spot, ≈ $0.30/h each | $0 | 200 h ≈ $60 |
| Worker root volumes, 20 GB while running | $0 | < $1 |
| Public IPv4 while running, $0.005/h | $0 | ≈ $1.3 |
| S3 (a few releases), SSM, Budgets, EventBridge | < $0.5 | < $0.5 |
| Brakes Lambda (about 3,000 short runs a month; free tier) | ≈ $0 | ≈ $0 |
| CloudWatch alarms (3) | ≈ $0.3 | ≈ $0.3 |
| Egress to GitHub runners and developers | $0 | ≈ $1 |
| **Total** | **≈ $16** | **≈ $100** |

There is no NAT gateway and no interface endpoint. The S3 gateway endpoint
is free.

### Cost brakes

Each works on its own.

| # | Brake | Where | Default |
|---|---|---|---|
| 1 | Spot vCPU quota | Service Quotas (manual) | request 96 |
| 2 | Worker ASG `MaxSize` | template, `WorkerMaxSize` | 6 |
| 3 | Worker maximum lifetime: a systemd timer powers the worker off, which terminates it. Backed by the ASG's `MaxInstanceLifetime` of 1 day. A worker whose setup fails terminates after 15 minutes. This bounds how long one instance lives, not the fleet: while the desired capacity is above 0, the group replaces a terminated worker with a new one. The fleet is bounded by brakes 2, 4, 4c and 5. | worker user data | 360 min |
| 4 | Core idle watchdog: no scheduled tasks and no SSM session for `IdleMinutes` → workers to 0, services stopped in order, instance stopped. Errors count as idle. | core user data | 30 min |
| 4b | Maximum uptime: every 15 minutes the brakes Lambda stops the core host once `CoreMaxUptimeHours` have passed since its last start (its `LaunchTime`), whatever the watchdog does, and emails. Short, frequent use doesn't trigger it; a host that runs on and on does, every time. | template | 12 h |
| 4c | Core stopped → workers to 0: an EventBridge rule on the core host's state change calls the kill-switch Lambda, which sets the worker group's desired capacity to 0. Covers stops by brake 4b, by an admin or by a failure, where the watchdog didn't run. | template | on |
| 5 | Budget kill switch: at 100% of the monthly budget (gross, credits not subtracted), the Lambda sets workers to min/max/desired 0, tags the core host `bonanza-killed=true` and stops it. The client policy can't start a tagged host. It fires on the budget's SNS notification, and the Lambda also checks spend against the budget every 4 hours, because AWS Budgets notifies only once per threshold per month. Plus a 50% actual-spend email, an 80% forecast email (needs about 5 weeks of usage data) and Cost Anomaly Detection (daily email for anomalies ≥ $20). | template | $150 |
| 6 | CI gating: OIDC trust pins `main` and the reviewed `bonanza` environment (releases: the `bonanza-release` environment, main only); `concurrency: bonanza-cluster`; `timeout-minutes` | workflows | — |

AWS Budgets updates a few times a day, so brake 5 reacts within hours, not
minutes. Brakes 1–4b are the fast ones.

## Security notes

- No inbound rules from the internet; clients only reach ports 8980, 8981
  and 9982 through SSM, which needs IAM. The cluster has no client
  authentication of its own (plan §7), so whoever has
  `ClientAccessPolicy` or the CI role can build on it.
- Keys are SSM SecureStrings (aws/ssm KMS key), fetched at boot into
  `/etc/bonanza/config/keys` (mode 0640, group `bonanza`). Each role
  reads only its own prefix plus `/public` and `/config`.
- All clients and CI share one client key and one encryption seed, as
  in the plan. Rotate with `./ops.sh rotate-keys`.
- The hosts run `host/setup-*.sh` from the release as root. The SHA-256
  file only catches corruption, not tampering: whoever can write
  `releases/` can run code on the hosts. That is admins and the release
  role, which trusts only jobs in the `bonanza-release` environment that
  run on `main` (the subject names both). Limit that environment to
  `main` as well (step 4) and protect `main`.
- Build actions run as the unprivileged user `build` on the workers. A
  firewall rule (iptables, installed at every boot) is meant to stop that user from
  reaching instance metadata (the worker role's credentials, and through
  them the worker platform key) and the scheduler's worker port on the
  core host, so an action can't register a rogue worker. The worker's
  key files are readable by root and group `bonanza` only.
- Build actions may create user namespaces: `host/setup-worker.sh` turns
  off Ubuntu's AppArmor restriction on workers (not on the core host).
  That exposes more of the kernel to them, so a kernel bug could let an
  action become root on its worker and read the worker's credentials.
- Instance roles get the SSM agent policy, which allows reading every
  parameter; an explicit deny limits each role to its own prefix plus
  `/public` and `/config`.
- EBS volumes are encrypted; the bucket uses SSE-S3, blocks public
  access and denies non-TLS requests; IMDSv2 is required.

## What stays manual, and why

| Step | Why it can't be automated |
|---|---|
| Step 0 (root MFA, billing access, Identity Center, first admin) | Root has no access keys; root MFA and the billing-access switch have no API; the first admin can only be made by root. |
| Spot and On-Demand quota increases | Quota increases are requests that AWS reviews. `deploy.sh` reads the quotas and tells you what to request. |
| Confirming the SNS email subscription | AWS requires the recipient to click the link. |
| Applying for AWS credits | An application, outside the API. Note the budget counts gross spend, so credits don't hide a runaway. |
| GitHub repository variables and the `bonanza` environment with reviewers | Needs GitHub admin rights; `deploy.sh` prints the values. (`gh variable set` can do it if you have `gh` set up.) |
| Giving developers access | Attach `ClientAccessPolicy` to your own IAM users, groups or SSO permission sets. |
| The first release | Needs a Bazel build (GitHub Actions or a Linux workstation). |
| Execution platform of the project being built | `exec_properties` with the worker key lives in that project. |

## Validation

Everything was validated offline (no AWS account):

```bash
tools/validate.sh ~/src/bonanza    # the path enables the config check
```

| Check | Result |
|---|---|
| `cfn-lint` 1.64.0 (regions eu-west-1, us-east-1) | no findings |
| Template size | 50.4 KB, below the 51,200-byte limit for `aws cloudformation deploy` without S3 |
| User data rendered from the template | core 6.5 KB, worker 3.9 KB, below EC2's 16 KB |
| `cloud-init schema` (cloud-init 25.2) | both valid |
| `shellcheck` 0.12 | no findings in 16 scripts, including those inside the user data |
| `yamllint`, `actionlint` 1.7.12 | no findings |
| `systemd-analyze verify` | all core and worker units clean |
| Brakes Lambda code | compiles; all paths exercised with a stubbed boto3 (see the offline tests) |
| Scheduler metrics | read in upstream `pkg/scheduler/in_memory_build_queue.go`: the predeclared queue creates the `tasks_scheduled_total` and executing-duration series at zero, and tasks cancelled while queued still record an executing duration, so `scheduled − completed` returns to zero |
| Jsonnet configs (`tools/check-configs.sh`) | every config evaluates, through bb-storage's own loader, into the binary's `ApplicationConfiguration` from upstream main 084094e3 (unknown fields rejected), with throwaway keys from the same generator `deploy.sh` uses |
| bb_autoscaler query | tested with the pinned Prometheus 3.17.0 and bb_autoscaler 9e8d8be against fake scheduler metrics: it reads "Desired number of workers: 40" with no completed tasks yet, and 37 after 8 completions. The plan's query makes bb_autoscaler fail ("Failed to unmarshal platform label"). |
| Idle query | returns the increase when tasks were scheduled, 0 when the metric is absent |
| Offline regression tests (`tools/test-offline.sh`, stubbed AWS CLI) | 28 pass: bootstrap with one and several releases and a bad checksum; release retention; root refusal; shard relayout wipe; build-user firewall; `restore` budget guard (including an unreadable budget and a new one without spend); `deploy.sh` kill-switch, replacement and Cost Explorer guards; `bonanza-up --down` ending sessions (IDs with dots) and plugin processes; every path of the brakes Lambda; the schedule, alarm, OIDC subject and session-tag wiring in the template. Reverting a fix makes its test fail (checked). |
| Development host | `cloudformation/dev-host.yaml`: cfn-lint clean, 28.5 KB; user data 14.0 KB with `cloud-init schema` valid; its scripts pass shellcheck; its units, and the `user@1500` drop-in on the system's `user@.service`, pass `systemd-analyze verify`. `tools/test-dev-host.sh`, 50 tests: no root write inside dev's home in the boot script, the copy-if-missing helper (keeps dev's files, never writes through a symlink), the Bazel fallback, the `user@1500` drop-in; the idle watchdog against a fake `/proc` (uptime, sessions, CPU-busy and idle processes, VS Code server ignored, failing session lookups, region in the lookup); `dev.sh` against a stubbed AWS CLI (subnet choice, parameter wiring, replacement guard, kill switch in `up` and `connect`, `admin-shell`, `ssh-config` and key installation as dev, a failed first deploy, teardown with and without an instance); and the dev brakes Lambda, including an unreadable core host. |
| Root refusal | stub test: `deploy.sh` and `ops.sh` stop on `arn:aws:iam::<account>:root` (and the GovCloud form) and point to Step 0; an Identity Center role passes |

## First deploy: what to watch

None of this has run against AWS yet. Watch these first:

1. **Core first boot** (`aws ssm start-session --target <core-id>`, then
   `journalctl -u bonanza-bootstrap -f` and `cloud-init status --long`).
   Package installation, `snap install aws-cli`, the data volume showing up
   as `/dev/disk/by-id/nvme-Amazon_Elastic_Block_Store_vol...`, and the
   first format.
2. **Service start** (`systemctl list-units 'bonanza*'`,
   `journalctl -u bonanza-scheduler`). The configs pass the proto check,
   but nothing has run with them: watch for runtime errors such as file
   permissions under `/srv/bonanza` or `/etc/bonanza/config/keys`.
3. **Worker registration.** That FUSE works with `allowOther` and bb_runner
   as user `build`, that the worker reaches `10.42.1.10:8980/8982`, and
   that `instances` returns to 0.
4. **bb_autoscaler on the host** (`journalctl -u bonanza-autoscaler`): the
   query is tested, the IAM permissions are not.
5. **The idle watchdog** stopping the host, and `ssm:DescribeSessions`
   seeing your tunnel (a developer with a tunnel open keeps the host up;
   the maximum-uptime stop is the backstop).
6. **The custom session document** (`<stack>-PortForward`): `bonanza-up`
   uses it instead of `AWS-StartPortForwardingSession`. If AWS rejects its
   content, that is the place to look.
7. **The kill switch** with `./ops.sh kill-test`, the 15-minute brakes
   run (`aws logs tail /aws/lambda/<stack>-kill-switch`), its
   `budgets:ViewBudget` call, and the EventBridge rule that sets workers
   to 0 when the core host stops.
8. **The build-user firewall** on a worker. The offline tests only check
   that the rules are installed, not that they work. Both of these must
   fail (connection refused), while the same commands as root succeed:

   ```bash
   sudo -u build curl -m 3 -X PUT http://169.254.169.254/latest/api/token \
     -H 'X-aws-ec2-metadata-token-ttl-seconds: 60'
   sudo -u build bash -c 'exec 3<>/dev/tcp/10.42.1.10/8982' # core's worker port
   ```

   Then run a small build that executes actions (a `genrule` that writes
   a file is enough), to confirm bb_runner and the FUSE mount still work
   with the rules in place (bb_runner runs as `build` too).
9. **Ending tunnels.** After `bonanza-up --down`, `aws ssm
   describe-sessions --state Active --filters key=Target,value=<core-id>`
   should list none. The policy lets clients end their own sessions by
   the tag Session Manager puts on each session (`aws:ssmmessages:session-id`
   = the caller's `aws:userid`), the method AWS documents for assumed
   roles (SSO and OIDC). If `terminate-session` is denied, the tunnels
   still close when `--down` kills the plugin, but check the policy.
10. **The OIDC subject format** (step 4): if `configure-aws-credentials`
   fails with "Not authorized to perform sts:AssumeRoleWithWebIdentity",
   check `gh api repos/<owner>/<repo>/actions/oidc/customization/sub`.
11. **The brakes alarm** `BrakesNotRunningAlarm` may fire once in the
   first hour after the stack is created, before the first scheduled run
   is counted; it should be OK after that.
12. **Cost Anomaly Detection** resources created from a region other than
   us-east-1, and the existing-monitor check. If it fails, rerun with
   `--param CreateAnomalyMonitor=false` and set it up in the console.
13. **Release build in GitHub Actions**: runner disk space for the Bazel
   build, and that the binaries (built on ubuntu-24.04) run on the Ubuntu
   24.04 hosts.

**Development host, first deploy:** the first-boot setup (Node.js from
nodejs.org, Claude Code via npm, bazelisk), `/work` detection and
formatting, `dev` owning `/work/home/dev`, `connect` through
`AWS-StartInteractiveCommand`, SSH through `AWS-StartSSHSession`, the
idle watchdog's thresholds in real use (`journalctl -u
dev-idle-watchdog`), `claude remote-control` as a user service, and the
brakes Lambda (`aws logs tail /aws/lambda/bonanza-dev-brakes`).

## Troubleshooting

- **Core host never healthy.** `aws ssm start-session --target <core-id>`;
  `journalctl -u bonanza-bootstrap`; `cat /var/log/cloud-init-output.log`.
  "waiting for .../releases/current" means no release is published.
- **SSM can't reach the host.** The SSM agent needs outbound HTTPS. Check
  that the instance has a public IP and the route table has the internet
  gateway route.
- **Workers launch but don't register.** On a worker:
  `journalctl -u bonanza-bootstrap -u bonanza-worker`. A worker whose
  setup failed terminates itself after 15 minutes.
- **Workers never launch.** `aws autoscaling describe-scaling-activities
  --auto-scaling-group-name <stack>-workers`: usually the Spot quota or no
  Spot capacity for the three types.
- **The kill switch fired.** See Day-2, "After the kill switch fired".

## Deviations from the plan

| Plan | Here | Why |
|---|---|---|
| bb_autoscaler query sets `platform` to the raw key, node group `platform: 'WORKER_KEY'` | `platform` label holds a JSON REv2 `Platform` (`{"properties":[{"name":"pkix_public_key","value":KEY}]}`), and the node group declares the same message | bb_autoscaler parses the label with protojson and fails the whole run otherwise (reproduced). `nodeGroups.platform` is a `Platform` message, not a string. |
| `scheduled − completed` | `scheduled − (completed or 0 × scheduled)` | A safety net only. The scheduler creates both series at zero with each size class queue, but in PromQL `A − B` is empty whenever `B` has no series, and an empty result leaves the group where it is. |
| Worker `sizeClass: 0` | plus `isLargestSizeClass: true` | Without it a worker scrubs failure results (upstream proto doc). |
| Keys: platform keys, a "client CA", tag signing, encryption | Two separate certificate identities: the `bonanza_bazel` client certificate (trusted by the builder) and the builder's execution client certificate (trusted by workers and the fetcher). Plus the scheduler's stats tag key and AES key, and the builder's cache tag key. Workers get the builder's certificate. | That is how the demo configs fit together. Every key is per role in SSM; public keys are plain String parameters. |
| Core role: `UpdateAutoScalingGroup`, S3 read/write on the bucket | `SetDesiredCapacity` only; S3 only on `releases/` (cache prefixes behind `EnableS3Persistence`, the Phase 1 hook); explicit deny on other roles' parameters | `UpdateAutoScalingGroup` would let the core undo the kill switch. Phase 0 doesn't use S3 for storage. `AmazonSSMManagedInstanceCore` allows `ssm:GetParameter(s)` on every parameter, so without the deny a worker could read the builder's keys. |
| CI may start the core | ...unless it is tagged `bonanza-killed`; the kill switch adds the tag | Otherwise the next CI run would restart the host the kill switch just stopped. |
| `AWS-StartPortForwardingSession` | Custom session document `<stack>-PortForward`, ports 8980, 8981, 9982 only | The AWS document forwards to any port on the host. |
| Budget | `IncludeCredit: false` | With credits, net spend stays near zero and the kill switch would never fire. |
| GitHub OIDC with a `sub` pin on `main` | the repository's OIDC subject includes `repo`, `context` and `ref`; the release role trusts only `environment:bonanza-release:ref:refs/heads/main`, and the environment itself is limited to `main` | Any workflow on `main` could otherwise publish a release, and releases run as root on every host. |
| Bucket policy "allows only the core role" | TLS-only, and a deny on writes to `objects/`, `tags/`, `markers/` for anyone but the core role | Workers, CI and admins need `releases/`; a deny-everyone-else policy can lock admins out. |
| Root volume `DeleteOnTermination: false` | `true` | The data lives on the separate data volume. A kept root volume would stay billed after teardown. |
| Prometheus `retention.time=2d` | 30 days, capped at 4 GB, on the data volume | Phase 0 exists to measure; the data must survive idle stops. |
| Scheduler client port and browser on all interfaces | loopback only (SSM forwards to localhost); shards on UNIX sockets; diagnostics on loopback | Smaller surface. Workers only need 8980 and 8982. |
| Plan's `bonanza-up` waits with `nc -z` | waits for an HTTP/2 answer through each tunnel | The Session Manager plugin listens locally at once, so `nc -z` succeeds before the host is up. |
| Brakes 1–6 | plus a maximum-uptime stop (scheduled Lambda), its own 4-hourly budget check (a separate `cron(5 0/4 * * ? *)` rule), an alarm if the brakes Lambda stops running, workers to 0 whenever the core host stops (EventBridge), the ASG's 1-day lifetime, a "workers running 8 h" alarm, a kill-switch-failure alarm, and self-termination of workers whose setup fails | Backstops in case one brake is broken. |
| `core-user-data.sh` does everything at each boot | cloud-init installs a small bootstrap, the watchdog and the lifetime timer; the per-boot setup and units come with each release | EC2 user data is limited to 16 KB; cloud-init runs once per instance, so changes to user data never reach an existing core host; and host logic is then versioned and rolled with the binaries. The brakes stay in the template, so a bad release can't remove them. |
| Shard data on the data volume, demo sizes | sizes derived from the volume once (85% for shards), then fixed | Block-device files must not change size under a shard. |
| Workers: file pool on NVMe | plus the worker `localObjectStore` read cache on NVMe | Plan §4.7 suggests it for hot objects such as toolchains. |
| bb_runner and worker unspecified | bb_runner as unprivileged user `build`; bonanza_worker as root (FUSE, `allowOther`) | Build actions don't run as root. |
| Releases contain Bonanza binaries and configs | plus bb_autoscaler (pinned commit, `go build`), Prometheus (pinned version and SHA-256), host scripts, and `bonanza_bazel` next to the tarball | Hosts need no internet downloads beyond packages; clients get a matching `bonanza_bazel`. |
| Spot quota 128 | `deploy.sh` suggests `WorkerMaxSize × WorkerVcpus` (96) | Makes the quota match the ASG brake. 128 is fine if you want room for 8 workers. |

## Changes upstream since the plan (2026-12-06)

Checked against upstream `main` at 084094e3 (2026-12-17):

- **Repo platform** (d7b969f4, 2026-12-07): `--repo_platform=<label>` is
  gone. The client now passes `--repo_platform_exec_pkix_public_key`,
  `--repo_platform_os_arch` and `--repo_platform_os_name`; `bonanza-up`
  writes them (worker key, `amd64`, `linux`).
- **Named repo platforms** (5abcff13, 2026-12-25): these flags now name the
  platform they describe (`workers=...`), next to `--repo_platform=workers`
  and `--repo_strategy=workers`. Clients and services from before and after
  this change don't work together. After a release that crosses it, run
  `bonanza-up` again, and paste a newly made `make-cloud-setup.sh` script
  into cloud environments.
- **Jobserver** (673d3a88 and 26b57b97, not on `main` yet):
  `jobserverSlots` lets the actions on a worker share its vCPUs. It is an
  option of the worker as a whole, so that all runners share one pool.
  Older releases reject it.
- **One runner per vCPU** (26b57b97, not on `main` yet): commands of
  module extensions and repository rules need a fixed input root path, so
  they run one at a time within a build directory. Each worker has one
  build directory and one `bonanza-runner@N` per vCPU. Every runner sees
  its own directory at `/var/lib/bonanza/build`.
- **Worker metrics**: Prometheus finds the workers through the EC2 API and
  scrapes `bonanza_worker` (job `worker`, port 9983) and `node_exporter`
  (job `worker-node`, port 9984: CPU, memory, disk and pressure of the
  machine, build actions included). Only the core host can reach them.
- **Core host metrics and recorded key figures**: job `core-node` covers
  the core host and the fill level of the data volume.
  `config/prometheus-rules.yml` records storage, queue, worker and core
  host figures as `bonanza:*`, once per minute.
- **Busy workers are protected from scale-in** (`host/protect-busy.sh`):
  every worker turns on its own scale-in protection while it runs tasks.
  A worker that hasn't reached the core host for 5 minutes drops it, so
  after the kill switch or an idle stop, busy workers can stay up to 5
  minutes longer. Spot interruptions still happen.
- **Workers stop before their runners** (`Before=` in
  `bonanza-runner@.service`), so that a worker that is scaled in can
  finish tasks of up to 60 seconds. Until 2026-12-27 the runners stopped
  first, and such tasks failed.
- **Processes left behind are killed** (`host/kill-leftovers.sh`), such as
  those of a command that exceeded its timeout. Don't set bb_runner's
  `cleanProcessTable`: the runners of a worker share a user, so they
  would kill each other's actions.
- **Warm worker**: one worker stays for 30 minutes after the last task,
  others for 5 (`config/bb_autoscaler.jsonnet`).
- **Object store concurrency** (PR #77): storage shards don't start
  without `objectStoreConcurrency`. Older releases reject it.
- **Platform key in `exec_properties`** (30231870): `platform()` reads the
  worker key from `exec_properties["pkix_public_key"]` instead of a
  Bonanza-specific attribute. The project being built must use that.
- **`--repo_env`** (e245341b): repository rules see only the variables
  passed this way; `bonanza-up` sets `PATH`. The demo worker now sets
  `HOME` for actions; so does this config (`/home/build`).
- **Workspace status** (b07f5e36, 3e2859bc, 74318287, 47439cb0):
  `--workspace_status_command` runs in `bonanza_bazel` on the client. No
  cluster change.
- **Leases** (7f6e82df, 3e8baaa2): behaviour fixes in the shard, no new
  configuration fields.
- **Demo worker** uses `sizeClass: 1` with `isLargestSizeClass: true` and no
  predeclared queue. Here: size class 0 with a predeclared queue, which the
  scheduler requires for a queue that exists while there are no workers.

All configuration field names were checked against the upstream protos by
`tools/check-configs.sh`.

## Later (Phase 1 and 2)

The hooks are in place; nothing else is needed now.

- **S3 write-behind (Phase 1).** The bucket already has the lifecycle rules
  for `objects/`, `tags/` and `markers/` (`CacheRetentionDays`, 30). Set
  `EnableS3Persistence=true` to give the core role access to them and to
  `GetLifecycleConfiguration`. Then switch the shard config to instance-store
  NVMe (`/mnt/nvme`, already mounted) with the new `s3Persistence` block,
  keep the tags map on the root volume, raise `TimeoutStopSec` drains
  (already 15 minutes), and drop the data volume.
- **Disposable core (Phase 2).** Bake an AMI, move tags to S3, and launch
  the core host per run (possibly Spot) instead of stopping it.
- **Graceful worker scale-in**, if retries prove a problem: bb-autoscaler's
  `bb_asg_lifecycle_hook`, and reacting to Spot interruption notices.
