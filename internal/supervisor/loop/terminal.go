package loop

import "github.com/padmk/portside/internal/supervisor/runview"

// Terminal is the connection that a terminal stream admitted for run of
// record rec writes its keystrokes and resizes on: the session the run
// view holds proven for that run, while the run is still the record's
// run, live, and the daemon may still write to it. It reports false
// otherwise, and nothing is written: a stream whose run ended or was
// replaced reaches no other run. It changes nothing.
func (s *State) Terminal(rec RecordID, run RunID) (uint64, bool) {
	sv := s.byID(rec)
	if sv == nil || sv.Run == "" || sv.Run != run || s.sealedOrClosing() {
		return 0, false
	}
	r := s.runs[sv.Run]
	if r == nil || r.Phase != Live {
		return 0, false
	}
	v := s.rv.Run(sv.Run)
	if v == nil {
		return 0, false
	}
	p, ok := v.Session.(runview.Proven)
	if !ok {
		return 0, false
	}
	return p.Conn, true
}
