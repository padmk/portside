# Development

Requirements: Go 1.26+ (`go.mod`'s `toolchain` line names the release that CI uses), Node 26 and pnpm 12.26.0.

```sh
make dev-daemon     # isolated daemon on :7980 (config and state in .dev/)
make dev-open       # sign the browser in; prints the Vite address on the dev daemon's dashboard host (new on each cold start)
make dev-ui         # dashboard with hot reload on http://<dashboard host>:5173 (the session cookie covers every port of that host)
make build          # dashboard + bin/portside
make check-ui       # dashboard regression tests and build
make check          # go vet, make lint, make test, dashboard tests and build, license notices, terminal UI palettes
make test           # go test -race, but the pure cores and their checkers without -race
make e2e            # rerun the isolated daemon scenarios, including crash, upgrade and stop-all
make lint           # the linters (see Linters and hooks)
make pure           # the pure cores' import rule alone, in seconds
make accept         # the checks for one change while it is written (see Checking a change)
make mutants        # the loop's planted mutants, in parallel (see Model tests)
make hooks          # run .githooks/pre-commit before every commit in this clone
make notices        # regenerate THIRD_PARTY_NOTICES.txt
make snapshot       # release archives in ./dist (goreleaser)
make app            # macOS app in dist/macos/Portside.app (scripts/build-macos-app.sh)
swift test --package-path macos   # macOS app tests (daemon command order, cancelled helper calls, the daemon connection and the dashboard window lifecycle with their model tests)
make app-install    # build the app, install it in /Applications and restart the running daemon
make install        # copy bin/portside to ~/.local/bin
```

[Code map](code-map.md) maps the code and lists what the tests cover; `AGENTS.md` lists the commands and the constraints changes must keep.

## Next to an installed Portside

On a Mac that runs Portside from Homebrew, keep that install for daily work and develop beside it:

- `make dev-daemon`, `make dev-open` and `make dev-ui` run an isolated daemon on :7980 with its config and state in `.dev/`.
- `make app` builds `dist/macos/Portside.app`; `scripts/onboarding-preview.sh` runs it as a second instance with its own config, state, daemon and temporary home.
- Anything else runs isolated with `PORTSIDE_CONFIG` and `PORTSIDE_STATE_DIR` in a temporary directory and a free `port`.

Do not run `make app-install` or `make install` there: the first replaces the app in `/Applications` and restarts the running daemon on your build, the second puts another `portside` in `~/.local/bin` that can shadow the one Homebrew installed. Update the installed copy with `brew upgrade --cask portside`, then the reopened app's **Restart** banner.

## API versions

A client can be another version than the daemon it talks to: the app until it upgrades the daemon, the CLI and terminal UI after `brew upgrade`, the dashboard showing another computer. Clients never work out what an older daemon means; each one needs a minimum API version and refuses to show or drive a daemon below it, saying to update that daemon. The daemon's version is `APIVersion` in `internal/api/version.go`, sent as `api` in `/api/health` and every state; the minimums are `MinAPI` there (the CLI's `status` and the terminal UI), `Health.minimumAPI` in `macos/Sources/Portside/Daemon.swift` and `MIN_API` in `web/src/state/live.ts`.

When a change would make an older client misread the state or make a request mean something else, raise `APIVersion` and say on its comment what changed; raise a client's minimum only when that client starts relying on the change, and delete what it did for older daemons. Clients read what the daemon decides (a view's rules, `groupActions`) and send what the user asked for (a bulk request's `groups`), so the rules stay in `internal/api/view.go` alone.

## Checking a change

While a change is written, `make accept` checks it in minutes: `make pure` first (the import rule of the pure cores, which otherwise runs only inside `make lint`), then `go vet ./...`, the loop's tests (`internal/supervisor/loop/...`, without the race detector), and the race tests of `internal/supervisor`, `internal/supervisor/host` and `internal/server`. `RUN=<pattern>` passes `-run` to the race tests. The loop's mutants run when `MUTANTS=<name part>` is given (only those whose name contains it; `MUTANTS=` for all) or, without it, all of them when `internal/supervisor/loop` changed; the dashboard build and `make app` run when `web/` or `macos/` changed. A change is judged by `scripts/changed-since.sh` against the merge base with `CHANGE_BASE` (default `origin/main`), counting committed, staged, unstaged and new files; without a merge base the guarded steps run. On a 12-core M-series Mac, without filters and with every guarded step due, it takes about 7.5 minutes, six of them the supervisor's race tests; every mutant takes under a minute. With `RUN=` naming the touched tests and `MUTANTS=` the touched rule, it takes seconds once Go's test cache holds the packages the change did not touch.

Before a change is committed, run the full suite: `make check` (which includes `make lint`), `make mutants` and `make app`. `make mutants` runs `TestMutants` with a 90 minute timeout.

`make test` runs up to eight independent tests of the supervisor and of the HTTP server at once. Most wait on child processes. Use `make test TEST_PARALLEL=3` to lower the limit. Tests that change process-wide settings, count goroutines or need a port to stay free run separately. The two state-space checkers still run one package at a time.

## Linters and hooks

`make lint` builds golangci-lint and `tools/lintcheck` into `bin/` from the separate module `tools/go.mod`, with this module's toolchain, and runs:

1. `go vet -vettool=bin/lintcheck`: the project's own analyzers. `httpclienttimeout` reports an `http.Client` literal without `Timeout`; a client whose requests carry their own deadline, or one for a WebSocket or another long-lived stream, sets `Timeout: 0` with a comment saying why. `coreimports` reports an import of a pure core (the loop `internal/supervisor/loop`, the shim's core `internal/shim/core` and the daemon's run view `internal/supervisor/runview`) other than `cmp`, `maps`, `slices`, `sort`, `strconv`, `strings` and the other pure cores, which keeps their decisions pure; their tests may import more. `groupsignal` reports a kill with a negative pid anywhere but in `procgroup.Signal`, and a `procgroup.Child` built anywhere but in `procgroup.Of`, so every process-group signal goes through one typed function while the group's leader is an unreaped child of the caller; tests are exempt. `shimimports` holds `internal/shim` and its subpackages to the standard library, their own packages and a short allow-list (`shimAllowed` in `tools/lintcheck/shimimports.go`), since the shim runs for a server's whole life. `make pure` runs `coreimports` alone, and `scripts/check-pure-target.sh` checks in a scratch copy of the tree that `make pure` fails once the loop imports `time` or `internal/config`.
2. golangci-lint with `.golangci.yml`, without `noctx` and `contextcheck`.
3. `noctx` and `contextcheck` over code changed since `LINT_BASE` only (default: the merge base with `origin/main`), since older code calls `exec.Command`, `net.Dial` and the like without a context.
4. `funlen` and `gocognit`, which only print warnings (`LINT_WARN=0` leaves them out).

`LINT_PKGS` narrows a run to some packages. An exclusion is either a narrow rule in `.golangci.yml` with its reason or a `//nolint:<linter> // <reason>` on the line; never disable a linter for the whole tree. To upgrade golangci-lint, run `go get -tool github.com/golangci/golangci-lint/v2/cmd/golangci-lint@<version>` in `tools/`.

`make hooks` sets `core.hooksPath` to `.githooks` for this clone. The pre-commit hook checks the staged files: `gofmt`, `make lint` on the packages of the staged Go files (with `LINT_BASE=HEAD`, no warnings), and `pnpm --dir web typecheck` when TypeScript or the web project's config changes (it needs `pnpm --dir web install` first). `git commit --no-verify` skips it once.

## Model tests

The loop (`internal/supervisor/loop`), the daemon's lifecycle core, is checked by its driver (`loop/check`, see its `doc.go`): a fake world of run directories, shims, connections and a state file that answers the loop's effects in any order, crashes the daemon between any two of them and rebuilds it, with invariants written from the requests and the world's facts. `make test` runs its fast search (60,000 seeded walks, a few seconds) without the race detector; `LOOP_CHECK=deep` runs about thirty times longer and `LOOP_CHECK_SEED` replays one walk with its trace. `TestWitness` holds the scripted traces of the step 3 review's findings, and `make mutants` (`LOOP_MUTANTS=1 go test -run TestMutants ./internal/supervisor/loop/check/`) plants one defect per structural rule and requires each to be found, but those listed in `allowedSurvivors` with the reason no check finds them; a listed mutant that is found fails the run as a stale entry, and a mutant whose build fails or whose run passes its 5 minute bound fails with its own message whether listed or not. Mutants run on `LOOP_MUTANT_WORKERS` workers (default 6, at most `GOMAXPROCS`), each in its own temporary directory with its child on an equal share of the processors, and each reports in its own subtest. A mutant that names a witness runs that witness alone first and the search and every script only when the witness does not kill it, so only mutants the witness misses pay for the search. [The lifecycle contract](lifecycle-contract.md) lists every guarantee with the check that enforces it.

The shim's core and the daemon's run view are checked together by `internal/shim/explore` (see its `doc.go`): a fake kernel, every interleaving of their effects, requests, kernel events, faults and crashes within a budget, the safety invariants at every state and the progress properties at the end of a fair run from every state. The adversary plays the loop: it sends any message of the contract between the two at any time, so the checks are about run ownership and the run view's side of that contract. `go test ./internal/shim/explore/` runs the fast levels in under a minute, which `make test` runs without the race detector; `SHIM_EXPLORE=deep` adds deeper levels (`SHIM_EXPLORE_MEM`, MB, at most 1500; one run at a time). `SHIM_MUTANTS=1 go test -run TestMutants ./internal/shim/explore/` plants each defect listed in `mutants_test.go` through a build overlay and fails unless the explorer finds every one.

## Idle benchmark

`scripts/bench-idle.sh` measures what an idle daemon costs, for the numbers in [How it works](how-it-works.md#periodic-checks).

- It builds the binary (unless given `--binary PATH`) and the events client `scripts/benchclient` into a fresh temporary directory.
- It starts an isolated daemon there on a free port with 21 `python3 -m http.server` servers, 5 of them running (`--servers`, `--running`), the first of them watching that many Python files with `--watch FILES`, and counts the daemon's `ps` and `lsof` calls through wrappers first on its `PATH`.
- It prints the daemon's CPU time and those calls and their CPU over one window each (`--window`, default 60 s): with no events client, with one connected with `usage=0` (the app with its panel closed) and with one showing usage (an open dashboard). Add `--clients 3` for a fourth window with three simultaneous usage streams.
- It never talks to the account's own daemon, stops its daemon and servers on exit, and moves the temporary directory to the Trash with `trash` (or prints its path when `trash` is missing).

It needs python3 and Go and runs on macOS and Linux. Use `--running 0` to measure a fully stopped roster. The daemon observes the existing Docker engine. For a run without Docker, set `DOCKER_HOST` to an absent socket, for example `env DOCKER_HOST=unix:///nonexistent.sock scripts/bench-idle.sh --clients 3`; the daemon then runs with `login_env = false`, so that it uses that socket. The container count comes from `docker ps` at the end. Check that the same containers ran throughout both builds before comparing them.

For the share of one core, add the daemon, `ps` and `lsof` CPU seconds in the same row, divide by the window in seconds and multiply by 100. Only the daemon's “per minute” column is normalized to 60 seconds.

## Continuous integration

- **Linux** (`ci.yml`, pushes to main and pull requests): `make build` (includes `make check-ui`), the license notices check, `go vet`, `make lint`, `make test`, `pnpm audit --prod --audit-level high`, `govulncheck`, the theme contrast check, then the systemd user service end to end on the runner (`scripts/linux-service-e2e.sh`). `scripts/linux-service-container.sh` repeats that check in a container with Ubuntu 22.04 and its systemd 249; it needs only Docker and leaves the machine's own service alone. The first script uses the default config and state locations, so run it yourself only on a disposable machine.
- **macOS** (`ci.yml`, pushes to main, pull requests and on demand from the Actions tab with "Run workflow"): builds the app, runs the Swift tests, `make lint` and `make test`. A new PR revision cancels the previous one. Pushes to main keep their checks because a release may need them.
- Both jobs check out the whole history: `make lint` gets `LINT_BASE` from the pull request's base or the commit before the push.
- **CodeQL** (`codeql.yml`): scans the Go and TypeScript code on the same events and weekly. The Swift app is not scanned.

CI and releases build with the Go version in the `toolchain` line of `go.mod`; the `go` line is the oldest Go that builds from source. Raise the `toolchain` line when a Go security release fixes something `govulncheck` reports.

If GitHub reports that it could not assign a macOS runner, `recover.yml` retries once for a push to the current tip of main or a version tag. It runs on Linux without checking out code. It retries the missing job and its dependents, or the whole run if no job started. It leaves test failures, manual cancellations and any run that reached publication alone. Check the original run for attempt 2. If capacity is still unavailable, the run stays red and publication remains blocked. The release waits up to an hour for checks, including three minutes for a retry to start after a first CI failure.

## Releases

A `v*` tag runs `.github/workflows/release.yml`:

1. Two build jobs, which can read the repository and attest their files but not publish, make the CLI archives for macOS (arm64) and Linux (amd64, arm64) with GoReleaser and the app as `Portside-<version>.zip`. Each archive gets an SPDX SBOM (`<archive>.sbom.json`, made by syft).
2. The release notes are the version's section of `CHANGELOG.md` plus an install footer; a tag without a section fails here.
3. Smoke tests: the macOS archive's binary reports the tag's version and starts and stops a daemon; the app zip, unpacked, passes `codesign --verify` and its bundled command reports the version too.
4. Every published file (archives, SBOMs, `checksums.txt` and the app zip) gets a GitHub build provenance attestation.
5. The `publish` job, which runs none of the built code, checks that the tag points at a commit of `main` whose `ci` and `codeql` runs passed (waiting for runs still in progress), then creates the release from those files.
6. The `tap` job, in the `release` environment (open to `v*` tags only, which only repository admins may create), publishes the cask `Casks/portside.rb` and the formula `Formula/portside.rb` to the `homebrew-tap` repository of the same account. It needs a `HOMEBREW_TAP_TOKEN` secret in that environment (a fine-grained token with contents write on the tap only) and is skipped without it.

Releases are immutable: once published, their files and tag cannot change. Running the workflow from the Actions tab is a dry run: it builds and smoke-tests everything and publishes nothing.

Check a download with `gh attestation verify <file> -R padmk/portside`.

The app is signed ad hoc unless `SIGN_IDENTITY` is set for `scripts/build-macos-app.sh`; notarization needs an Apple Developer account.

## Third-party licenses

`THIRD_PARTY_NOTICES.txt` lists the Go modules, dashboard packages and fonts, and the color themes the palettes come from. It ships in the release archives and in `Portside.app/Contents/Resources` and is served by the dashboard at `/licenses.txt` (through a Vite plugin in `web/vite.config.ts`; Settings, "Open source licenses"). `make notices` regenerates it after a dependency change; `make check`, CI and the release build fail while it is stale.
