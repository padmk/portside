# Working on Portside

Local dev-server manager: Go daemon + CLI (`cmd/portside`) with an embedded React dashboard (`web/`) and a Swift menu bar app (`macos/`). Built for macOS 26 or later and Linux (x86-64, arm64), both first-class; the menu bar app is macOS-only, and on Linux the dashboard runs in a browser. Keep both platforms working: Linux paths compile and are vetted, and CI runs the systemd user service end to end. Unix-only (process groups, PTYs).

When `AGENTS.local.md` exists in the repository root, read it too: it holds a maintainer's personal notes and is not tracked.

## Commands

```sh
make build        # dashboard (pnpm --dir web build into web/dist) and bin/portside
make check        # go vet, make lint, make test, the dashboard build, the license notices and terminal UI palettes checks
make test         # go test -race, but the pure cores and their checkers without -race
make e2e          # run the daemon package with real processes and isolated state, without cached results
make lint         # golangci-lint (.golangci.yml) and tools/lintcheck; noctx and contextcheck only for code changed since LINT_BASE
make pure         # the pure cores' import rule alone (coreimports), in seconds
make accept       # one change while it is written: pure, go vet, the loop's tests, supervisor and server race tests (RUN=<go test -run pattern>); the mutants when the loop changed or MUTANTS=<name part> is given; the dashboard build and make app when web/ or macos/ changed
make mutants      # the loop's planted mutants, in parallel (LOOP_MUTANT_WORKERS, default 6); MUTANTS=<name part> narrows them
make hooks        # pre-commit hook: gofmt, make lint on the staged packages, tsc for web/
make notices      # regenerate THIRD_PARTY_NOTICES.txt after changing Go or npm dependencies or adding a theme
swift test --package-path macos  # macOS app tests; CI runs them on the macOS runner
make dev-daemon   # isolated daemon on :7980, config and state in .dev/
make dev-open     # sign the browser in; prints the Vite address on the dev daemon's dashboard host
make dev-ui       # Vite on :5173 proxying /api and /auth; open it at http://<dashboard host>:5173
pnpm --dir web check:contrast   # WCAG AA for every theme
```

- Check a change with `make accept` while it is written (`RUN=` for the tests it touches, `MUTANTS=` for the mutants of the rules it touches; changes are judged against the merge base with `CHANGE_BASE`, default `origin/main`). Before it is committed, run the full suite: `make check` (which runs `make lint`), `make mutants` and `make app`.
- `PORTSIDE_DEV_ORIGIN=5173` lets the dashboard host at that port write to the dev daemon. The dashboard host is new on each cold start of a daemon (`<state>/dashboard-host`).
- Clients sign requests with the token in `<state>/auth-token`. For a manual loopback call, pipe the bearer header into `curl -H @-` so the token stays out of process arguments.
- `scripts/linux-service-e2e.sh <binary>` runs the systemd user service end to end with the default config and state locations: run it only on a disposable machine such as an OrbStack one, never on the owner's. `scripts/linux-service-container.sh <linux binary>` runs it in a container with Ubuntu 22.04 and is safe on any machine with Docker.
- `scripts/bench-idle.sh` measures an idle isolated daemon; its numbers are in `docs/how-it-works.md` "Periodic checks".
- Background shell jobs started with `&` ignore SIGINT, so a test whose child traps `INT` fails under them; run such loops through `perl -e '$SIG{INT}="DEFAULT"; exec @ARGV' <command>`. In a Linux container, run the tests with `docker run --init` and iproute2 installed (the tests use `ss`).
- `scripts/tui-acceptance.sh <binary> <port> <work dir>` measures the terminal UI's idle CPU, a log flood and the help's latency in a pty against an isolated daemon; its numbers are in `docs/tui.md` "Quality bar".

CI (`.github/workflows/ci.yml`) runs on Linux for pushes to main and pull requests: `make build`, the notices check, `go vet`, `make lint`, `make test`, `pnpm audit`, `govulncheck`, the contrast check and the Linux service end to end, also on Ubuntu 22.04. The macOS job builds the app and runs `make lint` and `make test`. CodeQL scans Go and TypeScript. macOS runners are expensive, so push finished work in batches. Releases run from a `v*` tag with a `CHANGELOG.md` section; see [docs/development.md](docs/development.md#releases).

## Constraints

- On a Mac where Portside is installed with Homebrew (the owner's machines), never run `make app-install` or `make install`: they overwrite the installed app and command. Use `make dev-daemon`, `scripts/onboarding-preview.sh` or an isolated instance: `PORTSIDE_CONFIG=/tmp/x/portside.toml PORTSIDE_STATE_DIR=/tmp/x/state` with `port = <free port>` in that config. The user's real daemon runs on :7878; do not stop it or its servers.
- Shell exports do not carry over between an agent's separate commands: give every command for an isolated daemon (`daemon stop`, `status`, `tui`) its `PORTSIDE_CONFIG` and `PORTSIDE_STATE_DIR` inline, or stop it by a checked PID. Without them the command reaches the real daemon on :7878. Trash an isolated instance's directory only after its daemon has exited.
- The daemon is the one source of truth and the one place that decides: the dashboard, the macOS app, the terminal UI and the CLI show its state and send it actions. The only logic outside it is starting or updating a daemon that is not running, and that lives in the Go command, not in Swift; the app draws the state stream the command gives it.
- Write no backward-compatibility code: no readers of old state or wire formats, migrations or old protocols. A breaking change ships with a `CHANGELOG.md` note saying what to do (for example, stop the daemon before updating). Downgrades are refused, not supported.
- Defaults stay capable: MCP mode `full` for setup and the dashboard, with `read-only`, `start` and `--dir` as opt-in CLI flags. Add no confirmation steps or mode pickers for safety alone.
- A change to a security or safety guarantee (MCP modes and scope, auth, path checks) comes with focused tests that call the code as users do and fail if the guarantee regresses.
- Never use the em dash character in code, comments, UI copy or docs.
- Keep the product name out of identifiers; derive user-visible names and env vars from `internal/app`, the only place the name is defined.
- macOS builds target Apple Silicon only (arm64) and macOS 26 or later; keep `macos/Package.swift`, `macos/Resources/Info.plist`, the cask template, the CI runners, `scripts/build-macos-app.sh` and `.goreleaser.yaml` in line with the README requirements.
- Config edits must go through `internal/config` so comments survive and invalid text never reaches disk.
- Files written into the config or state directories use `paths.FileMode` and directories `paths.DirMode`: configs can hold secrets in `env` and logs can hold credentials. State files are replaced through `paths.WriteFile` (a fresh private temporary file, then rename); the config through `internal/config`.
- Process termination always targets the process group: SIGINT, then SIGTERM, then SIGKILL. Every group signal goes through `procgroup.Signal` (lint `groupsignal`), and a server's group is signalled only by its shim; the shim imports only what `tools/lintcheck/shimimports.go` allows (lint `shimimports`).
- Tests need no Docker, Tailscale, external network or real config; readiness checks use isolated loopback listeners.
- pnpm is pinned to 12.26.0 with `minimumReleaseAge: 1440`; ask before adding `trustPolicy` exceptions.
- Lint exclusions are narrow and give their reason (a rule in `.golangci.yml` or `//nolint:<linter> // <reason>`); golangci-lint is pinned in `tools/go.mod` (see [docs/development.md](docs/development.md#linters-and-hooks)).
- The loop `internal/supervisor/loop` (`State.Step`) is the single owner of the shim-era lifecycle: servers' intent and history, the run view, the exit ledger, waiters, saves, the shutdown and Close. It is pure; it emits effects that a stateless executor answers once each, checks every precondition in the step that emits an effect, and keeps at most one frame write per connection and one save outstanding. Changes to it keep `internal/supervisor/loop/check` passing (`TestSearch`, `TestWitness`, `TestRules`) and its planted mutants found (`make mutants`; a mutant no check finds is listed in `allowedSurvivors` in `mutants_test.go` with its reason); deeper searches (`LOOP_CHECK=deep`) run one at a time.
- The shim's core `internal/shim/core` (`Step`) and the daemon's run view `internal/supervisor/runview` (`Daemon.Step`, `Classify`) are pure in the same way; changes to either keep `internal/shim/explore` passing and its planted mutants found (`SHIM_MUTANTS=1 go test -run TestMutants ./internal/shim/explore/`). Run its deep levels (`SHIM_EXPLORE=deep`) with `SHIM_EXPLORE_MEM` at most 1500, one at a time.
- Third-party actions in `.github/workflows` are pinned to commit SHAs with the tag in a comment, GoReleaser and govulncheck to exact versions; update a pin together with its comment. CI and releases use `go.mod`'s `toolchain` line; raise it for Go security releases that govulncheck reports.

## Code and docs

| Path | Responsibility |
|---|---|
| `cmd/portside`, `internal/cli` | Entry point and commands |
| `internal/tui` | The terminal UI (`portside tui`), a client of the daemon's API like the dashboard |
| `internal/daemon`, `internal/server` | The daemon process and port choice; the HTTP API, WebSockets, auth and the `*.localhost` proxy |
| `internal/logbuf`, `internal/procgroup` | Terminal scrollback and rendering; the one process-group signal, bounded command waits and group checks |
| `internal/shellenv` | Login-shell environment, executable lookup and per-project launch environments |
| `internal/supervisor` | The lifecycle composed for the API: requests, the state file, tasks, schedules, file watching, memory limits |
| `internal/supervisor/loop`, `internal/supervisor/runview`, `internal/supervisor/host`, `internal/supervisor/shimclient` | The pure lifecycle loop and run view, the goroutine that executes their effects, and the daemon's side of the run files and shim protocol |
| `internal/shim` | The per-server shim process that owns the process group, its pure core and its explorer |
| `internal/api`, `internal/holder` | The HTTP API's wire types; the identity and signalling of a port's holder |
| `internal/config`, `internal/discover` | TOML loading, validation and comment-preserving edits; project detection for `scan` |
| `internal/docker` | Docker Engine client and the container monitor |
| `internal/mcpserver`, `internal/agentsetup`, `internal/agentskill` | The MCP server, coding-agent setup and the agent skill |
| `internal/remote`, `internal/share`, `internal/signing`, `internal/tailnet` | Other computers over Tailscale |
| `web/` | Dashboard (Vite, React, xterm.js), embedded by `web/embed.go` |
| `macos/` | The menu bar app. `MenuPanel.swift` composes the panel, `ComputerSection.swift` shows each computer and `MenuComputer.swift` scopes its links and actions |
| `packaging/`, `.goreleaser.yaml`, `.github/workflows` | Homebrew cask and formula templates, release builds |

[docs/code-map.md](docs/code-map.md) maps every package and its important files and lists what the tests cover; read the entries for the area you change. [docs/development.md](docs/development.md) covers building next to an installed Portside, CI, releases and license notices. [docs/how-it-works.md](docs/how-it-works.md) explains processes, state and upgrades, and [docs/security.md](docs/security.md) the security model. [docs/known-limits.md](docs/known-limits.md) lists the rare cases that end visibly by design; match a new report against it before treating it as a defect.

`README.md` is the landing page for people and for agents that install or use Portside; the user documentation lives in `docs/` by topic, and each fact stays in one place. Keep `SECURITY.md`'s scope in line with `docs/security.md`. Update the README, the docs, `docs/code-map.md` and this file with any change to what users or agents get or to where code lives.
