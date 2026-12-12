# How it works

## The daemon

`portside daemon` owns every server process. It listens on `127.0.0.1:7878` and `[::1]:7878` and serves the API, the dashboard (embedded in the binary) and the `*.localhost` proxy, routed by the `Host` header. When 7878 is taken it can move to another port; see [Configuration](configuration.md#the-daemons-port).

## Servers, output and state

Each server runs as `<shell> -c <cmd>` (`bash` unless the config sets [`shell`](configuration.md#editor-terminal-shell-and-docker)) in its own pseudo-terminal and process group, inside the project's tool environment when it has one ([Version managers](configuration.md#version-managers)). A stop sends `SIGINT` (what `Ctrl-C` sends) to the whole process group, so `docker compose` shuts its containers down, then `SIGTERM`, then `SIGKILL`. Children left in the group after the main process exits on its own are ended too (`SIGTERM`, then `SIGKILL` after 2 seconds), and the server starts again, also by an automatic restart, only once they are gone. Every wait after `SIGKILL` has a deadline: a group still there then is reported with its id (the stop's error and the server's note) instead of holding the stop, and a start waiting for it fails with that note instead of starting next to it.

Output goes to a 1 MiB in-memory scrollback and to `~/.local/state/portside/logs/<name>.log`, rotated at 10 MiB. When the daemon restarts or upgrades, it reloads the last 256 KiB of the current and rotated files into scrollback, followed by a `daemon restarted` separator unless the output already ends with one. Restored output has no line timestamps.

`~/.local/state/portside/state.json` holds which servers you want running, the process groups in flight, the last exit codes, times and notes, and the [temporary worktree copies](coding-agents.md#worktrees), which only an upgrade in place brings back. A server is wanted while it runs, while its start is under way and while an automatic restart is due; one whose start failed (a taken port, a missing folder, a failed dependency) is not, so neither a restart of the daemon nor an upgrade in place starts it again and reports the same failure twice. A daemon that stops refuses starts and restarts from the moment it begins, while a stop of a server is still accepted as the servers end and keeps that server from starting with the next daemon; the stop answers once the daemon has saved that, or with an error when it could not. Once the servers have exited, the daemon refuses other commands and writes the file once, without the groups. `last-good-config.json` beside it is a validated copy of the config, used when the file stops loading.

The config and server logs can hold environment values and credentials, so:

- files in the state directory and the config file are created with mode `0600`, directories with `0700`;
- each daemon start removes group and other access from the config file, from `~/.config/portside` and `~/.local/state/portside` with their contents, and, for a state directory set with `PORTSIDE_STATE_DIR`, from that directory, its `logs` and the files Portside keeps in it. Parent directories and other files are never changed.

When the daemon itself crashed, the next one stops each leftover process group before restoring servers, but only one it can tie to a server: its main process must have the saved start time (read from `ps` in the C locale, so a daemon started under another locale still recognizes it), or, when that process is gone, every process left in the group must have started between it and the last time the previous daemon saved its state or wrote the server's log. Any other group, such as one whose id another program got since, is left alone and named in the daemon log; the check is repeated before the final `SIGKILL`. Taking a port over signals the process that held it only while it is still that process: on Linux through a pidfd, on macOS by its start time to the microsecond.

## Periodic checks

Process exits are noticed as they happen, so crashes and restart policies need no polling. On a timer the daemon checks:

- **Readiness:** the port (and `health` path) of each starting server every 400 ms, then every second while it runs ([Stopping and readiness](cli.md#stopping-and-readiness) has when it warns). A server not ready after 10 seconds also gets a `ps` and `lsof` call every 5 seconds to find other ports its processes listen on.
- **Ports:** every 2 seconds, a TCP connection to the port of each server that is not running, to show one taken by another process. Its owner is looked up with `lsof` (or `ss`) only when it is new.
- **CPU and memory:** one `ps` call for all servers, every 2 seconds while a client shows usage, otherwise every 30 seconds. The sparkline history holds 2-second samples and starts over after a longer gap. Each sample also checks the servers' [`memory_limit`](configuration.md#memory-limit), so limits add no `ps` calls and the numbers below hold with or without them.
- **Listening addresses:** one `lsof` (or `ss`) call when a server becomes ready, and every 30 seconds along with a usage sample while servers run, to tell which may be reachable from the network ([Security](security.md#servers-reachable-from-the-network)). Container ports are checked with each container resync while a local engine publishes one.
- **Config file:** its modification time, every second and before each request from a client.
- **Schedules:** the wall clock against each server's next scheduled run, every 15 seconds, with no process calls or file reads. A comparison of wall-clock time rather than a timer per run, because on macOS the timers' clock stops while the Mac sleeps; a run due meanwhile happens at the first check after it wakes ([Schedules](configuration.md#schedules)).
- **Watched files:** every second per server, or less often for a server whose scan takes long: its next scan waits 50 times as long as the last one took, times the number of servers watched, so watching uses about 2 % of one core at most, whatever the number of files and servers, and a large tree slows only its own server. Only for servers with [`watch`](configuration.md#restart-on-file-changes) that a change could restart, a walk of the directories their patterns can match, comparing each file's path, modification time and size; no process calls. Without `watch` nothing runs.
- **Containers:** the Docker event stream, a full resync every 30 seconds and a stats stream per running container, polled instead for an `ssh://` engine ([Containers](containers.md)).
- **Other computers:** while connected to one, a ping every 15 seconds and a check of the forwarded ports every 2 seconds; while sharing is on, the Tailscale Serve entry is applied again every minute.

An events client (`/api/events`) shows usage unless it connects with `usage=0` or sends `{"usage": false}`; it sends `{"usage": true}` when it shows usage again. The dashboard turns usage off while its tab or window is hidden, and the menu bar app shows usage only while its panel is open. The first client that shows usage gets a sample at once. The daemon sends state to clients only when something changed.

Measured with `scripts/bench-idle.sh` on an Apple M4 Pro (macOS 27.0.1, about 690 processes) with 5 running `python3 -m http.server` servers out of 21 configured and no containers, over one minute each:

| Events clients | Daemon CPU | `ps` calls | `ps` CPU |
| --- | --- | --- | --- |
| none | 0.35 s | 2 | 0.04 s |
| one with `usage=0` (the menu bar app with its panel closed) | 0.42 s | 2 | 0.04 s |
| one showing usage (an open dashboard) | 0.55 s | 30 | 0.58 s |

With the app's panel closed that is about 0.8 % of one core; an open dashboard brings it to about 1.9 %. To measure on your machine, run `scripts/bench-idle.sh` ([Development](development.md#idle-benchmark)).

[`watch`](configuration.md#restart-on-file-changes) costs nothing without it. Measured the same way on the same Mac (about 720 processes, 6 running containers, so the first row differs from the table above), with one running server watching 3,000 Python files in 60 directories:

| Events clients | Daemon CPU without `watch` | With 3,000 watched files |
| --- | --- | --- |
| none | 0.43 s | 1.68 s |
| one with `usage=0` | 0.46 s | 1.67 s |
| one showing usage | 0.63 s | 1.99 s |

That is about 21 ms of CPU per scan, some 7 µs per watched file, or 2 % of one core for 3,000 files; the `ps` and `lsof` calls do not change. More files make the scans less frequent instead of costlier: with 20,000 watched files (about 690 processes) the daemon used 1.48 s per minute with no events client, and a change took a few seconds to notice. Narrow patterns cost less and notice sooner: only the files they match are checked (`scripts/bench-idle.sh --watch FILES`).

Reading listening addresses adds about 2 `lsof` calls a minute while servers run and 2 more while running containers publish ports; on the same Mac with 7 such containers, the 3 to 4 calls took 0.11 to 0.13 s of CPU a minute in all three cases.

## Upgrades in place

`portside daemon restart` upgrades a running daemon in place:

1. The command asks the daemon to run the command's own binary.
2. The daemon checks that binary (`<binary> version --handoff`: it must run and read this daemon's handoff format; development builds too), writes `handoff.json` to the state directory with each server's process, start time, terminal and state, and re-executes the binary in the same process.
3. The new daemon checks every server's process and terminal, then takes them all over in one step before it reads any output or exit, and acts on an exit only once it has restored the state (none at all when a `daemon stop` came during the switch); a server it cannot take over is ended and restored as after a crash. A server that exited during the switch counts as crashed: its restart policy restarts it, or its `on_crash` command runs and it stays down, whatever `restore` says. It removes `handoff.json`.

Servers stay children of the daemon and their terminals stay open, the listening sockets carry over (requests made meanwhile wait instead of failing), and launchd or systemd see no exit. Output a server writes during the switch waits in its terminal for the new daemon.

The daemon refuses the upgrade, and keeps running the old binary, while:

- a server is starting (freeing its port, reading its environment) or stopping, until every process it started has exited, or the processes a server's exited process left behind are being ended;
- a process group of a server is still present after `SIGKILL`;
- a server waits for its `ready_log` line, which could otherwise slip between the two daemons; that wait lasts at most 2 minutes ([configuration](configuration.md));
- a Compose job runs, or a port is being freed for a server.

The refusal names the server and what it is doing, so you can try again once that is over. A server waiting for its dependencies does not hold the upgrade up: the new daemon starts it, and an automatic restart waiting for its prerequisites goes on as one, with its round's restarts and without starting them.

It also stays on the old binary, with nothing changed, when the new one does not run or cannot take the servers over (a release before the current handoff format, for example). Downgrades are not supported: a binary of an older release than the running daemon is refused, by the command and by the daemon. Development builds on either side are not compared by version.

Automatic restarts keep their place: a pending one keeps its time, and a running server keeps the restarts its round has used.

The command waits up to 30 seconds for the daemon to answer with the new version; if none answers, it starts a fresh daemon, which restores servers as after a crash.

A daemon that cannot upgrade in place, because it has no upgrade route or none runs, is stopped and started instead, which restarts its servers. A daemon that cannot prove itself to the CLI gets nothing signed: it is stopped with `SIGTERM` once the CLI has checked that it is your account's process listening on the daemon port and holding this state directory's lock. The menu bar app shows such a daemon's version with a **Restart** button.

### From the menu bar app

The app upgrades a daemon older than its bundled binary on its own when it starts or reconnects, as after `brew upgrade --cask portside`, which reopens the app it quit:

- It runs `portside daemon restart --in-place`, which only upgrades in place and fails instead of stopping the daemon, so servers never restart for it.
- It tries once per daemon version while it runs and shows nothing when it works; a daemon it could not upgrade keeps the **Restart** banner, with the reason.
- Only releases compare (the binary decides and reports `outdated` in `daemon info`): a development build or an equal version is left alone, and a newer daemon gets a note to update the app.

`portside daemon stop`, `portside service uninstall`, **Stop Daemon and Servers** in the app and **Stop daemon** in the dashboard stop every server, also when the stop arrives during an upgrade: the new binary checks for the stop when it takes over and again just before it serves, and stops instead of serving. Sharing and the connection to another computer resume as after any start.

A `portside daemon restart` (also with `--in-place`) during which a deliberate stop arrives ends with an error and starts no daemon, so the stop wins.

## The macOS app

The macOS app (`macos/`, Swift) bundles the same binary in `Portside.app/Contents/Helpers/portside`, starts the daemon if needed and follows its event stream. Quitting the app leaves the daemon and your servers running; **Stop Daemon and Servers** in its menu stops them, and the panel and dashboard window then offer **Start**. When the config file does not load, the daemon keeps running on the last good settings and the app shows the error with **Edit**.

While the dashboard shows another computer, the panel says so with **Disconnect**. Opening a server from the panel or a notification, or **Connect Coding Agents**, asks to disconnect first, since both are about this computer. A server whose port carries the other computer's forwarded server is labeled as such, and **Start** takes the port back.

**Settings** in its menu holds **Launch at Login** (registers the app as a login item), **App Icon**, **Install Command Line Tool** and **Connect Coding Agents** ([Coding agents](coding-agents.md#setup)). The dashboard's getting-started page and its **Settings** (under **Startup**) offer **Launch at Login** too: the window gives the page the setting and whether you have chosen it before (in the menu or the page, kept by the app) at load, and two message handlers that accept only `true` or `false` from the dashboard's own page: `loginItem` for its switch, and `loginItemProposal` for going on with the page's proposal, which the app applies only while you have not chosen yet, so a page loaded before a change in the menu never undoes it. **Settings…** (`⌘,`) in the app menu opens the dashboard's Settings.

## Stopping on purpose

A deliberate stop (`portside daemon stop`, **Stop Daemon and Servers** in the app, **Stop daemon** in the dashboard, `portside service uninstall`) leaves `~/.local/state/portside/stopped`. While it exists the app shows the daemon as stopped instead of starting it again. Any explicit start removes it: the app's **Start**, `portside daemon start` or any command that needs the daemon.

`portside daemon stop` and `service uninstall` report the daemon stopped only once no daemon holds the state directory's lock (`daemon.lock`). During an upgrade in place the new binary holds that lock before it answers, so the command waits for it and asks it to stop as well. It waits as long as the longest `stop_timeout` of your servers plus a minute (SIGTERM and SIGKILL follow within seconds of `stop_timeout`), then fails with the lock's path; the daemon keeps stopping meanwhile.

## Login service

`portside service install` writes a launchd agent (`~/Library/LaunchAgents/app.foreverbeta.portside.plist`) or a systemd user unit (`portside.service`). While it is installed:

- a daemon started on demand is started by the service;
- `portside daemon restart` restarts the daemon through it (`launchctl kickstart -k` or `systemctl --user restart`) when the daemon cannot be upgraded in place, so the service keeps supervising it; an in-place upgrade keeps the service's process;
- the service restarts a daemon that crashes, not one that was stopped.

On macOS, the app's **Launch at Login** is the recommended way to start the daemon at login; the service is for Linux and setups without the app, and `service install` points out when both are on.

### On Linux

systemd stops user services at logout unless lingering is enabled (`sudo loginctl enable-linger $USER`); `service install` and `portside doctor` say when it is off. The unit is wanted by `default.target`, so it also runs without a desktop, and is ordered after `graphical-session.target` without being part of it.

That ordering does not give the daemon a display. The desktop has to import its session variables into the user manager, which most desktops do at login (`systemctl --user import-environment` or `dbus-update-activation-environment --systemd` in their session startup; add one of them to yours if it does not). `service install`, and every start of the service by the CLI, also copy `DISPLAY`, `WAYLAND_DISPLAY`, `XDG_RUNTIME_DIR`, `DBUS_SESSION_BUS_ADDRESS` and `XDG_SESSION_TYPE`, where set, into the systemd user manager, so notifications and opening an editor or terminal work. A `DISPLAY` forwarded over SSH (`ssh -X`, with `SSH_CONNECTION` set or a value such as `localhost:10.0`) is left out, since it ends with the SSH session. `portside doctor` warns when the service runs without a display while you are in a desktop session.

Without systemd (Alpine, Void, Devuan, WSL without systemd), `service install` explains how to start the daemon from your shell profile (`portside daemon start`) or your init system instead.

## Agent sandboxes

A command run inside an agent's sandbox (Codex sets `CODEX_SANDBOX` or `CODEX_SANDBOX_NETWORK_DISABLED`, Claude Code's sandbox `SANDBOX_RUNTIME`) does not start a daemon, since the daemon and every server it starts would inherit the sandbox; the command and the MCP tools ask for `portside daemon start` in a normal terminal, or the app, instead. A running daemon is used as usual; when the sandbox blocks connections to it, the message says so and asks for local network access. Outside a sandbox, a daemon started on demand is a detached child process, or the login service when it is installed for the same config and state.
