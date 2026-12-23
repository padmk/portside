# How it works

## The daemon

`portside daemon` manages every server process, each through its own shim (below). It listens on `127.0.0.1:7878` and `[::1]:7878` and serves the API, the dashboard (embedded in the binary) and the `*.localhost` proxy, routed by the `Host` header. When 7878 is taken it can move to another port; see [Configuration](configuration.md#the-daemons-port).

[Known limits](known-limits.md) lists the four cases that are always fixed however rare, the generic "busy, try again in a moment" answer a request gets when it collides with a transition, and every other rare case, each of which ends visibly.

## Servers, output and state

Each server runs as `<shell> -c <cmd>` (`bash` unless the config sets [`shell`](configuration.md#editor-terminal-shell-and-docker)) in its own pseudo-terminal and process group, held by a small helper of its own (the shim, with its run directory under `~/.local/state/portside/shims/`) that outlives the daemon, inside the project's tool environment when it has one ([Version managers](configuration.md#version-managers)). A stop sends `SIGINT` (what `Ctrl-C` sends) to the whole process group, so `docker compose` shuts its containers down, then `SIGTERM`, then `SIGKILL`. A run ends only once every process of its group is gone: when the main process exits on its own while processes it started keep running in its group, the run stays until they exit or you stop the server, and the server starts again, also by an automatic restart, only after that. Every wait after `SIGKILL` has a deadline: a group still there then is reported with its id (the stop's error and the server's note) instead of holding the stop, and a start waiting for it fails with that note instead of starting next to it.

The shim does not reap a server's main process when it exits: the exited process keeps the process group's id reserved, so no other program can get that id while signals may still be sent to the group. The shim decides that a group is empty by listing its members (on macOS the kernel's process list for the group, on Linux `/proc`), never from the answer of a signal, which on macOS reports a group whose only member is the exited main process as present; a list that cannot be read counts as "still there". Only once no other member is left does the shim reap the main process, and nothing signals the group after that. The Linux side follows the same rules with Linux's calls, and reads the group's members from its systemd scope when it runs in one.

Every lifecycle decision (when a server starts, stops, restarts, waits for a prerequisite or is left alone) is made in one place, the lifecycle core (`internal/supervisor/loop`): a pure state machine that takes one event at a time (a request, or the result of slow work such as a probe or a process exit) and returns what to do. The rest of the daemon carries that out and reports back; it decides nothing itself, so requests and process exits are ordered the same way whichever comes first. [The lifecycle contract](lifecycle-contract.md) states its rules and guarantees.

The shim writes the server's output to log segments, `~/.local/state/portside/logs/<name>.<n>.log` of up to 10 MiB each, keeping the current and the previous one, with `<name>.log` linking to the newest; the daemon follows them into a 1 MiB in-memory scrollback. Output written while no daemon runs is kept the same way. When a daemon starts, it reads the last 256 KiB of the segments into scrollback, followed by a `daemon restarted` separator unless the output already ends with one, and goes on following the running servers' segments where they are. Restored output has no line timestamps.

The daemon's own output goes to `~/.local/state/portside/daemon.log` (to the journal under systemd). At its start and every hour the daemon cuts a file over 8 MiB to its newest 256 KiB.

`~/.local/state/portside/state.json` holds which servers you want running (each by its record, so a server removed and added again under the same name is a new one), the last exit codes, times and notes, and the [temporary worktree copies](coding-agents.md#worktrees). A daemon restarted without a reboot brings the copies back, a running one reattached to its run; after a reboot a copy comes back only when a run of it is still found. Each write is synced to disk before the daemon relies on it: a server starts only once the file says it should run, and a stop answers only once the file says it should stay stopped and that you stopped it, also for a server that was already down (or with an error when that could not be saved; a start asked meanwhile wins, and the stop answers "started again before the stop ended"). A file the daemon cannot read, or one written by an older version, is kept as `state.json.unreadable` and logged, and the daemon starts with nothing to restore. A server is wanted while it runs, while its start is under way and while an automatic restart is due; one whose start failed (a taken port, a missing folder, a failed dependency) is not, so a restart of the daemon does not start it again and report the same failure twice. A daemon that stops refuses starts and restarts from the moment it begins. A plain stop, restart or update detaches: the servers keep running under their shims and the next daemon takes them over. A stop of every server (`daemon stop --all`) still accepts a stop of one server as the servers end, which keeps that server from starting with the next daemon; the stop answers once the daemon has saved that, or with an error when it could not. Once the servers have exited, the daemon refuses other commands and writes the file once. `last-good-config.json` beside it is a validated copy of the config, used when the file stops loading.

The config and server logs can hold environment values and credentials, so:

- files in the state directory and the config file are created with mode `0600`, directories with `0700`;
- each daemon start removes group and other access from the config file, from `~/.config/portside` and `~/.local/state/portside` with their contents, and, for a state directory set with `PORTSIDE_STATE_DIR`, from that directory, its `logs` and the files Portside keeps in it. Parent directories and other files are never changed.

When the daemon itself crashed, its servers keep running under their shims. The next daemon reads the run directories in `shims/` before it chooses a port or starts anything, takes over every run it can tie to its server, and starts only the wanted servers with no run left. A process outside any run (one a server's command moved out of its process group, for example) is not taken over: a server whose port it holds does not start, and its start names the holder, which the port's kill action can end. That action signals the process only while it is still the one you confirmed: on Linux through a pidfd, on macOS by its start time to the microsecond.

## Periodic checks

Process exits are noticed as they happen, so crashes and restart policies need no polling. On a timer the daemon checks:

- **Readiness:** the port (and `health` path) of each starting server every 400 ms, then every second while it runs ([Stopping and readiness](cli.md#stopping-and-readiness) has when it warns). A server not ready after 10 seconds also gets a `ps` and `lsof` call every 5 seconds to find other ports its processes listen on.
- **Ports:** every 2 seconds, a TCP connection to the port of each server that is not running, to show one taken by another process. Its owner is looked up with `lsof` (or `ss`) only when it is new.
- **CPU and memory:** one `ps` call for all servers, every 2 seconds while a client shows usage, otherwise every 30 seconds; none while no server runs. The sparkline history holds 2-second samples and starts over after a longer gap. Each sample also checks the servers' [`memory_limit`](configuration.md#memory-limit), so limits add no `ps` calls and the numbers below hold with or without them.
- **Listening addresses:** one `lsof` (or `ss`) call when a server becomes ready, and every 30 seconds along with a usage sample while servers run, to tell which may be reachable from the network ([Security](security.md#servers-reachable-from-the-network)). Container ports are checked with each container resync while a local engine publishes one.
- **Config file:** its modification time, every second and before each request from a client.
- **Schedules:** the wall clock against each server's next scheduled run, every 15 seconds, with no process calls or file reads. A comparison of wall-clock time rather than a timer per run, because on macOS the timers' clock stops while the Mac sleeps; a run due meanwhile happens at the first check after it wakes ([Schedules](configuration.md#schedules)).
- **Watched files:** every second per server, or less often for a server whose scan takes long: its next scan waits 50 times as long as the last one took, times the number of servers watched, so watching uses about 2 % of one core at most, whatever the number of files and servers, and a large tree slows only its own server. Only for servers with [`watch`](configuration.md#restart-on-file-changes) that a change could restart, a walk of the directories their patterns can match, comparing each file's path, modification time and size; no process calls. Without `watch` nothing runs.
- **Containers:** the Docker event stream, a full resync every 30 seconds and a stats stream per running container, polled instead for an `ssh://` engine ([Containers](containers.md)).
- **Other computers:** while connected to one, a ping every 15 seconds and a check of the forwarded ports every 2 seconds; while sharing is on, the Tailscale Serve entry is applied again every minute.

An events client (`/api/events`) shows usage unless it connects with `usage=0` or sends `{"usage": false}`; it sends `{"usage": true}` when it shows usage again. The dashboard turns usage off while its tab or window is hidden, and the menu bar app shows usage only while its panel is open. The first client that shows usage gets a sample at once. The daemon sends state to clients only when something changed.

With all servers stopped, an open dashboard went from 30 `ps` calls per minute to zero. With five running, one dashboard and three visible clients both triggered 30 calls per minute. All clients share the same process sample.

The table shows the share of one CPU core used by the daemon, `ps` and `lsof` together, before and after the idle-work changes (builds `4524690b` → `5d2e129d`). It excludes the clients, the servers and the Docker engine.

| Running servers and Docker | No client | Closed panel (`usage=0`) | One showing usage | Three showing usage |
| --- | ---: | ---: | ---: | ---: |
| 0, Docker unavailable | 0.27% → 0.22% | 0.35% → 0.25% | 1.42% → 0.22% | 1.43% → 0.23% |
| 5, Docker unavailable | 0.62% → 0.63% | 0.70% → 0.63% | 2.28% → 1.88% | 2.05% → 2.02% |
| 5, 4 containers | 1.00% → 0.98% | 1.33% → 1.12% | 2.63% → 2.37% | 3.10% → 2.67% |

[Idle benchmark](development.md#idle-benchmark), 18 December 2026. Each cell compares two 60-second samples on an Apple M4 Pro (macOS 27.2.1, 785 to 958 processes), with 21 configured `python3 -m http.server` servers and no file watches. Without Docker the builds ran in sequence. With Docker they ran side by side on separate ports, observing the same four containers throughout. Small differences can reflect background activity.

With four containers and three visible clients, the daemon itself went from 1.07 to 0.76 CPU seconds per minute. In the latter sample, `ps` used 0.69 seconds and `lsof` used 0.15 seconds.

[`watch`](configuration.md#restart-on-file-changes) costs nothing without it. An earlier run measured daemon CPU alone on the same Mac (about 720 processes and 6 running containers), with one running server watching 3,000 Python files in 60 directories:

| Events clients | Daemon CPU without `watch` | With 3,000 watched files |
| --- | --- | --- |
| none | 0.43 s | 1.68 s |
| one with `usage=0` | 0.46 s | 1.67 s |
| one showing usage | 0.63 s | 1.99 s |

That is about 21 ms of CPU per scan, some 7 µs per watched file, or 2 % of one core for 3,000 files; the `ps` and `lsof` calls do not change. More files make the scans less frequent instead of costlier: with 20,000 watched files (about 690 processes) the daemon used 1.48 s per minute with no events client, and a change took a few seconds to notice. Narrow patterns cost less and notice sooner: only the files they match are checked (`scripts/bench-idle.sh --watch FILES`).

Reading listening addresses adds about 2 `lsof` calls a minute while servers run and 2 more while running containers publish ports; on the same Mac with 7 such containers, the 3 to 4 calls took 0.11 to 0.13 s of CPU a minute in all three cases.

## Upgrades

**Upgrading from v0.12 or earlier** requires one interruption. Record the running servers with `portside status` and close any old terminal UI before running `portside daemon stop` with the old binary. After upgrading, run `portside daemon start` and `portside up --wait <name>...` for the servers you want. The new daemon preserves the old state file but cannot restore its running list, exit history or temporary worktree copies. Recreate copies from their worktrees with `portside ensure <name> --dir <path>`.

A running daemon keeps its binary until it restarts. `portside daemon restart` (the app's **Restart** banner runs it for a daemon of another version) stops the daemon and starts the new binary; the servers keep running and the new daemon takes them over, and starts only the wanted servers that have no running process ([`restore`](configuration.md)). Clients retry a refused connection for up to 10 seconds while the daemon restarts. A binary of an older release than the running daemon is refused; development builds on either side are not compared by version. A daemon that cannot prove itself because its token file changed while it ran is ended with `SIGTERM` instead of a request, after the checks in [Security](security.md); `portside doctor` says when that is the case.

`portside daemon stop`, `SIGTERM`, **Stop Daemon** in the app and **Stop daemon** in the dashboard stop only the daemon: servers keep running, and the next daemon takes them over. `portside daemon stop --all`, **Stop Servers** in the app while the daemon is stopped, and `portside service uninstall` stop every server too: the daemon is asked to stop as above, then the command itself takes the state directory's lock and stops every server any daemon started, escalating from `SIGINT` to `SIGTERM` and `SIGKILL` within each server's `stop_timeout`. It says it succeeded only when no process of any server is left, and otherwise fails at one deadline, set when it began (the longest `stop_timeout` plus about 40 seconds), listing each server left with its run ID, process IDs and command. A run whose `spec.json` cannot be read is never signalled, so it is listed; `portside doctor` says what to do with it. Before it chooses a port or starts anything, a starting daemon reads which servers still run, so a port one of them holds is never given to another server. When the list of run directories (`~/.local/state/portside/shims`) cannot be read, no running server is known, so the daemon does not start: it takes no port and starts nothing, and its log says why (`portside daemon logs`, `portside doctor`). A stop that arrives while a daemon starts reaches it once it serves: the daemon then stops, and the servers it restored meanwhile keep running ([known limit L40](known-limits.md)). Sharing and the connection to another computer resume as after any start.

A `portside daemon restart` during which a deliberate stop arrives ends with an error and starts no daemon, so the stop wins.

## The macOS app

The macOS app (`macos/`, Swift) bundles the same binary in `Portside.app/Contents/Helpers/portside`, starts the daemon if needed and follows its event stream. Quitting the app leaves the daemon and your servers running; **Stop Daemon** in its menu stops the daemon and leaves the servers running, and the panel and dashboard window then offer **Start** and **Stop Servers** (`portside daemon stop --all`). When the config file does not load, the daemon keeps running on the last good settings and the app shows the error with **Edit**.

While the dashboard shows another computer, the panel says so with **Disconnect**. Opening a server from the panel or a notification, or **Connect Coding Agents**, asks to disconnect first, since both are about this computer. A server whose port carries the other computer's forwarded server is labeled as such, and **Start** takes the port back.

**Settings** in its menu holds **Launch at Login** (registers the app as a login item), **App Icon**, **Install Command Line Tool** and **Connect Coding Agents** ([Coding agents](coding-agents.md#setup)). The dashboard's getting-started page and its **Settings** (under **Startup**) offer **Launch at Login** too: the window gives the page the setting and whether you have chosen it before (in the menu or the page, kept by the app) at load, and two message handlers that accept only `true` or `false` from the dashboard's own page: `loginItem` for its switch, and `loginItemProposal` for going on with the page's proposal, which the app applies only while you have not chosen yet, so a page loaded before a change in the menu never undoes it. **Settings…** (`⌘,`) in the app menu opens the dashboard's Settings.

## Stopping on purpose

A deliberate stop (`portside daemon stop`, **Stop Daemon** in the app, **Stop daemon** in the dashboard, `portside daemon stop --all`, `portside service uninstall`) leaves `~/.local/state/portside/stopped`, which says `detach` or `all`. `daemon stop` creates it only when none exists, so it never turns `all` into `detach`, and when the daemon refuses the stop it removes only the marker it wrote itself. The file is synced to disk before the command goes on, and the dashboard's **Stop daemon** writes it before the daemon answers, so a crash or power loss right after cannot bring the daemon back. A daemon reads it once, right after it takes the state directory's lock. While it exists the app shows the daemon as stopped instead of starting it again, and a daemon the login service starts exits at once, `all` included, so a `daemon stop --all` cut short (the command killed, the Mac restarted) does not bring servers back; run it again to stop the servers it did not reach. Any explicit start removes it: the app's **Start**, `portside daemon start`, `portside daemon restart` or any command that needs the daemon. While a `daemon stop --all` is under way (it holds `daemon.lock`), a command that would start the daemon leaves `all` in place and says that a stop of every server is under way.

`portside daemon stop` says how many servers keep running. `daemon stop` reports the daemon stopped only once no daemon holds the state directory's lock (`daemon.lock`). A daemon that starts meanwhile holds that lock before it answers, so the command waits for it and asks it to stop as well. It waits as long as the longest `stop_timeout` of your servers plus a minute (SIGTERM and SIGKILL follow within seconds of `stop_timeout`), then fails with the lock's path; the daemon keeps stopping meanwhile.

`portside service uninstall` removes the login service first, so nothing starts a daemon again, then stops everything as `daemon stop --all` does and keeps the state directory's lock meanwhile. When every server stopped it removes the run directories (`shims/`); the lock file, your config, logs and saved state stay. The lock file is never removed, so every daemon and stop of this state directory locks the same file. When a server is left it lists it and leaves the run directories as they are, and `portside daemon stop --all` tries again. When launchd or systemd keeps the service (a failed `launchctl bootout`, or `systemctl --user disable --now` that leaves it enabled or running), uninstall fails with that error, keeps the service file and stops nothing.

## Starting on demand

Any command, the MCP server and the app start the daemon when they need one and none runs.

On macOS launchd starts it, as a job of its own (`app.foreverbeta.portside.daemon.<id>`, one per state directory), so the daemon and its servers do not belong to the terminal, coding agent or app that needed them. That matters with tools that end every process a session started when the session closes. The job is loaded for one start: launchd starts it neither at login nor again after it exits. Its definition is `launch.plist` in the state directory; it hands the daemon the account's and locale's variables, `SSH_AUTH_SOCK`, `PATH` and Portside's own settings (`PORTSIDE_CONFIG`, `PORTSIDE_STATE_DIR`, `PORTSIDE_PORT`, `PORTSIDE_DEV_ORIGIN`) of the command that needed it, and nothing else. Commands that need the daemon at the same moment take turns through `launch.lock`. macOS asks for access to protected folders, such as Documents, in the name of `portside`, not of the terminal.

On Linux, and on a Mac where launchd refuses (such as one without a graphical login, reached only over SSH), the daemon is a detached child process of the command; on a Mac `portside daemon logs` then says why. When the login service below is installed for the same config and state, the service starts it instead on both.

## Login service

`portside service install` writes a launchd agent (`~/Library/LaunchAgents/app.foreverbeta.portside.plist`) or a systemd user unit (`portside.service`). While it is installed:

- a daemon started on demand is started by the service ([Starting on demand](#starting-on-demand) says how it starts otherwise);
- `portside daemon restart` restarts the daemon through it (`launchctl kickstart -k` or `systemctl --user restart`), so the service keeps supervising it;
- the service restarts a daemon that crashes, not one that was stopped.

On macOS, the app's **Launch at Login** is the recommended way to start the daemon at login; the service is for Linux and setups without the app, and `service install` points out when both are on.

### On Linux

systemd stops user services at logout unless lingering is enabled (`sudo loginctl enable-linger $USER`); `service install` and `portside doctor` say when it is off. The unit is wanted by `default.target`, so it also runs without a desktop, and is ordered after `graphical-session.target` without being part of it.

That ordering does not give the daemon a display. The desktop has to import its session variables into the user manager, which most desktops do at login (`systemctl --user import-environment` or `dbus-update-activation-environment --systemd` in their session startup; add one of them to yours if it does not). `service install`, and every start of the service by the CLI, also copy `DISPLAY`, `WAYLAND_DISPLAY`, `XDG_RUNTIME_DIR`, `DBUS_SESSION_BUS_ADDRESS` and `XDG_SESSION_TYPE`, where set, into the systemd user manager, so notifications and opening an editor or terminal work. A `DISPLAY` forwarded over SSH (`ssh -X`, with `SSH_CONNECTION` set or a value such as `localhost:10.0`) is left out, since it ends with the SSH session. `portside doctor` warns when the service runs without a display while you are in a desktop session.

Without systemd (Alpine, Void, Devuan, WSL without systemd), `service install` explains how to start the daemon from your shell profile (`portside daemon start`) or your init system instead.

## Agent sandboxes

A command run inside an agent's sandbox (Codex sets `CODEX_SANDBOX` or `CODEX_SANDBOX_NETWORK_DISABLED`, Claude Code's sandbox `SANDBOX_RUNTIME`) does not start a daemon, since the daemon and every server it starts would inherit the sandbox; the command and the MCP tools ask for `portside daemon start` in a normal terminal, or the app, instead. A running daemon is used as usual; when the sandbox blocks connections to it, the message says so and asks for local network access.
