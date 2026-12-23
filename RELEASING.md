# Releasing

This repository uses [Changesets](https://github.com/changesets/changesets) for version management and an automated GitHub Actions workflow for releases.

## How to Release

### 1. Add a Changeset

When making a change that should be released, add a changeset:

```bash
pnpm changeset
```

This prompts you to select the version bump (`patch`, `minor`, or `major`) and write a short release summary. Commit the generated file in `.changeset/` with your pull request.

The repository ships four Go modules that share one release version:

| Go module | Tag |
|---|---|
| `github.com/posthog/posthog-go/v2` | `vX.Y.Z` |
| `github.com/posthog/posthog-go/otel/v2` | `otel/vX.Y.Z` |
| `github.com/posthog/posthog-go/posthogmcpsdk/v2` | `posthogmcpsdk/vX.Y.Z` |
| `github.com/posthog/posthog-go/posthogmcpgo/v2` | `posthogmcpgo/vX.Y.Z` |

`otel` and `posthogmcpsdk` import the core SDK, so they move in lockstep with `posthog-go`, major version included. Go encodes the major in the import path, so each module's `/vN` suffix must match the core major: a tag for 2.0.0 or later on a `go.mod` without that suffix publishes a version Go refuses to resolve. See [`posthogmcpsdk/README.md`](posthogmcpsdk/README.md) for how CI checks a nested module against the core release it requires.

### 2. Merge the Pull Request

After review, merge the PR to `main`. No GitHub release label is required.

A push to `main` that includes `.changeset/*.md` changes automatically starts the release workflow. The workflow then:

1. Checks that the version on `main` was released, and checks for pending changesets
2. Applies the pending version in a job without release credentials, tags it locally, and builds all four modules from a consumer module
3. Notifies the client libraries team in Slack for approval
4. Waits for approval from a maintainer via the GitHub `Release` environment
5. The workflow applies Changesets, syncs `version.go` and the nested modules' core requirements, then publishes the core Git tag and GitHub Release before tagging the nested modules at that same release commit.
6. Notifies Slack when the release completes or fails

### Manual Trigger

You can also manually trigger the release workflow from the Actions tab with `workflow_dispatch`. Manual runs still require pending changesets.

## Version Bumping

Changesets determines the next version from the committed changeset files:

- **patch**: bug fixes, documentation updates, and internal changes
- **minor**: backwards-compatible features
- **major**: breaking changes

The core SDK, `otel`, `posthogmcpsdk`, and `posthogmcpgo` share a release version. During release preparation, the workflow updates `otel/go.mod`, `posthogmcpsdk/go.mod`, and `posthogmcpgo/go.mod` to require that core version. This is a minimum requirement: consumers can still select a newer core version. These dependency updates are included in the automated version-bump commit.

## Troubleshooting

### No changesets found

If the release workflow reports that no changesets were found, make sure your PR includes at least one releasable `.changeset/*.md` file.

### Unfinished releases

The version bump is committed to `main` before the release is tagged, so a failure in between leaves a version on `main` that never shipped. A version is unfinished if any of its four tags is missing. While a version is unfinished, every `Release` run fails in `Check for changesets`, even with no pending changesets, so the next release can't bump past it.

1. On the run that failed, use **Re-run failed jobs** and approve the `Release` environment again. The rerun finds the version bump that is already on `main`, skips the commit, and creates whatever is missing at that commit: the core tag and GitHub Release, then the nested module tags. Changesets merged since then wait for the next run.
2. Re-run the blocked `Release` run, if there is one.

Don't use **Re-run all jobs**. It starts again from `Check for changesets`, which then fails because the version is unfinished, and after that the run can't finish the release.

A re-run isn't possible when someone already used **Re-run all jobs**, when the run is more than 30 days old, or when the bug is in `release.yml` itself, because a re-run uses the workflow file from the original run. In that case, create the missing tags by hand at the `chore: release vX.Y.Z` commit, not at the tip of `main`: `vX.Y.Z` with its GitHub Release first, then `otel/vX.Y.Z`, `posthogmcpsdk/vX.Y.Z`, and `posthogmcpgo/vX.Y.Z`. The release tags are protected, so use a one-off workflow, reviewed by a maintainer, that runs under the `Release` environment with the Releaser App's token. Then run the `PostHog Upgrade` workflow for that version.

If the version can't or shouldn't be released, abandon it. Merge a changeset if none is pending, then run `Release` from the Actions tab with `allow_untagged` checked. The next version is released instead, and its GitHub release notes include the abandoned version's changelog entry. Don't abandon a version whose core tag exists: Go users can already install it, so create the missing nested tags instead.

### Failed or cancelled release

The independent [release failure notification workflow](.github/workflows/release-failure-notification.yml) checks every completed main-branch release attempt and alerts if a job failed, timed out, or was cancelled. This includes runner startup failures and cancellations with job records. It also alerts when the run failed but the `Bump version and release` job never appears in the job list, for example when GitHub Actions stops mid-run. Once the GitHub release exists, alerts describe follow-up problems rather than claiming the release failed, and the workflow still alerts if the released Slack notification was skipped. It only acts on runs that a push or a manual dispatch started in this repository.

Cancelled runs with no jobs are ignored, including superseded queued runs and manual cancellations before any job is created. A `Bump version and release` failure before any steps ran is also ignored when the rejection-reply step confirms an explicit rejection in the same attempt and no other job failed.

Job inspection retries transient GitHub API failures up to three times. If inspection still fails, it logs the HTTP status or error type and message, then posts a fallback alert with the overall run status and logs link so the release can be checked manually. Error diagnostics stay in the run log, not in the Slack message.

Alerts reply to the approval thread in the release approvals Slack channel. The release workflow preserves the thread timestamp in a run artifact for 30 days, independently of release approval. Failed-job reruns reuse the latest available thread from the same or an earlier attempt. If the timestamp is missing, invalid, or unavailable, the alert falls back to a new channel message, so it does not depend on the approval notification succeeding. The completion workflow must be present on the default branch to run.
