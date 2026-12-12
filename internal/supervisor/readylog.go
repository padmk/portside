package supervisor

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"time"
)

// readyLogLine bounds the unfinished line kept while waiting for a newline.
const readyLogLine = 64 << 10

// readyLogTimeout bounds a run's wait for its ready_log line, counted from
// its start: after it the process keeps running but stays unready with a
// note, satisfies no dependent and no longer holds up an upgrade in place;
// a matching line that comes later does not count.
var readyLogTimeout = 2 * time.Minute

// awaitingReadyLogLocked reports whether p's live run still waits for its
// ready_log line at now, within readyLogTimeout.
func awaitingReadyLogLocked(p *proc, now time.Time) bool {
	return p.live() != nil && p.next() == nil && p.status() == Starting &&
		p.running.ReadyLog != "" && !p.logReady.Load() && !readyLogExpired(p.startedAt, now)
}

// readyLogExpired reports whether a run started at started has waited
// readyLogTimeout for its ready_log line at now.
func readyLogExpired(started, now time.Time) bool {
	return !started.IsZero() && now.Sub(started) >= readyLogTimeout
}

// readyLogTimeoutText is readyLogTimeout as notes say it, "2m".
func readyLogTimeoutText() string {
	if readyLogTimeout%time.Minute == 0 {
		return fmt.Sprintf("%dm", readyLogTimeout/time.Minute)
	}
	return readyLogTimeout.String()
}

// readyLogTimeoutNote is the note of a run whose wait for a line matching
// pattern expired.
func readyLogTimeoutNote(pattern string) string {
	return fmt.Sprintf("no line matching %s within %s", pattern, readyLogTimeoutText())
}

// readyMatcher marks p ready by its log once a whole line of its output
// (ended by a newline) matches re. Its watch method is a LogBuffer.WatchLines
// function: it runs under the log buffer's lock, so it only sets an atomic,
// and line, the unfinished line between chunks, is read under that lock too.
type readyMatcher struct {
	p        *proc
	re       *regexp.Regexp
	line     []byte
	deadline time.Time // a line after it does not count; zero for none
}

// newReadyMatcher starts matching with pending, an unfinished line carried
// over from a v0.12.2 daemon before an upgrade.
func newReadyMatcher(p *proc, re *regexp.Regexp, pending []byte, deadline time.Time) *readyMatcher {
	return &readyMatcher{p: p, re: re, line: slices.Clone(pending), deadline: deadline}
}

func (m *readyMatcher) watch(chunk []byte) bool {
	if !m.deadline.IsZero() && !time.Now().Before(m.deadline) {
		return true // the wait is over: nothing more to match
	}
	m.line = append(m.line, chunk...)
	for {
		i := bytes.IndexByte(m.line, '\n')
		if i < 0 {
			break
		}
		if m.re.MatchString(PlainLine(string(m.line[:i]))) {
			m.p.logReady.Store(true)
			return true
		}
		m.line = m.line[i+1:]
	}
	if len(m.line) > readyLogLine {
		m.line = m.line[len(m.line)-readyLogLine:]
	}
	return false
}

// installReadyLog makes p wait for a line matching pattern (checked when the
// config loaded) until the run started at started has waited
// readyLogTimeout, continuing the unfinished line pending; "" stops waiting.
func installReadyLog(p *proc, pattern string, pending []byte, started time.Time) {
	p.readyMatch = nil
	if pattern != "" {
		if re, err := regexp.Compile(pattern); err == nil {
			p.readyMatch = newReadyMatcher(p, re, pending, started.Add(readyLogTimeout))
			p.logs.WatchLines(p.readyMatch.watch)
			return
		}
		p.logReady.Store(true)
	}
	p.logs.WatchLines(nil)
}
