package host

import (
	"sync"

	"github.com/padmk/portside/internal/logbuf"
)

// Why a run's output ends, sent to its terminal streams.
const (
	EndRunEnded = "the run ended"
	// EndDetached: the daemon stopped following a run that goes on (an
	// update or a daemon stop); the next daemon shows the rest of it.
	EndDetached = "the daemon stopped following the run"
)

// RunOutput is one run's own output for the terminal streams bound to it:
// what the run wrote from child.json's logStart on, kept in memory, and a
// signal that this daemon shows no more of it, with the reason. The host
// owns it while the loop holds the run; a stream that still reads it keeps
// it until the stream ends.
type RunOutput struct {
	lb   *logbuf.LogBuffer
	done chan struct{}
	once sync.Once
	// why is set before done is closed.
	why string
}

// Log is the output; Done is closed once it is final, and Why then says
// why.
func (o *RunOutput) Log() *logbuf.LogBuffer { return o.lb }
func (o *RunOutput) Done() <-chan struct{}  { return o.done }
func (o *RunOutput) Why() string            { return o.why }

func newRunOutput() *RunOutput {
	return &RunOutput{lb: logbuf.NewMemoryLog(), done: make(chan struct{})}
}

// end says this daemon shows no more of the run's output, for why:
// EndRunEnded once its last read (the final drain) is in the buffer,
// EndDetached once the host stopped following a run that goes on. The
// first call decides. A nil output ignores it.
func (o *RunOutput) end(why string) {
	if o != nil {
		o.once.Do(func() {
			o.why = why
			close(o.done)
		})
	}
}
