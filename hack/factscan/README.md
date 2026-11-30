# factscan — fact-based repository-selection smoke harness

`factscan` is a **read-only** CLI that drives the exact engine behind
`GithubOrganizationRuleset.spec.repositorySelector` — `internal/facts`,
`internal/reposelect`, and the `api/v1` selector types — against a live GitHub
(Enterprise Server) organization. It prints which repositories a selector would
target **without writing anything**, so you can answer "what would this selector
include right now?" against a real org, or exercise the engine in detail during
smoke / functional testing.

It runs the same code path the operator runs in a reconcile — there is no second
copy of the predicate engine to drift.

## Build

```sh
go build ./hack/factscan/
```

## Auth (pick one)

| Mode | Flags / env |
|---|---|
| Static token / PAT | `-token` or `GITHUB_TOKEN` |
| GitHub App install | `-app-id`/`GH_APP_ID` + `-app-key`/`GH_APP_PRIVATE_KEY_FILE` + `-install-id`/`GH_APP_INSTALLATION_ID` |

`-api-url` (or `GITHUB_API_URL`) selects cloud (`https://api.github.com`, the
default) or GHES (`https://<host>/api/v3`).

The App must grant the same **read** scopes the operator's probes need — Metadata,
Contents, Code scanning alerts, and Administration — see
[`docs/crds/github-organization-ruleset.md`](../../docs/crds/github-organization-ruleset.md#required-github-app-permissions).

## Selector input (pick one)

- `-ruleset <file>` — a `GithubOrganizationRuleset` YAML. Org and selector are
  read from it, so the CLI and the deployed CR share one source of truth.
- `-org <slug> -predicate <name>` — a quick inline check against a single
  predicate (e.g. `is_code`).

## Examples

```sh
# What would this CR's selector include, live, on GHES?
factscan -api-url https://github.example.com/api/v3 \
  -app-id 123 -app-key ./app.pem -install-id 456 \
  -ruleset ./myruleset.yaml

# Quick one-predicate check with a token, JSON output
GITHUB_TOKEN=ghp_… factscan -org my-org -predicate is_code -json
```

## Output

A per-repository table (included? / excluded / undetermined) plus a summary line
and the final sorted include list; `-json` emits the same as a machine-readable
report. An unclassifiable repository is **fail-safe included** (kept in the
stricter set) and flagged, mirroring the controller.

## Tests

```sh
go test ./hack/factscan/
```

The tests stand up the shared GitHub mock (`internal/github`) with the same
`selfix-*` fact fixtures the controller suite uses and assert `scan()` computes
the expected include list — an end-to-end functional check of the CLI over the
real engine, no cluster required.
