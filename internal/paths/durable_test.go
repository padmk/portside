package paths

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// onlyEntries fails unless dir holds exactly names: no temporary file is
// left behind.
func onlyEntries(t *testing.T, dir string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if strings.Join(got, ",") != strings.Join(names, ",") {
		t.Fatalf("directory holds %v, want %v", got, names)
	}
}

func TestWriteDurable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	for _, data := range []string{"first", "second"} {
		if err := WriteDurable(path, []byte(data)); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(path); string(got) != data {
			t.Fatalf("file holds %q, want %q", got, data)
		}
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != FileMode {
		t.Fatalf("mode %v, want %v", st.Mode().Perm(), FileMode)
	}
	onlyEntries(t, dir, "state.json")

	if err := WriteDurable(filepath.Join(dir, "missing", "x"), nil); err == nil {
		t.Fatal("a write into a missing directory succeeded")
	}
}

func TestWriteOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settled")
	created, err := WriteOnce(path, []byte("first"))
	if err != nil || !created {
		t.Fatalf("first write: created %v, err %v", created, err)
	}
	created, err = WriteOnce(path, []byte("second"))
	if err != nil || created {
		t.Fatalf("second write: created %v, err %v; want an existing file kept", created, err)
	}
	if got, _ := os.ReadFile(path); string(got) != "first" {
		t.Fatalf("file holds %q, want the first write", got)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != FileMode {
		t.Fatalf("mode %v, want %v", st.Mode().Perm(), FileMode)
	}
	onlyEntries(t, dir, "settled")

	if created, err := WriteOnce(filepath.Join(dir, "missing", "x"), nil); err == nil || created {
		t.Fatalf("a write into a missing directory: created %v, err %v", created, err)
	}
}

func TestCheckSockPath(t *testing.T) {
	limit := SockPathLimit()
	if err := CheckSockPath("/" + strings.Repeat("s", limit-1)); err != nil {
		t.Fatalf("a path of %d bytes refused: %v", limit, err)
	}
	err := CheckSockPath("/" + strings.Repeat("s", limit))
	if err == nil {
		t.Fatalf("a path of %d bytes accepted", limit+1)
	}
	if !strings.Contains(err.Error(), strconv.Itoa(limit)) {
		t.Fatalf("error %q does not name the limit", err)
	}
}
