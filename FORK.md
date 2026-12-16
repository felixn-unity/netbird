# Working with this fork

This repository is a personal fork of
[netbirdio/netbird](https://github.com/netbirdio/netbird).

| Remote     | URL                                          | Push        |
| ---------- | -------------------------------------------- | ----------- |
| `origin`   | https://github.com/felixn-unity/netbird      | yes         |
| `upstream` | https://github.com/netbirdio/netbird.git     | disabled    |

## Access

- The fork is **public**: anyone can read, clone, and fork it. Never push
  secrets, credentials, or internal company material.
- Only collaborators can push. Currently that is only `felixn-unity` (admin).
  Others can open pull requests against the fork but cannot merge them.
- Nothing reaches upstream unless a pull request is opened against
  `netbirdio/netbird` and its maintainers merge it.

## One-time setup (new clone)

```bash
git clone https://github.com/felixn-unity/netbird.git
cd netbird
git remote add upstream https://github.com/netbirdio/netbird.git
git remote set-url --push upstream DISABLE
make setup-hooks
```

Check it with `git remote -v`.

## Branch model

- `main` is `upstream/main` plus a few fork-only commits (this file, the
  `build-backend` target, the pre-push hook). Do not put feature work on it.
- All work happens on branches cut from `main`, for example
  `feature/<name>` or `fix/<name>`.

## Syncing with upstream

```bash
git fetch upstream
git checkout main
git merge upstream/main
git push origin main
```

The merge keeps the fork-only commits. A conflict is only possible when
upstream edits the same lines of `Makefile` or `.githooks/pre-push`.

Do **not** use the GitHub "Sync fork" button's "Discard commits" option or
`gh repo sync --force`: they reset `main` to upstream and delete the fork-only
commits.

## Updating a work branch

```bash
git fetch upstream
git checkout my-branch
git rebase upstream/main          # linear history, rewrites the branch
# or
git merge upstream/main           # keeps history, no rewrite
```

Neither of these deletes your commits. If both sides changed the same lines,
git stops so you can resolve the conflict:

```bash
git status                        # list conflicted files
# edit and fix the files
git add <file>
git rebase --continue             # or: git commit, after a merge
git rebase --abort                # give up and go back to where you started
```

After a rebase, pushing a branch you already pushed needs
`git push --force-with-lease origin my-branch`. Do not do this to a branch
that already has an open upstream PR under review; merge instead (see
[AGENTS.md](AGENTS.md#commits-prs-releases)).

## Contributing back upstream

1. Upstream works from discussions first: open or find a
   [discussion](https://github.com/netbirdio/netbird/discussions) or issue
   before writing anything beyond a trivial fix.
2. Branch from `upstream/main`, not `main`, so the fork-only commits stay out
   of the PR: `git checkout -b my-fix upstream/main`. Keep it small and
   single-purpose.
3. Run `go fmt ./...`, `make lint`, and `make test-unit`.
4. Push the branch to `origin`, then open the PR against upstream:

   ```bash
   gh pr create --repo netbirdio/netbird --base main --head felixn-unity:my-branch
   ```

5. PR titles need a bracketed tag from `allowedTags` in
   `.github/workflows/pr-title-check.yml`, and the body uses
   `.github/pull_request_template.md`.

See [CONTRIBUTING.md](CONTRIBUTING.md) and [AGENTS.md](AGENTS.md) for the
full rules.

## Fork-only changes

To keep changes that should never go upstream, put them on a long-lived
branch (for example `fork/custom`) and rebase or merge it onto `main` after
each sync. Keeping them off `main` keeps upstream PRs free of unrelated
commits.

## Building the backend and git hooks

```bash
make build-backend   # builds every backend service into ./bin (gitignored)
make setup-hooks     # once per clone: points git at .githooks
```

`build-backend` produces `netbird-mgmt`, `netbird-server` (combined),
`netbird-signal`, `netbird-relay`, `netbird-proxy`, and `netbird-upload`.
Management and the combined server need cgo (sqlite), so a C compiler must be
installed (Xcode command line tools on macOS).

With hooks enabled:

- **pre-push** runs `make lint` (changed files only) and then
  `make build-backend`; the push is refused if either fails. A cold build takes
  about a minute, later ones a few seconds from the Go build cache.
- **commit-msg** refuses attribution trailers such as `Co-Authored-By`.

Skip both for one push with `git push --no-verify`.

The `build-backend` target and the pre-push change are fork-only: keep them
off upstream PRs (see [Fork-only changes](#fork-only-changes)).

## Quick health check

```bash
git remote -v                                       # origin + upstream, upstream push DISABLE
git fetch upstream origin
git rev-list --left-right --count main...upstream/main   # "N 0" = in sync (N fork-only commits)
git status -sb                                      # clean, tracking origin/main
```
