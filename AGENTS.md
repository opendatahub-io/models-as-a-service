---
alwaysApply: true
---

# Models as a Service (MaaS)

Kubernetes-native platform for managing inference model endpoints, built with Go, controller-runtime, and Gateway API.

## Repository structure

Independent Go modules — **no root `go.mod` or root `Makefile`**. Always `cd` into the correct subproject before running Go tooling.

| Directory | What it is |
|-----------|-----------|
| `maas-controller/` | Kubernetes controller (kubebuilder, controller-runtime) |
| `maas-api/` | HTTP API service (keys, tokens, subscriptions) |
| `maas-discovery/` | Tenant discovery service (multi-tenancy, ADR ODH-ADR-MS-0004) |
| `deployment/` | Kustomize manifests (base, overlays, components) |
| `docs/` | MkDocs user/admin documentation |
| `test/e2e/` | pytest-based E2E tests |
| `scripts/` | Deploy and CI helper scripts |

## CRDs

API group: `maas.opendatahub.io/v1alpha1`

Types in `maas-controller/api/maas/v1alpha1/`: **Tenant**, **MaaSModelRef**, **MaaSAuthPolicy**, **MaaSSubscription**, **ExternalModel**.

## Build and test commands

### maas-controller (from repo root)

```bash
make -C maas-controller generate manifests   # after changing api/ types or RBAC markers
make -C maas-controller verify-codegen       # verify generated code is in sync
make -C maas-controller lint                 # golangci-lint
make -C maas-controller test                 # unit tests with -race
```

### maas-api (from maas-api/)

```bash
make precommit   # adds new migrations to db/schema/migrations.sum, then lint and test
```

### maas-discovery (from maas-discovery/)

```bash
make lint
make test
make build    # full pipeline: tidy, lint, test, binary
```

### Kustomize manifests (from repo root)

```bash
./scripts/ci/validate-manifests.sh           # requires kustomize 5.7.x
```

## Codegen rule

If you change any file under `maas-controller/api/` or modify `//+kubebuilder:rbac:` markers anywhere in `maas-controller/`, you **must** run `make -C maas-controller generate manifests` and include the generated files in your commit. CI will reject PRs with stale generated code.

## Database migrations

A file in `maas-api/db/schema/` has to be safe to apply twice: the second run must change neither the schema nor the data. After an interrupted start, `maas-api` applies the last file again, also when PostgreSQL had completed it.

- Use `IF NOT EXISTS` and `IF EXISTS`, and a `WHERE` in an `UPDATE` that skips the rows it has changed before.
- Do not end the transaction in a file with `COMMIT` or `ROLLBACK`.
- CI doesn't check this yet. Run it in `maas-api/` with a PostgreSQL database: `TEST_DATABASE_URL=<url> go test -tags integration -run FilesApplyTwice ./internal/api_keys`.

## RBAC changes: parent operator repos (required)

RBAC for maas-controller is also consumed by parent operators. Any change that affects ClusterRole/Role rules, bindings, or `//+kubebuilder:rbac:` markers (including regenerated `deployment/base/maas-controller/rbac/` manifests) **must** be mirrored in both:

- https://github.com/opendatahub-io/ai-gateway-operator/
- https://github.com/opendatahub-io/opendatahub-operator

### Before opening a PR in this repo

If the developer asks an agent to create a PR and the branch includes RBAC changes:

1. **Stop and remind them** that companion PRs are required in both parent repos above.
2. Ask whether those PRs already exist (or whether the agent should help prepare them).
3. Do **not** open this repo's PR until the developer confirms how to proceed.

`.github/PULL_REQUEST_TEMPLATE.md` says how to record this in the PR description.

## Backports to `rhoai-3.x`: vendored manifests (required)

On RHOAI, maas-controller isn't deployed from this repo's manifests. ai-gateway-operator vendors `deployment/base/maas-controller` (CRDs, RBAC, the maas-controller Deployment) from a pinned commit, and a red-hat-data-services `rhoai-3.x` branch stops taking upstream merges once its release is cut. A backport that changes anything under `deployment/base/maas-controller/` therefore ships in the maas-controller image but not in the installed CRDs or Deployment until that pin moves. For example, red-hat-data-services/models-as-a-service#826 added `unlimited` to MaaSSubscription on `rhoai-3.5`, but RHOAI 3.5.5 still rejected the field because ai-gateway-operator `rhoai-3.5` pinned a MaaS commit from before it.

Such a backport **must** have a companion PR in https://github.com/red-hat-data-services/ai-gateway-operator/ against the same `rhoai-3.x` branch. It moves the MaaS pin in `hack/scripts/get-manifests.sh` to a commit that includes the backport and regenerates `config/manifests/maascontroller` from it. If the developer asks an agent to open such a backport:

1. **Stop and remind them** that the ai-gateway-operator companion PR is required.
2. Ask whether it already exists (or whether the agent should help prepare it).
3. Do **not** open the backport until the developer confirms how to proceed.

If the backport also changes RBAC, the RBAC steps above apply as well.

## Kustomize / deployment

- `deployment/base/maas-controller/default` — operator bootstrap (CRDs, RBAC, Deployment, default CRs such as `Config`). `./scripts/deploy.sh` applies `deployment/base/maas-controller/crd` first and waits **Established**, then applies this bundle unchanged (avoids CRD/CR ordering issues on install).
- `maas-api/deploy/overlays/odh` — tenant overlay rendered at runtime inside the controller container
- `deployment/base/maas-controller/default/params.env` — build-time defaults; runtime values come from ODH's environment variables
- The controller image embeds `maas-api/deploy`, `deployment/base/maas-api`, components, and policies via Dockerfile COPY

When editing Kustomize files, always run `./scripts/ci/validate-manifests.sh` before committing.

## Pull requests

Before you write a PR title or description, read `.github/PULL_REQUEST_TEMPLATE.md`. Its comments are the rules: follow them, then delete every one. `.github/PR_DESCRIPTION_EXAMPLES.md` shows the right size.

If the branch includes RBAC changes, follow **RBAC changes: parent operator repos** above before you open the PR. If it is a backport to `rhoai-3.x` that changes `deployment/base/maas-controller/`, follow **Backports to `rhoai-3.x`** above.

After creating a PR, immediately add a comment with `@coderabbitai review` to trigger automated code review.

## Testing conventions

- Go tests use `testing` + `gomega` or `testify` — match the style of the package you're editing.
- Behaviour that needs a real API server (defaulting, update strategies, server-side apply) is covered by Ginkgo specs on envtest: `maas-controller/pkg/testing` starts it, a `fixture` package next to the specs builds inputs, and `make test` downloads the binaries (plain `go test` skips these specs).
- E2E tests are pytest under `test/e2e/tests/`.
- New functionality must include tests.

### E2E wait timeouts

Defaults live in `test/e2e/tests/test_helper.py` (and optional `E2E_*` env overrides / `run_e2e_tests.sh` parallel exports). When calling `_wait_*` helpers:

- **Do not pass `timeout=`** unless the value is **greater** than that helper’s default.
- Every increasing override **must** have a one-line comment on the call explaining why the default is insufficient (e.g. Limitador backlog, dual-model bootstrap).
- **Never** override to shorten a wait. If a shorter bound is truly required, change the helper default (or use a different helper) instead of a call-site decrease.
- **New shared E2E timeout env vars** (`E2E_*`): read them once into a module-level constant at the top of the helper module (see `multitenancy_helpers.GATEWAY_PROGRAMMED_TIMEOUT`), and add a row to the env table in `test/e2e/README.md`.

## Documentation policy

- **Search before writing.** Before creating or updating any doc, search `docs/content/` and existing markdown files for overlapping content. If the topic is already covered, update that file — do not create a new one.
- **One source of truth.** Never duplicate information across files. Link to the canonical location instead of repeating content.
- **Update, don't duplicate.** If a feature changes behavior already documented somewhere, find and update that section in place.
- **No shadow docs.** Do not create parallel docs (e.g., a new `docs/content/foo.md` when `docs/content/advanced-administration/foo.md` already exists, or a root-level `*.md` that restates what's in `docs/`).

## Things to never do

- Do not create a root-level `go.mod` or `Makefile`.
- Do not guess image tags, registry paths, or namespace names — ask or check `params.env` and `params.go`.
- Do not edit `zz_generated.deepcopy.go` or CRD YAML by hand — always regenerate.
- Do not create a new doc file without first confirming no existing file covers the same topic.

