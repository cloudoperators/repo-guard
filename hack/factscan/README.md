# factscan

`factscan` is a **read-only** CLI that runs the repository-selector engine
(`internal/facts`, `internal/reposelect` and the `api/v1` selector types) against
a live GitHub or GitHub Enterprise Server organization. It prints which
repositories a `GithubOrganizationRuleset.spec.repositorySelector` would target,
without writing anything.

## Build

```sh
go build -o bin/factscan ./hack/factscan
```

## Auth (pick one)

| Mode | Flags / env |
|---|---|
| Token / PAT | `-token` or `GITHUB_TOKEN` |
| GitHub App installation | `-app-id`/`GH_APP_ID` + `-app-key`/`GH_APP_PRIVATE_KEY_FILE` + `-install-id`/`GH_APP_INSTALLATION_ID` |

`-api-url` (or `GITHUB_API_URL`) selects github.com (`https://api.github.com`,
the default) or GHES (`https://<host>/api/v3`). The credentials need the read
access listed in
[the CRD docs](../../docs/crds/github-organization-ruleset.md#predicates).

## Selector input (pick one)

- `-ruleset <file>`: a `GithubOrganizationRuleset` YAML. The org and selector
  are read from it.
- `-org <org> -predicate <name>`: a quick check of a single predicate, e.g.
  `is_code` or `custom:review-bot`.

`-config <file>` loads the facts configuration (non-code languages, custom
probes). Without it the built-in defaults are used, which define no custom
probes. A selector that references an unconfigured `custom:<name>` is rejected
before any API call.

## Examples

```sh
# What would this CR's selector include right now on GHES?
bin/factscan -api-url https://github.example.com/api/v3 \
  -app-id 123 -app-key ./app.pem -install-id 456 \
  -config ./facts.yaml -ruleset ./ruleset.yaml

# Single predicate, JSON report
GITHUB_TOKEN=... bin/factscan -org my-org -predicate is_code -json
```

## Output

A per-repository table (included / excluded / undetermined) followed by a
summary line; `-json` emits the same as JSON. Only the facts the selector
references are gathered. Excluded repositories are not probed. A repository
that cannot be classified (any GitHub error other than 404) is **fail-safe
included** and flagged with the reason.

## Tests

```sh
go test ./hack/factscan/
```

The tests run `scan` against the shared GitHub mock (`internal/github`); no
credentials or cluster needed.
