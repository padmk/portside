package viewfmt

import (
	"os"
	"os/exec"
)

// EditorName is the editor command: $VISUAL, else $EDITOR, else vi.
func EditorName() string {
	for _, k := range []string{"VISUAL", "EDITOR"} {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return "vi"
}

// EditorCommand runs the user's text editor on file in this terminal,
// for the command line's `config edit` and the terminal UI's `:config`. The editor command goes through sh, as
// git runs it, so it may hold arguments and quotes ("code --wait"); the file
// is passed as one argument and never interpreted by the shell. The caller
// connects the terminal.
func EditorCommand(file string) *exec.Cmd {
	// An editor runs until the user closes it; the terminal UI hangs it up
	// when the UI ends (ui.Process).
	return exec.Command("/bin/sh", "-c", EditorName()+` "$1"`, "sh", file) //nolint:noctx // see above
}
