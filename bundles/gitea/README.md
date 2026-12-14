# Gitea

Git hosting for your projects: repositories, pull requests, issues and a
package registry for container images. It runs as one pod with its data
(SQLite and the repositories) on a 10 GiB volume, at `https://gitea.<domain>`
with a Let's Encrypt certificate.

Install it with `hatchyard add gitea`. Sign in to the web page as
`hatchyard-admin`; the password is made at install time and kept in the
gateway's secret store. Hatchyard manages that password and sets it again
whenever Gitea restarts, so do not change it in the web page.

## The `yard` organisation

Keep your projects in the `yard` organisation. The bundle makes it at install
time, and it is the only place CI and ArgoCD can see: Jenkins works as
`hatchyard-ci` (team `ci`: write to code, issues, pull requests, releases and
packages in every `yard` repository) and ArgoCD reads as `hatchyard-deploy`
(team `deploy`: read code only). Neither is an admin, and each has its own
token with the least rights it needs. A repository outside `yard` is not built
or deployed.

`yard` has a webhook that tells Jenkins about every push, sent to the Jenkins
service inside the cluster; its deliveries fail until you install the Jenkins
bundle, which is expected.

## The pull token

`pull-token` belongs to `hatchyard-deploy` and has the scope `read:package`
and nothing else. The Jenkins pipeline copies it into each app namespace as
the `gitea-registry` pull Secret, so the cluster can pull your images. It can
only read packages: it cannot push, and it cannot read code. Older tokens of
the same name are revoked each time the setup job runs, and `hatchyard remove
gitea --purge` deletes the stored copy.

Revision 2 of this bundle added the pull token. On a box that installed
revision 1, run `hatchyard upgrade gitea` to run the setup job again and make
it.

## What the AI can do

The gateway uses an admin token. Because that token could reach every
repository, including members' own (personal sign-in gives each member a
Gitea account), the gateway lets the tools reach only repositories owned by
the `yard` organisation or by `hatchyard-admin` itself, before Gitea is
called: any other owner is refused, a fork or migration may only land in
one of those two, and searches and fork lists leave the rest out. Only
`yard` repositories are built and put online. A later step is to give the
tools a non-admin account that owns `yard`, so Gitea itself enforces this.

A client key sees only the tools of the scopes it is granted:

| Scope | What it lets an AI do |
|---|---|
| read | find and read repositories, branches, files, pull requests and issues |
| propose | make and delete branches, change files on a branch, open pull requests and comment, but never write to a repository's default branch |
| merge | merge and edit pull requests |
| write | everything propose and merge do, and create repositories, write to any branch, open issues and migrate a repository from another https server |
| admin | create organisations and users, and delete repositories |

| Tool | Scope |
|---|---|
| `gitea.repo_get`, `gitea.repo_search`, `gitea.org_list_repos` | read |
| `gitea.repo_list_branches`, `gitea.repo_get_contents` | read |
| `gitea.repo_list_pull_requests`, `gitea.repo_get_pull_request` | read |
| `gitea.issue_list_issues`, `gitea.issue_get_issue` | read |
| `gitea.create_org_repo`, `gitea.create_current_user_repo` | write |
| `gitea.repo_create_file`, `gitea.repo_update_file`, `gitea.repo_create_branch` | write |
| `gitea.repo_create_pull_request`, `gitea.repo_merge_pull_request` | write |
| `gitea.issue_create_issue`, `gitea.issue_create_comment` | write |
| `gitea.repo_delete_branch`, `gitea.repo_migrate` | write |
| `gitea.org_create`, `gitea.admin_create_user`, `gitea.repo_delete` | admin |

Grant example: `hatchyard keys create --name claude --grant gitea:read,write`.
Give `admin` only to a key you trust to delete repositories.

`propose` is for an AI that should suggest changes a person reviews: grant
`gitea:read,propose`, and a person with `merge` or `write` lands its pull
requests. While a caller holds `propose` without `write`, `merge` or `admin`,
the gateway refuses any write to the repository's default branch: a file
change with no branch (Gitea would write to the default branch), one on the
default branch or making it, a branch with its name, and deleting it.

`gitea.repo_migrate` copies a repository from another server. The gateway lets
it read only https addresses whose names resolve to public addresses, never a
service on this server or its network; credentials go in `auth_username` and
`auth_token`, not in the address.

The full list of tools is the `openapi` include list in `hatchyard.yaml`, and
each tool's group is in its `scopes`.

Left out, and why (the rule is in the catalog spec,
[section 8](../../docs/specs/2026-12-08-hatchyard-catalog.md)): webhooks, Git
hooks and Actions run code; access tokens, deploy keys, SSH keys and secret
variables are secrets; team rights and the settings of the accounts Hatchyard
made are access the stack relies on. Other operations are added to the include
list when someone needs them, each in its group and with a live test.

Tested: the nightly live test (`internal/livetest`) calls every tool on the real
stack. Read tools run on the demo repository `yard/site`; write tools on a
branch, files, an issue, pull requests, a fork and repositories the test makes
for the purpose; admin tools only on those, plus a throwaway organisation and
user.

## How it is wired

- `values.yaml`: the Helm values (chart 10.6.0 running Gitea 1.22.6, SQLite,
  no bundled database or cache, sign-up off).
- `hosts` in `hatchyard.yaml`: the route for `gitea.<domain>`. The installer
  makes a Traefik Ingress from it (service `gitea-http`, port 3000).
- `setup.yaml`: the job that runs once Gitea is up. It makes `yard`, the two
  teams and users, the webhook, and the four tokens, and hands the tokens to
  the installer. Tokens from earlier or failed runs are revoked, so one of
  each kind is valid at a time. It may only create Secrets in its namespace,
  runs without root, and never prints a secret. Running it again is safe.
