# Cerebro

[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![CI](https://github.com/disaster37/cerebro/actions/workflows/ci.yml/badge.svg)](https://github.com/disaster37/cerebro/actions/workflows/ci.yml)

Cerebro is an open-source (MIT) web admin tool for **Elasticsearch 9** and
**OpenSearch 3**, built with [Go](https://go.dev) (Hertz) and
[Vue 3](https://vuejs.org) / [Nuxt 4](https://nuxt.com). It is a from-scratch rewrite of
the [original Scala/Play/AngularJS project](https://github.com/lmenezes/cerebro).
This project is not affiliated with or endorsed by the original Cerebro author.

## Requirements

- **Build time:** Go 1.27 and Node.js 22.
- **Runtime:** nothing special — a single static binary that serves the bundled UI.

## Build

```sh
# Backend: produces the ./cerebro binary at the repo root
go build -o cerebro ./cmd/cerebro

# Frontend: installs deps and emits output/public (served by the binary)
npm ci --legacy-peer-deps && npm run build
```

## Run

From the repository root:

```sh
./cerebro
```

The server listens on port **9000** by default and reads its configuration from
`conf/application.yaml`. The binary serves the built UI from `output/public`, so it must
be launched from the repo root (or wherever `output/public` and `conf/` live).

## Configuration

All settings live in [`conf/application.yaml`](conf/application.yaml). The key ones:

| Setting        | Description                                                                 |
|----------------|-----------------------------------------------------------------------------|
| `secret`       | Secret used to sign session cookies. **Change it in production.**          |
| `basePath`     | Path prefix when serving behind a reverse proxy.                           |
| `data.path`    | Path to the local SQLite database (rest request history).                  |
| `hosts[]`      | Pre-registered clusters; each entry supports `host`, `name`, optional       |
|                | `type` (`elasticsearch` \| `opensearch`; auto-detected via `GET /` when     |
|                | omitted) and `headers-whitelist`.                                          |
| `auth.type`    | `""` (default, no auth), `basic`, or `ldap`; see `auth.settings.*` for the  |
|                | corresponding credentials / LDAP parameters.                                |

See the file itself for the full list and comments.

## Configuration reload

Cerebro watches its configuration **directory** and hot-reloads every setting
that is safe to swap live, so most edits need no restart:

| Reloads live | Requires a restart |
|---|---|
| `hosts[]` (`host`, `name`, `type`, `auth.username`, `auth.password`, `headers-whitelist`) | `basePath` |
| `es.gzip` | `data.path` |
| `rest.history.size` | `auth.type` |
| `secret` — via `secretFile`, unless `CEREBRO_SECRET` is set | `--port`, `--config`, `--config-watch*` |
| `auth.settings.*` (including `password`/`bind-pw`) — unless `BASIC_AUTH_PWD`/`LDAP_BIND_PWD` is set | |

Restart-only settings are bound to route registration (`basePath`), the SQLite
WAL handle (`data.path`), the auth implementation and the startup fail-fast
check (`auth.type`), or the process/HTTP listener (flags), so changing them
live would be unsafe. On a reload containing such a change Cerebro applies the
reloadable fields, keeps the last-known-good values for the rest, and logs a
`WARN` naming the fields that need a restart (never their values). The names
are also exposed as `restartPending` on `GET /config/status`.

### Restart-required changes (exit code 75)

By default (`--restart-on-config-change`, env `CEREBRO_RESTART_ON_CONFIG_CHANGE`)
a reload that changes one of `basePath`, `data.path` or `auth.type` also makes
Cerebro **exit with code 75** (`EX_TEMPFAIL`) after draining in-flight requests,
so the supervisor restarts the process and the new values are parsed at startup.
That is what makes restart-required edits self-applying on Kubernetes
(`restartPolicy: Always`, the Deployment default) and with the shipped compose
file (`restart: unless-stopped`).

- The change is only applied once it parses and validates: invalid YAML, an
  unreadable credential file or an invalid `hosts[]` entry keeps the
  last-known-good configuration and never exits.
- Startup never exits 75: the snapshot loaded at boot is the baseline, so a
  restarted process reports no `restartPending` and does not loop.
- Reloadable-only changes (`hosts`, `es.gzip`, `rest.history.size`, `secret`,
  `auth.settings.*`) never exit.
- With `--config-watch=false` nothing reloads without a `SIGHUP`; a restart-only
  edit then simply applies at the next manual restart (if you do send `SIGHUP`,
  the same exit policy applies).

Set `--restart-on-config-change=false` when the process must not restart
itself — bare metal, `restart: "no"`, or a systemd unit that should stay up.
Cerebro then only logs the `WARN` and exposes `restartPending` on
`GET /config/status`, and you restart it yourself.

Note that an environment variable always wins over the file: with `AUTH_TYPE`
(or `BASEPATH` / `DATA_PATH`) set, editing that key in the YAML is inert, so no
restart-required diff is ever detected and no exit happens. Remove the env var
to make the file authoritative.

### Delivering credentials as files

`secret`, `auth.settings.password` and `auth.settings.bind-pw` can be read from
files instead of the YAML/env:

```yaml
secretFile: "/opt/cerebro/conf/session-key"          # CEREBRO_SECRET_FILE
auth:
  settings:
    password-file: "/opt/cerebro/conf/basic-auth-password"  # BASIC_AUTH_PWD_FILE
    bind-pw-file: "/opt/cerebro/conf/ldap-bind-password"    # LDAP_BIND_PWD_FILE
```

Relative paths resolve against the config file's directory, trailing newlines
are trimmed, and an unreadable file is a parse error (the reload then keeps the
last-known-good configuration, like invalid YAML). This is how a Kubernetes
Secret can be hot-reloaded: kubelet updates the projected volume, the watcher
fires, and the new value is used on the next request. The shipped Helm chart
(`secret.mountAsVolume: true`) and raw manifests do exactly that.

Precedence is CLI flags > environment variables > files > `application.yaml`.
An env-delivered credential therefore wins over its `*File` counterpart: with
`CEREBRO_SECRET` set, a `secretFile` (or a `secret:` edit) is inert, and
changing the Secret rolls the pod because env is part of the pod spec. Remove
the env var to make the file authoritative. `hosts` has no env binding and is
always read from the YAML file.

Session-key rotation invalidates all existing sessions by design (the cookie
HMAC key changes): Cerebro logs `WARN` "session signing key changed; existing
sessions are invalidated" and clients are redirected to `/login`. `auth.type`
changes never apply live — restart for those.

### Verifying a reload

Latency:

- Local filesystem / Docker Compose: inotify fires immediately; the 300 ms
  debounce coalesces editor save bursts (<1 s total).
- Kubernetes: kubelet propagation takes ~10–90 s (`syncFrequency` plus the
  `configMapAndSecretChangeDetectionStrategy` cache), and the 30 s polling
  fallback may add up to one interval.

`GET /config/status` is public (no session) and returns the live state without
any secrets:

```sh
curl -s http://localhost:9000/config/status
# {"status":200,"body":{"generation":2,"digest":"…","loadedAt":"…","hostsCount":2,
#  "esGzip":true,"restHistorySize":50,"authType":"basic"}}
```

`generation` increments per applied snapshot, `restartPending` lists the fields
that changed but need a restart, and the reloadable values (`esGzip`,
`restHistorySize`, `authType`) show what is in effect. The configured host list
is at `GET /connect/hosts`, and each reload logs `msg="configuration reloaded"`.

Trigger an immediate reload with `kill -HUP <pid>`. Disable background watching
with `--config-watch=false` (`CEREBRO_CONFIG_WATCH=false`), or change the polling
interval with `--config-watch-interval` (`CEREBRO_CONFIG_WATCH_INTERVAL`; `0`
disables polling).

On Kubernetes, mount the configuration **directory** (`/opt/cerebro/conf`), not
a single file via `subPath`: kubelet does not update `subPath` mounts when a
ConfigMap or Secret changes. The shipped raw manifest, Helm chart, and operator
all use a `projected` volume (ConfigMap + Secret) without `subPath` for this
reason, and no config-checksum pod annotation, which would roll the pod instead.

Restart-only changes are applied without manual intervention:

- **Helm chart:** the pod template carries the `cerebro.io/restart-required-sha256`
  annotation, a hash over `config.basePath`, `config.data.path` and
  `config.auth.type` only. `helm upgrade` therefore rolls the pod instantly when
  exactly those values change, while editing reloadable values (or the Secret)
  leaves the hash untouched and propagates through hot reload.
- **Raw manifests and any supervisor:** the app exits with code 75 on such a
  reload and `restartPolicy: Always` restarts the container, which re-reads the
  configuration at startup.

When running with `--restart-on-config-change=false`, roll the pod manually:

```sh
kubectl rollout restart deployment/cerebro
```

## Docker

Pre-built images are published to GitHub Container Registry:

<!-- versions:start -->
```sh
docker pull ghcr.io/disaster37/cerebro:1.0.2
```
<!-- versions:end -->

- `dev` — built from every push to `main`
- `dev-<pr-number>` — built for every pull request
- release tags — built when a GitHub release is published

To build the image locally:

```sh
docker build -f deploy/docker/Dockerfile -t cerebro:local .
```

A ready-to-use Compose stack is provided at
[`deploy/docker/docker-compose.yml`](deploy/docker/docker-compose.yml). It binds to
`127.0.0.1:9000` and **requires** a `CEREBRO_SECRET` environment variable:

```sh
export CEREBRO_SECRET=$(openssl rand -hex 32)
docker compose -f deploy/docker/docker-compose.yml up -d
```

> **Warning:** Authentication is disabled by default (`auth.type: ""`) and cerebro can
> proxy HTTP requests to arbitrary hosts (SSRF risk). Do not expose it beyond localhost
> until auth is enabled and a unique `CEREBRO_SECRET` is set. See `conf/application.yaml`.

## Kubernetes / Helm

- Helm chart (published as an OCI artifact on every release):

<!-- chart-version:start -->
```sh
helm install cerebro oci://ghcr.io/disaster37/cerebro-charts/cerebro --version 1.0.2
```
<!-- chart-version:end -->

- Raw manifests: [`deploy/kubernetes/`](deploy/kubernetes/) (deployment, service,
  configmap, secret, pvc, namespace, kustomization).
- Chart sources: [`deploy/helm/cerebro/`](deploy/helm/cerebro/) — lint with
  `helm lint deploy/helm/cerebro`.

## Development

See [`CONTRIBUTING.md`](CONTRIBUTING.md) for the development setup, build, test, and lint
instructions.

## Changelog & License

- [CHANGES.md](CHANGES.md)
- [LICENSE](LICENSE) (MIT)
