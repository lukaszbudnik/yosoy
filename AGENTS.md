# Agent Engineering Rules — yosoy

Lightweight Kubernetes networking troubleshooting HTTP service written in Go (single small binary, Docker multi-stage Alpine image, zero required configuration; request/host introspection, CORS preflight, Downward API file exposure, and `/_/yosoy/ping` reachability analyzer).

## Repository Map

- `server.go` — HTTP server, catch-all introspection handler, CORS preflight handler, `/_/yosoy/ping` reachability analyzer, `/favicon.ico` 404 handler, logging/proxy-header/recovery middleware
- `server_test.go` — unit tests for catch-all handler, CORS preflight, and `/_/yosoy/ping` parameter/network/timeout handling
- `http_protocol_test.go` — HTTP/1.0, HTTP/1.1, and HTTP/2 protocol reporting tests
- `Dockerfile` — multi-stage build (`golang:1.27-alpine` builder, `alpine:3.24` runtime, exposes port `80`)
- `test/deployment.yaml` — sample Kubernetes Deployment + Service using Downward API (`YOSOY_SHOW_ENVS`, `YOSOY_SHOW_FILES`)
- `.github/workflows/` — `go.yml` (`Go Build and Test`), `docker-image.yml` (`Docker Image Build`), `docker-publish.yml`, `automerge.yml`
- `CONTRIBUTING.md` — scope, PR guidelines, AI-assisted contribution policy, and private security reporting
- `ROADMAP.md` — prioritized backlog with acceptance criteria, Non-goals, and Work log

## Non-Negotiable Principles

1. **Stay small, zero-config, and in scope:** yosoy must remain a single small binary with zero required configuration. Only implement features that help answer *"what does the network path between the caller and this pod look like?"* or *"how does my infrastructure behave when the backend does X?"*. Respect the **Non-goals** in `ROADMAP.md` and `CONTRIBUTING.md`.
2. **Backward compatibility first:** Existing endpoints (catch-all `/*`, `OPTIONS` CORS preflight, `GET /_/yosoy/ping` with `h`/`p`/`n`/`t`, `/favicon.ico` 404), JSON response field names (`host`, `proto`, `method`, `scheme`, `requestUri`, `url`, `remoteAddr`, `counter`, `headers`, `hostname`, `envVariables`, `files`, `message`, `error`), environment variables (`YOSOY_SHOW_ENVS`, `YOSOY_SHOW_FILES`, `HOSTNAME`), and default port (`80`) must keep working with zero surprises. New behavior must be opt-in; any unavoidable behavioral change needs an explicit config escape hatch and operator notes in `README.md`.
3. **Minimal dependencies & Go standard library first:** Keep dependencies minimal (prefer the Go standard library over third-party libraries). Do not add new modules to `go.mod` unless explicitly required by the roadmap item.
4. **Concurrency, HTTP, and security hygiene:** Protect shared state against data races (`sync/atomic` or synchronization — verify with `-race`), set response headers *before* `w.WriteHeader(...)`, close network connections/listeners/bodies cleanly, enforce hard caps on user-controlled delays/sizes to prevent self-DoS, and never broaden SSRF or secret-exposure risk without explicit opt-in and documentation in `README.md`.
5. **One logical change per PR:** Never bundle unrelated refactors, formatting sweeps, or unrequested edits to `.github/workflows/`, `Dockerfile`, or release tooling. Always sync `main` before creating a feature/fix branch (`feat/`, `fix/`, `perf/`, `ci/`, `docs/`, `chore/`). Use Conventional Commits. Never commit directly to `main`.
6. **Clean working tree:** Never commit compiled binaries, logs, or coverage files (`yosoy`, `cover.out`, `yosoy.log`, `debug.test`).

## Mandatory Verification Gates

Run all applicable checks before finishing any code change:

1. `gofmt -l .` — zero unformatted Go files
2. `go vet ./...` — zero warnings
3. `go build -v ./...` — compiles cleanly using the Go version in `go.mod`
4. `go test -v -race -count=1 ./...` — all tests pass with zero data races
5. Docker build & smoke test (matching `.github/workflows/docker-image.yml`):
   - `docker build -t yosoy-local:latest .`
   - Run the container (`docker run -d --rm --name yosoy-smoke -p 3333:80 yosoy-local:latest`), verify both the catch-all JSON response (e.g. `curl -s -X DELETE -H 'x-api-key: abc123' 'http://localhost:3333/sample/path?with=params'` contains `"method":"DELETE"`) and `/_/yosoy/ping` (e.g. `curl -s 'http://localhost:3333/_/yosoy/ping?h=127.0.0.1&p=80'` returns `"ping succeeded"`), exercise any new behavior added by the PR, then stop the container (`docker stop yosoy-smoke`)
6. If `test/deployment.yaml` changed: validate YAML syntax and verify any new env vars/ports match `README.md` and the binary
7. Update `README.md` (API, Configuration, HTTP protocol support, Security considerations — never document behavior the binary does not actually serve) and `ROADMAP.md` (acceptance checkboxes, status icon, and **Work log** row) for roadmap work

## Required CI Checks on `main`

- `Go Build and Test` (`.github/workflows/go.yml`)
- `Docker Image Build` (`.github/workflows/docker-image.yml`)
