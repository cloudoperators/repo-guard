# GithubOrganizationRuleset CRD

`GithubOrganizationRuleset` is a **namespace-scoped** resource that manages an organization-level repository ruleset in GitHub. It maps directly to [GitHub organization rulesets](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/about-rulesets) and ensures the desired state is continuously reconciled.

## Example

```yaml
apiVersion: repo-guard.cloudoperators.dev/v1
kind: GithubOrganizationRuleset
metadata:
  name: com--greenhouse-sandbox--require-pr-review
  namespace: default
  labels:
    repo-guard.cloudoperators.dev/addRuleset: "true"
    repo-guard.cloudoperators.dev/removeRuleset: "false"  # orphan on deletion
spec:
  github: com
  organization: greenhouse-sandbox
  name: require-pr-review
  target: branch
  enforcement: active
  conditions:
    refName:
      include:
        - "~DEFAULT_BRANCH"
    repositoryName:
      include:
        - "~ALL"
      exclude:
        - "sandbox-*"
  rules:
    pullRequest:
      requiredApprovingReviewCount: 1
      dismissStaleReviewsOnPush: true
      requireCodeOwnerReview: false
      requireLastPushApproval: true
      requiredReviewThreadResolution: false
    deletion: true
    nonFastForward: true
```

## Spec Fields

| Field | Type | Required | Description |
|---|---|---|---|
| `github` | string | Yes | Name of the `Github` (cluster-scoped) resource to use for API access. |
| `organization` | string | Yes | GitHub organization slug. |
| `name` | string | Yes | Human-readable name of the ruleset in GitHub. If a ruleset with this name already exists it will be **adopted** (no recreation). |
| `target` | string | No | Kind of resource the ruleset applies to. One of `branch`, `tag`, `push`, `repository`. Defaults to `branch`. |
| `enforcement` | string | Yes | One of `active`, `evaluate`, or `disabled`. |
| `bypassActors` | []BypassActor | No | Actors that may bypass this ruleset. |
| `conditions` | Conditions | No | Narrows which refs and repositories this ruleset applies to. |
| `rules` | Rules | No | Enforcement rules. |
| `repositorySelector` | RepositorySelector | No | Opt-in **fact-based** repository targeting. When set, the controller computes `conditions.repositoryName.include` itself from gathered repository facts instead of a static list. Mutually exclusive with a non-empty `conditions.repositoryName.include` (rejected at admission). See [Fact-based repository selection](#fact-based-repository-selection). |

### BypassActor

| Field | Type | Description |
|---|---|---|
| `actorId` | integer | GitHub numeric ID of the team or app. Omit (or set 0) for `DeployKey`. |
| `actorType` | string | One of `Integration`, `OrganizationAdmin`, `RepositoryRole`, `Team`, `DeployKey`. |
| `bypassMode` | string | One of `always`, `pull_request`. |

### Conditions

| Field | Type | Description |
|---|---|---|
| `refName` | RefCondition | Filters which branches or tags the ruleset targets. |
| `repositoryName` | RepositoryNameCondition | Filters which repositories in the organization the ruleset applies to. |

#### RefCondition

| Field | Type | Description |
|---|---|---|
| `include` | []string | Ref patterns to include (e.g. `~DEFAULT_BRANCH`, `refs/heads/main`). |
| `exclude` | []string | Ref patterns to exclude. |

#### RepositoryNameCondition

| Field | Type | Description |
|---|---|---|
| `include` | []string | Repository name patterns to include. Use `~ALL` for all repositories. |
| `exclude` | []string | Repository name patterns to exclude. |
| `protected` | bool | Prevent matching repositories from being renamed (does not restrict matching to already-protected repositories). |

### Rules

| Field | Type | Description |
|---|---|---|
| `creation` | bool | Prevent creating matching refs. |
| `update` | bool | Prevent updating matching refs. |
| `deletion` | bool | Prevent deleting matching refs. |
| `requiredLinearHistory` | bool | Prevent merge commits on matching refs. |
| `requiredSignatures` | bool | Require signed commits. |
| `nonFastForward` | bool | Prevent force pushes to matching refs. |
| `pullRequest` | PullRequestRuleParameters | Enable pull request rules. |

#### PullRequestRuleParameters

| Field | Type | Description |
|---|---|---|
| `dismissStaleReviewsOnPush` | bool | Dismiss approvals when new commits are pushed. |
| `requireCodeOwnerReview` | bool | Require a code owner to approve the PR. |
| `requireLastPushApproval` | bool | Require approval of the most recent push. |
| `requiredApprovingReviewCount` | integer | Number of required approvals (0–10). |
| `requiredReviewThreadResolution` | bool | Require all review threads to be resolved. |

## Status Fields

| Field | Type | Description |
|---|---|---|
| `rulesetId` | integer | GitHub numeric ID of the managed ruleset. Set once created or adopted. |
| `installationId` | integer | GitHub App installation ID, persisted so the deletion path works even if the `GithubOrganization` CR is removed first. |
| `observedGeneration` | integer | The `.metadata.generation` of the spec that was last successfully reconciled. |
| `state` | string | One of `Pending`, `Ready`, `Failed`. |
| `message` | string | Human-readable description of the last reconciliation result. |
| `lastSyncTime` | timestamp | Time of the most recent completed reconcile attempt (Ready or dryRun). Used by TTL scheduling. |
| `conditions` | []Condition | Standard Kubernetes conditions. The `Ready` condition is set on each reconcile. |
| `matchedRepositoryCount` | integer | Number of repositories the selector included on the last reconcile. Only set when `spec.repositorySelector` is configured. |
| `undeterminedRepositoryCount` | integer | Number of repositories that could not be classified on the last fact scan (the fail-safe fallback was applied — they were included). Only set when `spec.repositorySelector` is configured. |
| `lastFactScanTime` | timestamp | Time repository facts were last gathered **live** (as opposed to served from the in-memory cache). Only set when `spec.repositorySelector` is configured. |

## Fact-based repository selection

By default `conditions.repositoryName.include` is a **static** list you maintain by hand.
Set `spec.repositorySelector` instead and the controller **computes** that include list on
every reconcile from facts it gathers live about each repository in the organization (its
languages, security settings, dependency-updater config, CodeQL/GHAS state). A new repo
that matches the policy is picked up automatically; a repo that no longer matches is
dropped — no manual edit to the CR.

The selector and a non-empty static `conditions.repositoryName.include` are **mutually
exclusive**: setting both is rejected at admission (one source of truth). `refName` and
`repositoryName.protected` are unaffected and still apply.

### Predicate tree

`spec.repositorySelector.match` is a tree of boolean conditions evaluated against each
repository's facts. Every node sets **exactly one** of `allOf`, `anyOf`, `not`, or
`predicate` (enforced at admission):

| Node | Meaning |
|---|---|
| `predicate: <name>` | Leaf: true when the named fact holds for the repository. |
| `allOf: [ ... ]` | True when **every** child node is true (AND). Max 8 children. |
| `anyOf: [ ... ]` | True when **any** child node is true (OR). Max 8 children. |
| `not: <node>` | True when the child subtree is false (full-subtree negation). |

Available predicates:

| Predicate | True when the repository… |
|---|---|
| `is_code` | contains source code (has a detected programming language, not docs/config only). |
| `archived` | is archived. |
| `has_dep_updater` | has a dependency updater configured (Renovate or Dependabot). |
| `secret_scanning` | has secret scanning enabled. |
| `ghas_enabled` | has GitHub Advanced Security enabled. |
| `hyperspace_review` | has the Hyperspace review bot installed. |
| `codeql` | has CodeQL code scanning configured. |

**Depth is capped at 4 nesting levels.** This is a deliberate limit: Kubernetes validates
CRDs with a finite, acyclic OpenAPI schema, so a self-referential predicate type is not
representable — each level is a distinct type referencing the next. Current policies are
depth ≤3; 4 leaves headroom. A tree deeper than 4 is rejected at admission.

Example — all code repositories that lack a dependency updater:

```yaml
spec:
  repositorySelector:
    match:
      allOf:
        - predicate: is_code
        - not:
            predicate: has_dep_updater
    exclude:
      - legacy-sandbox
```

### RepositorySelector fields

| Field | Type | Required | Description |
|---|---|---|---|
| `match` | RepoCondition | Yes | Root of the predicate tree (see above). |
| `exclude` | []string | No | Repository names that are **never** included, even by the fail-safe fallback for an unclassifiable repo. Max 2000 entries. |
| `maxTargets` | integer | No | Refuse to write an include list larger than this (beyond it, a name-list is the wrong targeting tool). `0` ⇒ controller default `1500`. |
| `dropThresholdPercent` | integer (0–100) | No | Refuse a recompute that would remove more than this percentage of the current include list (guards against a bad scan wiping real members). `0` ⇒ default `20`. Override with the `forceRulesetTargets` label. |

### Fail-safe and guards

- **Unclassifiable repository**: if facts for a repository cannot be gathered (a probe
  returns a transient error), it is **included** (fail-safe — keep enforcement on) and
  counted in `status.undeterminedRepositoryCount`, unless it is in `exclude`.
- **Empty-scan guard**: a scan that returns zero repositories is refused (a PUT would wipe
  the include list) unless the `forceRulesetTargets` label is `"true"`.
- **Drop-ratchet guard**: a recompute removing more than `dropThresholdPercent` of the
  current members is refused unless `forceRulesetTargets` is `"true"`.
- A context cancellation mid-scan is fatal (fail-closed) — the reconcile is torn down
  rather than marking every unscanned repo fail-safe on partial data.
- A guard breach or a hard gather error puts the CR in `Failed` state (`failedTTL` governs
  retry); a transient GitHub rate-limit during gathering requeues (not `Failed`).

### Required GitHub App permissions

The fact probes read organization and repository metadata. The GitHub App backing the
`Github` resource must grant these **read** scopes in addition to the Administration
(write) scope the ruleset management already requires:

| Scope | Used for |
|---|---|
| Repository **Metadata** (read) | Listing the organization's repositories and their basic attributes (archived, visibility). |
| Repository **Contents** (read) | Probing for dependency-updater config and Hyperspace review markers. |
| **Code scanning alerts** / **Security events** (read) | Detecting CodeQL / code scanning configuration. |
| Repository **Administration** (read) | Reading the `security_and_analysis` block (secret scanning, GHAS). |

Absent a scope, the corresponding probe fails and the repository is treated as
**unclassifiable** (fail-safe-included and counted in `undeterminedRepositoryCount`) — the
selector never silently drops a repository because of a missing permission.

### Fact-scan cadence

Facts are cached in-memory per organization and re-gathered live only when the cache entry
is older than the `factScanTTL` label (floored at 1h; default 1h). This is independent of
`completedTTL`, which governs how often the (now computed) spec is re-pushed to GitHub. Two
CRs targeting the same organization share one cache entry, so the org scan runs once per
`factScanTTL` window rather than once per CR.

## Lifecycle

1. **Create**: On first reconcile the controller lists existing rulesets. If one with the declared `name` and `Organization` source exists it is **adopted** (its ID is stored in `status.rulesetId`) without recreation. Otherwise a new ruleset is created.
2. **Update**: On every subsequent reconcile the controller calls GitHub's update API to keep the ruleset in sync with the spec.
3. **Delete**: A finalizer (`repo-guard.cloudoperators.dev/ruleset`) prevents the CR from being garbage collected until the controller successfully removes the ruleset from GitHub (or the `removeRuleset` label is `"false"`, in which case the finalizer is removed without calling GitHub).

## Behaviour Labels

Labels on the CR control mutation and lifecycle behaviour. These are set by the Helm chart and can also be applied manually.

| Label | Values | Controller default (label absent) | Helm chart default | Description |
|---|---|---|---|---|
| `repo-guard.cloudoperators.dev/addRuleset` | `"true"` / `"false"` | `"true"` (active management) | `"false"` (opt-in) | When `"false"` the controller skips create and update operations and marks the CR Ready without touching GitHub. |
| `repo-guard.cloudoperators.dev/removeRuleset` | `"true"` / `"false"` | `"true"` (delete on removal) | `"false"` (orphan) | When `"false"` the controller removes the finalizer on CR deletion without deleting the ruleset from GitHub (orphan). |
| `repo-guard.cloudoperators.dev/dryRun` | `"true"` / `"false"` | `"false"` | `"false"` | When `"true"` all GitHub mutations (create, update, delete) are skipped. The CR reaches Ready state without any API calls. |
| `repo-guard.cloudoperators.dev/completedTTL` | duration string (e.g. `"72h"`) | unset | `"72h"` | When set, the controller re-reconciles (drift-corrects) the ruleset after this duration. Uses `status.lastSyncTime` as the clock so consecutive same-state reconciles each get a fresh full interval. |
| `repo-guard.cloudoperators.dev/failedTTL` | duration string (e.g. `"24h"`) | unset | `"24h"` | When set and the CR is in `Failed` state, the controller retries on a fixed schedule instead of exponential backoff. |
| `repo-guard.cloudoperators.dev/factScanTTL` | duration string (e.g. `"6h"`) | `"1h"` (the floor) | unset | Only meaningful with `spec.repositorySelector`. How often repository facts are re-gathered live. Clamped up to a 1h floor so a tiny value cannot hammer the GitHub API. Independent of `completedTTL`. |
| `repo-guard.cloudoperators.dev/forceRulesetTargets` | `"true"` / `"false"` | `"false"` | unset | Only meaningful with `spec.repositorySelector`. When `"true"` the empty-scan and drop-ratchet guards are bypassed, allowing a large removal or a zero-repo result to be written. Use only to recover from a deliberate policy change. |

> **Controller vs Helm defaults**: When labels are absent the controller behaves as if `addRuleset="true"` and `removeRuleset="true"` — manually applied CRs without these labels will actively manage and delete GitHub rulesets. The Helm chart flips both to `"false"` as a safe default so operators must explicitly opt in. Always set these labels when applying CRs outside Helm.

## Prerequisites

The namespace must contain a `GithubOrganization` CR named `<github>--<organization>` (e.g. `com--greenhouse-sandbox`). The controller reads the `installationID` from that CR.

## Helm Chart Configuration

Rulesets are declared under each organization entry in `values.yaml` using the `rulesets` key. The `addRuleset` and `removeRuleset` defaults can be set at org level and overridden per ruleset.

```yaml
githubOrganizations:
  - github: wdf
    organization: sap-cloud-infrastructure
    installationID: 7731
    # Opt in to active management for all rulesets in this org.
    # Per-ruleset addRuleset/removeRuleset override these.
    addRuleset: "true"
    removeRuleset: "true"
    rulesets:
      - name: Protect default branch
        target: branch          # branch | tag | push | repository (default: branch)
        enforcement: active     # active | evaluate | disabled (default: active)
        # addRuleset: "true"    # inherits org-level "true" above
        # removeRuleset: "false" # override: orphan this specific ruleset on deletion
        # dryRun: "false"       # "true": log but skip all GitHub mutations
        # ttl:
        #   completed: "72h"    # re-reconcile after this duration when Ready
        #   failed: "24h"       # retry after this duration when Failed
        conditions:
          refName:
            include:
              - "~DEFAULT_BRANCH"
          repositoryName:
            include:
              - "~ALL"
        rules:
          deletion: true
          nonFastForward: true
          requiredSignatures: true
          pullRequest:
            dismissStaleReviewsOnPush: true
            requireCodeOwnerReview: false
            requireLastPushApproval: true
            requiredApprovingReviewCount: 1
            requiredReviewThreadResolution: false
```

The Helm chart generates a `GithubOrganizationRuleset` CR named `<github>--<organization>--<ruleset-name-slug>` (e.g. `wdf--sap-cloud-infrastructure--protect-default-branch`) for each entry.

`bypassActors` is also supported:

```yaml
rulesets:
  - name: Protect main
    enforcement: active
    addRuleset: "true"
    bypassActors:
      - actorType: OrganizationAdmin
        bypassMode: always
      - actorId: 12345      # GitHub numeric team ID
        actorType: Team
        bypassMode: pull_request
    conditions:
      refName:
        include:
          - "~DEFAULT_BRANCH"
    rules:
      deletion: true
```
