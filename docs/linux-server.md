# Linux server without a desktop

Portside runs on a Linux machine you reach over SSH, such as a development or staging server: the daemon as a systemd user service, the CLI and coding agents through MCP, the dashboard through an SSH tunnel. CI runs this setup, a systemd user service on Ubuntu, for every change to `main`. Portside is a tool for development servers, not a production supervisor.

## Install and start at boot

Download `portside_<version>_linux_<arch>.tar.gz` (x86-64 or arm64) from the [releases](https://github.com/padmk/portside/releases) and put `portside` on your `PATH` (for example `~/.local/bin`). With Homebrew, `brew install --formula padmk/tap/portside` builds it from source instead (a few minutes), and `brew upgrade portside` updates it. Then:

```sh
portside init                       # writes ~/.config/portside/portside.toml
sudo loginctl enable-linger $USER   # keep user services running without a login
portside service install            # start the daemon now and at every boot
portside doctor                     # check the setup
```

Portside needs `ps` and either `lsof` or `ss` (iproute2, installed on most distributions); `portside daemon logs` uses `tail` or, under systemd, `journalctl`. Desktop notifications need `notify-send` and a desktop session; without one, use `on_crash` instead (below). Docker or Podman is optional too; for rootless Docker, set a Docker context or `DOCKER_HOST` in your login shell ([Containers](containers.md)). How the service runs without a login session is in [How it works](how-it-works.md#on-linux).

## Restarting the daemon

Restart the daemon with `portside daemon restart`, also after an update: it restarts the service; the servers keep running and the new daemon takes them over. `systemctl --user stop portside` stops the daemon the same way, and `portside daemon stop --all` stops every server too.

## Servers that stay up

Give each server a restart policy, `health` when it serves HTTP, and `ready_log` when it only becomes ready after it prints something:

```toml
on_crash = "~/bin/report"           # see below
on_unready = "~/bin/report"
on_recover = "~/bin/report"

[servers.api]
dir = "apps/api"
cmd = "uv run uvicorn api.main:app --port {PORT}"
port = 8100
health = "/healthz"
restart = "on-failure"

[servers.worker]
dir = "apps/worker"
cmd = "uv run python -m worker"
port = 0                            # no port
ready_log = "Worker ready"          # running once it prints this line
restart = "always"
```

A crashed server is started again with backoff, up to 5 restarts in a row ([Server keys](configuration.md#server-keys) has the delays), and running servers come back after a reboot (`restore`, on by default). After that it stays down, `crashed` with the reason, until you start it. systemd restarts the daemon itself if it crashes, so do not also run these apps as systemd units of their own.

## A predictable environment

Servers get the environment of your login shell, so a change to your rc files reaches them at their next start. For an environment that only the config decides, set `login_env = false`: servers then get the systemd service's environment plus `path` and `env` ([Environment](configuration.md#environment)). Files servers create get the service's umask, `0022`, readable by other accounts on the server; set `umask = "0007"` or `"0077"` to keep them to you ([File permissions](configuration.md#file-permissions)).

```toml
login_env = false
umask = "0007"
path = ["~/.local/bin"]             # where uv and other tools are
```

## Crash and health reports

Desktop notifications need a desktop. On a server, set `on_crash`, `on_unready` and `on_recover`: they run your command once a server has crashed for good, when a running one has not answered for a minute (`unready_after`), and when either is ready again, with the details in `PORTSIDE_*` variables ([Hook commands](configuration.md#hook-commands)). With a timer that starts failed servers again, each failed round is another `crashed` report; `PORTSIDE_STREAK` counts them, so report only the first. A server stopped for going over its [`memory_limit`](configuration.md#memory-limit) is reported through `on_crash` too, although it ends `stopped`. When a command itself fails, `portside daemon logs` says so.

A crash of the daemon itself is systemd's to report: `systemctl --user status portside`. While systemd runs the daemon, its output is in the user journal, which `portside daemon logs` reads then.

If the user journal is empty, try `journalctl --user-unit=portside.service -n 100`. On Debian a service account can have its entries in the system journal only. This command can show those entries when the account has permission to read them.

## Reading state from scripts

- `portside check` tells monitors and timers whether everything that should run is running, and never starts a daemon. It exits:
  - 0 when every such server is `running` and still answers on its port and `health`;
  - 1 when one is not, printing each with its status and reason;
  - 2 when it cannot tell: no daemon runs, what answers cannot prove it is yours, the config does not load, or a named server or group does not exist.

  A server should run when it crashed, when `restart = "always"` gave up, and while it is started and not stopped by you; a [task](configuration.md#tasks) counts as healthy while its process runs (not while it waits for its dependencies) and once it exited with code 0, and fails the check after it failed; a task you name must be done, so a running one fails until it ends; name servers or groups (`portside check api worker`) to require exactly those, also after a stop. `--json` prints `ok`, the daemon's `version` and `pid`, and per server `name`, `status`, `expected`, `ready` and `reason` (`ok: false` with `error` for exit 2). In a crontab: `*/5 * * * * portside check api worker >/dev/null || mail -s "dev servers" you@example.com`.
- `portside status --json`: every server with `status` (`starting`, `running`, `stopping`, `stopped`, `crashed`, `exited`, or `blocked` when another process holds its port), `unready` for a running server that stopped answering, `oneshot` for a task and `done` once its last run succeeded, `schedule` and `nextRun` for a scheduled one, `note`, `exitCode`, `restarts`, `restartPending`, `pid`, `port`, `url` and the last lines in `tail`. Fields without a value, such as `exitCode` of a running server, are left out. Each server also carries what the daemon decides for it, always present: `display` (the status to show: `status`, or `external` for a stopped server whose port another process holds, `unready`, or `done`), `hasProcess` (a process runs, stops, or starts with its process launched; a server still waiting for its dependencies has none), `isUp` (a process runs and is not stopping), `heldWhileRetrying` (another process holds the port while a restart or retry is due), and what it offers, as the daemon's lifecycle decides it: `canStart` (a start is taken and has something to do: no process runs, no start is under way and neither the server nor a server it depends on is stopping; during the wait for an automatic restart it starts at once), `canStop` (a stop has something to do: a process runs that is not stopping, a start, restart or automatic restart is to follow, which the stop cancels, or a process outlived its stop's deadline and is stopped again) and `canRestart` (the process runs and a restart is taken: the daemon answers a restart busy while the server is starting, stopping, restarting or waiting for an automatic restart, or while a server it depends on is stopping). The same view is what `/api/state` and `/api/events` send.
- `portside logs <name> -n 200` prints a server's output (`--grep`, `--since 10m`, `-t` for times) and `portside daemon logs -n 100` the daemon's; `-f` follows either.
- `portside ensure <name> --json` starts a server if needed and waits until it is ready.
- The HTTP API on `127.0.0.1` accepts a [bearer token](security.md). It controls every server, so keep it on the machine and give other systems only what you read from it.
- `POST /api/bulk` starts, stops or restarts several servers at once: `{"action": "stop", "groups": ["shop"]}`, with `action` one of `start`, `stop` and `restart`. `groups` names groups (`""` for the servers without one), and the daemon picks the members the action applies to from its own state: a start takes the enabled members that `canStart`, a stop those that `canStop` and a restart those that `canRestart`, the same counts the state sends in `groupActions`. `servers` are exact server names (also temporary copies), and `names` names that are each a server or a group, every member of a group and both when a server and a group share a name, as `portside up`, `down` and `restart` do; the request applies to everything it names together, and a name or group that matches nothing fails the whole request with 404 before anything happens. `"all": true` takes every configured server that is enabled (every one for `stop`), and `"wait": true` makes a start or restart wait until the run it began is ready (a task until it exits with code 0), for at most `timeout` (`"90s"` unless set), and report that run's first failure as its `error`, with its last lines. The answer lists each server with the `error` its action met, if any: `{"results": [{"name": "api"}, {"name": "db", "error": "..."}]}`; an error that has a `code` carries it as a single request's reply does: `busy` (with `retryable`), `port_busy` or `not_saved`. A restart stops every server first and then starts them in dependency order.
- `POST /api/listeners/kill` frees a port: `{"port": 3000, "pid": 4242, "start": "<the listener's start>"}` names the process (`start` is an opaque identity token; send it back unchanged) as `/api/listeners` or a blocked server's `external` shows it, and `"force": true` sends `SIGKILL` instead of `SIGTERM`. It starts nothing: to start a server on the freed port, send its Start afterwards. It answers 200 with `"code": "free"`, 400 with `code` `refused` (a protected process), or 409 with `code` `port_busy` (and the `holder` still on the port after 5 seconds), `busy` (the server holding it is in a transition; try again in a moment) or `changed` (another process holds the port; nothing was signalled); see [Killing processes](security.md#killing-processes). Starts and restarts never end another process.
- `/api/state` and `/api/events` also send `groupActions`: for each group the servers are in (`""` for those without one), how many members a group start, stop and restart apply to, `{"shop": {"start": 1, "stop": 2, "restart": 2}}`.
- `GET /api/health` and the `daemon` of every state carry `api`, the version of this API; it changes when clients built before would misread the state or the requests they send would mean something else. The dashboard, the menu bar app, `portside status` and `portside tui` refuse to show or drive a daemon below the version they need and say to update it (`portside daemon restart`); a daemon from before API versions sends none.

`portside status` exits 0 whatever state the servers are in; use `portside check` for an exit code.

## Coding agents

`portside setup` registers the MCP server and the skill with Claude Code and Codex, through their own CLIs, as on a Mac ([Coding agents](coding-agents.md)). The agent then reuses running servers and reads their logs. For an agent that should only look, register it with `portside setup --mcp-mode read-only`; to limit it to one project, add `--dir` to its registration ([Modes and project scope](coding-agents.md#modes-and-project-scope)).

## The dashboard over SSH

```sh
ssh -L 7878:127.0.0.1:7878 <server>   # on your computer
portside open                         # on the server: prints a sign-in link
```

Open the link on your computer ([Opening the dashboard](cli.md#opening-the-dashboard) has the details). To reach the dashboard from your own computers without a tunnel, see [Other computers](other-computers.md).
