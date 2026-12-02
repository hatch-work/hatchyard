# Security

## Reporting a problem

Report it privately: open a security advisory on GitHub for `hatch-work/hatchyard` (Security tab, "Report a vulnerability"). Do not open a public issue or pull request for it. You will get an acknowledgement within a few days and a fix or a plan after that.

There is no bounty programme. Credit in the release notes is offered, if you want it.

## What is in scope

Hatchyard sits between an AI client and the tools it operates, so these matter most:

- The gateway's authentication: anything that lets a request through without a valid key.
- Permission bypass: a key reaching a tool or an operation it was not granted.
- Token leakage: a tool's token or cluster credential reaching a client, a log, or a response.
- The bundle install path: anything a bundle could do to the cluster or the host beyond what its manifest declares.
- The installer: tampering with what `install.sh` downloads and runs.

## Out of scope

Vulnerabilities in the tools themselves (Gitea, Jenkins, ArgoCD, k3s) go to those projects. We update the bundles when they release fixes.
