package main

// A file the duplicates scan cannot read must be reported, never dropped in
// silence: its copy then looks unique, and a scan that says nothing reads as
// "no duplicates here". On a DS124 a USB disk unplugged while a scan read it
// ended "completed" with no duplicates and no problems, where the disk held
// two pairs.

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dupfinder/internal/dirhandle"
)

func mkPair(t *testing.T, dir, a, b string, body []byte) []fEnt {
	t.Helper()
	var out []fEnt
	for _, n := range []string{a, b} {
		p := filepath.Join(dir, n)
		if err := os.WriteFile(p, body, 0o644); err != nil {
			t.Fatal(err)
		}
		fi, _ := os.Lstat(p)
		out = append(out, fEnt{path: p, name: n, dir: dir, size: fi.Size(), mod: fi.ModTime(), rel: n, link: linkOf(fi)})
	}
	return out
}

func TestDuplicateScanReportsFilesItCouldNotRead(t *testing.T) {
	dir := t.TempDir()
	files := mkPair(t, dir, "a1.bin", "a2.bin", bytes.Repeat([]byte("a"), 100<<10))
	files = append(files, mkPair(t, dir, "b1.bin", "b2.bin", bytes.Repeat([]byte("b"), 200<<10))...)
	// b2 can no longer be read when its turn comes: its disk went away.
	if err := os.Remove(filepath.Join(dir, "b2.bin")); err != nil {
		t.Fatal(err)
	}
	s := &Server{}
	acc := newGroupTop(dupFileCap)
	cancel := make(chan struct{})
	if !s.dupWindow(files, MatchOpts{}, &hashCache{ents: map[uint64]hcEnt{}, gen: 1}, cancel, acc, 0, 1) {
		t.Fatal("cancelled")
	}
	groups, trunc := acc.final(s, dupFileCap, cancel)
	if len(groups) != 1 || groups[0].Files[0].Name != "a1.bin" {
		t.Fatalf("want only the readable pair, got %+v", groups)
	}
	if trunc != nil {
		t.Errorf("an unreadable file is not a cut-short result: %+v", trunc)
	}
	errs := acc.unreadableErrors()
	if len(errs) != 1 || !strings.HasPrefix(errs[0], filepath.Join(dir, "b2.bin")+": could not be read") ||
		!strings.Contains(errs[0], "no such file") || strings.Contains(errs[0], "/proc/self/fd") {
		t.Fatalf("the unreadable file must be reported with its reason, got %q", errs)
	}
}

// The same on the route taken by sizes too common for one window.
func TestSkewedKeyReportsFilesItCouldNotRead(t *testing.T) {
	oldCap, oldWin := dupKeyFileCap, dupWindowFiles
	dupKeyFileCap, dupWindowFiles = 5, 4
	defer func() { dupKeyFileCap, dupWindowFiles = oldCap, oldWin }()

	dir := t.TempDir()
	sp, err := newSpill(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.close()
	const size = 64
	var mod time.Time
	for i := 0; i < 20; i++ {
		body := []byte(fmt.Sprintf("%063d\n", i))
		if i >= 18 {
			body = []byte(fmt.Sprintf("%063d\n", 999))
		}
		rel := fmt.Sprintf("f%02d.bin", i)
		if err := os.WriteFile(filepath.Join(dir, rel), body, 0o644); err != nil {
			t.Fatal(err)
		}
		fi, _ := os.Stat(filepath.Join(dir, rel))
		mod = fi.ModTime()
		if err := sp.add(0, &fEnt{size: size, mod: mod, rel: rel, name: rel}); err != nil {
			t.Fatal(err)
		}
	}
	os.Remove(filepath.Join(dir, "f19.bin")) // half of the only pair
	key := candHash(&fEnt{size: size, mod: mod}, MatchOpts{})
	s := &Server{}
	acc := newGroupTop(dupFileCap)
	missing := 0
	if err := s.resolveSkewedKey(sp, key, ScanReq{Tool: "duplicates"}, nil, nil,
		[]*dirhandle.Handle{nil}, []string{dir}, make(chan struct{}), acc, 16, 96, &missing); err != nil {
		t.Fatal(err)
	}
	groups, trunc := acc.final(s, dupFileCap, nil)
	if len(groups) != 0 {
		t.Fatalf("half a pair cannot group: %+v", groups)
	}
	if trunc != nil {
		t.Errorf("an unreadable file is not a cut-short result: %+v", trunc)
	}
	errs := acc.unreadableErrors()
	if len(errs) != 1 || !strings.HasPrefix(errs[0], filepath.Join(dir, "f19.bin")+": could not be read") {
		t.Fatalf("the unreadable file must be reported, got %q", errs)
	}
}

// The report is bounded like the walk's, and the overflow is counted.
func TestUnreadableReportIsBounded(t *testing.T) {
	acc := newGroupTop(dupFileCap)
	for i := 0; i < walkErrCap+3; i++ {
		acc.noteUnreadable(fmt.Sprintf("/v/f%06d", i), os.ErrNotExist)
	}
	errs := acc.unreadableErrors()
	if len(errs) != walkErrCap+1 || errs[len(errs)-1] != "… and 3 more files could not be read" {
		t.Fatalf("want %d lines ending with the overflow count, got %d ending %q", walkErrCap+1, len(errs), errs[len(errs)-1])
	}
}
