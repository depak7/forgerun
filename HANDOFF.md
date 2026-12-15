# forgerun — handoff

State as of 2026-10-16, commit `d921f7d`; only this file and docs/architecture.excalidraw are untracked (on purpose).

## What forgerun is

Open-source cloud coding-agent infrastructure in Go. A task (git repo + prompt,
optionally a model choice) is queued in Postgres, a worker claims it, boots a fresh
microVM ([microsandbox](https://github.com/superradcompany/microsandbox)), clones the
repo, runs a coding agent (Cursor CLI today), saves `git diff` as a patch, and
destroys the VM. `forgerun serve` runs the HTTP API and serves the web UI (React,
embedded in the binary) on http://localhost:8080.

## How to work with the owner

- **Learning project; owner is new to Go.** Explain Go concepts as they come up.
- **Plan before every step, at a high level** (what changes, why, how it's verified —
  not code listings). Wait for explicit approval. Approval of a milestone or an earlier
  step does not cover a step whose plan hasn't been shown.
- **Design for extensibility.** Nothing in shared layers may assume Cursor; key and
  default everything per agent.
- **Commit only when asked. No `Co-Authored-By` / "Generated with" lines.** Stage files
  by name (this file must stay out of commits).
- Will be open-sourced; the web UI is the main interface (CLI is a dev/debug tool).
- **UI look is settled** (dark + mint, mockup artifact PFNtA8ogUyujmStfDJ6dUE v7): review UX and
  structure only, never restyle unasked. The mockup has no Settings screen; that page reuses its parts.
- The owner doesn't read UI code details: explain UI work in plain terms (what you see, what it does).
- API responses use the standard envelope (below), with null fields omitted.

## Layout

```
cmd/forgerun/          `serve` (API + workers) and `run` (one task, no DB); serve_test.go
internal/sandbox/      only package importing the microsandbox SDK: Run/Stream/WriteFile/Destroy, secrets
internal/agent/        Agent interface (ID, Image, Secrets, Run(Request)) + Cursor implementation
internal/task/         Task (incl. ModelID), Runner (VM → clone → agent → diff → patch), State machine
internal/models/       model catalog per agent: families, Resolve(choice) → exact model, OnlyZDR
internal/store/        Store interface; postgres/ (pgx, migrations) and memory/ (tests)
internal/worker/       Pool: N goroutines claim → run → finish; Nudge, Cancel
internal/api/          HTTP handlers, envelope, request logging
internal/webui/        embeds web/ build output (dist/) behind the `webui` build tag; SPA fallback
web/                   React 19 + TS + Vite UI: src/pages (Tasks, NewTask, Thread, Settings, NotFound),
                       src/api (client, TanStack Query hooks), src/lib (diff, summary), CSS modules + tokens
examples/sandbox-demo/ smoke test for the sandbox package
images/agent-cursor/   guest image Dockerfile, tag depak7/forgerun-agent-cursor:dev
docker-compose.yml     Postgres 17 on 127.0.0.1:5433 (5432 is the owner's Homebrew Postgres)
```

Dependencies point down only: cmd → api/worker → task/store/models → agent → sandbox.

## Database (migrations in internal/store/postgres/migrations)

- `0001` tasks · `0002` models table · `0003` seed of 255 Cursor models + `auto`
  (generated once from the owner's `agent models` output) · `0004` agents table ·
  `0005` snapshots.
- `agents(id, name, enabled, default_model_id)` — `cursor` (default `auto`).
- `models` keyed `(agent_id, id)` with family/effort/thinking/fast/is_default/zdr/enabled.
  Add a model with an INSERT; disable with `enabled = false`.
- `tasks.agent_id` → agents; `(agent_id, model_id)` → models; an agent's default must be
  one of its own models. A task created without a model gets its agent's default.
- `snapshots(id, repo, agent_id, ref, commit_sha, deps_fingerprint, size_bytes, state,
  created_at, last_used_at, deleted_at)`: state current → retired → deleted (rows kept);
  partial unique index = one current per (repo, agent); `tasks.snapshot_id` (NULL = cold).
  `ReplaceSnapshot` serializes per key with `pg_advisory_xact_lock`.
- Never edit a committed migration; add a new one.

## Running it

```sh
docker compose up -d                                   # Postgres on :5433
make build                                             # UI + ./forgerun (go run serves a placeholder page)
set -a && source .env && set +a && ./forgerun serve    # 127.0.0.1:8080, 2 workers, UI at /
make dev-web                                           # UI with live reload on :5173 (API from :8080)
curl -X POST localhost:8080/api/tasks \
  -d '{"repo":"https://github.com/octocat/Hello-World","prompt":"…","model":"claude-opus-5-5","effort":"high"}'
curl localhost:8080/api/tasks/<id>          # poll state
curl localhost:8080/api/tasks/<id>/patch    # raw diff
```

`serve` flags: `-addr`, `-workers`, `-timeout` (15m), `-out` (out/), `-db` (else
`$FORGERUN_DATABASE_URL`, else the compose URL), `-model <family>` (default: the agent's
own), `-require-zdr`. Startup refuses a missing/disabled agent or an unresolvable default.

The real key is never written to a file: the owner runs real-key commands themselves or
starts `serve` in their own terminal. A dummy key is fine for everything except real
agent output.

## Tests

```sh
go vet ./... && gofmt -l . && go test ./... -race             # fast; DB/VM tests skip
FORGERUN_TEST_DATABASE_URL='postgres://forgerun:forgerun@localhost:5433/forgerun_test?sslmode=disable' \
  go test ./internal/store/... -race                         # against Postgres
FORGERUN_INTEGRATION=1 go test ./internal/sandbox/ ./internal/task/ -run 'Secret|EndToEnd' # real VMs
```

Run concurrency tests with `-count=20` after touching worker or store queries.

Web: `cd web && npm test` (Vitest + Testing Library, fetch stubbed) and `npx tsc --noEmit`.
NEVER `tsc -b`: it writes .js files next to every source (and Vitest then runs them twice).
UI checks against the real server: gstack browse (`~/.claude/skills/gstack/browse/dist/browse`
viewport/goto/js/screenshot/console), screenshots in the session scratchpad.

## API

| Endpoint | Notes |
|---|---|
| `POST /api/tasks` `{repo, prompt, model?, effort?, thinking?, fast?}` | 201 + task; choice resolved before create (400 lists valid options); https repos only; 1 MB cap |
| `GET /api/tasks?limit=` | newest first, 1–100 (default 20) |
| `GET /api/tasks/{id}` | task incl. `model, effort, thinking, fast, model_id` |
| `POST /api/tasks/{id}/cancel` | 202 queued/running; 409 "task is already …" |
| `GET /api/tasks/{id}/log`, `/diff` | raw text on success (Range supported); envelope on error |
| `GET /api/agents` | enabled agents: id, name, default_model, runnable |
| `GET /api/models?agent=` | that agent's families (default: server's agent); `agent, runnable, default, models`; 404 unknown/disabled |
| `POST /api/tasks/{id}/followups` `{prompt, agent?, model?, …}` | next step of a PR thread |
| `GET /api/tasks/{id}/thread` | every step of the thread, oldest first |
| `GET /api/threads?limit=` | one row per thread (latest step + counts), for the Tasks page |
| `GET /api/status` | PRs on/off + GitHub user; snapshot count/bytes/budget/max_age_seconds/sweep_seconds; require_zdr; queued/running counts |
| `GET /api/snapshots` | id, repo, agent, commit, state, size, created/last used |
| `GET /healthz` | 503 if DB unreachable |

`GET /api/agents` also returns `credential: {name, set}` (never the value).

Envelope: `{"success":true,"data":…}` or `{"success":false,"error":{"code","message"}}`.
Codes: `invalid_request`, `not_found`, `conflict`, `payload_too_large`, `unavailable`, `internal`.

## Key decisions and why

- **microVM per task, destroyed after**; cleanup uses a fresh context; `MaxLifetime = timeout + 2m`.
- **Exit codes are errors** (`*sandbox.ExitError`); the SDK only errors on transport failure.
- **API key never enters the VM**: microsandbox `WithSecrets` proxy swap for `*.cursor.sh`/`*.cursor.com`.
- **Cursor must use HTTP/1.1** (`~/.cursor/cli-config.json` `{"network":{"useHttp1ForAgent":true}}`),
  because the intercepting proxy can't negotiate HTTP/2.
- **Network open** (agent needs web access); secrets still protected by the proxy.
- **Postgres** (OSS, multi-worker); atomic state changes; `Claim` uses `FOR UPDATE SKIP LOCKED`.
- **Cancel vs shutdown** via `context.WithCancelCause`.
- **Models and agents in the DB**, structured choice (`model/effort/thinking/fast`), resolved
  per agent; `auto` is just Cursor's default row, not special in shared code.
- **Claude Code (future)**: subscription auth only — `claude setup-token` →
  `CLAUDE_CODE_OAUTH_TOKEN` as a proxy-swapped secret for `api.anthropic.com`; write
  `hasCompletedOnboarding` in `~/.claude.json`; token doesn't refresh. Start with a
  throwaway-VM experiment before writing the adapter.

## Open items

- **Snapshot work (rolling design, see docs/experiments.md §4–5):** steps 1–5 done (snapshot work complete)
  (`sandbox`: TakeSnapshot(group, name) with real size + sets group head, Restore +
  attachSecrets, Compact, forced DeleteSnapshot; store: snapshots table + methods;
  `internal/snapshots.Manager` saves after each successful task, one msb group per
  (repo, agent) via `snapshots.Group`; `serve -snapshots` on by default). Warm start: Manager.Restore → restore + secrets →
  set-head/fetch/reset to default branch → UseSnapshot; any failure → cold (unrestorable
  snapshots removed). Log shows `sandbox ready in Xs (warm|cold)`. NEVER rm snapshot folders by hand (corrupts msb's index; experiments §6).
  Sweep (`snapshots/sweep.go`): at startup then every `-snapshot-sweep` (10m): finish
  retired deletes, orphans (own prefix groups, >10 min old), forget missing rows, expire
  by `-snapshot-max-age` (168h), LRU-evict over `-snapshot-budget` (20GB). Manager.Prefix
  isolates tests (`frtestNNN`) from the server's `forgerun-*` groups. Empty group folders
  are left alone on purpose. Owner dropped lockfile fingerprints (deps_fingerprint empty).
  Pending owner check: warm vs cold timing on a real Node repo with the real key.

- **Pull requests (done, design in memory/docs §7–8; superseded in part by "Branches always" above):** `GITHUB_TOKEN` (fine-grained PAT)
  checked at serve startup (`forge.GitHub.WhoAmI`, redacted `forge.Token`). `"pr": true` on
  POST /api/tasks → runner records base commit → agent → patch → summary via
  `agent.Continuer` (Cursor: `--continue --mode ask`, prompt `task.SummaryPrompt`) before
  snapshot cleanup → `publish.Publisher` on the host (shallow fetch of base commit, git
  apply, commit as forgerun, push `forgerun/<task-id>` never forced, open PR into default
  branch). Failures go to pr.error; task still succeeds. Migration 0006. Real test:
  `FORGERUN_GITHUB_TEST_REPO=… GITHUB_TOKEN=… go test ./internal/publish -run GitHub`.
  Pending owner check: one real `"pr": true` task with both keys (summary in ask mode).
- **Follow-ups (done):** `POST /api/tasks/{id}/followups {prompt, model, effort, agent}` and
  `GET /api/tasks/{id}/thread`. tasks.parent_id/thread_id/pr_number/pr_branch (migration 0007);
  unique indexes: one follow-up per task, one queued/running task per thread (mapped to
  store.ErrNotLatest / ErrThreadBusy via pgconn code 23505). Worker builds task.FollowUp
  (branch, PR number, thread start commit, latest summary, earlier requests); runner checks
  out the branch, prompt = context first + request last, summary asks for whole thread;
  publisher pushes on top (never force) and PATCHes the PR body. Agent field accepts only
  the server's agent until a second adapter exists.
- **Stalled-agent watchdog (done):** `serve -agent-idle 10m` (0 = off); activity = agent
  output or file changes under the repo + StatePaths (find -newer marker, polled ≤30s);
  stall → task fails with "agent stalled: … (last output: …)". Default is cautious until
  real Cursor quiet periods are measured. The summary step isn't watched.
- **Claude Code + multi-agent (done):** `agent.ClaudeCode` (setup token
  CLAUDE_CODE_OAUTH_TOKEN, IS_SANDBOX=1, stdin closed, `--model <family> --effort <e>`,
  summary via `--continue --permission-mode plan`), image `images/agent-claude` (owner must
  `docker push depak7/forgerun-agent-claude:dev`), migration 0008 (sonnet/opus/fable × efforts,
  not ZDR). `agent.Set` = adapters + credential source (env, read per task). RULE (memory):
  agents are never gated by configured keys; request picks agent+model; missing credential
  refuses only that agent's tasks. serve `-agent` = default agent. Experiments §9.
  Next (owner deferred retry-publish): review comments from GitHub, UI, per-user keys. Test repo: github.com/depak7/playground
  (cleaned); delete the PAT after experiments (it's in chat history).
- **First real end-to-end run (2026-10-15): passed.** playground PR #5: Cursor opened it,
  a Claude Code follow-up pushed a 2nd commit and rewrote the description for the whole
  thread. Fixed on the way: relative out/ broke publishing; live log 404 while running;
  Cursor self-updated (+550 MB snapshots) → `--disable-auto-update`; summary claimed changes
  were uncommitted. Keys live in git-ignored `.env`; start with
  `set -a; . ./.env; set +a; go run ./cmd/forgerun serve`. Postgres tests now need
  FORGERUN_TEST_DATABASE_URL=…/forgerun_test (guarded: must end in _test).
- **Web UI (done, 2026-10-15):** commits 8ef7123 → 3eed76f. Tasks (threads list, filters,
  live tail), New task (repo, agent, model/effort, PR switch, warm/cold badge), Thread (steps
  as a conversation; log/diff/summary pane; cancel; retry as follow-up; follow-up box picks
  agent + model or says why it's closed), Settings (read-only: keys, PRs, snapshots, models),
  404. Live log polls with `Range: bytes=N-1-` and drops the overlap byte (no 416 spam).
  QA pass with real runs on playground (PR off): create → live → diff/patch, cancel, links,
  phone width — all fine. QA left 3 test tasks in the dev DB; owner said keep the task list.
- **Branches always, PR optional (2026-10-15):** every task with changes is pushed to
  `forgerun/<prompt-slug>-<id tail>` (publish.Branch); `pr` only decides whether a PR is opened.
  Follow-ups work on any thread with a branch and may pass `"pr": true` to open the PR later.
  The diff lives in tasks.diff (migration 0009 dropped patch_path); `GET /api/tasks/{id}/diff`
  replaced /patch; summary.md is gone (summary was already in the DB) and a summary is asked
  for whenever there are changes. Only agent.log stays on disk (move behind a storage
  interface when workers are distributed). serve refuses to start without GITHUB_TOKEN;
  with a publisher, only github.com repos are accepted. The CLI `run` still writes
  out/<id>/changes.patch itself (no DB there).
- **Snapshot bloat (found + fixed 2026-10-15):** microsandbox's qcow2 layers never give back
  space freed in the guest (fstrim in the VM reports success; files don't shrink), so rolling
  snapshots only grow (playground/cursor: 7 MB of files, 20 → 84 MB). Save now measures the
  VM's used bytes (df) and drops the new snapshot when size > 2×used + 64 MB; the next task
  starts cold and saves a compact one. Worth reporting upstream to microsandbox.
- **Dev DB cleared for a demo (owner's request):** no task rows; snapshots kept (warm starts).
  Test branches from QA remain on github.com/depak7/playground.
- Known flaky test: worker TestUserCancel (cancel between Claim and pool registration).
- **Real-key check pending (owner will do it):** run a task with an explicit model
  (e.g. `claude-opus-5-5`, effort `high`) to confirm Cursor accepts our `--model` flag.
- Optional polish: when `-require-zdr` hides the chosen `-model`, the error says
  "unknown model" rather than explaining ZDR.


## Since 2026-10-16 (accounts, split, deploy)

- **Live sessions** (493f805): a thread keeps its VM between messages (agents --continue);
  nothing is pushed until POST /api/threads/{id}/push (squashed commit, optional PR with the
  agent's summary). Questions (`## Questions` → tasks.asked) and plan-first (tasks.plan,
  read-only: Claude plan mode, Cursor ask mode) on top (09b818c).
- **Accounts** (bdfc4d9, cb6d210): GitHub OAuth App sign-in (GITHUB_OAUTH_CLIENT_ID/SECRET,
  FORGERUN_SECRET_KEY, FORGERUN_PUBLIC_URL, FORGERUN_ADMINS). users/logins tables (0012),
  tokens AES-GCM sealed (internal/seal), tasks.owner_id; getRecord/threadTasks are the
  ownership choke points (someone else's task = 404). Pushes/PRs/repo checks use the owner's
  token (PublishRequest.Token); GET /api/repos feeds the New task picker. No OAuth vars =
  local mode (admin, no login).
- **Private repos** (4ffd615): fetched on the host (publish.Fetcher → tarball →
  task.HostClone/HostFetch, tar --no-same-owner); the VM never holds a GitHub credential.
- **Limits** (36ad669): -user-live 1, -user-turns-per-day 20 (admins exempt), admin pause
  switch (POST /api/admin/pause, in memory).
- **Orchestrator / worker split** (60f3f47, 1766fb7): `forgerun server` (no VMs) + `forgerun
  worker -server URL` (FORGERUN_WORKER_TOKEN). internal/remote: long-poll claim with session
  affinity (store.ClaimFor), log streaming, finish with retries, 2s heartbeats carrying
  commands (cancel/end/summarize), reaper fails turns no worker reports for 30s. Agent keys
  live on workers (they report agents they have keys for). Worker snapshot record =
  snapshots.FileStore (~/.forgerun/worker), group prefix "forgerunw". VM names prefixed
  fs-/fw-; each process removes its own leftovers at startup (sandbox.RemoveLeftovers).
- **Deploy** (d921f7d): Dockerfile (forgerun server), deploy/docker-compose.yml (Postgres +
  forgerun + Caddy auto-HTTPS), docs/deploying.md. Container orchestrator smoke-tested with
  the Mac worker.
- **microsandbox DB was corrupted on 2026-10-16 11:35** (msb.db header gone, cause unknown:
  likely an interrupted write). Fixed by moving it aside (backup ~/msb.db.broken-2026-10-16);
  old snapshot index lost, snapshots rebuilt as used.
- **Mistake to remember:** a broad `delete from tasks` during test cleanup also deleted the
  owner's own palindrome thread. Only ever delete test rows by their IDs.
- Instabox (instabox.sh) machines have no KVM: can't host microsandbox (memory note).
- Direction discussed: sandboxes are a commodity; the harness (sessions, review-then-push,
  multi-agent) is the product. Ideas not started: provider interface (Instabox/E2B as VM
  backends), an in-machine harness running several agents (race two agents on one task).

## Since 2026-10-22 (OpenCode)

- **OpenCode agent** (f85fa7e): `opencode`, on OpenCode's own hosted models (`opencode/<id>`).
  Free models (big-pickle = default, *-free) need no key but only work from the OpenCode CLI;
  paid ones need OPENCODE_API_KEY (OpenCode Console *service account* key, "Inference only")
  and credit in the workspace (the owner's had none on 2026-10-22: 402 Insufficient funds).
  Adapter uses `--format json`; events → plain log, last words → reply (agent.Replier).
  Image depak7/forgerun-agent-opencode:dev pushed to Docker Hub.
  docs/experiments.md §12.
- **Keyless models** (models.keyless, migration 0013): run without the agent's key. The API
  checks the key after resolving the model (checkKey). Workers report `adapters` (all agents)
  as well as `agents` (keys set); a worker with no keys starts and runs keyless models.
- Tested end to end on 2026-10-23 in split mode (test orchestrator :8091, db forgerun_e2e,
  keyless worker): task, follow-up (--continue), plan with questions, push → branch
  forgerun/add-a-file-hello-py-with-a-function-55777a on depak7/playground.
- Agent images have no Python (Node base): agents can't run Python tests. Not fixed yet.
- The owner's GITHUB_TOKEN was dead on 2026-10-22 (401); renewed, expires 2026-11-21.
- **Next:** deploy the orchestrator on Heroku (Eco dyno, container stack via heroku.yml) with
  Neon Postgres (direct, not -pooler, URL); worker on the owner's laptop. Needed: listen on
  $PORT, accept DATABASE_URL, one dyno only (worker registry is in memory), and keep turn logs
  in Postgres (Heroku's disk is wiped on restart; owner to confirm). Plan given, not started.

## Since 2026-10-23 (live deploy)

- Orchestrator live on Heroku (app forgerun-depak7, one Eco dyno, container stack, image built
  locally with `docker buildx --platform linux/amd64 --provenance=false` and pushed to
  registry.heroku.com/forgerun-depak7/web, then `heroku container:release web`). Neon Postgres
  (pooler URL; works). Domain https://forgerun.depak.dev (CNAME at name.com → herokudns, ACM cert).
  FORGERUN_PUBLIC_URL = the domain. Repo stays host-neutral (memory: host-agnostic-repo).
- OpenCode's paid models switched off in the live DB (`UPDATE models SET enabled=false WHERE
  agent_id='opencode' AND NOT keyless`): only free ones show.
- Sign-in: the owner first made a GitHub *App* (client id Iv23li…: 8h tokens, install-only repo
  access); asked to replace it with an OAuth App (Ov23li…). Check which is set before testing.
- Agent images are now multi-arch (linux/amd64 + linux/arm64) under the same :dev tags (builder
  `forgerun-multi`, docker-container driver). Cursor CLI moved to 2026.10.22 in the rebuild.
- Worker to run on the owner's old x86_64 Linux laptop (systemd user service; steps given in chat).
- **install.sh + forgerun doctor** (2026-10-24): one-line installer (questions first, then unattended:
  packages, Go into ~/.local/go, Node for serve, clone/build ~/forgerun, env file 600 with quoted
  values, doctor, systemd/launchd service; rerun = update). doctor = internal/doctor (setup checks
  only, Env-injected; roles worker/serve/server) + cmd/forgerun/doctor.go; GET /api/worker/hello
  checks the worker token (live on Heroku). Tested: Ubuntu container (worker, serve, interactive via
  `script`), Mac (scratch HOME; launchd plist validated with a stand-in launchctl: loading a real
  service was blocked by the permission classifier). Landing page has the install section (live).
  The curl URL only works once main is pushed to GitHub.

## Since 2026-10-24 (gVisor backend)

- internal/sandbox is now two interfaces: Backend (New/Restore/snapshots/leftovers/EnsureRuntime)
  and Sandbox (Run/Stream/WriteFile/Destroy/TakeSnapshot/Compact). Microsandbox{} is one;
  GVisor (gvisor.go) the other: Docker + runsc, a Docker network per sandbox, container's
  main process = `sleep <lifetime>` (self-destructs), commands in their own process group
  (set -m) so cancel kills them inside, snapshots = docker commit (flattened past 60 layers).
- internal/secretproxy: forgerun's key proxy for gVisor. Own CA (in memory; cert written to
  the state dir and mounted read-only), one listener per sandbox on its network's gateway
  (a connection only gets its own sandbox's keys), random placeholders, intercept only
  hosts with a secret, tunnel the rest, swap in headers and query, streams.
- -sandbox auto|microsandbox|gvisor (env FORGERUN_SANDBOX) on serve/worker/run/doctor;
  auto = microsandbox on Apple Silicon or usable /dev/kvm, else gvisor on Linux. Heartbeat
  and Settings show each worker's backend. Doctor: gVisor check; no-KVM is a warning there.
  Installer: on Linux without /dev/kvm offers gVisor (installs Docker + runsc w/ sha512,
  runsc install, docker group). Claude Code runs with ENABLE_CLAUDEAI_MCP_SERVERS=false.
- docs/experiments.md §13. Tests: unit (fake docker: no real key in any docker arg),
  TestGVisorReal (FORGERUN_GVISOR=1; run via out/gvexp/itest.sh in privileged Ubuntu with
  -v /var/lib/docker), end to end via out/gvexp/e2e.sh.
- Results 2026-10-25: thread + follow-up + push on a gVisor worker; snapshot 11.4 MB via docker
  commit; warm start 6.8 s vs 28.4 s cold; cancel kills the command's whole tree (FORGERUN_EXEC
  env marker; `set -m` needs a tty, so no process groups). runsc must run with
  --overlay2=none (own runtime entry forgerun-runsc) or docker commit captures gVisor's overlay
  blob (1.1 GB) and loses the files.
- Fixed: OpenCode retried forever on free-tier limits ("Free usage …", 429) while writing its
  own logs, which the watchdog counted as activity. Agents may now name their activity paths
  (agent.Watched; default StatePaths, so Claude Code's transcript still counts); OpenCode's
  are none (output + repo only), and when stopped it reports its last logged model error.
  OpenCode also runs with --print-logs --log-level ERROR: each failed model call is logged
  ("! model call failed (n): …") and it's stopped at once on hopeless failures (usage limits,
  credit, credentials/keys, unknown model) or after 5 failed calls. Verified live: a fake key
  stops in 5 s ("Invalid credential"); a normal free run is unchanged (7 s, no log noise).

## Known gaps

- No authentication (binds 127.0.0.1; warns on other addresses).
- Single server instance assumed (startup marks all `running` tasks failed).
- After `kill -9`, a task's VM lives until `MaxLifetime`.
- A cancel landing between Claim and pool registration returns 409 "task is starting".
- Cursor's text output doesn't say which model answered; we record what we requested.

## Gotchas

- zsh doesn't word-split `$VAR` commands; use `docker compose exec -T postgres psql …`.
- macOS `sed` has no `\b`; use Python for word-boundary edits.
- Long pasted shell one-liners break; put experiments in `out/*.sh` (gitignored).
- `go build` skips `_test.go`; `go vet` compiles tests too. Never hand-align; run `gofmt`.
- `sync.Mutex` is not re-entrant: never call a locking method while holding the lock.
- zsh: quote URLs with `?` in curl, and `grep --include=*.go` fails (glob); use `-r` with a path.
- After a UI change, `make build` then restart serve (`pkill -f "forgerun serve"`): the UI is embedded.

- **pi agent (done 2026-11-04):** commits b5a6704, 4e271fe, e89f7b9. agent.Providers = per-model provider keys
  (OPENROUTER/OPENAI/ANTHROPIC_API_KEY); installer asks agents first, then pi's providers. Real run on playground
  passed: refusal without a key, task, follow-up (--continue), plan-first (read-only tools), push. Not tested
  live: pi's summary (only runs when a PR is opened). Image depak7/forgerun-agent-pi:dev pushed (amd64+arm64).
  Next: rename the project (owner's call, later); update Go to the latest 1.26 (stdlib advisories in 1.26.2).

- **Folder handoff (done 2026-11-04):** design docs/shape/2026-11-04-hand-off-local-folder.md. Commits ef4e6c5..c7aebc6:
  folders as a task source (POST /api/folders, {"folder": id}; VM unpacks + fixed-date handoff commit), workers
  download folders, personal tokens (frt_…, Settings, browser-only management), `forgerun mcp` (forgerun_handoff /
  _status / _diff; packs repo top folder + shallow current commit, untracked secrets never sent), push/PR for
  GitHub folders (handoff diff reported by the first turn's VM, PR to the folder's branch), warm snapshots keyed
  folder:<owner>:<name|repo>. Real run passed: mcp → pi → diff applies locally → branch on playground.
  Not done: folder upload cleanup (folders are never deleted); no MCP follow-up tool; no folder upload in the web UI.
