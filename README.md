# Bonanza on AWS: deployment tooling

This branch holds only the tooling for running Bonanza on AWS, not Bonanza
itself. It shares no history with `main`. The code we deploy is on the
branch `integration-deployment`.

**This repository is public.** Don't commit account IDs, email addresses,
keys, bucket names or other details of a real stack. Settings live in the
CloudFormation stack's parameters and keys in SSM Parameter Store.

| Path | What it is |
|---|---|
| `aws-setup/` | CloudFormation template, service configuration, host setup, and the deploy, operations and client scripts. Start with its README. |
| `build-local` | Builds a release from any branch, tag or commit. |
| `container/` | Podman image and wrapper (`bonanza-dev`) with the AWS CLI, Bazel and other tools. |

The scripts expect this layout in `~/cc-bonanza`, with symlinks into a
checkout of this branch:

    aws-deployment/                     this branch
    aws-setup   -> aws-deployment/aws-setup
    build-local -> aws-deployment/build-local
    bonanza/                            a clone of Bonanza, with remotes `upstream` and `fork`
    releases/, outputs/                 created by the scripts
    ~/bonanza-container -> ~/cc-bonanza/aws-deployment/container

To build and deploy:

    ~/bonanza-container/bonanza-dev ./build-local integration-deployment
    cd aws-setup
    ./ops.sh --stack bonanza publish ../releases/NAME
    ./ops.sh --stack bonanza roll-core
    ./ops.sh --stack bonanza roll-workers

`roll-core` restarts the services, which interrupts running builds.
