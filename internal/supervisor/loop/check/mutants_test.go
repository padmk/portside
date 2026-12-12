package check

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// mutant is a planted defect that breaks one structural rule of the loop
// (loop-design rules 2 to 7) or one rule of the lifecycle: From, found
// once in File (relative to the module root), becomes To. The search and
// the scripts must report a violation starting with Want ("script" for a
// script's own check), and the script named Witness (its test path, with
// underscores for spaces) must fail.
type mutant struct {
	Name, File, From, To, Want, Witness string
}

// deepSeeds pins, per mutant, the deep-search walk that finds it when
// the fast budget does not: the child replays that walk alone.
var deepSeeds = map[string]string{}

// allowedSurvivors are the mutants TestMutants lets survive, by name, each
// with the reason no check finds it. A listed mutant that is found fails
// the run, so the list holds only current survivors.
var allowedSurvivors = map[string]string{}

var mutants = []mutant{
	{"acceptance: a start is accepted before its step decided it", loopFile("step.go"),
		"\ts.settle()\n\ts.acceptAdmitted()\n", "\ts.acceptAdmitted()\n\ts.settle()\n",
		"script", "TestAcceptance/restart:_a_refusal_decided_in_the_step_that_took_it_is_the_one_answer"},
	{"acceptance: a start its step answered is accepted too", loopFile("accept.go"),
		"\t\tif waits {\n", "\t\tif waits || true {\n",
		"I3", "TestAcceptance/start-together:_a_refusal_decided_in_the_step_that_took_it_is_the_one_answer"},
	{"acceptance: an accepted start is answered again at its session", loopFile("accept.go"),
		"\t\ta.sv.StartWaiters = slices.DeleteFunc(a.sv.StartWaiters, func(x WaiterID) bool { return x == a.w })\n", "",
		"I3", "TestAcceptance/start-together:_slow+app_answers_app_in_its_own_step_and_slow_at_its_session"},
	{"acceptance: a start that depends on nothing is accepted before its session", loopFile("accept.go"),
		"if user && len(sv.Def.DependsOn) > 0 {", "if user {",
		"I32", "TestAcceptance/restart:_app+slow_answers_app_in_its_own_step_and_slow_at_its_session"},
	{"offers: a Restart is offered while a prerequisite stops", loopFile("guard.go"),
		"sv.Status == Running && !s.restartBusy(sv)", "sv.Status == Running && s.transition(sv) == steady",
		"I31", "TestOffers/prerequisite_stopping"},
	{"offers: a Start is offered while the server stops", loopFile("guard.go"),
		"return !sv.Dropped && !s.startBusy(sv) && ", "return !sv.Dropped && ",
		"I31", "TestOffers/stopping"},
	{"offers: a run past its stop's deadline is offered no Stop", loopFile("guard.go"),
		"(r.Stop == nil || r.Stop.Expired || r.Restart)", "(r.Stop == nil || r.Restart)",
		"script", "TestOffers/stop_expired"},
	{"guard: a Restart is taken while a prerequisite stops", loopFile("restart.go"),
		"busy[i] = s.restartBusy(sv)", "busy[i] = s.transition(sv) != steady",
		"I31", "TestOffers/prerequisite_stopping"},
	{"guard: a Start of a stopping server is admitted", loopFile("guard.go"),
		"\tcase !sv.Wanted && sv.Start == nil && (slices.ContainsFunc(s.blockers(sv), func(x *Run) bool { return x.Stop != nil && !x.Restart && (x.Phase == Live || x.Phase == Spawning) }) || len(sv.StopWaiters) > 0):\n\t\treturn inStop\n", "",
		"script", "TestGuard/stopping/start"},
	{"guard: a Stop is refused while its server restarts", loopFile("core.go"),
		"\tcase s.sealedOrClosing():\n\t\t// Nothing can be signalled", "\tcase s.sealedOrClosing() || s.transition(sv) == inRestart:\n\t\t// Nothing can be signalled",
		"I31", "TestStopWins/restarting"},
	{"config: a failed read publishes its revision without its error", loopFile("reload.go"),
		"s.applied.Rev, s.applied.Err = e.Rev, e.Err\n", "s.applied.Rev = e.Rev\n",
		"script", "TestBehaviour/config:_a_read_that_fails_publishes_its_error_with_its_revision"},
	{"stop-all: the shutdown's own margin replaces its caller's deadline", loopFile("shutdown.go"),
		"if e.All && e.Within > 0 {", "if false {",
		"script", "TestBehaviour/stop-all:_its_caller's_deadline_answers_it,_with_the_run_it_could_not_end"},
	{"hooks: a crash does not count toward the record's streak", "internal/supervisor/loop/report.go",
		"\t\tsv.Hooks.Streak++\n", "",
		"script", "TestIdentity/hook_results_and_the_schedule_are_kept_across_a_restart_under_their_record"},
	{"times: a run's end time is not kept on its record", loopFile("restart.go"),
		"\ts.markSettled(sv, at)\n", "\ts.markSettled(sv, 0)\n",
		"script", "TestIdentity/an_end's_time_stays_with_its_record_across_a_restart"},
	{"times: a failed staging's end is not stamped with the host's time", loopFile("core.go"),
		"\t\ts.markSettled(sv, s.now)\n\t\tsv.Fail, sv.FailErr = sv.Settled, f.Text\n", "\t\ts.markSettled(sv, 0)\n\t\tsv.Fail, sv.FailErr = sv.Settled, f.Text\n",
		"script", "TestRules/a_staging_failure's_reason_is_the_start's_note_and_answer,_and_its_end_is_stamped_when_it_is_seen"},
	{"times: a run a reboot ended is not stamped with the time it was seen", loopFile("state.go"),
		"\treturn s.now\n", "\treturn 0\n",
		"script", "TestBehaviour/times:_a_run_that_a_reboot_ended_is_stamped_with_the_time_the_loop_saw_it"},
	{"times: a Stop that ends a server with no run is not stamped", loopFile("core.go"),
		"sv.Stopped, s.now\n", "sv.Stopped, 0\n",
		"script", "TestBehaviour/times:_a_Stop_that_ends_a_server_with_no_run_is_stamped_with_the_time_it_was_asked"},
	{"copies: a copy's definition is not kept across a restart", loopFile("state.go"),
		", opaque: c.Opaque})", "})",
		"script", "TestIdentity/a_copy's_definition_and_its_record_survive_a_restart"},
	{"exits: a run's exit is recorded on the namesake current by name", loopFile("core.go"),
		"\tr.sv.LastExit = exitFact(x.Exit)\n",
		"\tif cur := s.current(r.Server); cur != nil {\n\t\tcur.LastExit = exitFact(x.Exit)\n\t}\n",
		"script", "TestIdentity/an_exit_of_a_removed_record_stays_with_that_record_and_not_its_replacement"},
	{"shutdown: an expired stop lets an all-shutdown seal past a live run", loopFile("shutdown.go"),
		"\t\tcase r.Phase == Live && s.shut.All:\n", "\t\tcase false:\n",
		"script", "TestBehaviour/shutdown:_a_stop-all_stays_open_past_an_expired_stop"},
	{"dependencies: a delayed bulk target gets a fresh request time", loopFile("attempt.go"),
		"i, k, msg := s.walk(sv, chain, a)",
		"i, k, msg := s.walk(sv, chain, a)\n" +
			"if k == needReady && a.WaitsFor != \"\" {\n" +
			"if gate := s.current(a.WaitsFor); gate != nil && !s.prerequisiteTask(gate) {\n" +
			"a.Req = s.next()\n" +
			"i, k, msg = s.walk(sv, chain, a)\n" +
			"}\n}",
		"script", "TestBehaviour/dependencies:_a_bulk_start_shares_its_task"},
	{"rule 3: a second save while one is in flight", "internal/supervisor/loop/save.go",
		"if len(s.inflight()) > 0 ||", "if len(s.inflight()) > 1 ||",
		"I12", "TestWitness/H1"},
	{"rule 4: the final image drops the history its ledger keys carry", "internal/supervisor/loop/save.go",
		"\timg := s.image()\n",
		"\timg := s.image()\n\tif final {\n\t\tfor i := range img.Servers {\n\t\t\timg.Servers[i].Crashes, img.Servers[i].Retries, img.Servers[i].RestartPending = 0, 0, false\n\t\t}\n\t}\n",
		"I5", "TestWitness/H1"},
	{"rule 4: a save certifies keys it did not carry", "internal/supervisor/loop/save.go",
		"ok && r.Phase == Ended && rev <= s.save.committedRev {", "ok && r.Phase == Ended && rev >= 0 {",
		"I6", "TestWitness/H1"},
	{"rule 4: an exit is applied again by the next daemon", "internal/supervisor/loop/core.go",
		"if rev, ok := s.ledger[r.ID]; ok {", "if rev, ok := s.ledger[r.ID]; ok && rev != 0 {",
		"I5", "TestWitness/H1"},
	{"rule 5: the shutdown answers a Stop OK while its run runs", "internal/supervisor/loop/shutdown.go",
		"case len(s.blockers(sv)) > 0:", "case len(s.blockers(sv)) > 0 && sv.Wanted:",
		"I2", "TestWitness/H2"},
	{"rule 6: a Stop drops the run whose publication is in flight", loopFile("core.go"),
		"case Spawning:\n\t\ts.armStop(r)", "case Spawning:\n\t\ts.armStop(r)\n\t\tdelete(s.runs, r.ID)\n\t\tr.sv.Run = \"\"",
		"script", "TestLaunch/a_Stop_during_a_publication_retires_the_directory_and_releases_the_name"},
	{"rules 2 and 3: a signal is written without its fence", "internal/supervisor/loop/step.go",
		"if r == nil || !s.authorized(r, v.Sig.Sig) {", "if r == nil {",
		"H4", "TestWitness/H4"},
	{"rule 3: a second frame write on one connection", "internal/supervisor/loop/step.go",
		" || s.writing[p.Conn] != 0 {", " {",
		"I12", ""},
	{"rule 2: Publish goes out after Close", loopFile("launch.go"),
		"case s.launchWanted(r):\n\t\ts.emit(func(id EffectID) Effect { return Publish", "case s.launchWanted(r) || s.closing != nil:\n\t\ts.emit(func(id EffectID) Effect { return Publish",
		"I9", "TestWitness/H5"},
	{"review: the shutdown's deadline waits for the final save", "internal/supervisor/loop/step.go",
		"\t\tif s.shut != nil {\n\t\t\ts.resolve(false, ErrDeadlineNoSave)\n\t\t}\n", "",
		"script", "TestReview/the_shutdown's_deadline_answers_while_a_save_is_held"},
	{"review: Close answers a Stop OK while a dropped namesake runs", loopFile("shutdown.go"),
		"case len(s.blockers(sv)) > 0:", "case len(s.blockers(sv)[:0]) > 0:",
		"I2", "TestBehaviour/other:_Close_answers_a_Stop_from_every_run_of_its_name"},
	{"review: Close stops taking results at its wait", "internal/supervisor/loop/step.go",
		"\t\t\ts.answerClose(true)\n", "\t\t\ts.answerClose(true)\n\t\t\ts.closed = true\n",
		"I11", "TestReview/Close_keeps_its_effects'_resources_after_its_wait"},
	{"review: a dial whose run is gone stays open", "internal/supervisor/loop/step.go",
		"if s.closing != nil || s.rv.Run(ev.Run) == nil {", "if s.closing != nil {",
		"I11", "TestReview/a_dial_whose_run_is_gone_is_closed"},
	{"review: a reboot counts as a crash", "internal/supervisor/loop/core.go",
		"\tcase runview.Rebooted:\n\t\ts.rebooted(r)\n\t\treturn\n", "",
		"I5", "TestReview/a_reboot_keeps_the_intent_and_the_budget"},
	{"review: a held run of the server does not take its name", "internal/supervisor/loop/core.go",
		"cur == nil || cur.Phase != Live || !cur.Held {", "cur == nil {",
		"I8", "TestReview/a_release_hands_the_name_to_the_next_run_of_it"},
	{"review: a stop's first rung is chosen before the reproof", "internal/supervisor/loop/core.go",
		"v.Kind != runview.Watched || !v.Held() {", "v.Kind != runview.Watched {",
		"I15", ""},
	{"review: a start is answered for an exited child", "internal/supervisor/loop/save.go",
		"running(r) && r.Stop == nil &&", "r.Phase == Live && r.Held && r.Stop == nil &&",
		"I14", "TestReview/a_start_is_not_answered_for_a_child_that_exited"},
	{"review: the final save resets the retry count", "internal/supervisor/loop/save.go",
		"\timg := s.image()\n", "\timg := s.image()\n\tif final {\n\t\tfor i := range img.Servers {\n\t\t\timg.Servers[i].Retries = 0\n\t\t}\n\t}\n",
		"I13", "TestWitness/budget"},
	{"review: no on_crash for a crash with no restart", "internal/supervisor/loop/restart.go",
		"\t\tsv.Status = Crashed\n\t\tr.Crash = true\n", "\t\tsv.Status = Crashed\n\t\tr.Crash = false\n",
		"hooks", "TestWitness/hooks"},
	{"review: a new generation forgets the rung it wrote", "internal/supervisor/loop/core.go",
		"max(r.Snap.LastKind, r.Confirmed, min(r.Written, core.SigTerm))", "max(r.Snap.LastKind, r.Confirmed)",
		"I15", ""},
	{"launch: a SIGKILL handed out but never confirmed counts as done", "internal/supervisor/loop/core.go",
		"min(r.Written, core.SigTerm)", "r.Written",
		"script", "TestLaunch/a_fresh_Stop_sends_a_SIGKILL_the_shim_never_confirmed"},
	{"launch: a publication answered after a shutdown forks", loopFile("launch.go"),
		"case s.launchWanted(r):\n\t\ts.emit(func(id EffectID) Effect { return Fork", "case s.launchWanted(r) || s.shut != nil:\n\t\ts.emit(func(id EffectID) Effect { return Fork",
		"script", "TestLaunch/a_publication_answered_after_a_shutdown_never_forks"},
	{"review: a Stop of a starting run has no deadline", loopFile("core.go"),
		"case Spawning:\n\t\ts.armStop(r)", "case Spawning:",
		"I16", ""},
	{"review: an ended run's generation is replaced by the next Stop", "internal/supervisor/loop/core.go",
		"\t\t// its Stop if the release does not come first.\n\t\tr.Stop.Out = false\n", "\t\t// its Stop if the release does not come first.\n\t\tr.Stop.Out, r.Stop.Expired = false, true\n",
		"I16", ""},
	{"rule 7: admission opens before the inventory entered", "internal/supervisor/loop/state.go",
		"\ts.feed(runview.Inventoried{Found: found})\n",
		"\ts.feed(runview.Inventoried{})\n\ts.drain()\n\ts.settle()\n\ts.feed(runview.Inventoried{Found: found})\n",
		"I1", "TestWitness/startup"},
	{"start: a run that ends before running is proven waits through its restart round", loopFile("restart.go"),
		"\ts.answerFirstFailure(sv, r)\n", "",
		"script", "TestBehaviour/start:_a_run_that_ends_before_running_is_proven_fails_the_start_with_its_exit"},
	{"restart: always does not restart a clean exit", loopFile("restart.go"),
		"|| !crash && sv.Def.Restart == RestartAlways)", "|| false)",
		"script", "TestBehaviour/restart:_always_restarts_a_clean_exit"},
	{"restart: a restart has no barrier", loopFile("restart.go"),
		"\t\t\tsv.Start.Barrier = b\n", "",
		"I19", "TestBehaviour/restart:_a_restart_waits_for_every_target's_run"},
	{"restart: a watch restart reaches a disabled server", loopFile("restart.go"),
		"!sv.Def.Enabled || ", "",
		"I8", "TestBehaviour/restart:_a_watch_restart_leaves_a_disabled_server_alone"},
	{"restore: a disabled server is restored", loopFile("state.go"),
		"return s.cfg.Restore && sv.Def.Enabled", "return s.cfg.Restore",
		"I29", "TestBehaviour/restore:_a_reboot_brings_back_enabled_servers_only"},
	{"restore: a start asked of the daemon counts as saved", loopFile("attempt.go"),
		"sv.Retries, sv.auto, sv.dismiss, sv.saved = 0, false, false, false\n\tsv.Wanted = true", "sv.Retries, sv.auto, sv.dismiss = 0, false, false\n\tsv.Wanted = true",
		"script", "TestBehaviour/restore:_a_start_asked_while_a_rebooted_run_is_found_stands"},
	{"restore: a crash of an attached run waits for the restore", loopFile("restart.go"),
		"if r.seen && !ev.Stopped {", "if false {",
		"script", "TestBehaviour/restore:_a_crash_of_a_run_the_daemon_attached_restarts_by_its_policy"},
	{"other: a run's definition is shared with its reader", loopFile("state.go"),
		"\tc.Def = r.Def.clone()\n", "",
		"script", "TestBehaviour/other:_a_run's_definition_is_read_out_as_a_copy"},
	{"restart: a memory stop keeps the intent", loopFile("restart.go"),
		"sv.Note, sv.Wanted, sv.Restart = e.Note, false, nil", "sv.Note, sv.Restart = e.Note, nil",
		"script", "TestBehaviour/restart:_a_memory_stop_ends_the_intent_and_fires_on_crash"},
	{"restart: a memory stop fires no on_crash", loopFile("restart.go"),
		"\t\tsv.Status, sv.Note = Stopped, r.Memory\n\t\tr.Crash = true\n", "\t\tsv.Status, sv.Note = Stopped, r.Memory\n\t\tr.Crash = false\n",
		"script", "TestBehaviour/restart:_a_memory_stop_ends_the_intent_and_fires_on_crash"},
	{"answers: a start's first failure does not name the run that failed it", loopFile("restart.go"),
		"Outcome{Kind: Failed, Err: sv.Note, Run: r.ID}", "Outcome{Kind: Failed, Err: sv.Note}",
		"script", "TestBehaviour/start:_a_run_that_ends_before_running_is_proven_fails_the_start_with_its_exit"},
	{"readiness: a dependent starts before its prerequisite is ready", loopFile("attempt.go"),
		"case r.Stop != nil || !r.Ready || !r.checked && r.Lost == \"\":", "case r.Stop != nil:",
		"I18", ""},
	{"readiness: a dependent starts on readiness alone", loopFile("attempt.go"),
		"case r.Lost == \"\" && running(r):", "case r.Lost == \"\":",
		"I18", "TestBehaviour/dependencies:_a_prerequisite_whose_child_exited_admits_no_dependent"},
	{"readiness: a start until ready is answered at the session", loopFile("ready.go"),
		"case serves(r) && running(r) &&", "case running(r) &&",
		"I14", "TestBehaviour/readiness:_a_start_until_ready_waits_for_the_check"},
	{"readiness: a start until ready is bound to its server, not to its run", loopFile("ready.go"),
		"\tr := s.runs[w.Run]\n\tswitch {\n",
		"\tr := s.runs[sv.Run]\n\tif r == nil || r.Phase == Ended || r.Phase == Applied {\n\t\treturn Outcome{}, false\n\t}\n\tswitch {\n",
		"script", "TestBehaviour/readiness:_a_successor_run_never_serves_a_start_until_ready"},
	{"readiness: a failed check records readiness", loopFile("ready.go"),
		"\tcase !e.Ready:\n", "\tcase !e.Ready:\n\t\tif current {\n\t\t\ts.feed(runview.ReadyMatched{Lane: runview.Lane{Run: r.ID}})\n\t\t}\n",
		"I17", ""},
	{"readiness: a loss before the latch is forgotten", loopFile("ready.go"),
		"case !e.Ready && (r.Ready || r.matched):", "case !e.Ready && r.Ready:",
		"I14", ""},
	{"readiness: a loss while the session is re-proven is dropped", loopFile("ready.go"),
		"if r == nil || r.Phase != Live {", "if r == nil || r.Phase != Live || !r.Held {",
		"I14", "TestBehaviour/readiness:_a_loss_while_the_session_is_re-proven_counts"},
	{"readiness: F2 alone serves after a restart", loopFile("ready.go"),
		"return r.Ready && r.checked && r.Lost == \"\"", "return r.Ready && r.Lost == \"\"",
		"I14", "TestBehaviour/readiness:_a_start_until_ready_after_a_daemon_restart_waits_for_this_daemon's_check"},
	{"readiness: a lost prerequisite does not fail a start", loopFile("attempt.go"),
		"\t\treturn needFail, notReady + r.Lost\n", "\t\treturn needWait, \"\"\n",
		"script", "TestBehaviour/dependencies:_a_lost_prerequisite_fails_a_start"},
	{"dependencies: a running task counts as done", loopFile("attempt.go"),
		"\t\tcase taskPending:\n\t\t\treturn needWait, \"\"\n", "\t\tcase taskPending:\n\t\t\treturn needReady, \"\"\n",
		"I18", "TestBehaviour/dependencies:_a_task_that_failed_before_the_start_runs_again"},
	{"dependencies: a task's success counts after a failed start of it", loopFile("attempt.go"),
		"e.Done == e.Exit && e.Fail < e.Done &&", "e.Done == e.Exit &&",
		"script", "TestBehaviour/dependencies:_a_task's_start_that_failed_after_its_success_fails_the_dependent"},
	{"dependencies: a start waits for its prerequisites without a deadline", loopFile("attempt.go"),
		"\ta.Deadline = s.arm(DependencyWait, timer{kind: tDependency, sv: sv})\n", "\ta.Deadline = ^EffectID(0)\n",
		"script", "TestBehaviour/dependencies:_a_start_fails_after_waiting_for_readiness_too_long"},
	{"dependencies: a task's success is not saved", loopFile("save.go"),
		"Done: taskSucceeded(sv),", "Done: false,",
		"I24", "TestBehaviour/dependencies:_a_task's_success_counts_for_an_automatic_restart_after_a_daemon_restart"},
	{"dependencies: a fired backoff is saved as no restart due", loopFile("save.go"),
		"return sv.Restart != nil || sv.auto || sv.Start != nil && sv.Start.Trigger == TriggerAuto", "return sv.Restart != nil",
		"I25", "TestBehaviour/dependencies:_a_fired_backoff_stays_an_automatic_restart_after_a_daemon_restart"},
	{"dependencies: the deadline keeps running after the prerequisite it waited for changed", loopFile("attempt.go"),
		"if a.Deadline != 0 && a.WaitsFor == name {", "if a.Deadline != 0 {",
		"I24", "TestBehaviour/dependencies:_a_start_waits_anew_for_its_next_prerequisite"},
	{"dependencies: the deadline outlives the wait", loopFile("attempt.go"),
		"\tcase needReady:\n\t\tleaveWait(a)\n", "\tcase needReady:\n",
		"I24", "TestBehaviour/dependencies:_a_reload_that_ends_the_wait_ends_its_deadline"},
	{"dependencies: a prerequisite's failure loses its message", loopFile("attempt.go"),
		"\tcase e.Settled > req && e.Fail > req:\n\t\treturn needFail, failed + e.FailErr\n", "",
		"script", "TestBehaviour/dependencies:_a_prerequisite's_failure_keeps_its_message"},
	{"dependencies: a later Stop of a prerequisite does not fail the start", loopFile("attempt.go"),
		"\tcase e.Settled > req, e.Stopped > a.Asked:\n\t\treturn needFail, notReady + string(e.Status)\n",
		"\tcase e.Settled > req:\n\t\treturn needFail, notReady + string(e.Status)\n",
		"script", "TestBehaviour/dependencies:_a_later_Stop_of_a_prerequisite_fails_an_earlier_start"},
	{"dependencies: a joining Start keeps the earlier stop finality", loopFile("core.go"),
		"\t\ta.Asked = max(a.Asked, req)\n", "",
		"I27", "TestBehaviour/dependencies:_a_second_Start_is_not_failed_by_a_Stop_asked_before_it"},
	{"dependencies: a server not wanted at boot has no earlier Stop", loopFile("state.go"),
		"\t\t\tsv.Stopped = s.next()\n", "",
		"I27", ""},
	{"dependencies: a task stopped before the request is not asked again", loopFile("attempt.go"),
		"\t\tcase e.Status == Stopped && stoppedBefore:\n\t\t\treturn needAsk, \"\"\n", "",
		"I27", ""},
	{"dependencies: a wanted prerequisite whose start follows its release fails a start", loopFile("attempt.go"),
		"return r != nil && r.Phase == Applied && e.Wanted && !e.Dropped && e.Restart == nil", "return r == nil && false",
		"I27", "TestBehaviour/dependencies:_a_restored_prerequisite_restarts_after_release"},
	{"dependencies: an automatic restart a request waits on keeps its own time", loopFile("attempt.go"),
		"if trigger == TriggerAuto && len(sv.StartWaiters)+len(sv.ReadyWaiters) > 0 {", "if false {",
		"I27", "TestBehaviour/dependencies:_an_automatic_restart_a_Start_waits_on_is_the_Start's_own"},
	{"reload: a rename starts a server whose Stop landed first", loopFile("reload.go"),
		"old.Origin == \"\" && old.Wanted {", "old.Origin == \"\" {",
		"script", "TestBehaviour/reload:_a_rename_does_not_start_a_server_whose_Stop_ended_first"},
	{"dependencies: an automatic restart needs every task", loopFile("attempt.go"),
		"if e := s.current(n); a.Trigger == TriggerAuto", "if e := s.current(n); false && a.Trigger == TriggerAuto",
		"script", "TestBehaviour/dependencies:_an_automatic_restart_needs_only_its_direct_tasks"},
	{"dependencies: a port another server holds is waited for", loopFile("attempt.go"),
		"if !yields(x) {", "if false {",
		"script", "TestBehaviour/dependencies:_a_port_another_server_holds_fails_the_start"},
	{"reload: readiness uses the current kind", loopFile("ready.go"),
		"!r.Def.Task", "!sv.Def.Task",
		"script", "TestBehaviour/reload:_a_task_run_cannot_become_ready"},
	{"reload: a task success is saved only for the current kind", loopFile("save.go"),
		"return sv.Done != 0 && sv.Done == sv.Settled", "return sv.Def.Task && sv.Done != 0 && sv.Done == sv.Settled",
		"script", "TestBehaviour/reload:_a_task_success_survives_recovery"},
	{"reload: a task success is recovered only for the current kind", loopFile("state.go"),
		"if e.Done {", "if e.Done && sv.Def.Task {",
		"script", "TestBehaviour/reload:_a_task_success_survives_recovery"},
	{"reload: a dependency timeout uses the current kind", loopFile("attempt.go"),
		"case s.prerequisiteTask(e):", "case e.Def.Task:",
		"script", "TestBehaviour/reload:_dependency_timeout_describes_the_live_run"},
	{"reload: a dependency wait uses the current kind", loopFile("attempt.go"),
		"if s.prerequisiteTask(e) {", "if e.Def.Task {",
		"script", "TestBehaviour/reload:_automatic_restart_still_needs_a_live_ordinary_prerequisite"},
	{"reload: an automatic restart skips transitive tasks by current kind", loopFile("attempt.go"),
		"&& s.prerequisiteTask(e) &&", "&& e.Def.Task &&",
		"I18", "TestBehaviour/reload:_automatic_restart_still_needs_a_live_ordinary_prerequisite"},
	{"reload: a pending replacement uses the outgoing kind", loopFile("attempt.go"),
		"e.Start == nil && r != nil && r.Phase != Applied", "r != nil && r.Phase != Applied",
		"I18", "TestBehaviour/reload:_automatic_restart_waits_for_an_ordinary_replacement"},
	{"reload: an exit uses the current kind", loopFile("restart.go"),
		"case r.TaskSucceeded():", "case !crash && sv.Def.Task:",
		"script", "TestBehaviour/reload:_a_clean_exit_keeps_its_launch_kind"},
	{"reload: a new record ignores its dropped namesake's run", loopFile("attempt.go"),
		"r.sv == sv || r.Server == sv.Def.Name", "r.sv == sv",
		"I2", "TestBehaviour/other:_Close_answers_a_Stop_from_every_run_of_its_name"},
	{"reload: a renamed server ignores the old name's run", loopFile("reload.go"),
		"Status: Stopped, After: slices.Clone(held)}", "Status: Stopped}",
		"I23", "TestBehaviour/reload:_a_rename_waits_for_the_old_name's_run,_also_over_two_reloads"},
	{"reload: a stale run keeps running", loopFile("reload.go"),
		"launchEqual(r.Def, sv.Def) ||", "true ||",
		"script", "TestBehaviour/reload:_a_changed_launch_restarts_the_run,_an_unchanged_one_keeps_it"},
	{"reload: an unchanged run is restarted", loopFile("reload.go"),
		"launchEqual(r.Def, sv.Def) ||", "false ||",
		"I8", "TestBehaviour/reload:_a_changed_launch_restarts_the_run,_an_unchanged_one_keeps_it"},
	{"reload: a dropped record's run keeps running", loopFile("reload.go"),
		"\t\tr.Restart = false\n\t\tif r.Stop == nil || r.Stop.Expired {\n\t\t\ts.stopRun(r)\n\t\t}\n", "\t\tr.Restart = false\n",
		"script", "TestLaunch/a_removed_server's_live_run_is_signalled_at_once"},
	{"reload: a removed server's start is left waiting", loopFile("reload.go"),
		"\ts.answerAll(sv, Outcome{Kind: Removed, Err: ErrRemovedNotReady})\n", "",
		"script", "TestBehaviour/reload:_a_start_of_a_removed_server_ends_Removed"},
	{"reload: a rename's start is dropped", loopFile("reload.go"),
		"\ts.request(sv, req, TriggerStart)\n\treturn \"\"\n", "\treturn \"\"\n",
		"script", "TestBehaviour/reload:_a_rename_starts_a_disabled_server"},
	{"copies: a copy is saved as wanted", loopFile("save.go"),
		"\t\tcase sv.Origin != \"\":\n", "\t\tcase sv.Origin != \"\" && !sv.Wanted:\n",
		"I21", "TestBehaviour/copies:_a_copy_is_not_brought_back_after_a_reboot"},
	{"copies: a copy is restored after a reboot", loopFile("state.go"),
		"same := img.Boot != \"\" && img.Boot == s.cfg.Boot", "same := true",
		"I22", "TestBehaviour/copies:_a_copy_is_not_brought_back_after_a_reboot"},
	{"copies: a dismiss drops the copy before its run is released", loopFile("core.go"),
		"\t\tsv.dismiss = true\n\t\ts.dismissed(sv)\n", "\t\ts.drop(sv)\n",
		"I28", "TestBehaviour/copies:_a_dismiss_that_did_not_stop_the_copy_can_be_asked_again"},
	{"copies: a copy an earlier boot left stays after its run", loopFile("state.go"),
		", dismiss: !same, opaque: c.Opaque})", ", opaque: c.Opaque})",
		"I28", "TestBehaviour/copies:_a_copy_is_not_brought_back_after_a_reboot"},
	{"copies: a dismissed copy is kept", loopFile("core.go"),
		"if e.Dismiss && sv.Origin != \"\" {", "if false && e.Dismiss {",
		"script", "TestBehaviour/copies:_a_dismissed_copy_stops_and_goes"},
	{"stop: a dismiss accepts an idle copy still on disk", loopFile("save.go"),
		"if c.Dismissed || sv.dismiss {", "if c.Dismissed {",
		"script", "TestBehaviour/copies:_a_dismiss_waits_for_the_removal_of_an_idle_copy"},
	{"stop: a Stop accepts an earlier crash on disk", loopFile("save.go"),
		"e.RestartPending || sv.Status == Stopped && e.Status != Stopped", "e.RestartPending",
		"script", "TestBehaviour/times:_a_Stop_that_ends_a_server_with_no_run_is_stamped_with_the_time_it_was_asked"},
	{"stop: a Stop for a run stops the run that replaced it", loopFile("core.go"),
		"(r == nil || r.ID != e.Run || r.Phase != Live)", "(r == nil || r.Phase != Live)",
		"I8", "TestBehaviour/other:_a_Stop_of_a_run_that_changed_is_refused"},
	{"copies: a dismiss of a new copy waits past the old copy's deadline", loopFile("core.go"),
		"if sv.Def.Name != r.Server || sv.Run != r.ID && (sv == r.sv || sv.Run != \"\") {",
		"if sv.Def.Name != r.Server || sv.Run != r.ID && (sv == r.sv || sv.Run != \"\" || sv.Dropped) {",
		"script", "TestBehaviour/copies:_a_dismiss_of_a_new_copy_answers_by_the_old_copy's_deadline"},
	{"other: a schedule restarts an active server", loopFile("core.go"),
		"case e.Trigger == TriggerSchedule && (!s.serving() || s.active(sv) || s.transition(sv) != steady):", "case false:",
		"script", "TestBehaviour/other:_a_schedule_skips_a_server_that_is_stopping"},
	{"other: a Stop of another run stops the server", loopFile("core.go"),
		"case e.Run != \"\" && (r == nil || r.ID != e.Run || r.Phase != Live):", "case false:",
		"I8", "TestBehaviour/other:_a_Stop_of_a_run_that_changed_is_refused"},
	{"answers: a result of the wrong kind is applied", loopFile("step.go"),
		"if !ok || !answersRun(eff, e.Ev) {", "if !ok {",
		"script", "TestAnswers/a_result_of_the_wrong_kind_is_ignored"},
	{"answers: a timer is answered by a result of any kind", loopFile("step.go"),
		"if _, ok := s.out[e.ID].(Arm); !ok {", "if _, ok := s.out[e.ID]; !ok {",
		"script", "TestAnswers/a_result_of_the_wrong_kind_is_ignored"},
	{"answers: a dial answer of another attempt is applied", loopFile("answer.go"),
		"r, ok := ev.(runview.Dialed)\n\t\treturn ok && r.Try == x.Try", "r, ok := ev.(runview.Dialed)\n\t\treturn ok && r.Run == x.Run",
		"script", "TestAnswers/a_probe_or_dial_answer_of_another_run_or_attempt_is_ignored"},
	{"answers: a probe answer of another attempt is applied", loopFile("answer.go"),
		"r, ok := ev.(runview.Probed)\n\t\treturn ok && r.Try == x.Try", "r, ok := ev.(runview.Probed)\n\t\treturn ok && r.Run == x.Run",
		"script", "TestAnswers/a_probe_answer_of_another_attempt_is_ignored"},
	{"answers: an answer in a frame enters the run view", loopFile("answer.go"),
		"\tdefault:\n\t\treturn false\n\t}\n\tr := s.rv.Run(on.Run)", "\tdefault:\n\t\treturn s.rv.Run(runview.RunOf(ev)) != nil\n\t}\n\tr := s.rv.Run(on.Run)",
		"script", "TestAnswers/an_answer_in_a_frame_is_not_applied"},
	{"answers: a staged directory of a dropped run is not discarded", loopFile("launch.go"),
		"\t\ts.discard(r, false)\n", "",
		"script", "TestLaunch/a_cut_directory_is_discarded_and_a_fork_after_an_update_is_refused"},
	{"identity: a configured server takes a saved copy's record id", loopFile("state.go"),
		"e.Name == name && e.ID != \"\" && !isCopyID(*img, e.ID)", "e.Name == name && e.ID != \"\"",
		"script", "TestIdentity/a_configured_server_added_under_a_saved_copy's_name_gets_a_record_of_its_own"},
	{"identity: a Start that names no record is applied to the name's record", loopFile("core.go"),
		"\tcase sv != nil && sv.ID != e.Record, sv == nil && e.Record != \"\":", "\tcase sv != nil && sv.ID != e.Record && e.Record != \"\", sv == nil && e.Record != \"\":",
		"script", "TestIdentity/a_Start_that_names_no_record_is_refused_as_replaced_once_the_name_resolves"},
	{"identity: a Stop that names no record is applied to the name's record", loopFile("core.go"),
		"func (s *State) stop(e Stop) {\n\tif e.Record == \"\" {", "func (s *State) stop(e Stop) {\n\tif false {",
		"script", "TestIdentity/a_Stop_that_names_no_record_is_refused_as_unknown_even_when_the_name_resolves_now"},
	{"identity: a Start is spawned before its record is saved", loopFile("attempt.go"),
		"if !s.durable(sv, true) {", "if false && !s.durable(sv, true) {",
		"I4", ""},
	{"identity: a Start decided for a removed record is applied", loopFile("core.go"),
		"\tcase sv != nil && sv.ID != e.Record, sv == nil && e.Record != \"\":\n\t\ts.replaced(e.Waiter, e.Trigger == TriggerSchedule, \"start\", e.Name)",
		"\tcase false:\n\t\ts.replaced(e.Waiter, e.Trigger == TriggerSchedule, \"start\", e.Name)",
		"script", "TestIdentity/a_Start_decided_for_a_removed_record_is_refused_as_replaced"},
	{"identity: a Stop decided for a removed record stops the record", loopFile("core.go"),
		"\t\tif sv.ID == rec && sv.Def.Name == name && (!sv.Dropped || sv.Run != \"\") {",
		"\t\tif sv.Def.Name == name && (!sv.Dropped || sv.Run != \"\") {",
		"I8", "TestIdentity/a_Stop_decided_for_a_removed_record_is_refused_as_replaced"},
	{"launch: a held port is reserved twice", loopFile("attempt.go"),
		"if x := s.portRun(sv); x != nil {", "if x := s.portRun(sv); false {",
		"I1", "TestBehaviour/dependencies:_a_port_another_server_holds_fails_the_start"},
	{"launch: a stopped start still publishes", loopFile("launch.go"),
		" && r.Stop == nil && !r.Restart", " && !r.Restart",
		"script", "TestLaunch/a_Stop_before_publication_discards_the_staged_directory"},
	{"launch: a detach keeps admitting publication", loopFile("launch.go"),
		"return s.serving() && !r.sv.Dropped", "return s.closing == nil && !r.sv.Dropped",
		"script", "TestLaunch/a_shutdown_before_publication_discards_the_staged_directory"},
	{"launch: a cancelled publication never answers its start", loopFile("launch.go"),
		"\t\ts.answerStarts(r, Outcome{Kind: Busy, Err: ErrBusy})\n", "",
		"script", "TestLaunch/a_publication_answered_after_a_shutdown_never_forks"},
	{"launch: two portless starts conflict", loopFile("attempt.go"),
		"if sv.Def.Port == 0 {", "if false {",
		"I26", "TestLaunch/portless_starts_can_both_reserve_a_run"},
	{"launch: a fork proven after its stop was answered gets no ladder", loopFile("core.go"),
		"if s.mustStop(r) && (r.Stop == nil || firstProof && r.Stop.Expired) {", "if s.mustStop(r) && (r.Stop == nil || firstProof && r.Stop.Expired && false) {",
		"script", "TestLaunch/a_fork_proven_after_its_stop's_deadline_gets_its_own_ladder"},
	{"launch: an expired ladder suppresses a later Stop", loopFile("core.go"),
		"func (s *State) beginStop(r *Run) {\n\tif r.Stop != nil && !r.Stop.Expired {", "func (s *State) beginStop(r *Run) {\n\tif r.Stop != nil {",
		"script", "TestLaunch/a_Stop_after_its_answer_continues_the_ladder_from_its_last_rung"},
	{"launch: a cut staged directory releases its name before the discard answers", loopFile("launch.go"),
		"\ts.emit(func(id EffectID) Effect { return Discard", "\ts.released(r.ID)\n\ts.emit(func(id EffectID) Effect { return Discard",
		"script", "TestLaunch/a_staged_directory_is_discarded_before_its_name_is_released"},
	{"launch: a published directory is released before its retirement answers", loopFile("launch.go"),
		"\t\ts.emit(func(id EffectID) Effect { return Retire", "\t\ts.released(r.ID)\n\t\ts.emit(func(id EffectID) Effect { return Retire",
		"script", "TestLaunch/a_published_directory_of_a_removed_server_is_retired_before_its_name_is_released"},
	{"launch: a publication answer after a removal launches", loopFile("launch.go"),
		"case s.launchWanted(r):\n\t\ts.emit(func(id EffectID) Effect { return Fork", "case true:\n\t\ts.emit(func(id EffectID) Effect { return Fork",
		"script", "TestLaunch/a_publication_answer_after_a_removal_never_launches"},
	{"launch: a failed retirement is not shown on the record", loopFile("launch.go"),
		"sv.Note = \"could not retire the directory of a cut start: \" + e.Err", "sv.Note = \"\"",
		"script", "TestLaunch/a_directory_that_cannot_be_retired_is_shown_and_released"},
	{"launch: a Stop of a removed record's run finds no run", loopFile("core.go"),
		"\t\tif sv.ID == rec && sv.Def.Name == name && (!sv.Dropped || sv.Run != \"\") {", "\t\tif sv.ID == rec && sv.Def.Name == name && !sv.Dropped {",
		"script", "TestLaunch/a_Stop_by_the_name_of_a_removed_server_reaches_its_live_run"},
	{"terminal: a terminal's input reaches the record's run, not the run it was admitted for", loopFile("terminal.go"),
		"sv.Run == \"\" || sv.Run != run ||", "sv.Run == \"\" ||",
		"script", "TestBehaviour/terminal:_a_terminal_of_a_replaced_run_reaches_no_connection"},
}

func loopFile(name string) string { return "internal/supervisor/loop/" + name }

// mutantTimeout bounds one mutant's child run.
const mutantTimeout = 5 * time.Minute

// defaultMutantWorkers is how many mutants run at once by default; each
// child runs on an equal share of the processors.
const defaultMutantWorkers = 6

// TestMutants plants each mutant through a build overlay, which leaves
// the files alone, and runs the search and the witnesses as a child
// process. It runs only with LOOP_MUTANTS=1; LOOP_MUTANT keeps the
// mutants whose name contains it. Mutants run in parallel on
// LOOP_MUTANT_WORKERS workers (default defaultMutantWorkers, at most
// GOMAXPROCS), each in its own temporary directory, and each child gets
// an equal share of GOMAXPROCS;
// every mutant reports in its own subtest, with its child's output when
// it fails.
func TestMutants(t *testing.T) {
	if os.Getenv("LOOP_MUTANTS") != "1" {
		t.Skip("set LOOP_MUTANTS=1")
	}
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(strings.TrimSpace(string(out)))
	workers := min(defaultMutantWorkers, runtime.GOMAXPROCS(0))
	if v := os.Getenv("LOOP_MUTANT_WORKERS"); v != "" {
		if workers, err = strconv.Atoi(v); err != nil || workers < 1 {
			t.Fatalf("LOOP_MUTANT_WORKERS=%q: want a positive number", v)
		}
	}
	childProcs := max(1, runtime.GOMAXPROCS(0)/workers)

	var picked []mutant
	for _, m := range mutants {
		if strings.Contains(m.Name, os.Getenv("LOOP_MUTANT")) {
			picked = append(picked, m)
		}
	}
	runs := make([]mutantRun, len(picked))
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, m := range picked {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			runs[i] = runMutant(t.TempDir(), root, m, childProcs)
		})
	}
	wg.Wait()

	killed := 0
	for i, m := range picked {
		r := runs[i]
		t.Run(m.Name, func(t *testing.T) {
			failure := mutantVerdict(m, r, allowedSurvivors)
			switch {
			case failure != "":
				t.Errorf("%s\n%s", failure, r.Output)
			case !r.killed(m):
				t.Logf("allowed survivor: %s (%s)", m.Name, allowedSurvivors[m.Name])
			default:
				killed++
				t.Logf("killed: %s: %s", m.Name, r.Found)
			}
		})
	}
	t.Logf("%d of %d mutants killed, %d workers", killed, len(picked), workers)
}

// mutantRun is what one mutant's child run showed.
type mutantRun struct {
	Found         string // the first violation starting with the mutant's Want, "" for none
	WitnessFailed bool   // the mutant's witness failed
	TimedOut      bool   // the child ran past mutantTimeout
	Broken        string // why the mutant could not be built or run, "" when it ran
	Output        string
}

// killed reports whether the search or a script reported m and its
// witness, if it names one, failed.
func (r mutantRun) killed(m mutant) bool {
	return r.Found != "" && (m.Witness == "" || r.WitnessFailed)
}

// mutantVerdict returns the failure a mutant's run means for TestMutants,
// or "" when the run is as expected. A run that could not be built or
// finished fails whatever the list says. A survivor passes only when
// allowed lists it, and a listed mutant that is killed fails as a stale
// entry.
func mutantVerdict(m mutant, r mutantRun, allowed map[string]string) string {
	_, listed := allowed[m.Name]
	switch {
	case r.Broken != "":
		return "could not run: " + m.Name + ": " + r.Broken
	case r.TimedOut:
		return "timed out after " + mutantTimeout.String() + ": " + m.Name
	case r.killed(m) && listed:
		return "stale allowed survivor, now killed: remove it from allowedSurvivors: " + m.Name + ": " + r.Found
	case r.killed(m) || listed:
		return ""
	case r.Found == "":
		return "survived: " + m.Name
	default:
		return "found, but witness " + m.Witness + " passes: " + m.Name + ": " + r.Found
	}
}

func TestMutantVerdict(t *testing.T) {
	listed := mutant{Name: "listed", Witness: "TestW"}
	other := mutant{Name: "other", Witness: "TestW"}
	bare := mutant{Name: "bare"}
	allowed := map[string]string{"listed": "reason"}
	cases := []struct {
		name string
		m    mutant
		r    mutantRun
		want string // prefix of the failure, "" for none
	}{
		{"a listed survivor passes", listed, mutantRun{}, ""},
		{"a listed mutant whose witness still passes passes", listed, mutantRun{Found: "I1: x"}, ""},
		{"a listed mutant that is killed is stale", listed, mutantRun{Found: "I1: x", WitnessFailed: true}, "stale allowed survivor"},
		{"a listed mutant that timed out fails", listed, mutantRun{TimedOut: true}, "timed out"},
		{"a listed mutant that failed to build fails", listed, mutantRun{Broken: "build: exit status 1"}, "could not run: listed"},
		{"an unlisted survivor fails", other, mutantRun{}, "survived: other"},
		{"an unlisted survivor fails even if its witness fails", other, mutantRun{WitnessFailed: true}, "survived: other"},
		{"an unlisted mutant found but with a passing witness fails", other, mutantRun{Found: "I1: x"}, "found, but witness TestW passes"},
		{"an unlisted killed mutant passes", other, mutantRun{Found: "I1: x", WitnessFailed: true}, ""},
		{"an unlisted mutant that timed out fails as a timeout", other, mutantRun{TimedOut: true}, "timed out"},
		{"a mutant without a witness is killed by being found", bare, mutantRun{Found: "I1: x"}, ""},
	}
	for _, c := range cases {
		got := mutantVerdict(c.m, c.r, allowed)
		if c.want == "" && got != "" || c.want != "" && !strings.HasPrefix(got, c.want) {
			t.Errorf("%s: got %q, want prefix %q", c.name, got, c.want)
		}
	}
}

// TestMutantsApply keeps every mutant plantable: its text occurs once.
func TestMutantsApply(t *testing.T) {
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(strings.TrimSpace(string(out)))
	for _, m := range mutants {
		src, err := os.ReadFile(filepath.Join(root, m.File))
		if err != nil {
			t.Fatal(err)
		}
		if c := bytes.Count(src, []byte(m.From)); c != 1 {
			t.Errorf("%s: its text occurs %d times in %s", m.Name, c, m.File)
		}
	}
	names := map[string]bool{}
	for _, m := range mutants {
		names[m.Name] = true
	}
	for name, reason := range allowedSurvivors {
		if !names[name] {
			t.Errorf("allowedSurvivors names no mutant: %s", name)
		}
		if strings.TrimSpace(reason) == "" {
			t.Errorf("allowedSurvivors gives no reason for %s", name)
		}
	}
}

// allChecks are the check sets a mutant's child runs when its witness
// alone does not kill it: the search and every script.
const allChecks = "^(TestSearch|TestWitness|TestReview|TestRules|TestBehaviour|TestAcceptance|TestAnswers|TestLaunch|TestIdentity|TestGuard|TestStopWins|TestOffers)$"

// witnessPattern is the -test.run pattern that runs only the test at
// path, anchored at every level of the path.
func witnessPattern(path string) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		parts[i] = "^" + regexp.QuoteMeta(p) + "$"
	}
	return strings.Join(parts, "/")
}

func TestWitnessPattern(t *testing.T) {
	re := witnessPattern("TestBehaviour/a_(b)_c's.d")
	if want := `^TestBehaviour$/^a_\(b\)_c's\.d$`; re != want {
		t.Errorf("got %q, want %q", re, want)
	}
}

// runMutant plants m in dir through a build overlay, builds the check
// binary there and runs it with GOMAXPROCS=procs. A mutant that names a
// witness and has no pinned deep walk runs that witness alone first; only
// when that does not kill it does it run the search and every script, so
// a witness-only run never decides a survivor. It touches nothing outside
// dir, so mutants can run side by side.
func runMutant(dir, root string, m mutant, procs int) mutantRun {
	src, err := os.ReadFile(filepath.Join(root, m.File))
	if err != nil {
		return mutantRun{Broken: err.Error()}
	}
	if c := bytes.Count(src, []byte(m.From)); c != 1 {
		return mutantRun{Broken: fmt.Sprintf("its text occurs %d times in %s", c, m.File)}
	}
	mutated := filepath.Join(dir, filepath.Base(m.File))
	if err := os.WriteFile(mutated, bytes.Replace(src, []byte(m.From), []byte(m.To), 1), 0o600); err != nil {
		return mutantRun{Broken: err.Error()}
	}
	ov, err := json.Marshal(map[string]map[string]string{"Replace": {filepath.Join(root, m.File): mutated}})
	if err != nil {
		return mutantRun{Broken: err.Error()}
	}
	overlay := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(overlay, ov, 0o600); err != nil {
		return mutantRun{Broken: err.Error()}
	}
	bin := filepath.Join(dir, "check.test")
	build := exec.Command("go", "test", "-overlay", overlay, "-c", "-o", bin, "./internal/supervisor/loop/check")
	build.Dir = root
	if b, err := build.CombinedOutput(); err != nil {
		return mutantRun{Broken: "build: " + err.Error(), Output: string(b)}
	}
	if _, deep := deepSeeds[m.Name]; m.Witness != "" && !deep {
		if r := runChecks(bin, m, procs, witnessPattern(m.Witness)); r.Broken != "" || r.TimedOut || r.killed(m) {
			return r
		}
	}
	return runChecks(bin, m, procs, allChecks)
}

// runChecks runs the checks matching pattern in the mutant's binary and
// reads what they found.
func runChecks(bin string, m mutant, procs int, pattern string) mutantRun {
	ctx, cancel := context.WithTimeout(context.Background(), mutantTimeout)
	defer cancel()
	var buf bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, "-test.run", pattern, "-test.v")
	cmd.Stdout, cmd.Stderr = &buf, &buf
	cmd.Env = append(os.Environ(), "GOMAXPROCS="+strconv.Itoa(procs))
	if seed, ok := deepSeeds[m.Name]; ok {
		cmd.Env = append(cmd.Env, "LOOP_CHECK=deep", "LOOP_CHECK_SEED="+seed)
	}
	runErr := cmd.Run()
	r := mutantRun{Output: buf.String()}
	if ctx.Err() != nil {
		r.TimedOut = true
		return r
	}
	var exit *exec.ExitError
	if runErr != nil && !errors.As(runErr, &exit) {
		r.Broken = "run: " + runErr.Error()
		return r
	}
	// A found violation fails the run, so a nonzero exit is expected: the
	// output tells what was found.
	for _, line := range strings.Split(r.Output, "\n") {
		if i := strings.Index(line, ": "+m.Want+":"); i >= 0 {
			r.Found = strings.TrimSpace(line[i+2:])
			break
		}
	}
	r.WitnessFailed = m.Witness != "" && strings.Contains(r.Output, "--- FAIL: "+m.Witness+" ")
	return r
}
