package server

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor"
)

func (s *Server) bulk(w http.ResponseWriter, r *http.Request) {
	var body api.BulkRequest
	if err := readJSON(r, &body); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	names, batch, err := s.bulkTargets(body)
	if err != nil {
		fail(w, http.StatusNotFound, err)
		return
	}
	opt := supervisor.StartOptions{}
	if body.Wait {
		timeout, err := requestTimeout(body.Timeout, supervisor.ReadyTimeout)
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		opt = readyOptions(r, timeout)
	}

	var results []api.BulkResult
	switch body.Action {
	case "start":
		started := s.sup.StartTogether(names, opt) //nolint:contextcheck // starts and hooks outlive the request
		results = s.startResults(names, started, body.Wait)
	case "restart":
		started := s.sup.RestartTogether(names, opt) //nolint:contextcheck // restarts and hooks outlive the request
		results = s.startResults(names, started, body.Wait)
	case "stop":
		results = s.stopResults(names, batch)
	default:
		fail(w, http.StatusBadRequest, fmt.Errorf("unknown action %q", body.Action))
		return
	}
	writeJSON(w, http.StatusOK, api.BulkReply{Results: results})
}

// A stop of all servers captures the names and record IDs together. A
// start or restart of all servers only applies to enabled configuration.
func (s *Server) bulkTargets(body api.BulkRequest) ([]string, supervisor.StopBatch, error) {
	if body.All && body.Action == "stop" {
		names, batch := s.sup.DecideAllStops()
		return names, batch, nil
	}
	cfg := s.sup.Config()
	if !body.All {
		names, err := s.bulkNames(cfg, body)
		return names, nil, err
	}
	var names []string
	for _, sv := range cfg.Servers {
		if sv.Enabled {
			names = append(names, sv.Name)
		}
	}
	return names, nil, nil
}

// Configured servers come first, then temporary copies and retiring runs
// in request order, then additional targets of an explicit group action.
func (s *Server) bulkNames(cfg *config.Config, body api.BulkRequest) ([]string, error) {
	var extra []string
	configured := func(names []string, allowGroup bool) []string {
		var out []string
		for _, n := range names {
			// A temporary copy is always addressed by its exact name.
			if s.sup.IsTemporary(n) {
				extra = append(extra, n)
				continue
			}
			// Stopping a removed server by bare name still selects a group
			// of the same name. An exact server target never expands a group.
			if body.Action == "stop" && !configuredServer(cfg, n) && s.sup.Known(n) {
				extra = append(extra, n)
				if !allowGroup || !configuredGroup(cfg, n) {
					continue
				}
			}
			out = append(out, n)
		}
		return out
	}
	names, err := cfg.Resolve(config.Targets{
		Names:   configured(body.Names, true),
		Servers: configured(body.Servers, false),
	})
	if err != nil {
		return nil, err
	}
	if len(body.Groups) > 0 {
		members, err := s.sup.GroupTargets(body.Groups, body.Action)
		if err != nil {
			return nil, err
		}
		extra = append(extra, members...)
	}
	for _, n := range extra {
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	return names, nil
}

// configuredServer says the config has a server named n.
func configuredServer(cfg *config.Config, n string) bool {
	_, ok := cfg.Server(n)
	return ok
}

// configuredGroup says a configured server belongs to the group n.
func configuredGroup(cfg *config.Config, n string) bool {
	return slices.ContainsFunc(cfg.Servers, func(sv config.Server) bool { return sv.Group == n })
}

// Capture every target before dispatching any stop. Each goroutine owns
// one result slot so completion order cannot change the response.
func (s *Server) stopResults(names []string, batch supervisor.StopBatch) []api.BulkResult {
	if batch == nil {
		batch = s.sup.DecideStops(names)
	}
	results := make([]api.BulkResult, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			results[i].Name = name
			if err := s.sup.DismissDecided(name, batch); err != nil {
				failResult(&results[i], err)
			}
		})
	}
	wg.Wait()
	return results
}

func (s *Server) startResults(names []string, started []supervisor.Result, wait bool) []api.BulkResult {
	results := make([]api.BulkResult, len(names))
	for i, r := range started {
		result := &results[i]
		result.Name = names[i]
		if r.Err != nil {
			failResult(result, r.Err)
			continue
		}
		if !wait {
			continue
		}
		view, current := s.sup.ReplyView(r, s.opt.Port)
		if !current {
			failResult(result, supervisor.ErrReplacedSince)
			continue
		}
		result.Server = view
	}
	return results
}

// failResult sets the result's error: the result names its server, so a start
// that did not become ready gives only its reason.
func failResult(r *api.BulkResult, err error) {
	r.Error = err.Error()
	if notReady, ok := errors.AsType[*supervisor.NotReadyError](err); ok {
		r.Error = notReady.Reason
	}
	_, r.Code, r.Retryable = errorKind(err)
}
