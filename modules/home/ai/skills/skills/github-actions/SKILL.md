---
name: github-actions
description: Create or update GitHub Actions workflows. Use when adding actions, choosing a release to pin, creating or verifying .github/workflows/actions.lock with gh actions-lock, or configuring Dependabot for GitHub Actions.
---

# Create or update GitHub Actions workflows

## Choose an action before writing a script

For each workflow task, check the tool or service's official documentation for a maintained action. Prefer an action published by GitHub or the tool or service's maintainers. If no suitable official action exists, look for one maintained by an established organization of comparable scale, such as a major vendor or open source foundation. Verify the upstream repository owner, recent releases, and compatibility with the workflow before adopting it. Apply the release-age and SHA-pinning rules below.

If no suitable action meets these requirements, use the project's existing commands or tooling. Write a workflow-specific script only as a last resort, when neither an eligible action nor an existing command can meet the requirement.

## Select and pin an action release

Before adding or updating a remote `uses:` reference, find the highest compatible stable version published at least seven days ago. Measure the wait from the GitHub release's `published_at`, not the tag or commit date.

Run this Bash example with authenticated `gh` and `jq`. Set `repo` to the upstream repository. Adjust `tag_pattern` for the action's release tags or to stay on a compatible major version. Keep the `version` capture in `MAJOR.MINOR.PATCH` form.

```bash
(
  set -euo pipefail
  repo=actions/checkout
  tag_pattern='^v?(?<version>[0-9]+[.][0-9]+[.][0-9]+)$'
  tag=$(gh api --paginate "repos/$repo/releases?per_page=100" |
    jq -ser --arg pattern "$tag_pattern" '
      (now - 7 * 86400) as $cutoff
      | [.[][]
         | select(.draft == false and .prerelease == false and .published_at != null)
         | select((.published_at | fromdateiso8601) <= $cutoff)
         | . + {version: (.tag_name | capture($pattern).version | split(".") | map(tonumber))}]
      | max_by(.version).tag_name // error("No eligible stable release")
    ')
  ref=$(jq -nr --arg tag "$tag" '"refs/tags/" + $tag | @uri')
  sha=$(gh api "repos/$repo/commits/$ref" --jq .sha)
  printf 'uses: %s@%s # %s\n' "$repo" "$sha" "$tag"
)
```

Review the release notes and use the full commit SHA with the release tag in a comment. Keep any action subdirectory in `uses:`. If no eligible release has a verifiable publication time, keep the current pin or choose another action.

## Lock and verify workflow dependencies

When setting up a workflow dependency lockfile or updating a repository that already uses one, run these commands from the repository root with authenticated `gh`:

```bash
gh extension install github/gh-actions-lock
gh actions-lock
gh actions-lock --verify
```

Rerun the last two commands after adding or removing a workflow or changing a `uses:` reference. Use exact releases before locking. A floating ref can resolve to a release that has not passed the wait. Check release age for all new or changed pins, including transitive dependencies. Review and commit `.github/workflows/actions.lock` and the workflow changes together.

- Use `gh actions-lock --no-fix` for a read-only report. Follow each finding's remediation. With `--json`, parse stdout and read diagnostics on stderr.
- Use a full-directory run to remove stale entries. To limit a run, pass a workflow path such as `.github/workflows/ci.yml`.
- Use `gh actions-lock --relock` only when you intend to re-resolve refs. Review every changed pin against the release-age rule before adopting it. Never automate `--accept-moved`. Have a maintainer investigate an unreachable or unexpectedly moved pin before accepting it.
- If a local action calls a remote action, investigate a `local-action` finding before proceeding. Use `--migrate-local-actions` to rewrite supported same-repository workflow refs to `$/…`. A local ref inside an action manifest requires a manual edit. Use `--ignore-local-actions` only if the repository explicitly accepts the coverage gap.

Run `gh actions-lock --verify` in CI on pull requests and pushes to the default branch. The upstream [verify action](https://github.com/github/gh-actions-lock/blob/main/verify/README.md) runs that command. To use it, check for a published `verify/v*` release that meets the seven-day rule, and lock the verification workflow too. If no such release is available, run the extension directly instead. The default token can read public actions and the current repository. For dependencies in other private repositories, supply a GitHub App installation token with read access. Use `--verify-local` for an offline pre-commit coverage check, not as a replacement for CI verification.

The lockfile is not a release-age check. It does not cover remote reusable workflows, dependencies hidden behind unresolved local action paths, or container image tags. See the [workflow dependency lockfile guide](https://docs.github.com/en/actions/how-tos/secure-your-work/lock-workflow-dependencies) and `gh actions-lock --help` for current coverage and flags.

## Enable Dependabot version updates

Add or update the root `github-actions` entry in `.github/dependabot.yml`. Preserve the other ecosystems and any existing groups. Use `cooldown.default-days: 7` without exclusions. The schedule controls when Dependabot checks, not how old a release must be.

```yaml
version: 2
updates:
  - package-ecosystem: github-actions
    directory: /
    schedule:
      interval: weekly
    cooldown:
      default-days: 7
```

[Dependabot's cooldown](https://docs.github.com/en/code-security/dependabot/working-with-dependabot/dependabot-options-reference#cooldown-) applies to version updates, not security updates. Dependabot can use the tag or commit date if the GitHub release date is unavailable.

Before merging a Dependabot PR that changes an action pin, verify that each proposed tag points to the new SHA. Use `gh release view TAG --repo OWNER/REPO --json publishedAt,isDraft,isPrerelease` to confirm that the release is stable and at least seven days old. Wait if the release is too recent. Do not merge if you cannot verify its publication time. Enable auto-merge only if a required check enforces the same rule.
