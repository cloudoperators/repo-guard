[![REUSE status](https://api.reuse.software/badge/github.com/cloudoperators/repo-guard)](https://api.reuse.software/info/github.com/cloudoperators/repo-guard)
[![CI](https://github.com/cloudoperators/repo-guard/actions/workflows/ci.yaml/badge.svg)](https://github.com/cloudoperators/repo-guard/actions/workflows/ci.yaml)
[![Nightly](https://github.com/cloudoperators/repo-guard/actions/workflows/nightly.yaml/badge.svg)](https://github.com/cloudoperators/repo-guard/actions/workflows/nightly.yaml)
# Repo Guard

Repo Guard automates GitHub organization management using Kubernetes Custom Resources (CRDs).

It reconciles teams, team memberships, repository permissions, and organization ownership, sourcing members from pluggable providers (Greenhouse, LDAP, HTTP, Static, etc.).

## Architecture

```mermaid
flowchart LR
    direction TB
    subgraph crds[Custom Resources]
      G[(Github)]
      GO[(GithubOrganization)]
      GT[(GithubTeam)]
      GTR[(GithubTeamRepository)]
      GAL[(GithubAccountLink)]
      LDAP[(LDAPGroupProvider)]
      CLDAP[(ClusterLDAPGroupProvider)]
      GEMP[(GenericExternalMemberProvider)]
      CGEMP[(ClusterGenericExternalMemberProvider)]
      SMP[(StaticMemberProvider)]
      CSMP[(ClusterStaticMemberProvider)]
    end

    subgraph ctrl[Controllers]

      C_G[Github Controller]
      C_GO[GithubOrganization Controller]
      C_GT[GithubTeam Controller]
      C_GAL[GithubAccountLink Controller]
      C_LDAP[LDAP/AD Provider Controller]
      C_GEMP[Generic HTTP Provider Controller]
      C_SMP[Static Provider Controller]
    end

  subgraph providers[Member Sources]
    Greenhouse[(Greenhouse Team CRD)]
    LDAPSrv[(LDAP/AD)]
    HTTP[(Generic HTTP JSON API)]
    Static[(Static list in CRD)] 
  end

  GitHub[(GitHub Cloud / Enterprise)]

  %% Wiring
  G --> C_G
  GO --> C_GO
  GT --> C_GT
  GTR --> C_GO
  GAL --> C_GAL
  LDAP --> C_LDAP
  CLDAP --> C_LDAP
  GEMP --> C_GEMP
  CGEMP --> C_GEMP
  SMP --> C_SMP
  CSMP --> C_SMP

  C_GT -->|resolves members| Greenhouse
  C_GT -->|resolves members| C_LDAP
  C_GT -->|resolves members| C_GEMP
  C_GT -->|resolves members| C_SMP
 

  C_LDAP --> LDAPSrv
  C_GEMP --> HTTP
  C_SMP --> Static

  C_GT -->|manage members| GitHub
  C_GO -->|manage org owners, teams, repo & team permissions| GitHub
```


## Custom Resources Overview

The operator defines the following CRDs (all under apiVersion: repo-guard.cloudoperators.dev/v1):

### Cluster Scoped
- [`Github`](api/v1/github_types.go): Connection to a GitHub App installation (base URL, API URL, app ID, secret). Secrets are looked up in the operator's namespace.
- [`GithubAccountLink`](api/v1/githubaccountlink_types.go): Global mapping of an internal user identity (e.g., employee ID) to a GitHub user ID and handles multi-organization email verification.
- `ClusterLDAPGroupProvider`, `ClusterGenericExternalMemberProvider`, `ClusterStaticMemberProvider`: Shared identity sources accessible from all namespaces. Provider-related secrets are looked up in the operator's namespace.

### Namespace Scoped
- [`GithubOrganization`](api/v1/githuborganization_types.go): Represents a GitHub organization. References a `Github` resource by name.
- [`GithubTeam`](api/v1/githubteam_types.go): Desired GitHub team with a member provider. Supports referencing both namespaced and cluster-wide providers.
- [`GithubTeamRepository`](api/v1/githubteamrepository_types.go): Overrides/exception list for repository-to-team permission assignments.
- [`GithubOrganizationRuleset`](docs/crds/github-organization-ruleset.md): Manages an organization-level repository ruleset in GitHub. Repository targeting is either a static name list or, opt-in, [computed from gathered repository facts](docs/crds/github-organization-ruleset.md#fact-based-repository-selection) (languages, security settings, dependency updaters). Fact-based selection needs extra **read** scopes on the GitHub App — Metadata, Contents, Code scanning alerts, and Administration — see the CRD doc.
- [`LDAPGroupProvider`](api/v1/ldapgroupprovider_types.go), [`GenericExternalMemberProvider`](api/v1/genericexternalmemberprovider_types.go), [`StaticMemberProvider`](api/v1/staticmemberprovider_types.go): Namespace-private identity sources.


## Resource Relationships

```mermaid
graph TD
  G[Github] -->|owns| GO[GithubOrganization]
  GO -->|owns| GT[GithubTeam]
  GO -->|reads| GTR[GithubTeamRepository]
  GT -->|resolves members | Greenhouse[Greenhouse Team]
  GT -->|resolves members via| LDAP[LDAPGroupProvider]
  GT -->|resolves members via| GEMP[Generic HTTP Provider]
  GT -->|resolves members via| SMP[StaticMemberProvider]
  GAL[GithubAccountLink] -->|maps internal -> github| GT
  GT -->|resolves members via| CLDAP[ClusterLDAPGroupProvider]
  GT -->|resolves members via| CGEMP[ClusterGeneric HTTP Provider]
  GT -->|resolves members via| CSMP[ClusterStaticMemberProvider]
```

## How Reconciliation Works

```mermaid
sequenceDiagram
  participant User as You (apply CRDs)
  participant K8s as Kubernetes API
  participant Ctrl as Controllers
  participant GH as GitHub
  User->>K8s: Apply Github, GithubOrganization, Team, Providers
  K8s-->>Ctrl: Watch events
  Ctrl->>Ctrl: Resolve members (Greenhouse/LDAP/HTTP/Static)
  Ctrl->>GH: Ensure team exists + membership set
  Ctrl->>GH: Ensure repo permissions (defults + GithubTeamRepository)
  Ctrl->>GH: Ensure org owners
```


## End‑to‑End Walkthrough

1. Create a [`Github`](api/v1/github_types.go) resource for your GitHub App installation (Cluster Scoped):
   ```yaml
   apiVersion: repo-guard.cloudoperators.dev/v1
   kind: Github
   metadata:
     name: com # Cluster scoped, no namespace
   spec:
     webURL: https://github.com
     v3APIURL: https://api.github.com
     integrationID: 420328
     clientUserAgent: greenhouse-repo-guard
     secret: github-com-secret # Secret must be in the operator's namespace
   ```

2. Define the [`GithubOrganization`](api/v1/githuborganization_types.go) (Namespace Scoped) with required spec and enable actions with labels:
   ```yaml
   apiVersion: repo-guard.cloudoperators.dev/v1
   kind: GithubOrganization
   metadata:
     name: com--greenhouse-sandbox
     namespace: default
     labels:
       repo-guard.cloudoperators.dev/addTeam: "true"
       repo-guard.cloudoperators.dev/removeTeam: "true"
       repo-guard.cloudoperators.dev/addOrganizationOwner: "true"
       repo-guard.cloudoperators.dev/removeOrganizationOwner: "true"
       repo-guard.cloudoperators.dev/addRepositoryTeam: "true"
       repo-guard.cloudoperators.dev/removeRepositoryTeam: "true"
       repo-guard.cloudoperators.dev/dryRun: "false"
   spec:
     github: com
     organization: greenhouse-sandbox
     organizationOwnerTeams:
     - org-admins
     defaultPublicRepositoryTeams:
     - team: public-pull-team
       permission: pull
     - team: public-push-team
       permission: push
     - team: public-admin-team
       permission: admin
     defaultPrivateRepositoryTeams:
     - team: private-pull-team
       permission: pull
     - team: private-push-team
       permission: push
     - team: private-admin-team
       permission: admin
     installationID: 43715277
   ```

3. Create member providers and then you can refer to them in `GitHubTeam` resources:
    - [`LDAPGroupProvider`](api/v1/ldapgroupprovider_types.go) (Namespace Scoped):
    ```yaml
    apiVersion: repo-guard.cloudoperators.dev/v1
    kind: LDAPGroupProvider
    metadata:
      name: engineering-ldap
      namespace: default
    spec:
      host: ldap.example.com:636
      baseDN: dc=example,dc=com
      secret: ldap-bind-secret
    ```
   Secret for LDAP bind:
    ```yaml
    apiVersion: v1
    kind: Secret
    metadata:
      name: ldap-bind-secret
      namespace: default
    stringData:
      bindDN: "cn=bind,dc=example,dc=com"
      bindPW: "super-secret"
    ```

    - [`ClusterLDAPGroupProvider`](api/v1/ldapgroupprovider_types.go) (Cluster Scoped):
    ```yaml
    apiVersion: repo-guard.cloudoperators.dev/v1
    kind: ClusterLDAPGroupProvider
    metadata:
      name: shared-ldap
    spec:
      host: ldap.global.com:636
      baseDN: dc=global,dc=com
      secret: ldap-global-secret # Secret must be in the operator's namespace
    ```

    - [`ClusterStaticMemberProvider`](api/v1/staticmemberprovider_types.go) (Cluster Scoped):
    ```yaml
    apiVersion: repo-guard.cloudoperators.dev/v1
    kind: ClusterStaticMemberProvider
    metadata:
      name: global-static
    spec:
      groups:
        - group: admins
          members:
            - superuser
    ```

    - [`GenericExternalMemberProvider`](api/v1/genericexternalmemberprovider_types.go) (HTTP, Namespace Scoped):
    ```yaml
    apiVersion: repo-guard.cloudoperators.dev/v1
    kind: GenericExternalMemberProvider
    metadata:
      name: http-eng
      namespace: default
    spec:
      endpoint: https://api.example.com/members
      secret: http-cred
      resultsField: results
      idField: id
      paginated: true
      totalPagesField: total_pages
      pageParam: page
    ```
   Secret for HTTP provider (Basic Auth):
    ```yaml
    apiVersion: v1
    kind: Secret
    metadata:
      name: http-cred
      namespace: default
    stringData:
      username: "api-user"
      password: "api-pass"
    ```

   Secret for HTTP provider (OAuth2):
    ```yaml
    apiVersion: v1
    kind: Secret
    metadata:
      name: http-oauth-cred
      namespace: default
    stringData:
      username: "GITHUB-GUARD"
      password: "password"
      client_id: "JgDxEDTXp4i4..."
      client_secret: "QpRex0w4NUTR..."
    ```
    - [`ClusterGenericExternalMemberProvider`](api/v1/genericexternalmemberprovider_types.go) (HTTP, Cluster Scoped):
    ```yaml
    apiVersion: repo-guard.cloudoperators.dev/v1
    kind: ClusterGenericExternalMemberProvider
    metadata:
      name: global-http
    spec:
      endpoint: https://api.global.com/members
      secret: http-global-secret # Secret must be in the operator's namespace
      resultsField: results
      idField: id
    ```

    - [`StaticMemberProvider`](api/v1/staticmemberprovider_types.go) (Namespace Scoped):
    ```yaml
    apiVersion: repo-guard.cloudoperators.dev/v1
    kind: StaticMemberProvider
    metadata:
      name: static-seed
      namespace: default
    spec:
      groups:
        - group: any
          members:
            - johndoe
            - janedoe
    ```

4. Define a `GithubTeam` (Namespace Scoped) and choose one membership source. Labels control add/remove operations:
  ```yaml
  apiVersion: repo-guard.cloudoperators.dev/v1
  kind: GithubTeam
  metadata:
    name: com--greenhouse-sandbox--eng
    namespace: default
    labels:
      repo-guard.cloudoperators.dev/addUser: "true"
      repo-guard.cloudoperators.dev/removeUser: "true"
  spec:
    github: com
    organization: greenhouse-sandbox
    team: eng
    # Greenhouse (no externalMemberProvider)
    # greenhouseTeam: engineering

    # Alternative sources
    # Option A: Namespaced LDAP provider
    # externalMemberProvider:
    #   ldap:
    #     provider: engineering-ldap
    #     group: cn=eng,ou=groups,dc=example,dc=com

    # Option B: Cluster-scoped LDAP provider
    # externalMemberProvider:
    #   ldap:
    #     kind: ClusterLDAPGroupProvider
    #     provider: shared-ldap
    #     group: cn=shared,ou=groups,dc=global,dc=com

    # Option C: Cluster-scoped Static provider
    # externalMemberProvider:
    #   static:
    #     kind: ClusterStaticMemberProvider
    #     provider: global-static
    #     group: admins

    # Option D: Namespaced HTTP provider
    # externalMemberProvider:
    #   genericHTTP:
    #     provider: http-eng
    #     group: results

    # Option E: Cluster-scoped HTTP provider
    # externalMemberProvider:
    #   genericHTTP:
    #     kind: ClusterGenericExternalMemberProvider
    #     provider: global-http
    #     group: results

    # Option F: Static members
    # externalMemberProvider:
    #   static:
    #     provider: static-seed
    #     group: any
  ```

5. Add exceptions/overrides with [`GithubTeamRepository`](api/v1/githubteamrepository_types.go) (Namespace Scoped):
  ```yaml
  apiVersion: repo-guard.cloudoperators.dev/v1
  kind: GithubTeamRepository
  metadata:
    name: com--greenhouse-sandbox--eng--overrides
    namespace: default
  spec:
    github: com
    organization: greenhouse-sandbox
    team: eng
    repository:
      - greenhouse-secret
    permission: pull
  ```

6. Map internal identities to GitHub with [`GithubAccountLink`](api/v1/githubaccountlink_types.go) (Cluster Scoped):
  ```yaml
  apiVersion: repo-guard.cloudoperators.dev/v1
  kind: GithubAccountLink
  metadata:
    name: com-jdoe # Cluster scoped
  spec:
    userID: jdoe
    githubUserID: "2042059"
    github: com
  ```

## Labels reference

These labels control the behavior of the controllers. Unless specified otherwise, labels live under `metadata.labels` of the corresponding CRD instance.

GithubOrganization labels:

| Key | Allowed values | Description | Default |
| --- | --- | --- | --- |
| `repo-guard.cloudoperators.dev/addOrganizationOwner` | "true"/"false" | Allows the controller to add missing organization owners. If not set to "true", add operations are skipped. | Disabled (must be "true" to add) |
| `repo-guard.cloudoperators.dev/removeOrganizationOwner` | "true"/"false" | Allows the controller to remove extra organization owners. If not set to "true", remove operations are skipped. | Disabled (must be "true" to remove) |
| `repo-guard.cloudoperators.dev/addTeam` | "true"/"false" | Allows the controller to create missing teams defined by policy. | Disabled (must be "true" to add) |
| `repo-guard.cloudoperators.dev/removeTeam` | "true"/"false" | Allows the controller to remove teams that are out of policy. | Disabled (must be "true" to remove) |
| `repo-guard.cloudoperators.dev/addRepositoryTeam` | "true"/"false" | Allows setting default team permissions on repositories. | Disabled (must be "true" to add) |
| `repo-guard.cloudoperators.dev/removeRepositoryTeam` | "true"/"false" | Allows removing default team permissions from repositories. | Disabled (must be "true" to remove) |
| `repo-guard.cloudoperators.dev/removeOrganizationMember` | "true"/"dryRun"/"false" | Allows the controller to remove org members who are not in any GitHub team. Use `"dryRun"` to calculate and preview pending removals in `.status` without executing them. All team-member lists must be fetched successfully; if any single fetch fails (non-rate-limit error), no removals are generated (safety rail). If the organization has no teams, no removals are generated either. See `spec.protectedMembers` to exempt specific logins. | Disabled (must be "true" to remove) |
| `repo-guard.cloudoperators.dev/removeRepositoryDirectCollaborator` | "true"/"dryRun"/"false" | Allows the controller to remove all direct repository collaborators, so that repository access is managed exclusively through teams. Use `"dryRun"` to calculate and preview pending removals in `.status` without executing them. Org owners and `spec.protectedMembers` logins are exempt. | Disabled (must be "true" to remove) |
| `repo-guard.cloudoperators.dev/dryRun` | "true"/"false" | When "true", no changes are made on GitHub; status shows planned operations. | "false" |
| `repo-guard.cloudoperators.dev/cleanOperations` | "complete"/"failed" | When in dryRun, set to "complete" to purge completed operations from status, or "failed" to purge failed ones. The label is removed automatically after cleanup. | Not set |
| `repo-guard.cloudoperators.dev/failedTTL` | Go duration (e.g., 1h, 30m) | Automatically clears failed operations and failed status after the duration since last status timestamp. | Not set |
| `repo-guard.cloudoperators.dev/completedTTL` | Go duration (e.g., 24h) | Automatically clears completed operations after the duration since last status timestamp. | Not set |
| `repo-guard.cloudoperators.dev/forceReconcile` | "true" | When set to "true", the controller clears the status subresource and immediately requeues reconciliation (bypassing any rate-limit/failed holdoff). The label is removed automatically after processing. | Not set |

Note: GithubOrganization also supports the annotation `repo-guard.cloudoperators.dev/skipDefaultRepositoryTeams` to skip applying default team permissions on a comma-separated list of repositories.

Note: `spec.protectedMembers` (a list of GitHub logins) exempts specific accounts from both `removeOrganizationMember` and `removeRepositoryDirectCollaborator`. Use it to protect bot accounts, the GitHub App installation user, and any emergency escape-hatch accounts.

GithubTeam labels:

| Key | Allowed values | Description | Default |
| --- | --- | --- | --- |
| `repo-guard.cloudoperators.dev/addUser` | "true"/"false" | Controls add member operations. If set to "false" the controller will skip adding users; if unset or "true" adds are allowed. | Allowed if unset; set "false" to disable |
| `repo-guard.cloudoperators.dev/removeUser` | "true"/"false" | Controls remove member operations. If set to "false" the controller will skip removing users; if unset or "true" removes are allowed. | Allowed if unset; set "false" to disable |
| `repo-guard.cloudoperators.dev/dryRun` | "true"/"false" | When "true", no member changes are made on GitHub; status shows planned operations. | "false" |
| `repo-guard.cloudoperators.dev/disableInternalUsernames` | "true"/"false" | When "true", members where GreenhouseID == GithubUsername are filtered out (avoids using internal IDs externally). | "false" |
| `repo-guard.cloudoperators.dev/require-verified-domain-email` | <domain> | When set, only members with a verified email under this domain (as reported in their `GithubAccountLink` multi-org results) are allowed. | Not set |
| `repo-guard.cloudoperators.dev/failedTTL` | Go duration | Clears failed operations and error after the duration since last status timestamp. | Not set |
| `repo-guard.cloudoperators.dev/completedTTL` | Go duration | Clears completed operations after the duration since last status timestamp. | Not set |
| `repo-guard.cloudoperators.dev/notfoundTTL` | Go duration | Clears operations in "notfound" state after the duration since last status timestamp. | Not set |
| `repo-guard.cloudoperators.dev/skippedTTL` | Go duration | Clears operations in "skipped" state after the duration since last status timestamp. | Not set |
| `repo-guard.cloudoperators.dev/forceReconcile` | "true" | When set to "true", the controller clears the status subresource and immediately requeues reconciliation (bypassing any rate-limit/failed holdoff). The label is removed automatically after processing. | Not set |

GithubAccountLink labels & annotations:

| Key | Allowed values | Description | Default |
| --- | --- | --- | --- |
| `repo-guard.cloudoperators.dev/require-verified-domain-email` | <domain> | Legacy: Requests verification that the linked GitHub account has a verified email under the given domain. | Not set |
| `repo-guard.cloudoperators.dev/check-email-status` | "true"/"false" | Legacy: Set by the controller to indicate whether the user satisfied the verified-domain email requirement. | Controller-managed |
| `repo-guard.cloudoperators.dev/email-check-config` | JSON object | Multi-org email check configuration. See below for format. | Not set |
| `repo-guard.cloudoperators.dev/email-check-results` | JSON object | Multi-org email check results. Set by the controller. | Controller-managed |

### Multi-organization Email Verification

`GithubAccountLink` supports verifying GitHub account email addresses against specific domains for multiple organizations.

**Configuration (`repo-guard.cloudoperators.dev/email-check-config` annotation):**

```json
{
  "org-name": { "domain": "example.com", "enabled": true, "ttl": "24h" }
}
```

**Results (`repo-guard.cloudoperators.dev/email-check-results` annotation):**

```json
{
  "org-name": { "domain": "example.com", "status": "verified/not-part-of-org/no", "timestamp": "2023-10-27T10:00:00Z" }
}
```

Additionally, the controller uses the following annotations for legacy or single-org check:
- `repo-guard.cloudoperators.dev/check-email-timestamp`: RFC3339 timestamp of the last email verification check
- `repo-guard.cloudoperators.dev/check-email-ttl`: Go duration defining how long the email verification result stays valid
- `repo-guard.cloudoperators.dev/skippedTTL`: Go duration defining how long a skipped user operation remains in status.



## Metrics & Monitoring

The controller exposes Prometheus metrics and includes a `ServiceMonitor` and example alerting rules. Custom business metrics are exported under the `repo_guard_*` namespace.

### Exported custom metrics

| Metric | Type | Labels | Description                                                                                                |
| --- | --- | --- |------------------------------------------------------------------------------------------------------------|
| `repo_guard_controller_reconcile_total` | Counter | `controller`, `result` | Total reconciliations by controller (e.g., `GithubTeam`) and result (`success`, `error`, `requeue`).       |
| `repo_guard_controller_reconcile_duration_seconds_bucket` (+ `_sum`, `_count`) | Histogram | `controller`, `le` | Reconcile durations.                                                                                       |
| `repo_guard_external_api_requests_total` | Counter | `provider`, `operation`, `status` | External API calls. `status` is either an HTTP status code or "success"/"error". |
| `repo_guard_external_api_request_duration_seconds_bucket` (+ `_sum`, `_count`) | Histogram | `provider`, `operation`, `le` | External API call durations.                                                                               |

### Suggested PromQL for dashboards

Basic activity:

```
sum by (controller) (rate(repo_guard_controller_reconcile_total[5m]))
```

Error rate per controller:

```
sum by (controller) (increase(repo_guard_controller_reconcile_total{result="error"}[10m]))
/
clamp_min(sum by (controller) (increase(repo_guard_controller_reconcile_total[10m])), 1)
```

Reconcile p50/p90/p95 duration (seconds):

```
histogram_quantile(0.5,  sum by (controller,le) (rate(repo_guard_controller_reconcile_duration_seconds_bucket[10m])))
histogram_quantile(0.9,  sum by (controller,le) (rate(repo_guard_controller_reconcile_duration_seconds_bucket[10m])))
histogram_quantile(0.95, sum by (controller,le) (rate(repo_guard_controller_reconcile_duration_seconds_bucket[10m])))
```

External API error rate per provider/operation:

```
sum by (provider,operation) (increase(repo_guard_external_api_requests_total{status=~"error|[45].."}[10m]))
/
clamp_min(sum by (provider,operation) (increase(repo_guard_external_api_requests_total[10m])), 1)
```

External API latency p95:

```
histogram_quantile(0.95, sum by (provider,operation,le) (rate(repo_guard_external_api_request_duration_seconds_bucket[10m])))
```

No reconcile activity (per controller):

```
sum by (controller) (increase(repo_guard_controller_reconcile_total[30m]))
```

### Alerts

Alerting rules are provided in `config/prometheus/rules.yaml` and include:

- High/very high reconcile error rate
- Slow reconciles (p95)
- No reconcile activity
- External API high error rate and slow latency (p95)

## Troubleshooting

To force an immediate reconcile (one-shot), set the `repo-guard.cloudoperators.dev/forceReconcile=true` label; the controller wipes `.status`, removes the label, and requeues immediately (bypassing any rate-limit/failed holdoff).

### Force reconcile a stuck team

```bash
kubectl label --overwrite githubteam <name> -n <ns> \
  repo-guard.cloudoperators.dev/forceReconcile=true
```

### Force reconcile a stuck organization

```bash
kubectl label --overwrite githuborganization <name> -n <ns> \
  repo-guard.cloudoperators.dev/forceReconcile=true
```

## Support, Feedback, Contributing

This project is open to feature requests/suggestions, bug reports etc. via [GitHub issues](https://github.com/cloudoperators/repo-guard/issues). Contribution and feedback are encouraged and always welcome. For more information about how to contribute, the project structure, as well as additional contribution information, see our [Contribution Guidelines](CONTRIBUTING.md).

## Security / Disclosure
If you find any bug that may be a security problem, please follow our instructions at [in our security policy](https://github.com/cloudoperators/repo-guard/security/policy) on how to report it. Please do not create GitHub issues for security-related doubts or problems.

## Code of Conduct

We as members, contributors, and leaders pledge to make participation in our community a harassment-free experience for everyone. By participating in this project, you agree to abide by its [Code of Conduct](https://github.com/SAP/.github/blob/main/CODE_OF_CONDUCT.md) at all times.

## Licensing

Copyright 2025 SAP SE or an SAP affiliate company and repo-guard contributors. Please see our [LICENSE](LICENSE) for copyright and license information. Detailed information including third-party components and their licensing/copyright information is available [via the REUSE tool](https://api.reuse.software/info/github.com/cloudoperators/repo-guard).
