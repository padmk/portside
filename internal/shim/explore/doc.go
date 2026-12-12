// Package explore checks the shim's core (package core) and the daemon's
// run view (package runview) together against a fake kernel, exhaustively
// within a budget. It is test infrastructure: everything but this comment
// is in _test.go files, and nothing imports the package.
//
// The parts, by file:
//
//	world_test.go    the world: processes, groups, locks, run directories,
//	                 connections, logs, the boot, a fake lifecycle core per
//	                 daemon; its key and the kernel's rules (exit, PTY
//	                 hangup, census)
//	actions_test.go  every action: the actors' effects in per-run lanes,
//	                 the core's messages, requests, kernel events, faults
//	                 and crashes, with the checks that belong to a step
//	checks_test.go   the checks of one state, the progress properties at
//	                 the end of a fair run, the fair scheduler, and the
//	                 checks of every daemon step: the lane function (I18)
//	                 and stale input (I22)
//	explore_test.go  the topologies, the levels, the search and TestExplore
//	mutants_test.go  planted defects the search must find (TestMutants)
//
// The run view's only partner is the lifecycle core, through the contract
// of design section 4.4. Here the adversary plays the core: it may send
// any message the contract allows at any time, so intent, restarts,
// answers to the user and the stop ladder are not modelled here: they
// belong to the lifecycle core and its explorer. The fair core restores at
// the inventory, applies every exit it is offered, escalates a stop-all
// and ends a detach. The checks are the ownership invariants and the run
// view's side of the contract. A durable write and its result are separate
// steps, on both sides; a daemon's reports and connection writes and
// closes happen in the step that decides them. Signals are checked
// against a ledger the fake keeps apart from both cores: the core's
// request, the status frames the daemon read on each connection, the
// frames the shim read and the result of the kill, which each Signalled
// must match. The fake core's worker models staging, publication and fork
// as separate actions, then hands the result to the run view. The loop
// checker tests admission and cancellation. Settlement has three
// receipts: created, created with a failed sync, and found, which only
// the daemon that created settled may get.
//
// A budget counts requests, kernel events, faults and crashes. Effects,
// frames and timers are free, except that a timer that fires while other
// work can run costs a fault. With Linear, the last crash is followed by a
// fair run alone instead of a search; earlier crashes are searched past.
//
// # Running
//
//	go test ./internal/shim/explore/
//
// runs the fast levels in under a minute: two requests with a crash, two
// requests across a rename, one request with a kernel event and a fault,
// a kernel event, a fault and a crash on each kind of server (plain,
// scope), three crashes, a moved port, a daemon whose inventory holds
// admission, and a crash with two servers. A request is a user's request
// or a message of the adversary's core.
//
//	SHIM_EXPLORE=deep go test -run TestExplore -v -timeout 60m ./internal/shim/explore/
//
// adds the deeper levels. Narrow a run with SHIM_EXPLORE_LEVEL (one
// level's name), or replace the levels with
// SHIM_EXPLORE_BUDGET=requests,kernel,faults,crashes, SHIM_EXPLORE_TOPO
// (plain, scope, rename, move, two, blocked) and
// SHIM_EXPLORE_LINEAR=0.
// SHIM_EXPLORE_WORKERS (at most 4) and SHIM_EXPLORE_MEM (MB, default 1024,
// at most 1500) bound the resources; a search whose live heap passes 70%
// of the memory limit stops and fails as truncated. Run one search process
// at a time.
//
//	SHIM_MUTANTS=1 go test -run TestMutants -v -timeout 60m ./internal/shim/explore/
//
// builds the package once per mutant with the defect planted through a
// build overlay (the files stay as they are) and runs that mutant's search
// as a child process, one at a time, killed past 2 GB; every mutant must
// be found.
//
// A failure prints the trace from the start, each step with the effect or
// frame it carried out, and for a progress failure the fair run after it.
package explore
