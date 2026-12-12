package loop

import (
	"maps"
	"slices"
)

// saves is the save pipeline: one write in flight at a time, each image
// composed from the state when its save is emitted.
type saves struct {
	// rev is the revision of the last save emitted; committedRev and
	// committed those of the last one written without error (0 and the
	// loaded image at the start).
	rev          Rev
	committedRev Rev
	committed    Image
	// lastEmitted is the image of the last save emitted; lastErr why the
	// last answered one failed, "" when it did not.
	lastEmitted Image
	lastErr     string
	// retry is the wait before a failed save is written again; fails
	// counts the failures in a row; final marks the final save emitted.
	retry EffectID
	fails int
	final bool
}

// image composes the loop's part of state.json from the current state.
func (s *State) image() Image {
	img := Image{Applied: slices.Sorted(maps.Keys(s.ledger)), Boot: s.cfg.Boot, NextRecord: s.recordSeq}
	for _, sv := range s.servers {
		if sv.Dropped {
			continue
		}
		switch {
		case sv.Origin != "":
			img.Copies = append(img.Copies, ImageCopy{ID: sv.ID, Origin: sv.Origin, Def: sv.Def.clone(), Opaque: sv.opaque, Wanted: sv.Wanted, Dismissed: sv.dismiss})
		case sv.Wanted:
			img.Wanted = append(img.Wanted, sv.ID)
		}
		img.Servers = append(img.Servers, ImageServer{
			ID: sv.ID, Name: sv.Def.Name, Status: sv.Status, Note: sv.Note,
			Retries: sv.Retries, Crashes: sv.Crashes, RestartPending: restartPending(sv), Done: taskSucceeded(sv),
			LastExit: sv.LastExit, Hooks: sv.Hooks, Schedule: sv.Schedule,
			SettledAt: sv.SettledAt, DoneAt: sv.DoneAt, Trigger: sv.trigger,
		})
	}
	return img
}

// restartPending says an automatic restart of sv has not spawned yet:
// its backoff runs, or it fired and the start waits.
func restartPending(sv *Server) bool {
	return sv.Restart != nil || sv.auto || sv.Start != nil && sv.Start.Trigger == TriggerAuto
}

// taskSucceeded reports whether sv's latest settlement was a successful task exit.
func taskSucceeded(sv *Server) bool {
	return sv.Done != 0 && sv.Done == sv.Settled
}

// saves emits the next save when none is in flight: the final one once
// the shutdown sealed, else one whenever the image changed or the last
// write failed and its retry wait passed.
func (s *State) saves() {
	sv := &s.save
	if len(s.inflight()) > 0 || sv.final || s.closing != nil || s.closed {
		return
	}
	final := s.shut != nil && s.shut.Stage == sealing
	img := s.image()
	if !final && (sv.retry != 0 || (sv.lastErr == "" && imageEqual(img, sv.lastEmitted))) {
		return
	}
	sv.rev++
	rev := sv.rev
	for id, r := range s.ledger {
		if r == unsaved {
			s.ledger[id] = rev
		}
	}
	sv.lastEmitted, sv.final = img, final
	s.emit(func(id EffectID) Effect { return Save{ID: id, Rev: rev, Image: img, Final: final} })
}

// inflight lists the saves not answered yet.
func (s *State) inflight() []Save {
	var out []Save
	for _, e := range s.out {
		if x, ok := e.(Save); ok {
			out = append(out, x)
		}
	}
	return out
}

// saved applies a save's answer. A written image is the committed record:
// every ledger key up to its revision is certified, and each run waiting
// for it gets ExitApplied.
func (s *State) saved(e Saved) {
	eff, ok := s.out[e.ID]
	if !ok {
		return
	}
	x, ok := eff.(Save)
	if !ok {
		return
	}
	delete(s.out, e.ID)
	s.o.Accepted = e.ID
	sv := &s.save
	if e.Err != "" {
		sv.lastErr = e.Err
		sv.fails++
		if !x.Final && s.closing == nil {
			sv.retry = s.arm(min(SaveRetry<<min(sv.fails-1, 5), MaxBackoff), timer{kind: tSaveRetry})
		}
	} else {
		sv.lastErr, sv.fails = "", 0
		sv.committedRev, sv.committed = x.Rev, x.Image.clone()
		s.certify()
	}
	if x.Final {
		s.shut.Stage = sealed
		s.resolve(e.Err == "", e.Err)
	}
}

// certify sends ExitApplied for every ended run whose key the committed
// revision carries.
func (s *State) certify() {
	for _, id := range slices.Sorted(maps.Keys(s.runs)) {
		r := s.runs[id]
		if rev, ok := s.ledger[id]; ok && r.Phase == Ended && rev <= s.save.committedRev {
			s.exitApplied(r, r.Crash)
		}
	}
}

// durable checks the intent against the committed image and every save
// in flight. After a failed write the file may hold either image, so
// nothing is durable until a later write succeeds.
func (s *State) durable(sv *Server, want bool) bool {
	if s.save.lastErr != "" || !recordsIntent(s.save.committed, sv, want) {
		return false
	}
	for _, x := range s.inflight() {
		if !recordsIntent(x.Image, sv, want) {
			return false
		}
	}
	return true
}

// A dismissed copy must be absent or marked for removal. A Stop that
// settled a server as Stopped must also keep that status: askRefusal
// uses it to refuse implicit starts even when the intent was already off.
func recordsIntent(img Image, sv *Server, want bool) bool {
	if sv.Origin != "" {
		i := slices.IndexFunc(img.Copies, func(c ImageCopy) bool { return c.ID == sv.ID })
		if i < 0 {
			return !want
		}
		c := img.Copies[i]
		if c.Dismissed || sv.dismiss {
			return !want && c.Dismissed && !c.Wanted
		}
		if c.Wanted != want {
			return false
		}
	} else if slices.Contains(img.Wanted, sv.ID) != want {
		return false
	}
	return want || !slices.ContainsFunc(img.Servers, func(e ImageServer) bool {
		return e.ID == sv.ID && (e.RestartPending || sv.Status == Stopped && e.Status != Stopped)
	})
}

// answer gives each Start its answer once its server's run holds a
// proven session and the committed image wants it, each start until
// ready the answer of the run it is bound to (answerReady), and each Stop once
// its run is released and its Stop is durable, or once
// the write that would drop it failed with nothing newer in flight.
func (s *State) answer() {
	if s.shut != nil && s.shut.Stage != draining {
		return
	}
	for _, sv := range s.servers {
		if r := s.runs[sv.Run]; r != nil && running(r) && r.Stop == nil &&
			sv.Start == nil && sv.Wanted && s.durable(sv, true) {
			for _, w := range sv.StartWaiters {
				s.reply(w, Outcome{Kind: OK, Run: r.ID})
			}
			sv.StartWaiters = nil
		}
		s.answerReady(sv)
		// A Stop waits for every run of the name, a dropped namesake's
		// too, but not for a run of the current record that took the name
		// of a dropped one.
		waits := slices.ContainsFunc(s.blockers(sv), func(r *Run) bool { return r.sv == sv || r.sv.Dropped })
		if len(sv.StopWaiters) == 0 || waits || sv.Wanted {
			continue
		}
		var o Outcome
		switch {
		case s.durable(sv, false):
			o = Outcome{Kind: OK}
		case len(s.inflight()) == 0 && s.save.lastErr != "":
			o = Outcome{Kind: SaveFailed, Err: ErrStopNotSaved + s.save.lastErr}
		default:
			continue
		}
		for _, w := range sv.StopWaiters {
			s.reply(w, o)
		}
		sv.StopWaiters = nil
	}
}

// ErrStopNotSaved begins the error of a Stop whose image could not be
// written; the write's error follows.
const ErrStopNotSaved = "stopped, but the daemon could not save that it should stay stopped: "

func imageEqual(a, b Image) bool {
	return slices.Equal(a.Wanted, b.Wanted) && slices.Equal(a.Servers, b.Servers) && slices.Equal(a.Applied, b.Applied) &&
		a.Boot == b.Boot && slices.EqualFunc(a.Copies, b.Copies, func(x, y ImageCopy) bool {
		return x.Origin == y.Origin && x.Wanted == y.Wanted && x.Dismissed == y.Dismissed && defEqual(x.Def, y.Def) && x.Opaque == y.Opaque
	})
}

// clone is img with slices of its own: the state keeps no part of an
// image it was given or emitted.
func (img Image) clone() Image {
	img.Wanted = slices.Clone(img.Wanted)
	img.Servers = slices.Clone(img.Servers)
	img.Applied = slices.Clone(img.Applied)
	img.Copies = slices.Clone(img.Copies)
	for i := range img.Copies {
		img.Copies[i].Def = img.Copies[i].Def.clone()
	}
	return img
}

// defEqual compares two definitions field by field.
func defEqual(a, b ServerDef) bool {
	return a.Name == b.Name && a.Port == b.Port && a.Restart == b.Restart && a.Grace == b.Grace &&
		slices.Equal(a.DependsOn, b.DependsOn) && a.Task == b.Task && a.Enabled == b.Enabled && a.Digest == b.Digest
}
