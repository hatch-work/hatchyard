# Gitea

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

Git hosting with pull requests, issues and a package registry.

- Kind: Platform tool
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/bundles/gitea)
- Verified: no
- Version: 1.22.6
- Licence: MIT
- Category: Platform

## What you get

- **Gitea**: Installed once per workspace and shared by every app.

## Setup

Automatic: Hatchyard does the first-run setup.

- **First run**: Once its pods are ready, a setup job makes the limited accounts and keys the gateway uses (api-token, ci-token, argocd-token, pull-token). They stay in the gateway's secret store; your AI never sees them.

## What it can access

Worked out from the manifest, not taken from the publisher's word.

- **Network**: internet-facing over HTTPS at `gitea.<your domain>`, behind its own sign-in.
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Secrets it makes**: `admin-password`, `webhook-token`; keys from its setup job: `api-token`, `ci-token`, `argocd-token`, `pull-token`. Kept in the gateway's secret store, never shown to your AI.
- **Shares**: `ci-token`, `argocd-token`, `webhook-token`, `pull-token`, with the platform tools that need it. Each belongs to its own limited account.
- **Outside its space**: nothing.
- **Backups**: its data is in the workspace's encrypted backups.
- **AI tools**: 38 tools, listed with their inputs under Tools your AI gets. A key only reaches the ones its rights open.

## Security

Not verified yet. It ships inside this Hatchyard release and passed the catalog's checks: a pinned chart, declared hosts, and tools that only reach their own secrets.

- **Installs**: the `gitea` Helm chart, version `10.6.0`, pinned, from `https://dl.gitea.com/charts/`.
- **Its own space**: kept apart from your other apps, and removed with it. Only the hosts above are published.

## Tools your AI gets

38 tools: 19 read, 19 write.

Your AI reaches these through the workspace's AI gateway, at one MCP address. Each key gets only the rights you tick on Connect your AI, and every call is logged.

### Gitea read (read)

Needs the right `gitea:read`. 19 tools.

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

Needs the right `gitea:propose`. 7 tools.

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

Needs the right `gitea:write`. 7 tools.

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

Needs the right `gitea:merge`. 2 tools.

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

Needs the right `gitea:admin`. 3 tools.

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

## Links

- Source code: [https://github.com/go-gitea/gitea](https://github.com/go-gitea/gitea)
- Upstream docs: [https://docs.gitea.com](https://docs.gitea.com)
