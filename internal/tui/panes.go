package tui

import (
	"github.com/padmk/portside/internal/tui/containers"
	"github.com/padmk/portside/internal/tui/detail"
	"github.com/padmk/portside/internal/tui/logs"
	"github.com/padmk/portside/internal/tui/ports"
	"github.com/padmk/portside/internal/tui/servers"
	"github.com/padmk/portside/internal/tui/ui"
)

// newPanes creates the left column's panes, top to bottom, and the right
// pane: the servers first, which always show; the root model shows the
// containers and the ports when they belong on screen (syncLeft). The
// right pane shows the selected server, or the selected container.
func newPanes() (left []ui.Pane, right ui.Pane) {
	return []ui.Pane{servers.New(), containers.New(), ports.New()}, containers.NewMain(detail.New(logs.New()))
}
