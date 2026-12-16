# Automated upstream BSC sync (COR-37)

Chiliz Chain (CC2) is a fork of [bnb-chain/bsc](https://github.com/bnb-chain/bsc).
We periodically merge upstream BSC release tags to pick up bug fixes,
performance work, and protocol upgrades while preserving Chiliz-specific
customisations (see [`CLAUDE.md`](../CLAUDE.md)).

This used to be an entirely manual chore. The
[`BSC Upstream Sync`](../.github/workflows/bsc-upstream-sync.yml) workflow now
automates the mechanical parts — including a first pass at conflict resolution
by a headless Claude Code agent — and hands the result to a human as a **draft
PR**. Claude never merges to `develop`.

## What it does

Every Monday at 06:00 UTC (and on manual dispatch):

1. **Detect** — compares the last-synced tag (`.github/bsc-sync/last-synced-tag`)
   against all tags on `bnb-chain/bsc` and lists what's new, in ascending order.
2. **Merge tag by tag** — runs `git merge --no-ff` for each new tag:
   - ✅ **clean** → committed automatically;
   - ⚠️ **conflicts** → handed to the Claude agent (step 3);
   - ❌ **unrecoverable** (merge can't even start) → aborted, remaining tags
     not attempted, flagged in the report.

   **Major releases are alert-only.** A tag whose *major version* increases
   relative to the last-synced tag (e.g. `v1.7.3 → v2.0.0`) is too significant
   to merge by AI. Detection stops the syncable list before the first such tag
   (and every tag after it, since they would build on an un-merged major);
   minor/patch tags *before* the boundary still auto-sync. The held major(s)
   are **not merged** — they only trigger a dedicated Slack alert so a human
   runs that upgrade manually. The gate is bypassed for explicit manual tag
   lists (see *Manual runs*).

   **New minor lines auto-sync, but are flagged as high-risk.** BSC never
   moves its major (1.x), so in practice the big releases are minor-line
   jumps — `v1.7.8 → v1.8.1` absorbed a go-ethereum minor in 533 commits.
   `bump-level.sh` sizes every run against the *last-synced* tag (not the
   tag's own patch digit, which is how that sync got labelled "patch",
   COR-380). A minor line gets a distinct Slack headline, a risk banner at the
   top of the PR body, `(minor line)` in the PR and Linear titles, High
   priority on the Linear issue, and a mandatory devnet item in its checklist.
3. **Resolve** — on conflicts, a headless `claude --print` agent reads
   `CLAUDE.md` (the fork's invariants / safe-to-override / grey-area policy),
   the conflict hunks, and both diffs, then writes resolved files.
4. **Classify** — every resolution is annotated:
   - 🟢 **high** — clean, committed as-is;
   - 🟡 **low** — committed but marked inline with
     `TODO: Claude flagged, please review`;
   - 🔴 **unresolved** — raw conflict markers left in place and committed so
     they surface in the PR diff for mandatory human resolution.
5. **Release-impact report** — a one-shot agent pass over the whole merged
   range (pre-sync base → `HEAD`) writes a **Release impact** summary that
   leads the PR body: what the release changes, a config/parameter diff
   (upstream value vs. our value after the sync) focused on the `CLAUDE.md`
   invariant areas, an explicit invariant-impact callout, and noteworthy
   *clean-merged* changes a reviewer should still eyeball. Without an API key
   this section is skipped with an honest note.
6. **Verify** — `verify-merge.sh` builds the merged tree and runs the
   CLAUDE.md minimum smoke set (`consensus/parlia`, `core/vm`, `params`,
   `config`, and `internal/replay` with `TestReplayFixtures`), appending a **Verification** section to the report:
   🟢 passed · 🔴 failed tests (named) · 🔴 **UNVERIFIED** when a test binary
   never completed — no signal, which is *not* the same as a known failure.
   Never blocks the PR; the verdict rides into Slack via `verify_status`.
7. **Push, draft PR, Linear issue** — in the separate `deliver` job (see
   *Safety properties*). The branch is checked (it must descend from the
   run's start commit and must not touch `.github/workflows/`) and pushed with
   a bot token **minted right there** (an installation token lives one hour,
   and a large sync outlives it — COR-380). Then the draft PR is opened
   against `develop` with the impact summary, the tag list and a
   conflict-resolution table, and only then the run's own Linear issue is
   created, its reference written straight into the PR title and body. A
   failed push leaves no orphan issue, and a re-run of the job finds the
   reference on the PR instead of creating a second issue. The Linear issue
   carries the range, bump level, status buckets, the first release
   highlights and a reviewer checklist (`linear-issue-payload.sh`).
8. **Slack** — a message is posted to `#bu-chiliz-core-squad`, chosen from
   what the run **delivered**, not just what it merged
   (`slack-text.sh`): "ready for review" only when a PR exists; "merged but
   NOT delivered" (naming the failed step, and whether the branch reached
   GitHub) when the push or PR failed; "FAILED — incomplete" with the agent's
   actual error when the agent stopped, and advice that fits the cause (a
   timeout: raise `BSC_SYNC_AGENT_TIMEOUT`; a usage limit: wait for the reset
   date; out of credits or a billing problem: add credits or fix billing; a rejected key or model: fix the secret or variable); "PARTIAL" when a PR exists but some
   detected tag never made it in (an unrecoverable merge, or conflicts with no
   agent) — that PR is also titled `(partial — missing …)` and never gets a
   "review & merge" call to action. A delivered message carries the tags
   synced, the release type, the 🟢/🟡/🔴 counts, the build/smoke verdict from
   step 6, a link to the PR, and — if any were detected — a major-release
   alert listing the versions that were **not** auto-merged. A red (or
   missing) verification verdict escalates the call-to-action: the message
   will not say "merge". Cost is not in the message: it is in the run summary
   (below). Slack only gets an alert when someone has to act on it — **Expensive
   run** above `BSC_SYNC_COST_WARN_USD`, or **Cost unclear** when a call
   reported no cost. **The job then goes red** whenever no PR was opened,
   the sync was partial, or the agent failed, so the Actions UI agrees with Slack (a red
   *verification* alone does not — that still ships as a draft PR).
   **Agent cost** — every agent call (the preflight, each conflict-resolution
   attempt, the release-impact report) is recorded in `calls.tsv` in the
   artifact. The run's **summary page** in GitHub Actions shows them as a table
   (duration, cost, tokens — input including cache reads, so not a price
   estimate — tool calls, outcome) with a total, for every run
   that called the agent, including a failed preflight or a timeout. The PR
   report and the Linear issue carry the total. A call that reported no cost
   (stopped by the timeout, crashed) is never counted as $0: the total then
   reads "at least $X" or "unknown", and the run summary shows the tokens it
   had used so far.
9. **Human review** — a teammate audits the resolutions (especially 🟡),
   fixes any 🔴, and promotes the PR to *ready* when satisfied.

   Three things learned the hard way (COR-37 / COR-176):

   - **A 🟡 file means audit the whole file, not just the marked lines.** The
     inline `TODO: Claude flagged` markers are where the agent *knew* it was
     unsure — they are not a complete list of hazards. The consensus regression
     in the v1.7.4→v1.7.6 sync sat in a 🟡 file, a few hundred lines from the
     two markers, and every reviewer audited the markers.
   - **Read the "Verification" section of the PR report.** `UNVERIFIED` there
     is *not* a known failure: it means a test binary never completed, so those
     packages have no signal at all.
   - **Preserved ≠ correct.** When upstream split or reordered a function
     containing Chiliz code, check that values are still written before they
     are read (see the dataflow section of `resolve-prompt.md`). A resolution
     can keep every Chiliz line and still be wrong about ordering.
   - **Upstream oracle copies must move with the sync (COR-210).** The
     `upstream_oracle_fuzz_test.go` files (`consensus/parlia`,
     `consensus/misc/eip1559`, `consensus/misc/eip4844`, `core/vm`) each carry
     a verbatim copy of an upstream BSC function, named `upstream<Func>` and
     tagged in the file header with the BSC tag it was copied from. The fuzz
     targets assert that Chiliz matches that copy everywhere except the
     documented divergence. A sync that legitimately changes one of those
     upstream functions will fail the seeds; the fix is to refresh the oracle
     copy from the new tag **in the same PR** and bump the tag named in the
     comment — never to loosen the assertion. If the seeds still fail after the
     refresh, the divergence has changed shape and needs a human decision.

     These run as seed-corpus table tests in CI, not as fuzzing: nothing in
     `.github/workflows/` or the Makefile passes `-fuzz` to them. A crasher
     found during a manual `go test -fuzz` run is therefore pinned nowhere and
     can regress silently. **Commit the input**: Go writes it to
     `testdata/fuzz/<Target>/<hash>`; add that file in the fix PR so the seed
     corpus covers it from then on. (The weekly campaign added in COR-207
     searches far wider than the seeds, but its corpus lives on the runner, not
     in the repo — committing the input is still what makes a finding stick.)

## Safety properties

- Claude **never pushes to `develop`** — always a draft PR requiring approval.
- **The job that runs untrusted code never holds a write token** (COR-381).
  The agent runs with `--dangerously-skip-permissions` and `verify-merge.sh`
  runs `go test` on freshly merged upstream code. Inside one job, that code
  could read a token from `.git/config` — or plant a git hook, rewrite
  `.git/config`, or append `BASH_ENV` to `$GITHUB_ENV` and run inside the push
  step. So the workflow has three jobs:
  - **sync** — detect, merge, agent, verify. Read-only checkout
    (`persist-credentials: false`, checked by `assert-no-credentials.sh`), no
    GitHub write token. Hands over the merged branch as `sync.bundle` and its
    results as `handoff.env`, in the run artifact.
  - **deliver** — a clean runner: checks out the commit the run started from,
    takes the branch from the bundle and the results from `handoff.env`
    (`handoff.sh load`: a fixed set of keys, each value validated), mints the
    bot App token, pushes, opens the Linear issue and the draft PR. Executes
    nothing from the sync job.
  - **report** — Slack and the final pass/fail verdict.
- **Major releases are never auto-merged** — they are alert-only; a human runs
  the upgrade manually.
- Every resolution is **visible in the PR diff** — nothing is applied silently.
- Low-confidence resolutions are **flagged inline** in the code.
- `CLAUDE.md` is **maintained by the team**; resolution quality tracks how well
  it documents Chiliz-specific logic. Keep its "Historical conflict patterns"
  log current after every sync.

## Configuration

| Kind | Name | Purpose |
|------|------|---------|
| Secret | `ANTHROPIC_API_KEY` | Enables the conflict-resolution agent. **When absent, clean merges still flow but conflicting tags are reported for manual merge instead of being auto-resolved** — and that run is marked failed, since no PR was opened and a human has to act. |
| Secret | `SLACK_CI_BOT_TOKEN` | Bot token (`xoxb-…`) for the shared **Chiliz Chain CI** Slack app, posted through `.github/scripts/slack-notify.sh`. Needs `chat:write`, `chat:write.customize` and `chat:write.public`; `customize` is what keeps each workflow posting under its own name, `public` is what lets it post to `#bu-chiliz-core-squad` without the bot being invited. If unset, the Slack step no-ops (non-fatal). **Not** `SLACK_BOT_TOKEN`: an org secret of that name exists and must not be shadowed. |
| Secret | `LINEAR_API_KEY` | Lets each run create its **own** Linear issue, titled `Sync upstream BSC <from> → <to>` with an optional `(minor line)` / `(major release)` / `(partial)` suffix; the draft PR title carries that identifier and the body's `Closes <id>` auto-closes it on merge. **If unset (or Linear errors), the PR simply carries no issue identifier — never COR-37**, whose reopening on every run is what this replaced (COR-175). Minimal key permissions: **"Create issues" only, team access restricted to the target team** — no Read/Write needed, since the workflow addresses the team by UUID. Ideally a service-account key so issues aren't attributed to a person. |
| Variable | `BSC_SYNC_LINEAR_TEAM_ID` | UUID of the Linear team the per-run issue is created in. Defaults to Core Team. (A UUID rather than the `COR` key on purpose: resolving key → id at runtime would require the API key to carry the broad Read permission.) |
| Variable | `BSC_SYNC_LINEAR_PROJECT_ID` | Optional project UUID for the per-run issue. Unset = no project. |
| Variable | `BSC_SYNC_LINEAR_LABEL_ID` | Optional label UUID for the per-run issue. Unset = no label. |
| Variable | `BSC_SYNC_CLAUDE_MODEL` | Model the agent runs. Defaults to `claude-opus-4-8` (pinned for reproducible conflict resolution); set this variable to override. |
| Variable | `BSC_SYNC_IMPACT_MODEL` | Optional cheaper model for the release-impact report only. Unset = same as `BSC_SYNC_CLAUDE_MODEL`. |
| Variable | `BSC_SYNC_AGENT_TIMEOUT` | Per-call limit for the agent, `timeout` syntax (`150m`, `2h`). Default `120m`. Must be positive: `0` would mean no limit at all, so it is refused like any malformed value. A resolution that hits it is stopped and reported as a timeout, with Slack advising to raise this. Keep it well under the merge step's budget (260 min of work): a value that leaves no room for one call stops every conflicting tag as "out of time", with a warning. A malformed value falls back to the default, with a warning. |
| Variable | `BSC_SYNC_MAX_BUDGET_USD` | Optional spending cap **per agent call** (`--max-budget-usd`). A call that hits it fails like any agent error. |
| Variable | `BSC_SYNC_COST_WARN_USD` | Optional: Slack posts an **Expensive run** alert when a run's known agent cost is above this. Every run's cost is in its run summary, the PR report and the Linear issue regardless; Slack also always alerts when a call reported no cost. |

Scratch output — the agent logs and JSON reports, the generated PR body, and the
detected tag lists — is written to `$RUNNER_TEMP/bsc-sync/`, **outside the
checkout**, and uploaded as the `bsc-sync-agent-logs-attempt-<N>` run artifact
(one per attempt, so a re-run no longer overwrites the previous attempt's
logs). It must stay
outside the repo: `run-sync.sh` stages the tree with `git add -A` after each
resolution, so anything written inside the checkout ends up committed in the sync
PR. Running the script by hand instead falls back to in-repo defaults, which are
gitignored for the same reason.

State lives in [`.github/bsc-sync/last-synced-tag`](../.github/bsc-sync/last-synced-tag).
The workflow advances it (in a dedicated commit on the sync branch) once tags
are merged, so the next run picks up where this one left off. Seed value:
`v1.7.3` (the COR-27 sync).

## Manual runs

From the **Actions → BSC Upstream Sync → Run workflow** menu:

- `tags` — an explicit space-separated tag list (e.g. `v1.7.4 v1.7.5`),
  overriding auto-detection. Useful for re-running a single tag, or for
  deliberately syncing a **major release** (the major-version gate is bypassed
  for explicit lists — the human has chosen those tags on purpose).
- `include_prerelease` — include `-alpha`/`-beta`/`-rc`/`-feature` tags during
  auto-detection (default: stable `vX.Y.Z` only).

## Components

| Path | Role |
|------|------|
| `.github/workflows/bsc-upstream-sync.yml` | Orchestration: schedule, env setup, PR + Slack. |
| `.github/scripts/bsc-sync/detect-new-tags.sh` | Lists upstream tags newer than the last-synced one. |
| `.github/scripts/bsc-sync/run-sync.sh` | The merge loop + agent handoff + report generation. |
| `.github/scripts/bsc-sync/resolve-prompt.md` | The agent's conflict-resolution prompt template. |
| `.github/scripts/bsc-sync/impact-prompt.md` | The agent's release-impact report prompt template. |
| `.github/scripts/bsc-sync/bump-level.sh` | Sizes a jump between two tags: `major` / `minor` / `patch`. |
| `.github/scripts/bsc-sync/slack-text.sh` | Builds the end-of-run Slack message from what the run delivered. |
| `.github/scripts/bsc-sync/linear-issue-payload.sh` | Builds the per-run Linear `issueCreate` request. |
| `.github/scripts/bsc-sync/delivery-gate.sh` | Last step: turns the job red unless a PR holds every detected tag. |
| `.github/scripts/bsc-sync/agent-lib.sh` | How every agent call runs: a timeout (`BSC_SYNC_AGENT_TIMEOUT`, 120 min by default), retries for transient failures only, stream-json output with a heartbeat line in the job log every 5 min, and a `calls.tsv` row per call. The kept event stream (`agent-*.json`) has each tool result cut to 2,000 characters, since the files the agent read would otherwise make up most of the artifact. |
| `.github/scripts/bsc-sync/cost-summary.sh` | Turns `calls.tsv` into the run summary's cost table and every cost total shown elsewhere. |
| `.github/scripts/bsc-sync/agent-preflight.sh` | One tiny agent call before any merge, so an unusable API fails in seconds. |
| `.github/scripts/bsc-sync/save-bundle.sh` | Saves an undelivered merge as `sync.bundle` in the run artifact. |
| `.github/scripts/bsc-sync/assert-no-credentials.sh` | Fails the job if a git credential is stored in the sync checkout. |
| `.github/scripts/bsc-sync/handoff.sh` | Writes the sync job's results for the deliver and report jobs, and loads them back with every value validated. |
| `.github/scripts/bsc-sync/tests/*.bats` | Offline [bats](https://github.com/bats-core/bats-core) tests for the scripts above, one file per script (run in `lint.yml`). |
| `.github/bsc-sync/last-synced-tag` | Sync state (last BSC tag merged). |

The scripts are runnable locally for testing:

```bash
# Every Slack outcome, the Linear payload, tag detection, push auth — offline.
# Needs bats-core + bats-support + bats-assert (see tests/common.bash):
bats .github/scripts/bsc-sync/tests
# …or just some of them:
bats --filter 'partial' .github/scripts/bsc-sync/tests

# What would the next run merge?
.github/scripts/bsc-sync/detect-new-tags.sh

# Dry-run the merge loop without the agent (conflicts reported, not resolved).
# Needs a checkout with no local changes: run-sync.sh refuses otherwise, since
# it commits with `git add -A` and rolls failed agent attempts back with
# `reset --hard` + `clean`.
git checkout -b bsc-sync/local-test
SKIP_AGENT=1 .github/scripts/bsc-sync/run-sync.sh v1.7.4 v1.7.5
```

## When a run fails

- **The Claude API is unusable** (usage limit, auth, bad model): the preflight
  step finds out with one tiny call before anything is merged; Slack quotes the
  error (e.g. when a usage limit resets) and the job is red. A preflight that
  gets no answer within 3 minutes is reported as the API not answering ("try
  again later"), not as a reason to raise `BSC_SYNC_AGENT_TIMEOUT`, which does
  not govern it.
- **A temporary API error** (overloaded, 5xx, dropped connection) is retried
  up to 3 times, a minute apart, each retry starting from a clean re-merge of
  the tag. A usage-limit or auth error is never retried. Each agent call is
  stopped after `BSC_SYNC_AGENT_TIMEOUT` (120 minutes by default), and the
  merge step after 4 h 30 min (the rest of GitHub's 6-hour job limit goes to
  setup, verification and saving the result). While a call runs, the job log shows a progress
  line every 5 minutes.
- **The agent timed out** (including a call that ignored the stop signal and
  was killed a minute later): Slack says so and points at
  `BSC_SYNC_AGENT_TIMEOUT`. Raise the repo variable (Settings → Secrets and
  variables → Actions → Variables), then re-run: repo variables are read when
  a run starts.
- **The merge worked but the push or the PR failed**: the merged branch is
  saved as `sync.bundle` in the run's `bsc-sync-agent-logs-attempt-<N>`
  artifact. From any clone of `develop`:

  ```bash
  git fetch sync.bundle bsc-sync/run-<id>-<attempt>:bsc-sync/run-<id>-<attempt>
  ```

  then push that branch and open the draft PR by hand — or simply re-run.
- **The merge step runs out of time**: run-sync.sh never starts an agent call
  (or a retry) that could not finish 10 minutes before the step's 4 h 30 min
  limit (so 260 minutes of work: size `BSC_SYNC_AGENT_TIMEOUT` against that).
  The release-impact report is checked against its own, shorter limit
  (`IMPACT_TIMEOUT`, 30 min), so a raised agent timeout does not crowd it out. It stops cleanly instead, with the tags merged so far delivered as a
  partial PR and the rest named in Slack — rather than being killed by GitHub
  with nothing written.

## Notes & limitations

- The `genesis` submodule pointer is never touched (checkout uses
  `submodules: false`).
- The merge strategy mirrors the documented manual method (tag by tag,
  Chiliz customisations win). The squash-merge graft trick described in the
  team runbook is only needed for the *first* sync after a squash-merged
  history; once a real merge commit exists, later tags get correct
  merge-bases automatically.
- Deep business-logic conflicts are intentionally **out of scope** for the
  agent — those are escalated to a human via the 🔴 flag.
