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

1. **Sync, branch, and start metrics timer**
   - Run `git fetch origin && git checkout main && git merge --ff-only origin/main`.
   - Select the requested item ID in `ROADMAP.md` (or the first `⬜` item top-to-bottom if none was specified; parked `⏸️` items such as `1.6` are only picked when explicitly requested).
   - Create a branch off `main` using a descriptive prefix (`feat/<slug>`, `fix/<slug>`, `perf/<slug>`, `ci/<slug>`, `docs/<slug>`, `chore/<slug>`).
   - Start deterministic development metrics tracking (stored in `/tmp`, keeping the repo working tree clean):
     ```bash
     python3 .agents/skills/implement-roadmap-item/scripts/collect_dev_metrics.py start \
       --item <ID> [--conversation-id <id>]
     ```
     *(Pass `--conversation-id <id>` in Antigravity or `--transcript <path>` in Claude Code so exact token counts are scoped strictly to this task; other agent runtimes simply omit those flags.)*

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
   - Run and verify zero errors/warnings (wrapping Go verification commands with `collect_dev_metrics.py run -- ...` so exact rounds, failures, test counts, and durations are recorded automatically):
     - `gofmt -l .` (must be empty)
     - `python3 .agents/skills/implement-roadmap-item/scripts/collect_dev_metrics.py run -- go vet ./...`
     - `python3 .agents/skills/implement-roadmap-item/scripts/collect_dev_metrics.py run -- go build -v ./...`
     - `python3 .agents/skills/implement-roadmap-item/scripts/collect_dev_metrics.py run -- go test -v -race -count=1 ./...`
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
   - Check off completed acceptance criteria in `ROADMAP.md` and flip the item heading status to `✅ (YYYY-MM-DD)`.

7. **Collect metrics, commit, and hand off**
   - Verify `git status` contains only intended tracked changes.
   - Commit locally using Conventional Commits (title + concise, informative body highlighting key changes, tradeoffs, and verification results — e.g., `fix: ...`, `feat: ...`, `ci: ...`, `docs: ...`).
   - Generate the deterministic metrics block right after the final green build and commit (never estimate or fabricate numbers; report `n/a` when token logs are unavailable in your agent runtime):
     ```bash
     python3 .agents/skills/implement-roadmap-item/scripts/collect_dev_metrics.py report \
       [--conversation-id <id>]
     ```
   - Always fill out `.github/pull_request_template.md` completely (including `AI Agent / Model Used` as `<AI Agent tool> / <Exact model + reasoning/effort>`, honest compatibility checkboxes, and pasting the generated `<details>` metrics block into the **Development & Verification Metrics** section).
   - If the user asked for unattended PR creation and `gh` is installed and authenticated: push the branch, open a PR via `gh pr create --label ai-generated --body-file -` (if creating from an external fork without label permissions, retry without `--label` and let the maintainer review workflow reconcile `ai-generated`), and monitor `gh pr checks --watch` (`Go Build and Test`, `Docker Image Build`).
   - Otherwise, do not push; provide the exact `git push -u origin <branch>` command, the ready-to-paste PR description (with metrics), and a concise summary of changes and verification results.

## Addressing Review Feedback (Rework Rounds)

When a PR receives review comments or requested changes (from a human maintainer or automated review such as `review-roadmap-prs`), follow this procedure to keep commits, review scorecards, and per-round metrics chronologically traceable:

1. **Checkout the existing PR branch and read all feedback**
   - Stay on the open PR branch (`git checkout <branch> && git pull --ff-only`); do **not** create a new branch off `main`.
   - Read all PR comments (`gh pr view <PR> --comments` and `gh api repos/<owner>/<repo>/pulls/<PR>/comments`) and list every `[P0]`/blocking item.

2. **Start a fresh rework metrics session**
   - Run a fresh `start` command on the PR branch so wall-clock duration, verification rounds, and token usage measure **this rework round** cleanly (excluding idle review wait time):
     ```bash
     python3 .agents/skills/implement-roadmap-item/scripts/collect_dev_metrics.py start \
       --item <ID> [--conversation-id <id>]
     ```

3. **Implement fixes, add regression tests, and re-verify**
   - Address every blocking (`[P0]`) finding first with the smallest safe, well-tested fix, preserving backward compatibility (`AGENTS.md`). Avoid speculative refactors during rework rounds that expand blast radius.
   - Add targeted Go regression tests covering every raised finding and run all verification gates wrapped in `collect_dev_metrics.py run -- ...`.

4. **Commit as a new commit, push, and post a chronological rework comment**
   - Commit the rework as a **new commit** on the existing PR branch (do **not** amend or force-push previously audited commits).
   - Generate the rework metrics block (`collect_dev_metrics.py report`), push (`git push`), monitor `gh pr checks --watch`, and post a new PR comment (`gh pr comment <PR> --body-file -`) summarizing how each finding was resolved and pasting the rework round's `<details>` metrics block.
