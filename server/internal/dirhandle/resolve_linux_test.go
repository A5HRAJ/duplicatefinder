//go:build linux

package dirhandle

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Resolve gives the folder's real path through a symlink, and leaves nothing
// open on it: DSM's unmount stops any process holding a folder open on a disk
// that is being unplugged.
func TestResolveLeavesNothingOpen(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(root, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	got, err := Resolve(link)
	if err != nil || got != real {
		t.Fatalf("Resolve(%s) = %q, %v; want %q", link, got, err, real)
	}
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if to, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name())); err == nil && strings.HasPrefix(to, root) {
			t.Errorf("descriptor %s is still open on %s", e.Name(), to)
		}
	}
	if _, err := Resolve(filepath.Join(root, "missing")); err == nil {
		t.Error("a missing folder resolved")
	}
}
