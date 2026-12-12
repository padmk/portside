// Package check drives the loop (internal/supervisor/loop) against a fake
// world of run directories, shims, connections and a state file, and
// checks it against invariants written from the requests and the world's
// facts, never from the loop's own state. Its tests are the whole
// package:
//
//   - TestSearch runs seeded random walks: an executor that answers the
//     outstanding effects in any order across targets (the result at once
//     or kept back and delivered later), delivers frames per connection in
//     order, fires timers early or when due on a fake clock (a due timer
//     before any other input), reports readiness checks, sends requests
//     (starts, stops, restarts, reloads, copies), crashes the daemon (each
//     outstanding effect executed or not) or reboots the computer, then
//     rebuilds it from the state file and the directories. The fast
//     default runs in make check; LOOP_CHECK=deep runs longer, and
//     LOOP_CHECK_SEED replays one walk with its trace.
//
//   - TestWitness, TestReview, TestRules and TestBehaviour hold scripted
//     traces: the findings H1 to H5, the startup rule, the retry budget
//     and on_crash, the first review's findings, single rules of the stop
//     ladder, and one script per rule taken over from the old core.
//     TestAcceptance holds the acceptance rule in a bulk Start and a
//     Restart: a dependent is answered Accepted in the step that took it,
//     a server with no prerequisites only at its session, and a refusal
//     decided in that step is the one answer. TestAnswers holds the answer contract: results of the wrong kind,
//     run or attempt are ignored, and resources returned after a drop or
//     Close are disposed of. TestLaunch holds the launch reservation's
//     scripts: a fork proven after its stop was answered, a publication
//     answer after a removal or Close, the discard and retirement of a cut
//     directory, and a Stop after an answered one. TestIdentity holds the
//     record identity scripts: a name reused after a removal, the
//     adoption of runs with and without a state file, requests decided for
//     a removed record, and an unreadable inventory entry. TestGuard holds
//     the generic guard's table: in each transition, and while the daemon
//     shuts down, a start, bulk start, restart, copy or schedule is
//     answered busy with nothing changed, answered OK, or joins the start
//     under way. TestStopWins holds that a Stop in each transition is never
//     answered busy and nothing starts again without a new request.
//
//   - TestMutants plants each defect through a build overlay and requires
//     the search or a script to find it. It runs only with
//     LOOP_MUTANTS=1:
//
//     LOOP_MUTANTS=1 go test -run 'TestMutants$' -v -timeout 60m ./internal/supervisor/loop/check/
package check
