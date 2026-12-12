# Lifecycle contract

This is the specification of Portside's lifecycle: the pure core (`internal/supervisor/lifecycle`, `State.Step(event) []Command`) and the shell that carries out its commands (`internal/supervisor`), and the loop that replaces both for shim runs (`internal/supervisor/loop`, section 11) with its driver (`loop/check`). Where the code and this text disagree, one of them has a defect.

Rules marked **To build** are decided and not implemented yet; every other rule describes the code. Rule ids (`R-...`), guarantee ids (`G...`), oracle checks (`O...`, `K...`, `V...`) and decision ids (`D...`, `P...`, `C...`, `L...`, `N...`) are stable: code and tests cite them. Section 10 lists every decision with the rule that holds it, and maps the older references (contract sections, amendments, accepted changes) that comments still cite.

| Section | Content |
|---|---|
| 1 | Words and definitions |
| 2 | The shell protocol: events, commands, jobs, order within a step |
| 3 | Transition rules: requests, runs, attempts |
| 4 | Process groups: ownership, identity evidence, signals |
| 5 | Persistence |
| 6 | Modes: serving, recovery, shutdown |
| 7 | Guarantees and what enforces each |
| 8 | The checkers: scope and known limits |
| 9 | Named exceptions |
| 10 | Decisions and older references |
| 11 | The loop: one owner of the shim-era lifecycle |

## 1. Words and definitions

The types are in `state.go`. A **record** is a `Server`: a configured server, a temporary copy of one (`Origin` set), or a dropped record that only waits for its process group to end. `next()` increments the state's single counter `seq` and returns it; every id (`ServerID`, `RunID`, `AttemptID`, `OpID`, `JobID`) and every `Seq` comes from it, so no two things share a value. Ids are compared for equality only, `Seq` values for order. `WaiterID`s come from the shell.

- **current(name)**: the record `names[name]`, never `Dropped`. A name without one is *unknown*.
- **live(S)**: `S.Run` exists and its leader is `Alive` or `Draining`.
- **attempt(S)**, **pending(S)**: `S.Next` as `*Attempt` (a start under way) or `*Pending` (an automatic restart due), else nil.
- **active(S)**: `live(S)` or `attempt(S) != nil`.
- **status(S)**: `Stopping` if `live(S)` and `S.Run.Asked != nil`; else `Starting` if `attempt(S) != nil`; else, if `live(S)`, `Running` when the leader is `Alive` with `Ready`, `Starting` otherwise; else `S.Status`.
- **wanted(S)**: `S.Next != nil`, or `live(S)` with `S.Run.Asked == nil`.
- **task(S)**: `S.Def.Oneshot`.
- **held(run)**: the run exists and its `End` is not `GroupGone`: its group may still have members, and its leader is still unreaped.
- **stuck(run)**: `End == Stuck`. **stopEnds(run)**: `End` is `Signalling` with `Orphans == false` (a stop already ends the group).
- **chain(S)**: the names `S` depends on, also through them, in the order a start asks for them: depth-first post-order over `S.Def.DependsOn` in written order, reading each further name's `DependsOn` from `current(name).Def`, each name once, `S` not included. For a temporary copy the first level is its frozen `DependsOn` without **skipped(S)**: the names no record has, when its origin's current `DependsOn` is a subset of the copy's (the origin dropped them too, D34). Otherwise an absent name stays in the chain and fails the start (`need`).
- **blockers(S)**: the records whose runs must be gone before `S` spawns, each once, in this order: `S` itself when it has a run; every `Dropped` record named `S.Name` with a run, in `order`; the owner of every run in `S.After`. **To build (R-port):** then every other record whose held run was launched on, or saved with, the port `S.Def.Port` (non-zero), whatever its evidence.
- **unended(X, S)**: the run of blocker `X` is one nothing is ending: stuck; **to build:** `Recorded` (R-recorded), or, for `X` other than `S`, a live run with no stop asked (only R-port makes such a run a blocker). A start that meets an unended blocker fails; one that meets only blockers being ended waits (R-guard-group).
- **settled(run)**: stuck, or **to build** `Recorded`. A settled run no longer holds a barrier (R-barrier) or a shutdown (R-seal), and stays held: it is saved and blocks.
- **ready(E)** for a record that is not a task: its leader is `Alive` with `Ready` set and `Lost == ""`, `E.Run.Asked == nil` and `attempt(E) == nil`.
- **survived(pgid)**: the text `process group <pgid> is still present after SIGKILL`.

### 1.1 The state of a task for a request (taskState)

`taskState(E, since)` is `Done`, `Pending` or `Failed`, the first rule that matches:

1. `since != 0`, `E.DoneSeq > since`, `E.DoneSeq == E.ExitSeq` and not `active(E)`: `Done` (the run that exited 0 after the request is the latest one and nothing newer runs, P11, D39).
2. `active(E)`: `Pending`.
3. Let `fresh := since == 0 || E.SettledSeq > since`. `fresh`, `E.Status == Exited`, `E.DoneSeq != 0` and `E.DoneSeq == E.SettledSeq`: `Done`.
4. `fresh`, `E.Status == Crashed` and `pending(E) != nil`: `Pending`.
5. `fresh` and `E.Status != Stopped`: `Failed`.
6. `pending(E) != nil`: `Pending`.
7. `Failed`.

`ExitSeq` is when the latest leader ended. A Stop of a task after its run finished changes neither `DoneSeq` nor `ExitSeq`, so the done run still serves the starts that counted it (D10); a Stop while it runs makes that run not done (R-drained case 1).

### 1.2 What an attempt needs of a prerequisite (R-need)

`need(n, A)` for a chain name `n` and the attempt `A` of `S` is `Ready`, `Wait`, `Ask` or `Fail(msg)`. Let `auto := A.Trigger == TriggerAuto`, `r := A.ReqSeq` (the request time task runs are measured by), `m := A.AskedAt` (the stop-finality mark: the time of the latest explicit request this attempt serves, D37), `E := current(n)`, `failed := "dependency n failed: "`, `notReady := "dependency n did not become ready: n: "`.

- No record: `Fail(failed + "unknown server")`.
- `task(E)`, with `t := taskState(E, auto ? 0 : r)`: `Done` gives `Ready`; `Pending` gives `Wait`; `Failed` gives `Wait` when `auto`, else `Fail(failed + why)` when `E.StopSeq > m`, or `E.SettledSeq > r` and `E.Status != Stopped` (`why` is `E.FailErr` when `E.FailSeq > r`, else `E.Note` when not empty, else `E.Status`), else `Ask` (every explicit start runs the task again). **To build (D60):** today the condition is `E.SettledSeq > r` or `E.StopSeq > m`, so a task stopped after `r` fails the attempt even when a later Start raised `m` past that Stop (R-join-mark); a Stop counts only through `m`, as in the branch below. Serves G5; checked by a kept unit test (start a dependent, stop its running task prerequisite, join with a later Start while the task drains: the task runs again and the dependent launches) and by O4 once it counts joins (8.1).
- Not a task. Let `stoppedBefore := !auto && E.StopSeq != 0 && E.StopSeq < m`.
  - `attempt(E) != nil` or the leader is `Draining`: `Wait`.
  - Leader `Alive`: a stop asked and `stoppedBefore`: `Ask` (a start queued after that stop, P1, D24); a stop asked, or not `Ready`: `Wait`; `Lost == ""`: `Ready`; `auto`: `Wait`; else `Fail(notReady + Lost)`.
  - Down: `auto`: `Wait`; `E.Status == Stopped` and `stoppedBefore`: `Ask`; `E.SettledSeq > r` and `E.FailSeq > r`: `Fail(failed + E.FailErr)`; `E.SettledSeq > r` and a note: `Fail(notReady + E.Note)`; `E.SettledSeq > r` or `E.StopSeq > m`: `Fail(notReady + E.Status)`; else `Ask`.

`E.SettledSeq > r` reads "it went down after this request": the request does not start it a second time. `E.StopSeq > m` reads "a Stop came after this request": that Stop is final for it (R-stop-final). The two times answer different questions: `r` is task freshness (which runs count as done for this start) and only a restart's barrier or an automatic attempt made explicit moves it; `m` is delivery order (which Stops this start was asked after) and R-join-mark raises it. An accepted Stop counts against a start only through `m`.

**walk(S, A)** evaluates `need` over `chain(S)` in order and stops at the first name that is not `Ready`. An automatic attempt skips a task of its chain that is not in `S.Def.DependsOn` (P8, D33); its launch probe still names every server of the chain.

**launchable(S, A)**: `A.Op == 0`, `blockers(S)` is empty, and the walk reaches the end of the chain. Attempts exist only in `ModeServing` (and, **to build**, held ones in `ModeRecovering`, section 6.2), so the mode is not tested again.

**probeTargets(names)**: for each name whose record is not a task and has a run, in order, `ProbeTarget{Name, Run}`. It is only asked for names whose records are `ready`.

### 1.3 Views

`Views()` lists every record in `order` (configured servers in file order, each followed by its temporary copies by name, then dropped records in the order they were dropped); `View(name)` resolves a name. A view is a copy with `status`, `wanted`, the run's id, pgid, readiness and `ready_log` wait, `RestartPending` (a `Pending`, or an automatic attempt), `StartFollows` (a start under way while a run is live), `Hold` (`HoldGroup` while `blockers` is not empty, else `HoldBarrier` while the attempt has an `Op` or waits `Behind` another), `Preflight` (stage `Preflight`, `LaunchGate` or `Spawning`), `GroupLeft` (stuck), and `Done` (a task whose status is `Exited` with code 0 and `DoneSeq == SettledSeq`). While a start is under way and no leader runs, the note is `waiting for the previous process to exit` under `HoldGroup`, else `waiting for a, b` with the chain's names, else empty. **To build (R-recorded, R-unknown):** a view also lists its record's `Recorded` groups, each with its pgid, its member processes from the shell's census and the **end** action; while the unknown-ownership hold lasts, the views carry its warning and confirm action.

## 2. The shell protocol

### 2.1 One critical section per event

The shell takes `Supervisor.mu`, calls `Step(ev)` and carries out the returned commands in order (`pump.go`). An **immediate** command (`CmdSpawn`, `CmdSignal`, `CmdReap`, `CmdFinalSave`) is carried out at once and its result is passed to `Step` before the next command of the outer list; the commands that inner step returns are carried out the same way, depth first. A **job** command starts slow work whose result comes back later as an event with the same `JobID`, each in its own critical section; job workers start only after the whole pump has carried out every command, so none runs ahead of the change the steps signal. **Reports** need no answer. `EvSaved` is queued by the write and delivered as its own step once the current pump is done. The shell never reads the state to decide anything: it reads views only where this section says.

### 2.2 Events

| Event | Kind | Emitted by |
|---|---|---|
| `EvStart{Targets, Since, Trigger}` | request | `Start` (one target), the bulk start route (all targets, one request time), the kill action's start, a due schedule (`TriggerSchedule`) |
| `EvStop{Name, Run, Dismiss, Waiter}` | request | `Stop`, `StopRun`, `Dismiss`, pruning; one per server |
| `EvRestart{Targets}` | request | `Restart`, `RestartTogether`; each target with a stop and a start waiter |
| `EvWatchRestart{Name, Run}` | request | the file watcher, only when no start was asked for the server since it queued the restart (P14) |
| `EvOverMemory{Name, Run, Note}` | request | the usage sampler |
| `EvPortFree{Name}` | request | the periodic port check |
| `EvReload{Config, Start, CopyDigests, Waiter}` | request | `Apply`, `ApplyStarting` |
| `EvAddTemporary{Name, Origin, Def, Waiter}` | request | `ForCheckout` |
| `EvRefuseStarts`, `EvShutdown{Waiter}` | request | the shutdown route, then `Shutdown` |
| `EvRecover{...}` | request | the daemon's start, once, first event of a state |
| `EvShellChanged` | request | **To build (R-commit):** the shell, after a change of its own saved data (hooks, schedules, copies' ports), in place of its own write |
| `EvSaved{Err}` | write result | the state writer, for every `CmdSave`, in the order of the saves (5.3) |
| `EvReadiness{Job, Ready, Reason}`, `EvLogMatched{Job}`, `EvLeaderEnded{Job, Code, Uptime}` | `JobObserve` | the run's observers; `EvLeaderEnded` once, last |
| `EvDrained{Job}` | `JobDrain` | the end of the leader's output, at most 2 s |
| `EvGroupGone{Job}` | `JobWatch` | a census that finds only the unreaped anchor (or nothing) |
| `EvTimer{Job}` | timer job | `JobEscalate`, `JobLogDeadline`, `JobDeadline`, `JobBackoff` |
| `EvPreflightDone{Job, Kind, Note, Err}` | `JobPreflight` | the preflight |
| `EvProbed{Job, Results}` | `JobProbe` | the live probe |
| `EvSpawned{Run, PGID}`, `EvSpawnFailed{Run, Err}` | immediate | `CmdSpawn` (**to build:** also `EvSpawnStale{Run}`, R-plan-gen; `EvSpawned` carries the leader's start time, R-startgate) |
| `EvSignalled{Run, Sig, Gone}` | immediate | `CmdSignal` (**to build:** `Unanchored`, R-anchor-check) |
| `EvReaped{Run}` | immediate | `CmdReap` |
| `EvFinalSaved{Err}` | immediate | `CmdFinalSave` |

### 2.3 Commands

| Command | Kind | The shell does | Result |
|---|---|---|---|
| `CmdSpawn{Run, Server, Name, Plan}` | immediate | starts the plan's command as leader of a new group in a new terminal, behind the start gate (R-startgate, **to build**) | `EvSpawned` or `EvSpawnFailed` |
| `CmdSignal{Run, PGID, Sig}` | immediate | sends `Sig` to the group (`SigProbe` sends nothing), then takes a census (S2) | `EvSignalled` |
| `CmdReap{Run, PGID}` | immediate | reaps the leader's zombie under the lock | `EvReaped` |
| `CmdFinalSave{State}` | immediate | tells the daemon the servers drained, writes `state.json` once, closes the logs | `EvFinalSaved` |
| `CmdRelease{Run}`, `CmdAbort{Run}` | report | **To build (R-startgate):** opens the run's start gate; closes it, so the gated child exits without running the server's command | none (the run's observer reports the exit) |
| `CmdPreflight{Job, Server, Name}` | job | frees a port the daemon holds, waits briefly for a port the server's own run just left, checks port and directory, reads the environment, builds the command and keeps it as a plan under `Job` | `EvPreflightDone` |
| `CmdProbe{Job, Server, Name, Targets}` | job | checks each target live (port and health path, else that its leader is not a zombie), then checks every leader again after the last port answer | `EvProbed` |
| `CmdObserve{Job, Run, PGID}` | job | starts the terminal reader, the exit wait that leaves the leader unreaped, readiness checks (every 400 ms until ready, then every second, each reported) and the `ready_log` matcher | `EvReadiness`, `EvLogMatched`, then `EvLeaderEnded` |
| `CmdDrain{Job, Run}` | job | waits for the output's end, at most 2 s, closes the terminal | `EvDrained`, always |
| `CmdWatchGroup{Job, Run, PGID}` | job | takes a census every 50 ms | `EvGroupGone`, never while the group stays |
| `CmdArmTimer{Job, After, Kind, Server, Run}` | job | arms a timer; records when a `JobBackoff` restart is due | `EvTimer`, never earlier than `After` |
| `CmdCancel{Job}` | job | stops the job's work or forgets the plan; a result already on its way is dropped by `Step` (R-job) | none |
| `CmdSettle{Waiter, Outcome}` | report | answers the caller (S13, S14) | none |
| `CmdSave{State}` | report | writes `state.json` with the shell's own data (section 5) | `EvSaved` |
| `CmdAdded`, `CmdForget` | report | opens a record's log and tables; closes them (deletes a dismissed copy's logs) | none |
| `CmdLog`, `CmdReportCrash`, `CmdReportReady` | report | separator lines; crash count, `on_crash`, notification; crash streak end, `on_recover` | none |
| `CmdChanged` | report | signals subscribers | none |

### 2.4 Order of commands within a step (R-frame)

`Step(ev)` does, in this order (`api.go`):

1. **Job lookup (R-job).** For a job result, look its `JobID` up in `jobs`. Not there, or its kind does not take this event: return no commands and change nothing. `EvReadiness` and `EvLogMatched` keep the job; every other job result deletes it. This is the only place a stale result is dropped.
2. **The event's rule** (sections 3 and 6). An immediate result that names no run or attempt is ignored.
3. **Advance (R-advance)** until a pass changes nothing.
4. **Seal check (R-seal).**
5. **Immediates last (D22, N6).** The step's immediate commands move after all its other commands, each part keeping its order.
6. **Save (R-save).** When a save is due, `CmdSave` goes right before the first immediate command, or last when there is none (D2): an immediate command's inner step may save a newer state, which must be written after this one.
7. **Changed.** One `CmdChanged` last, when any view or the mode differs from before the step.

So a step returns: its other commands in rule order, then `CmdSave`, then its immediate commands in rule order, then `CmdChanged`. Where a rule walks records it walks `order`; ops and jobs ascending by id. Nothing depends on map order.

**Jobs.** Issuing a job takes `J := next()`, stores `jobs[J] = {Kind, Server, Run}` and the id in the field the rule names, and emits the job's command. Cancelling emits `CmdCancel{J}` and deletes `jobs[J]`. A `Plan` is the id of a preflight that already answered `PreflightOK`; it is no longer in `jobs`, and `CmdCancel{Plan}` tells the shell to forget the command it built.

**Settling.** `settle(w, outcome)` emits `CmdSettle` when `w != 0`. Every rule that takes a waiter settles it in the same step or stores it in exactly one of `Attempt.Waiters`, `Run.StopWaiters`, `Closing.Held`, `Closing.Waiter` (**to build:** the Stops whose outcome is decided and waits for its snapshot, R-stop-durable); whatever empties those lists settles each id once.

### 2.5 What the shell guarantees (S-rules)

- **S1 Leaders are never reaped on their own.** The exit wait leaves the leader unreaped (`waitid` with `WNOWAIT` on Linux, kqueue `NOTE_EXIT` with `NOTE_EXITSTATUS` on macOS) and posts `EvLeaderEnded`. Only `CmdReap` reaps (`waitpid` under the lock), then `EvReaped`.
- **S2 Census.** `EvSignalled.Gone` and `EvGroupGone` mean: a census of the group, taken after the signal, finds no process but the leader's unreaped zombie. A census that fails is not gone. The census is never inferred from a signal's error (on macOS `kill` reports a group whose only member is a zombie as present). macOS: one `sysctl kern.proc.pgrp` snapshot. Linux: two `/proc` scans in a row, the second listed after the first ended (section 8.4).
- **S3 Exit before requests.** Before it delivers `EvStart` or `EvWatchRestart`, the shell checks each named server whose view shows a live leader: when that leader is a zombie, it delivers its `EvLeaderEnded` first in the same critical section, without reaping it. A leader the kernel cannot tell counts as running.
- **S4 Order.** Commands are carried out in the order returned, depth first (2.1).
- **S5 Saves answer.** Every `CmdSave` is answered by `EvSaved{Err}` in its own step; the shell keeps the save warning (`SaveError`) and clears it on a successful write. It has no retry loop of its own: the core writes again (R-save).
- **S6 Start's acknowledgement.** See E1 (section 9).
- **S7 Readiness reports.** Each check is reported, also an unchanged one, so a loss a probe published is corrected by the next. A `Reason` is given only once a run has been starting for the note delay; before that it is empty. Nothing is reported for a task.
- **S11 Retry fields.** The public `RestartPending` is the core's while the status is not `Starting`; the note gets `, restart N of 5 in Xs`, stripped from saved notes.
- **S12 Watch guard.** A queued watch restart is dropped when a start was asked for the server since it was queued.
- **S13 Outcomes.** `OutcomeWithdrawn` and `OutcomeRemoved` are nil for a start, `OutcomeSuperseded` for a stop; `OutcomePortBusy` wraps `ErrPortBusy` (HTTP 409 `port_busy`); an `OutcomeFailed` with `Dependency` appends that server's last five log lines.
- **S14 Stop during the shutdown** (accepted in `ModeDraining`, **to build:** or `ModeRefusing`) waits for the final save at most the longest stop plus 10 s (E2).
- **S15 Saved groups by entry.** `state.json`'s groups come from every entry with a `PGID`, dropped records included, with the run table's evidence.
- **S16 A failed Dismiss** keeps the copy registered (checkout, port, log) until `CmdForget`.
- **S17 Skipped prerequisites** log `dependency <name> is no longer configured; starting without it`.
- **S19 Group signals.** **To build:** only `CmdSignal` sends a signal to a process group, through one function that takes an `Anchored` evidence value (R-evidence); a negative-pid `kill` anywhere else fails the lintcheck rule (G8). Hooks' and container commands' own groups (`WaitBounded`) are ended through that same function with a `Child` evidence.
- **S20 Plan generation.** **To build:** see R-plan-gen.
- **S21 Probe freshness.** A probe's result is posted as soon as its last check (the leader re-check after the last port answer) is taken; nothing slow runs between them. **To build (R-probe-age):** the targets are probed concurrently, each result carries the time its first check began, and the shell delivers a result older than `ProbeMaxAge` as stale.
- **S22 Start.** The daemon reads the stop marker once, right after it takes `daemon.lock`: any marker ends a start the service manager made, before anything is read or restored (`daemon.Run`). `Open` serves at once; the API serves requests after it.

## 3. Transition rules

### 3.1 Requests

#### request(S, r, trigger, w): the one way to ask for a start (R-request)

Used by `EvStart`, a reload's start, `EvRecover` and an attempt that asks for a prerequisite. `trigger` is never `TriggerAuto`. It returns `created`, `joined`, `nothing` or `survived(pgid)`.

1. A record in `blockers(S)` has a stuck run: `settle(w, OutcomeSurvived{PGID, survived(pgid)})`, first such in blockers order; nothing changes. **To build:** a `Recorded` group in `blockers(S)` gives the same outcome with its own note (R-recorded), and so does the unknown-ownership hold (R-unknown).
2. `S.Retries = 0`.
3. Nothing to do, `settle(w, OK)`, return `nothing`, when no attempt exists and: the leader is `Alive` and no stop is asked of it; or the leader is `Draining` with code 0, no stop asked, `task(S)` and `S.SettledSeq > r`; or not `live(S)`, `task(S)`, `S.SettledSeq > r` and `taskState(S, r) == Done`. A task's run since the request serves it only when it succeeded; one that failed or was stopped runs again (D32, N4). **To build (D60):** the code-0 condition of a draining task; today a draining task that exited with another code answers `OK`. Serves G6; checked by O5b's task case (8.1) and a kept unit test (a Start with `Since` before a task's failing exit, delivered while it drains, runs the task again).
4. **Join (R-join).** `attempt(S) != nil`: add `w` to its `Waiters`. If its trigger is `TriggerAuto`, it becomes explicit: `Trigger = S.Trigger = trigger`, `ReqSeq = r` unless it has an `Op`, `AskedAt = r`, and R-back. Return `joined`. **To build (R-join-mark, D46):** a join by an explicit start (`EvStart`, a reload's start) also sets `AskedAt = max(AskedAt, r)`: a Stop given before the new start no longer fails the attempt it joined, while a Stop given after it still does. A prerequisite asked by a walk does not raise the mark.
5. **Create (R-create).** Cancel a `Pending` (its timer). If the leader is `Draining`, `S.Note = ""`. `S.Next = &Attempt{ID: next(), Trigger, ReqSeq: r, AskedAt: r, Stage: Held, Waiters: [w]}`; `S.Trigger = trigger`. If `S` is a member of an `Op` that still exists, the attempt gets that `Op` and `ReqSeq = 0` and waits behind its barrier (D15). Return `created`.

**R-back** (an attempt returns to `Held`): cancel the job of `Preflight`, `AskGate` or `LaunchGate`, and for `LaunchGate` also `CmdCancel{Plan}`.

#### EvStart (R-start)

1. Mode is not `ModeServing`: settle every target `OutcomeRefused{ErrShuttingDown}`.
2. `r := Since` when `0 < Since <= seq`, else `next()`.
3. For each target in order, `S := current(Name)`: unknown gives `OutcomeUnknown{unknown server "<name>"}`; `TriggerSchedule` with `active(S)` gives `CmdLog{LogScheduleSkipped, status(S)}` and `OK`; otherwise `request(S, r, Trigger, Waiter)`.

#### EvStop (R-stop)

`S := current(Name)`.

1. Unknown: `OutcomeUnknown`. `ModeSealed`: `OutcomeRefused{ErrShuttingDown}`. `Run != 0` and not (`live(S)` and `S.Run.ID == Run`): `OutcomeRunChanged{ErrRunChanged}`.
2. **R-stop-excluded.** In `ModeRefusing` or `ModeDraining`: remove `S.Name` from `closing.Captured.Wanted` and add `S.ID` to `closing.Excluded`, whose entries the final save takes from the current state.
3. **R-withdraw.** `S.Retries = 0`. An attempt ends `withdrawn`; a `Pending` is cancelled (N2: that is a withdrawal too).
4. **R-stop-final (D13, D37).** If the leader is `Draining`, or not `live(S)` and (something was withdrawn or `S.Status != Stopped`): `S.Status = Stopped`, `S.Note = ""`, `S.SettledSeq = S.StopSeq = next()`. Else if not `live(S)`: `S.StopSeq = next()` (a server already down: the Stop is final for every start requested before it all the same).
5. **R-ask.** If `live(S)`: a memory note is cleared, `S.Run.Asked = &StopAsk{}`, `S.StopSeq = next()` (not for a dropped record), and `beginStop(S, Grace)` unless `stopEnds(S.Run)` (no second SIGINT).
6. **R-again.** For every record `X` in `blockers(S)` with a stuck run, other than `S` when R-ask just handled it: clear `S.Note` if it is `survived` of that group; `beginStop(X, g)` with `g = S.Def.StopGrace` when `X`'s leader is `Gone`, else its run's `Grace`. This is how a stuck group of a dropped namesake, or of a record a reload dropped, is ended again: its own name no longer resolves. **To build:** a `Recorded` group is never ended here (R-recorded).
7. **The waiter.** It waits for `S.Run` when there is one, else for the first run R-again ended again; with neither, in `ModeDraining` it goes to `closing.Held`, else it is settled `OK`. **To build (R-stop-durable):** what this step and R-stuck, R-remove and R-anchor-check decide for it is delivered only once a committed snapshot holds the Stop (5.4); in `ModeRefusing` and `ModeDraining` that snapshot is the final save, so the waiter goes to `closing.Held` with its decided outcome.
8. `Dismiss` and `S.Origin != ""`: `S.Dismissed = true`; `drop(S)`.

**beginStop(X, grace) (R-beginstop):** a run whose `End` is `GroupGone` is not signalled (D3). A `Signalling` end's timer is cancelled. `End = Signalling{SigInt, Timer}` with a `JobEscalate` of `grace` (`DefaultStopGrace` when zero); `CmdSignal{SigInt}`.

**drop(S) (R-drop):** `S.Dropped = true`; its name stops resolving; `S` moves to the end of `order`. An attempt ends `removed`; a `Pending` is cancelled. With no run the record is deleted now (`CmdForget{DeleteLogs: Dismissed}`). Else, unless the mode is `ModeSealed` (nothing is signalled after the final save, D5), a live run is asked to stop (R-ask, not final). The record is deleted when its run is removed.

#### EvRestart (R-restart)

1. Mode is not `ModeServing`: both waiters of every target `OutcomeRefused{ErrShuttingDown}`.
2. Create `Op` with id `o := next()`; `o` is also the restart's request time.
3. For each target, `S := current(Name)` (unknown: both waiters `OutcomeUnknown`):
   - **R-merge (replaced).** A target that another restart holds, or that is stopping, starting or being renamed, is answered `Busy` (the generic guard, section 7); restarts are never merged.
   - `S.Retries = 0`; cancel a `Pending`; if not live, without an attempt and not `Stopped`: settle it `Stopped` as R-stop-final does.
   - The stop: R-ask and R-again, **not final** (no `StopSeq`). Every run in `blockers(S)` is added to `Op.Runs` (D18).
   - The stop waiter: as R-stop step 7.
   - **R-restart-join.** With an attempt: add the start waiter, R-back, make an automatic one `TriggerStart`, merge its op, and set `Op = o`, `ReqSeq = 0`, `AskedAt = o`, `Behind = 0` (D30), cancel its deadline. Without: create `Attempt{TriggerStart, Op: o, AskedAt: o, Waiters: [Started]}` (R-create).
4. An op no attempt names is deleted. The barrier opens in R-advance, in this step when `Op.Runs` is empty.

A member whose start a later Stop withdraws keeps its run in `Op.Runs`: the others still wait for its group.

#### EvWatchRestart (R-watch)

Only in `ModeServing`, for `S := current(Name)` with `S.Def.Enabled`, `S.Run.ID == Run`, leader `Alive`, no stop asked and `S.Next == nil`; otherwise nothing. A start the prerequisite rule would refuse (a prerequisite the user stopped; see Starts in the code section) skips it with a `Log` before any signal. Then `S.Retries = 0`, `S.Run.Asked = &StopAsk{}`, an attempt with `TriggerWatch` and `ReqSeq = AskedAt = next()`, and `beginStop`. The watch restart is a start request for its chain (D14).

#### EvOverMemory (R-memory)

Only in `ModeServing` or `ModeRefusing`, for `S := current(Name)` with `S.Run.ID == Run`, leader `Alive`, no stop asked and no attempt. Then `Asked = &StopAsk{MemoryNote: Note}`, `S.StopSeq = next()`, `S.Note = Note`, `CmdLog{LogMemoryStopping}`, `beginStop`.

#### EvPortFree (R-portfree)

`S := current(Name)` exists, not active, `Status == Blocked`: `Status = Stopped`, `Note = ""`.

#### EvReload (R-reload)

Applies in one step in every mode. `Waiter` gets `OK`.

1. **Drop.** A record that is not dropped is dropped when it is configured and `Config` has no server of its name, or it is a copy and `Config` has a server of its name or none of its origin. Collect them, then `drop` each.
2. **Update and add**, in `Config` order: an existing record takes the new `Def` (and loses a `Pending` when the new policy is `no`). A new name gets a new record (`Stopped`, `CmdAdded`) whose `After` lists the runs of every dropped record whose name this reload dropped, also records an earlier reload dropped (D17). **To build (R-after-all, D52):** `After` lists the run of every dropped record whose group is still held, whatever its name, so a record added by a later reload (a rename done as two saves) waits for every group an earlier reload dropped.
3. **Copy digests (D40).** Each copy named in `CopyDigests` takes that `Digest` (its frozen settings with the configuration's global launch settings). **To build (R-port, D57):** the entry is `{Port, Digest}`: the shell moves a copy's port first and computes the digest from the moved definition, and the copy takes both in this step, so a start that read the old port goes back to its checks (step 5). Today the digest is computed before the port moves (`requests.go`), so a blocked preflight resumes with the old port. Serves G2 and G1 (per port); checked by the kept regression test of R-plan-gen (4.6).
4. **Order** as in 1.3.
5. **R-reload-back (D40, D16).** An attempt goes back to its checks (R-back) only when the reload changed what it reads: its own definition, its chain, or a definition or record of the chain. `ServerDef.Digest` stands for what the preflight and launch read (command, directory, port, environment, global launch settings); the core only compares it. Otherwise its preflight goes on and its plan stands.
6. **Start (D36).** `Rename{From, To}` names the record a rename replaces; only when that record is configured and wanted before step 1 is `To` started. In `ModeServing`, when `S := current(To)` is configured (not a copy), not live and has no attempt, after every definition of the reload is applied: when the replaced record is in a transition (the generic guard) nothing is carried over and the reload's `OK` has `Err` "busy, try again in a moment"; the prerequisite rule (a prerequisite the user stopped; the rename is no user request for it) refuses it, its reason prefixed with `not started: ` becoming `S.Note` and the `Err` of the reload's `OK`; otherwise `request(S, next(), TriggerStart, 0)`, also when `S` is disabled (a rename carries a manual start over).

#### EvAddTemporary (R-temp)

Not `ModeServing`: `OutcomeRefused{ErrShuttingDown}`. The origin is unknown or itself a copy: `OutcomeUnknown`. The name exists: `OutcomeRefused{a server named <name> exists}`. Else a record with the frozen `Def` and `Origin`, placed by the order of 1.3, `CmdAdded`, `OK`.

### 3.2 The run: leader and group

A job result of a run finds its record through `Job.Server` and `Job.Run`.

- **R-spawned.** `EvSpawned{Run, PGID}` for the attempt in `Spawning{Run}`: `S.Run = Run{PGID, Task, Grace, ReadyLog, Leader: Alive{Observe, Log}, End: NoEnd}`, `Log = LogWaiting` (with a `JobLogDeadline` of `ReadyLogWait`) when the definition has `ready_log` and is not a task; `CmdObserve`; `S.Note = ""`, `S.HasExit = false`; the attempt ends `launched`. `EvSpawnFailed{Err}`: the attempt ends `failed{Crashed, "failed to start: " + Err, Err}`. **To build:** the attempt stays in `Spawning` until the start gate opens (R-startgate); the run keeps the plan's port as `Run.Port` and its evidence `Child` (R-port, R-evidence).
- **R-ready.** For an `Alive` leader of a run that is not a task, has no stop asked and no attempt: `Ready: true` when not ready or lost sets `Ready`, clears `Lost` and the note, `CmdReportReady`; `Ready: false` of a ready run sets `Lost` (`not ready` when empty); `Ready: false` with a `Reason` of a run never ready sets the note to it (P10).
- **R-log.** `EvLogMatched` while `LogWaiting`: `LogMatched`, cancel the timer. The `JobLogDeadline`: `LogExpired`.
- **R-exit.** `EvLeaderEnded` of an `Alive` leader: cancel the log timer; `Leader = Draining{Code, Uptime}` with `CmdDrain`; `S.SettledSeq = S.ExitSeq = next()`; exit code set. The group: when `End` is `Signalling` or `Stuck`, `CmdSignal{SigProbe}`, or in `ModeSealed` a `JobWatch` instead (D5); when `End` is `NoEnd`, **R-orphans**: `End = Signalling{SigTerm, Orphans}` with a `JobEscalate` of `OrphanWait`, `CmdSignal{SigTerm}`. A task ending with code 0, no stop asked, outside `ModeDraining`, re-arms the deadline of every attempt whose first prerequisite not ready is that task (D38). The leader is not reaped (S1, D21). **To build (R-reconcile):** the leader of a `Verified` run is not this process's child, so its end (code unknown) loses the anchor: the run becomes `Recorded` (R-recorded) instead of R-orphans or a probe, and its census removes it once gone.
- **R-signalled.** `Gone`: R-gone. Not gone after `SigProbe`: R-stuck. Then, when the leader is not `Alive`, no watch runs and `End` is `Signalling` or `Stuck`: issue `JobWatch`, `CmdWatchGroup`.
- **R-gone.** `EvGroupGone` clears `Watch`. For a leader that is not `Alive` (a report for an `Alive` leader is not believed: the leader itself is in the group): cancel the escalation timer and the watch, `End = GroupGone`, `CmdReap`. No command names the group after it (D21). **To build:** a run whose evidence is not `Child` or `Handed` (a `Verified` or `Recorded` one) is not this process's child: it is removed at once without a `CmdReap` (R-remove).
- **R-reaped.** `EvReaped`: a run whose leader is `Gone` is removed (R-remove); a `Draining` one is removed by R-drained.
- **R-escalate.** The `JobEscalate` of a `Signalling` end: stop `SigInt` to `SigTerm` (timer `TermWait`); stop `SigTerm` to `SigKill` (`KillWait`); orphans `SigTerm` to `SigKill` (`OrphanWait`); `SigKill` to **R-probe-last**: `Signalling{SigProbe}` without a timer and `CmdSignal{SigProbe}`, one last census before the group is given up on.
- **R-stuck.** `End = Stuck`. Every stop waiter of the run gets `OutcomeSurvived{PGID, survived(pgid)}` (**to build:** a Stop's waiter as R-stop-durable delivers it). `S.Note = survived(pgid)`. A dismissed copy gets its name back when the name is free and its origin configured (D25, P2). `S`'s attempt ends `dropped` while live (the run stays `Stopping`), else `failed` with the survived text; a `Pending` is cancelled. Every other non-dropped record with an attempt that this run blocks fails with the survived text. A stuck run no longer holds a barrier.
- **R-remove.** Stop waiters get `OK` (in `ModeDraining` they go to `closing.Held`; **to build:** a Stop's waiter as R-stop-durable delivers it, in every mode). `S.Run = nil`; a `survived` note of that group is cleared; the run leaves every `After`; a dropped record is deleted (`CmdForget`).
- **R-drained.** `EvDrained` of a `Draining` leader. `asked := Run.Asked != nil || mode == ModeDraining`. `Leader = Gone`, `Asked = nil`. Then the first that matches: a dropped record is `Stopped` (`LogStopped`); **R-drained-asked**: `Stopped`, with a memory note and no attempt the note stays, `LogStoppedMemory` and `CmdReportCrash{CrashMemory}`, else `LogStopped`, and nothing restarts it; code 0 of a task: `Exited`, `NoteDone`, `DoneSeq = SettledSeq`, `LogDone`, `CmdReportReady`; code 0: `Exited`, `NoteExitedOnItsOwn`, `LogExited`, and with policy `always` a backoff (`Crashed` when it gave up); otherwise `Crashed`, `exited with code <Code>`, `LogCrashed`, and unless policy `no` a backoff. For those three: with an attempt (a start asked while the output drained) the note clears and `Retries = 0`; else a backoff `d > 0` creates `Pending` with a `JobBackoff` of `d`; else a `Crashed` record gets `CmdReportCrash{CrashExit}`. Last, a run whose `End` is `GroupGone` is removed.
- **R-backoff-budget.** `uptime > LongRun` resets `Retries`. `Retries >= MaxRetries`: the note gets `; gave up after 5 restarts`, no delay. Else `d = min(RestartDelay << Retries, MaxBackoff)`, `Retries++`. A start waiting on a run that ends before it was proven running is answered with that exit at once; the budget goes on in the background.

### 3.3 Automatic restarts (R-backoff)

The `JobBackoff` timer of a `Pending`: in `ModeServing` it becomes an automatic attempt (`TriggerAuto`, no `ReqSeq`, `Retries` kept); in any other mode it is marked `Due`; R-shutdown cancels it. An explicit request replaces a `Pending` (R-create) and makes an automatic attempt explicit (R-join).

### 3.4 The attempt

#### endAttempt(S, result) (R-end)

R-back, cancel the deadline, `S.Next = nil`, delete an op no attempt names. Then, every waiter once:

| Result | State | Waiters get |
|---|---|---|
| `launched` | (R-spawned set the run) | `OK` |
| `failed{status, note, err, dep}` | `Status`, `Note`, `SettledSeq = FailSeq = next()`, `FailErr = err`, `CmdReportCrash{CrashStart}` | `OutcomeFailed{err, Dependency: dep}`; `OutcomeSurvived{PGID}` for a survived text; `OutcomePortBusy` for status `Blocked` |
| `dropped{err}` | nothing | as `failed` |
| `withdrawn` | (R-stop set it) | `OutcomeWithdrawn` |
| `refused` | `Stopped`, no note, `SettledSeq = next()` | `OutcomeRefused{ErrShuttingDown}` |
| `removed` | nothing | `OutcomeRemoved` (no error, P15) |

#### R-advance

Repeated until a pass changes nothing; it has nothing to do outside `ModeServing`.

1. **R-barrier.** For each op by id: drop from `Runs` every run that no longer exists or is settled. When empty: `r := next()`; every attempt of the op gets `Op = 0`, `ReqSeq = r` (a restart counts task runs from the end of its stops; its `AskedAt` stays the restart's, D37); **queue**: the members whose chain is empty are put one behind the other (`Behind`) in the restart's order with prerequisites first (D30); the op is deleted.
2. **R-gate (D8).** A `LaunchGate` whose attempt is no longer `launchable`, or an `AskGate` whose walk no longer stops at its `Ask` with need `Ask`, goes back to `Held`.
3. **Attempts**, each `Held` attempt `A` of `S` in `order`:
   - **R-guard-group.** A blocker's run is stuck: `endAttempt(S, failed survived)`. Any blocker: hold. **To build (R-port, R-recorded):** the first blocker in blockers order whose run is unended fails the attempt: a stuck run as now; a `Recorded` run with its note (R-recorded); a live run of another record on the same port with `failed{Blocked, port <p> is used by <name>, ErrPortBusy}` (`OutcomePortBusy`, as the preflight's port check gives today). Only blockers being ended hold. **R-guard-barrier.** `A.Op != 0`, or `A.Behind` names an attempt that exists: hold. (No deadline while held so: the escalation timers of those runs bound it.)
   - Walk: all `Ready`: `waitsFor(A, 0)`, `CmdLog{LogDependencySkipped}` per skipped name, `Preflight` with `CmdPreflight`. `Fail(msg)`: `endAttempt(S, failed{Crashed, msg, msg, dep: n})`. `Wait`: `waitsFor(A, current(n))`, hold.
   - **R-ask-prereq.** `Ask`: `waitsFor(A, current(n))`. **R-askgate**: when the names before `n` have probe targets, `Stage = AskGate{Job, Ask: n}` and `CmdProbe`; else `ask(n)`.

**ask(n)**: `request(current(n), A.ReqSeq, TriggerStart, 0)`; a created attempt takes `AskedAt = A.AskedAt`; `survived(pgid)` fails `S` with `dependency n failed: <survived>`.

**waitsFor(A, x) (R-deadline-arm).** When no deadline is armed or `WaitsFor` changes: cancel the old one, `WaitsFor = x`, arm a `JobDeadline` of `DependencyWait`. Progress is a change of the first prerequisite not ready (and a task's code-0 exit, D38). The deadline also bounds the preflight and the probes.

**R-preflight.** `PreflightPortBusy`: `failed{Blocked, Note, Err}`. `PreflightFailed`: `failed{Crashed, Note, Err}`. `PreflightOK`: not `launchable`: `CmdCancel{plan}`, back to `Held`. Else with no probe targets in the chain, **R-spawn**; else **R-launchgate**: `LaunchGate{Job, Plan}` and `CmdProbe` of the whole chain.

**R-spawn.** `Stage = Spawning{Run: next(), Plan}`, `CmdSpawn`. The only place a `CmdSpawn` is produced, reached only in a step that just found the attempt launchable. **To build (R-port):** launchable includes the port: no other record holds a run on `S.Def.Port`, so two starts of one port admitted by two preflights in a row cannot both spawn.

**R-probed.** For the attempt's current gate: back to `Held`; **R-publish**: a not-ready result for a record whose current run it names and that is `ready` sets that run's `Lost` (a ready result publishes nothing, it may be older than a loss delivered since); **R-valid**: every result is ready (R-gate guarantees the targets are the current runs). `LaunchGate`: valid gives R-spawn, else `CmdCancel{Plan}`. `AskGate`: valid and the walk still stops at `Ask` with need `Ask` gives `ask(n)`. A probe is consumed in its step; what is not done then is decided again from the state.

**R-probe-age (to build, D53).** A positive probe authorizes nothing beyond its own step: the core spawns only in the step that consumes it, only while the gate survived R-gate (no loss, exit, stop or reload changing the chain's reads was delivered since the gate opened), and only for the runs it names. The shell posts the result right after its last check (S21). **Age bound (D61):** the shell probes the targets concurrently and stamps each result with the time its first check began; in the critical section that delivers `EvProbed` it marks every result older than `ProbeMaxAge` (3 s, above one target's longest check: 250 ms per address plus the 2 s health request) `Stale`. A stale result is not ready and publishes nothing (no `Lost`), so R-valid fails, the gate goes back to `Held` and the walk probes again; the attempt's deadline bounds the repetition. Mutex delay before delivery therefore counts against the bound, and the spawn follows in the same pump. The residual window is that bound plus the pump: a prerequisite that dies inside it is a later loss, seen by the dependent like any other. Serves G2; checked by a shell test (a probe delivered after a held mutex longer than `ProbeMaxAge` launches nothing and probes again), O2c and O2g (8.1).

**R-plan-gen (to build, D47)** re-validates a plan at the spawn: section 4.6.

**R-deadline.** The `JobDeadline` of an attempt: with `E` the record of `WaitsFor`, `failed` with `dependency N did not become ready: N: not ready after 3m0s: <why>`, `why` being (an automatic attempt and `status(E)` not `Starting`, `Running` or `Stopping`) the status with its note, else the note, else `still running` for a task, else `waiting for readiness`; without `E`, `the start did not finish within 3m0s`.

## 4. Process groups: ownership and identity evidence

### 4.1 One owner (D41)

Every process group the daemon may be responsible for is a `Run` of some record in the core, and only the core decides when a run is signalled, waited for or forgotten.

Today the core holds the groups spawned in this daemon's life only. A daemon that crashes takes its groups' terminals with it, and nothing ends a group that survives the hangup: the next daemon does not look for it (a saved server whose group survived is restored beside it, and its preflight reports the busy port).

**To build (design section 4.4):** every run lives in a shim's run directory, and the run view (`internal/supervisor/runview`) reports each one to the core: those this daemon spawned and those a previous daemon left, found by the inventory at the daemon's start. The core holds each as `Held` or `Recorded` (4.2) until the run view reports it `Released`. `state.json` names no run and no process group (design 10.3), so ownership comes only from the run directories, never from a saved record.

### 4.2 Evidence (R-evidence, to build)

Today a run is the leader this daemon process spawned; its leader is kept unreaped until `CmdReap` (S1), so neither its pid nor its group id can be reused while the core may signal it.

**To build:** each run carries its evidence as a typed value, from the run view's reports (design 10.1):

- **`Held{Run}`**: the run view holds a proven session with the run's shim (`Held{run, ready, status}`). Only a `Held` run is signalled, and only through `CmdSignal`; the shim, not the daemon, owns the kernel group.
- **`Recorded{Run, Port, Why}`**: a run directory that is neither proven nor provably over (`Recorded{run, server, port, why}`: the helper is silent, of another protocol level, gone with members left, or unreadable). It is never signalled (4.4).

A run moves between the two as the run view reports it, and leaves the core when it reports `Released`. No saved field is evidence of anything: `state.json` holds no group, so an older or damaged file can add no signal.

### 4.3 Signals (R-anchor-check, replaced)

- Today `CmdSignal` names the pgid a run of this daemon was spawned with, and after `CmdReap` no command names it (D21); the shell's reaped guard answers `Gone` without a signal should one arrive (O7e).
- **To build (design 4.2, 4.4):** `CmdSignal{Run, Sig}` names a `Held` run, never a pgid. The run view forwards it on the run's proven session only, holds it back while the session is not proven, and sends it again with the same number after a lost reply unless the next status shows it executed. The core sends the next signal of a run only after its `EvSignalled`. A new daemon takes a held run's position on the stop ladder from `Status.LastKind` (the last signal the shim executed), so a second stop sends no second `SIGINT`, also across daemons. A `Recorded` run is never signalled. Identity checks before a signal (the former R-anchor-check of a recovered group's leader) are not needed: the shim signals its own child's group.
- Termination always targets the group (`-pgid`); the kill action's held process (`supervisor.Procs.Open`) signals single processes after their own identity check (the kernel's start stamp, a pidfd on Linux).

### 4.4 Recorded runs (R-recorded, to build)

A `Recorded` run comes from the run view's `Recorded` report: at the inventory, which introduces every run directory with its server and port, or later for a run whose session is no longer proven.

- **Blocks.** It is in `blockers` of every record named like its server, of every record whose `After` lists it (the rename lineage, R-after-all and R-reconcile) and, by the port its `spec.json` names, of every other record on that port (R-port, through `ServerDef.Port`). A start that meets it fails at once (R-request step 1, R-guard-group) with its reason as the note, as a stuck group fails it.
- **Settled, still held.** It is settled (section 1): R-barrier and R-seal do not wait for it. It keeps blocking until the run view reports it `Held` again, ended (`EvRunEnded`) or `Released`.
- **Never signalled.** R-again, R-drop, R-shutdown and the rebuild leave it alone; a Stop of its server does not wait for it (its answer still waits for the committed record, 5.4).
- **Shown.** Its record's view lists it with its reason, its member processes and an explicit **end** action per process: a user-confirmed kill through the kill-action machinery, which checks each process's identity right before its signal; it is never a group signal.
- **Not saved.** No save carries it; the next daemon finds the run directory again by its inventory.

### 4.5 Start gate (R-startgate, D42, to build)

No user code runs before its group is recorded durably (the create and start split of OCI runtimes). The child `CmdSpawn` starts is the daemon's own executable in gate mode, leader of a new group in a new terminal. It reads one byte from the gate pipe and then execs the server's command in place (same pid, group and start time); on end of file or any read error it exits with code 125 without running anything.

1. `EvSpawned{Run, PGID, Start}` creates the run (`Child`, gate closed). The attempt stays in `Spawning`. The step's `CmdSave` is the first snapshot that carries the run; its revision is the run's gate revision `Rg` (R-commit).
2. The first `EvSaved` with `Rev >= Rg` decides, once. Without error: `CmdRelease{Run}` opens the gate and the attempt ends `launched`. With an error: `CmdAbort{Run}` closes the pipe and the attempt fails `failed to start: the state could not be saved: <Err>`. An `EvSaved` with `Rev < Rg` (such as the save of the step that spawned, written before the spawn) does not concern the gate, whatever its result. Every later snapshot also carries the run, so no later answer can contradict the decision.
3. An aborted run is asked to stop (`Asked` set; nothing is signalled): the child exits on the closed pipe, the observer reports `EvLeaderEnded`, and R-exit, R-gone and R-reaped end and reap it as any asked stop; R-drained keeps the status and note of the failed start.
4. A daemon that dies before the release closes the pipe by dying: the child exits and pid 1 reaps it. The next daemon finds its group gone by census, or never saved.

Readiness reports of a gated run are ignored. Serves G18. Checked by shell tests: a child whose save fails exits with 125 and runs nothing; a daemon killed between the spawn and the release leaves no server process; a failed save of the spawning step followed by a successful save of the spawned run releases the gate. The explorer's round trip keys the gate phase (O15e, 8.1).

### 4.6 Launch plan generation (R-plan-gen, D47, to build)

The core counts applied reloads (`gen`); `CmdPreflight` carries it and the plan keeps the generation, port and digest it was built from. At `CmdSpawn` the shell compares the plan's port and digest with the current definition; when a reload changed either, it does not fork and answers `EvSpawnStale{Run}`, and the attempt goes back to `Held` (R-back) and walks again. This closes a worktree copy launching on a port a reload reassigned while its preflight was blocked (together with R-reload step 3, which publishes a copy's moved port and its digest in one step). Serves G2 and G1; checked by a kept regression test in `internal/supervisor` (a worktree copy whose port a reload moved during its blocked preflight launches on the new port) and O2e.

### 4.7 Boot id (R-boot, D43, to build)

`state.json` records the boot session (macOS `sysctl kern.bootsessionuuid`, Linux `/proc/sys/kernel/random/boot_id`). Recovery drops every group saved under another boot. A file without a boot id counts as written under another boot when its save time is before this boot began; otherwise its groups load as `Recorded` at most. Serves G8 and G20; checked by a shell test with a state file saved under another boot id and one without a boot id.

### 4.8 What processes may do

- A process that leaves its group (`setsid`, `setpgid`) is outside every guarantee on macOS and Linux: the daemon neither sees nor ends it (D49).
- Observed on macOS (Darwin 27.2.0, arm64): after `kill -9` of the terminal's holder, a default process group dies from the hangup; only a group that ignores `SIGHUP` survives, reparented to pid 1. kqueue `NOTE_EXIT` works for any visible process; `NOTE_TRACK` returns `ENOTSUP`; macOS has no subreaper and no pidfd; coalition control needs privileges. The probe's record is `internal/procgroup/testdata/osprobe-darwin-arm64.txt`.
- A per-server helper process (in the style of `containerd-shim` or `conmon`) is not built. It is the next step if servers must survive a daemon crash, or if two more review rounds find ownership defects (D50).

### 4.9 The rebuild (R-reconcile, D54, to build)

Today recovery reads only `state.json` (R-recover, 6.2) and nothing reconciles runs: the groups a previous daemon left are not looked for.

**To build (design 6.4, 10.3 and findings F1 to F3 and F9):** a daemon's start is one path for a restart, a crash and an upgrade. It reads `state.json`, then the inventory: every visible run directory enters the core as `Recorded` with its server and port (`EvInventory`). As the run view classifies each, these rules apply; saved intent decides, a live process alone does not:

| # | Report | Action |
|---|---|---|
| R1 | `Held`, server configured and wanted | Attach as that server's run, ready when the run view says so. No signal |
| R2 | `Held`, server not wanted or no longer configured | Stop with the normal escalation, from `LastKind`. A server no longer configured becomes a dropped record holding the run, and every record added since gets the conservative `After` edge to it |
| R3 | `EvRunEnded` | Settlement: the exit is applied once, keyed by its run id (`AppliedRuns`, saved in the same write as the retry count), then `CmdExitApplied` once that save commits |
| R4 | `Recorded` | Blocks (4.4) |
| R5 | Wanted server with no run | Start when `restore` allows: at the inventory, and again on `EvReleased` of the server's last run while the server is still wanted (F1). The start checks at admission that the server is still wanted, so a Stop accepted in between wins (F2) |

- **Unreadable or missing `state.json` (10.3, R-read).** An unreadable file is kept as `state.json.unreadable` and reported; there is no migration of an older format. Without a usable file no record matches a run's spec, so every run the inventory proves becomes a dropped record and is stopped (R2), and nothing is restored (known limit L10). A run whose `spec.json` cannot be read is never proven, so it is never signalled; it is listed by stop-all and `portside doctor` (known limit L35).
- **Signals** during a rebuild are exactly those of R2.
- **Detach** (`EvDetach`, built as `loop.Shutdown{All: false}`) is the daemon's normal end: `ModeRefusing`, one final save, no signal to any run. `daemon stop`, `daemon restart`, `SIGTERM`, the app's update path and a daemon asked to stop by a stop-all detach; the next daemon reads the inventory before it chooses a port, adopts the live runs and starts only wanted servers with none (R5).
- **R-stop-all (design 6.5, I19, P3, built).** `daemon stop --all` and `service uninstall` run one stop-all, whose verdict the holder of `daemon.lock` takes and prints (`supervisor.StopAll`). The command writes `stopped` = `all` (a durable rename over `detach`, file and directory synced before it goes on), arms one absolute deadline, and asks every daemon that holds the lock to stop; that daemon detaches, so it signals nothing, and its admission closed in its `Shutdown` step. Once no daemon holds the lock the command takes it, sweeps the shims directory and builds a loop over the inventory that restores nothing; its first step is `Shutdown{All, Within}`, so admission closes in the step that begins the stop-all and no run is created after it. Every run that proves its session is stopped through the ladder from the rung its shim executed last; a `Recorded` run is classified again until the deadline; a run whose `spec.json` cannot be read is never signalled. With `Within` the shutdown's deadline is the stop-all's own, not the longest stop plus the margin, so no verdict is final before it. The verdict is `loop.State.Left`: every run the loop still holds, in any phase, since only the run view's release says that a run's processes are gone. Success when it is empty: the shutdown answers once every run was released; failure only at the deadline, listing each run left with its server, run ID, reason, live processes and command. The final save's error is reported beside a success, not as a failure. The command prints its verdict while it still holds `daemon.lock`. Uninstall removes the run directories only after a success, under the lock, and never removes `daemon.lock` itself, so every opener of the state directory locks one file. The cask's zap signals nothing: it waits for `daemon.lock` through `lockf` and fails closed while `shims/` cannot be listed or holds a run directory. Serves G8 and G20; checked by the loop scripts `stop-all: ...` with a mutant each, `TestStopAllFailsAnUnknownRunOnlyAtItsDeadline`, `TestStopAllEndsEveryRunOnlineAndOffline`, `TestStopAllFailsAtItsDeadlineNamingWhatRemains`,, `TestStopAllPrintsItsVerdictUnderTheLock`, `TestZapScript` and the uninstall tests in `internal/cli`.

Serves G1, G8, G17 and G20. Checked by the lifecycle explorer's crash round trip (a crash between any two commands, then a rebuild from the last committed save and the live runs) and unit tests of R1, R2, R5 and 10.3.

### 4.10 Ports (R-port, D57, to build)

A non-zero port is reserved in the core from the spawn until the group launched on it is confirmed gone. `Run.Port` is the port the run was launched with (the plan's, checked by R-plan-gen), not the definition's, so a reload that moves the definition releases nothing; a recovered group keeps its saved port. `blockers(S)` lists every other record holding a run on `S.Def.Port`; R-guard-group fails the start at once when that run is unended (a server already live on the port gives `OutcomePortBusy`, a `Recorded` or stuck group its own note) and holds it while that run is being ended. The preflight's check of the port at the operating system stays, for processes the daemon does not own. The configuration may name a port twice (it warns); two starts whose preflights both found the port free can no longer both spawn.

Serves G1 (one live group per port). Checked by O1 per port and O15a (8.1), propcheck `O1-port`, and a kept regression test (two servers on one port, both preflights answered before either spawns: one spawn, the other `OutcomePortBusy`).

### 4.11 Unknown ownership (R-unknown, D62, replaced)

There is no unknown-ownership hold. `state.json` names no process groups (design 10.3), so an unreadable file loses intent and history, never ownership; R-read (5.6) says what happens to it.

## 5. Persistence

### 5.1 What a save contains

`Persisted` (the core's part, `state.go`): `Wanted`, the names to bring back in view order; per record in `order`: `ID`, `Name`, `Dropped`, `Status` and `Note` as the view shows them, `PGID` and `Run` while the group is held, `RestartPending` with `Retries`, `SettledSeq`, `DoneSeq`, `Trigger`, `ExitCode`, `HasExit`.

`state.json` (the shell's file, `internal/supervisor/state.go`) is format 2 (`"format": 2`). Intent (`running`) and the per-record history (`servers`, keyed by record id, with each record's name) are keyed by record id, and `nextRecord` is the record number the next id follows. It adds per server the wall-clock times of those `Seq` values (`settledAt`, `doneAt`), hook history, schedules and `restartAt`; the temporary copies; and the save time. Saved end times become `Seq` values that keep their order: with the distinct times sorted, the i-th is `i`. A file of any other format is unreadable (R-read); there is no decoder for older ones.

**To build (chunk 10):** per server the run ids whose exits were applied (`AppliedRuns`, design I14), written in the same save as `Retries` and `Status`, so an exit is applied once per run.

**R-persist-order (D56, to build).** Each record also carries `StopSeq`, and an explicit attempt its `AskedAt`, saved as `stoppedAt` and `askedAt` and mapped with the other times (`stoppedAt` as an end, so a Stop saved at the same instant as a request counts as after it). Recovery gives each record its saved `StopSeq`; a restore start of an entry that was an attempt when saved takes its saved `AskedAt` as its mark (0 when the file has none), while its `ReqSeq` (task freshness) follows R-recover step 4. So a Stop accepted after a start was requested still fails that start after a crash, a shutdown or an upgrade, as it would have without one; a server saved running is asked afresh. Today neither is saved, and a crash turns a saved dependent attempt into a fresh request that starts a prerequisite the user stopped. Serves G5 and G17; checked by a kept regression test (a dependent waits for a prerequisite, the user stops the prerequisite, crash: the restore fails the dependent and does not start the prerequisite), O15c and a round-trip property over the captured set (8.1).

### 5.2 When the state is written (R-save)

- In `ModeServing` and `ModeRefusing` (**to build:** and `ModeRecovering`), a step writes when its snapshot differs from the last snapshot written, when the last write failed (D31, P7), or in the first step of a state (`EvRecover` always writes, so an entry of a server no longer configured goes). The step that reports a failed write does not write (it would only repeat it); the next step does.
- A change of only the shell's data writes the file with the last snapshot's core part, in `ModeServing` and `ModeRefusing` only. **To build (R-commit):** the shell delivers `EvShellChanged` instead and the core's step writes, so every write has a revision.
- R-seal writes the final state once (`CmdFinalSave`); nothing is written after it.
- **R-capture-saved (to build, D63).** From the capture to the final save, a step's snapshot is the one R-seal composes (the captured restore set, each excluded entry from the current state, every entry's group and evidence from its record's current run, an entry for every other held record), not the live `persist()` and not the raw capture: a crash in between restores the servers the final save would, keeps every Stop accepted since, and brings back no group already confirmed gone. Serves G9 and G17; checked by O8 at every save after the capture (propcheck `O8-capture`) and the round-trip property (8.1).

### 5.3 The committed record (R-saved, design 4.4)

The shell answers every `CmdSave` with one `EvSaved{Err}`, in the order of the saves, each in its own step after the pump that wrote it. The core keeps the `Wanted` of each save not yet answered (in flight) and of the last one written without error (the committed record), and whether the last answer was an error. There is no revision counter: answers come in order, so the oldest save in flight is the one answered. `durable(name, want)` holds when the committed record and every save in flight agree that `name` is wanted (`want`) or not.

Serves G9 and G18; checked by the explorer kernel and propcheck, which answer saves in the shell's order (propcheck also delays them at random).

### 5.4 Answers from the committed record (R-intent, R-answer, D55, F7, F13)

- **R-intent (I4).** A spawn waits for its intent: R-spawn with `durable(S.Name, true)` false puts the attempt in `SavingIntent{Plan}`, and each `EvSaved` spawns it once the intent is durable. When the last write failed and no save is in flight, the attempt fails with `could not save that the server should run: <Err>`. A reload that sends the attempt back cancels its plan as from `LaunchGate`. Checked by O16a, propcheck `I4-intent` and `TestIntentSavedBeforeSpawn`.
- **R-answer (D55, F13).** A Stop's `OK` and the report of a server down for good (`CmdReportCrash` for `CrashExit` and `CrashMemory`) are queued as answers for their server; a Stop that waits for its run's end keeps its waiter on the run. At the end of every step: an answer whose server is wanted again is superseded (a Stop answers `OutcomeSuperseded`, nil for the caller; a report is dropped), also a Stop still waiting for its run; one whose server is durable not wanted is given; with the last write failed and nothing in flight, a Stop answers `OutcomeSaveFailed{stopped, but the daemon could not save that it should stay stopped: <Err>}` and a report is given. In `ModeDraining` and `ModeSealed` the final save answers Stops (`closing.Held`) and reports go at once. A restart's stop waiter is not a Stop: it is answered as decided. A start's own failure report (`CrashStart`) is not deferred. Checked by O16b and O16c, propcheck `D55-stop`, `F13-superseded` and `F13-report`, and `TestStopWaitsForSave`, `TestStopSupersededByStart` and `TestGiveUpWaitsForSave`.

### 5.5 Durable writes (R-durable, D48)

A write is a fresh private temporary file in the state directory, written, `fsync`ed, renamed over `state.json`, and the directory `fsync`ed (`paths.WriteDurable`); only then is `EvSaved` (or `EvFinalSaved`) answered without error.

When the rename succeeds but the directory sync, or the delivery of the answer, does not, the write is reported failed and R-save writes again in the next step. The file on disk is then either snapshot, each whole (the rename is atomic). Loading the newer one is safe because every consumer of an unacknowledged write assumed it might be on disk: an aborted gate's child never ran user code and its group is gone; a Stop answered `OutcomeSaveFailed` stays stopped. Serves G9 and G17; checked by a shell test with a directory sync that fails (the write is reported failed and repeated) and the round-trip property's cut after the rename (8.1).

### 5.6 Read errors (R-read, D48)

A missing `state.json` means nothing was saved: every run the inventory proves is then a dropped record and is stopped, and the log says so (known limit L10). A file that cannot be read or parsed, or is not format 2, is logged and reported (`Supervisor.UnreadableState`); a copy is written durably to `state.json.unreadable`, recovery restores nothing from it, and `state.json` stays until the first save replaces it, so a crash in between leaves the next daemon the same file. If that copy cannot be written, `state.json` is not replaced during this daemon's life: every save fails with the reason, so a stop reports that its intent could not be saved. Starts are not held (4.11). Serves G9; checked by `TestUnreadableStateIsKeptAndNotRestored`.

## 6. Modes

### 6.1 Transitions

| From | Event | To | Rule |
|---|---|---|---|
| (new state) | `New(config)` | Serving | R-recovering |
| Serving | `EvRefuseStarts` | Refusing | R-refuse |
| Serving, Refusing | `EvShutdown` | Draining | R-shutdown |
| Draining | every run gone or settled | Sealed | R-seal |

The mode only moves forward.

| Request | Serving | Refusing | Draining | Sealed |
|---|---|---|---|---|
| `EvStart`, `EvAddTemporary` | accepted | busy | busy | busy |
| `EvRestart` | accepted | busy | busy | busy |
| `EvStop` | accepted | accepted, excluded | accepted, excluded, held | busy |
| `EvWatchRestart` | accepted | ignored | ignored | ignored |
| `EvOverMemory` | accepted | accepted | ignored | ignored |
| `EvReload` | applied | applied, no start | applied, no start | applied, no start, no signal |
| backoff timer | attempt | marked due | (none left) | (none left) |

Job results of runs are handled alike in every mode: a leader that exits in `ModeDraining` counts as asked. There is no recovery mode: `New` serves at once, and the stop marker was read before it (S22).

### 6.2 Recovery (R-recover, R-recovering, R-recover-refuse)

The daemon's start builds one `EvRecover` from the saved state and delivers it before it serves any request. `ConfigRestore` is the configuration's `restore`. The stop marker, read before (S22), decides whether a start is the service manager's alone (R-recovering).

R-recover (`reload.go`), the first event of a state:

1. `seq` rises to every entry's `SettledSeq` and `DoneSeq`, so the times this state hands out come after the saved ones. Each entry saved wanted is in the committed record (5.3). The step always writes the state (5.2).
2. For each `Recovered` in order: an entry without a configured record is skipped (it names no run; runs come from the inventory, R-reconcile, 4.9). Then `Trigger`, `SettledSeq`, `DoneSeq` and the saved exit from the entry; a saved `Crashed`, `Exited` or `Blocked` with its note. A task is done only with a `DoneSeq`. `ExitSeq = SettledSeq`: a task is done after the restart only if it was done then.
3. When `ConfigRestore`, for entries whose record is configured, enabled and has no `Next` (**to build:** and no run, R5 of R-reconcile): a saved pending restart becomes a `Pending` with its remaining time and retries (nothing for policy `no`); then each `Wanted` entry not handled so is asked: `request(S, next(), TriggerRestore, 0)`. **To build (R-persist-order):** an entry saved as an attempt gives the created start its saved `AskedAt` as mark, and every record its saved `StopSeq`.

Today nothing ends the groups a crashed daemon left: a saved server whose group survived is restored beside it, and its preflight reports the busy port. **To build:** a start a `Recorded` run blocks is refused by R-request step 1 (4.4), and a `Held` run of a wanted server is attached instead of restored (R1).

**R-recovering (D45, D59, replaced).** The daemon reads its stop marker once, right after it takes `daemon.lock` and before the rebuild (S22): any marker ends a start the service manager made, so nothing is restored and nothing is stopped (`all` included: `daemon stop --all` stops the servers itself, known limit L41). A stop asked while the daemon starts reaches it once it serves, as a detach (known limit L40). A daemon whose `shims/` cannot be listed does not start (known limit L47): no port, no start. `restore = false` (`ConfigRestore` false) only means that R5 starts nothing: it stops nothing, and a `Held` run of a wanted server is attached (R1). The detach goes through `Shutdown{All: false}`. An explicit start removes the marker (`stopmark.ClearForStart`: `daemon start`, `daemon restart`, a command that starts the daemon it needs), except an `all` while another process holds `daemon.lock`, which it reports as a stop-all under way; a refused `daemon stop` removes only a `detach` marker (`stopmark.ClearDetach`, known limit L42); the shutdown route writes `detach` before it answers. Checked by `TestUnlistableShimsStartNothing`, `TestImplicitStartKeepsAStopAllUnderWay`, `TestShutdownRouteRecordsTheStopBeforeItAnswers` and `TestRestartClearsADetachBeforeTheService`.

**R-recover-refuse (D45, replaced).** There is no recovery mode to refuse in: a detach asked while the daemon starts is an ordinary detach once it serves (R-recovering).

### 6.3 Refusing starts and the shutdown

- **R-refuse.** From `ModeServing` or `ModeRecovering` (R-recover-refuse): capture; `ModeRefusing`; every attempt ends `refused`. A `Pending` stays and its timer only marks it due.
- **R-capture.** `closing.Captured = persist()` with every `RestartPending` false and `Retries` 0, taken before any attempt ends, so a server that was starting is restored by the next daemon.
- **R-capture-saved (to build).** Every save between the capture and the final save is composed as R-seal composes the final one (5.2).
- **R-shutdown.** In `ModeDraining` or `ModeSealed`: refused. Else capture unless already refusing; store the waiter; cancel every `Pending`; end every attempt `refused`; ask every live run that no stop was asked of to stop, final (a stop under way, such as a memory stop, is joined with its reason and reports, P12); `ModeDraining`.
- **R-seal.** In `ModeDraining`, once every run left is stuck (**to build:** settled, so a `Recorded` group does not hold the shutdown open; it is saved with the others): `ModeSealed` and one `CmdFinalSave` of `Captured` with each excluded entry replaced by the current one (found by record id, also after a reload dropped the record, D23), every entry's group set from its record's current run, and an entry for every other record whose group is still held (C1, N5).
- **R-saved.** `EvFinalSaved` in `ModeSealed`: every held Stop gets `OK` (**to build:** its decided outcome, R-stop-durable), or, when the write failed, `OutcomeSaveFailed{stopped, but the daemon could not save that it should stay stopped: <Err>}`; the shutdown's waiter gets `OK`.
- After the final save nothing is signalled (D5): a leader that ends gets a watch instead of a probe, and a reload's drop stops nothing.

## 7. Guarantees

Four cases are always fixed, however rare (the rest of this section and [known limits](known-limits.md) work within them):

1. A signal to a process Portside did not start (wrong or reused PID).
2. An orphaned server that neither a later command nor a daemon restart can find and stop.
3. Permanent corruption of `state.json` or other stored state.
4. A daemon crash (panic, deadlock) in ordinary use.

**Generic guard** (`loop/guard.go`). A request on a server that is stopping (a live run under a Stop), restarting or being renamed, and any request while a daemon stop, update or stop-all runs, is answered `Busy` ("busy, try again in a moment") at once and changes nothing: HTTP 409 with `code: "busy"` and `retryable: true`, MCP code `BUSY`. Stop is never refused before the daemon seals its shutdown, and it pre-empts every transition, restart backoff included. A Start or `ensure` of a server that is starting joins that start, and one during restart backoff starts at once; a Restart there is busy. A run that ended by itself makes a start wait for its release instead. Reloads from the file watcher are never refused. Checked by `loop/check/guard_test.go` (`TestGuard`, `TestStopWins`) and `server/busy_test.go`.

Each guarantee names what enforced it in the PTY core's checkers and the kept tests. The oracle checks and property names cited below belong to the deleted explorer and property checker (8.2) and no longer run; the kept tests are the unit tests in `lifecycle/parity_test.go` and `lifecycle/step_test.go` and the shell tests in `internal/supervisor`, and the loop's driver (8.1) checks the guarantees it covers for shim runs. "Not yet enforced" names what will enforce the part that is not.

1. **G1 One live group per server.** No server spawns while a group of its name (its own, a dropped namesake's) or of a record the reload that added it dropped is present, or next to a group that survived `SIGKILL`. Oracle O1, K1; propcheck `O1-name`, `O1-record`, `O1-reload`; scenarios 1.1b, 3.2, 4.6, L2, F21, `TestStuckGroupFailsTheStartNextToIt`, `TestRenameCannotLaunchBesideSurvivor`. **Not yet enforced:** a record added by a later reload (R-after-all), groups recovery could not tie (R-recorded), groups of records recovery found no configured record for (R-reconcile), an unreadable state file (R-unknown) and one live group per port (R-port): kept regression tests of the two-save rename and of each R-reconcile case (4.9), O1 judged from the kernel's groups of every dropped record still present and per port, propcheck `O1-port`, and the round-trip property O15a.
2. **G2 Prerequisites are ready at the launch.** A spawn follows a live probe of every server of its chain in the step that consumes it, with every probed run ready and no loss delivered since; every task of the chain has its latest run done; the plan came after the last reload that changed what the start reads. Oracle O2a, O2b, O2c, O2d, O2e; propcheck `O2-probe`, `O2-sample`, `O2-loss`, `O2-task`, `O2-task-latest`, `O2-plan`; scenarios 1.3a, 1.3b, 2.4, 3.1, 4.3, `TestProbeLossFailsExplicitStart`. **Not yet enforced:** R-probe-age's side in the shell (shell tests that a probe result is posted right after its last check and that one older than `ProbeMaxAge` at delivery launches nothing), O2g (the consumed probe was issued after the last reload that changed what any server of the chain reads, and names each one's current run; propcheck `O2-probe-config`), and R-plan-gen with the copy's port published with its digest (a kept regression test in `internal/supervisor` for a worktree copy whose port a reload moved during its preflight).
3. **G3 Prerequisites are asked in order; tasks run fresh, and once per request.** A prerequisite is asked only after the servers before it were probed ready; an explicit start needs a task run that ended after its request; one start with several targets runs a shared task once. Oracle O2w, O2f, O2s; propcheck `O2-walk`, `O2-fresh`; scenarios 2.5, 3.4, O2s-two-dependents, R-request5, `TestSeveralTargetsShareOneTask`.
4. **G4 Nothing launches while starts are refused or a restart's stops are under way.** No spawn after `EvRefuseStarts` or `EvShutdown`, or of a restart's member while a group the restart captured is present and not given up on. Oracle O3; propcheck `O3-mode`, `O3-barrier`; scenarios 1.4, 2.3, 3.7, R-barrier-group, O3-ended-restart.
5. **G5 A Stop is never refused and pre-empts.** A Stop pre-empts every transition of its server (the generic guard); after an accepted Stop (or memory stop, or the shutdown) of a server, it is not spawned until a request delivered later names it or a server whose chain has it; this holds when it was already down and when a restart's barrier opens after the Stop. Oracle O4; propcheck `O4-stop`; scenarios O4-stop-before-opening, O4-stop-of-stopped, `TestStopOfStoppedPrerequisiteWinsOverEarlierStart`, `TestALaterStopOfAStoppedPrerequisiteFailsAnEarlierStart`, `TestStopWithdrawsMemberEvenWhenBarrierOpensLater`. **Not yet enforced:** R-join-mark and D60 (a Start that joins an older start after a Stop is not failed by that Stop, also when the stopped prerequisite is a task, as [CLI: Stopping and readiness](cli.md#stopping-and-readiness) promises): kept regression tests, and O4 and O5 counting such a join as a request (8.1). R-persist-order (a Stop stays final for a start saved before it, across a crash or shutdown): its kept regression test and O15c.
6. **G6 Every caller gets one true outcome.** Exactly one settle per waiter; a start's `OK` only after a spawn, a running leader, a skipped schedule or a task run done since the request; failures explained by a delivered error; withdrawn only after a Stop, removed only after a reload or Dismiss; refused in the step that refuses starts; a stop's `OK` only when no group of the record is present, `Survived` only for a group given up on; a Stop during the shutdown answered by the final save. Oracle O5a, O5b, O5c, O5d, O5e, O5f, O5g, K4; propcheck `O5-once`, `O5-start-ok`, `O5-start-failed`, `O5-withdrawn`, `O5-removed`, `O5-refuse`, `O5-unknown`, `O5-reload`, `O5-stop-ok`, `O5-stop-survived`, `O5-stop-final`; scenarios 3.6a, 3.6b, O5f-own-group, stop-draining, stop-draining-fails, `TestStartSinceRunsATaskThatDidNotSucceed`. Exceptions: section 9. **Not yet enforced:** O5b's task case requires the run since the request to be done (latest, code 0), also for a task still draining (D60); the oracle accepts any exit today. The acknowledged Stop in every mode (R-stop-durable): O5g extended (a Stop's answer comes only after an `EvSaved` at or above its revision, or the final save; `OutcomeSaveFailed` only after a failed one), propcheck `O5-stop-durable`, and the kept regression tests of 5.4.
7. **G7 Nothing hangs.** At quiescence every waiter is settled; no job is left but observers of live leaders and watches of present groups; no view is `Starting` without a live leader or `Stopping` without an unkillable or given-up group; no record is `Removed` unless its group was given up on; no lone anchor is left unreaped; a shutdown wrote exactly one final save. Oracle O6a, O6b, O6c, O6d, K6; propcheck `O6-waiter`, `O6-job`, `O6-starting`, `O6-stopping`, `O6-removed`, `O6-final`.
8. **G8 Signals reach only the daemon's own groups.** Every signal names the pgid its run was spawned with; none after the core was told the group is gone or after its anchor was reaped; no second `SIGINT` while a stop is under way; no signal but a probe unless something asked for the group's end. Oracle O7a, O7b, O7c, O7d, O7e, K2, K6; propcheck `O7-identity`, `O7-gone`, `O7-int`, `O7-unsolicited`, `O7-stale-request`, `C2-reap`, `K2`; scenario F11, `TestNoSignalReachesAGroupAfterItsReap`, `TestRealLeaderAnchorsItsGroupWhileAChildLives`. **Not yet enforced:** only `Anchored` runs are signalled and `Recorded` groups never (R-evidence, R-recorded): the `tools/lintcheck` rule that allows a negative-pid `kill` (a group signal) in one function taking the `Anchored` type only, O15b, and shell tests of R-anchor-check with a recycled pid.
9. **G9 The saved state matches what happened.** In `ModeServing` every save's `Wanted` is the wanted views; an accepted Stop's step saves without its server; the final save is the shutdown's wanted set less the servers stopped since; nothing is saved, spawned or signalled after the final save; a failed write is written again by the next step that saves; every write names every group present that the core was not told is gone. Oracle O8a, O8b, O8c, O8d, O8e, O8f; propcheck `O8-save`, `O8-stop`, `O8-capture`, `O8-early-final`, `O8-after-seal`, `C1-save-group`, `C1-final-group`, `P7-retry`; scenarios save-fails, O8f-drained-orphans, `TestSavedStateKeepsAGroupUntilItIsGone`, `TestAFailedSaveIsWrittenAgain`, `TestFinalSaveKeepsTheGroupOfARecordDroppedDuringShutdown`, `TestRecoveryWritesInitialEmptySnapshot`. **Not yet enforced:** one revision for every write (R-commit), `fsync` and the rename-without-sync case (R-durable), reported read errors (R-read, R-unknown), the boot id (R-boot) and the saved `StopSeq`, `AskedAt`, `After` and port (R-persist-order, R-reconcile, R-port): shell tests in `internal/supervisor`; saves between the capture and the final save composed as the final one (R-capture-saved): O8 at those saves and propcheck `O8-capture`; evidence monotonicity (4.2): a test over state files written by v0.12.2, by the format before R-evidence and by the new one, removing each field in turn and requiring that no signal is added.
10. **G10 Every job has an owner and every wait a bound.** No job id twice; every cancel names an issued job; every spawn an unused plan; preflights, probes and deadlines only for starting servers, backoffs only for pending restarts, run jobs only for runs the core holds; every start that waits for a prerequisite, a preflight or a probe has a deadline. Oracle O9a, O9b, O9c, O9d, O9e, K1, K3; propcheck `O9-job-id`, `O9-cancel`, `O9-start-owner`, `O9-backoff-owner`, `O9-run-owner`, `O9-owner-count`, `O9-deadline`, `O9-record`, `O9-stale`; scenarios 1.2a, 1.2b, 1.6, 2.6, O13-silent-preflight.
11. **G11 Determinism.** Replaying the events gives the same commands; states with equal canonical keys give commands equal after renaming ids. Oracle O10; propcheck `O10-replay`; `TestCanonicalIgnoresIDValues`, `TestCanonicalIDRenamingPreservesCommands`, scenario F4.
12. **G12** Retired with the handoff.
13. **G13 Restarts are budgeted.** Between two requests that name a server or a server whose chain has it, and without a long run, it is spawned at most `MaxRetries + 1` times. Oracle O12; propcheck `O12-budget`; `TestBackoffAndGiveUp`, `TestRetryBudgetSurvivesRepeatedShortCrashes`.
14. **G14 Deadlines follow progress.** A start fails on its deadline only when its first prerequisite not ready made no progress since the deadline was armed; progress re-arms it. Oracle O13; propcheck `O13-deadline`; scenarios 1.2a, 3.5, 4.4, O13-task-exit, `TestTaskExitMovesDependentDeadline`.
15. **G15 A reload keeps the checks it does not affect.** A reload that changed nothing a start reads cancels neither its preflight nor its plan. Oracle O14; propcheck `O2-plan`; scenarios reload-unchanged, O14-reload-starts-task, `TestSelfCheckPlanStandsAcrossUnrelatedReload`, `TestAReloadOfACopysDigestSendsItsStartBack`.
16. **G16 The views tell the truth.** The views name exactly the configured servers and temporary copies; `Mode()` and every view's `Wanted` agree with the checkers' models. Oracle K5, V1, V2; propcheck `O3-mode-view`.
17. **G17 Crash round trip.** Cut between any two commands of a step and crash, and rebuild from the last committed save plus the groups that exist: one live group per server and per port (O15a), no group lost and none signalled while `Recorded` (O15b), every acknowledged Stop survives (O15c), no replacement launched before the old group is gone (O15d), no gated child released without a committed snapshot that holds it, and none running user code after an abort or the daemon's death (O15e). **Not yet enforced:** the explorer's round-trip property (8.1); today recovery is checked by fixed scripts (`TestRecover`, `recovery_test.go`).
18. **G18 No user code runs before its group is recorded.** **Not yet enforced:** R-startgate and R-commit; the shell tests of 4.5 and O15e.
19. **G19 A deliberate stop keeps the service manager from starting servers.** With a stop marker a daemon the service manager starts exits before it reads or restores anything (S22). Checked by the daemon tests of R-recovering.
20. **G20 A run the daemon cannot tie to a server is never signalled.** A run whose `spec.json` cannot be read is never proven, so nothing signals it; stop-all and `portside doctor` list it with its processes (known limit L35). A run with a readable spec that no current record claims is a dropped record of its own and is stopped once proven (R2). Checked by `TestStopAllFailsAnUnknownRunOnlyAtItsDeadline` and `TestDoctorListsUnreadableRuns`.

## 8. The checkers: scope and known limits

### 8.1 The loop's driver (`loop/check`)

The driver checks the loop (section 11) and shares no code with it but the types of its protocol. A fake world holds the run directories (staged, published, removed; the daemon's lock; the shim and its child; `end.json` with code, stop record and `uptimeMs`; `settled`; F2; the last executed signal), the connections with their frames in order, the state file, the hooks fired and the configuration. Its executor answers the outstanding effects in any order across targets, delivers frames per connection in order, fires timers at any time, fails stage, rename, save (before or after its rename) and settled writes, reports readiness checks (ready or lost) of running children, sends Start (also until ready and by schedule), Stop, Dismiss, Restart (one or two targets), watch restart, memory stop, PortFree, Reload (among four configurations: the base, a changed launch digest, a server and a prerequisite removed, the copy's origin removed), AddCopy, Shutdown and Close requests, and crashes the daemon or reboots the computer: each outstanding effect ran or not, the daemon's locks and connections close, and a new daemon sweeps, reads the directories and the state file and starts from them.

Invariants, from the requests and the world's facts only (`invariants_test.go`): I1 one running child per server and per port; I2 a Stop answered OK only with no child of its name running and the state file not wanting it; I3 every waiter answered at most once, and all of a closed daemon's; I4 a run staged only for a server the state file wants (a copy by its own entry); I5 every state file counts per server the crashed runs its ledger lists (between those of the record's generation and those of every record of the name); I6 every settled run that ran (a reboot's excepted) in the ledger on disk; I7 `on_crash` at most once per run and only for a crash, a memory stop or the give-up of a server that always restarts; I8 no signal written while the user's last accepted request for its server is a Start (a stop-all, and a run a restart, a reload, a watch restart or a memory stop asked about, excepted); I9 nothing staged, published or launched after Close; I10 no lock released while an effect uses it; I11 a closed daemon holds no lock and no socket; I12 at most one frame write per connection and one save outstanding; I13 after a crash at most five automatic restarts in a row without a request of the user's (a run over a minute starts a new round); I14 a Start answered OK only while a connection of a published run of its server last read its child running (a task: its last run exited 0), and one until ready only while a run of it was last reported ready; I15 a shim never executes a rung of the ladder at or below one it executed; I16 a Stop asked while a child of its name ran, a Shutdown and a Close answered by their deadlines on the world's clock; I17 `on_recover` only for a run a check reported ready, once; I18 a run staged only once each prerequisite is ready (a task's last run exited 0, for an automatic restart only a direct one's; a server's run of the current record last reported ready); I19 no target of a Restart staged while a run any target had at the Restart still runs; I20 a run staged only for a record the loop holds, with its current port; I21 no state file wants the temporary copy; I22 the copy staged only under the boot of its last start request. At the quiet end of a walk that did not shut down (the world reports every running child ready first): L1 every ended run settled and removed, L2 every waiter answered, L3 no child running for a server whose last request is a Stop answered OK, L4 no child of this daemon running a definition that changed or left.

Scope: five servers (one restarting on failure, one not, one sharing the first one's port, one that always restarts and needs the second and a task, the task) and a temporary copy of the first. The fast search (`TestSearch`, in `make test`) runs 60,000 seeded walks of up to 300 actions, 12 requests and 3 crashes or restarts, and half of them end with a shutdown and Close; `LOOP_CHECK=deep` runs a million walks of 500 actions. `TestWitness` holds the scripted traces of the step 3 review's findings H1 to H5, of the startup rule, of the retry budget across a detach and of `on_crash`; `TestReview` the traces of the loop's first review; `TestRules` single rules of the stop ladder; `TestBehaviour` one script per rule taken over from the old core (restart, readiness, dependencies, reload, copies), among them the old core's scenarios of request ordering, dependency progress, reload blockers and copy dismissal. `TestMutants` (`LOOP_MUTANTS=1`) plants one defect per structural rule and per taken-over rule through a build overlay and requires the search or a script to report it and the rule's witness to fail, except the mutants listed in `allowedSurvivors` with their reason, which must survive; `TestMutantsApply` keeps every mutant plantable and every listed survivor a real mutant.

Known limits: the executor may also fire a timer early, and carries out an effect either with its result at once or with the result kept back and delivered later; time passes on a fake clock, and a due timer is delivered before any other input. The shim neither crashes nor loses its connection on its own (`dropConn` in scripts only); spec files are always readable; a reboot ends every shim and child and changes the boot id. A run found by the inventory is taken to run its record's current definition, so L4 leaves out children of earlier daemons. I18 reads readiness as the loop was told it, not whether the child still listens.

### 8.2 Checks deleted with the old checkers

The explorer (`lifecycle/explore`) and the property checker (`lifecycle/propcheck`) of the PTY core were deleted with the change to the loop. The oracle checks (`O...`, `K...`, `V...`) and the property names that sections 3 to 7 still cite name checks that no longer run; until the loop is wired those rules are covered by `lifecycle`'s `step_test.go` and `parity_test.go` and the supervisor's model tests, and for the loop by the driver's invariants and `TestBehaviour` above.

### 8.3 What the checkers leave out

The shell and the real operating system: the census, the exit wait, start-time checks, file writes and the timing of probes are covered by `internal/supervisor`'s tests and the model tests `TestModelLifecycle`, `TestModelDependencies` and `TestModelChain`, which run the shell against a fake system.

### 8.4 Linux census

One `/proc` scan is not a snapshot: a listed member can start a child and exit before its entry is read, and the child, started after the listing, is not in it. A group therefore counts as empty only when two scans in a row, the second listed after the first ended, find no member. A group whose members keep doing this in both scans still reads as empty, and the extra scan runs under the supervisor's mutex. This limit is kept (D49); cgroups v2 (`cgroup.procs`, `cgroup.kill`) is the later fix. These rules have not been run on a real Linux kernel.

## 9. Named exceptions

- **E1 Start returns before its outcome.** `Start` returns nil as soon as its step leaves the server with a start that waits: when the server has `depends_on`, when its start follows a run that is still ending (`StartFollows`), or when it joined a start under way (contract decision 10.4.1, P9, S6). `OutcomeWithdrawn` and `OutcomeRemoved` are nil too (P15). The outcome reaches the user through the server's state: it shows `starting` with the note `waiting for a, b` (or `waiting for the previous process to exit`), then `running`, or `crashed` with a note such as `dependency db failed: exited with code 1` and its `on_crash` hook; `ensure`, `up --wait`, `restart --wait` and `ensure_server` ask for a start until ready in the same request, which waits for the run it admitted and reports that run's first failure with its last log lines. One deadline, taken when the request arrives, bounds the whole of it: for `ensure` and `ensure_server` also the checkout's resolution and the state reads around the start. A bulk request that waits answers each target found ready with its view, which `up --wait` and `restart --wait` print without another request. A plain `Start` or `Restart` whose spawned run ends before its running is proven fails naming that run (`Outcome.Run`), so its error carries that run's last lines and never an earlier attempt's (built; checked by the loop scripts `start: a run that ends before running is proven ...` and `restart: a fresh run that ends before running is proven ...`, the mutant `answers: a start's first failure does not name the run that failed it`, and `TestFailedStartShowsOnlyItsOwnRun`).
- **E2 A Stop during the shutdown (accepted in `ModeDraining`) waits for the final save at most the longest stop plus 10 s**, then answers from its run (`stopLeft`): `NotStopped` while a run of its name is there, `OK` once the final save kept it, else the save's failure (S14).
- **E3 A Stop of a server whose only group belongs to a dropped namesake that is not stuck** does not wait for that group (**to build:** it still waits for its snapshot, R-stop-durable); the reload that dropped that record ends its group.
- **E4 A schedule's start of an active server** logs the skip and answers `OK` without starting anything.
- **E5 A restart that names a server twice** gives the second the first's result.

## 10. Decisions and older references

### 10.1 Decisions

| Id | Decision | Where |
|---|---|---|
| D1 | A group given up on and then no longer unkillable stays until its next real signal; a later Stop ends it again | R-again, O6c |
| D2 | `CmdSave` goes right before a step's first immediate command | R-frame |
| D3 | `beginStop` does nothing for a group already gone | R-beginstop |
| D4 | The explorer also sends a Stop with an earlier run's id and has the fault crash loop; a task's code-0 exit is ordinary | 8.1 |
| D5 | Nothing is signalled after the final save | R-exit, R-drop, 6.3 |
| D6 | Retired with the handoff |  |
| D7 | Superseded by D21: no pgid is reused before its reap | |
| D8 | A gate is kept only while its probe can still decide | R-gate |
| D9 | O2w is judged when the prerequisite is asked | O2w |
| D10 | A Stop of a finished task does not withdraw its done run | 1.1, O2d |
| D11 | Superseded by D37 | |
| D12 | A record a reload adds is a new server: budgets and final stops are per record | R-reload, O4, O12 |
| D13 | A Stop of a record whose leader exited settles it `Stopped` | R-stop-final |
| D14 | A watch restart is a start request for its chain | R-watch, O2w, O4 |
| D15 | A start of a restart's member joins the restart's barrier (`Op.Members`) | R-create |
| D16 | A reload counts as a request for the chain names of each start whose reads it changed | R-reload-back, O4 |
| D17 | A record a reload adds waits for the runs of every dropped record of the names it drops | R-reload step 2 (extended by D52) |
| D18 | A restart's barrier holds every run that blocks a member | R-restart |
| D19 | Superseded by D39 | |
| D20 | Reverted: O4 reads the model's barrier, never the views | |
| D21 | A dead leader anchors its group until the rest is gone: `EvLeaderEnded`, `CmdReap`, `EvReaped` (C2) | S1, R-exit, R-gone, R-reaped, O7e, K6 |
| D22 | A step's immediate commands come last (N6) | R-frame |
| D23 | Saved entries carry the record's id and run (C1, N5) | 5.1, R-seal |
| D24 | A stop before a start's request does not fail it: `StopSeq` (P1) | R-need |
| D25 | A failed Dismiss gives the copy its name back (P2) | R-stuck |
| D26 | Retired with the handoff |  |
| D27 | Retired with the handoff |  |
| D28 | Retired with the handoff |  |
| D29 | Superseded by D36's L1 refusal | |
| D30 | A restart's members without prerequisites launch in its order (`Behind`); a restart join clears that place (P9) | R-barrier, R-restart-join |
| D31 | Saves report back (`EvSaved`); a failed write is written again; recovery always writes (P7) | R-save, O8e |
| D32 | R-request answers `OK` for a task only when it is done since the request (N4) | R-request step 3 |
| D33 | An automatic restart needs only its direct tasks done (P8) | walk |
| D34 | A copy's absent prerequisites are skipped only when its origin dropped them too (P6, L3) | chain |
| D35 | Smaller refinements: P10 note from `Reason`; P11 `Done`; P12; P15; P16; N1; N2 | 3.2, R-end, R-restart, R-stop |
| D36 | A reload's start ignores `enabled` | R-reload step 6 |
| D37 | Stop wins over earlier requests (`AskedAt`); only a Stop, a memory stop and the shutdown set `StopSeq` | R-need, R-ask, R-restart |
| D38 | A task's code-0 exit is progress | R-exit, O13 |
| D39 | A task's latest run decides (P11) | 1.1 |
| D40 | A reload sends a start back only if it changed what the start reads (`Digest` with the global launch settings; copies through `CopyDigests`) | R-reload-back, O14 |
| D41 | One owner of every process group, with typed identity evidence (`Anchored`, `Recorded`) | 4.1 to 4.4 |
| D42 | Start gate: no user code before the group is saved | R-startgate |
| D43 | `state.json` records the boot id; groups of another boot are dropped | R-boot |
| D44 | Acknowledged saves and monotonic commits | R-save-ack, R-commit |
| D45 | Replaced: there is no recovery mode; a stop during the start reaches the daemon once it serves | R-recovering, R-recover-refuse |
| D46 | An explicit Start that joins raises the stop-finality mark; every accepted Stop is final for earlier starts, also of a server already down | R-join-mark, R-stop-final |
| D47 | A launch plan carries its configuration generation and is re-validated at the spawn | R-plan-gen |
| D48 | Read errors are reported; writes `fsync` the file and its directory | R-read, R-durable |
| D49 | Linux keeps the double `/proc` census; processes that leave their group are outside every guarantee | 4.8, 8.4 |
| D50 | No per-server helper process now; it is the next step under stated conditions | 4.8 |
| D51 | This document is the single contract; every id cited in code is in it | |
| D52 | A record added by any later reload waits for every dropped record's group still present | R-after-all |
| D53 | A positive probe counts only in the step that consumes it, for the runs it names, posted by the shell right after its last check | R-probe-age, S21 |
| D54 | Recovery reconciles by group: every saved group gets a record (dropped when no configured record matches), saved `After` edges or, without them, every recovered dropped group; evidence converts by the table of 4.9 | R-reconcile |
| D55 | Every accepted Stop is answered only once a committed snapshot holds it; in the shutdown that snapshot is the final save | R-stop-durable |
| D56 | `StopSeq` and an attempt's `AskedAt` are saved; a restored attempt keeps its mark | R-persist-order |
| D57 | A non-zero port is reserved in the core from the spawn until its group is gone; a copy's moved port and digest are published together | R-port, R-reload step 3 |
| D58 | One strictly increasing revision numbers every write; acknowledgements are decided by the first answer at or above their revision | R-commit, R-startgate |
| D59 | Replaced: the stop marker is read once, before the rebuild | R-recovering, S22 |
| D60 | A Stop fails a start only through its mark, also for a task prerequisite; a draining task serves a request only with code 0 | R-need, R-request step 3 |
| D61 | A probe older than `ProbeMaxAge` at delivery is stale; targets are probed concurrently | R-probe-age, S21 |
| D62 | Replaced (4.11): an unreadable state file holds no start | R-read |
| D63 | Saves between the capture and the final save are composed as the final save | R-capture-saved |
| D64 | Retired with the handoff |  |
| P1 | A start of a dependent whose prerequisite stops queues the prerequisite's start after its stop | R-need (D24) |
| P2 | A failed Dismiss keeps the copy addressable | R-stuck (D25), S16 |
| P3 | Retired with the handoff |  |
| P4 | Retired with the handoff |  |
| P5 | Retired with the handoff |  |
| P6 | A copy ignores an edge to a name absent from the configuration, with a log line | D34, S17 |
| P7 | Saves report back and are retried; recovery always writes | D31 |
| P8 | Automatic retries need only direct tasks | D33 |
| P9 | Start's acknowledgement timing; a bulk restart launches independent targets in order | D30, E1 |
| P10 | Readiness diagnostics and the run's own `ready_log` pattern | R-ready, S7 |
| P11 | Task done requires the current run's exit 0 | 1.1, D39, R-recover |
| P12 | A shutdown during a memory stop joins it | R-shutdown |
| P13 | Public retry fields as before; the core's budget rule | S11, R-backoff-budget |
| P14 | Schedule: the core's skip (Stop wins); watch: a queued restart yields to a newer Start | R-start, S12 |
| P15 | A start withdrawn by a reload settles nil | R-end, S13 |
| P16 | Dependency log tails, the bounded final-save wait, the port-busy outcome | R-end, S13, S14, E2 |
| C1 | A reload during the shutdown does not drop a surviving group from the final save | R-seal (D23) |
| C2 | The leader stays unreaped as the group's anchor until the rest of it is gone | D21 |
| C3 | Retired with the handoff |  |
| C4 | Same as P16 | |
| L1 | Retired with the handoff |  |
| L2 | A rename does not spawn beside the old name's surviving group | R-reload step 2, G1 |
| L3 | A copy's start does not skip a renamed prerequisite silently | D34 |
| L4 | A schedule against a Stop: the Stop wins | P14 |
| N1 | Replaced: a restart of a server another restart holds is busy | R-merge |
| N2 | A Stop of a pending restart settles the server `Stopped` | R-withdraw |
| N3 | Retired with the handoff |  |
| N4 | A task that failed since the request runs again | D32 |
| N5 | Final save entries by record id | D23 |
| N6 | Immediate commands last | D22 |

### 10.2 Older references

Comments may cite the earlier contract by section, amendment or accepted change. They map so:

| Earlier reference | Now |
|---|---|
| Section 1 (words), 1.1, 1.2 | Section 1, 1.1, 1.2 (R-need) |
| Section 2 (shell protocol) | Section 2 |
| Section 3 (transition rules), 3.1 to 3.6 | Sections 3 and 6 |
| Section 4 (fake kernel), 4.1 to 4.5 | 8.1 and `explore/kernel_test.go` |
| Section 5 (oracle) | Section 7 and `explore/oracle_checks_test.go` |
| Section 6 (explorer bound), 6.1 to 6.4 | 8.1 and `explore/doc.go` |
| Section 7 (scenarios) | `explore/scenarios_test.go` |
| Section 8 (mutations) | `explore/doc.go`, `explore/mutate.sh` |
| Section 9 (shell mapping) | 2.5, section 9 and [code map](code-map.md) |
| Section 10.4.1 | E1 |
| Amendment 0 (also cited as amendment 6) | D36: a reload's start ignores `enabled` |
| Amendment 1 | Retired with the handoff (L1) |
| Amendment 2 | D37 |
| Amendment 3 | D38 |
| Amendment 4 | D39 (P11) |
| Amendment 5 | D40 |
| Accepted change 1 | A reload applies in one step (R-reload) |
| Accepted change 2 | A reload sends starts back to their checks (R-reload-back, refined by D40) |
| Accepted change 3 | Requests join a start or restart under way (R-join, R-restart-join, D15) |
| Accepted change 4 | One deadline per attempt, re-armed on progress (R-deadline-arm) |
| Accepted change 5 | A restart counts task runs from the end of its stops (R-barrier) |
| Accepted change 6 | The whole chain is probed before the spawn (R-launchgate, R-askgate) |
| Accepted change 7 | Retired with the handoff |
| Accepted change 8 | A stuck member of a bulk restart fails its own start and holds no barrier (R-stuck, R-barrier) |

## 11. The loop: one owner of the shim-era lifecycle

The loop (`internal/supervisor/loop`) is built, checked and wired into the supervisor. One goroutine (`host.go`) owns one `State` and call `Step` for every input; public methods post a request and wait for its reply with an absolute deadline. Its structure replaces rules of sections 2, 5 and 6 for shim runs:

- **One owner.** The servers' intent and history, the run view (`runview.Daemon`), the exit ledger, the waiters, the saves and the shutdown are fields of one `State`; the run view's reports are handled inside the same `Step`, and no other lock guards any of them.
- **Fire and answer.** `Step` returns effects (run view effects, signal writes, connection closes, discards, retirements, saves, timers); a stateless executor carries out each and posts exactly one result carrying its id. `Step` reads no clock: the executor delivers a timer that is due before any other input, so a deadline is applied before anything it would have forbidden. Every precondition is checked in the step that emits the effect: d2's rename only while admission is open, the run view has not cut the run, and the record is wanted (not removed, not stopping, not restarting) and Close was not asked; a rename answered for a run the loop no longer wants is retired instead, and the run view is never told it was published, so it is never launched; a signal's write only while the stop generation that asked for it stands, before its deadline and before the seal (otherwise the request is withdrawn from the run view and never written). An emitted effect counts as possibly executed; its result is applied or dropped by the loop. A result is applied only while its id is outstanding and it is the kind of answer that effect expects (`answer.go`), for the same run and, for a probe or a dial, the same attempt; any other result leaves the effect outstanding. A frame carries only a connection's frames and end, for the run that holds that connection, and a child's exit. The executor registers a staged directory or a connection only for a result the loop accepted (`Out.Accepted`).
- **No queues.** At most one frame write per connection and one save are outstanding; the next is decided from the state when the previous result arrives.
- **Saves.** Each image is composed from the state when its save is emitted: `Wanted`, per server `Status`, `Note`, `Retries`, `Crashes` and `RestartPending`, and the exit ledger `Applied` (sorted, never pruned), so a ledger key and its history and retry decision are always in one file. A save answered without error is the committed record; ledger keys up to its revision are certified, and each run whose key is certified gets `ExitApplied`. After a failed write nothing is durable until a later write succeeds. The final save is the same pipeline with a flag.
- **End of a run.** The first `RunEnded` of a run applies its exit once (history, retry decision with the uptime from `end.json`, status) and adds its key; a later one waits while the key is unsaved and is replayed at once, with no hook, once it is certified, also by the next daemon. Run ids are `<epoch>-<n>`.
- **Spawn hold.** A run holds its server's name in the loop from its spawn until the run view's publication answer; a Stop cancels it but never drops it, and a published run that is no longer wanted is stopped once held. A server spawns only while no run of its name is left; when the run holding the name is released, the next run of it takes the name, and a run of the server held while the name's run is not live takes it.
- **Stop ladder.** Each Stop of a run is a generation with one absolute deadline, also while the run is spawning or ended (its deadline then only answers); a rung completes only with the run view's `Signalled` for it, a delivered one arms its wait once, and repeated `Held` reports change nothing. Its deadline answers the Stop with the run's real state (a run the run view classified ended counts as ended) and keeps the reservation. A generation's first rung is chosen only on a proven session, after the shim's `LastKind`, the highest rung it confirmed and the highest rung this daemon wrote, except a SIGKILL that was written and never confirmed: that one is asked again, with its number when the same signal is wanted again, so the shim executes it once.
- **Shutdown.** Starts are answered busy, and with stop-all every live run is stopped. One absolute deadline (the stop-all's own when it gives one, `Shutdown.Within`; else the longest stop plus 15 s) seals it early; otherwise it seals once no spawn job, unsettled end, live run or stop is left (with stop-all a live run keeps it open even after its stop expired, since it may stop later or prove its session again). The final save goes out when no save is in flight; every waiter is answered once from its own run when it answers or at the deadline, whichever comes first (the Shutdown then gets `SaveFailed`, and the save drains on its own): a Stop whose run is still there `NotStopped`, a start whose spawn never answered `Unresolved`.
- **Launch reservation.** A run's reservation runs from its staging to its release by the run view (`launch.go`). A staged directory cut before its rename is discarded, and the run view is told of the cut only once the discard answered; a published directory the loop no longer wants is retired (renamed out of the inventory, the shims directory synced) and released only once the retirement answered. A failed retirement is shown on the record and tried again after 1 s, 2 s and 4 s; after that the run is released and the next daemon settles the directory as a run that never ran. A run the run view proves held after its stop was answered, or with no stop standing while it must stop, is stopped by a ladder of its own; a run proven again after its stop expired keeps no signal until a new Stop asks for one.
- **Record identity.** The loop mints one record id (`r<n>`) per record lifetime: a configured server from its definition's first load until it is removed, a temporary copy from its creation. A name reused after a removal is a new record. The id is durable before the record's run spawns (the intent gate), is stamped on the run's spec, and is read back by the inventory. With a valid image an inventory run attaches to the record its spec names; a run that names no current record stays a dropped record and never takes a namesake's name. A request names the record it was decided for, read from the views published when the request is made, and the loop checks it in one place (`answer.go`): a user request for another record is refused with "server replaced", a background action (schedule, watch restart, memory stop) is dropped with a log line. A Stop that names a removed record still holding a run stops that run; a Stop that names no record is refused as unknown. An inventory entry whose spec cannot be read gets a dropped record with a fresh id that no configured record has; it is never proven, so it is never signalled, and it is released when its run ends.
- **Close.** Nothing new starts; the loop closes the connections it holds (a connection whose run is gone is closed when its dial answers), discards or retires the directories its reservations hold, each only after its effect answered (a retirement waiting out its backoff is not tried again: the next daemon settles its directory), and answers every waiter left once the outstanding effects answered or at 10 s. After 10 s it keeps taking results and handing back what they return; it is closed only once nothing is outstanding.
- **Startup.** `New` takes the state file and the inventory read under `daemon.lock`; the inventory enters the run view before admission opens and before the restore decides. A run a reboot ended (`Rebooted`) is no failure: history, the retry budget and the intent stay, and the restore setting decides as at the start.
- **Records.** A record is a configured server, a temporary copy of one, or a dropped record kept until its runs are released; each run belongs to the record that spawned or found it, so a dropped namesake's run and its successor never mix. A Stop waits for every run of its name.
- **Starts.** Sections 1.1, 1.2 and R-request, R-advance and R-deadline carry over as code: a request joins the start under way or creates one (a live run that no Stop or restart has taken charge of serves it; a Stop waiting is superseded). The generic guard (section 7, `transition` in `guard.go`) answers `Busy` to a Start or Restart of a server that is stopping, restarting or being renamed, to a Restart of one that is starting or waiting to restart, and to every request but a Stop during the shutdown, before any intent or waiter changes; a dependent whose prerequisite is in such a transition ends `Busy` with the prerequisite named. An attempt is `Explicit` when a user's Start or Restart asked for it (it stays so when such a request joins a background start); one rule at the one place a prerequisite is started for a dependent (`askRefusal`) refuses to start a prerequisite the user stopped for a start that is not explicit (a watch, reload, rename, restore, schedule or automatic restart): the dependent's start ends `Refused`, stopped, its intent ended, with `dependency <name> did not become ready: <name>: stopped` as its note and answer (known limit L34). A watch restart and a rename check the same rule first, so a skipped watch restart leaves the run alone (with a log line) and the rename's caller gets the reason; a reload applies every definition before it restarts any changed run, so each start reads the new chain; a Restart keeps the ladder and starts a fresh run once the run is released, and a later Stop cancels that start; a start spawns once every run of its name and of its barrier is released, its intent is durable, each prerequisite is ready (`need` over `chain`) and no wanted live run of another server holds its port (else it fails `PortBusy`, status `blocked`, until `PortFree`). It asks a prerequisite that is down for a start, fails with the prerequisite's text when one failed or was stopped after its request, and fails after 3 min waiting for one prerequisite. A failed start ends the intent and is reported (`StartFailed`) for `on_crash`. A wanted server with no run, no start and no restart due gets a start (`resume`), also at the start of the daemon. A schedule's start skips an active server; `Stop{Run}` answers `RunChanged` once that run is no longer the live one. A Stop is answered once its run is released and the image that keeps it stopped is written, or with `SaveFailed` when that write failed.
- **Restarts.** After an end the policy (`on_failure` for a crash, `always` also for exit 0) arms the backoff of the round (1 s doubling to 30 s, five restarts, a run over a minute starts a new round); its end becomes an automatic start, which waits through any state of its prerequisites and needs only its direct tasks. A crash fires `on_crash` only when no restart is due. `Restart` stops every target's run keeping the intent, and every target's start waits for all of their runs (one barrier); a watch restart restarts one enabled server's run; a memory stop ends the intent with its note and fires `on_crash`.
- **Readiness.** The executor's checks (`Readiness`) of the server's current held run feed `ReadyMatched`: the run view records F2 and fires `on_recover` once, and `Held` latches the run's readiness. A run serves its dependents and its `UntilReady` waiters only while a check of this daemon found it ready and none found it lost since (F2 alone says it was ready once); a failed check counts as a loss also while the run stops or its session is re-proven, and a failed check before readiness is the note.
- **Reload and copies.** A reload drops the records no longer configured (a start under way ends `Removed`, a live run stops), adds new names, and restarts a run whose port or launch digest changed while its server stays wanted; anything else keeps its run, intent and start. A temporary copy has its own record and intent, is saved in `Copies` (never in `Wanted`) with the boot id, comes back only under the same boot (or, without its intent, when the inventory found a run of it), goes with its origin and with `Stop{Dismiss}`. The file read at the start is the committed record until the first save, which goes out whenever the state differs from it.

## 12. Documented promises and their tests

Each promise the user documentation makes about servers outliving the daemon, stop-all and uninstall is pinned by a named test. Cases the cut turned into known limits (`docs/known-limits.md`) are not promises and have no row.

| Promise (where) | Tests |
|---|---|
| Servers keep running through a daemon restart or update, and the new daemon takes them over with the same processes and no signal (README "Updating", [How it works](how-it-works.md#upgrades), `linux-server.md`, `tui.md`, `cli.md` `daemon restart`) | `TestDaemonRestartOntoASecondBuildKeepsServers`, `TestDaemonStopDetachesAndTheNextDaemonAdopts` (`internal/daemon`) |
| Servers keep running when the daemon crashes; the next daemon takes over every run it can tie to its server, and no output line is lost (How it works, README "Survives crashes") | `TestDaemonKill9KeepsTheServerAndEveryLine`, `TestDaemonKilledInAStartAtD1ToD4`, `TestServerExitWhileNoDaemonRunsIsSettledOnce` |
| `daemon stop` says how many servers keep running (How it works) | `TestDaemonStopDetachesAndTheNextDaemonAdopts` |
| `daemon stop --all` stops every server, with or without a running daemon (`cli.md`) | `TestStopAllEndsEveryRunOnlineAndOffline`, `TestStopAllRacingStarts` |
| A stop-all that cannot end a server fails, names what is left with its processes and keeps its run directory (How it works, R-stop-all) | `TestStopAllFailsAtItsDeadlineNamingWhatRemains`, `TestStopAllPrintsItsVerdictUnderTheLock` (`internal/cli`) |
| A Stop answers only once the server is saved as stopped, so a daemon crash after it does not bring the server back; one whose save failed says so (How it works, `state.json`) | `TestStopSurvivesADaemonCrash`, `TestStopDuringShutdownIsNotRestored` (`internal/server`), `TestUnreadableStateIsNotReplacedWhenItsCopyCannotBeKept` (`internal/supervisor`), `TestStopNotSavedIsAWarning` (`internal/cli`) |
| `service uninstall` stops every server and removes the run directories, keeping the lock file; with a server left it lists it and keeps the state; a service manager that keeps the service fails it (How it works, `cli.md`, README "Uninstalling") | `TestUninstallRemovesTheRunsAndKeepsTheLockFile`, `TestUninstallWithASurvivorKeepsTheState` (`internal/cli`), `TestUninstallReportsAServiceManagerFailure` (`internal/service`) |
