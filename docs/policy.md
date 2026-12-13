# The policy: what blocks a deploy

Every Hatchyard install has one policy file, `/etc/hatchyard/policy.yaml`,
written by the installer and yours to edit. The part that matters most:

```yaml
scans:
  block_on: none          # none (default) | critical | high
  notify: [me@example.com]
```

By default nothing blocks a deploy: every finding is reported, with how to
fix it, and you decide what to fix and when. Blocking is an opt-in. Under
`none` even a scan that could not finish does not stop the deploy: it is
recorded with the verdict `error` and the reason, and the version goes live.
Under `critical` or `high` such a scan stops the deploy, since what it would
have found cannot be told.

Every push to a repository in your Gitea is checked by the Jenkins building block
without running any of the code: secrets (gitleaks), known vulnerabilities in
packages and Dockerfiles (trivy), and code findings (semgrep, reported only).
Every image the build job makes is scanned again before it is deployed.

`block_on` says what stops a deploy:

| Value | A build is not deployed when | Who should use it |
|---|---|---|
| `none` | never; findings are still reported (default) | most installs: the owner decides case by case |
| `critical` | a secret is in the code, or a CRITICAL vulnerability is found | installs that want a hard stop on the worst findings |
| `high` | the above, or a HIGH vulnerability | installs that face the internet with payment or personal data |

An install whose `policy.yaml` already sets `block_on` keeps that value;
only a file that leaves it out gets `none`. Installs made before the default
changed were written with `block_on: critical` and keep it until you change
it.

Secrets always count as critical. Whether a fix exists is shown in the
findings but never decides: a critical hole without a fix yet is still a
critical hole.

Whatever the policy, the findings go three places: the commit status in Gitea
(`hatchyard/audit` for the source check, `hatchyard/build` for the image), the
Jenkins build page, and the gateway, where an AI with the `scans:read` grant
reads them with `scans.latest` and fixes them. `scans.latest` gives the newest
commit's source check and image scans together, with the worse verdict, so a
clean image does not hide what the source check found. It also lists every
known vulnerability trivy found, of every severity (id, package, installed
and fixed version, severity, advisory link; most severe first, at most 500),
with full counts by severity. Secrets are only ever counted, never listed.
The policy decides only what blocks, never what is reported.

Each vulnerability reads `{"id", "package", "installed", "fixed",
"severity", "url", "target"}`: severity is `critical`, `high`, `medium`, `low`
or `unknown`; `fixed` is empty when there is no fix yet; `url` is kept only
when it is an https link to a known advisory site. The counts are in
`summary`, each vulnerability once by its own severity: `critical`, `high`,
`medium`, `low`, `unknown` and `vulnerabilities` (all of them), whatever was
cut from the list; `critical_fixed` is the critical ones with a fix. A scan
stored before the list was kept counted `high` as HIGH plus CRITICAL without
a fix, has `"vulnerabilities": null` and
`"vulnerabilities_known": false`. Called without a repository,
`scans.latest` gives every repository's newest scan with its counts only;
the console reads the same from the gateway's `GET /api/scans/latest`, and one
repository's full result from `GET /api/scans/latest?repo=org/name`. A blocked commit's status reads
"Not deployed: 1 critical vulnerability. Fix them and push again".

Changing the policy takes effect on the next build, once you apply it: run
`hatchyard policy apply`. It checks the file, re-applies the tools that use the
policy (Jenkins) and restarts them with the new value.
