package main

// Move-time full verification (the dialog's "Verify file contents after
// moving", daemon side). The fake File Station here maps one share onto a
// real temp directory and really renames on CopyMove, so the daemon's
// verification reads run against real bytes — and an afterMove hook lets a
// test corrupt or hide the destination in exactly the window verification
// exists to police: after the move, before the read-back.

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type moveVerifyFake struct {
	root      string            // real path of the "Backups" share
	afterMove func(dest string) // called with the real destination path after a rename
	created   []string          // CreateFolder calls, share-space
	// breakStatus makes EVERY CopyMove status reply die on the wire after the
	// move itself really happened — DSM that never answers again, the
	// lost-answer case the staging safety guards exist for.
	breakStatus bool
	// lostStatus kills only the next N status replies: a web server that
	// drops a few answers while File Station carries on.
	lostStatus int
	// slowMove holds each started move back until the first status poll that
	// gets through: a task still running when its progress cannot be read.
	slowMove bool
	pending  [][2]string // started but not yet performed: {src, dst}
	// lostStart kills the reply to the next CopyMove start after the task has
	// been accepted; with slowMove the move then lands only after
	// landAfterInfo more getinfo calls — a long copy whose start was never
	// acknowledged.
	lostStart     bool
	landAfterInfo int
	// dropStart kills the next CopyMove start BEFORE DSM accepts it: the
	// answer is lost and no task exists.
	dropStart bool
	// tasks is File Station's background task list: every accepted CopyMove
	// start, finished once it has landed. noTaskList makes reading the list
	// fail, as a DSM that cannot answer it would.
	tasks      []fakeTask
	noTaskList bool
	// leaveInStaging makes File Station report the move OUT of a staging
	// folder finished while the file is still in it (copied, not moved): the
	// case where deleting the staging folder afterwards would delete a file.
	leaveInStaging bool
	// recursiveDeletes counts Delete calls that did not ask for
	// recursive=false.
	recursiveDeletes int
	// copies counts CopyMove starts with remove_src=false; afterCopy is
	// called with the real path of each copy once it lands.
	copies    int
	afterCopy func(dest string)
	// deleted records every path a Delete removed, share-space.
	deleted []string
	// storeAs, when set, is the name a copy or move lands under: a
	// destination that cannot store every name, as File Station does onto
	// an exFAT disk ("what?.bin" arrives as "what-.bin"), silently.
	storeAs func(name string) string
	// loseStagingInfo makes every getinfo that asks about a staging folder's
	// entries lose its reply, as a dropped connection would.
	loseStagingInfo bool
	// uploads counts the files Upload wrote.
	uploads int
	// fillDest, when nonzero, is a destination that fills up partway: every
	// CopyMove writes half of each file there, leaves the source where it
	// is, and answers with this error code.
	fillDest int
	// onRename and onDelete, when set, are asked first about each Rename or
	// Delete (share-space); false fails it, as a File Station error would.
	onRename func(path, name string) bool
	onDelete func(path string) bool
	// onCreate is told of each CreateFolder before it is made.
	onCreate func(path, name string)
	// falseDelete, when it returns true for a path, answers its Delete as
	// done without deleting anything: DSM on a damaged disk.
	falseDelete func(path string) bool
	// away makes the share's disk unplugged: DSM drops the shared folder,
	// and every lookup in it, the share itself included, finds nothing.
	away bool
	// lostRename, when it returns true for a Rename (share-space path and new
	// name), performs it and then loses the reply; loseInfo loses the reply
	// to every getinfo asking about a path it returns true for.
	lostRename func(path, name string) bool
	loseInfo   func(path string) bool
}

// hangUp drops the connection without a reply: an answer lost on the wire.
func hangUp(w http.ResponseWriter) bool {
	if hj, ok := w.(http.Hijacker); ok {
		if conn, _, err := hj.Hijack(); err == nil {
			conn.Close()
			return true
		}
	}
	return false
}

type fakeTask struct {
	src, dest string
	removeSrc bool
	crtime    int64
	finished  bool
}

// landPending performs every started-but-held move and marks its task done.
func (f *moveVerifyFake) landPending() {
	for _, mv := range f.pending {
		os.Rename(mv[0], mv[1])
	}
	f.pending = nil
	for i := range f.tasks {
		f.tasks[i].finished = true
	}
}

// copyTree copies a file or folder with its modified times, as File
// Station's copy does.
func copyTree(src, dst string) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if fi.IsDir() {
		if err := os.Mkdir(dst, 0o755); err != nil {
			return err
		}
		ents, _ := os.ReadDir(src)
		for _, e := range ents {
			if err := copyTree(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
				return err
			}
		}
		return nil
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.WriteFile(dst, b, 0o644); err != nil {
		return err
	}
	return os.Chtimes(dst, fi.ModTime(), fi.ModTime())
}

func (f *moveVerifyFake) real(share string) string {
	return filepath.Join(f.root, strings.TrimPrefix(share, "/Backups"))
}

func newMoveVerifyFake(t *testing.T) (*moveVerifyFake, *fsSession) {
	t.Helper()
	f := &moveVerifyFake{root: t.TempDir()}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			r.ParseMultipartForm(32 << 20)
		} else {
			r.ParseForm()
		}
		switch r.FormValue("api") {
		case "SYNO.API.Info":
			fakeInfo(w, r.FormValue("query"))
		case "SYNO.FileStation.Upload":
			// Never overwrites, like File Station without the overwrite
			// parameter: an existing name is 1805.
			src, hdr, err := r.FormFile("file")
			if err != nil {
				fakeEnv(w, 1800, nil)
				return
			}
			defer src.Close()
			out, err := os.OpenFile(filepath.Join(f.real(r.FormValue("path")), hdr.Filename), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
			if err != nil {
				code := 1800
				if os.IsExist(err) {
					code = 1805
				}
				fakeEnv(w, code, nil)
				return
			}
			defer out.Close()
			if _, err := io.Copy(out, src); err != nil {
				fakeEnv(w, 1800, nil)
				return
			}
			f.uploads++
			fakeEnv(w, 0, nil)
		case "SYNO.FileStation.List":
			switch r.FormValue("method") {
			case "list_share":
				fakeEnv(w, 0, map[string]any{"shares": []map[string]any{
					{"name": "Backups", "additional": map[string]any{"real_path": f.root}},
				}})
			case "list":
				var dir string
				json.Unmarshal([]byte(r.FormValue("folder_path")), &dir)
				ents, err := os.ReadDir(f.real(dir))
				if err != nil {
					fakeEnv(w, 408, nil)
					return
				}
				files := []map[string]any{}
				for _, e := range ents {
					files = append(files, map[string]any{"name": e.Name(), "isdir": e.IsDir(), "path": dir + "/" + e.Name()})
				}
				fakeEnv(w, 0, map[string]any{"files": files, "total": len(files), "offset": 0})
			case "getinfo":
				if len(f.pending) > 0 && f.landAfterInfo > 0 {
					if f.landAfterInfo--; f.landAfterInfo == 0 {
						f.landPending()
					}
				}
				var paths []string
				json.Unmarshal([]byte(r.FormValue("path")), &paths)
				if f.loseInfo != nil {
					for _, p := range paths {
						if f.loseInfo(p) && hangUp(w) {
							return
						}
					}
				}
				if f.loseStagingInfo {
					for _, p := range paths {
						if strings.Contains(p, ".dupfinder-tmp-") {
							if hj, ok := w.(http.Hijacker); ok {
								if conn, _, err := hj.Hijack(); err == nil {
									conn.Close()
									return
								}
							}
						}
					}
				}
				files := make([]map[string]any, 0, len(paths))
				for _, p := range paths {
					st, err := os.Stat(f.real(p))
					if err != nil || f.away {
						files = append(files, map[string]any{"path": p, "code": 408})
						continue
					}
					files = append(files, map[string]any{
						"path": p, "isdir": st.IsDir(),
						"additional": map[string]any{
							"size": st.Size(),
							"time": map[string]any{"mtime": st.ModTime().Unix()},
						},
					})
				}
				fakeEnv(w, 0, map[string]any{"files": files})
			default:
				t.Errorf("unexpected List method %s", r.FormValue("method"))
			}
		case "SYNO.FileStation.CreateFolder":
			var dirs, names []string
			json.Unmarshal([]byte(r.FormValue("folder_path")), &dirs)
			json.Unmarshal([]byte(r.FormValue("name")), &names)
			for i := range dirs {
				full := dirs[i] + "/" + names[i]
				if f.onCreate != nil {
					f.onCreate(dirs[i], names[i])
				}
				f.created = append(f.created, full)
				if r.FormValue("force_parent") == "true" {
					os.MkdirAll(f.real(full), 0o755)
				} else {
					os.Mkdir(f.real(full), 0o755)
				}
			}
			fakeEnv(w, 0, map[string]any{"folders": []any{}})
		case "SYNO.FileStation.BackgroundTask":
			if f.noTaskList {
				fakeEnv(w, 401, nil)
				return
			}
			tasks := []map[string]any{}
			for _, tk := range f.tasks {
				tasks = append(tasks, map[string]any{
					"api": "SYNO.FileStation.CopyMove", "method": "start", "taskid": "t1",
					"finished": tk.finished, "crtime": tk.crtime, "path": tk.src,
					"params": map[string]any{"path": []string{tk.src},
						"dest_folder_path": tk.dest, "remove_src": tk.removeSrc},
				})
			}
			fakeEnv(w, 0, map[string]any{"tasks": tasks, "total": len(tasks)})
		case "SYNO.FileStation.CopyMove":
			if r.FormValue("method") == "start" {
				if f.dropStart {
					f.dropStart = false
					if hj, ok := w.(http.Hijacker); ok {
						if conn, _, err := hj.Hijack(); err == nil {
							conn.Close() // never reached File Station
							return
						}
					}
				}
				var srcs []string
				json.Unmarshal([]byte(r.FormValue("path")), &srcs)
				// dest_folder_path arrives as a JSON-quoted string (matching
				// copyMoveOnce); tolerate an array form too.
				destDir := r.FormValue("dest_folder_path")
				var ds string
				var dd []string
				if json.Unmarshal([]byte(destDir), &ds) == nil {
					destDir = ds
				} else if json.Unmarshal([]byte(destDir), &dd) == nil && len(dd) > 0 {
					destDir = dd[0]
				}
				for _, sp := range srcs {
					name := filepath.Base(sp)
					if f.storeAs != nil {
						name = f.storeAs(name)
					}
					dst := f.real(destDir + "/" + name)
					if f.fillDest != 0 {
						b, _ := os.ReadFile(f.real(sp))
						os.WriteFile(dst, b[:len(b)/2], 0o644)
						fakeEnv(w, f.fillDest, nil)
						return
					}
					if r.FormValue("remove_src") == "false" {
						f.copies++
						if err := copyTree(f.real(sp), dst); err != nil {
							fakeEnv(w, 1001, nil)
							return
						}
						if f.afterCopy != nil {
							f.afterCopy(dst)
						}
						continue
					}
					if f.slowMove {
						f.pending = append(f.pending, [2]string{f.real(sp), dst})
						f.tasks = append(f.tasks, fakeTask{src: sp, dest: destDir, removeSrc: true, crtime: time.Now().Unix()})
						continue
					}
					if f.leaveInStaging && strings.Contains(sp, ".dupfinder-tmp-") {
						b, _ := os.ReadFile(f.real(sp))
						os.WriteFile(dst, b, 0o644)
						continue
					}
					if err := os.Rename(f.real(sp), dst); err != nil {
						fakeEnv(w, 1001, nil)
						return
					}
					if f.afterMove != nil {
						f.afterMove(dst)
					}
				}
				if f.lostStart {
					f.lostStart = false
					if hj, ok := w.(http.Hijacker); ok {
						if conn, _, err := hj.Hijack(); err == nil {
							conn.Close() // accepted, but the answer never arrives
							return
						}
					}
				}
				fakeEnv(w, 0, map[string]string{"taskid": "t1"})
				return
			}
			if f.breakStatus || f.lostStatus > 0 {
				if f.lostStatus > 0 {
					f.lostStatus--
				}
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						conn.Close() // the reply dies on the wire
						return
					}
				}
			}
			f.landPending()
			fakeEnv(w, 0, map[string]any{"finished": true})
		case "SYNO.FileStation.Rename":
			var ps, ns []string
			json.Unmarshal([]byte(r.FormValue("path")), &ps)
			json.Unmarshal([]byte(r.FormValue("name")), &ns)
			for i := range ps {
				if f.onRename != nil && !f.onRename(ps[i], ns[i]) {
					fakeEnv(w, 900, nil)
					return
				}
				os.Rename(f.real(ps[i]), filepath.Join(filepath.Dir(f.real(ps[i])), ns[i]))
				if f.lostRename != nil && f.lostRename(ps[i], ns[i]) && hangUp(w) {
					return
				}
			}
			fakeEnv(w, 0, nil)
		case "SYNO.FileStation.Delete":
			if r.FormValue("method") == "status" {
				fakeEnv(w, 0, map[string]any{"finished": true})
				return
			}
			var dp []string
			json.Unmarshal([]byte(r.FormValue("path")), &dp)
			if r.FormValue("recursive") != "false" {
				f.recursiveDeletes++
			}
			for _, p := range dp {
				if f.onDelete != nil && !f.onDelete(p) {
					fakeEnv(w, 900, nil)
					return
				}
				if f.falseDelete != nil && f.falseDelete(p) {
					continue
				}
				// Real DSM semantics: recursive=false refuses a non-empty folder.
				rm := os.RemoveAll
				if r.FormValue("recursive") == "false" {
					rm = os.Remove
				}
				if err := rm(f.real(p)); err != nil {
					fakeEnv(w, 900, nil)
					return
				}
				f.deleted = append(f.deleted, p)
			}
			if r.FormValue("method") == "start" {
				fakeEnv(w, 0, map[string]any{"taskid": "d1"})
				return
			}
			fakeEnv(w, 0, map[string]any{"finished": true})
		default:
			t.Errorf("unexpected api %s", r.FormValue("api"))
		}
	}))
	t.Cleanup(ts.Close)
	return f, &fsSession{base: ts.URL}
}

// mkMoveFile writes an 80 KiB file (big enough that rot can hide past the
// 64 KiB prefix) and returns its path plus the identity a duplicates scan
// would have recorded: size, mtime, prefix fingerprint and FULL hash.
func mkMoveFile(t *testing.T, f *moveVerifyFake, name string) (string, entIdent, []byte) {
	t.Helper()
	body := bytes.Repeat([]byte{0x42}, 80*1024)
	p := filepath.Join(f.root, name)
	if err := os.WriteFile(p, body, 0o644); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(p)
	pfx, err := hashFile(func() (*os.File, error) { return os.Open(p) }, 64*1024, nil)
	if err != nil {
		t.Fatal(err)
	}
	full, err := hashFile(func() (*os.File, error) { return os.Open(p) }, -1, nil)
	if err != nil {
		t.Fatal(err)
	}
	return p, entIdent{size: fi.Size(), mod: fmtTime(fi.ModTime()), pfx: pfx[:32], hash: full}, body
}

func TestMoveVerifyHappyPath(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	p, want, body := mkMoveFile(t, f, "a.bin")
	err := execMoveFS(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, true, nil)
	if err != nil {
		t.Fatalf("verified move failed: %v", err)
	}
	got, rerr := os.ReadFile(filepath.Join(f.root, "dest", "a.bin"))
	if rerr != nil || !bytes.Equal(got, body) {
		t.Fatalf("file not intact at destination: %v", rerr)
	}
}

// Rot past the 64 KiB prefix under a restored mtime slips the fingerprint
// check — only the full pre-move hash can refuse it. The refusal must land
// BEFORE the move, while the source still exists, and before any batch
// folder is allocated.
func TestMoveVerifyRefusesDeepRotBeforeMoving(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	p, want, body := mkMoveFile(t, f, "a.bin")
	fi, _ := os.Stat(p)
	rotted := append([]byte(nil), body...)
	rotted[70*1024] ^= 0xff
	if err := os.WriteFile(p, rotted, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	batchCalls := 0
	batch := func() (string, error) { batchCalls++; return "/Backups/dest", nil }
	err := execMoveFS(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, batch, true, nil)
	if err == nil || !strings.Contains(err.Error(), "file contents changed since the scan") {
		t.Fatalf("deep source rot must refuse the move, got %v", err)
	}
	if batchCalls != 0 {
		t.Fatal("a verify refusal allocated the batch folder — refusals must precede the first side effect")
	}
	if _, serr := os.Stat(p); serr != nil {
		t.Fatal("the refused file must still be at its source")
	}
	// The same move WITHOUT verification goes through: that is exactly the
	// trade the checkbox puts in the user's hands.
	if err := execMoveFS(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, false, nil); err != nil {
		t.Fatalf("unverified move should not notice deep rot: %v", err)
	}
}

// Corruption in transit: the destination copy differs from what left the
// source. The move HAS happened, so the error must be the movedButError kind
// (the row prunes; the message carries the truth) and must say the content
// does not match.
func TestMoveVerifyCatchesTransitCorruption(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	p, want, _ := mkMoveFile(t, f, "a.bin")
	f.afterMove = func(dest string) {
		fh, _ := os.OpenFile(dest, os.O_WRONLY, 0)
		fh.WriteAt([]byte{0x00}, 70*1024)
		fh.Close()
	}
	err := execMoveFS(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, true, nil)
	var mbe movedButError
	if !errors.As(err, &mbe) || !strings.Contains(err.Error(), "does not match the original content") {
		t.Fatalf("transit corruption must surface as movedButError, got %v", err)
	}
	// And with verification off the same damage passes silently — the
	// pre-checkbox behavior, preserved for the user who is deleting anyway.
	p2, want2, _ := mkMoveFile(t, f, "b.bin")
	if err := execMoveFS(sess, p2, p2, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want2}, nil, false, nil); err != nil {
		t.Fatalf("unverified move must not read the destination: %v", err)
	}
}

// A destination the daemon cannot READ is not a destination that does not
// MATCH: the first is almost always a permissions gap and must say so,
// never cry corruption.
func TestMoveVerifyDistinguishesUnreadableDestination(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	p, want, _ := mkMoveFile(t, f, "a.bin")
	var moved string
	f.afterMove = func(dest string) {
		moved = dest
		os.Chmod(dest, 0)
	}
	defer func() {
		if moved != "" {
			os.Chmod(moved, 0o644)
		}
	}()
	err := execMoveFS(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, true, nil)
	var mbe movedButError
	if !errors.As(err, &mbe) || !strings.Contains(err.Error(), "could not be read back") {
		t.Fatalf("unreadable destination must be its own message, got %v", err)
	}
	if strings.Contains(err.Error(), "does not match") {
		t.Fatalf("an unreadable destination must not be reported as corruption: %v", err)
	}
}

// Rows without a scan-recorded hash (temp and empty files) still get real
// verification: the fresh pre-move hash becomes the reference the
// destination must reproduce — the move itself is verified even where the
// scan recorded no content identity.
func TestMoveVerifyHashlessRowUsesFreshReference(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	p, want, body := mkMoveFile(t, f, "a.tmp")
	want.pfx, want.hash = "", "" // a temp_files row: identity is size+mtime only
	if err := execMoveFS(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, true, nil); err != nil {
		t.Fatalf("verified hashless move failed: %v", err)
	}
	if got, rerr := os.ReadFile(filepath.Join(f.root, "dest", "a.tmp")); rerr != nil || !bytes.Equal(got, body) {
		t.Fatalf("file not intact at destination: %v", rerr)
	}
	// And transit corruption is still caught — against the fresh reference.
	p2, want2, _ := mkMoveFile(t, f, "b.tmp")
	want2.pfx, want2.hash = "", ""
	f.afterMove = func(dest string) {
		fh, _ := os.OpenFile(dest, os.O_WRONLY, 0)
		fh.WriteAt([]byte{0x00}, 70*1024)
		fh.Close()
	}
	err := execMoveFS(sess, p2, p2, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want2}, nil, true, nil)
	var mbe movedButError
	if !errors.As(err, &mbe) || !strings.Contains(err.Error(), "does not match the original content") {
		t.Fatalf("hashless transit corruption must still be caught, got %v", err)
	}
}

// A name collision forces the staged " (n)" rename; the read-back must
// verify the file under the name it actually landed with, not the original.
func TestMoveVerifyReadsBackTheCollisionRename(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	p, want, body := mkMoveFile(t, f, "a.bin")
	if err := os.WriteFile(filepath.Join(f.root, "dest", "a.bin"), []byte("squatter"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := execMoveFS(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, true, nil); err != nil {
		t.Fatalf("verified collision move failed: %v", err)
	}
	got, rerr := os.ReadFile(filepath.Join(f.root, "dest", "a (1).bin"))
	if rerr != nil || !bytes.Equal(got, body) {
		t.Fatalf("renamed copy not intact at destination: %v", rerr)
	}
}

// A source the daemon cannot read refuses BEFORE anything moves. A row with
// a scan fingerprint hits the (older) prefix gate first and refuses with the
// changed-since-scan wording; a hashless row's first content read is the
// verification pre-read, which refuses with its own message. Both keep the
// file where it is.
func TestMoveVerifyRefusesUnreadableSource(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	p, want, _ := mkMoveFile(t, f, "a.bin")
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(p, 0o644)
	err := execMoveFS(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, true, nil)
	if err == nil || !strings.Contains(err.Error(), "changed since the scan") {
		t.Fatalf("a fingerprinted row refuses at the prefix gate, got %v", err)
	}
	if _, serr := os.Stat(p); serr != nil {
		t.Fatal("the refused file must still be at its source")
	}
	// The hashless row reaches the verification pre-read and gets the
	// distinct could-not-verify wording.
	hashless := want
	hashless.pfx, hashless.hash = "", ""
	err = execMoveFS(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{hashless}, nil, true, nil)
	if err == nil || !strings.Contains(err.Error(), "could not read the file to verify it") {
		t.Fatalf("a hashless unreadable source must refuse with the verify wording, got %v", err)
	}
	if _, serr := os.Stat(p); serr != nil {
		t.Fatal("the refused file must still be at its source")
	}
}

// The staging move's status reply dies on the wire AFTER the rename into the
// staging folder really happened: the folder now holds the ONLY copy. The
// old code deleted it on that evidence — permanent data loss. It must park
// instead, report movedButError so the row prunes, and (verification being
// on) verify the parked copy in place.
func TestStagedMoveLostReplyParksInsteadOfDeleting(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	p, want, body := mkMoveFile(t, f, "a.bin")
	// Occupy the destination name so moveViaFS must stage…
	if err := os.WriteFile(filepath.Join(f.root, "dest", "a.bin"), []byte("squatter"), 0o644); err != nil {
		t.Fatal(err)
	}
	// …and kill the staging hop's status replies after the rename lands, for
	// good: DSM never answers again within the give-up window.
	f.breakStatus = true
	defer func(d time.Duration) { statusGiveUp = d }(statusGiveUp)
	statusGiveUp = 300 * time.Millisecond
	err := execMoveFS(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, true, nil)
	var mbe movedButError
	if !errors.As(err, &mbe) {
		t.Fatalf("a parked file must report movedButError, got %v", err)
	}
	if !strings.Contains(err.Error(), "parked in") || !strings.Contains(err.Error(), "verified intact") {
		t.Fatalf("the parked copy must be located and verified in the message, got %v", err)
	}
	// The only copy must still exist, inside the staging folder.
	ents, _ := os.ReadDir(filepath.Join(f.root, "dest"))
	found := false
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".dupfinder-tmp-") {
			got, rerr := os.ReadFile(filepath.Join(f.root, "dest", e.Name(), "a.bin"))
			if rerr == nil && bytes.Equal(got, body) {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("the staging folder holding the only copy was deleted — that is data loss")
	}
	if _, serr := os.Stat(p); serr == nil {
		t.Fatal("the source should be gone — the staging move really happened")
	}
}

// File Station reports the final hop out of the staging folder finished, but
// the file is still in there. The tidy-up that follows must not take it with
// the folder: the delete is non-recursive, so DSM refuses a folder that is
// not empty, and the file survives where it was parked.
func TestStagingCleanupNeverDeletesAFileLeftBehind(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	_, want, body := mkMoveFile(t, f, "a.bin")
	if err := os.WriteFile(filepath.Join(f.root, "dest", "a.bin"), []byte("squatter"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.leaveInStaging = true
	if _, err := moveViaFS(sess, "/Backups/a.bin", "/Backups/dest", want); err != nil {
		t.Fatalf("move: %v", err)
	}
	if f.recursiveDeletes != 0 {
		t.Fatalf("%d recursive deletes sent — every folder removal must be recursive=false", f.recursiveDeletes)
	}
	ents, _ := os.ReadDir(filepath.Join(f.root, "dest"))
	found := false
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".dupfinder-tmp-") {
			// Renamed to its free " (n)" name inside staging before the hop.
			got, rerr := os.ReadFile(filepath.Join(f.root, "dest", e.Name(), "a (1).bin"))
			if rerr == nil && bytes.Equal(got, body) {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("the staging folder was deleted with a file still in it — that is data loss")
	}
}

// identMatches must hand back the strongest identity on offer: the
// hash-carrying one beats prefix-only beats loose, whatever the order.
func TestIdentMatchesPrefersTheStrongestIdentity(t *testing.T) {
	e := fsEntry{}
	e.Additional.Size = 10
	e.Additional.Time.Mtime = 100
	mod := fmtTime(time.Unix(100, 0))
	loose := entIdent{size: 10, mod: mod}
	pfxed := entIdent{size: 10, mod: mod, pfx: "aa"}
	hashed := entIdent{size: 10, mod: mod, pfx: "aa", hash: "bb"}
	got, ok := identMatches(e, []entIdent{loose, pfxed, hashed})
	if !ok || got.hash != "bb" {
		t.Fatalf("want the hash-carrying identity, got %+v", got)
	}
	got, ok = identMatches(e, []entIdent{loose, pfxed})
	if !ok || got.pfx != "aa" || got.hash != "" {
		t.Fatalf("want the prefix-carrying identity, got %+v", got)
	}
	got, ok = identMatches(e, []entIdent{loose})
	if !ok || got.pfx != "" {
		t.Fatalf("want the loose identity, got %+v", got)
	}
}

// Preserve mode: the read-back must find the file inside the batch folder's
// mirrored chain — the derived destination path, not the picked folder.
func TestMoveVerifyReadsBackInsideTheBatchFolder(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	os.MkdirAll(filepath.Join(f.root, "photos"), 0o755)
	p, want, body := mkMoveFile(t, f, "photos/a.bin")
	os.Mkdir(filepath.Join(f.root, "dest", "Duplicates"), 0o755)
	batch := func() (string, error) { return "/Backups/dest/Duplicates", nil }
	err := execMoveFS(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, batch, true, nil)
	if err != nil {
		t.Fatalf("verified preserve move failed: %v", err)
	}
	final := filepath.Join(f.root, "dest", "Duplicates", f.root, "photos", "a.bin")
	got, rerr := os.ReadFile(final)
	if rerr != nil || !bytes.Equal(got, body) {
		t.Fatalf("file not intact inside the batch tree at %s: %v", final, rerr)
	}
}

// A progress reply lost while File Station is still moving the file is not
// the end of the move. Giving up there reported a failure for a file that
// then arrived anyway — never verified though verification was asked for,
// its row left listed, and the copy never recorded as one the app moved, so
// a later Keep Newest could take it for an original and send the real
// original after it. The poll keeps asking until DSM answers again.
func TestLostProgressReplyDoesNotAbandonARunningMove(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	p, want, body := mkMoveFile(t, f, "a.bin")
	f.slowMove = true
	f.lostStatus = 2
	at, err := execMoveFSAt(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, true, nil)
	if err != nil {
		t.Fatalf("a move whose progress replies were briefly lost must still complete and verify, got %v", err)
	}
	if got, rerr := os.ReadFile(at); rerr != nil || !bytes.Equal(got, body) {
		t.Fatalf("the moved file must be at %s with its content (%v)", at, rerr)
	}
}

// The same, one step earlier: the answer to the request that STARTS the move
// is lost, and File Station is already copying. The source is still in
// place while a copy to another volume runs, so it reads as "nothing
// happened" — and the move was reported failed while the file went on to
// arrive, unverified and unrecorded. The source is watched until it goes.
func TestLostStartReplyFollowsTheMoveThatDidStart(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	p, want, body := mkMoveFile(t, f, "a.bin")
	f.slowMove, f.lostStart, f.landAfterInfo = true, true, 3
	at, err := execMoveFSAt(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, true, nil)
	if err != nil {
		t.Fatalf("a move that started although its start was never acknowledged must be followed to the end, got %v", err)
	}
	if got, rerr := os.ReadFile(at); rerr != nil || !bytes.Equal(got, body) {
		t.Fatalf("the moved file must be at %s with its content (%v)", at, rerr)
	}
}

// And when nothing started at all, the failure is still reported — after the
// wait, with the source exactly where it was.
func TestLostStartReplyWithNoMoveReportsFailure(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	p, want, body := mkMoveFile(t, f, "a.bin")
	defer func(d time.Duration) { statusGiveUp = d }(statusGiveUp)
	statusGiveUp = 300 * time.Millisecond
	f.dropStart = true
	at, err := execMoveFSAt(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, true, nil)
	if err == nil {
		t.Fatal("a move that never happened must be reported as failed")
	}
	// File Station's task list said no move started: a plain failure, with
	// nothing recorded as landed.
	if at != "" {
		t.Fatalf("a move known never to have started must report no landing path, got %q", at)
	}
	if got, rerr := os.ReadFile(p); rerr != nil || !bytes.Equal(got, body) {
		t.Fatalf("the source must be untouched (%v)", rerr)
	}
}

// The start's answer is lost and the move is a long one — a copy to another
// volume that outlasts the whole wait, the source in place until the very
// end. Watching the source alone called it "never started" and reported it
// failed while File Station carried on: the file then arrived unverified and
// unrecorded, and a later scan could take that copy for an original and let
// the last original follow it. File Station's task list names the running
// move, and it is followed to the end.
func TestLostStartReplyOfALongMoveIsFollowed(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	p, want, body := mkMoveFile(t, f, "a.bin")
	defer func(d time.Duration) { statusGiveUp = d }(statusGiveUp)
	statusGiveUp = 300 * time.Millisecond
	f.slowMove, f.lostStart = true, true // landAfterInfo 0: only its own task's progress poll lands it
	at, err := execMoveFSAt(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, true, nil)
	if err != nil {
		t.Fatalf("a long move whose start was never acknowledged must be followed to the end, got %v", err)
	}
	if got, rerr := os.ReadFile(at); rerr != nil || !bytes.Equal(got, body) {
		t.Fatalf("the moved file must be at %s with its content (%v)", at, rerr)
	}
	if _, serr := os.Stat(p); !os.IsNotExist(serr) {
		t.Fatal("the source must be gone once the followed move finished")
	}
}

// When the task list cannot be read either, nobody can say whether the move
// is running. That is never reported as a plain failure: the landing path is
// returned with the error, so the move request records it as a copy this app
// put there, and the source — still in place — keeps its row.
func TestLostStartReplyWithNoTaskListIsUnsettled(t *testing.T) {
	f, sess := newMoveVerifyFake(t)
	os.Mkdir(filepath.Join(f.root, "dest"), 0o755)
	p, want, body := mkMoveFile(t, f, "a.bin")
	defer func(d time.Duration) { statusGiveUp = d }(statusGiveUp)
	statusGiveUp = 300 * time.Millisecond
	f.slowMove, f.lostStart, f.noTaskList = true, true, true
	at, err := execMoveFSAt(sess, p, p, "/Backups/dest", filepath.Join(f.root, "dest"),
		[]entIdent{want}, nil, true, nil)
	var ue unsettledError
	if !errors.As(err, &ue) {
		t.Fatalf("an unknowable outcome must be reported unsettled, got %v", err)
	}
	var mbe movedButError
	if errors.As(err, &mbe) {
		t.Fatal("the source is still in place: its row must not be pruned")
	}
	if wantAt := filepath.Join(f.root, "dest", "a.bin"); at != wantAt {
		t.Fatalf("the landing path must be reported so it is recorded, got %q want %q", at, wantAt)
	}
	if got, rerr := os.ReadFile(p); rerr != nil || !bytes.Equal(got, body) {
		t.Fatalf("the source must be untouched (%v)", rerr)
	}
}

// The same lost answer on a move that goes through a staging folder (the
// name is taken at the destination). The staging folder is empty — or cannot
// even be looked into — only because the file has not arrived yet, and the
// source is still in place because a copy to another volume removes it only
// at the end. Saying "nothing was moved" then was wrong the moment File
// Station finished: the file sat in a hidden folder, its row still listed as
// in place, recorded nowhere. It is unsettled, like the direct case, and the
// staging folder is kept for it to land in.
func TestLostStartReplyOfAStagedMoveIsUnsettled(t *testing.T) {
	for _, lookupFails := range []bool{false, true} {
		t.Run(map[bool]string{false: "lookupWorks", true: "lookupFails"}[lookupFails], func(t *testing.T) {
			f, sess := newMoveVerifyFake(t)
			dest := filepath.Join(f.root, "dest")
			os.Mkdir(dest, 0o755)
			os.WriteFile(filepath.Join(dest, "a.bin"), []byte("a namesake"), 0o644) // forces staging
			p, want, body := mkMoveFile(t, f, "a.bin")
			defer func(d time.Duration) { statusGiveUp = d }(statusGiveUp)
			statusGiveUp = 300 * time.Millisecond
			f.slowMove, f.lostStart, f.noTaskList = true, true, true
			f.loseStagingInfo = lookupFails
			at, err := execMoveFSAt(sess, p, p, "/Backups/dest", dest, []entIdent{want}, nil, true, nil)
			var ue unsettledError
			if !errors.As(err, &ue) {
				t.Fatalf("an unknowable outcome must be reported unsettled, got %v", err)
			}
			var mbe movedButError
			if errors.As(err, &mbe) {
				t.Fatal("the source is still in place: its row must not be pruned")
			}
			if filepath.Base(at) != "a.bin" || !strings.HasPrefix(filepath.Base(filepath.Dir(at)), ".dupfinder-tmp-") || filepath.Dir(filepath.Dir(at)) != dest {
				t.Fatalf("the landing path in the staging folder must be reported so it is recorded, got %q", at)
			}
			if st, serr := os.Stat(filepath.Dir(at)); serr != nil || !st.IsDir() {
				t.Fatal("the staging folder the file may still land in was removed")
			}
			if got, rerr := os.ReadFile(p); rerr != nil || !bytes.Equal(got, body) {
				t.Fatalf("the source must be untouched (%v)", rerr)
			}
			// File Station then finishes: the file is where the report said.
			f.landPending()
			if got, rerr := os.ReadFile(at); rerr != nil || !bytes.Equal(got, body) {
				t.Fatalf("the file must arrive at the reported landing path (%v)", rerr)
			}
		})
	}
}

// The task list echoes each start's parameters in whatever form DSM parsed
// them into; only this exact source, destination and remove_src match.
func TestTaskParamsMatch(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{`{"path":["/a/x"],"dest_folder_path":"/b","remove_src":true}`, true},
		{`{"path":"[\"/a/x\"]","dest_folder_path":"\"/b\"","remove_src":"true"}`, true},
		{`{"path":"/a/x","dest_folder_path":["/b"],"remove_src":true}`, true},
		{`{"path":["/a/x"],"dest_folder_path":"/b","remove_src":false}`, false},
		{`{"path":["/a/x","/a/y"],"dest_folder_path":"/b","remove_src":true}`, false},
		{`{"path":["/a/y"],"dest_folder_path":"/b","remove_src":true}`, false},
		{`{"path":["/a/x"],"dest_folder_path":"/c","remove_src":true}`, false},
		{`{"path":["/a/x"],"dest_folder_path":"/b"}`, false},
		{`not json`, false},
	}
	for _, c := range cases {
		if got := taskParamsMatch(json.RawMessage(c.raw), "/a/x", "/b", true); got != c.want {
			t.Errorf("%s: got %v, want %v", c.raw, got, c.want)
		}
	}
}
