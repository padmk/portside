package shim

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLockMustBeHeldThroughDescriptor0: another open file of the lock that
// holds it does not pass s1 for the descriptor the shim was given.
func TestLockMustBeHeldThroughDescriptor0(t *testing.T) {
	r := newRun(t, "sleep", "0")
	held := r.lock(t)
	defer held.Close()
	if err := checkLock(held, r.dir); err != nil {
		t.Fatalf("the holding descriptor fails s1: %v", err)
	}
	other, err := os.Open(filepath.Join(r.dir, LockFile))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := checkLock(other, r.dir); err == nil {
		t.Fatal("a descriptor that does not hold the lock passed s1")
	}
}

// TestSpecWithRepeatedNameIsRefused: s2 cannot tell which PATH the gate
// would use, so it refuses an env that sets one twice.
func TestSpecWithRepeatedNameIsRefused(t *testing.T) {
	r := newRun(t, "sleep", "0")
	r.spec.Env = []string{"PATH=/nowhere", "HOME=/", "PATH=/usr/bin:/bin"}
	r.lock(t).Close()
	if _, _, err := readSpec(r.dir); err == nil || !strings.Contains(err.Error(), "PATH") {
		t.Fatalf("readSpec = %v, want PATH refused", err)
	}
}
