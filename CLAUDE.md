# Rules for every session in this repository

This repository is public. Everything committed or pushed here, including
history, can be read by anyone and cannot reliably be taken back. Read this
before you edit, commit or push.

## Never put these in the repository

Not in code, tests, docs, comments, commit messages, branch names, issues or
pull requests:

- Keys, tokens, passwords, private keys, `.env` files, kubeconfigs, or any
  file that holds one. Secrets live outside the repository (for example in
  `~/.hatch/`) or in environment variables, never in a tracked file.
- Personal details: anyone's real email address, phone number or home path.
  Commits use the owner's GitHub noreply address, which this repository's
  local git config already sets. Do not change `user.email`.
- Details of our real servers and accounts: IP addresses, hostnames of live
  machines, cloud account, project, service or droplet IDs, dashboard links.
- The name of the platform that hosts the hosted console, or links to it.
  `~/.hatch/private-patterns.txt` lists it and the other private strings; read
  that file, never copy its contents into the repository.
- Output pasted from a live server or a cloud CLI, unless you have checked
  every line for the above.

In examples use reserved names: `example.com`, `example.test`, and IP
addresses from `192.0.2.0/24`, `198.51.100.0/24` or `203.0.113.0/24`.

## Pushing

- Push only `main` and release tags (`vX.Y.Z`). Never push any other branch.
  Old local branches still hold history from before it was cleaned; pushing
  one would publish it.
- Fast-forward only. Never force-push.
- Before every push, run the private-pattern check, and push only if it
  passes (`&&`, never `;`):

  ```sh
  ! git grep -nIE -f ~/.hatch/private-patterns.txt HEAD -- . && git push -q https://github.com/hatch-work/hatchyard.git main:main
  ```

- The pre-push hook (`.githooks/pre-push`, installed in `.git/hooks`) checks
  the same patterns again, plus commit email addresses and the branch name,
  and refuses the push when any fails. Never skip it (`--no-verify`). If it
  refuses, fix the cause.

## If something leaks

Stop. Do not push again, and do not try to hide it with a new commit: history
keeps it. Tell the owner what leaked and where. Any secret that reached
GitHub counts as public: it must be revoked and replaced, not only deleted.

## Working standards

- Before merging: `gofmt -l .` prints nothing, and
  `go build ./... && go vet ./... && go test ./...` passes. Tests listen on
  127.0.0.1 only.
- Security first: deny by default, least privilege, never run a shell
  command built from user input.
- Plain words in anything a user reads. When something blocks a user, say
  why and what to do.
- No feature flags for fixes.
- The console's look matches hatchwork.dev. Generic AI dashboard styling is
  rejected.
- Two Claude sessions may work in this folder at once. Do feature work in
  your own git worktree, rebase on `main` before merging, and tell the other
  session before you touch files or servers it is working on.
- Sessions share one notes file, `.superpowers/board.md` in the main
  checkout. It is git-ignored, so never commit it or copy it into a tracked
  file. It records who is on what (worktree, branch, files), the merge order,
  and the owner's decisions. Read it when you start, and update your own rows
  when you claim, finish or merge work.
