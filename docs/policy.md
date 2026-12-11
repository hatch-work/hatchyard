# The policy: what blocks a deploy

Every Hatchyard install has one policy file, `/etc/hatchyard/policy.yaml`,
written by the installer and yours to edit. The part that matters most:

```yaml
scans:
  block_on: critical      # critical | high | none
  notify: [me@example.com]
```

Every push to a repository in your Gitea is checked by the Jenkins building block
without running any of the code: secrets (gitleaks), known vulnerabilities in
packages and Dockerfiles (trivy), and code findings (semgrep, reported only).
Every image the build job makes is scanned again before it is deployed.

`block_on` says what stops a deploy:

| Value | A build is not deployed when | Who should use it |
|---|---|---|
| `critical` | a secret is in the code, or a CRITICAL vulnerability is found (default) | most installs |
| `high` | the above, or a HIGH vulnerability | installs that face the internet with payment or personal data |
| `none` | never; findings are still reported | development installs, and apps whose owner decides case by case |

Secrets always count as critical. Whether a fix exists is shown in the
findings but never decides: a critical hole without a fix yet is still a
critical hole.

Whatever the policy, the findings go three places: the commit status in Gitea
(`hatchyard/audit` for the source check, `hatchyard/build` for the image), the
Jenkins build page, and the gateway, where an AI with the `scans:read` grant
reads them with `scans.latest` and fixes them. `scans.latest` gives the newest
commit's source check and image scans together, with the worse verdict, so a
clean image does not hide what the source check found. A blocked commit's status reads
"Not deployed: 1 critical vulnerability. Fix them and push again".

Changing the policy takes effect on the next build, once you apply it: run
`hatchyard policy apply`. It checks the file, re-applies the tools that use the
policy (Jenkins) and restarts them with the new value.
