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

// launchRetireFails: a Stop during the start leaves the directory the
// publication answers to unwanted, and its retirement fails. The failure is
// shown on the record and the run is released at once.
func launchRetireFails(w *world) {
	w.request("start", "a")
	w.runAll(runEffectOf[rv.Publish](""))
	pub := w.mustHold(runEffectOf[rv.Publish](""), "publish")
	if pub == 0 {
		return
	}
	run := rv.RunOf(w.out[pub].(loop.RunEffect).E)
	w.request("stop", "a")
	w.stepOut(w.carry(runEffectOf[rv.Publish](""))) // the publication answers OK
	w.take(retireOf(run), failRetire)
	if w.bad != "" {
		return
	}
	w.runAll(nil)
	if _, ok := w.st.Run(run); ok {
		w.fail("script: the run %s was not released after its failed retirement", run)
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
