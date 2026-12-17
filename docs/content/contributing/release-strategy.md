# Release Strategy: Stream-Lake-Ocean

Models-as-a-Service (MaaS) uses a **"release anytime"** strategy based on the Stream-Lake-Ocean model. This allows the team to develop freely, contribute stable code to ODH, and deliver production-ready content to RHOAI — all at independent cadences.

## Bodies of Water

The release flow moves code from `main` to the release branches through the stages below, each mapped to a branch and environment:

| Body of Water | Branch | Repository | Purpose |
|---|---|---|---|
| **Stream** | `main` | `opendatahub-io/models-as-a-service` | Active development — all feature work lands here |
| **Lake** | `stable` | `opendatahub-io/models-as-a-service` | Created from main — source for [upstream ODH](https://github.com/opendatahub-io/opendatahub-operator/blob/cd1a94b265255a80a127939fef901f2d630f7bc6/get_all_manifests.sh) builds |
|  | `rhoai` | `opendatahub-io/models-as-a-service` | Created from stable — source for downstream RHOAI builds |
| **Ocean** | `main` | `red-hat-data-services/models-as-a-service` | DevOps-owned — synced daily from upstream `rhoai`, entry point for gated promotion |
|  | `stable` | `red-hat-data-services/models-as-a-service` | Gated by Promotion Gates — every component build must pass before code lands here |
|  | `rhoai-3.7` | `red-hat-data-services/models-as-a-service` | Active release branch (from `releases.yaml`) — auto-merged from `stable` every 15 minutes |


## How Promotion Works

Promotions between branches are automated. The ODH-side promotions run via GitHub Actions workflows in this repository; the downstream side is managed by the DevOps team's automation and Promotion Gates (described below). Promotions fail on merge conflicts — conflicts must be resolved manually before re-running.

### Stream to Lake (`main` → `stable`)

- **Schedule:** Sundays and Wednesdays at midnight UTC (also available on-demand)
- **Workflow:** `promote-main-to-stable.yml`
- Performs a dry-run merge to verify no conflicts exist
- Creates a PR from `main` to `stable` listing all new commits
- If an open promotion PR already exists, it is updated in place
- **Must be merged with a merge commit** (no squash or rebase)

### Lake to RHOAI (`stable` → `rhoai`)

- **Schedule:** Daily at 05:00 UTC (also available on-demand)
- **Workflow:** `promote-stable-to-rhoai.yml`
- Merges `stable` into `rhoai` with a merge commit (`--no-ff`) and pushes directly as `odh-release-bot[bot]` — no PR, no re-validation
- Commit history is preserved: every `stable` commit keeps its original SHA; no force-push
- Does nothing when `rhoai` is already up to date
- Fails and leaves `rhoai` untouched on merge conflicts, or if `rhoai` has workflow changes that are not in `stable` — resolve manually and re-run

### RHOAI to Ocean (`rhoai` → RHDS `main`)

- **Schedule:** Daily at 00:00 UTC
- **Workflow:** [Upstream to Downstream Auto-Merge](https://github.com/red-hat-data-services/rhods-devops-infra/blob/main/.github/workflows/upstream-auto-merge.yaml) (DevOps-owned, lives in `rhods-devops-infra`)
- Merges upstream `rhoai` into RHDS `main` — these are the "Merged upstream" commits on the downstream repo
- Some paths are excluded from the sync (notably `.tekton/*`); downstream Tekton definitions are managed separately
- Because `stable` is only refreshed from `main` on Sundays and Wednesdays, and `rhoai` from `stable` daily, a merge to upstream `main` typically appears in RHDS `main` 2–5 days later depending on where it falls in the schedule

### Ocean to Release (RHDS `main` → `stable` → release branches)

From RHDS `main` onward, promotion is managed centrally by **Promotion Gates (GAP)**:

1. GAP opens a `main` → `stable` sync PR in the component repo (via the `rhods-devops-app` GitHub App) and groups all components under a Leader PR in the [gated-artifacts-promoter](https://github.com/red-hat-data-services/gated-artifacts-promoter) repository
2. Every component's Konflux build (x86_64 and arm64, P01) must pass before the batch can merge — a single failing build holds the entire batch until it is fixed or retried green
3. Once the batch passes, the sync PRs merge into RHDS `stable`, and the stable-release auto-merge (every 15 minutes) carries them to the active release branch (currently `rhoai-3.7`)

For authoritative details, see the [Promotion Gates user guide](https://github.com/red-hat-data-services/gated-artifacts-promoter/blob/main/docs/promotion-gates-user-guide.md); for live batch status, see the [Promotion Gates dashboard](https://team-tracker.apps.int.spoke.prod.us-west-2.aws.paas.redhat.com/#/system-health/promotion-gates).

## Running a Promotion Manually

Both promotion workflows support `workflow_dispatch`, so they can be triggered on-demand from the GitHub Actions UI:

1. Go to **Actions** in the repository
2. Select the desired workflow (**Promote Main to Stable** or **Promote Stable to RHOAI**)
3. Click **Run workflow**

This is useful when a fix needs to be fast-tracked without waiting for the next scheduled run.

## When a Promotion Gate Build Fails

If a MaaS component build fails during the gated promotion:

- **Where it shows up:** a red `gated-artifacts-promoter` commit status on the sync PR, an auto-created Jira ticket in the RHAI project, a Slack notification in the team channel, and the failing batch on the [Promotion Gates dashboard](https://team-tracker.apps.int.spoke.prod.us-west-2.aws.paas.redhat.com/#/system-health/promotion-gates)
- **Fix in ODH first:** the failing code should be fixed in this repository (upstream `main`), not patched downstream. Once the fix travels down to RHDS `main`, GAP picks it up automatically (the monitor re-checks builds every 30 minutes)
- **Transient failures:** comment `/retest` on the sync PR to retrigger the build. GAP also auto-retries failed builds up to 5 times per revision — retry activity appears as `/retest` comments from `rhods-ci-bot` on the sync PR
- **Escalation:** persistent infrastructure or Konflux-side failures (not code bugs) go to [#rhoai-devtestops-requests](https://redhat.enterprise.slack.com/archives/C07TF3MBMMW) (Promotion Gates request type) with the relevant PR and run links
- Keep the auto-created Jira ticket open — GAP updates it automatically and resolves it when the build passes again

## Image Tags

Each branch produces and references a specific container image tag:

| Branch | Image Tag | Built By | Manifests |
|--------|-----------|----------|-----------|
| `main` | `latest` | Tekton push pipeline (`odh-maas-*-push.yaml`) | None |
| `stable` | `odh-stable` | Tekton push pipeline (`odh-maas-*-push-stable.yaml`) | `deployment/base/maas-controller/default` |

`ai-gateway-operator` consumes the mirrored `deployment/base/maas-controller/default` (or `deployment/overlays/xks` on non-OpenShift platforms) from the `stable` branch.

## Release Notes

Release notes in `docs/content/release-notes/index.md` summarize user-visible changes for each MaaS version. Keep them concise and focused on **what changed** and **why it matters**—link to detailed docs for **how** to migrate or configure.

### What to Capture

**Always include:**
- Breaking changes with migration links
- New features and user-visible capabilities
- Critical bug fixes (security, data loss, production blockers)
- Deprecations with timeline
- Known limitations (link to detailed docs, don't duplicate)

**Defer to other docs:**
- Migration procedures → link to `docs/content/migration/`
- Configuration details → link to `docs/content/configuration-and-management/`
- Troubleshooting → link to admin/ops pages

### Process for New Releases

1. **Generate commit log:** `git log --oneline --no-merges vPREV..vNEW > /tmp/commits.txt`
2. **Categorize:** Identify breaking changes (`feat!:`), new features (`feat:`), critical fixes
3. **Draft:** Add new `## v0.X.Y` section at top of `docs/content/release-notes/index.md`
4. **Link:** Ensure breaking changes link to migration guides; home page links to latest release
5. **Validate:** Confirm all breaking changes have migration links, limitations link (not duplicate) detailed docs

**Template:**

```markdown
## v0.X.Y

**Release Date:** YYYY-MM-DD

### Breaking Changes
- **What changed:** Impact and migration link

### New Features
- Brief description with benefit

### Known Limitations
- **Title:** Brief description. See [link] for workarounds.

[Full Changelog](https://github.com/.../compare/vPREV...vNEW)
```

Release notes should fit on ~2 screens. If longer, content belongs in migration or reference docs.
