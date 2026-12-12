package check

import (
	"github.com/padmk/portside/internal/supervisor/loop"
	rv "github.com/padmk/portside/internal/supervisor/runview"
)

// retireOf holds the Retire of run ("" for any run).
func retireOf(run string) hold {
	return func(e loop.Effect) bool {
		x, ok := e.(loop.Retire)
		return ok && (run == "" || x.Run == run)
	}
}

// failRetire is the variant of a Retire whose rename fails.
const failRetire = 1

// launchRetireRetry: a Stop during the start leaves the directory the
// publication answers to unwanted, and its retirement fails each time. The
// failure is shown on the record while it is tried again after a backoff;
// after RetireRetries more tries the run is released, and the error stays
// on the record.
func launchRetireRetry(w *world) {
	w.request("start", "a")
	w.runAll(runEffectOf[rv.Publish](""))
	pub := w.mustHold(runEffectOf[rv.Publish](""), "publish")
	if pub == 0 {
		return
	}
	run := rv.RunOf(w.out[pub].(loop.RunEffect).E)
	w.request("stop", "a")
	w.stepOut(w.carry(runEffectOf[rv.Publish](""))) // the publication answers OK
	for attempt := 0; attempt <= loop.RetireRetries; attempt++ {
		w.take(retireOf(run), failRetire)
		if w.bad != "" {
			return
		}
		if _, live := w.st.Run(run); live && !viewShows(w.st.Views(), "a", "could not retire") {
			w.fail("script: the failed retirement of %s is not shown on its server", run)
			return
		}
		if attempt < loop.RetireRetries {
			w.at(w.now + loop.Second<<attempt)
		}
	}
	w.runAll(nil)
	if _, ok := w.st.Run(run); ok {
		w.fail("script: the run %s was not released after %d failed retirements", run, loop.RetireRetries+1)
	}
	if !viewShows(w.st.Views(), "a", "could not retire") {
		w.fail("script: the failed retirement of %s is not shown after its release", run)
	}
}

// launchRetireSucceeds: a published directory of a removed server is
// retired, and the run is released only once the retirement answered.
func launchRetireSucceeds(w *world) {
	w.request("start", "a")
	w.runAll(runEffectOf[rv.Publish](""))
	pub := w.mustHold(runEffectOf[rv.Publish](""), "publish")
	if pub == 0 {
		return
	}
	run := rv.RunOf(w.out[pub].(loop.RunEffect).E)
	w.raw("reload", "", func(id loop.WaiterID) loop.Event { return w.reloadTo(id, nil, loop.Rename{}, "") })
	w.stepOut(w.carry(runEffectOf[rv.Publish](""))) // the publication answers OK
	retire := w.mustHold(retireOf(run), "retirement")
	if retire == 0 {
		return
	}
	if _, ok := w.st.Run(run); !ok {
		w.fail("script: the run %s was released before its directory was retired", run)
	}
	w.runAll(nil)
	if _, ok := w.st.Run(run); ok {
		w.fail("script: the run %s was not released after its directory was retired", run)
	}
	if d := w.dirs[run]; d != nil && d.state != gone {
		w.fail("script: the directory of %s is still in the inventory", run)
	}
}
