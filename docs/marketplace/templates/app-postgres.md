# App from your Dockerfile, with a database

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

Your own app, built from the Dockerfile in your code, with its own PostgreSQL database that is kept and backed up, a build and scan on every change, and blue/green releases.

**Use this when** an app with a Dockerfile that starts it, whose data lives in its own database, kept and backed up. Never run a database inside the app itself.

- Kind: Template
- Publisher: [Hatch Work](https://github.com/hatch-work)
- Verified: yes
- Category: Web app
- Tags: web-app, dockerfile, server, database, blue-green

## What you get

Parts of this template:

- **Your repository**: Your code and its Dockerfile, in your Gitea.
- **Your app**: Built from your repository on your server and deployed by ArgoCD, only into this install's own space.

Building blocks it uses (platform tools are installed first when the workspace does not have them yet):

- [PostgreSQL](../apps/postgres.md): The PostgreSQL database, for apps that require one.
- [Gitea](../tools/gitea.md): Git hosting with pull requests, issues and a package registry.
- [Registry](../tools/registry.md): A private container registry inside the cluster, for the images Hatchyard builds from source.
- [ArgoCD](../tools/argocd.md): Deploys your applications to the cluster from Git.
- [Argo Rollouts](../tools/rollouts.md): Blue/green releases for your applications.

## Setup

Automatic: Hatchyard does the first-run setup.

- **Your code**: Install puts your code (your uploaded files, or a copy of your public Git repository) in a new repository in your Gitea, builds it with its own Dockerfile and deploys the first build. Every push after that is built, scanned and deployed.
- **Platform tools**: Gitea, Registry, ArgoCD, Argo Rollouts are installed first if the workspace does not have them yet.
- **PostgreSQL**: No first-run setup: it is ready when it starts.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It names the install and its repository, and becomes part of its address.
- **Port**: The port your server listens on. Leave it empty to use the first port your Dockerfile EXPOSEs, or 8080 without one. Hatchyard sets PORT to it.

## What it can access

Worked out from the template, not taken from the publisher's word.

- **Installs**: Your repository (repository): Your code and its Dockerfile, in your Gitea. It is yours: every push is built with your Dockerfile, scanned and deployed; PostgreSQL (database): This install's database, included in your workspace's backups; Your app (app): Built from your repository on your server and deployed by ArgoCD, only into this install's own space. It gets a public address.
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Internet-facing**: your code: built and deployed only into this workspace's own space, at the address the template names; PostgreSQL: no, only reachable inside the workspace.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Data it keeps**: your code: in its own repository in your Gitea; PostgreSQL: `/var/lib/postgresql/data`, 2 GB on small, 10 GB on medium, 50 GB on large (makes its own password, kept in the secret store).
- **AI tools**: 66 tools, listed with their inputs under Tools your AI gets. A key only reaches the ones its rights open.

## Security

Verified: reviewed by Hatch Work and shipped inside this Hatchyard release. It runs the image your own Dockerfile builds, scanned before every release, never as root.

- **PostgreSQL**: `docker.io/library/postgres:17.12`, pinned by digest `sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Your code**: every push is built in your workspace and scanned before it deploys; what the scan finds is shown with how to fix it, and you decide what blocks a deploy.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

66 tools: 30 read, 36 write.

Your AI reaches these through the workspace's AI gateway, at one MCP address. Each key gets only the rights you tick on Connect your AI, and every call is logged.

Least privilege: the key Hatchyard makes to set App from your Dockerfile, with a database up may only `argocd:deploy`, `argocd:read`, `gitea:read`, `gitea:write`, and it stops working within 2 hours. Each group below says whether that key holds its right.

### Gitea read (read)

Needs the right `gitea:read`. 19 tools. The template's own key holds this right.

#### `gitea.repo_get`

Get a repository

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_get",
    "arguments": {
      "owner": "<owner>",
      "repo": "<repo>"
    }
  }
}
```

#### `gitea.repo_search`

Search for repositories

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `archived` | boolean | optional | show only archived, non-archived or all repositories (defaults to all) |
| `exclusive` | boolean | optional | if \`uid\` is given, search only for repos that the user owns |
| `includeDesc` | boolean | optional | include search of keyword within repository description |
| `is_private` | boolean | optional | show only pubic, private or all repositories (defaults to all) |
| `limit` | integer | optional | page size of results |
| `mode` | string | optional | type of repository to search for. Supported values are "fork", "source", "mirror" and "collaborative" |
| `order` | string | optional | sort order, either "asc" (ascending) or "desc" (descending). Default is "asc", ignored if "sort" is not specified. |
| `page` | integer | optional | page number of results to return (1-based) |
| `priority_owner_id` | integer (int64) | optional | repo owner to prioritize in the results |
| `private` | boolean | optional | include private repositories this user has access to (defaults to true) |
| `q` | string | optional | keyword |
| `sort` | string | optional | sort repos by attribute. Supported values are "alpha", "created", "updated", "size", and "id". Default is "alpha" |
| `starredBy` | integer (int64) | optional | search only for repos that the user with the given id has starred |
| `team_id` | integer (int64) | optional | search only for repos that belong to the given team id |
| `template` | boolean | optional | include template repositories this user has access to (defaults to true) |
| `topic` | boolean | optional | Limit search to repositories with keyword as topic |
| `uid` | integer (int64) | optional | search only for repos that the user with the given id owns or contributes to |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_search",
    "arguments": {
      "archived": false,
      "exclusive": false,
      "includeDesc": false,
      "is_private": false,
      "limit": 1,
      "mode": "<mode>",
      "order": "<order>",
      "page": 1,
      "priority_owner_id": 1,
      "private": false,
      "q": "<q>",
      "sort": "<sort>",
      "starredBy": 1,
      "team_id": 1,
      "template": false,
      "topic": false,
      "uid": 1
    }
  }
}
```

#### `gitea.org_list_repos`

List an organization's repos

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `org` | string | required | name of the organization |
| `limit` | integer | optional | page size of results |
| `page` | integer | optional | page number of results to return (1-based) |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.org_list_repos",
    "arguments": {
      "org": "<org>",
      "limit": 1,
      "page": 1
    }
  }
}
```

#### `gitea.repo_list_branches`

List a repository's branches

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |
| `limit` | integer | optional | page size of results |
| `page` | integer | optional | page number of results to return (1-based) |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_list_branches",
    "arguments": {
      "owner": "<owner>",
      "repo": "<repo>",
      "limit": 1,
      "page": 1
    }
  }
}
```

#### `gitea.repo_get_contents`

Gets the metadata and contents (if a file) of an entry in a repository, or a list of entries if a dir

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `filepath` | string | required | path of the dir, file, symlink or submodule in the repo |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |
| `ref` | string | optional | The name of the commit/branch/tag. Default the repository’s default branch (usually master) |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_get_contents",
    "arguments": {
      "filepath": "<filepath>",
      "owner": "<owner>",
      "repo": "<repo>",
      "ref": "<ref>"
    }
  }
}
```

#### `gitea.repo_list_pull_requests`

List a repo's pull requests

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |
| `labels` | array of integer (int64) | optional | Label IDs |
| `limit` | integer | optional | page size of results |
| `milestone` | integer (int64) | optional | ID of the milestone |
| `page` | integer | optional | page number of results to return (1-based) |
| `sort` | one of oldest, recentupdate, leastupdate, mostcomment, leastcomment, priority | optional | Type of sort |
| `state` | one of closed, open, all | optional | State of pull request: open or closed (optional) |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_list_pull_requests",
    "arguments": {
      "owner": "<owner>",
      "repo": "<repo>",
      "labels": [1],
      "limit": 1,
      "milestone": 1,
      "page": 1,
      "sort": "oldest",
      "state": "closed"
    }
  }
}
```

#### `gitea.repo_get_pull_request`

Get a pull request

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `index` | integer (int64) | required | index of the pull request to get |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_get_pull_request",
    "arguments": {
      "index": 1,
      "owner": "<owner>",
      "repo": "<repo>"
    }
  }
}
```

#### `gitea.issue_list_issues`

List a repository's issues

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |
| `assigned_by` | string | optional | Only show items for which the given user is assigned |
| `before` | string (date-time) | optional | Only show items updated before the given time. This is a timestamp in RFC 3339 format |
| `created_by` | string | optional | Only show items which were created by the given user |
| `labels` | string | optional | comma separated list of labels. Fetch only issues that have any of this labels. Non existent labels are discarded |
| `limit` | integer | optional | page size of results |
| `mentioned_by` | string | optional | Only show items in which the given user was mentioned |
| `milestones` | string | optional | comma separated list of milestone names or ids. It uses names and fall back to ids. Fetch only issues that have any of this milestones. Non existent milestones are discarded |
| `page` | integer | optional | page number of results to return (1-based) |
| `q` | string | optional | search string |
| `since` | string (date-time) | optional | Only show items updated after the given time. This is a timestamp in RFC 3339 format |
| `state` | one of closed, open, all | optional | whether issue is open or closed |
| `type` | one of issues, pulls | optional | filter by type (issues / pulls) if set |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.issue_list_issues",
    "arguments": {
      "owner": "<owner>",
      "repo": "<repo>",
      "assigned_by": "<assigned_by>",
      "before": "<before>",
      "created_by": "<created_by>",
      "labels": "<labels>",
      "limit": 1,
      "mentioned_by": "<mentioned_by>",
      "milestones": "<milestones>",
      "page": 1,
      "q": "<q>",
      "since": "<since>",
      "state": "closed",
      "type": "issues"
    }
  }
}
```

#### `gitea.issue_get_issue`

Get an issue

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `index` | integer (int64) | required | index of the issue to get |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.issue_get_issue",
    "arguments": {
      "index": 1,
      "owner": "<owner>",
      "repo": "<repo>"
    }
  }
}
```

#### `gitea.repo_get_contents_list`

Gets the metadata of all the entries of the root dir

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |
| `ref` | string | optional | The name of the commit/branch/tag. Default the repository’s default branch (usually master) |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_get_contents_list",
    "arguments": {
      "owner": "<owner>",
      "repo": "<repo>",
      "ref": "<ref>"
    }
  }
}
```

#### `gitea.get_tree`

Gets the tree of a repository.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |
| `sha` | string | required | sha of the commit |
| `page` | integer | optional | page number; the 'truncated' field in the response will be true if there are still more items after this page, false if the last page |
| `per_page` | integer | optional | number of items per page |
| `recursive` | boolean | optional | show all directories and files |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.get_tree",
    "arguments": {
      "owner": "<owner>",
      "repo": "<repo>",
      "sha": "<sha>",
      "page": 1,
      "per_page": 1,
      "recursive": false
    }
  }
}
```

#### `gitea.repo_get_raw_file`

Get a file from a repository

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `filepath` | string | required | filepath of the file to get |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |
| `ref` | string | optional | The name of the commit/branch/tag. Default the repository’s default branch (usually master) |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_get_raw_file",
    "arguments": {
      "filepath": "<filepath>",
      "owner": "<owner>",
      "repo": "<repo>",
      "ref": "<ref>"
    }
  }
}
```

#### `gitea.repo_get_all_commits`

Get a list of all commits from a repository

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |
| `files` | boolean | optional | include a list of affected files for every commit (disable for speedup, default 'true') |
| `limit` | integer | optional | page size of results (ignored if used with 'path') |
| `not` | string | optional | commits that match the given specifier will not be listed. |
| `page` | integer | optional | page number of results to return (1-based) |
| `path` | string | optional | filepath of a file/dir |
| `sha` | string | optional | SHA or branch to start listing commits from (usually 'master') |
| `stat` | boolean | optional | include diff stats for every commit (disable for speedup, default 'true') |
| `verification` | boolean | optional | include verification for every commit (disable for speedup, default 'true') |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_get_all_commits",
    "arguments": {
      "owner": "<owner>",
      "repo": "<repo>",
      "files": false,
      "limit": 1,
      "not": "<not>",
      "page": 1,
      "path": "<path>",
      "sha": "<sha>",
      "stat": false,
      "verification": false
    }
  }
}
```

#### `gitea.repo_get_single_commit`

Get a single commit from a repository

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |
| `sha` | string | required | a git ref or commit sha |
| `files` | boolean | optional | include a list of affected files for every commit (disable for speedup, default 'true') |
| `stat` | boolean | optional | include diff stats for every commit (disable for speedup, default 'true') |
| `verification` | boolean | optional | include verification for every commit (disable for speedup, default 'true') |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_get_single_commit",
    "arguments": {
      "owner": "<owner>",
      "repo": "<repo>",
      "sha": "<sha>",
      "files": false,
      "stat": false,
      "verification": false
    }
  }
}
```

#### `gitea.repo_get_branch`

Retrieve a specific branch from a repository, including its effective branch protection

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `branch` | string | required | branch to get |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_get_branch",
    "arguments": {
      "branch": "<branch>",
      "owner": "<owner>",
      "repo": "<repo>"
    }
  }
}
```

#### `gitea.list_forks`

List a repository's forks

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |
| `limit` | integer | optional | page size of results |
| `page` | integer | optional | page number of results to return (1-based) |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.list_forks",
    "arguments": {
      "owner": "<owner>",
      "repo": "<repo>",
      "limit": 1,
      "page": 1
    }
  }
}
```

#### `gitea.repo_get_pull_request_files`

Get changed files for a pull request

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `index` | integer (int64) | required | index of the pull request to get |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |
| `limit` | integer | optional | page size of results |
| `page` | integer | optional | page number of results to return (1-based) |
| `skip-to` | string | optional | skip to given file |
| `whitespace` | one of ignore-all, ignore-change, ignore-eol, show-all | optional | whitespace behavior |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_get_pull_request_files",
    "arguments": {
      "index": 1,
      "owner": "<owner>",
      "repo": "<repo>",
      "limit": 1,
      "page": 1,
      "skip-to": "<skip-to>",
      "whitespace": "ignore-all"
    }
  }
}
```

#### `gitea.repo_list_pull_reviews`

List all reviews for a pull request

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `index` | integer (int64) | required | index of the pull request |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |
| `limit` | integer | optional | page size of results |
| `page` | integer | optional | page number of results to return (1-based) |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_list_pull_reviews",
    "arguments": {
      "index": 1,
      "owner": "<owner>",
      "repo": "<repo>",
      "limit": 1,
      "page": 1
    }
  }
}
```

#### `gitea.repo_get_combined_status_by_ref`

Get a commit's combined status, by branch/tag/commit reference

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `owner` | string | required | owner of the repo |
| `ref` | string | required | name of branch/tag/commit |
| `repo` | string | required | name of the repo |
| `limit` | integer | optional | page size of results |
| `page` | integer | optional | page number of results to return (1-based) |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_get_combined_status_by_ref",
    "arguments": {
      "owner": "<owner>",
      "ref": "<ref>",
      "repo": "<repo>",
      "limit": 1,
      "page": 1
    }
  }
}
```

### Gitea propose (write)

Propose changes (on a branch; cannot change the main branch).

Needs the right `gitea:propose`. 7 tools. The template's own key holds this right.

#### `gitea.repo_create_branch`

Create a branch

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |
| `body` | object | optional | CreateBranchRepoOption options when creating a branch in a repository |
| `body.new_branch_name` | string | required | Name of the branch to create |
| `body.old_branch_name` | string | optional | Deprecated: true Name of the old branch to create from |
| `body.old_ref_name` | string | optional | Name of the old branch/tag/commit to create from |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_create_branch",
    "arguments": {
      "owner": "<owner>",
      "repo": "<repo>",
      "body": {
        "new_branch_name": "<new_branch_name>",
        "old_branch_name": "<old_branch_name>",
        "old_ref_name": "<old_ref_name>"
      }
    }
  }
}
```

#### `gitea.repo_change_files`

Modify multiple files in a repository

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `body` | object | required | ChangeFilesOptions options for creating, updating or deleting multiple files Note: \`author\` and \`committer\` are optional (if only one is given, it will be used for the other, otherwise the authenticated user will be used) |
| `body.files` | array of object | required | list of file operations |
| `body.author` | object | optional | Identity for a person's identity like an author or committer |
| `body.branch` | string | optional | branch (optional) to base this file from. if not given, the default branch is used |
| `body.committer` | object | optional | Identity for a person's identity like an author or committer |
| `body.dates` | object | optional | CommitDateOptions store dates for GIT\_AUTHOR\_DATE and GIT\_COMMITTER\_DATE |
| `body.message` | string | optional | message (optional) for the commit of this file. if not supplied, a default message will be used |
| `body.new_branch` | string | optional | new\_branch (optional) will make a new branch from \`branch\` before creating the file |
| `body.signoff` | boolean | optional | Add a Signed-off-by trailer by the committer at the end of the commit log message. |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_change_files",
    "arguments": {
      "body": {
        "files": [{}],
        "author": {
          "email": "<email>",
          "name": "<name>"
        },
        "branch": "<branch>",
        "committer": {
          "email": "<email>",
          "name": "<name>"
        },
        "dates": {
          "author": "<author>",
          "committer": "<committer>"
        },
        "message": "<message>",
        "new_branch": "<new_branch>",
        "signoff": false
      },
      "owner": "<owner>",
      "repo": "<repo>"
    }
  }
}
```

#### `gitea.repo_create_file`

Create a file in a repository

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `body` | object | required | CreateFileOptions options for creating files Note: \`author\` and \`committer\` are optional (if only one is given, it will be used for the other, otherwise the authenticated user will be used) |
| `body.content` | string | required | content must be base64 encoded |
| `body.author` | object | optional | Identity for a person's identity like an author or committer |
| `body.branch` | string | optional | branch (optional) to base this file from. if not given, the default branch is used |
| `body.committer` | object | optional | Identity for a person's identity like an author or committer |
| `body.dates` | object | optional | CommitDateOptions store dates for GIT\_AUTHOR\_DATE and GIT\_COMMITTER\_DATE |
| `body.message` | string | optional | message (optional) for the commit of this file. if not supplied, a default message will be used |
| `body.new_branch` | string | optional | new\_branch (optional) will make a new branch from \`branch\` before creating the file |
| `body.signoff` | boolean | optional | Add a Signed-off-by trailer by the committer at the end of the commit log message. |
| `filepath` | string | required | path of the file to create |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_create_file",
    "arguments": {
      "body": {
        "content": "<content>",
        "author": {
          "email": "<email>",
          "name": "<name>"
        },
        "branch": "<branch>",
        "committer": {
          "email": "<email>",
          "name": "<name>"
        },
        "dates": {
          "author": "<author>",
          "committer": "<committer>"
        },
        "message": "<message>",
        "new_branch": "<new_branch>",
        "signoff": false
      },
      "filepath": "<filepath>",
      "owner": "<owner>",
      "repo": "<repo>"
    }
  }
}
```

#### `gitea.repo_update_file`

Update a file in a repository

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `body` | object | required | UpdateFileOptions options for updating files Note: \`author\` and \`committer\` are optional (if only one is given, it will be used for the other, otherwise the authenticated user will be used) |
| `body.content` | string | required | content must be base64 encoded |
| `body.sha` | string | required | sha is the SHA for the file that already exists |
| `body.author` | object | optional | Identity for a person's identity like an author or committer |
| `body.branch` | string | optional | branch (optional) to base this file from. if not given, the default branch is used |
| `body.committer` | object | optional | Identity for a person's identity like an author or committer |
| `body.dates` | object | optional | CommitDateOptions store dates for GIT\_AUTHOR\_DATE and GIT\_COMMITTER\_DATE |
| `body.from_path` | string | optional | from\_path (optional) is the path of the original file which will be moved/renamed to the path in the URL |
| `body.message` | string | optional | message (optional) for the commit of this file. if not supplied, a default message will be used |
| `body.new_branch` | string | optional | new\_branch (optional) will make a new branch from \`branch\` before creating the file |
| `body.signoff` | boolean | optional | Add a Signed-off-by trailer by the committer at the end of the commit log message. |
| `filepath` | string | required | path of the file to update |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_update_file",
    "arguments": {
      "body": {
        "content": "<content>",
        "sha": "<sha>",
        "author": {
          "email": "<email>",
          "name": "<name>"
        },
        "branch": "<branch>",
        "committer": {
          "email": "<email>",
          "name": "<name>"
        },
        "dates": {
          "author": "<author>",
          "committer": "<committer>"
        },
        "from_path": "<from_path>",
        "message": "<message>",
        "new_branch": "<new_branch>",
        "signoff": false
      },
      "filepath": "<filepath>",
      "owner": "<owner>",
      "repo": "<repo>"
    }
  }
}
```

#### `gitea.repo_create_pull_request`

Create a pull request

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |
| `body` | object | optional | CreatePullRequestOption options when creating a pull request |
| `body.assignee` | string | optional |  |
| `body.assignees` | array of string | optional |  |
| `body.base` | string | optional |  |
| `body.body` | string | optional |  |
| `body.due_date` | string (date-time) | optional |  |
| `body.head` | string | optional |  |
| `body.labels` | array of integer (int64) | optional |  |
| `body.milestone` | integer (int64) | optional |  |
| `body.title` | string | optional |  |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_create_pull_request",
    "arguments": {
      "owner": "<owner>",
      "repo": "<repo>",
      "body": {
        "assignee": "<assignee>",
        "assignees": ["<assignees>"],
        "base": "<base>",
        "body": "<body>",
        "due_date": "<due_date>",
        "head": "<head>",
        "labels": [1],
        "milestone": 1,
        "title": "<title>"
      }
    }
  }
}
```

#### `gitea.issue_create_comment`

Add a comment to an issue

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `index` | integer (int64) | required | index of the issue |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |
| `body` | object | optional | CreateIssueCommentOption options for creating a comment on an issue |
| `body.body` | string | required |  |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.issue_create_comment",
    "arguments": {
      "index": 1,
      "owner": "<owner>",
      "repo": "<repo>",
      "body": {
        "body": "<body>"
      }
    }
  }
}
```

#### `gitea.repo_delete_branch`

Delete a specific branch from a repository

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `branch` | string | required | branch to delete |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_delete_branch",
    "arguments": {
      "branch": "<branch>",
      "owner": "<owner>",
      "repo": "<repo>"
    }
  }
}
```

### Gitea write (write)

Needs the right `gitea:write`. 7 tools. The template's own key holds this right.

#### `gitea.create_org_repo`

Create a repository in an organization

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `org` | string | required | name of organization |
| `body` | object | optional | CreateRepoOption options when creating repository |
| `body.name` | string | required | Name of the repository to create |
| `body.auto_init` | boolean | optional | Whether the repository should be auto-initialized? |
| `body.default_branch` | string | optional | DefaultBranch of the repository (used when initializes and in template) |
| `body.description` | string | optional | Description of the repository to create |
| `body.gitignores` | string | optional | Gitignores to use |
| `body.issue_labels` | string | optional | Label-Set to use |
| `body.license` | string | optional | License to use |
| `body.object_format_name` | one of sha1, sha256 | optional | ObjectFormatName of the underlying git repository |
| `body.private` | boolean | optional | Whether the repository is private |
| `body.readme` | string | optional | Readme of the repository to create |
| `body.template` | boolean | optional | Whether the repository is template |
| `body.trust_model` | one of default, collaborator, committer, collaboratorcommitter | optional | TrustModel of the repository |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.create_org_repo",
    "arguments": {
      "org": "<org>",
      "body": {
        "name": "<name>",
        "auto_init": false,
        "default_branch": "<default_branch>",
        "description": "<description>",
        "gitignores": "<gitignores>",
        "issue_labels": "<issue_labels>",
        "license": "<license>",
        "object_format_name": "sha1",
        "private": false,
        "readme": "<readme>",
        "template": false,
        "trust_model": "default"
      }
    }
  }
}
```

#### `gitea.create_current_user_repo`

Create a repository

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `body` | object | optional | CreateRepoOption options when creating repository |
| `body.name` | string | required | Name of the repository to create |
| `body.auto_init` | boolean | optional | Whether the repository should be auto-initialized? |
| `body.default_branch` | string | optional | DefaultBranch of the repository (used when initializes and in template) |
| `body.description` | string | optional | Description of the repository to create |
| `body.gitignores` | string | optional | Gitignores to use |
| `body.issue_labels` | string | optional | Label-Set to use |
| `body.license` | string | optional | License to use |
| `body.object_format_name` | one of sha1, sha256 | optional | ObjectFormatName of the underlying git repository |
| `body.private` | boolean | optional | Whether the repository is private |
| `body.readme` | string | optional | Readme of the repository to create |
| `body.template` | boolean | optional | Whether the repository is template |
| `body.trust_model` | one of default, collaborator, committer, collaboratorcommitter | optional | TrustModel of the repository |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.create_current_user_repo",
    "arguments": {
      "body": {
        "name": "<name>",
        "auto_init": false,
        "default_branch": "<default_branch>",
        "description": "<description>",
        "gitignores": "<gitignores>",
        "issue_labels": "<issue_labels>",
        "license": "<license>",
        "object_format_name": "sha1",
        "private": false,
        "readme": "<readme>",
        "template": false,
        "trust_model": "default"
      }
    }
  }
}
```

#### `gitea.issue_create_issue`

Create an issue. If using deadline only the date will be taken into account, and time of day ignored.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |
| `body` | object | optional | CreateIssueOption options to create one issue |
| `body.title` | string | required |  |
| `body.assignee` | string | optional | deprecated |
| `body.assignees` | array of string | optional |  |
| `body.body` | string | optional |  |
| `body.closed` | boolean | optional |  |
| `body.due_date` | string (date-time) | optional |  |
| `body.labels` | array of integer (int64) | optional | list of label ids |
| `body.milestone` | integer (int64) | optional | milestone id |
| `body.ref` | string | optional |  |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.issue_create_issue",
    "arguments": {
      "owner": "<owner>",
      "repo": "<repo>",
      "body": {
        "title": "<title>",
        "assignee": "<assignee>",
        "assignees": ["<assignees>"],
        "body": "<body>",
        "closed": false,
        "due_date": "<due_date>",
        "labels": [1],
        "milestone": 1,
        "ref": "<ref>"
      }
    }
  }
}
```

#### `gitea.repo_delete_file`

Delete a file in a repository

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `body` | object | required | DeleteFileOptions options for deleting files (used for other File structs below) Note: \`author\` and \`committer\` are optional (if only one is given, it will be used for the other, otherwise the authenticated user will be used) |
| `body.sha` | string | required | sha is the SHA for the file that already exists |
| `body.author` | object | optional | Identity for a person's identity like an author or committer |
| `body.branch` | string | optional | branch (optional) to base this file from. if not given, the default branch is used |
| `body.committer` | object | optional | Identity for a person's identity like an author or committer |
| `body.dates` | object | optional | CommitDateOptions store dates for GIT\_AUTHOR\_DATE and GIT\_COMMITTER\_DATE |
| `body.message` | string | optional | message (optional) for the commit of this file. if not supplied, a default message will be used |
| `body.new_branch` | string | optional | new\_branch (optional) will make a new branch from \`branch\` before creating the file |
| `body.signoff` | boolean | optional | Add a Signed-off-by trailer by the committer at the end of the commit log message. |
| `filepath` | string | required | path of the file to delete |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_delete_file",
    "arguments": {
      "body": {
        "sha": "<sha>",
        "author": {
          "email": "<email>",
          "name": "<name>"
        },
        "branch": "<branch>",
        "committer": {
          "email": "<email>",
          "name": "<name>"
        },
        "dates": {
          "author": "<author>",
          "committer": "<committer>"
        },
        "message": "<message>",
        "new_branch": "<new_branch>",
        "signoff": false
      },
      "filepath": "<filepath>",
      "owner": "<owner>",
      "repo": "<repo>"
    }
  }
}
```

#### `gitea.create_fork`

Fork a repository

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `owner` | string | required | owner of the repo to fork |
| `repo` | string | required | name of the repo to fork |
| `body` | object | optional | CreateForkOption options for creating a fork |
| `body.name` | string | optional | name of the forked repository |
| `body.organization` | string | optional | organization name, if forking into an organization |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.create_fork",
    "arguments": {
      "owner": "<owner>",
      "repo": "<repo>",
      "body": {
        "name": "<name>",
        "organization": "<organization>"
      }
    }
  }
}
```

#### `gitea.repo_create_pull_review`

Create a review to an pull request

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `body` | object | required | CreatePullReviewOptions are options to create a pull review |
| `body.body` | string | optional |  |
| `body.comments` | array of object | optional |  |
| `body.commit_id` | string | optional |  |
| `body.event` | string | optional | ReviewStateType review state type |
| `index` | integer (int64) | required | index of the pull request |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_create_pull_review",
    "arguments": {
      "body": {
        "body": "<body>",
        "comments": [{}],
        "commit_id": "<commit_id>",
        "event": "<event>"
      },
      "index": 1,
      "owner": "<owner>",
      "repo": "<repo>"
    }
  }
}
```

#### `gitea.repo_migrate`

Migrate a remote git repository

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `body` | object | optional | MigrateRepoOptions options for migrating repository's this is used to interact with api v1 |
| `body.clone_addr` | string | required |  |
| `body.repo_name` | string | required |  |
| `body.auth_password` | string | optional |  |
| `body.auth_token` | string | optional |  |
| `body.auth_username` | string | optional |  |
| `body.description` | string | optional |  |
| `body.issues` | boolean | optional |  |
| `body.labels` | boolean | optional |  |
| `body.lfs` | boolean | optional |  |
| `body.lfs_endpoint` | string | optional |  |
| `body.milestones` | boolean | optional |  |
| `body.mirror` | boolean | optional |  |
| `body.mirror_interval` | string | optional |  |
| `body.private` | boolean | optional |  |
| `body.pull_requests` | boolean | optional |  |
| `body.releases` | boolean | optional |  |
| `body.repo_owner` | string | optional | Name of User or Organisation who will own Repo after migration |
| `body.service` | one of git, github, gitea, gitlab, gogs, onedev, gitbucket, codebase | optional |  |
| `body.uid` | integer (int64) | optional | deprecated (only for backwards compatibility) |
| `body.wiki` | boolean | optional |  |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_migrate",
    "arguments": {
      "body": {
        "clone_addr": "<clone_addr>",
        "repo_name": "<repo_name>",
        "auth_password": "<auth_password>",
        "auth_token": "<auth_token>",
        "auth_username": "<auth_username>",
        "description": "<description>",
        "issues": false,
        "labels": false,
        "lfs": false,
        "lfs_endpoint": "<lfs_endpoint>",
        "milestones": false,
        "mirror": false,
        "mirror_interval": "<mirror_interval>",
        "private": false,
        "pull_requests": false,
        "releases": false,
        "repo_owner": "<repo_owner>",
        "service": "git",
        "uid": 1,
        "wiki": false
      }
    }
  }
}
```

### Gitea merge (write)

Merge changes into the main branch.

Needs the right `gitea:merge`. 2 tools. The template's own key holds this right.

#### `gitea.repo_merge_pull_request`

Merge a pull request

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `index` | integer (int64) | required | index of the pull request to merge |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |
| `body` | object | optional | MergePullRequestForm form for merging Pull Request |
| `body.Do` | one of merge, rebase, rebase-merge, squash, fast-forward-only, manually-merged | required |  |
| `body.MergeCommitID` | string | optional |  |
| `body.MergeMessageField` | string | optional |  |
| `body.MergeTitleField` | string | optional |  |
| `body.delete_branch_after_merge` | boolean | optional |  |
| `body.force_merge` | boolean | optional |  |
| `body.head_commit_id` | string | optional |  |
| `body.merge_when_checks_succeed` | boolean | optional |  |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_merge_pull_request",
    "arguments": {
      "index": 1,
      "owner": "<owner>",
      "repo": "<repo>",
      "body": {
        "Do": "merge",
        "MergeCommitID": "<MergeCommitID>",
        "MergeMessageField": "<MergeMessageField>",
        "MergeTitleField": "<MergeTitleField>",
        "delete_branch_after_merge": false,
        "force_merge": false,
        "head_commit_id": "<head_commit_id>",
        "merge_when_checks_succeed": false
      }
    }
  }
}
```

#### `gitea.repo_edit_pull_request`

Update a pull request. If using deadline only the date will be taken into account, and time of day ignored.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `index` | integer (int64) | required | index of the pull request to edit |
| `owner` | string | required | owner of the repo |
| `repo` | string | required | name of the repo |
| `body` | object | optional | EditPullRequestOption options when modify pull request |
| `body.allow_maintainer_edit` | boolean | optional |  |
| `body.assignee` | string | optional |  |
| `body.assignees` | array of string | optional |  |
| `body.base` | string | optional |  |
| `body.body` | string | optional |  |
| `body.due_date` | string (date-time) | optional |  |
| `body.labels` | array of integer (int64) | optional |  |
| `body.milestone` | integer (int64) | optional |  |
| `body.state` | string | optional |  |
| `body.title` | string | optional |  |
| `body.unset_due_date` | boolean | optional |  |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_edit_pull_request",
    "arguments": {
      "index": 1,
      "owner": "<owner>",
      "repo": "<repo>",
      "body": {
        "allow_maintainer_edit": false,
        "assignee": "<assignee>",
        "assignees": ["<assignees>"],
        "base": "<base>",
        "body": "<body>",
        "due_date": "<due_date>",
        "labels": [1],
        "milestone": 1,
        "state": "<state>",
        "title": "<title>",
        "unset_due_date": false
      }
    }
  }
}
```

### Gitea admin (write)

Needs the right `gitea:admin`. 3 tools. The template's own key does not hold this right.

#### `gitea.org_create`

Create an organization

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `body` | object | required | CreateOrgOption options for creating an organization |
| `body.username` | string | required |  |
| `body.description` | string | optional |  |
| `body.email` | string | optional |  |
| `body.full_name` | string | optional |  |
| `body.location` | string | optional |  |
| `body.repo_admin_change_team_access` | boolean | optional |  |
| `body.visibility` | one of public, limited, private | optional | possible values are \`public\` (default), \`limited\` or \`private\` |
| `body.website` | string | optional |  |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.org_create",
    "arguments": {
      "body": {
        "username": "<username>",
        "description": "<description>",
        "email": "<email>",
        "full_name": "<full_name>",
        "location": "<location>",
        "repo_admin_change_team_access": false,
        "visibility": "public",
        "website": "<website>"
      }
    }
  }
}
```

#### `gitea.admin_create_user`

Create a user

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `body` | object | optional | CreateUserOption create user options |
| `body.email` | string (email) | required |  |
| `body.username` | string | required |  |
| `body.created_at` | string (date-time) | optional | For explicitly setting the user creation timestamp. Useful when users are migrated from other systems. When omitted, the user's creation timestamp will be set to "now". |
| `body.full_name` | string | optional |  |
| `body.login_name` | string | optional |  |
| `body.must_change_password` | boolean | optional |  |
| `body.password` | string | optional |  |
| `body.restricted` | boolean | optional |  |
| `body.send_notify` | boolean | optional |  |
| `body.source_id` | integer (int64) | optional |  |
| `body.visibility` | string | optional |  |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.admin_create_user",
    "arguments": {
      "body": {
        "email": "<email>",
        "username": "<username>",
        "created_at": "<created_at>",
        "full_name": "<full_name>",
        "login_name": "<login_name>",
        "must_change_password": false,
        "password": "<password>",
        "restricted": false,
        "send_notify": false,
        "source_id": 1,
        "visibility": "<visibility>"
      }
    }
  }
}
```

#### `gitea.repo_delete`

Delete a repository

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `owner` | string | required | owner of the repo to delete |
| `repo` | string | required | name of the repo to delete |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "gitea.repo_delete",
    "arguments": {
      "owner": "<owner>",
      "repo": "<repo>"
    }
  }
}
```

### Builds read (read)

Needs the right `builds:read`. 3 tools. The template's own key does not hold this right.

#### `builds.list`

Recent builds, newest first, of one repository or of all: state (queued, running, succeeded, failed, cancelled), commit, image, application and what happened.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `limit` | integer | optional | How many, at most 100 (default 20) |
| `repo` | string | optional | org/repo on the Gitea; leave out for every repository |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "builds.list",
    "arguments": {
      "limit": 1,
      "repo": "<repo>"
    }
  }
}
```

#### `builds.get`

One build: its state, phase, image digest, application, what happened, and the last 50 lines of its log.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `id` | integer | required | The build's id, from builds.start or builds.list |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "builds.get",
    "arguments": {
      "id": 1
    }
  }
}
```

#### `builds.log`

The log of one build: the clone, kaniko and trivy output (the end of it, at most 256 KiB), with its tokens taken out.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `id` | integer | required | The build's id, from builds.start or builds.list |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "builds.log",
    "arguments": {
      "id": 1
    }
  }
}
```

### Builds build (write)

Needs the right `builds:build`. 3 tools. The template's own key does not hold this right.

#### `builds.start`

Build a commit of a repository on the Gitea by hand: build the image, push it and scan it. It goes live through the commit's change (opened as you, or the one already open for the commit), which puts it on the repository's ArgoCD application (named &lt;org&gt;-&lt;repo&gt;, with dots and underscores written --d- and --u-). Changes wait for approval by an admin or an approver, unless you act as an admin; approved changes go live in the team's change windows, never during a freeze. Returns the build's id for builds.wait and the change's number.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `repo` | string | required | org/repo on the Gitea |
| `commit` | string | optional | The commit, 40 hex characters; default the head of the default branch |
| `component` | string | optional | One component of .hatchyard/pipeline.yaml; default all of them |
| `context` | string | optional | The build context, a relative directory (default .hatchyard/pipeline.yaml, or the root) |
| `dockerfile` | string | optional | The Dockerfile, a relative path in the repository (default .hatchyard/pipeline.yaml, or Dockerfile) |
| `ref` | string | optional | refs/heads/&lt;branch&gt;, for the record; default the default branch |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "builds.start",
    "arguments": {
      "repo": "<repo>",
      "commit": "<commit>",
      "component": "<component>",
      "context": "<context>",
      "dockerfile": "<dockerfile>",
      "ref": "<ref>"
    }
  }
}
```

#### `builds.wait`

Wait up to timeout\_seconds (default 50, at most 300) for a build and return its result, digest, application and last 50 log lines, or state running, in which case call it again with the same id. A Jenkins build (a negative id, from builds.list or apps.get) is waited for the same way.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `id` | integer | required | The build's id; negative for a Jenkins build |
| `timeout_seconds` | integer | optional | Seconds to wait in this call, default 50, at most 300 |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "builds.wait",
    "arguments": {
      "id": 1,
      "timeout_seconds": 1
    }
  }
}
```

#### `builds.cancel`

Cancel a build: a queued one at once, a running one within seconds (its Job is deleted). A build that has ended is left as it is.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `id` | integer | required | The build's id, from builds.start or builds.list |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "builds.cancel",
    "arguments": {
      "id": 1
    }
  }
}
```

### ArgoCD read (read)

Needs the right `argocd:read`. 3 tools. The template's own key holds this right.

#### `argocd.app_list`

List the applications ArgoCD manages with their sync and health state.

No inputs.

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_list",
    "arguments": {}
  }
}
```

#### `argocd.app_get`

One application in detail: where it deploys from, where to, and whether what runs matches the repository.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The application name |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_get",
    "arguments": {
      "name": "<name>"
    }
  }
}
```

#### `argocd.app_history`

List an application's past deployments newest first with their ids, revisions and dates, and whether auto-sync is on.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The application name |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_history",
    "arguments": {
      "name": "<name>"
    }
  }
}
```

### ArgoCD deploy (write)

Needs the right `argocd:deploy`. 7 tools. The template's own key holds this right.

#### `argocd.app_create`

Create an application that runs one commit of a Git repository's manifests (plain YAML or kustomize), with its images by digest, in a namespace of a project whose destinations already allow it (never the default project), with automatic sync on and pruning off. Only the change queue creates applications: an AI's call is refused. Ask for a change instead (changes.request); it goes live once approved.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | A short name, lower-case letters, digits and dashes |
| `namespace` | string | required | The namespace to deploy into; the project must allow it |
| `path` | string | required | The folder inside the repository, for example deploy |
| `project` | string | required | The ArgoCD project that limits what the application may deploy. It must exist already, may not be the default project, and its destinations must already cover the namespace |
| `repo_url` | string | required | The https Git URL of the repository with the manifests |
| `revision` | string | required | The full 40-character commit to run; never a branch |
| `change` | integer | optional | The change that puts it live |
| `images` | array of string | optional | The images it runs, each name@sha256:digest |
| `source_repo` | string | optional | The Gitea repository whose pushes the build pipeline (the build queue, or Jenkins where installed) deploys to this application, as org/repo. The pipeline only updates an application marked with exactly its own repository and named &lt;org&gt;-&lt;repo&gt; (&lt;org&gt;-&lt;repo&gt;-&lt;component&gt; for a component), dots and underscores written as dashes. Leave it out for an application the pipeline must never touch. |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_create",
    "arguments": {
      "name": "<name>",
      "namespace": "<namespace>",
      "path": "<path>",
      "project": "<project>",
      "repo_url": "<repo_url>",
      "revision": "<revision>",
      "change": 1,
      "images": ["<images>"],
      "source_repo": "<source_repo>"
    }
  }
}
```

#### `argocd.app_sync`

Tell ArgoCD to apply the repository's current state to the cluster now.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The application name |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_sync",
    "arguments": {
      "name": "<name>"
    }
  }
}
```

#### `argocd.deploy_and_wait`

Sync an application that exists and wait until it is healthy, up to timeout\_seconds (default 50, at most 600); if the state is in progress, call it again with the same arguments. It never creates an application: make one first with app\_create.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The application name |
| `timeout_seconds` | integer | optional | Seconds to wait in this call, default 50, at most 600 |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.deploy_and_wait",
    "arguments": {
      "name": "<name>",
      "timeout_seconds": 1
    }
  }
}
```

#### `argocd.app_rollback`

Only the change queue rolls back: an AI's call is refused; ask for a rollback change instead (changes.request, kind rollback). Redeploy an earlier deployment by its id from app\_history; this switches auto-sync off for the application, which the result says. For an application with a blue/green Rollout this is the switch back: the old version starts beside the live one and takes traffic once it is ready (within the Rollout's scale-down delay, 30 seconds for Hatchyard's own, it is still running and takes traffic at once).

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `id` | integer | required | The deployment id from app\_history |
| `name` | string | required | The application name |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_rollback",
    "arguments": {
      "id": 1,
      "name": "<name>"
    }
  }
}
```

#### `argocd.app_autosync`

Turn an application's automatic sync on or off; with it on, ArgoCD applies every new commit by itself.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `enabled` | boolean | required | true to turn auto-sync on, false to turn it off |
| `name` | string | required | The application name |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_autosync",
    "arguments": {
      "enabled": false,
      "name": "<name>"
    }
  }
}
```

#### `argocd.app_promote`

Promote now: for an application that uses a blue/green Rollout, switch traffic to the new version without waiting for its automatic promotion (ArgoCD's promote-full action on the Rollout).

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The application name |
| `rollout` | string | optional | The Rollout's name, only needed when the application has more than one |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_promote",
    "arguments": {
      "name": "<name>",
      "rollout": "<rollout>"
    }
  }
}
```

#### `argocd.app_abort`

Abort a rollout that is in progress: traffic stays on the version that was live and the new version is scaled down. It does nothing once the new version is live; use app\_history and app\_rollback to go back after that.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The application name |
| `rollout` | string | optional | The Rollout's name, only needed when the application has more than one |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_abort",
    "arguments": {
      "name": "<name>",
      "rollout": "<rollout>"
    }
  }
}
```

### ArgoCD admin (write)

Needs the right `argocd:admin`. 1 tool. The template's own key does not hold this right.

#### `argocd.app_delete`

Remove an application from ArgoCD. What it deployed stays in the cluster unless cascade is asked for; with cascade, the application is gone only once what it ran has stopped.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The application name |
| `cascade` | boolean | optional | Also delete what it deployed (default false) |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_delete",
    "arguments": {
      "name": "<name>",
      "cascade": false
    }
  }
}
```

### Apps read (read)

Needs the right `apps:read`. 5 tools. The template's own key does not hold this right.

#### `apps.list`

List the apps on this stack: name, recipe, version, size, state and addresses. A removed app whose data is kept is listed with data\_kept: its data stays until it is removed again with purge. One removed with its data is not listed.

No inputs.

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.list",
    "arguments": {}
  }
}
```

#### `apps.get`

One app's state, addresses, recipe, size and settings, and which credentials are bound (never their values). For a site built from its own code (a template install), build is the newest build of its repository: state (queued, running, succeeded, failed, cancelled), commit, and for a failed one the end of its log in log\_tail; next says what to do. Check it after sites.upload or a push. An install whose setup stopped has state needs-setup: message says why, in words to show the person, and next what you do about it.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The app's name |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.get",
    "arguments": {
      "name": "<name>"
    }
  }
}
```

#### `apps.allow_from`

Read or set who can reach an app's addresses: anyone, only the networks listed (a client's office, for example), or only through the team's private network (private\_network, which needs the network on with a connector or VPN device: network.status). With only name it reads the setting. With mode it sets it: networks with allow\_from replaces the list, networks alone keeps it, and an empty allow\_from means nobody yet. The app is deployed again to apply it, so a stopped app must be started first. Ranges wider than /8 (IPv4) or /16 (IPv6) are refused; only a team admin's key or token may change it. Anyone else gets a plain 403 page, and a sleeping app is not woken for them. Every change is kept in the app's history.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The app's name |
| `allow_from` | array of object | optional | With mode networks: the networks that may reach the app, replacing the list. A network is an address (203.0.113.10) or a range (203.0.113.0/24, 2001:db8::/48), with a label such as Head office. |
| `mode` | one of anyone, networks, private\_network | optional | Leave out to read who can reach the app. anyone: every network. networks: only the networks in allow\_from; with none listed, nobody can reach it. private\_network: only through the team's private network (its office connectors and people's VPN devices, network.status), with no allow\_from. |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.allow_from",
    "arguments": {
      "name": "<name>",
      "allow_from": [{
        "cidr": "<cidr>",
        "label": "<label>"
      }],
      "mode": "anyone"
    }
  }
}
```

#### `apps.access`

Read or set who can open an app: anyone with its address, or only your team's members after they sign in with Hatchyard, either everyone on the team (member\_scope team) or only the people listed by email (member\_scope listed). Team admins can always open it. With only name it reads the setting. member\_scope and members change who on the team and apply at once; changing access deploys the app again, so a stopped app must be started first. The parts an app must keep open (webhooks, a tracking script, public forms) stay open. Only a team admin's key or token may change it, and every change is kept in the app's history.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The app's name |
| `access` | one of anyone, members | optional | Leave out to read who can open the app. anyone: anyone with its address. members: only your team's members, after they sign in with Hatchyard. |
| `member_scope` | one of team, listed | optional | With members access: team lets everyone on the team in; listed lets in only the people in members (with nobody listed, only team admins). Left out, it stays as it is; a private app starts with team. |
| `members` | array of string | optional | The email addresses of the team members who may open it when member\_scope is listed, replacing the list. Team admins can always open it. Not with members\_add or members\_remove. |
| `members_add` | array of string | optional | Email addresses to add to the list, as it is when saved. |
| `members_remove` | array of string | optional | Email addresses to take off the list, as it is when saved. With member\_scope listed, taking off the last person leaves team admins only. |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.access",
    "arguments": {
      "name": "<name>",
      "access": "anyone",
      "member_scope": "team",
      "members": ["<members>"],
      "members_add": ["<members_add>"],
      "members_remove": ["<members_remove>"]
    }
  }
}
```

#### `apps.incidents`

The times an app's public address was not answering, newest first: when each started and ended (no ended\_at: still open), why (cause: not\_found, server\_error, client\_error, timeout, tls, dns, refused or no\_deploy), a sentence saying what was seen, the last HTTP status and how many checks failed. Hatchyard checks each running app's address every minute; three failed checks in a row open an incident and two good ones end it. Ended incidents are kept 90 days.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `app` | string | optional | The app's name; leave out for every app |
| `open_only` | boolean | optional | Only the incidents still open: the address is not answering now |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.incidents",
    "arguments": {
      "app": "<app>",
      "open_only": false
    }
  }
}
```

### Apps deploy (write)

Needs the right `apps:deploy`. 5 tools. The template's own key does not hold this right.

#### `apps.install`

Install an app from a recipe, or install again an app that was removed. Changes wait for approval by an admin or an approver, unless you act as an admin; approved changes go live in the team's change windows, never during a freeze. Secret settings (such as an admin password) go in secrets: they are stored sealed and never shown or logged. Your team may keep secret values out of AI chats: then they are refused, and the person enters them in the console on the app's page. Credentials from the team's vault are never passed here: a recipe that needs one installs only after a person binds it in the console.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The app's name: lower-case letters, digits and dashes |
| `recipe` | string | required | The recipe to install, such as uptime-kuma |
| `config` | object | optional | The recipe's plain settings, by name |
| `secrets` | object | optional | The recipe's secret settings, by name, such as admin\_password. Write-only: never shown or logged. |
| `size` | one of small, medium, large | optional | How much CPU, memory and disk it gets; small when left out |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.install",
    "arguments": {
      "name": "<name>",
      "recipe": "<recipe>",
      "config": {},
      "secrets": {},
      "size": "small"
    }
  }
}
```

#### `apps.set_secret`

Set one secret setting of an app, such as admin\_password: the value is stored sealed and never shown or logged. An app that is installed is deployed again to take it. Changes wait for approval by an admin or an approver, unless you act as an admin; approved changes go live in the team's change windows, never during a freeze. Your team may keep secret values out of AI chats: then they are refused, and the person enters them in the console on the app's page.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `app` | string | required | The app's name |
| `name` | string | required | The secret setting's name, such as admin\_password |
| `value` | string | required | Its value. Write-only: never shown or logged. |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.set_secret",
    "arguments": {
      "app": "<app>",
      "name": "<name>",
      "value": "<value>"
    }
  }
}
```

#### `apps.restart`

Restart a running app: its pods are replaced and it keeps running.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The app's name |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.restart",
    "arguments": {
      "name": "<name>"
    }
  }
}
```

#### `apps.stop`

Stop an app until it is started again: it uses no CPU or memory, its address says it is stopped, and its data and backups stay. Refused while other apps use it.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The app's name |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.stop",
    "arguments": {
      "name": "<name>"
    }
  }
}
```

#### `apps.start`

Start an app that was stopped. Nothing happens for an app that runs.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The app's name |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.start",
    "arguments": {
      "name": "<name>"
    }
  }
}
```

### Apps admin (write)

Needs the right `apps:admin`. 1 tool. The template's own key does not hold this right.

#### `apps.remove`

Remove an app, or a template install made with templates.install (the ArgoCD applications it made go first; its Git repository stays; one made in the console is removed there). With purge its data is deleted at once; without, its data is kept until it is removed again with purge. A removal waits for approval, unless you act as an admin, then goes live at once, outside the change windows but never during a freeze. An install that only waits for its own change is removed all the same (that change is closed); one that is building or being set up is refused with what it is doing and what to do.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The app's name |
| `purge` | boolean | optional | Delete the app's data at once. Without it the data is kept until the app is removed again with purge. |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "apps.remove",
    "arguments": {
      "name": "<name>",
      "purge": false
    }
  }
}
```

## Links

- Source code: [https://github.com/hatch-work/hatchyard/tree/main/templates/app-postgres](https://github.com/hatch-work/hatchyard/tree/main/templates/app-postgres)
