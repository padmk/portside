# Changelog

## Unreleased

- **Changed, upgrades in place:** the daemon checks that the new binary can take over its servers before it hands anything over, and refuses one that cannot (also a development build) with the reason, changing nothing. It also refuses, naming the server and what it does, while a server is starting, stopping or still waiting for its `ready_log` line, and while a Compose job runs or a port is being freed; try again once that is over. A server waiting for its dependencies does not hold it up.
- **Removed, dashboard:** the Polish translation and the language setting; the dashboard is in English. A language chosen in an earlier version is ignored.
- **Removed, CLI:** `portside daemon restart --allow-downgrade`. Downgrades are not supported: a daemon of a newer release than the command, or a binary of an older one, is refused.
- **Changed, config:** a server waits at most 2 minutes from its start for its `ready_log` line. After that it keeps running but stays `starting` with the note `no line matching ... within 2m`, servers that `depends_on` it keep waiting, and a matching line that comes later does not count.
- **Fixed, upgrades in place:** a server on the last automatic restart its round allows no longer gets a fresh budget from an upgrade, and the new daemon takes every server over in one step before it acts on any exit, so one that ended during the upgrade is handled with all the others in place, and only once the state is restored. An automatic restart waiting for a prerequisite you stopped goes on as one, without starting the prerequisite, and an upgrade waits while the processes a server's exited process left behind are being ended. A server removed from the config while a stop interrupted the upgrade is stopped once the new daemon can see it exit, instead of being reported as still present after `SIGKILL`.
- **Removed, config:** `retry_after`. A config that sets it still loads, with a warning that it has no effect, and a server that waited for such a retry stays down after the upgrade; automatic restarts follow `restart = "on-failure"` or `"always"` alone, and the dashboard and the terminal UI no longer offer it.
- **Changed, restarts:** `on-failure` and `always` share one budget of 5 restarts, which a run longer than a minute resets; once it is spent the server is `crashed` with the reason, also under `always` after clean exits. The note shows the attempt, such as `restart 2 of 5 in 4s`. A start that fails before its process runs (a taken port, a failed dependency) is never restarted.
- **Changed, memory limits:** a server over its `memory_limit` is stopped, not crashed: it ends `stopped` with the usage and the limit in its note, `on_crash` runs and a desktop notification says so (also while the app is open), and it stays stopped until you start it, whatever its `restart` policy.
- **Changed, file watching:** a change restarts only a server or task that is running; it no longer starts one that crashed, exited or waits for a restart.
- **Changed, schedules:** runs missed while the computer slept or the daemon was not running are skipped instead of made up once.
- **Changed, rename:** renaming a server stops it under its old name and adds the new name with a log of its own, which the dashboard's form starts when the old one was running; a rename in the file leaves it stopped. It no longer carries the running process and its log over.
- **Changed, worktree copies:** a temporary copy keeps the definition its server had when the copy was created, instead of following later config edits. Copies survive an upgrade in place but not a cold start of the daemon; the next `ensure` with `--dir` creates them again.
- **Changed, ports:** starts and restarts never end another process. A server whose port another process holds is blocked, naming the process, and **Stop it and start** (the dashboard, the terminal UI's `t` or `:stop-and-start`, the panel) stops that process after you confirm and then starts the server. It sends `SIGTERM`, checking right before that the same process (pid and start time) still holds the port; a process still listening on the port after 5 seconds, on any address, is reported with **Force kill** (`SIGKILL`) instead of being killed by itself. A Stop of the server meanwhile, from any client (also of its group, or of all servers), removing it from the config, or the daemon's shutdown cancels it, and the server is not started; a failure is shown in every client, also the panel. Kill in the ports overview works the same way. `--takeover` is gone from `up`, `restart` and `ensure`; their error about a busy port says how to free it ([Killing processes](docs/security.md#killing-processes)).
- **API:** version 2. Starts, restarts, `ensure` and `/api/bulk` take no `takeover`; `POST /api/listeners/kill` takes `port`, `pid` and `start` (the listener's, which `/api/listeners` and a server's `external` now carry), `force` and `thenStart`, and answers with a `code` ([API](docs/linux-server.md#reading-state-from-scripts)). The dashboard, the app, `status` and the terminal UI need a daemon with API 2.
- **Fixed, macOS app:** a project icon that failed to load is fetched again a minute later or from a restarted daemon; the dashboard window, when a load of the page it shows fails, comes back on that page instead of the overview; opening a server of this computer while the dashboard shows another one says so when the disconnect does not take, instead of opening the other computer's server; Launch at Login and the app icon chosen in the panel are what the dashboard's Settings read after a reload.
- **Fixed, macOS app:** the dashboard window opens again on the page it was closed on, without reloading it, and a hidden window no longer reloads after an upgrade in place; after a daemon restart, a sign-in that fails is tried again instead of leaving the page signed out, and Show Logs given meanwhile opens that server; a late failure of an earlier load no longer replaces the dashboard with "Waiting for the daemon".
- **Changed, macOS app:** the menu bar app is in English only, also on a system set to Polish; the dashboard keeps its language setting. The menu bar icon's VoiceOver label says the panel's summary, such as "3 of 5 running" or "Daemon stopped".
- **Fixed, macOS app:** a group's Start in the panel no longer starts its disabled servers, as in the dashboard, and the group's running count no longer counts servers that stopped answering.
- **Fixed, macOS app:** the panel shows one banner about the daemon at a time: Stop while the daemon refuses the app no longer leaves the refused banner next to the stopped one, and Start no longer keeps the config error or refused banner from before while the daemon starts.
- **Fixed, macOS app:** a group in the panel whose servers are all still starting offers Stop, as it does once one of them runs.
- **Fixed, macOS app:** the panel offers Stop wherever a stop has something to do, as the dashboard does: also for a server that crashed and waits for its automatic restart, and Stop All also when every running server has stopped answering. A server still stopping no longer offers Stop again.
- **Fixed, macOS app:** the dashboard window no longer replaces the stopped-daemon or config-error page with a sign-in error whose Try Again does nothing, and keeps the server or settings page it was opened for when the first sign-in has to be retried.
- **Fixed, macOS app:** the panel no longer reports a stopped daemon, or keeps the refused-connection banner, once a daemon runs again or a restart is under way.
- **Fixed, macOS app:** a server of a group removed from the config stays in the panel while it stops; a config with only tasks no longer reads "No servers yet"; a starting or exited server shows its note (such as what it waits for); a row is no longer highlighted when the panel opens again.
- **API:** every server in `/api/state`, `/api/events` and `status --json` carries what the daemon decides for it: `display`, `hasProcess`, `isUp`, `canStart`, `canStop`, `canRestart` and `heldWhileRetrying` ([fields](docs/linux-server.md#reading-state-from-scripts)), which the dashboard reads instead of working them out itself.
- **Fixed, stops and restarts:** a server stopping for a restart (also one given from the CLI) offers Stop in the dashboard, the terminal UI and the panel, also through its group's Stop, since a Stop then keeps it stopped; it no longer offers Restart again.
- **Fixed, other computers:** a server whose port starts forwarding from another computer no longer shows as external, or loses Stop while it waits for a retry, until the next port check.
- **CLI:** `status` shows `unready` for a running server that stopped answering, as the dashboard and the terminal UI do.
- **Fixed, daemon stop:** a server stopped while the daemon stops its servers (`portside down` during `portside daemon stop`) no longer starts again with the next daemon; the stop answers once that is saved, or with an error when the state could not be written, and `down` then no longer starts another daemon to list the servers. Starts and restarts are refused from the moment the daemon begins to stop.
- **Fixed, terminal UI:** a server still waiting for its dependencies no longer offers to attach to a terminal it does not have yet.
- **Fixed, dependencies:** an automatic restart no longer starts a server while a server or task it `depends_on` is not ready. It waits up to 3 minutes for them without starting any (also after an upgrade in place), and then stays `crashed` with a note naming the one it waited for; a Stop ends the wait, and a Start starts them. Every start checks all of a server's prerequisites again right before its process starts, so one that stopped (or still runs but stopped listening on its port) while the start waited for another, or during the start itself, no longer lets the server start, and once the daemon has accepted a shutdown nothing starts: a restart (also of several servers at once), a config change that adds a server to start, a schedule, a file watch or an automatic restart is refused or skipped, so the next daemon start does not bring back a server you never had running.
- **Fixed, stops:** a process group that survives `SIGKILL` no longer makes its Stop, restart or the daemon's shutdown wait forever: 5 seconds after `SIGKILL` the stop fails with an error naming the group, the server stays `stopping` with that note (or, when only members other than its process are left, stopped or crashed with it), and a restart's start is dropped. Until the group has ended, the server offers Stop, which tries again, and a start or an upgrade in place is refused naming the group. A Stop given while the processes a server's exited process left behind are being ended takes that over, so a Start right after it succeeds once they are gone.

## 0.12.2

- **Fixed, macOS app:** the panel's list no longer keeps sliding up and down, with rows drawn out of place, after it appears with servers that are starting (for example after the daemon is stopped and started again from the panel).

## 0.12.1

- **CLI:** `portside` without a command opens the [terminal UI](docs/tui.md) once a config file exists, when standard input and output are both a terminal; piped, in scripts and for coding agents it still runs `status`, and before a config exists it still prints the help.
- **Fixed, starts:** a start asked for right after a server's process exited, before the daemon had collected it, is no longer lost; renaming a server while its start waits for its port keeps the start; a start with `--takeover` replaces a start still under way; and a server shows `starting` from the moment its start is asked for.
- **Fixed, tasks:** a bulk start that restarts a server whose run just ended no longer runs the task it depends on a second time; a server's clean exit no longer shows as a task done once its config is changed to `oneshot = true`.
- **Fixed, stops and restarts:** a Stop given while a restart waits for the server to exit wins, so the server stays stopped; an automatic restart after a crash waits until the processes the crashed one left behind have ended, instead of running next to them; a server removed from the config while its start waits for its port or its dependencies leaves the list at once; a server that depends on one renamed meanwhile still waits for it under its new name instead of failing.
- **Fixed, port takeover and crash recovery:** taking a port over, and ending the process groups a crashed daemon left, signal only the process they identified, never one that got its process id since: on Linux through a pidfd, on macOS by its start time to the microsecond, and the leftover group is checked again before the final `SIGKILL`.
- **Fixed, other computers:** two changes at once to how one forwarded port is mapped or whether it is forwarded leave the setting that the live connection ended up with, so a reconnect no longer brings back the other one; a change that loses to a disconnect is no longer saved, and one that cannot be saved is taken back with the error instead of staying live until the next reconnect.
- **Fixed, dashboard:** a server whose port another process holds while it waits for a retry offers Take over (and Stop) instead of a Restart that fails with the port in use; also after a crash; a server that waits for its dependencies shows no address link, terminal input or usage until its process starts, can still be stopped and restarted, is not started again by its group's Start, and its empty terminal no longer asks to start it.
- **Fixed, macOS app:** Stop, Restart and Start of the daemon given in quick succession run one after another in the order given, instead of overlapping so that the last one could be undone; a stopped connection no longer shows the daemon as connected again from a late update, and no longer leaves an events connection open; a cancelled daemon query no longer starts the daemon.

## 0.12.0

- **Terminal UI:** `portside tui` is a full-screen client of the daemon for Linux, SSH sessions and anyone who prefers the terminal, also on another computer with `--on`. Keys follow lazygit and lazydocker; the footer, `?`, the `x` menu, the `:` command line (completion, history, argument checks) and the `ctrl+p` palette come from one action table ([Terminal UI](docs/tui.md)).
- **Terminal UI, servers and logs:** start, stop and restart, also per group with the dashboard's rules, attach, open, filter and a shell in the server's folder with `E`; logs with search (`re:` for a regular expression), only matching lines, follow, wrap, a time column, line selection and copy over OSC 52 and sideways scrolling; details, environment and metrics.
- **Terminal UI, containers and ports:** Docker containers grouped by Compose project with their logs, details, shell, recreation, rebuild, pull, project start, stop and down and the compose job's output; the listening ports, with kill (asking first, and asking to stop the server on a managed server's port) and port takeover.
- **Terminal UI, config:** `:config` edits the config text in your editor on a private copy and saves it with its revision; `e` edits a server in a form, `n` adds servers from the scan's proposals or an empty form, and `:settings` edits the top-level settings.
- **Terminal UI, other computers and the daemon:** `C` lists your computers (pairing with a hidden code, sharing, forwarded ports) and `:on` switches the session in place; `:daemon` shows the daemon, `:upgrade` and `:restart-daemon` replace or restart it in place, and `:setup` and `:doctor` set up and check the coding agents. Tailscale setup, revoking a paired device and forwarding a port to another local port stay in the dashboard and the CLI.
- **Fixed, logs:** terminal escape sequences that save and restore the cursor, such as docker compose's key bar, no longer leak into kept log lines; a line's cursor moves are replayed instead (overwrites, erases, a redraw of the rows above). This affects `portside logs`, the logs API that the dashboard and the MCP tools read, and the terminal UI.
- **Fixed, logs:** `portside logs` prints characters that reorder or hide text, such as a right-to-left override, as `�`, as the terminal UI shows them, so a log line cannot disguise what it says; `--raw` keeps every byte.
- **Fixed, upgrades in place:** a server waiting for a task during an upgrade no longer runs the task again for the start it already served, also when the task failed.
- **Fixed:** a failed port takeover settles the server as `blocked` instead of leaving the start wanted across a daemon upgrade; config edits through a symlinked config file take the lock of the file they write; a disconnect or a later connect to another computer wins over a connect still under way; `package.json` files with `workspaces` of another shape no longer count as workspaces in `scan`; opening a server or log in a browser reaps the opener process once it exits; secret masking in URLs and environment variables covers empty usernames, slashes in passwords, query-string credentials and `JWT`, `bearer` and `pwd` names.

## 0.11.3

- **Dialogs:** Escape closes the "Discard changes?" prompt and leaves Settings open (the same for the config editor); before, it opened the prompt again. In Chrome and other Chromium browsers, pressing Escape again without a click no longer hides a dialog the dashboard still showed as open, which left the page unresponsive.
- **Settings:** in the macOS app, Appearance shows the app icon chosen in the menu bar app's menu, also when it changed while the dashboard was open.

## 0.11.2

- **Settings, reorganized:** a larger window whose sections fit without scrolling in the app's window, each a few groups of rows (label and explanation on the left, control on the right): General (startup, projects folder, editor, terminal, language), Appearance (mode, a one-row palette, layout and, in the macOS app, the app icon), Servers, Events, Environment, Coding agents and Advanced. **Save** stays in the footer on every section and says when there are unsaved changes, and closing with unsaved changes asks first.
- **Settings, new:** the dashboard's `port` can be set (empty lets the daemon choose; it applies after a daemon restart), and Advanced has the config file (edit it in the dashboard or open it in your editor), the server logs folder and **Computers** ([Settings and the server form](docs/dashboard.md#settings-and-the-server-form)).

## 0.11.1

- **Every setting in the dashboard:** Settings has sections (General, Servers, Environment, Events, Docker, Coding agents) that edit the config file's top-level keys, from the projects folder, `restore` and `notify` to `path`, `env`, `login_env`, `umask`, the hook commands and `docker_start`, with one **Save**, the daemon's errors, defaults as placeholders and the daemon's version in the footer. Only `port` stays in the file. A server's form has **It's a task (runs once)** and an **Advanced** section with every other server key: `ready_log`, `ready_after`, `stop_timeout`, `retry_after`, `memory_limit`, `enabled`, `schedule`, `watch`, the hook commands, `unready_after`, `wrap`, `umask`, `lan`, `open`, `icon` and `projects`. Saves change only the keys you edited and keep your comments; a value set back to its default is removed ([Settings and the server form](docs/dashboard.md#settings-and-the-server-form)).
- **Settings:** the dashboard's Settings has **Startup** with **Start Portside at login** in the macOS app (in a browser, the `portside service install` command), so the setting is no longer only in the menu bar app's menu and on the getting-started page.

## 0.11.0

- **Crashed servers start again by default.** A server without a `restart` setting now uses `on-failure`: after a crash it starts again with backoff (1, 2, 4, 8 and 16 s), and only after 5 restarts in a row does it stay `crashed` and get reported. Tasks (`oneshot = true`) still default to `no`, so a failed migration is reported at once rather than repeated. To keep the old behavior for a server, set `restart = "no"`; the dashboard's form now writes that choice explicitly.
- **Getting started:** in the macOS app, the dashboard's getting-started page offers **Start Portside at login**, on until you have chosen once (there or in the app's menu) and applied when you find projects or add a server, so your servers come back after a restart. In a browser it shows `portside service install` instead.
- **Settings shortcut:** `⌘,` (Ctrl+, outside macOS) opens Settings in the dashboard, and the app menu has **Settings…** with `⌘,`.

## 0.10.2

- **Fixed, tasks:** `portside restart` of a task (alone, with other servers, from the dashboard or `restart_server`) runs it again instead of leaving it stopped. After an upgrade in place, a server that was waiting for a task whose process ended during the upgrade fails with the task's note instead of running the task a second time.
- **Fixed:** a server whose process exits while the daemon upgrades in place continues its round of automatic restarts instead of starting a new one, so `on_crash` reports it after the same number of restarts as without the upgrade. A start no longer races with a config reload over the server's dependencies.
- **Fixed, dashboard:** saving a server's form refuses with a conflict when the config file was changed at the same moment from the CLI or an editor, instead of overwriting that change.
- **Fixed, MCP:** with `--dir`, `list_ports` no longer shows another program that took the port of a stopped server in scope.

## 0.10.1

- **`watch`:** a server with many watched files is scanned less often instead of costing more, about 2 % of one core at most for all servers together, and a large tree slows only its own server; a change among 20,000 files takes a few seconds to notice ([Periodic checks](docs/how-it-works.md#periodic-checks)). `**` also skips `venv`.
- **`portside check`** counts a task as healthy while its process runs (not while it waits for its dependencies), so a long scheduled task no longer fails a monitor's check; a task you name must still be done.
- **Fixed:** a stop asked for while the daemon upgrades in place (about a second) is refused with a message to try again, instead of being lost or counted as a crash by the new daemon. Two servers that need the same task, started at once, no longer run it twice.
- **Fixed, tasks:** servers started together share a task's run also when it fails, instead of running it again; a task started as a dependency gets a fresh round of automatic restarts; a `watch` restart of a task or server no longer fails the servers and `ensure` calls waiting for it.
- **Fixed, schedules:** rare dates such as a Sunday 29 February are found (the next run is searched across 400 years, not 10), and the dashboard names the right day for a run just after a clock change.
- **Menu bar app:** counts servers only, as the dashboard does, so a running task no longer keeps the icon amber as a server still starting.
- **Security docs:** a server with `watch` runs whatever is saved in its watched files, whatever an agent's MCP mode or `--dir` scope ([Security](docs/security.md)).

## 0.10.0

- **Tasks:** `oneshot = true` makes an entry a task that runs to completion, such as a migration. Servers that `depends_on` it start once it exits with code 0, and are `crashed` with a note such as `dependency migrate failed: exited with code 1` when it fails. `ensure`, `up --wait` and `ensure_server` run the task again and wait for its end; servers started together share one run. A task has no port, shows as **done** after a successful run, and counts for `portside check` only while it runs, when it failed, or when you name it ([Tasks](docs/configuration.md#tasks)).
- **Schedules:** `schedule = "30 2 * * *"` starts a task or server at the times a crontab expression matches, in local time (five fields, names, ranges, lists, steps and `@daily` style macros). A run missed during sleep or while the daemon was down happens once afterwards, a server still running skips the run, `PORTSIDE_TRIGGER` is `schedule`, and `enabled = false` pauses it. `portside status`, the dashboard and `list_servers` show the next run ([Schedules](docs/configuration.md#schedules)).
- **`memory_limit`** (top level or per server, such as `"2GB"`; `"0"` turns an inherited one off) stops a server whose processes use more memory, checked with each usage sample (every 30 seconds, every 2 seconds while the dashboard shows usage). It counts as a crash with a note such as `used 2.3 GB, over memory_limit 2 GB`: the restart policy applies and `on_crash` gets the note. Worktree copies have their server's limit; containers are not covered ([Memory limit](docs/configuration.md#memory-limit)).
- **`watch = ["src/**/*.py", "pyproject.toml"]`** restarts a server once changes to the files it matches, relative to its `dir`, have stopped for about a second, and starts a crashed one again after a change, so fixing the error brings it back. The log names the change (`restarting: changed src/app.py (+3 more)`) and `PORTSIDE_TRIGGER` is `watch`. A server you stopped ignores changes, and a task restarts only while it runs. Files are polled every second, only in directories a pattern can match, skipping `.git`, `node_modules` and similar folders unless a pattern names them. The dashboard marks such a server **watching** ([Restart on file changes](docs/configuration.md#restart-on-file-changes)).
- **Hook commands:** `PORTSIDE_TIME` gives when the event happened (RFC 3339), so a monitor can order reports whose commands finished out of order.
- **Fixed:** an automatic restart still waiting for its backoff when the daemon upgraded in place was lost with `restore = false`, or happened at once with a fresh count of restarts; it now happens at its time in the new daemon and continues the count, unless the config the new daemon loads sets `restart = "no"`.
- **Fixed:** a server that was still starting when the daemon upgraded in place no longer stays down with `restore = false`, nor when the upgrade fails: the start goes on.

## 0.9.0

- **Hook commands:** `on_unready` runs when a running server has not answered on its port or `health` path for `unready_after` (a minute unless set), and `on_recover` when a server that `on_crash` or `on_unready` reported is ready again, with `PORTSIDE_RECOVERED_FROM` and `PORTSIDE_DOWNTIME`. Like `on_crash`, both are set at the top level or per server, and one script can tell the events apart by `PORTSIDE_EVENT`.
- **Crash command:** `PORTSIDE_STREAK` counts the crashes for good in a row without the server being ready in between, so a monitor that starts failed servers again can report each problem once, and `PORTSIDE_TRIGGER` says what began the run (`start` or `restore`). The streak and an open problem survive daemon restarts and upgrades.
- **`umask`** (top level or per server) sets the mode mask for the files a server creates, such as `"0007"`; without it servers keep the daemon's, which launchd and systemd set to `0022`, readable by other accounts.
- **`login_env = false`** gives servers the daemon's own environment plus `path` and `env` instead of the login shell's, for servers whose environment the config alone should decide. `portside doctor` says which one servers get.
- **`retry_after`** (top level or per server, for `restart = "on-failure"` or `"always"`) starts a server again that long after its automatic restarts gave up or its start failed, with another 5 restarts, until it runs or you stop it; `PORTSIDE_TRIGGER` is then `retry`. The dashboard offers **Stop** while it waits, and the menu bar app still announces the crash.
- **Docs:** the Linux server guide explains that `systemctl --user restart portside` stops every server, while `portside daemon restart` keeps them running.

## 0.8.0

- **MCP `--dir` scope:** a container counts as a scoped server's only through the server's `projects` in the config or a Compose working directory inside the scope, so a project's `supabase/config.toml` naming another project's ID no longer exposes that project's containers; a Supabase CLI project ID listed in a server's `projects` belongs to that server alone, also on the dashboard. Containers and `list_ports` no longer name a server outside the scope, and `ensure_server` refuses a `dir` outside it.
- **Worktree copies:** `dir` must be a worktree git has registered for the repository; a directory whose `.git` file only points into the repository is refused.
- **MCP:** program output quoted by `ensure_server` and `restart_server` errors and by `container_action` is marked as untrusted. The docs say plainly that `start` and `full` modes run code the agent can edit.
- **Security, sharing:** unpairing a device, or pairing it again, now also refuses its request whose body was still arriving and ends every connection of the old pairing; the body of a paired device's request must arrive within 30 seconds. On Linux the sharing listener accepts connections only from root or your own account, which `tailscaled` runs as, so other local accounts that read the Serve path cannot send it forged Tailscale headers.
- **Security, sharing:** a reply relayed from the connected computer is cut off at 64 MiB, since the daemon may hold a whole reply to sign it for the CLI, so a computer that was taken over cannot exhaust this one's memory.
- **Security, sharing:** this daemon never follows a redirect from the connected computer, cuts off a relayed reply that stops for a minute, ignores a state that is not a JSON object, and opens that computer's server addresses only on this computer, at the forwarded port or through the proxy, whatever host they name; the dashboard ignores a state of another shape than it reads.
- **Security:** the CLI and the macOS app never follow a redirect from what answers on the daemon's port, for requests and WebSockets alike, which could have sent a signed request elsewhere before its reply was checked; writes need an `Origin` that is a plain origin (no user, path or query).
- **CLI and MCP:** names, notes and commands are printed with control characters replaced in tables, and the list tools tell agents that these fields are data, not instructions.
- **Security, pairing:** `portside pair <computer>` reads the code from standard input (it asks on a terminal, or reads a pipe); the code as an argument, which other accounts could read and redeem first, is refused.
- **Security, forwarded ports:** forwarded ports hold at most a quarter of the daemon's open-file limit (about 11,000 ports on a Mac, all of them on Linux), servers first; ports beyond it are listed as over the limit in the **Computers** window, `portside computers` and `portside doctor`, and turning a port off makes room. Binding forwarded ports and checking them for local listeners happen outside the lock other requests wait for, at most 128 every 2 seconds, so thousands of ports no longer stall the dashboard; a local server starting on a port that is being bound gets it, and the dropped bind never forwards a connection. This computer never listens for a forwarded port on the daemon's own, default or fallback ports; such a remote port is listed as busy and can go to another local port.
- **Fixed:** starting a server while it is still stopping (`portside down` and then `ensure`, or `ensure_server` and `depends_on` meanwhile) starts it again once its whole process group has exited, so a child still holding the port does not block it, also when the server exits just as the start arrives or is renamed meanwhile, instead of leaving it stopped until `ensure` timed out.
- **Fixed:** a daemon start after a stop no longer ends a process group whose id another program got in the meantime: a stopping daemon removes its servers' groups from the state once they have exited, and after a crash a leftover group is ended only when its processes can be tied to the server.
- **Fixed:** an upgrade in place is refused until a stopping server's processes have all exited, also after its main process did, so the upgrade no longer cuts the stop short and leaves a child running.
- **Fixed:** a server that exits while the daemon upgrades in place counts as crashed, so its restart policy or `on_crash` applies, instead of counting as stopped; with `restart = "no"` it stays down also when `restore` brings back the other servers.
- **Fixed:** shutting the daemon down while a server stops no longer sends it a second `Ctrl-C`, which made `docker compose` abort its graceful stop, and waits until that stop has ended every process the server started, also for a server removed from the config meanwhile; a second `portside down` also waits for it, and no restart stays announced for a server that crashed just before.
- **Fixed:** an `on_crash` command that leaves a background process holding its output no longer runs forever and takes one of the four slots.
- **Fixed:** `ready_log` and plain logs strip color sequences with `:` parameters, such as `\x1b[4:3m` (curly underline), so an anchored `ready_log` matches.
- **Fixed:** a state file that cannot be written (for example a read-only state directory) is reported in the daemon log and as a warning in the dashboard and `portside doctor`, instead of silently losing which servers you stopped.
- **`portside daemon info`** includes `configError` also when a running daemon goes on with the last config that loaded.
- **Fixed:** turning a server on or off in the config keeps a comment on the `enabled` line, edits keep the blank lines that end the file, a key written in another case (`Enabled`) is edited in place, and a server table with two keys that differ only in case (`cmd` and `Cmd`) is refused instead of loading either.
- **Linux is a first-class platform** (x86-64, arm64), next to macOS: CI runs the systemd user service end to end and an upgrade from the latest release on every change, and the README installs it with the same Homebrew tap (`brew install --formula padmk/tap/portside`) or from the release archives.

## 0.7.2

- **Dashboard, menu bar and CLI:** a running server that stopped answering on its port or `health` path shows as **not responding** (an amber diamond in the dashboard, an orange light in the menu bar, a yellow dot in `portside status`) and is counted apart from the running ones, as `portside check` already reported it.
- **Upgrades in place:** the upgrade is refused, and the servers keep running under the current daemon, when the terminal of a server still waiting for its `ready_log` line cannot be paused, so that line cannot slip between the two daemons; for other servers it is only logged.
- **CI:** the Linux service run also upgrades the daemon while a server is still waiting for its `ready_log` line, and both Linux and macOS upgrade the latest published release in place to the new build (`scripts/upgrade-from-release.sh`).

## 0.7.1

- **`portside check <name|group>...`** requires exactly the servers named, also after a stop, so a monitor can list what must run; an unknown or empty name exits 2 instead of passing.
- **`portside check`** also reports a running server that stopped answering on its port or `health` (after 4 seconds), with the reason, instead of counting it as ready.
- **Readiness:** a server still waiting for its `ready_log` line keeps waiting through an upgrade in place (`portside daemon restart`), instead of counting as ready at once, and a line the upgrade cut in two still counts as one; a server that had stopped answering stays reported as such after the upgrade. The line is matched as the output is written, so a flood of output can no longer hide it, and only once it is whole, so `^Worker ready$` no longer matches the start of `Worker ready not yet`.
- **Upgrades in place:** output a server writes while the daemon upgrades waits in its terminal for the new daemon, which reads it, so a `ready_log` line written at that moment is not missed.
- **Crash command:** `on_crash` also runs when a server cannot start because another program holds its port.
- **CLI:** `portside doctor` warns about notifications also when the daemon's `DISPLAY` or `WAYLAND_DISPLAY` is set but empty.

## 0.7.0

- **`portside check`** for monitoring: exit 0 when every server that should run is ready, 1 when one is not (crashed, given up, starting or restarting), 2 when the daemon is not running or cannot tell; `--json` gives each server and the reason. It never starts a daemon, so a systemd timer or cron job can run it without the API token ([Linux server](docs/linux-server.md#reading-state-from-scripts)).
- **Readiness:** `ready_log` keeps a server `starting` until a line of its output matches the expression, and `ready_after` until it has run that long; servers that `depends_on` it wait as well. A worker without a port can now say when it is ready.
- **Changed:** `health` needs a success or a redirect (status 200 to 399) for a server to count as running; other answers below 500, such as 404 or 401, no longer do. Point `health` at a path that answers 200 if a server now stays `starting`.

## 0.6.3

- **CLI:** `portside daemon logs` reads the user journal also when the systemd service failed to start, which is when its reason is needed, and reads the log file for a daemon of another state directory than the service's. Stopping such a daemon no longer says the login service starts it at login.
- **CI:** every push runs the Linux login service end to end on the runner's systemd: restarts and crash commands, the journal, an upgrade in place, a start that fails and an isolated instance (`scripts/linux-service-e2e.sh`).

## 0.6.2

- **Login service:** `portside service install` records the binary by its link on `PATH` (such as Homebrew's `bin/portside`) instead of the versioned file behind it, so the service still starts after `brew upgrade` removes the old version. Run `portside service install` again once to update an existing service.

## 0.6.1

- **Homebrew on Linux:** `brew install --formula padmk/tap/portside` builds the command-line tool and dashboard on Linux too, and its notes mention `portside service install`.
- **CLI:** `portside doctor` on Linux also warns when `notify-send` is installed but the daemon runs without a display, as on a server, since a crash of a server without `on_crash` would then notify no one.

## 0.6.0

- **Crash command:** `on_crash` (top level, or per server to override it; `""` turns it off for one) runs a command once a server has crashed for good: at once with `restart = "no"`, after the last automatic restart otherwise (with `always` also for a server that keeps exiting with code 0), and when a server cannot start. The server, exit code, uptime, restarts, note, log file and last 20 log lines come in `PORTSIDE_*` environment variables, never in the command line. It runs whatever the `notify` setting and connected apps, so a server without a desktop can report crashes ([Crash command](docs/configuration.md#hook-commands)).
- **Linux server:** a guide for a machine without a desktop: the systemd user service, restart policies, crash reports, reading state from scripts, coding agents and the dashboard over an SSH tunnel ([Linux server](docs/linux-server.md)).
- **CLI:** `portside daemon logs` prints the last 100 lines and exits, as `portside logs` does; `-n` sets the count and `-f` follows the log, which it used to do always. While systemd runs the daemon, it reads the user journal, where its output goes, and errors that point to the daemon's log name `portside daemon logs` instead of the file.
- **Dashboard over SSH:** through a tunnel to another local port (`ssh -L 17878:127.0.0.1:7878`), the dashboard's changes and live updates work too; requests from the page's own origin are accepted whatever port it is on.
- **Releases:** a release also waits for the commit's CodeQL scan to pass, and the app is checked as users get it: the zip unpacked, its signature verified and its command run.
- **CLI:** `portside doctor` says how many servers have an `on_crash` command, and on Linux warns when `notify` is on but `notify-send` is missing, since a crash would then notify no one.

## 0.5.0

- **macOS app:** when the daemon is a newer release than the app, the panel says to update the app instead of offering a restart that would downgrade it.
- **Updating is `brew upgrade`:** the menu bar app upgrades a running daemon older than itself in place when it starts or reconnects (Homebrew reopens the app it quit for the upgrade), so servers keep running and no `portside daemon restart` is needed. It tries once per daemon version; a daemon it cannot upgrade in place keeps the **Restart** banner, now with the reason.
- **CLI:** `portside daemon restart --in-place` only upgrades in place and fails instead of restarting the servers. `portside status` and `portside doctor` say when the daemon is older than the command; `daemon info` reports it as `outdated`.

- **Other computers:** a forwarded port is available again at once after the other computer's server goes down and up, after `portside forward on`, a reconnect or a local listener exiting, instead of staying busy here for up to 40 seconds while its closed connections linger (TIME_WAIT). A local listener on the port still takes precedence.
- **Config:** removing the last server of the config file (`portside rm`, the dashboard) no longer leaves a blank line at the end of the file.
- **CLI:** `portside up` right after `portside add` (or `rm`, or an edit in your editor) sees the change: the daemon checks the config file before each request instead of only once a second, so `unknown server or group` no longer appears for a server just added.
- **CLI:** `portside daemon restart` from an older release than the running daemon refuses instead of replacing it, and the daemon refuses such a binary too; `--allow-downgrade` replaces it anyway, and the command and the daemon log then say `downgraded` instead of `upgraded`. Development builds are not compared.
- **CLI:** the `portside computers` hint lists every command `--on` runs (also `attach` and `containers`), worded as in the help and the usage error.
- **Other computers:** `portside forward off <port>` for a port the connected computer does not forward fails and lists the forwarded ports instead of storing the setting; a forwarded port that is busy here can still be turned off.
- **Other computers:** replies relayed from the connected computer carry `X-Content-Type-Options` once instead of twice.
- **CLI:** on a computer connected to another one, `portside status` with no local servers points to `portside --on <computer> status`, and `portside doctor` reports sharing and the connection in one line each while they are in use.

## 0.4.3

- **CLI:** a command the running daemon does not know yet, after an update that has not restarted it, says so and suggests `portside daemon restart` instead of `no such endpoint`.
- **Releases:** a release is published only for a commit of `main` whose CI passed, after the built binary and the app's command have been run; published releases are immutable. CI also audits the dashboard's production dependencies.

## 0.4.2

- **May be reachable from the network:** the mark (and `portside status`, `doctor`, the menu bar panel) says a listener may be reachable, since its addresses do not show what the firewall lets in. The fix fits the tool the command runs, following package scripts (Uvicorn, FastAPI, Flask, Django, Gunicorn, Hypercorn, `http.server`, Astro, Nuxt, Remix, React Router, Rails and Phoenix included), and a Compose fix keeps the container's own port.
- Only this machine's own Tailscale addresses count as `tailnet`; other addresses in `100.64.0.0/10` (also carrier-grade NAT space) count as `network`. `portside doctor` lists published container ports whose exposure it could not check.

## 0.4.1

- **Security:** replies relayed from a connected computer also lose their `Location` header, so none of them can redirect the dashboard, as the security docs state.

## 0.4.0

- **Releases:** the files are built in jobs that cannot publish; a separate job creates the release, and the Homebrew tap token is only available to release tags in a protected environment.
- **Security:** replies relayed from a connected computer are served with a sandboxing Content-Security-Policy and without cookies, site data or redirect headers, so a taken-over computer you connect to cannot run script on this dashboard's origin (for example through a server icon opened in a new tab).
- **macOS app:** links from the dashboard open in the browser only when they are http or https.
- **CLI:** `portside scan --add` asks before adding when run on a terminal (`--yes` skips the question); scripts and agents are unaffected.
- **Other computers:** a switch next to each forwarded port in the **Computers** window, or `portside forward off|on <port>`, turns its forwarding off and on, remembered per computer. A port turned off stops listening, its open connections end, and `<name>.<computer>.localhost` for its server says forwarding is off. Every port is still forwarded by default.
- **Sharing:** the shared computer notifies you when a device pairs and when a paired device connects after being away, and its **Computers** window and `portside share devices` show whether each paired device is connected now or when it last connected.
- **Reachable from the network:** a running server or published container port that listens on all interfaces or another non-loopback address (`"5432:5432"` in Compose, `next dev`, `vite --host`, `app.listen(port)`) is marked **Reachable from network** in the dashboard, with how to bind it to `127.0.0.1` for its tool, in `portside status` and `portside doctor`, and as `exposure` and `networkWarning` in the API and `list_servers`. Tailscale-only listeners are not flagged. `lan = true` in a server's table says it is meant to be reachable and hides the mark for it and its containers ([Security](docs/security.md#servers-reachable-from-the-network)).
- **Agents:** with `portside mcp --dir`, `ensure_server` reuses a server that already runs even when a dependency outside the scope is stopped, since nothing would be started; `restart_server` still refuses then.

## 0.3.1

- **Agents:** with `portside mcp --dir`, `ensure_server` and `restart_server` no longer start servers outside the scope through `depends_on`: when such a dependency does not run, they refuse and name it, so the agent asks you to start it.

- **Benchmark:** `scripts/bench-idle.sh` measures the daemon's idle CPU and `ps` calls with no client, the app's closed panel and an open dashboard, so the numbers in How it works can be checked on any Mac.

## 0.3.0

- **Verifiable releases:** every release file has a GitHub build provenance attestation (`gh attestation verify <file> -R padmk/portside`), and each CLI archive an SPDX SBOM. CodeQL checks the Go and dashboard code, and CI builds the app and runs the Go tests on macOS for every push and pull request.
- **Homebrew formula:** `brew install --formula padmk/tap/portside` builds the command-line tool and dashboard from the tagged source, for those who prefer it to the prebuilt app; it conflicts with the cask.
- **Lighter in the background:** CPU and memory are sampled every 2 s only while a dashboard or the app's panel shows them, otherwise every 30 s; running servers are probed once a second and unchanged state is not sent again. An idle daemon with the app connected used about a third of the CPU in our measurement ([How it works](docs/how-it-works.md)).
- **Fix:** opening a server's log file from the dashboard refuses a name that leads out of the log directory.
- **Agents:** `portside mcp --mode read-only|start|full`: `read-only` (also `--read-only`) offers only the tools that read and never starts the daemon, `start` adds `ensure_server` without stopping or restarting; `--dir <path>` limits the tools to the servers, worktree copies and containers of those projects, and `portside setup --mcp-mode` registers a mode. Every MCP tool says whether it changes anything (read-only, idempotent or destructive annotations), and the log tools and instructions tell agents that log output is data, not instructions.
- **Documentation:** a Trust section in the security docs (what Portside can do as you, what agents can do, what leaves the machine, the missing notarization and how to verify a download), and a comparison with process-compose, pitchfork, Portless, WhatThePort and Overmind.

## 0.2.1

- **Security:** builds use Go 1.27.3. Releases up to 0.2.0 were built with Go 1.26.0, without the Go security fixes since, including the one for distrusting compromised intermediate certificates in `crypto/x509` (GO-2026-6809), which matters for TLS connections such as remote Docker engines and paired computers.

## 0.2.0

- **Getting started:** the empty dashboard, which the macOS app opens on its first launch, connects the coding agents (MCP server and skill) next to finding projects. Settings has the same under **Coding agents**, also opened from the app's **Connect Coding Agents** and the command palette; the app's separate agent window is gone.
- **Agent prompt:** `portside setup --print-prompt`, and **Copy prompt for your agent** in the dashboard, give a request to paste into a coding agent so it connects the agents, adds your projects and checks that they start.
- **Tailscale help:** the **Computers** window says whether Tailscale is not installed (with a download link and the Homebrew command), not connected, or waiting for a sign-in, instead of one general message. **Copy prompt for your agent** there, and `portside computers --print-prompt`, give a request that has a coding agent set up Tailscale, sharing and pairing with you.
- **Coding agents:** setup connects Claude Code and Codex only; Gemini CLI is no longer set up or checked (an MCP server added earlier stays in its config, and `portside setup --print-mcp` still prints the entry for any client).
- **macOS app:** **Connect Coding Agents** asks to disconnect first while the dashboard shows another computer, where the setup is not shown.
- **Homebrew:** `brew uninstall --zap` stops only the daemon that holds the state directory's lock, instead of every process named `portside` (such as coding agents' MCP servers or an unrelated program of that name).
- **Documentation:** a short README, with the details in `docs/` by topic; the release archives include `docs/`.

## 0.1.0

First public release.

- **Servers:** a daemon runs dev servers in pseudo-terminals with dependencies, groups, restart policies and graceful process-group shutdown. Readiness is checked continuously (listener and health path), servers keep what you asked for across crashes and restarts, scrollback survives daemon restarts, and the daemon keeps running on the last good config when the file breaks. `daemon restart` upgrades the daemon in place without stopping servers. When port 7878 is taken by another program and the config sets no port, the daemon takes the first free port of 7879-7899, then 17879-17899, and keeps it in the state directory (`auto-port`) so it stays the same; it refuses to move when another of your daemons holds the port.
- **Environment:** servers get the login shell's environment and start inside their project's tool environment (direnv, devbox, mise, fnm or nvm, detected from the server's directory); the `wrap` key turns this off or sets a prefix such as `nix develop -c`.
- **Worktrees:** a configured server runs as a temporary copy (`<name>--<worktree>`) from another git checkout, on its own port, and goes away with the worktree.
- **Discovery:** `scan` and the dashboard propose servers for Node frameworks and workspaces, Python (uv, Poetry, Pipenv, PDM or a virtualenv), Laravel, Phoenix, Spring Boot, ASP.NET Core, Go, Rust, Deno and Compose, with a port only for commands known to take one. The starter config's root is the projects folder that holds the most projects.
- **Dashboard:** cards and a list view, live terminals with search across all kept output, CPU and memory history, ports, a config editor that keeps comments and a command palette. Open in editor and Open in Terminal use the installed apps, or the ones picked in Settings. Six theme families in light and dark; English and Polish.
- **Containers:** the Docker Engine behind the active context (Docker Desktop, OrbStack, Colima, Rancher Desktop, Linux, rootless Docker, Podman, and remote `tcp://` and `ssh://` contexts) is followed live. Compose containers attach to their servers; logs, a shell, start, stop, restart, recreate and rebuild per container, stack controls per project, warnings and notifications when a container is unhealthy or fails, and Start Docker when the engine is down.
- **Other computers:** share a daemon with your other devices over Tailscale (paired with one-time codes, every request signed) and manage that computer's servers from this one, with their ports forwarded here.
- **Coding agents:** an MCP server (`portside mcp`) for Claude Code, Codex and Gemini CLI, with `setup --print-mcp` printing the entry for other MCP clients, and a skill for Claude Code and Codex: list, ensure, restart and stop servers, read and search server and container logs with times, act on containers. `portside setup` and `doctor --fix` add what is missing; the macOS app offers the same in its Connect Coding Agents window on first launch.
- **CLI:** `up`, `down`, `restart`, `ensure`, `logs` (with `--grep`, `-C`, `--since`), `attach`, `containers`, `scan`, `add`, `share`, `computers`, `setup`, `skill`, `doctor` and more. `portside open` honors `$BROWSER`, works under WSL, and over SSH or without a browser prints the sign-in link.
- **`*.localhost` proxy** with WebSocket support.
- **macOS menu bar app** (macOS 26 or later, Apple Silicon): status icon, project icons, quick actions, crash and container notifications, a dashboard window and launch at login. Linux is a preview: the CLI, daemon and dashboard in the browser run there with a systemd user service, but are less tested.
- **Security:** loopback only, Host and Origin checks, a per-user API token, one-time sign-in links for browsers and sandboxed project icons.
