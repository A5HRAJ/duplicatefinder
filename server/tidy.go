package main

// Tidying up after a move that did not end cleanly. Two things can be left
// behind at the destination or the source, both hidden by their dot-names:
//
//   - a staging folder (".dupfinder-tmp-…") that should have been removed: the
//     daemon stopped before removing it, or its disk vanished mid-move and
//     the folder came back with the disk;
//   - an original renamed to its hidden name (".dupfinder-del-…") whose
//     deletion never happened, because the daemon stopped in between.
//
// Each is noted in tidy.json (by the batch that left it, or by the journal's
// replay at startup) and settled at the start of the next move or scan —
// the first moment a DSM session is at hand, since every change here goes
// through File Station like any other, and a moment no move can be running.

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
)

const tidyFile = "tidy.json"

// tidyItem is one thing left behind. Exactly one of Staging and Retired is
// set.
type tidyItem struct {
	// Staging is a staging folder (share-space). It is removed only while
	// empty: anything inside may be a copy File Station is still finishing,
	// or the only copy there is, and the move's report already names it.
	Staging   string `json:"staging,omitempty"`
	StagingFS string `json:"stagingFS,omitempty"`
	// Retired is an original under its hidden name (share-space; RetiredFS
	// on the filesystem). OrigShare is the path it had, Copy its copy at the
	// destination (filesystem), and Src the path the move report with id
	// ReportID knows it by.
	Retired   string `json:"retired,omitempty"`
	RetiredFS string `json:"retiredFS,omitempty"`
	OrigShare string `json:"origShare,omitempty"`
	Copy      string `json:"copy,omitempty"`
	Src       string `json:"src,omitempty"`
	ReportID  string `json:"reportID,omitempty"`
}

func (it tidyItem) key() string {
	if it.Staging != "" {
		return "s:" + it.Staging
	}
	return "r:" + it.Retired
}

// loadTidy restores the list at daemon start. A missing or unreadable file is
// an empty list: everything on it is also named in a move report.
func (s *Server) loadTidy() {
	dir := s.stateDir()
	if dir == "" {
		return
	}
	f, err := os.Open(filepath.Join(dir, tidyFile))
	if err != nil {
		return
	}
	defer f.Close()
	var items []tidyItem
	if err := decodeBytesafe(f, &items); err != nil {
		log.Printf("tidy list unreadable: %v", err)
		return
	}
	s.mu.Lock()
	s.tidy = items
	s.mu.Unlock()
}

// saveTidyLocked writes the list. Caller holds mu.
func (s *Server) saveTidyLocked() error {
	dir := s.stateDir()
	if dir == "" {
		return nil
	}
	path := filepath.Join(dir, tidyFile)
	if len(s.tidy) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return writeAtomic(path, 0o600, false, func(tmp *os.File) error {
		b, err := marshalBytesafe(s.tidy)
		if err != nil {
			return err
		}
		_, err = tmp.Write(b)
		return err
	})
}

// addTidy notes things left behind, once each.
func (s *Server) addTidy(items ...tidyItem) {
	if len(items) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	have := map[string]bool{}
	for _, it := range s.tidy {
		have[it.key()] = true
	}
	for _, it := range items {
		if !have[it.key()] {
			have[it.key()] = true
			s.tidy = append(s.tidy, it)
		}
	}
	if err := s.saveTidyLocked(); err != nil {
		log.Printf("tidy list not saved: %v", err)
	}
}

// batchLeft collects, over one batch, the staging folders it made and the
// originals it left under their hidden names.
type batchLeft struct {
	reportID string
	staging  []stagingLeft
	retired  []tidyItem
}

type stagingLeft struct{ share, fs string }

// noteLeftovers is the end of a batch: the staging folders it made that are
// still there are noted, and so is every original it left under its hidden
// name.
func (s *Server) noteLeftovers(b *batchLeft) {
	var items []tidyItem
	for _, st := range b.staging {
		if stagingRemains(st.fs) {
			items = append(items, tidyItem{Staging: st.share, StagingFS: st.fs})
		}
	}
	items = append(items, b.retired...)
	s.addTidy(items...)
}

// stagingRemains reports whether a staging folder (canonical path) may still
// be there: it is, or not even the folder it was made in can be seen — its
// disk is away, and the folder may come back with it.
func stagingRemains(fsPath string) bool {
	if _, err := os.Lstat(fsPath); err == nil {
		return true
	}
	_, perr := os.Lstat(filepath.Dir(fsPath))
	return perr != nil
}

// tidyUp settles everything on the list. Called with a DSM session at the
// start of a move (moveActive held) or a scan (job.Running held), so no move
// runs alongside it.
func (s *Server) tidyUp(sess *fsSession) {
	if sess == nil {
		return
	}
	s.mu.Lock()
	items := append([]tidyItem(nil), s.tidy...)
	s.mu.Unlock()
	if len(items) == 0 {
		return
	}
	var keep []tidyItem
	var gone, goneDirs []string
	for _, it := range items {
		var done bool
		if it.Staging != "" {
			done = tidyStaging(sess, it)
		} else {
			var removed, isDir bool
			done, removed, isDir = s.tidyRetired(sess, it)
			if removed {
				// The move is finished now: its rows go, as for any moved entry.
				orig := filepath.Join(filepath.Dir(it.RetiredFS), filepath.Base(it.OrigShare))
				gone = append(gone, orig, it.Src)
				if isDir {
					goneDirs = append(goneDirs, orig, it.Src)
				}
			}
		}
		if !done {
			keep = append(keep, it)
		}
	}
	if len(gone) > 0 {
		s.pruneMoved(gone, goneDirs, nil)
		if err := s.saveState(); err != nil {
			s.noteSaveError(err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Anything noted while this ran stays on the list.
	settled := map[string]bool{}
	for _, it := range items {
		settled[it.key()] = true
	}
	for _, it := range keep {
		settled[it.key()] = false
	}
	var left []tidyItem
	for _, it := range s.tidy {
		if !settled[it.key()] {
			left = append(left, it)
		}
	}
	s.tidy = left
	if err := s.saveTidyLocked(); err != nil {
		log.Printf("tidy list not saved: %v", err)
	}
}

// tidyStaging removes a staging folder that is empty, and reports whether it
// is settled. One that holds something is left as it is — what is inside
// may be the only copy there is, and the move's report names the folder —
// and is not looked at again. The delete is recursive=false besides: DSM
// refuses a folder that is not empty.
//
// A folder File Station cannot find is settled once its disk is known to be
// there: a disk that was unplugged mid-move brings its staging folder back
// when it is plugged in again, so while neither the folder nor the one it was
// made in can be seen, the shared folder decides. DSM drops a USB disk's
// shared folder while the disk is away; once File Station lists it again,
// a staging folder still missing is gone for good — on a DS124, an exFAT
// disk unplugged mid-move came back without the destination folder itself,
// made moments before and never written out.
func tidyStaging(sess *fsSession, it tidyItem) bool {
	share := it.Staging
	there, _, err := sess.statShare(share)
	if err != nil {
		return false // its disk may be away; try again next time
	}
	if !there {
		if it.StagingFS == "" || !stagingRemains(it.StagingFS) {
			return true
		}
		root := shareTop(share)
		back, _, rerr := sess.statShare(root)
		return root != "" && rerr == nil && back
	}
	empty, err := sess.folderIsEmpty(share)
	if err != nil {
		return false
	}
	if !empty {
		log.Printf("left the staging folder %s of an earlier move: it is not empty", share)
		return true
	}
	if sess.removeEmptyFolder(share) != nil || stillThere(sess, share) {
		log.Printf("the empty staging folder %s left by an earlier move could not be removed yet (the disk may need checking)", share)
		return false
	}
	log.Printf("removed the empty staging folder %s left by an earlier move", share)
	return true
}

// shareTop is the shared folder a share-space path lies in, "/usbshare1" for
// "/usbshare1/Backup/.dupfinder-tmp-1"; "" for a path that names none.
func shareTop(share string) string {
	parts := strings.SplitN(share, "/", 3)
	if len(parts) < 2 || parts[0] != "" || parts[1] == "" {
		return ""
	}
	return "/" + parts[1]
}

// stillThere reports whether File Station still lists share after a delete
// it answered as done. DSM can say a delete succeeded when the disk refused
// it — seen on an exFAT disk unplugged mid-write, whose damaged folder the
// kernel would not remove — so a delete is believed only once its target is
// gone.
func stillThere(sess *fsSession, share string) bool {
	there, _, err := sess.statShare(share)
	return err != nil || there
}

// tidyRetired settles an original left under its hidden name. Its copy was
// forced onto its disk before the original was hidden, so when the two are
// byte for byte the same the move is finished: the original is deleted.
// Anything else — they differ, the copy is gone, or its disk cannot be
// reached — puts the original back under its own name, which can never lose
// anything: at worst both copies exist, and the report says so.
func (s *Server) tidyRetired(sess *fsSession, it tidyItem) (done, removed, isDir bool) {
	there, _, err := sess.statShare(it.Retired)
	if err != nil {
		return false, false, false // its disk may be away; try again next time
	}
	if !there {
		return true, false, false
	}
	same, isDir := sameContent(it.RetiredFS, it.Copy)
	if same {
		var derr error
		if isDir {
			derr = sess.removeTree(it.Retired)
		} else {
			derr = sess.removeEmptyFolder(it.Retired) // on a file: deletes the file
		}
		if derr != nil || stillThere(sess, it.Retired) {
			log.Printf("the original %s of an interrupted move could not be deleted yet (the disk may need checking)", it.Retired)
			return false, false, false
		}
		log.Printf("finished an interrupted move: removed the original %s once its copy at %s matched it", it.Retired, it.Copy)
		s.amendReport(it, true, "")
		return true, true, isDir
	}
	if rerr := sess.rename(it.Retired, filepath.Base(it.OrigShare)); rerr == nil {
		log.Printf("put back the original %s of an interrupted move: its copy at %s could not be confirmed to match it", it.OrigShare, it.Copy)
		s.amendReport(it, false, "Duplicate Finder stopped while finishing this move. The original was later put back in its folder, because the copy at the destination could not be confirmed to match it — both copies now exist; delete one once you have checked them")
		return true, false, false
	}
	s.amendReport(it, false, fmt.Sprintf("Duplicate Finder stopped while finishing this move, and the original could not be put back under its own name: it is at %s — rename it back, or delete it once you have checked the copy", it.Retired))
	return true, false, false
}

// sameContent reports whether the entries at a and b hold the same content —
// a file's bytes, or a folder's every entry and their bytes — and whether a
// is a folder. Anything unreadable is not the same.
func sameContent(a, b string) (same, isDir bool) {
	fa, err := os.Lstat(a)
	if err != nil {
		return false, false
	}
	fb, err := os.Lstat(b)
	if err != nil || fa.IsDir() != fb.IsDir() {
		return false, fa.IsDir()
	}
	if fa.IsDir() {
		ma, err := takeManifest(a, true)
		if err != nil {
			return false, true
		}
		mb, err := takeManifest(b, true)
		return err == nil && copyMatches(ma, mb), true
	}
	if !fa.Mode().IsRegular() || !fb.Mode().IsRegular() || fa.Size() != fb.Size() {
		return false, false
	}
	ha, err := verifyRead(a)
	if err != nil {
		return false, false
	}
	hb, err := verifyRead(b)
	return err == nil && ha == hb, false
}

// amendReport updates what the latest move report says about the entry,
// once the move it left unfinished has been settled: moved, or a new
// message. Only while that move's report is still the latest one; a later
// move has replaced it, and the daemon's log is the record.
func (s *Server) amendReport(it tidyItem, moved bool, msg string) {
	if it.Src == "" || it.ReportID == "" {
		return
	}
	src := it.Src
	s.reportMu.Lock()
	defer s.reportMu.Unlock()
	s.mu.Lock()
	cur := s.lastMove
	s.mu.Unlock()
	if cur == nil || cur.ID != it.ReportID {
		return
	}
	r := *cur
	r.Errors = nil
	found := false
	for _, e := range cur.Errors {
		if e["path"] != src || found {
			r.Errors = append(r.Errors, e)
			continue
		}
		found = true
		if !moved {
			r.Errors = append(r.Errors, map[string]string{"path": src, "error": msg})
		}
	}
	if !found {
		return
	}
	if r.Errors == nil {
		r.Errors = []map[string]string{}
	}
	if moved {
		r.Moved = append(append([]string{}, cur.Moved...), src)
	}
	s.publishMoveReportLocked(&r)
}
