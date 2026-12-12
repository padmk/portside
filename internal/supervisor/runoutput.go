package supervisor

import (
	"sync"

	"github.com/padmk/portside/internal/logbuf"
)

// runOutput is one run's own output for the terminal streams bound to it:
// what the run wrote from child.json's logStart on, kept in memory, and a
// signal that this daemon shows no more of it, with the reason. The host
// owns it while the loop holds the run; a stream that still reads it keeps
// it until the stream ends.
type runOutput struct {
	lb   *logbuf.LogBuffer
	done chan struct{}
	once sync.Once
	// why is set before done is closed.
	why string
}

func newRunOutput() *runOutput {
	return &runOutput{lb: logbuf.NewMemoryLog(), done: make(chan struct{})}
}

// end says this daemon shows no more of the run's output, for why:
// EndRunEnded once its last read (the final drain) is in the buffer,
// EndDetached once the host stopped following a run that goes on. The
// first call decides. A nil output ignores it.
func (o *runOutput) end(why string) {
	if o != nil {
		o.once.Do(func() {
			o.why = why
			close(o.done)
		})
	}
}
