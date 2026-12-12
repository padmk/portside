package shim

import (
	"os"

	"example.com/dep" // want `the shim may import only`
	"m/internal/app"
	"m/internal/procgroup"
	"m/internal/shim/sub"
	"m/user" // want `the shim may import only`
)

var _ = []any{os.Getpid, dep.X, app.ID, procgroup.Of, sub.Y, user.X}
