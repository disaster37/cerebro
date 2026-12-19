Cerebro Releases
------------

### Unreleased

#### Features

- Restart-required configuration changes now apply themselves. A reload that
  changes `basePath`, `data.path` or `auth.type` shuts the process down
  gracefully and exits with code **75** (`EX_TEMPFAIL`), so a supervisor
  (`restartPolicy: Always`, compose `restart: unless-stopped`) restarts it with
  the new configuration. Controlled by `--restart-on-config-change`
  (`CEREBRO_RESTART_ON_CONFIG_CHANGE`, default `true`); with `false` the
  previous behavior is kept (WARN + `restartPending` on `/config/status`).
  Invalid configuration, startup, and reloadable-only changes never exit.
- Helm chart: the pod template carries the scoped
  `cerebro.io/restart-required-sha256` annotation (a hash over
  `config.basePath`, `config.data.path` and `config.auth.type` only), so
  `helm upgrade` rolls the pod exactly when a restart-required value changes —
  and never on reloadable-only edits, which still propagate by hot reload.
- Raw Kubernetes manifests declare `restartPolicy: Always` explicitly and
  document the exit-75 mechanism (`kubectl rollout restart` stays the manual
  fallback for `--restart-on-config-change=false`).

#### Backend

- Go toolchain bumped to `go 1.27` (backend and Dagger module), Docker build
  image `golang:1.27-bookworm`.
- `golangci-lint` re-pinned from v2.12.2 to **v2.14.0** (new SHA256), which can
  analyze a `go 1.27` module.
- Unit tests for the restart-request channel policy, the waiter's graceful
  return, the exit-code mapping (fake exit, never a real `os.Exit`),
  `Snapshot.RestartPending` reload cases, and the env-precedence argument that
  rules out a restart loop.
- New acceptance test (`//go:build acceptance`) runs the real binary as a
  subprocess: reloadable-only and invalid edits keep it alive, a `basePath` edit
  exits with 75, the restarted process starts clean, and
  `--restart-on-config-change=false` only reports `restartPending`.

#### Dependencies

- Go: every direct module bumped, including the breaking `0.x` and
  `v2`→`v3` moves — Hertz `v0.9.5`→`v0.10.6` (with netpoll `v0.7`,
  goccy/go-json `v0.12`, sonic `v1.16`), `urfave/cli` `v2.27`→`v3.16`
  (flags now use `Sources`/`cli.EnvVars`), viper `v1.19`→`v1.21`,
  go-elasticsearch `v9.5`→`v9.6`, modernc.org/sqlite `v1.38`→`v1.64`,
  fsnotify `v1.7`→`v1.10`, logrus `v1.9`→`v1.10`,
  go-ldap `v3.4.8`→`v3.4.15`.
- Frontend: all npm packages moved to their latest majors — Nuxt `4.6`→`4.7`,
  `@nuxt/ui` `4.11`→`4.13`, Vue `3.5.43`→`3.5.48`, Vite `5`→`8`,
  Vitest `1`→`5`, ESLint `9`→`10` with `@nuxt/eslint` `0.3`→`1.17`,
  TypeScript `5.9`→`7`, jsdom `24`→`31`,
  `@vitejs/plugin-vue` `5`→`6`, plus the CodeMirror, `chart.js`,
  `vue-chartjs`, `@vue/test-utils` and `@iconify-json/lucide` updates.
  `vue-tsc` is dropped as a direct devDependency: it cannot run against
  TypeScript 7's restructured package and no gate typechecks (it still
  arrives transitively as Nuxt's optional peer).
  `vitest.config.ts` uses `import.meta.dirname` (Vite 8 config loader), and the
  navbar logo `src` is bound so Vite 8 no longer inlines the public asset.
- Dagger module: dependency bump (`dagger.io/dagger` unchanged,
  `github.com/dagger/otel-go` `1.43`→`1.47`, gqlparser `2.5.36`→`2.5.67`,
  OTel `1.45`→`1.48`, grpc `1.79`→`1.86`); the `replace` pins that held the
  OTel log modules at `v0.16.0` are gone since the whole OTel tree is now
  consistent.

### Pre-rewrite history (v0.1.0 - v0.9.4)

Cerebro was originally written in Scala, Play Framework and AngularJS. The release notes
for those versions (July 2016 - April 2021) were removed during the legacy cleanup; they
remain available in the git history of this file.

### Dual backend (Elasticsearch 9 + OpenSearch 3)

#### Features
- Cerebro now supports both Elasticsearch and OpenSearch target clusters.
- Per-host `type` config field (`elasticsearch` | `opensearch`, optional;
  auto-detected via `GET /` sniffing `version.distribution` when omitted).
- `POST /navbar` response gains `backendType` and `backendVersion` fields.
- Navbar shows a backend badge (blue `Elasticsearch <ver>` / indigo
  `OpenSearch <ver>`) identifying the connected cluster flavor.

#### Backend
- Elasticsearch client bumped to `github.com/elastic/go-elasticsearch/v9 v9.5.0`.
- OpenSearch engine via `github.com/disaster37/opensearch/v4` (resty-based raw
  requests; lossless `{status,body}` passthrough including non-2xx).
- `MultiClient` router dispatches per request on the resolved flavor; flavor
  cache (10 min TTL) keyed by host URL; configured `type` overrides detection.
- Shared `targetTransport` (host rewrite, Basic Auth, whitelisted headers,
  gzip/identity) used by both engines and by detection.
- Go toolchain bumped to `go 1.26`; SQLite driver `modernc.org/sqlite` added
  (fixes the pre-existing missing-driver bug for `data.path`).

#### Tests / CI
- Go unit tests (stdlib + httptest) for transport, response, flavor, dispatch,
  OS engine request building, config, and navbar handler.
- Acceptance tests (`//go:build acceptance`) run the same suite against real
  Elasticsearch 9.4.3 and OpenSearch 3.4.0 containers provisioned by Dagger.
- Dagger module: `golang:1.26-bookworm`, golangci-lint v2.12.2 (pinned SHA256),
  ES 9.4.3 + OpenSearch 3.4.0 services, dual `ELASTICSEARCH_URL` /
  `OPENSEARCH_URL` bindings.
- Frontend vitest specs for `BackendBadge` and `useCluster`.
