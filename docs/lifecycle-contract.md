# Lifecycle contract

This is the specification of Portside's lifecycle as it is built: the pure loop that owns every lifecycle decision (`internal/supervisor/loop`, `State.Step(Envelope) Out`), the host goroutine and executor that carry out its effects (`internal/supervisor/host`), the pure run view of run directories (`internal/supervisor/runview`), the daemon's side of the run files and the shim protocol (`internal/supervisor/shimclient`), and the per-run shim (`internal/shim`, pure core in `internal/shim/core`). The supervisor (`internal/supervisor`) composes them for the API. Where the code and this text disagree, one of them has a defect.

Rule ids (`R-...`, `R1`, `R2`, `R5`), guarantee ids (`G...`), named exceptions (`E...`) and decision ids (`D...`) are stable: code and tests cite them. The run directory facts (`F0` to `F4`), the classify rows (`C1` to `C6`), the spawn steps (`d0` to `d4`) and the settlement steps (`T1` to `T4`) are defined in section 4; the driver's invariants (`I...`, `L...` of 8.1) and the shim explorer's properties (`P1` to `P4`, 8.2) in section 8. Known limits (`L` with a number above 4, as cited outside section 8) are in [known limits](known-limits.md).

| Section | Content |
|---|---|
| 1 | Words and definitions |
| 2 | The pieces and their protocol: inputs, effects, order within a step |
| 3 | Transition rules: requests, starts, runs and their end |
| 4 | Runs: ownership, run directory facts, classify, signals, ports |
| 5 | Persistence |
| 6 | Startup, shutdown, stop-all and the stop marker |
| 7 | Guarantees and what enforces each |
| 8 | The checkers: scope and known limits |
| 9 | Named exceptions |
| 10 | Decisions |
| 11 | The loop: one owner of the shim-era lifecycle |
| 12 | Documented promises and their tests |

## 1. Words and definitions

The types are in `loop/state.go` and `loop/types.go`.

- **Record** (`Server`): a configured server, a temporary copy of one (`Origin` set), or a dropped record (`Dropped`) that a reload or a dismiss removed and that is kept only until no run of it is left (`forget`). Each record lifetime has one id, `r<n>` (`RecordID`, minted by `mintRecord`); a name reused after a removal is a new record.
- **Run** (`Run`): the loop's record of one run directory, from its spawn or its introduction by the inventory until the run view releases it. Run ids are `<epoch>-<n>`. A run belongs to one record for life (`Run.sv`, `Run.Record`), also once that record is dropped. Its phase is `Spawning` (the spawn job has not answered), `Live` (published, held or recorded), `Ended` (the run view offered its end; its ledger key waits to be certified) or `Applied` (`ExitApplied` went out; it waits for its release).
- **current(name)**: the record the name resolves to, never a dropped one. A name without one is *unknown*.
- **Seq**: the loop's logical clock (`State.seq`, `next()`), for request and end times (`Req`, `Asked`, `Settled`, `Exit`, `Done`, `Fail`, `Stopped`). Seqs are compared for order only.
- **wanted**: `Server.Wanted`, the user's intent. A start sets it, a Stop clears it, an end with no restart due clears it.
- **live(S)**: S's run exists and is not `Applied`. **active(S)**: live, or a start under way (`S.Start`).
- **serves(S)**: S's run is `Spawning` or `Live` and no Stop or restart has taken charge of it: it serves a start request.
- **chain(S)**: the names S depends on, also through them, in the order a start asks for them: depth-first post-order over `DependsOn` in written order, each name once, S excluded (`chain`). For a temporary copy, **skipped(S)** leaves out the frozen prerequisites no record has, but only when its origin's current `DependsOn` names nothing the copy lacks (the origin dropped them too); otherwise an absent name stays and fails the start.
- **blockers(S)**: every run of S's name, its own and a dropped namesake's (`blockers`). **portRun(S)**: a run of another record on S's non-zero port. It **yields** when its record does not want it or it stops or ended; a wanted live run keeps the port.
- **transition(S)** (`loop/guard.go`): `inRestart` (a run of S stops for a start that follows, or S's start waits behind a restart barrier), `inRename` (a run of a record a reload replaced, listed in `S.After`, is still spawning or live), `inBackoff` (an automatic restart is due), `inStop` (not wanted, and a run of its name under a Stop is still spawning or live, or a Stop's answer is pending), `inStart` (a start under way, or its run is spawning or starting), else `steady`.
- **running(r)**: `Live`, held, and the shim's last status says `running`. **serves-ready(r)** (`serves` in `ready.go`): readiness latched (`F2`), a check of this daemon found it ready, and none found it lost since.

### 1.1 The state of a task for a request (taskState)

`taskState(E, since)` (`attempt.go`) is `Done`, `Pending` or `Failed`, the first rule that matches:

1. `since != 0`, `E.Done > since`, `E.Done == E.Exit`, `E.Fail < E.Done` and not active: `Done` (the run that exited 0 after the request is the latest one, no start failed after it and nothing newer runs).
2. Active, or wanted with its run applied and no restart due (its start follows the release): `Pending`.
3. With `fresh := since == 0 || E.Settled > since`: `fresh` and the latest settlement was a success: `Done`; `fresh`, `Crashed` and a restart due: `Pending`; `fresh` and not `Stopped`: `Failed`.
4. A restart due: `Pending`. Otherwise `Failed`.

### 1.2 What a start needs of a prerequisite (R-need)

`need(n, A)` (`attempt.go`) for a chain name `n` and the start `A` is `Ready`, `Wait`, `Ask` or `Fail(msg)`. `A.Req` is when the start was requested (task freshness and "went down after the request"); `A.Asked` is when the user asked (a Stop after it is final for this start). `auto` is an automatic restart. `stoppedBefore` holds when, not `auto`, the prerequisite's last Stop came before `A.Asked`.

- No record: `Fail("dependency n failed: unknown server")`.
- A task (by its current run's definition while that run is live): `taskState` with `since = A.Req` (0 when `auto`): `Done` is `Ready`, `Pending` is `Wait`. Else `auto` waits; a stopped task stopped before the request is asked again; one that settled after the request, or was stopped after `A.Asked`, fails with its failure, note or status; otherwise it is asked (every explicit start runs a task again).
- A server with a start under way, a run that ended and is not applied, or a start that follows its release: `Wait`.
- A live run: under a Stop and `stoppedBefore`: `Ask`; under a Stop, not ready, or not yet checked: `Wait`; not lost and running: `Ready`; not lost (its session is re-proven or its end is on the way): `Wait`; lost: `auto` waits, else `Fail("dependency n did not become ready: n: <lost>")`.
- Down: `auto` waits; stopped before the request: `Ask`; settled after the request with a failed start, a note, or a Stop after `A.Asked`: `Fail` with that text; else `Ask`.

**walk(S, A)** evaluates `need` over `chain(S)` in order and stops at the first name that is not `Ready`. An automatic restart skips a task of its chain that is not one of S's direct prerequisites.

### 1.3 Views

`State.Views()` lists every record in view order (configured servers in file order, each followed by its temporary copies by name, then dropped records in the order they were dropped; `reorder`). The supervisor builds the API's `api.View` from them and from its own records (`internal/supervisor/view.go`); `api.View`'s rule methods (`internal/api/view.go`) derive the display status and the allowed actions once for every client.

## 2. The pieces and their protocol

### 2.1 One owner, one step per input

One goroutine (`host/host.go`) owns the loop's `State` and calls `Step` for every input: a request posted by a public method, or the result of an effect. `Step` reads no clock (the host stamps each input's time in the `Envelope`), starts nothing and touches nothing of the operating system. It returns `Out`: the effects to carry out and the replies to send. The executor (`host/exec.go`) carries out each effect and posts exactly one result carrying the effect's id; a timer that is due is delivered before any other input. Public methods post a request and wait for its reply with an absolute deadline (`host/requests.go`). The host publishes a snapshot (`host/snapshot.go`) after each step; the supervisor reads only snapshots.

### 2.2 Inputs

Requests (`loop/types.go`): `Start` (with `UntilReady` and a `Trigger`: start, restore, schedule, watch or automatic), `StartTogether` (several targets, one request time), `Stop` (`Run`, `Dismiss`), `Restart`, `WatchRestart`, `OverMemory`, `PortFree`, `Reload` (with `Rename` and the copies' digests), `ReadStatus`, `AddCopy`, `Shutdown` (`All`, `Within`), `Close`, `Abandon`, `Readiness`, and the shell's durable facts `HookCrashed`, `HookProblem`, `HookRecovered`, `SetSchedule`, `ScheduleRan`. Every request that names a server also names the record it was decided for (section 11, record identity).

Results: `RunResult` (a run view effect, a signal write, a connection close or a discard), `Saved`, `Retired`, `Fired`, and `Frame` (a frame or the end of a connection, for the run that holds that connection, or a child's exit). A result is applied only while its effect is outstanding and it is the answer that effect expects (`answer.go`); any other result leaves the effect outstanding.

### 2.3 Effects

`RunEffect` (the run view's `StageDir`, `Publish`, `Launch`, `ProbeRun`, `Dial`, `ReadLog`, `CreateSettled`, `FireEffects`, `Remove`, `CreateReady`, `FireRecover`), `Stage`, `WriteSignal`, `CloseConn`, `Discard`, `Retire`, `Save` (`Final` marks the last), `Arm` (a timer), `Log`, `StartFailed`. Every precondition of an effect is checked in the step that emits it; an emitted effect counts as possibly executed. At most one frame write per connection and one save are outstanding.

### 2.4 Order within a step

`Step` applies the input's rule, then `settle` (`step.go`) repeats until nothing changes: feed the queued run view events (`drain`), move every start on (`advance`, R-advance) and emit the frame writes that are due. Then, in this order: answer the starts of an unresolved spawn, forget dropped records no run or caller holds, seal a shutdown that has nothing left (`sealCheck`), answer from the committed record (`answer`), emit the next save (`saves`) and finish a Close. Where a rule walks records it walks view order, and runs in id order; nothing depends on map order.

### 2.5 What the executor and the shell guarantee

- **The executor decides nothing.** It carries out effects and reports results; only `Step` changes lifecycle state. `TestOnlyTheExecutorWritesState` pins that only the executor's save writes `state.json`.
- **Readiness checks** (`internal/supervisor/readiness.go`): for a held run of a server that is not a task, every 400 ms until ready, then every second; each check is posted as `Readiness`, also an unchanged one. A reason is given only once the run has been starting for 10 s. A `ready_log` pattern must match within its timeout, counted from the start.
- **Hooks and schedules** run in the supervisor (`hooks.go`, `schedule.go`); what they leave durable goes back to the loop as an input keyed by record, and the loop saves it.

## 3. Transition rules

### 3.1 Requests

**R-request.** `request(S, req, trigger)` (`attempt.go`) is the one way to ask for a start. It supersedes S's waiting Stops, resets the retry budget, sets `Wanted`, and: joins a start under way (an automatic one becomes the request's, from its time), or does nothing when S's run serves the request, or creates a start (`Attempt{Trigger, Req, Asked}`), dropping a restart due. Its callers check the guard first.

**Start** (`core.go`). A request decided for another record is refused `Replaced` (a schedule's is dropped with a log line); an unknown name is `Unknown`. A schedule's start of an active server, or one in a transition, is answered `OK` and starts nothing (E4). Otherwise the guard (section 7) answers `Busy` while the daemon shuts down or the server stops, restarts or is renamed. Then `request` at a fresh time (`StartTogether` gives every target one time), and a join raises the start's `Asked` to the new request's time and makes it explicit for a user's request. A waiter waits for the spawned run's session (`StartWaiters`) or, with `UntilReady`, for the readiness of the run its request admitted (`ReadyWaiters`).

**Stop** (`core.go`). A Stop names its record and applies only to it, also a dropped one that still holds a run; one that names no record is `Unknown`. After the seal or during Close it is `Busy`. With `Run`, it is `RunChanged` once that run is no longer the live one. Otherwise: the intent ends, a restart due goes, the start under way is answered `Withdrawn`, `Stopped` takes a fresh time, a server with no run is settled `Stopped`, and the run stops (`stopRun`), a restart's stop becoming this Stop; with no run of its own, the dropped namesakes' runs it waits for are stopped under its deadline. With `Dismiss` a copy goes once no run of it is left. The Stop is answered once every run of its name is released and the committed record lacks the server, or `SaveFailed` when that write failed with nothing newer in flight, or `NotStopped` at its deadline (`stopExpired`).

**R-restart** (`restart.go`). While the daemon shuts down every target is `Busy`; a target in any transition, or whose chain has a prerequisite that is stopping or being renamed, is `Busy` before anything changes. Each other target keeps its intent, its runs are stopped with `Restart` set, and its start (explicit) waits behind one barrier that holds every run of every target until each is released. A ready waiter binds to the fresh run.

**R-watch.** A watch restart applies only to an enabled, wanted server's current run, held and not stopping, with no start under way. A restart whose start `askRefusal` would refuse is skipped with a log line before any signal.

**R-memory.** A memory stop of a held run that no Stop holds ends the intent with its note, answers the starts with it, takes a Stop time and begins the ladder; the end is `Crashed` with the note and fires `on_crash`.

**PortFree.** A server `Blocked` that is not active becomes `Stopped`.

**R-reload** (`reload.go`). Refused while the daemon shuts down. In one step: records whose server left the configuration, and copies whose origin left (or whose name became configured), are dropped (`drop`: a start under way ends `Removed`, a restart due goes, a run stops); a new name gets a new record whose `After` lists every run of a dropped record (D52); existing records take their new definition (a restart due goes when the policy is now `no`); copies take their new digest; every run started from another launch definition is restarted while its server stays wanted (`restale`); records are reordered. A rename starts the new name when the old record was configured and wanted, unless it was in a transition (the reply carries "busy, try again in a moment") or `askRefusal` refuses it (the reason becomes the note and the reply's error).

**R-temp.** `AddCopy` (`reload.go`) adds a copy of a configured server with its own record; `Busy` while shutting down, `Unknown` for an unknown or copied origin, `Refused` when the name exists.

### 3.2 Starts

**R-advance** (`advance`). Only while serving and admitting. First every wanted record with no run, no start and no restart due gets a start (`resume`: an automatic one when a restart was due; a saved intent only when the daemon restores, R5). Then each start, in view order: it holds while its barrier, its `After` or its blockers hold runs; it walks its chain; when all is ready it fails `PortBusy` (status `Blocked`) when a run of another record holds its port and does not yield, holds while it yields, holds until its intent is durable (5.3), and then spawns (`spawn`, d0). `Fail` ends it `Failed` naming the prerequisite; `Wait` arms its deadline; `Ask` asks the prerequisite through `askRefusal`: busy when that prerequisite stops or is renamed, `Refused` with `dependency n did not become ready: n: stopped` when it is stopped and no user asked for this start (known limit L34), else `request` with the dependent's `Asked` and explicitness.

**R-deadline.** A start waits `DependencyWait` (3 min) for one prerequisite; the wait restarts when the prerequisite it waits for changes. At the deadline it fails with `dependency N did not become ready: N: not ready after 3m0s: <why>`.

**End of a start** (`endAttempt`). A failure sets status and note, ends the intent, takes a `Fail` time and emits `StartFailed` (for `on_crash`); a refusal or busy answer sets status and note and ends the intent. Every waiter of the start is answered.

### 3.3 Runs and their end

**Spawn.** A spawned run is `Spawning` and holds its record's name from the spawn until the run view's publication answer. A `Held` report makes it `Live`; a spawn job that fails answers the starts (`spawnFailed`) with the stage's own text or `PortBusy` from the executor's port check.

**R-ready** (`ready.go`). A check of the server's current held run that finds it ready clears the loss and the note and, the first time, records `F2` (`ReadyMatched`), which fires `on_recover` once. A check that fails after readiness sets the loss (also while the run stops or is re-proven); one that fails before readiness sets the note.

**Stop ladder** (`beginStop`, `nextRung`, `signalled`). Each Stop of a run is a generation with one absolute deadline: grace plus `TermWait` (3 s) plus `KillWait` (5 s) plus a margin. Rungs are `SIGINT`, `SIGTERM`, `SIGKILL`, each after the previous one's wait; a rung is asked only on a proven session and only after the shim's `LastKind`, the highest confirmed rung and the highest written one (a written `SIGKILL` never confirmed is asked again). The deadline answers the Stop with the run's real state; nothing is sent after it until a new Stop.

**R-drained** (`ended`, `applyExit` in `restart.go`). The first `RunEnded` of a run applies its exit once, with its ledger key: a run that never ran is applied at once; a reboot's end keeps history, budget and intent (status `Stopped`, note); any other end counts a crash when it was not stopped and its code is unknown or not 0. For the record's own run: a stop with a memory note is `Crashed` with the note; a stop is `Stopped`; a task's success is `Exited` (`done`) and answers its starts; else `Exited` on its own or `Crashed` with the code. A start asked while the run ended follows it. Otherwise a restart is due when the server is wanted and the policy asks for it (`on_failure` for a crash, `always` also for exit 0), else the intent ends; `on_crash` fires only for a crash with no restart due. A start whose run ended before its running was proven fails at once naming that run (`answerFirstFailure`). A later `RunEnded` waits while the key is unsaved and is replayed once it is certified (5.2).

**R-backoff-budget** (`backoff`). A run longer than `LongRun` (1 min) starts a new round. After `MaxRetries` (5) the note gets `; gave up after 5 restarts`. Else the delay is `RestartDelay << Retries` (1 s doubling) up to `MaxBackoff` (30 s). When the backoff fires the restart becomes an automatic start once the run is released (`resume`).

## 4. Runs: ownership, evidence and signals

### 4.1 One owner per run (D41)

Every server process runs under a shim (`internal/shim`), one per run, in its own run directory under `shims/`. The shim owns the kernel's process group: it alone signals it, takes its census and reaps its leader (`shim/shim.go`, group loop). The daemon never signals a server's group; it asks the shim over the run's socket. `state.json` names no run and no process group, so ownership comes only from the run directories, never from a saved record.

### 4.2 Run directory facts

A run directory (`shim/files.go`, `shimclient/facts.go`) holds `lock`, `spec.json` (the run's description: id, record, server, port, boot id, launcher, argv, environment) and `sock`, and these facts, each created once:

| Fact | File | Meaning |
|---|---|---|
| F0 | the published directory `shims/<id>` | renamed from `shims/.new-<id>` and the directory synced (`Publish`) |
| F1 | `child.json` | the shim's child: pid, start stamp, pgid; written before the gate opens |
| F2 | `ready` | the run became ready once; its creator fires `on_recover` |
| F3 | `end.json` | the leader's end (code or signal, uptime, whether a stop request was executed), written once the group is empty and the log closed |
| F4 | `settled` | the daemon applied the end; the run is released and removed |

The spawn job (`runview`, executed by `host/exec.go`): **d0** the loop's spawn reserves the name and port; **d1** stages `shims/.new-<id>` with its lock and `spec.json`; **d2** publishes it (F0) only while the run view admits it; **d3** forks the shim; **d4** dials it until a session is proven. **Settlement** of an ended run: **T1** reads the log's end; **T2** offers the end to the loop, which applies it and answers `ExitApplied` once the ledger key is certified; **T3** creates F4; **T4** carries out the end's effects (`on_crash`), only by the process that created F4.

**Start gate.** The shim starts the server through the daemon's own executable in gate mode (`shim-gate`, `shim/gate.go`): it reads one byte from descriptor 3 and execs the command in place (same pid, group and start stamp). End of file exits 125 and runs nothing; a failed exec exits 127. The shim writes F1 before it opens the gate, so no user code runs before its group is recorded.

### 4.3 Classify (C1 to C6)

`runview.Classify` (`runview/classify.go`) decides a run directory's state from what it reads. Only the lock holder's session can prove a run held; only positive evidence read with the lock free ends it; every read error keeps it recorded.

| Row | Reads | Verdict |
|---|---|---|
| C6 | the lock state or a file cannot be read | `Recorded`, unreadable |
| C5 | lock held: hello answered by this run, of another protocol level, or silent | `Held`; `Recorded` (version); `Recorded` (silent) |
| C1 | lock free, no F1 | ended, never ran |
| C2 | lock free, F3 | ended with its code (and whether a stop was executed) |
| C3 | lock free, F1 without F3, boot ids differ (or unreadable) | ended by a reboot (`Recorded` when a boot id cannot be read) |
| C4 | lock free, F1 without F3, same boot: the group's membership (the scope cgroup on Linux, else the leader's start stamp and a census) | none: ended, lost; members alive: `Recorded` (survivors); unknown: `Recorded` (unreadable) |

F4 present with the lock free is settled. A `Held` run carries the shim's last status (`core.Status`: phase, pgid, exit, members, last signal and its kind).

### 4.4 The inventory (R1, R2, R5)

At the daemon's start, under `daemon.lock` and before the daemon chooses any port, `supervisor.ReadInventory` sweeps the shims directory and lists every run directory; the loop's `New` takes the state file and the inventory, and the inventory enters the run view before admission opens. A run attaches to the record its spec names (by record id and name); one that names no current record becomes a dropped record of its own, and one whose spec cannot be read gets a fresh record id no configured record has.

- **R1.** A `Held` run of a wanted record is attached as that record's run. No signal.
- **R2.** A `Held` run its record does not want, or of a dropped record, is stopped through the ladder from the shim's `LastKind`.
- **R5.** A wanted record with no run gets a start when `restore` allows (a saved intent ends otherwise), also again when its last run is released while it is still wanted (`resume`).
- A `Recorded` run blocks its name and port; it is never signalled; it is classified again until it is held, ended or released. A run whose spec cannot be read is never proven, so it is never signalled; stop-all and `portside doctor` list it (known limit L35).

### 4.5 Signals

The loop asks for a signal (`runview.Signal`) only for a `Live` run on a proven session, within a standing stop generation, before its deadline and before the seal (`nextRung`, `authorized` in `step.go`). The run view numbers each request and writes it on the proven connection only; a request sent on a session that ended before its ack is sent again with the same number unless the next status shows it executed, and a withdrawn request's number is reused for the same signal, so the shim executes each once (`runview/daemon.go`). The shim answers `delivered`, `empty`, `refused` or `failed` (`shim/core`), signals only its own child's group, and records the last kind it executed (`LastKind`), so a new daemon continues the ladder where the last one left it. The kill action's held processes (`internal/holder`) signal single processes of a port holder after their own identity check; that is no lifecycle signal.

### 4.6 Launch reservation

A run's reservation (`loop/launch.go`) holds its directory from the staging to its release: `staging`, `publishing`, `forking`, `proving`, `proven`, `reaping`, and the cuts `cancelling` (a staged directory is discarded) and `retiring` with `backoff` (a published directory the loop no longer wants is renamed out of the inventory, tried again after 1 s, 2 s and 4 s). The run view hears of a cut only after the discard or the retirement answered.

### 4.7 Ports

A non-zero port is held by every run launched on it until its release (`portRun`). A start fails `PortBusy` (status `Blocked`, until `PortFree`) when a wanted live run of another record holds its port, and waits while that run goes away. The executor's staging also checks the port at the operating system, for processes the daemon does not own, and reports a busy port as `PortBusy`.

### 4.8 What processes may do

- A process that leaves its group (`setsid`, `setpgid`) is outside every guarantee unless the run uses the Linux scope cgroup launcher, whose census and kill cover the cgroup (D49).
- Observed on macOS (Darwin 27.2.0, arm64): after `kill -9` of the terminal's holder, a default process group dies from the hangup; only a group that ignores `SIGHUP` survives. The probe's record is `internal/procgroup/testdata/osprobe-darwin-arm64.txt`.

## 5. Persistence

### 5.1 What a save contains

`state.json` (`internal/supervisor/state.go`, format 3) holds the loop's image and nothing else (`loop.Image`, composed by `image` in `loop/save.go`): `Wanted` (configured record ids), per record its id, name, status, note, retries, crashes, restart pending, task success, last exit, hook state, schedule, end times and trigger; the exit ledger `Applied` (sorted, never pruned); `NextRecord`; the temporary copies with their definitions and intent; the boot id. A file of any other format is unreadable; there is no decoder for older ones.

### 5.2 The save pipeline (R-save)

One save is in flight at a time (`saves`). A save goes out when the image differs from the last one emitted, or after a failed write once its retry wait passed (1 s doubling to 30 s). Each save carries a revision; a save answered without error is the committed record. Ledger keys up to its revision are certified, and each ended run whose key is certified gets `ExitApplied` (`certify`). The final save is the same pipeline with `Final`.

### 5.3 Answers from the committed record

`durable(S, want)` holds when the last write did not fail and the committed image and every save in flight agree that S is wanted (`want`) or not. A start spawns only once its intent is durable. A Start is answered `OK` once its run holds a proven session, is running and the intent is durable. A Stop is answered once every run of its name is released and the server is durable not wanted, or `SaveFailed` (`stopped, but the daemon could not save that it should stay stopped: <err>`) when the last write failed with nothing in flight. After a failed write nothing is durable until a later write succeeds.

### 5.4 Durable writes and read errors

A write is a fresh temporary file in the state directory, written, synced, renamed over `state.json`, and the directory synced (`paths.WriteDurable`); only then is `Saved` answered without error. A missing `state.json` means nothing was saved: every run the inventory proves is a dropped record and is stopped (known limit L10). A file that cannot be read or parsed, or is of another format, is logged and reported (`Supervisor.UnreadableState`), kept as `state.json.unreadable`, and nothing is restored from it; if that copy cannot be written, `state.json` is not replaced during this daemon's life and every save fails with the reason. Checked by `TestUnreadableStateIsKeptAndNotRestored`.

## 6. Startup, shutdown, stop-all and the stop marker

### 6.1 Startup and the stop marker (R-recovering)

`daemon.Run` takes `daemon.lock`, then reads the stop marker (`internal/stopmark`) once: any marker ends a start the service manager made before anything is read or restored. Then it reads the inventory (a daemon whose `shims/` cannot be listed starts nothing and chooses no port, known limit L47), and `Open` builds the loop from the state file and the inventory and serves at once. `restore = false` only means that R5 starts nothing; it stops nothing.

The marker records the last deliberate stop: `detach` (`daemon stop`, the shutdown route writes it before it answers; it never replaces `all`) or `all` (`daemon stop --all`, durable before the stop goes on). An explicit start removes it (`stopmark.ClearForStart`: `daemon start`, `daemon restart`, a command that starts the daemon it needs), except an `all` while another process holds `daemon.lock`, which it reports as a stop-all under way; a refused `daemon stop` removes only a `detach` (known limit L42). A marker that exists but cannot be read counts as a detach. A stop asked while the daemon starts reaches it once it serves (known limit L40). Checked by `TestUnlistableShimsStartNothing`, `TestImplicitStartKeepsAStopAllUnderWay`, `TestShutdownRouteRecordsTheStopBeforeItAnswers` and `TestRestartClearsADetachBeforeTheService`.

### 6.2 Shutdown

`Shutdown` (`loop/shutdown.go`) closes admission in its step: starts not yet spawned are answered `Busy` (the intent stays for the next daemon), a restart due is left to the next daemon, and with `All` every live run is stopped. One absolute deadline bounds it: the stop-all's own (`Within`) when given, else the longest stop under way plus a margin. It seals once no spawn is unanswered, no end unsettled and no stop under way (with `All`, also no live run); after the seal nothing is signalled, and the final save goes out when no save is in flight. Every waiter is answered once, from its own run, when the final save answers or at the deadline: a Stop whose run is still there `NotStopped`, a start whose spawn never answered `Unresolved`.

**Detach** (`Shutdown{All: false}`) is the daemon's normal end: `daemon stop`, `daemon restart`, `SIGTERM` and the app's update path. It signals no run; the next daemon adopts the live runs (R1).

**Close** (`loop/shutdown.go`) follows: nothing new starts, the loop closes its connections and discards or retires the directories its reservations hold, and answers every waiter left once the outstanding effects answered or at 10 s.

### 6.3 Stop-all (R-stop-all)

`daemon stop --all` and `service uninstall` run one stop-all (`cli/daemoncmds.go`, `host.StopAll` in `internal/supervisor/host/stopall.go`, through `supervisor.StopAllIn`). The command writes the `all` marker, arms one absolute deadline, and asks a running daemon to stop; that daemon detaches. Once no daemon holds `daemon.lock` the command takes it, sweeps the shims directory and builds a loop over the inventory that restores nothing; its first step is `Shutdown{All, Within}`, so admission closes before any run could be created. Every run that proves its session is stopped through the ladder from the rung its shim executed last; a `Recorded` run is classified again until the deadline; a run whose spec cannot be read is never signalled. The verdict is `loop.State.Left`: every run the loop still holds. Success when it is empty; failure only at the deadline, listing each run left with its server, run id, reason, live processes and command (`host.Survivor`). The final save's error is reported beside a success, not as a failure. The command prints its verdict while it still holds `daemon.lock`. Uninstall removes the run directories only after a success, under the lock, and never removes `daemon.lock` itself. The cask's zap signals nothing: it waits for `daemon.lock` through `lockf` and fails closed while `shims/` cannot be listed or holds a run directory.

## 7. Guarantees

Four cases are always fixed, however rare (the rest of this section and [known limits](known-limits.md) work within them):

1. A signal to a process Portside did not start (wrong or reused PID).
2. An orphaned server that neither a later command nor a daemon restart can find and stop.
3. Permanent corruption of `state.json` or other stored state.
4. A daemon crash (panic, deadlock) in ordinary use.

**Generic guard** (`loop/guard.go`, `transition`). A Start or Restart of a server that is stopping, restarting or being renamed, a Restart of one that is starting or waiting to restart, and every request but a Stop during the shutdown are answered `Busy` ("busy, try again in a moment") at once and change nothing: HTTP 409 with `code: "busy"` and `retryable: true`, MCP code `BUSY`. A Stop is never refused before the daemon seals its shutdown, and it pre-empts every transition, restart backoff included. A Start of a server that is starting joins that start, and one during restart backoff starts at once. A run that ended by itself makes a start wait for its release instead. Reloads from the file watcher are never refused. Checked by `loop/check/guard_test.go` (`TestGuard`, `TestStopWins`) and `server/busy_test.go`.

| Id | Guarantee | Enforced by | Checked by |
|---|---|---|---|
| G1 | One running child per server and per port | `blockers`, `After` (D52), `portRun`, the spawn hold | I1, I20, I23 (8.1) |
| G2 | A run is staged only once each prerequisite is ready (a task's last run exited 0; for an automatic restart only a direct one's) | `walk`, `need`, R-deadline | I18, I24 |
| G3 | A prerequisite the user stopped is started again only for a user's request | `askRefusal` | the `TestBehaviour` dependency scripts and their mutants |
| G4 | Nothing is staged while the daemon shuts down or after Close, nor a restart's target while a run the Restart saw still runs | admission, the barrier | I9, I19 |
| G5 | A Stop pre-empts and stays final for every earlier start | `Asked`, `Stopped`, the guard | I2, I27, `TestStopWins` |
| G6 | Every caller gets one true answer: a Start `OK` only for a running child, a Stop `OK` only with no child of its name running and the state file not wanting it | `answer`, `resolve` | I2, I3, I14 |
| G7 | Nothing hangs: every waiter of a quiet daemon is answered, every Stop, Shutdown and Close by its deadline | absolute deadlines | I16, L2 |
| G8 | Signals reach only the run's own group, through its shim on a proven session, once per rung | 4.5 | I15, shim explorer P1 to P4 (8.2), `TestNoSignalAfterReap` |
| G9 | The saved state matches what happened: intent before a spawn, the ledger with the history it applied | 5.2, 5.3 | I4, I5, I6, I30 |
| G10 | Restarts are budgeted | R-backoff-budget | I13 |
| G11 | A run the daemon cannot tie to a server is never signalled | 4.3, 4.4 | `TestStopAllFailsAnUnknownRunOnlyAtItsDeadline`, `TestDoctorListsUnreadableRuns` |
| G12 | No user code runs before its group is recorded | the start gate (4.2) | `TestShimKilledBeforeReleaseRunsNothing`, `TestFailedChildWriteRunsNothing` |
| G13 | Crash round trip: a daemon crash between any two effects, then a new daemon from the files, keeps G1 to G12 | 4.4, 5 | the driver's crashes and reboots (8.1), the shim explorer's crashes (8.2) |
| G14 | A deliberate stop keeps the service manager from starting servers | 6.1 | the daemon tests of 6.1 |

## 8. The checkers: scope and known limits

### 8.1 The loop's driver (`loop/check`)

The driver checks the loop (section 11) and shares no code with it but the types of its protocol. A fake world holds the run directories (staged, published, removed; the daemon's lock; the shim and its child; `end.json` with code, stop record and `uptimeMs`; `settled`; F2; the last executed signal), the connections with their frames in order, the state file, the hooks fired and the configuration. Its executor answers the outstanding effects in any order across targets, delivers frames per connection in order, fires timers at any time, fails stage, rename, save (before or after its rename) and settled writes, reports readiness checks (ready or lost) of running children, sends Start (also until ready and by schedule), Stop, Dismiss, Restart (one or two targets), watch restart, memory stop, PortFree, Reload (among four configurations: the base, a changed launch digest, a server and a prerequisite removed, the copy's origin removed), AddCopy, Shutdown and Close requests, and crashes the daemon or reboots the computer: each outstanding effect ran or not, the daemon's locks and connections close, and a new daemon sweeps, reads the directories and the state file and starts from them.

Invariants, from the requests and the world's facts only (`invariants_test.go`, which lists I1 to I30 with their text): among them I1 one running child per server and per port; I2 a Stop answered OK only with no child of its name running and the state file not wanting it; I3 every waiter answered at most once, and all of a closed daemon's; I4 a run staged only for a server the state file wants; I5 and I6 the ledger and the crash counts on disk agree; I7 `on_crash` at most once per run; I8 no signal written while the user's last accepted request for its server is a Start (the listed exceptions aside); I9 nothing staged, published or launched after Close; I12 at most one frame write per connection and one save outstanding; I13 at most five automatic restarts in a row after a crash; I14 a Start answered OK only while its run's child runs; I15 a shim never executes a rung at or below one it executed; I16 Stops, Shutdowns and Closes answered by their deadlines; I18 a run staged only once each prerequisite is ready; I19 no Restart target staged while a run it saw still runs; I20 a run staged only for a record the loop holds, with its current port; I23 a record a reload added gets no run while a run of a record dropped before it still runs; I30 no run staged for a record before the state file saved that record. At the quiet end of a walk that did not shut down (the world reports every running child ready first): L1 every ended run settled and removed, L2 every waiter answered, L3 no child running for a server whose last request is a Stop answered OK, L4 no child of this daemon running a definition that changed or left.

Scope: five servers (one restarting on failure, one not, one sharing the first one's port, one that always restarts and needs the second and a task, the task) and a temporary copy of the first. The fast search (`TestSearch`, in `make test`) runs 60,000 seeded walks of up to 300 actions, 12 requests and 3 crashes or restarts, and half of them end with a shutdown and Close; `LOOP_CHECK=deep` runs a million walks of 500 actions. `TestWitness` holds scripted traces of earlier findings, of the startup rule, of the retry budget across a detach and of `on_crash`; `TestReview` the traces of the loop's first review; `TestRules` single rules of the stop ladder; `TestBehaviour` one script per rule (restart, readiness, dependencies, reload, copies). `TestMutants` (`LOOP_MUTANTS=1`) plants one defect per structural rule through a build overlay and requires the search or a script to report it and the rule's witness to fail, except the mutants listed in `allowedSurvivors` with their reason, which must survive; `TestMutantsApply` keeps every mutant plantable and every listed survivor a real mutant.

Known limits: the executor may also fire a timer early, and carries out an effect either with its result at once or with the result kept back and delivered later; time passes on a fake clock, and a due timer is delivered before any other input. The shim neither crashes nor loses its connection on its own (`dropConn` in scripts only); spec files are always readable; a reboot ends every shim and child and changes the boot id. A run found by the inventory is taken to run its record's current definition, so L4 leaves out children of earlier daemons. I18 reads readiness as the loop was told it, not whether the child still listens.

### 8.2 The shim explorer (`internal/shim/explore`)

`TestExplore` checks the shim's core and the run view together against a fake kernel (processes, groups, locks, run directories, connections, logs, the boot), exhaustively within a budget of requests, kernel events, faults and crashes; a fair fake lifecycle core plays the loop's side. Its checks are the ownership invariants and the run view's side of the protocol, with signals checked against a ledger kept apart from both cores; its progress properties at the end of a fair run are P1 (every run is held or recorded with a reason, and a `ready_log` matches its output), P2 (every run without a shim or members is settled and released), P3 (the stop-all CLI prints its verdict and no shim is left after it) and P4 (no staging directory after a daemon start). `TestMutants` (`SHIM_MUTANTS=1`) plants defects the search must find. See `explore/doc.go`.

### 8.3 What the checkers leave out

The real operating system: the census, the exit wait, start stamps, the PTY, file writes and the timing of readiness checks are covered by the tests of `internal/shim`, `internal/supervisor/shimclient`, `internal/supervisor/host` and `internal/supervisor`, and end to end by `internal/daemon`'s tests.

### 8.4 Linux census

One `/proc` scan is not a snapshot: a listed member can start a child and exit before its entry is read. Without the scope cgroup a group therefore counts as empty only when two scans in a row, the second listed after the first ended, find no member (`internal/procgroup/process_linux.go`). A group whose members keep doing this in both scans still reads as empty (D49).

## 9. Named exceptions

- **E1 A plain Start answers at the run's session, not its readiness.** `Start` answers once its run holds a proven session and its intent is durable; with `depends_on` that is after every prerequisite was ready at the spawn. The outcome after that reaches the user through the server's state (`running`, or `crashed` with its note and `on_crash`). `ensure`, `up --wait`, `restart --wait` and `ensure_server` ask for a start until ready in the same request, which waits for the run it admitted and reports that run's first failure with its last log lines; one deadline, taken when the request arrives, bounds the whole of it. A plain `Start` or `Restart` whose spawned run ends before its running is proven fails naming that run (`Outcome.Run`), so its error carries that run's last lines and never an earlier attempt's (`TestFailedStartShowsOnlyItsOwnRun`). `Withdrawn` and `Removed` answer a start without an error.
- **E2 A Stop during the shutdown** waits at most for the shutdown's deadline, then answers from its run: `NotStopped` while a run of its name is there, `OK` once the final save kept it, else the save's failure.
- **E4 A schedule's start of an active server** answers `OK` without starting anything.
- **E5 A restart that names a server twice** gives the second the first's result.

## 10. Decisions

| Id | Decision | Where |
|---|---|---|
| D41 | One owner of every process group: the run's shim; the daemon holds runs, never groups | 4.1, 4.5 |
| D49 | Linux keeps the double `/proc` census without a scope cgroup; processes that leave their group are outside every guarantee | 4.8, 8.4 |
| D51 | This document is the single contract; every rule id cited in code is in it | |
| D52 | A record a reload adds waits for the runs of every dropped record still held, whatever its name, so a rename never runs both commands | R-reload, `Server.After` |

Ids that earlier versions of this document defined and that no code or test cites any more were removed with the rules they named.

## 11. The loop: one owner of the shim-era lifecycle

The loop (`internal/supervisor/loop`) is built, checked and wired into the supervisor. One goroutine (`host/host.go`) owns one `State` and call `Step` for every input; public methods post a request and wait for its reply with an absolute deadline. Its structure, which sections 2 to 6 describe rule by rule:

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
