package loop

import (
	"cmp"
	"slices"
	"strconv"
)

// This file holds what changes the set of records: the reload (R-reload)
// and temporary copies (R-temp). A record that leaves is kept, dropped,
// until its runs are released, so a run never changes its record and a
// new record of the same name starts only after them.

// readStatus publishes the revision and error of a read; the applied
// configuration stays.
func (s *State) readStatus(e ReadStatus) {
	if !s.serving() {
		s.reply(e.Waiter, Outcome{Kind: Refused, Err: ErrShuttingDown})
		return
	}
	s.applied.Rev, s.applied.Err = e.Rev, e.Err
	s.reply(e.Waiter, Outcome{Kind: OK})
}

// reload applies a configuration that parsed in one step, as a new
// generation: a record no longer configured, or a copy whose origin left
// or whose name is now configured, is dropped; a new name gets a record; a
// record whose launch definition changed restarts its live run, keeping its
// intent; any other keeps everything. A rename's new name starts when
// the record it replaces is wanted and in no transition as the reload
// applies (renameStart); in a transition the guard answers the caller
// ErrBusy and nothing is carried over. Every definition is applied before
// any start the reload causes is decided, so each start reads the new
// dependencies.
func (s *State) reload(e Reload) {
	if !s.serving() {
		s.reply(e.Waiter, Outcome{Kind: Refused, Err: ErrShuttingDown})
		return
	}
	start, busy := "", false
	if old := s.byID(e.Rename.From); old != nil && old.Origin == "" && old.Wanted {
		busy = s.transition(old) != steady
		if !busy {
			start = e.Rename.To
		}
	}
	s.applied = AppliedConfig{Gen: s.applied.Gen + 1, Global: e.Global, Rev: e.Rev}
	defs := map[string]ServerDef{}
	for _, d := range e.Servers {
		defs[d.Name] = d
	}
	for _, sv := range slices.Clone(s.servers) {
		_, configured := defs[sv.Def.Name]
		_, origin := defs[sv.Origin]
		if !sv.Dropped && (sv.Origin == "" && !configured || sv.Origin != "" && (configured || !origin)) {
			s.drop(sv)
		}
	}
	// A new server waits for the runs of dropped records.
	var held []RunID
	for _, id := range s.runIDs() {
		if s.runs[id].sv.Dropped {
			held = append(held, id)
		}
	}
	for _, def := range e.Servers {
		sv := s.current(def.Name)
		if sv == nil {
			sv = &Server{ID: s.mintRecord(), Def: def.clone(), Status: Stopped, After: slices.Clone(held)}
			s.servers = append(s.servers, sv)
			s.supersedeDropped(def.Name)
			continue
		}
		sv.Def = def.clone()
		if def.Restart == RestartNo && sv.Restart != nil {
			// The restart due no longer applies: its callers fail with
			// the end that asked for it.
			sv.Restart = nil
			s.unwant(sv, sv.Note)
		}
	}
	for _, sv := range s.servers {
		if d, ok := e.CopyDigests[sv.Def.Name]; ok && !sv.Dropped && sv.Origin != "" {
			sv.Def.Digest = d
		}
	}
	for _, sv := range slices.Clone(s.servers) {
		if !sv.Dropped {
			s.restale(sv)
		}
	}
	s.reorder(e.Servers)
	why := s.renameStart(start)
	if busy {
		why = ErrBusy
	}
	s.reply(e.Waiter, Outcome{Kind: OK, Err: why})
}

// renameStart asks for the start of the renamed server name once its
// reload applied: a configured server that is down, also a disabled one,
// as the rename carries a manual start over. The rename is no user
// request for its prerequisites: a start askRefusal would refuse is not
// asked, and the reason is the server's note and is returned for the
// caller, "" otherwise.
func (s *State) renameStart(name string) string {
	sv := s.current(name)
	if sv == nil || sv.Origin != "" || s.active(sv) {
		return ""
	}
	req := s.next()
	if why := s.refusal(sv, &Attempt{Trigger: TriggerStart, Req: req, Asked: req}); why != "" {
		sv.Note = NoteNotStarted + why
		return sv.Note
	}
	s.request(sv, req, TriggerStart)
	return ""
}

// restale restarts sv's run when it was started from another launch
// definition: the run is stopped and, while the server is wanted, a
// start from the current definition follows it.
func (s *State) restale(sv *Server) {
	r := s.runs[sv.Run]
	if r == nil || r.Stale || launchEqual(r.Def, sv.Def) || r.Phase != Spawning && r.Phase != Live {
		return
	}
	r.Stale = true
	if !sv.Wanted || r.Stop != nil && !r.Restart {
		return // it stops anyway
	}
	r.Restart = true
	if r.Stop == nil || r.Stop.Expired {
		s.stopRun(r)
	}
	if sv.Start == nil {
		req := s.next()
		sv.Start = &Attempt{Trigger: TriggerStart, Req: req, Asked: req}
	}
}

// drop removes sv from the configuration: its name no longer resolves
// to it, a start under way ends Removed, a restart due is dropped, and a
// live run stops. The record goes once no run of it is left.
func (s *State) drop(sv *Server) {
	sv.Dropped = true
	sv.Wanted, sv.Restart, sv.auto = false, nil, false
	sv.Start = nil
	s.answerAll(sv, Outcome{Kind: Removed})
	if r := s.runs[sv.Run]; r != nil {
		r.Restart = false
		if r.Stop == nil || r.Stop.Expired {
			s.stopRun(r)
		}
	}
}

// supersedeDropped answers the Stops waiting on dropped records of name,
// which a new record of it now answers for.
func (s *State) supersedeDropped(name string) {
	for _, x := range s.servers {
		if x.Dropped && x.Def.Name == name {
			for _, w := range x.StopWaiters {
				s.reply(w, Outcome{Kind: Superseded})
			}
			x.StopWaiters = nil
		}
	}
}

// forget deletes the dropped records no run and no caller holds.
func (s *State) forget() {
	s.servers = slices.DeleteFunc(s.servers, func(sv *Server) bool {
		return sv.Dropped && sv.Run == "" && len(sv.StopWaiters) == 0 && len(sv.ReadyWaiters) == 0
	})
}

// addCopy is R-temp: a temporary copy of a configured server, with its
// own record and intent, saved only for a daemon of the same boot.
func (s *State) addCopy(e AddCopy) {
	o := s.current(e.Origin)
	switch {
	case !s.serving():
		s.busy(e.Waiter)
	case o == nil || o.Origin != "":
		s.reply(e.Waiter, Outcome{Kind: Unknown, Err: "unknown server " + strconv.Quote(e.Origin)})
	case s.current(e.Def.Name) != nil:
		s.reply(e.Waiter, Outcome{Kind: Refused, Err: "a server named " + e.Def.Name + " exists"})
	default:
		s.servers = append(s.servers, &Server{ID: s.mintRecord(), Def: e.Def.clone(), Origin: e.Origin, Status: Stopped, opaque: e.Definition})
		s.supersedeDropped(e.Def.Name)
		s.reorder(nil)
		s.reply(e.Waiter, Outcome{Kind: OK})
	}
}

// reorder puts the records in view order: the configured ones in the
// order of defs (nil keeps theirs), each followed by its temporary
// copies by name, then the dropped ones in their previous order.
func (s *State) reorder(defs []ServerDef) {
	var names []string
	if defs == nil {
		for _, sv := range s.servers {
			if !sv.Dropped && sv.Origin == "" {
				names = append(names, sv.Def.Name)
			}
		}
	}
	for _, d := range defs {
		names = append(names, d.Name)
	}
	out := make([]*Server, 0, len(s.servers))
	for _, n := range names {
		sv := s.current(n)
		if sv == nil || sv.Origin != "" {
			continue
		}
		out = append(out, sv)
		var copies []*Server
		for _, x := range s.servers {
			if !x.Dropped && x.Origin == n {
				copies = append(copies, x)
			}
		}
		slices.SortFunc(copies, func(a, b *Server) int { return cmp.Compare(a.Def.Name, b.Def.Name) })
		out = append(out, copies...)
	}
	for _, sv := range s.servers {
		if sv.Dropped {
			out = append(out, sv)
		}
	}
	s.servers = out
}
