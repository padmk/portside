package loop

// hookCrashed counts a crash of the record and opens the incident it names.
func (s *State) hookCrashed(e HookCrashed) {
	if sv := s.byID(e.Record); sv != nil {
		sv.Hooks.Streak++
		openIncident(sv, e.Incident, e.Since)
	}
}

// hookProblem opens the incident a hook reported for the record.
func (s *State) hookProblem(e HookProblem) {
	if sv := s.byID(e.Record); sv != nil {
		openIncident(sv, e.Incident, e.Since)
	}
}

// hookRecovered ends the record's streak and incident.
func (s *State) hookRecovered(e HookRecovered) {
	if sv := s.byID(e.Record); sv != nil {
		sv.Hooks = HookState{}
	}
}

// openIncident sets sv's incident to event; a problem already open keeps
// its start, and an empty event opens nothing.
func openIncident(sv *Server, event string, since int64) {
	if event == "" {
		return
	}
	if sv.Hooks.Incident == "" {
		sv.Hooks.Since = since
	}
	sv.Hooks.Incident = event
}

// setSchedule sets the record's schedule expression and next run.
func (s *State) setSchedule(e SetSchedule) {
	if sv := s.byID(e.Record); sv != nil {
		sv.Schedule.Expr, sv.Schedule.Next = e.Expr, e.Next
	}
}

// scheduleRan records the latest scheduled run of the record.
func (s *State) scheduleRan(e ScheduleRan) {
	if sv := s.byID(e.Record); sv != nil {
		sv.Schedule.Last = e.At
	}
}
