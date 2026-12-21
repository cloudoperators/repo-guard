# GithubOrgRepository and the repository fact scanner

The repository fact scanner gathers per-repository facts (language, dependency
updater, GHAS / secret scanning, CodeQL, configured file probes) for the
organizations that use fact-based targeting, i.e. that are referenced by a
[`GithubOrganizationRuleset`](./github-organization-ruleset.md) with a
`repositorySelector`. It records them as `GithubOrgRepository` resources, one per
repository.

It is **off by default**. When it is enabled but no ruleset has a
`repositorySelector`, it makes **no GitHub API calls**.

> Rulesets with a `repositorySelector` consume these facts. See [Repository Selector](./github-organization-ruleset.md#repository-selector).

## How it works

```
GithubOrganizationRuleset (with repositorySelector)
        │  sync controller (no GitHub calls)
        ▼
GithubOrgRepositoryScan   one per (github, organization), same namespace
        │  scan controller (read-only scanner App)
        ▼
GithubOrgRepository       one per repository, owned by the scan
```

1. **Sync.** For every namespace, the scanner keeps exactly one
   `GithubOrgRepositoryScan` per `(spec.github, spec.organization)` referenced by
   a ruleset with a `repositorySelector`. When the last such ruleset goes away,
   the scan is deleted, and with it (owner references) all of the
   organization's `GithubOrgRepository` resources.
2. **Pass start.** The scan lists the organization's repositories, creates a
   `GithubOrgRepository` for each new one, follows renames, deletes the ones
   that disappeared, and opens a new pass (`status.currentGeneration`).
3. **Chunks.** Each reconcile scans up to `chunkSize` repositories whose
   `status.scanGeneration` is behind the pass. Progress is persisted on the
   repository resources, so a restart resumes where it stopped.
4. **Completion.** When no repository is pending, `status.scanGeneration` is set
   to the pass and `status.lastCompletedTime` is recorded. The next pass starts
   `interval` later.

### Rate limits

On a GitHub rate limit the scanner stops the chunk immediately. The repository
it was scanning is left untouched, so it **keeps its previous facts**.
`status.rateLimitedUntil` is set to the reset time and the scan resumes then.

### Errors

A GitHub `404` means "absent" (false). Any other probe error marks the
repository `Undetermined`: its previous facts are kept, `status.lastError`
explains why, and consumers must treat it fail-safe.

## Scanner GitHub App

The scanner never uses the main App that manages the organization. Create a
separate, **read-only** GitHub App, install it in each organization, and declare
it as an additional `Github` resource. Then map the main `Github` to it. The
scanner looks up its installation in each organization itself
(`status.installationID`).

Required repository permissions (all read-only):

| Permission | Used for |
|---|---|
| Metadata | listing repositories, languages, `archived` |
| Contents | dependency-updater files, CodeQL workflows, custom probes |
| Administration | `security_and_analysis` (GHAS, secret scanning) |
| Code scanning alerts | CodeQL default setup and analyses |

Without Administration read access GitHub omits `security_and_analysis`, and
every repository ends up `Undetermined`.

## Helm configuration

```yaml
githubs:
  - name: com                # main App
    # ...
  - name: com-scanner        # read-only scanner App
    webURL: https://github.com
    v3APIURL: https://api.github.com/
    integrationID: 123456
    clientID: ...
    clientSecret: ...
    privateKey: ...

repoScanner:
  enabled: true
  githubs:
    com: com-scanner         # main Github -> scanner Github
  chunkSize: 50              # repositories per reconcile
  interval: 6h               # pause between full passes
  facts:                     # optional, see "Facts configuration" below
    probes:
      - name: codeowners
        path: .github/CODEOWNERS
```

| Value | Flag | Default | Description |
|---|---|---|---|
| `repoScanner.enabled` | `--repo-scanner-enabled` | `false` | Run the scanner controllers. |
| `repoScanner.githubs` | `--repo-scanner-githubs=com=com-scanner,...` | — | Required. Main → scanner `Github` mapping. Organizations of an unmapped `Github` are not scanned (`status.error` says so). |
| `repoScanner.chunkSize` | `--repo-scanner-chunk-size` | `50` | Repositories scanned per reconcile. |
| `repoScanner.interval` | `--repo-scanner-interval` | `6h` | Time between the end of one pass and the start of the next. |
| `repoScanner.facts` | `--repo-scanner-facts-config` | built-in | Facts configuration, mounted from a ConfigMap. |

The facts configuration (`nonCodeLanguages`, `probes`) is described in
[Repository Selector → Facts configuration](./github-organization-ruleset.md#facts-configuration).

## GithubOrgRepositoryScan

Created and deleted by the scanner; do not create it by hand.

```sh
kubectl get githuborgrepositoryscans
NAME                          GITHUB   ORG     SCAN GEN   REPOS   PENDING   RATE LIMITED UNTIL
com--acme-3f9c2a1b7d          com      acme    4          1342    0
```

| Spec field | Description |
|---|---|
| `github` | Main `Github` resource, as in the ruleset's `spec.github`. |
| `organization` | GitHub organization. |

| Status field | Description |
|---|---|
| `scanGeneration` | Last **completed** full pass. Every repository's facts are at least this fresh. `0` until the first pass completes. |
| `currentGeneration` | Pass in progress (`scanGeneration + 1` while running, equal when idle). |
| `repositories` / `pendingRepositories` / `undeterminedRepositories` | Progress of the current pass. |
| `passStartTime` / `lastCompletedTime` | Timing of the current and last completed pass. |
| `rateLimitedUntil` | Set while paused by a GitHub rate limit. |
| `scannerGithub` / `installationID` | Scanner App used and its installation in the organization. |
| `error` | Last error that stopped scanning (missing mapping, App not installed, listing failure). |

## GithubOrgRepository

```sh
kubectl get githuborgrepositories
NAME                                   ORG    REPOSITORY      STATE   SCAN GEN   LAST SCAN
com--acme--my-service-8d1e44c0a2       acme   My_Service      Ready   4          2h
```

**Names.** Resource names are derived from `<github>--<org>--<repo>`: lowercased,
characters outside `[a-z0-9-]` replaced by `-`, truncated, and suffixed with a
hash of `(github, organization, repositoryID)`. Names are therefore always valid
and unique. The real repository name and id are in the spec. A renamed
repository keeps its resource; `spec.name` follows the rename.

| Spec field | Description |
|---|---|
| `github` | Main `Github` resource. Immutable. |
| `organization` | GitHub organization. Immutable. |
| `name` | Real repository name on GitHub. |
| `repositoryID` | GitHub's numeric repository id. Immutable. |

| Status field | Description |
|---|---|
| `state` | `Pending` (not scanned yet), `Ready` (facts authoritative), or `Undetermined` (a probe failed; previous facts kept). |
| `facts` | `isCode`, `archived`, `hasDepUpdater`, `secretScanning`, `ghasEnabled`, `codeql`, and `custom` (probe name → result). These back the selector predicates of the same names. |
| `scanGeneration` | Pass in which the repository was last scanned. |
| `lastScanTime` | When it was last scanned. |
| `lastError` | Probe error of an `Undetermined` scan. |

## Metrics

See [Repository fact scanner metrics](../operations/metrics.md#repository-fact-scanner-metrics).
