---
name: implement-roadmap-item
description: >-
  Implements a single item from ROADMAP.md end-to-end following yosoy's
  backward-compatibility, Go + Docker verification, documentation, and PR
  workflow. Use when asked to implement, build, or ship a specific roadmap item
  (e.g., "1.1", "1.2", "2.1") or the next pending item in ROADMAP.md.
---

# Implement Roadmap Item

Follow this procedure for **one** `ROADMAP.md` item per branch/PR. Always enforce `AGENTS.md` and `CONTRIBUTING.md`.

## Steps

1. **Sync and branch**
   - Run `git fetch origin && git checkout main && git merge --ff-only origin/main`.
   - Select the requested item ID in `ROADMAP.md` (or the first `⬜` item top-to-bottom if none was specified; parked `⏸️` items such as `1.6` are only picked when explicitly requested).
   - Create a branch off `main` using a descriptive prefix (`feat/<slug>`, `fix/<slug>`, `perf/<slug>`, `ci/<slug>`, `docs/<slug>`, `chore/<slug>`).

2. **Design and compatibility check**
   - Read the item's **Problem**, **Proposal**, and **Acceptance criteria** in `ROADMAP.md`, then inspect `server.go`, `server_test.go`, `http_protocol_test.go`, `Dockerfile`, and `test/deployment.yaml` as applicable.
   - Verify backward compatibility for existing endpoints (catch-all `/*`, `OPTIONS` CORS preflight, `GET /_/yosoy/ping?h=&p=&n=&t=`), JSON response fields, environment variables (`YOSOY_SHOW_ENVS`, `YOSOY_SHOW_FILES`), and default port (`80`).
   - Confirm the change stays within scope and does not violate **Non-goals** in `ROADMAP.md` or add unnecessary third-party dependencies to `go.mod`.
   - If a requirement has unresolved design ambiguity or a breaking change not settled in `ROADMAP.md`, clarify with the user before coding (interactive mode) or choose the safest backward-compatible default and document the rationale and escape hatch in the PR description (unattended mode).

3. **Mark in progress and implement**
   - Update the item's status in `ROADMAP.md` to `🟨`.
   - Implement the minimal, cohesive solution plus focused Go tests covering every acceptance criterion (happy path, invalid input/error path, concurrency/race path, and backward-compatibility path as applicable).
   - Bug fixes must include a test that fails without the fix.

4. **Run mandatory local verification gates**
   - Format Go sources if needed: `gofmt -w .`.
   - Run and verify zero errors/warnings:
     - `gofmt -l .` (must be empty)
     - `go vet ./...`
     - `go build -v ./...`
     - `go test -v -race -count=1 ./...`
   - Build and smoke-test the Docker image:
     - `docker build -t yosoy-local:latest .`
     - Run `docker run -d --rm --name yosoy-smoke -p 3333:80 yosoy-local:latest` (or with any newly added env vars/flags), verify the catch-all JSON endpoint (`curl -s -X DELETE -H 'x-api-key: abc123' 'http://localhost:3333/sample/path?with=params'`), `/_/yosoy/ping` (`curl -s 'http://localhost:3333/_/yosoy/ping?h=127.0.0.1&p=80'`), and the new feature end-to-end, then stop it (`docker stop yosoy-smoke`).
   - Confirm no untracked build or coverage artifacts remain (`yosoy`, `cover.out`, `yosoy.log`, `debug.test`).

5. **Adversarial self-review**
   - Inspect `git diff main...HEAD` and check specifically for:
     - Silent behavior changes, altered JSON field names, broken defaults (e.g., port `80` or `YOSOY_SHOW_*`), or missing backward compatibility
     - Data races on shared state (`counter`, readiness state, caches), or missing `http.Server` shutdown/timeout handling
     - HTTP response bugs (writing headers after `w.WriteHeader`, missing `Content-Type`, leaked connections/listeners/response bodies)
     - Security regressions (unbounded delays/payload sizes, unintended SSRF expansion in `/_/yosoy/ping`, accidental secret exposure, unrequested edits to `.github/workflows/` or `Dockerfile`)
     - Missing error handling or skipped acceptance criteria

6. **Update documentation and `ROADMAP.md`**
   - Update `README.md` (API, Configuration, HTTP protocol support, Security considerations, Kubernetes examples, and removing any resolved known-bug notes) so docs strictly match what the binary actually does.
   - Check off completed acceptance criteria in `ROADMAP.md`, flip the item status to `✅`, and append a concise row to the **Work log** table.

7. **Commit and hand off**
   - Verify `git status` contains only intended tracked changes.
   - Commit locally using Conventional Commits (e.g., `fix: ...`, `feat: ...`, `ci: ...`, `docs: ...`).
   - If the user asked for unattended PR creation and `gh` is installed and authenticated: push the branch, open a PR via `gh pr create` (filling out `.github/pull_request_template.md` with Roadmap Item ID, AI Agent/Model disclosure, summary, compatibility notes, and verification results), and monitor `gh pr checks --watch` (`Go Build and Test`, `Docker Image Build`).
   - Otherwise, do not push; provide the exact `git push -u origin <branch>` command and a concise summary of changes and verification results.
