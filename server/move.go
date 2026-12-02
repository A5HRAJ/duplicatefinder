// The move flow: POST /api/move, the vetting sets built once per request,
// the per-file step, the identity checks a file must still pass at move
// time, the verification halves, and the pruning of moved rows. Execution
// itself is File Station's (fsapi.go); this file decides whether a move may
// happen at all.
package main

import (
	"dupfinder/internal/dirhandle"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// MoveReq is the body of POST /api/move. Files are full paths. Tool names
// the result set the files came from and is required for every move: the
// allowlist and the identities the files must still match are that tool's
// alone, and in preserve mode it also selects — through moveFolderNames,
// never as a path fragment — the name of the one folder the batch moves into.
type MoveReq struct {
	Files    []string `json:"files"`
	Dest     string   `json:"dest"`
	Preserve bool     `json:"preserve"`
	Tool     string   `json:"tool"`
	// Verify asks for full content verification of every moved FILE: the
	// source is re-read and hashed before the move (and must still match the
	// scan's recorded hash where one exists), and the destination is read
	// back and hashed after it. The dialog sends it explicitly (checked by
	// default); absent means true (decodeMoveRequest), so a caller that does
	// not say gets the checked move. Onto another filesystem a verified move copies
	// first and removes the original only once the copy matches (transit.go),
	// and a folder's every entry is checked there; on one filesystem a folder
	// moves as a single rename, with nothing in transit to check.
	Verify bool `json:"verify"`
	// ID names the request so its report can be fetched after its own
	// answer is lost (movereport.go). Chosen by the app; optional.
	ID string `json:"id"`
	// SyncOK says the user has agreed to move files out of folders another
	// service keeps in step elsewhere (synced.go). Without it such a move is
	// answered 409 with the folders listed under "synced", and nothing moves.
	SyncOK bool `json:"syncOK"`
	// SyncAgreed lists the synced folders the user was shown when they
	// agreed. The move goes ahead only if every folder it would now take
	// files out of is among them: one that became synced while the question
	// was open is asked about in its turn.
	SyncAgreed []syncHit `json:"syncAgreed"`
	// Scanned is the scan the app's selection was made from (the result's
	// scannedAt). When another scan has replaced that result since — while a
	// question was open, or from another window — the files at those paths
	// are not the ones the user saw listed, and nothing moves. Empty skips
	// the check, for a caller that does not know.
	Scanned string `json:"scanned"`
}

// writeReplaced refuses a move whose files were chosen from results another
// scan has replaced since. "replaced" tells the app to fetch the newer
// results, so the list on screen is the one the next choice is made from.
func writeReplaced(w http.ResponseWriter) {
	writeJSON(w, 409, map[string]any{
		"error":    "these results were replaced by a newer scan since you chose the files, so nothing was moved — choose the files again from the newer results",
		"replaced": true,
	})
}

func (s *Server) handleMove(w http.ResponseWriter, r *http.Request) {
	req, folderName, ok := decodeMoveRequest(w, r)
	if !ok {
		return
	}
	// A move is vetted against the STORED results, and a scan in flight is
	// about to replace them: acting on the outgoing set while the incoming
	// one is being built means moving files on the strength of a view the
	// user is no longer looking at. Wait for it.
	//
	// This is a CHEAP REJECTION ONLY — it is not the guard. It fails fast
	// before the destination round trips below, but the authoritative check
	// is beginMove, after moveMu is held. Do not be tempted to treat this as
	// sufficient: mu is dropped on the next line.
	s.mu.Lock()
	scanning := s.job.Running
	current := s.resultScannedLocked(req.Tool)
	s.mu.Unlock()
	if scanning {
		writeErr(w, 409, "a scan is running — wait for it to finish before moving files")
		return
	}
	if req.Scanned != "" && req.Scanned != current {
		writeReplaced(w)
		return
	}
	destCanon, destShare, sess, ok := s.vetDestination(w, r, req.Dest)
	if !ok {
		return
	}
	// A destination inside a mount of this NAS's own shared folder puts the
	// files somewhere else than the path the app records for them.
	if sm, in := findSelfMounts().under(destCanon); in {
		writeErr(w, 400, "the destination cannot be used: "+sm.why())
		return
	}

	// One move request at a time: the keep-one vetting below is only sound
	// when vet → execute → prune runs as an uninterrupted critical section,
	// so each request is checked against the state the previous one left
	// behind. A second request is REFUSED rather than queued: a queued
	// request published no progress of its own while it waited, so its
	// caller's dialog showed the first move's counts and file names as its
	// own for as long as that took.
	if !s.moveMu.TryLock() {
		writeErr(w, 409, "a move is already running — wait for it to finish")
		return
	}
	defer s.moveMu.Unlock()

	// THE guard. The pre-lock checks above were taken before File Station
	// round trips, and a scan can start — and finish, replacing the results —
	// in between. beginMove re-reads both and claims the slot in one mu
	// section; two separate acquisitions would rebuild the same TOCTOU.
	//
	// endMove is deferred here rather than at the end so it covers every exit
	// path, and because it is registered after moveMu's Unlock it runs first —
	// the claim is always dropped while moveMu is still held.
	switch s.beginMove(req.Tool, req.Scanned) {
	case moveScanRunning:
		writeErr(w, 409, "a scan is running — wait for it to finish before moving files")
		return
	case moveResultsReplaced:
		writeReplaced(w)
		return
	}
	defer s.endMove()

	// What an earlier move cut short left behind is settled first, while
	// this move holds the claim (tidy.go).
	s.tidyUp(sess)

	v := s.newMoveVet(req, sess)
	// A reference folder is read-only in both directions: nothing leaves it,
	// and nothing is moved INTO it either. A move that fills a master library
	// with "Duplicates" folders modifies exactly the tree the user asked to
	// have left alone.
	if isUnder(destCanon, v.canonRefs) {
		writeErr(w, 400, "the destination is inside a read-only reference folder")
		return
	}
	// A move to another volume is a copy followed by a delete, so the
	// destination's volume has to hold every such file. Checked here, before
	// anything is created: File Station would otherwise fail the batch
	// partway, one file at a time, once the volume was full.
	if need := v.crossVolumeNeed(req.Files, destCanon); need > 0 {
		if free, known := sess.volumeFree(destCanon); known && need > free {
			writeErr(w, 400, fmt.Sprintf("the destination volume has %s free, and moving these files onto it needs %s — free some space, or choose another destination", fmtBytes(free), fmtBytes(need)))
			return
		}
	}

	// A file moved out of a folder that Cloud Sync, Synology Drive or a
	// Hybrid Share keeps in step elsewhere disappears from those other
	// places too — the user's cloud account, their laptop, another NAS. That
	// is the user's call, so it is asked before anything is created, and the
	// app sends the move again with syncOK once they have agreed.
	{
		canon := make([]string, 0, len(req.Files))
		for _, f := range req.Files {
			canon = append(canon, v.canon.path(filepath.Clean(f)))
		}
		if hits := moveSyncHits(sess, canon, destCanon); len(hits) > 0 && !(req.SyncOK && syncAgreedCovers(req.SyncAgreed, hits)) {
			writeJSON(w, 409, map[string]any{"error": syncHitsMessage(hits), "synced": hits})
			return
		}
	}

	// In preserve mode the whole batch moves into ONE new folder at the
	// destination (batchFolder). It is allocated here, inside moveMu, not
	// earlier: probing and creating before the lock would let two overlapping
	// requests both see the name free and end up sharing a folder. moveMu
	// only covers this daemon, so allocBatchFolder still re-probes against
	// outside writers.
	var batch *batchFolder
	var batchFn func() (string, error)
	if req.Preserve {
		batch = &batchFolder{sess: sess, destShare: destShare, base: folderName}
		batchFn = batch.share
	}

	// Publish per-file progress for /api/state. Set before the first file —
	// and before the copies that are to stay are read, which takes as long as
	// reading them — so a poll that lands early sees 0-of-N rather than "no
	// move running", and cleared on every exit path — including a panic, which
	// would otherwise leave the UI showing a move that is no longer happening.
	s.mu.Lock()
	s.move.ID = req.ID
	s.mu.Unlock()
	s.setMoveProgress(true, 0, len(req.Files), "")
	defer s.setMoveProgress(false, 0, 0, "")

	// With verification on, the copies that are to stay are read before any
	// file moves (moveVet.checkStaying). Placed after every request-level
	// refusal, so a request refused outright reads nothing.
	if req.Verify {
		v.checkStaying(func() {
			s.setMoveProgress(true, 0, len(req.Files), "checking the copies that stay")
		})
		s.setMoveProgress(true, 0, len(req.Files), "")
	}

	// The journal records each file as it goes (journal.go): a daemon
	// stopped before the batch ends — the stop's grace is seconds, a large
	// file's copy or verification is minutes — would otherwise forget every
	// file the batch had already moved. Nothing moves without it.
	jr, jerr := openJournal(s.stateDir())
	if jerr == nil {
		jid := req.ID
		if jid == "" {
			jid = fmt.Sprintf("move-%d", time.Now().UnixNano())
		}
		jerr = jr.write(journalLine{Begin: &journalBegin{ID: jid, Tool: req.Tool, Dest: req.Dest, Files: req.Files}}, true)
	}
	if jerr != nil {
		writeErr(w, 500, journalWriteError(jerr).Error()+" — nothing was moved")
		return
	}
	saved := false
	// What a file cut short leaves behind is noted for the next move or scan
	// to tidy up (tidy.go), before the journal goes: once it is gone, this
	// note is the only record. A note that could not be saved keeps the
	// journal, whose replay at the next start notes it again.
	left := &batchLeft{reportID: req.ID}
	defer func() {
		if err := s.noteLeftovers(left); err != nil {
			saved = false
		}
		jr.finish(saved)
	}()

	moved := []string{}
	var renamed []map[string]string
	var movedCanon, movedDirs, allLanded, flatLanded []string
	anyLanded, batchRecorded := false, false
	errs := []map[string]string{}
	for i, src := range req.Files {
		src = filepath.Clean(src)
		// The daemon has been told to stop: the files not yet started stay
		// where they are and are reported so, and the batch goes on to save
		// what it did move before the process exits.
		if s.stopping.Load() {
			errs = append(errs, map[string]string{"path": src, "error": "not attempted — Duplicate Finder is stopping"})
			continue
		}
		// A journal that can no longer be written stops the batch: nothing
		// may move that the app could forget it moved.
		if jerr == nil {
			jerr = jr.write(journalLine{Start: src}, false)
		}
		if jerr != nil {
			errs = append(errs, map[string]string{"path": src, "error": journalWriteError(jerr).Error()})
			continue
		}
		track := &fileTrack{j: jr, src: src, destShare: destShare, destCanon: destCanon, left: left}
		sess.track = track
		// Announce the file BEFORE working on it: the whole point is to name
		// what is currently taking the time, and a large cross-volume copy
		// sits on this iteration for minutes. note lets the per-file step say
		// when the time is going into verification rather than the move.
		base := filepath.Base(src)
		note := func(stage string) {
			s.setMoveProgress(true, i, len(req.Files), base+stage)
		}
		note("")
		cp, at, gone, err := s.moveOne(v, batchFn, sess, destShare, destCanon, req.Verify, note, src)
		sess.track = nil
		var landed, left, leftDirs []string
		if at != "" {
			// Something now sits at the destination because of this request
			// — moved, a verified copy whose original stayed put, or a move
			// whose outcome is unsettled and may yet land — and it must never
			// count as the copy that stays. A flat move records the
			// entry itself; preserve mode records its batch folder, once.
			anyLanded = true
			if batch == nil {
				landed = append(landed, at)
				flatLanded = append(flatLanded, at)
			} else if !batchRecorded && batch.name != "" {
				landed = append(landed, filepath.Join(destCanon, batch.name))
				batchRecorded = true
			}
			// Every landed file is also recorded by its data, so the record
			// survives the user renaming or reorganising the folder it is in.
			landed = append(landed, landedData(at)...)
		}
		if gone {
			// And where it came from: a moved file the user puts back there is
			// an original again, whatever its data says.
			landed = append(landed, fromKey+cp, fromKey+src)
		}
		if gone {
			movedCanon = append(movedCanon, cp)
			left = append(left, cp, src)
			// A moved DIRECTORY takes everything under it (a junk-only "empty"
			// folder moves with its junk inside), so pruneMoved must also drop
			// rows beneath it. The scan's own record says what moved: any ident
			// for this path being a directory is enough — a path that was a dir
			// to one tool and a file to another has changed since some scan, and
			// the identity check would have refused the move. BOTH forms, and the
			// display path is not redundant: once the directory is gone,
			// dirResolver.dir() can no longer resolve it, so every row beneath it
			// falls back to its raw stored path (that fallback is deliberate — see
			// dir()). Matching only the canonical form then silently prunes
			// nothing wherever the two differ: a symlinked share, or a scope
			// naming an alias of a real directory.
			if isDirIdent(v.idents[cp]) {
				movedDirs = append(movedDirs, cp, src)
				leftDirs = append(leftDirs, cp, src)
			}
		}
		// The file's outcome is on disk before the next file starts. Its
		// records join the in-memory set once the batch ends: the set is
		// copied on every change, and nothing reads this batch's own records
		// before then — its vetting was settled before the first file.
		allLanded = append(allLanded, landed...)
		dl := journalLine{Done: src, Moved: err == nil, MoveOut: landed, Gone: left, Dirs: leftDirs, Check: track.noted}
		if err != nil {
			dl.Err = err.Error()
		}
		if batch != nil && batch.name != "" {
			dl.Folder = filepath.Join(req.Dest, batch.name)
		}
		if werr := jr.write(dl, len(landed) > 0 || gone); werr != nil {
			log.Printf("move journal: %v", werr)
			jerr = werr
		}
		if err != nil {
			errs = append(errs, map[string]string{"path": src, "error": err.Error()})
			if gone {
				// A failure AFTER File Station completed the move — a
				// verification mismatch, or an entry parked in the staging
				// folder — leaves the source gone: the row prunes like any moved
				// row (above), or it would linger pointing at a path that no
				// longer exists and count as a phantom keep-one survivor. It
				// stays out of `moved` — the response's error entry is the truth
				// about this entry — and the daemon log is the durable record of
				// a move that left the source but did not end clean.
				log.Printf("move of %s: %v", src, err)
			}
			continue
		}
		moved = append(moved, src)
		if at != "" && filepath.Base(at) != filepath.Base(src) {
			renamed = append(renamed, map[string]string{"from": src, "to": filepath.Join(req.Dest, strings.TrimPrefix(at, destCanon))})
		}
	}
	// Every file accounted for — report the full count before the response is
	// written, so a poll racing the last file cannot show N-1 of N and then
	// jump straight to "no move running".
	s.setMoveProgress(true, len(req.Files), len(req.Files), "")

	// A batch folder that received nothing — every file refused or failed
	// after it was allocated — is removed again, so an all-failed request
	// leaves no empty "Duplicates" behind. Only when File Station lists it as
	// empty: a folder holding anything at all, even a stray subfolder, is left
	// visible rather than judged. (A folder-creation reply lost in transit is
	// the one case this cannot tidy: the daemon cannot prove it created the
	// folder it would be deleting, so that folder stays, visible and empty.)
	if batch != nil && batch.name != "" && !anyLanded {
		share := batch.destShare + "/" + batch.name
		if empty, err := sess.folderIsEmpty(share); err == nil && empty {
			if derr := sess.removeEmptyFolder(share); derr == nil {
				batch.name = "" // nothing was created that the response should name
			} else {
				log.Printf("empty batch folder %s could not be removed: %v", share, derr)
			}
		}
	}

	// A flat move also leaves its record in the folder the files landed in
	// (movedmark.go): the app's own record can be lost entirely — Package
	// Center's Repair, the files carried to a new NAS — and the copies moved
	// here must still never count as the copy that stays.
	recordErr := ""
	if batch == nil && len(flatLanded) > 0 {
		if err := leaveMovedMark(sess, destShare, destCanon, flatLanded); err != nil {
			log.Printf("move record in %s: %v", req.Dest, err)
			recordErr = errMovedMark(req.Dest, err)
		}
	}

	// Record where this request put things (journaled file by file above),
	// so the next duplicates scan's pairing of each moved copy with its
	// original can never make the moved copy the one that stays
	// (moveout.go). Preserve mode records its one batch folder; a flat move
	// records each entry it landed, never the whole destination, which may
	// hold the user's own files.
	if len(allLanded) > 0 {
		s.mu.Lock()
		s.moveOut = s.moveOut.with(allLanded)
		s.mu.Unlock()
	}
	if len(movedCanon) > 0 {
		s.pruneMoved(movedCanon, movedDirs, v.canon)
	}
	saved = true
	if anyLanded || len(movedCanon) > 0 {
		// Pruned rows, new keep-one survivors and the record of moved copies
		// must survive a restart too, or a reboot would resurrect moved rows
		// and forget protections.
		if err := s.saveState(); err != nil {
			s.noteSaveError(err)
			saved = false
		}
	}
	rep := &moveReport{ID: req.ID, Tool: req.Tool, Dest: req.Dest, Total: len(req.Files), Moved: moved, Errors: errs, Renamed: renamed, RecordError: recordErr}
	s.mu.Lock()
	// The prune above could not be saved: the moved rows would be back after
	// a restart, and the app tells the user so.
	rep.SaveError = s.saveErr
	s.mu.Unlock()
	if batch != nil && batch.name != "" {
		// Name the folder the files actually landed in: under preserve they
		// are NOT at the path the caller picked, and only the daemon knows
		// which " (n)" variant it ended up allocating. Reported in the same
		// namespace as the request's own paths. Absent when nothing was
		// created — an all-refused request or a failed allocation.
		rep.Folder = filepath.Join(req.Dest, batch.name)
	}
	// Kept before it is sent, and before the deferred progress reset tells a
	// poller the move is over: a poller that sees "no move running" must
	// find the report already waiting.
	if req.ID != "" {
		s.publishMoveReport(rep)
	}
	writeJSON(w, 200, rep)
}

// decodeMoveRequest reads and vets the body of POST /api/move as far as it
// can before anything is created and before any lock is held: the method, the
// body, the tool, and — for preserve mode — the folder name the tool maps to.
// It writes the refusal itself and reports false.
func decodeMoveRequest(w http.ResponseWriter, r *http.Request) (req MoveReq, folderName string, ok bool) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "POST required")
		return req, "", false
	}
	// Verify is on unless the body turns it off: the decoder leaves a field
	// the body does not name as it was.
	req.Verify = true
	if err := decodeBytesafe(r.Body, &req); err != nil {
		writeErr(w, 400, "bad request body")
		return req, "", false
	}
	if len(req.Files) == 0 {
		writeErr(w, 400, "no files to move")
		return req, "", false
	}
	// A read-only tool's rows are a report, not a work list. Refused here, at
	// the trust boundary, so hiding the button in the UI is presentation
	// rather than the whole enforcement.
	if readOnlyTools[req.Tool] {
		writeErr(w, 400, "Conflicting Files is a report — move these files from File Station once you have decided which copy to keep")
		return req, "", false
	}
	// Every move names the result set its files come from. The allowlist and
	// the identities a file must still match are built from that tool's rows
	// alone, so a row another tool listed — possibly with a newer identity,
	// after the file was rewritten — cannot stand in for it, and the
	// preserve-mode folder is that tool's by construction. Resolved before
	// anything can be created: the destination is not open yet, no DSM
	// session is needed and moveMu is not held, so an unrecognised tool cannot
	// leave a half-built state or an orphaned folder behind. An upgraded
	// daemon serving a browser that still has the previous build's JS cached
	// is the likely source of a miss, so say so.
	var found bool
	if folderName, found = moveFolderNames[req.Tool]; !found {
		writeErr(w, 400, "unknown tool — reload Duplicate Finder, the package was upgraded")
		return req, "", false
	}
	return req, folderName, true
}

// moveVet is everything one move request is checked against, computed once
// under the move lock: the reference folders, the allowlist of paths some scan
// surfaced and the identities it recorded for them, the keep-one survivors of
// earlier requests, the copies this request must hold back, and the volume
// walls. Every path in it is canonical (symlink-resolved): a client could
// otherwise alias a protected reference file or a duplicate-group member
// through a symlink and slip past the string-prefix guards. Responses still
// carry the paths as the client sent them.
type moveVet struct {
	tool      string // the result set this request acts on
	canon     *dirResolver
	canonRefs []string
	allowed   map[string]bool
	idents    map[string][]entIdent
	keepers   map[string]bool
	drops     map[string]bool
	// outHeld marks the drops held back only because every other copy left
	// in place is one Duplicate Finder moved there itself.
	outHeld map[string]bool
	// staleHeld marks the drops held back because the copy that would have
	// stayed no longer holds the content the scan found (checkStaying).
	staleHeld map[string]bool
	// selfm is the shared folders of this NAS mounted back into itself: a
	// path inside one never moves and never counts as a copy that stays.
	selfm selfMountSet
	// What keep-one was derived from, kept for checkStaying.
	groups    []Group
	requested map[string]bool
	exists    map[string]bool
	isOut     func(string) bool
	vols      []string
}

// newMoveVet snapshots the stored results and derives the vetting sets.
func (s *Server) newMoveVet(req MoveReq, sess *fsSession) *moveVet {
	var moveOut moveOutSet
	refDirs, groups, keepers, cachedEnts := func() ([]string, []Group, map[string]bool, []FileEnt) {
		s.mu.Lock()
		defer s.mu.Unlock()
		moveOut = s.moveOut
		k := make(map[string]bool, len(s.keepers))
		for p := range s.keepers {
			k[p] = true
		}
		// Every entry of the REQUESTED tool's result, and no other: the
		// daemon moves only what a scan surfaced, so these become the move
		// allowlist — and their size/mod/type become the identity the file
		// must still have. Another tool's row for the same path is no
		// substitute: recorded later, after the file was rewritten, it would
		// vouch for content the requested tool never saw, and a duplicates
		// row would lose its prefix re-read to a temp-files row that has none.
		// (decodeMoveRequest has already refused the read-only tools, so a
		// path that appears only in a corrupted set is never movable.)
		var ents []FileEnt
		if res := s.results[req.Tool]; res != nil {
			ents = append(ents, res.Files...)
			for gi := range res.Groups {
				ents = append(ents, res.Groups[gi].Files...)
			}
		}
		return append([]string{}, s.refDirs...), snapshotGroupsLocked(s.results["duplicates"]), k, ents
	}()

	canon := newDirResolver()
	canonRefs := make([]string, 0, len(refDirs))
	for _, d := range refDirs {
		canonRefs = append(canonRefs, canon.dir(d))
	}

	// The move allowlist, canonically keyed: a request may name any string,
	// but only paths this tool's scan actually surfaced are movable — the raw
	// API must not double as a generic file mover for anything in the
	// volumes. idents carries what that scan saw at each path (more than one
	// view when aliases of one directory were both in scope); the move later
	// refuses a file whose current File Station identity matches none of them.
	allowed := make(map[string]bool, len(cachedEnts))
	idents := make(map[string][]entIdent, len(cachedEnts))
	for _, f := range cachedEnts {
		cp := canon.path(filepath.Join(f.Dir, f.Name))
		allowed[cp] = true
		idents[cp] = append(idents[cp], identOf(f))
	}

	// The UI never submits every file of a duplicate group, but the daemon
	// must not trust any client: hold back one file per group that would
	// otherwise lose its last copy. Files whose parent cannot be resolved
	// stay out of the requested set — they cannot move, so they survive.
	requested := map[string]bool{}
	var reqDirs []string
	for _, f := range req.Files {
		if cp, err := canon.strictPath(f); err == nil {
			requested[cp] = true
			for _, id := range idents[cp] {
				if id.isDir {
					reqDirs = append(reqDirs, cp)
					break
				}
			}
		}
	}
	// A moved DIRECTORY takes every duplicate-group member beneath it, so
	// those members are requested too as far as keep-one is concerned — or
	// two junk-only folders holding the same Thumbs.db could be moved one
	// after the other and drain the group in place. The directory itself is
	// then refused (refuse) when a held-back copy lives inside it.
	if len(reqDirs) > 0 {
		for _, g := range groups {
			for _, f := range g.Files {
				if p := canon.path(filepath.Join(f.Dir, f.Name)); isUnder(p, reqDirs) {
					requested[p] = true
				}
			}
		}
	}
	// The scan snapshot may be stale: a cached group member that vanished
	// since the scan must not count as a surviving copy — and a member that
	// no longer has the scan's identity is not a surviving copy of the
	// group's CONTENT either — so File Station is asked which members of
	// the touched groups still exist as recorded.
	exists := groupExistence(sess, groups, requested, canon)
	// A path inside a mount of this NAS's own shared folder is a second name
	// for a file that has one already: moving that file takes it along, so it
	// is never the copy that stays. Results scanned before such mounts were
	// skipped can still hold one.
	selfm := findSelfMounts()
	for p := range exists {
		if _, in := selfm.under(p); in {
			delete(exists, p)
		}
		// Nor is a copy in the recycle bin or a snapshot, which disappears
		// on its own. Results saved before such folders were refused as scan
		// folders can still hold one.
		if inSelfEmptying(p) {
			delete(exists, p)
		}
	}
	drops, outHeld, _ := keepOneDropsWhy(groups, requested, canonRefs, canon, exists, moveOut.isOut, nil)
	return &moveVet{
		tool:      req.Tool,
		canon:     canon,
		canonRefs: canonRefs,
		allowed:   allowed,
		idents:    idents,
		keepers:   keepers,
		drops:     drops,
		outHeld:   outHeld,
		staleHeld: map[string]bool{},
		selfm:     selfm,
		groups:    groups,
		requested: requested,
		exists:    exists,
		isOut:     moveOut.isOut,
		vols:      volumeRootsResolved(),
	}
}

// checkStaying re-derives the keep-one drops with every copy that is to stay
// read and matched against its group's content hash: the scan's hash is the
// group's content, and a copy that no longer reproduces it — damaged since
// the scan with its size and modified time standing — must not be what is
// left behind while the good copy moves. A copy that cannot be read does not
// count either. Only verification asks for this, and it costs a full read of
// one staying copy per touched group (more only when one fails). checking is
// called once, before the first read, so the progress line can say where the
// time is going.
func (v *moveVet) checkStaying(checking func()) {
	memo := map[string]bool{}
	intact := func(p, hash string) bool {
		if hash == "" {
			return true // no recorded content to compare against
		}
		if ok, seen := memo[p]; seen {
			return ok
		}
		if checking != nil {
			checking()
			checking = nil
		}
		h, err := verifyRead(p)
		ok := err == nil && h == hash
		memo[p] = ok
		return ok
	}
	v.drops, v.outHeld, v.staleHeld = keepOneDropsWhy(v.groups, v.requested, v.canonRefs, v.canon, v.exists, v.isOut, intact)
}

// holdsUnder reports whether any held-back path lies inside dir.
func holdsUnder(dir string, held map[string]bool) bool {
	for p := range held {
		if strings.HasPrefix(p, dir+"/") {
			return true
		}
	}
	return false
}

// refuse returns why the canonical path cp may not move at all, or nil when
// the request-level checks pass and execMoveFS's own identity checks decide.
func (v *moveVet) refuse(cp string) error {
	if sm, in := v.selfm.under(cp); in {
		return errors.New("not moved — " + sm.why())
	}
	switch {
	case !isUnder(cp, v.vols):
		return errors.New("outside allowed volumes")
	// drops: this request would take a group's last unrequested copy.
	// keepers: an earlier request already dissolved the group — its
	// survivor stays held back until the next duplicates scan.
	case v.staleHeld[cp]:
		return errors.New("keeping this copy in place — the copy of this group that would have stayed no longer matches what the scan found (it changed since the scan, or could not be read), so this one stays instead; rescan to see the group as it is now")
	case v.outHeld[cp]:
		return errors.New("keeping this copy in place — the other copies are ones Duplicate Finder already moved, and one copy must stay where it was")
	case v.drops[cp] || v.keepers[cp]:
		return errors.New("keeping one copy of this duplicate group")
	case isDirIdent(v.idents[cp]) && (holdsUnder(cp, v.drops) || holdsUnder(cp, v.keepers)):
		return errors.New("keeping one copy of a duplicate group that lives inside this folder")
	case isUnder(cp, v.canonRefs):
		return errors.New("read-only reference file")
	// A folder offered as empty can hold a junk-only folder that is a
	// reference folder; moving it would carry the reference away, and with it
	// a copy keep-one counted as staying. Checked against the live list, so a
	// reference set after the scan is honoured too.
	case isDirIdent(v.idents[cp]) && holdsAny(cp, v.canonRefs):
		return errors.New("this folder holds a read-only reference folder, so it stays where it is")
	// Refused BEFORE File Station is asked, because asking produces "no
	// such file or folder" for a file that plainly exists — a refusal
	// that sends the user looking for a vanished file instead of telling
	// them what is actually true. Checked on the base name of the path
	// being moved, matching what the scan recorded in NoMove.
	case !utf8.ValidString(cp):
		return errors.New("this file's name is not valid Unicode text, and DSM's File Station cannot address such a name, so it cannot be moved — rename it over SSH or from the computer that wrote it")
	case fsCannotAddress(filepath.Base(cp)):
		return errors.New("DSM's File Station cannot see this file, so it cannot be moved — delete it from the Mac that made it, or move the whole folder that holds it")
	case !v.allowed[cp]:
		return errors.New("not part of the current scan results — rescan and try again")
	// A Temporary Files row is a claim about the NAME, and what counts as junk
	// can change between the scan and the move — an upgrade that stopped
	// counting backup names. Judged now, by the rule in force now.
	case v.tool == "temp_files" && !isTempName(filepath.Base(cp)):
		return errors.New("this name is no longer counted as a temporary file — it may be a backup; rescan to see the current list")
	}
	return nil
}

// batchFolder is the preserve-mode tool folder, allocated LAZILY and at most
// ONCE per request.
//
// Lazily, because every per-file guard — the allowlist, keep-one, reference
// folders, and execMoveFS's own identity and fingerprint checks — refuses
// before anything is written, and a request whose files are all refused must
// not leave an empty "Duplicates" behind.
//
// Once, because execMoveFS runs per file: allocating there would produce
// Duplicates, Duplicates (1), Duplicates (2)… one per file, which is the exact
// scatter this folder exists to prevent. The error is memoized alongside the
// name, so a destination that refuses folder creation costs one failed attempt
// for the request rather than one per file.
type batchFolder struct {
	sess      *fsSession
	destShare string
	base      string
	tried     bool
	name      string
	err       error
}

// share returns the folder's share-space path, creating it on the first call.
func (b *batchFolder) share() (string, error) {
	if !b.tried {
		b.tried = true
		b.name, b.err = b.sess.allocBatchFolder(b.destShare, b.base)
	}
	if b.err != nil {
		return "", b.err
	}
	return b.destShare + "/" + b.name, nil
}

// moveOne vets and executes one requested path. It pins the source's parent,
// derives the canonical path that every check and the move itself act on,
// applies the request-level refusals and hands the rest to execMoveFS. gone
// reports that the source left its place — a clean move, or a failure after
// File Station had already moved it — so the caller prunes the row either way.
// at is where the entry landed (canonical), when that is known.
func (s *Server) moveOne(v *moveVet, batch func() (string, error), sess *fsSession, destShare, destCanon string, verify bool, note func(string), src string) (cp, at string, gone bool, err error) {
	if !allowedPath(src) {
		return "", "", false, errors.New("outside allowed volumes")
	}
	// Resolve the source's parent (src itself may be a symlink; the move
	// takes the link, never what it points at) to the canonical path read
	// off the opened folder: the guards below AND the File Station move all
	// act on that one canonical path, so the vetted path and the executed
	// path are never two different strings, and a parent swapped for a
	// symlink after the checks cannot redirect the operation to files living
	// elsewhere. (File Station is an external process, so a handle cannot
	// carry the move — acting on the canonical path is the strongest
	// available guarantee, and the folder is not held open meanwhile: on a
	// USB disk being unplugged, DSM stops any process that holds it.)
	pCanon, err := dirhandle.Resolve(filepath.Dir(src))
	if err != nil {
		return "", "", false, errors.New("cannot resolve path")
	}
	cp = filepath.Join(pCanon, filepath.Base(src))
	if sess.track != nil {
		sess.track.cp = cp
	}
	if err := v.refuse(cp); err != nil {
		return cp, "", false, err
	}
	// An empty-folder row is a claim about the folder's CONTENTS, and the
	// identity check in execMoveFS sees only its type and modified time. Ask
	// again, now, whether it still holds nothing but junk: content that
	// arrived since the scan must not ride along into the cleanup folder.
	if v.tool == "empty_folders" && isDirIdent(v.idents[cp]) {
		empty, cerr := confirmEmpty(cp, sess, nil)
		if cerr != nil {
			return cp, "", false, errors.New("could not confirm the folder is still empty — " + cerr.Error())
		}
		if !empty {
			return cp, "", false, errors.New("the folder is no longer empty — rescan and try again")
		}
	}
	at, err = execMoveFSAt(sess, src, cp, destShare, destCanon, v.idents[cp], batch, verify, note)
	var mbe movedButError
	gone = err == nil || errors.As(err, &mbe)
	return cp, at, gone, err
}

// setMoveProgress publishes how far the move in flight has got. It takes mu
// only — never moveMu, which handleMove holds for its whole run — so
// /api/state stays answerable throughout a move that may last minutes.
func (s *Server) setMoveProgress(running bool, done, total int, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.move.ID
	if !running {
		id = ""
	}
	s.move = moveState{Running: running, Done: done, Total: total, Name: name, ID: id}
}

// entIdent is what a scan recorded about a result entry: enough identity
// to notice, at move time, that the file at that path is no longer the one
// the scan saw.
type entIdent struct {
	size int64
	mod  string // fmtTime form, matching FileEnt.Mod
	// modUnix is the same instant as an epoch value; 0 for rows an older
	// build persisted, which fall back to the string form.
	modUnix int64
	isDir   bool
	pfx     string // content fingerprint; "" when the scan recorded none
	// hash is the scan's full-content hash; "" when the scan recorded none
	// (only duplicates rows carry one). When verification is on, the source
	// must still hash to exactly this before it is moved.
	hash string
}

// identOf is the identity a cached row carries into the move checks.
func identOf(f FileEnt) entIdent {
	return entIdent{size: f.Size, mod: f.Mod, modUnix: f.ModUnix, isDir: f.IsDir, pfx: f.Pfx, hash: f.Hash}
}

// isDirIdent reports whether any scan recorded this path as a directory.
func isDirIdent(ids []entIdent) bool {
	for _, id := range ids {
		if id.isDir {
			return true
		}
	}
	return false
}

// identMatches reports whether File Station's current view of a file agrees
// with any identity a scan recorded for its path. Directories compare type
// and mtime only (their reported size is not meaningful — but any content
// change bumps the mtime, which is exactly what must block moving a
// "confirmed empty" folder that gained content).
func identMatches(e fsEntry, wants []entIdent) (entIdent, bool) {
	mod := fmtTime(time.Unix(e.Additional.Time.Mtime, 0))
	// Prefer the strongest identity available — a full-content hash first,
	// then a prefix fingerprint — so the caller gets to make the strongest
	// check any scan recorded.
	var best entIdent
	found := false
	for _, w := range wants {
		if e.IsDir != w.isDir {
			continue
		}
		// The modification time compares as an epoch value where the scan
		// recorded one. The string form is a zone-less local time: a NAS
		// whose time zone changed between the scan and the move would
		// otherwise refuse every file as "changed since the scan".
		if w.modUnix != 0 {
			if e.Additional.Time.Mtime != w.modUnix {
				continue
			}
		} else if mod != w.mod {
			continue
		}
		if !e.IsDir && e.Additional.Size != w.size {
			continue
		}
		if w.hash != "" {
			return w, true
		}
		if !found || (best.pfx == "" && w.pfx != "") {
			best, found = w, true
		}
	}
	return best, found
}

// execMoveFS maps one vetted move into share space, applies the remaining
// structural checks (identity, self-containment, already-in-place), and
// delegates execution to File Station. The share-space source is derived
// from cp — the canonical path the guards vetted — never from the raw
// request path, so File Station is always asked to move exactly what was
// checked; and the file's current size/mtime/type must still match what
// the scan recorded, so a file replaced or modified since the scan is
// refused rather than moved as something it no longer is. When batch is
// non-nil (preserve mode) it yields the share-space path of the one folder
// this request moves into — created on its first call, so a request that
// refuses every file creates nothing — and the source's directory chain (as
// the user knows it, so the raw src) is mirrored INSIDE that folder via
// CreateFolder(force_parent), so the file's origin is always recorded. One
// folder per batch is what stops a batch merging into an earlier one's tree,
// and it is why moved files always keep their original names.
//
// Two known consequences of that folder, both accepted deliberately: a move
// that fails after the folder was allocated leaves it behind empty (removing
// it would race with concurrent writers, and File Station's Delete is
// recursive, so a compensating cleanup could destroy a file parked mid-
// staging); and creating it bumps the destination folder's mtime, so a
// destination that some scan itself recorded is afterwards refused by the
// identity check below — conservative, and correct.
// movedButError marks a failure that happened AFTER File Station completed
// the move: the file is at the destination, the source is gone, so the row
// must still prune — only the report differs. errors.As is the test.
type movedButError struct{ msg string }

func (e movedButError) Error() string { return e.msg }

// verifyRead hashes a file at an absolute filesystem path, opened as
// contentPrefixUnchanged opens: the paths handed in are either the canonical
// vetted source or a destination chain this very request created under the
// picker's canonical folder. dirhandle.OpenFile refuses anything but a
// regular file without ever blocking, so a named pipe or socket that some
// row named is a read error here — "could not read the file to verify it"
// — and not a move that never returns.
func verifyRead(p string) (string, error) {
	return hashFile(func() (*os.File, error) { return dirhandle.OpenFile(p) }, -1, nil)
}

// note lets the per-file progress line say when the time is going into
// verification rather than the move itself; nil means no verification.
func execMoveFS(sess *fsSession, src, cp, destShare, destCanon string, wants []entIdent, batch func() (string, error), verify bool, note func(string)) error {
	_, err := execMoveFSAt(sess, src, cp, destShare, destCanon, wants, batch, verify, note)
	return err
}

// execMoveFSAt is execMoveFS that also reports where the entry landed — its
// canonical path at the destination — whenever File Station put it in place,
// including a move whose verification then failed, and where it would land
// when the move's outcome is unsettled (unsettledError). A file left parked in
// a staging folder reports "": that folder is hidden and never scanned.
func execMoveFSAt(sess *fsSession, src, cp, destShare, destCanon string, wants []entIdent, batch func() (string, error), verify bool, note func(string)) (string, error) {
	srcShare, err := sess.shareSpacePath(cp)
	if err != nil {
		return "", errors.New("outside allowed volumes")
	}
	info, err := sess.getInfo([]string{srcShare}, []string{"size", "time"})
	if err != nil {
		var fe *fsError
		if errors.As(err, &fe) && fe.hasCode(408) {
			return "", errors.New("no such file or folder")
		}
		return "", err
	}
	e, ok := info[srcShare]
	if !ok || !e.exists() {
		return "", errors.New("no such file or folder")
	}
	want, ok2 := identMatches(e, wants)
	if !ok2 {
		return "", errors.New("file changed since the scan — rescan and try again")
	}
	// File Station has confirmed the type, size and modification time still
	// agree with the scan. That still leaves a file rewritten in place with
	// content of the same length and its mtime put back — a restored older
	// version, or a deliberate swap — which for a DUPLICATES result would
	// move a file that is no longer the duplicate the user was shown. Where
	// the scan recorded a content fingerprint, re-read the first 64 KiB and
	// insist it still matches. Any error is a refusal: this gate exists to
	// say no.
	if want.pfx != "" && !contentPrefixUnchanged(cp, want.pfx) {
		return "", errors.New("file contents changed since the scan — rescan and try again")
	}
	if e.IsDir && (destCanon == cp || strings.HasPrefix(destCanon+"/", cp+"/")) {
		return "", errors.New("destination is inside the folder being moved")
	}
	// Hoisted above the allocation below, so that no purely LOCAL refusal can
	// happen after something has been created at the destination. The check
	// is scoped to plain moves on purpose: a preserve batch folder is brand
	// new, so a file can never already be inside it, and a file sitting in an
	// EARLIER batch's mirrored tree now moves into the new batch rather than
	// being refused — which is what "batches never merge" means.
	if batch == nil && filepath.Dir(srcShare) == destShare {
		return "", errors.New("file is already in the destination")
	}
	// A file's content is hashed before it moves. Placed above batch() with
	// every other refusal, so a verify refusal creates nothing.
	// Across filesystems File Station's own move is copy-then-delete, and it
	// deletes the original before the copy is on the destination disk: a
	// power cut there loses both. So every move across filesystems copies,
	// checks the copy when verifying, forces it onto its disk, and only then
	// removes the original (transit.go). On one filesystem a move is a
	// rename and no byte of it travels.
	transit := crossesFS(filepath.Dir(cp), destCanon)
	preHash := ""
	var preStat os.FileInfo // taken BEFORE the hash: a write during it shows
	if !e.IsDir && (verify || transit) {
		preStat, _ = os.Lstat(cp)
	}
	if verify && !e.IsDir {
		if preHash, err = preMoveHash(cp, want, note); err != nil {
			return "", err
		}
	}
	ref := transitRef{hash: preHash, readBack: verify}
	if preStat != nil && preStat.Mode().IsRegular() {
		ref.size, ref.mtimeNs = preStat.Size(), preStat.ModTime().UnixNano()
	}
	if transit && e.IsDir {
		if note != nil && verify {
			note(" — verifying")
		}
		man, merr := takeManifest(cp, verify)
		if merr != nil {
			return "", errors.New("could not read what the folder holds (" + merr.Error() + ") — nothing was moved")
		}
		if !manifestHoldsOnlyJunk(man) {
			return "", errors.New("the folder is no longer empty — rescan and try again")
		}
		ref = transitRef{isDir: true, man: man, readBack: verify}
	}
	outShare := destShare
	if batch != nil {
		if outShare, err = batchTarget(sess, batch, src); err != nil {
			return "", err
		}
	}
	if transit {
		outFS := filepath.Join(destCanon, strings.TrimPrefix(outShare, destShare))
		name, terr := transitViaFS(sess, cp, srcShare, outShare, outFS, want, ref, note)
		if name == "" {
			return "", terr
		}
		return filepath.Join(outFS, name), terr
	}
	finalName, err := moveViaFS(sess, srcShare, outShare, want)
	if err != nil {
		var pe parkedError
		if errors.As(err, &pe) {
			return "", parkedOutcome(pe, destShare, destCanon, preHash)
		}
		var ue unsettledError
		if errors.As(err, &ue) {
			// Where the entry lands if the move is still running: reported, so
			// the caller records it as a copy this app put there.
			return filepath.Join(destCanon, strings.TrimPrefix(outShare, destShare), finalName), err
		}
		return "", err
	}
	// Where File Station put the entry. Derived, never guessed: outShare
	// always extends destShare, so grafting that extension onto the picker's
	// canonical folder, plus the name moveViaFS reports (a collision may have
	// forced a " (n)" variant), is exactly the landing path.
	at := filepath.Join(destCanon, strings.TrimPrefix(outShare, destShare), finalName)
	if verify && !e.IsDir {
		sess.track.placed(outShare + "/" + finalName)
		return at, verifyMoved(at, preHash, note)
	}
	return at, nil
}

// preMoveHash is verification's first half: prove the SOURCE is still exactly
// the content the scan verified, while it still exists. Where the scan
// recorded a full hash (duplicates), the fresh hash must equal it — this
// closes the scan→move window the 64 KiB fingerprint cannot (rot past the
// prefix with size and mtime standing). For rows without a recorded hash, the
// fresh hash becomes the reference the destination must reproduce.
func preMoveHash(cp string, want entIdent, note func(string)) (string, error) {
	if note != nil {
		note(" — verifying")
	}
	h, err := verifyRead(cp)
	if err != nil {
		return "", errors.New("could not read the file to verify it — nothing was moved")
	}
	if want.hash != "" && h != want.hash {
		return "", errors.New("file contents changed since the scan — rescan and try again")
	}
	if note != nil {
		note("")
	}
	return h, nil
}

// batchTarget allocates the batch folder (its first side effect, and
// deliberately the last step before the move: every refusal above it is
// local) and mirrors the source's directory chain — as the user knows it, so
// the raw src — inside it via CreateFolder(force_parent), so the file's origin
// is always recorded. It returns the share-space folder the file moves into.
func batchTarget(sess *fsSession, batch func() (string, error), src string) (string, error) {
	root, err := batch()
	if err != nil {
		return "", err
	}
	rel := strings.TrimPrefix(filepath.Dir(src), "/")
	if rel == "" {
		// Unreachable while shareSpacePath refuses volume roots, but a bare
		// join would silently aim the move at the batch folder's own parent
		// — refuse rather than depend on that.
		return "", errors.New("cannot mirror the folder path of a volume root")
	}
	outShare := filepath.Join(root, rel)
	if err := sess.createFolder(filepath.Dir(outShare), filepath.Base(outShare), true); err != nil {
		return "", err
	}
	return outShare, nil
}

// parkedOutcome reports a move that ended with the file inside the
// destination's staging folder. The source is gone and the only copy sits in
// the staging folder — the exact "moved but" condition: the row must prune,
// the message must carry where the file is, and when verification was asked
// for (preHash is set) it happens HERE, against the parked copy. The risky
// transit has already happened; "parked" must never mean "unverified".
func parkedOutcome(pe parkedError, destShare, destCanon, preHash string) movedButError {
	msg := pe.Error()
	if preHash != "" {
		parkedFS := filepath.Join(destCanon, strings.TrimPrefix(pe.tmpShare, destShare), pe.name)
		if h, herr := verifyRead(parkedFS); herr != nil {
			msg += "; the parked copy could not be read back to verify it"
		} else if h != preHash {
			msg += "; the parked copy does NOT match the original content — check it before deleting any other copy"
		} else {
			msg += "; the parked copy verified intact"
		}
	}
	return movedButError{msg}
}

// verifyMoved is verification's second half: read the DESTINATION back and
// require the exact content that left. Within one volume a move is a rename
// of pointers and this re-reads the same blocks; across volumes or onto a
// remote mount it is the only proof the data survived the transit. destFS is
// the landing path execMoveFSAt derived.
//
// Both failure modes happen AFTER the move — the source is gone — so they are
// reported as movedButError: the row prunes, the message carries the truth.
// "Could not be read back" is kept distinct from "does not match": the first
// is almost always the package user lacking read access to the destination
// share, and telling the user their data was damaged when the daemon merely
// could not look would be a false alarm with real consequences.
func verifyMoved(destFS, preHash string, note func(string)) error {
	if note != nil {
		note(" — verifying the moved copy")
	}
	h, herr := verifyRead(destFS)
	if herr != nil {
		why := "moved, but the copy could not be read back to verify it (" + herr.Error() + ") — compare the copies yourself before deleting anything"
		if errors.Is(herr, fs.ErrPermission) {
			why = "moved, but the copy could not be read back to verify it — grant the package user read access to the destination share, or compare the copies yourself before deleting anything"
		}
		return movedButError{why}
	}
	if h != preHash {
		return movedButError{"moved, but the copy at the destination does not match the original content — the data may have been damaged in transit; check it before deleting any other copy"}
	}
	return nil
}

// pruneMoved removes moved paths from every cached result set. canonPaths
// are canonical (symlink-resolved), and cached paths are canonicalized the
// same way, so a move requested through an alias still evicts the matching
// cached entry — a stale entry would later count as a phantom keep-one
// survivor.
//
// dirPaths names the moved entries that were DIRECTORIES: everything under
// one moved with it, so rows beneath those prune too. This exists for the
// junk-only "empty" folder: it moves with its junk inside, and that junk may
// hold temp_files rows — left in place they would point at paths that no
// longer exist and fail any later move with a misleading refusal. (A truly
// empty folder can contain no rows, which is why file-only moves never
// needed this.)
func (s *Server) pruneMoved(canonPaths, dirPaths []string, canon *dirResolver) {
	gone := map[string]bool{}
	names := map[string]bool{} // base names of the moved entries
	for _, p := range canonPaths {
		gone[p] = true
		names[filepath.Base(p)] = true
	}
	// A row can only have moved if its NAME is one of the moved entries' — or,
	// when a directory moved, if it lies beneath it. Rows failing both never
	// need canonicalizing, which is the whole cost here: the resolver is
	// handleMove's, already warm for every cached directory, and the loop
	// runs under s.mu, where a syscall per row stalled /api/state for the
	// duration of a 100k-row prune.
	candidate := func(f *FileEnt) bool {
		return names[f.Name] || len(dirPaths) > 0
	}
	// raw is the row's stored path, cp its canonicalized form. Both are tested
	// against dirPaths because a row under a JUST-MOVED directory can no
	// longer be canonicalized — its parent is gone, so canon.path() falls
	// back to the raw path — while dirPaths carries the resolved form the
	// move executed against. Testing one alone misses whenever the two
	// differ, and handleMove supplies both forms for the same reason.
	dropped := func(cp, raw string) bool {
		if gone[cp] || gone[raw] {
			return true
		}
		return len(dirPaths) > 0 && (isUnder(cp, dirPaths) || isUnder(raw, dirPaths))
	}
	if canon == nil {
		canon = newDirResolver()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.invalidateDerivedLocked() // cached view/date span describe rows that may just have moved
	for tool, res := range s.results {
		if groupedTools[tool] {
			out := res.Groups[:0]
			for _, g := range res.Groups {
				files := g.Files[:0]
				for _, f := range g.Files {
					raw := filepath.Join(f.Dir, f.Name)
					if !candidate(&f) || !dropped(canon.path(raw), raw) {
						files = append(files, f)
					}
				}
				g.Files = files
				if len(g.Files) >= 2 {
					out = append(out, g)
				} else if len(g.Files) == 1 && tool == "duplicates" {
					// The group dissolves, but its content must keep one
					// in-place copy: remember the survivor so a later move
					// request cannot take it before the next duplicates
					// scan re-derives the groups.
					//
					// Deliberately duplicates-only. A corrupted set losing
					// members down to one is not a group holding back a last
					// copy — recording a keeper here would pin an arbitrary
					// file as unmovable from the DUPLICATES view, refused with
					// wording about a duplicate group it is no longer in, and
					// only a completed duplicates scan clears it.
					if s.keepers == nil {
						s.keepers = map[string]bool{}
					}
					s.keepers[canon.path(filepath.Join(g.Files[0].Dir, g.Files[0].Name))] = true
				}
			}
			res.Groups = out
		} else {
			out := res.Files[:0]
			for _, f := range res.Files {
				raw := filepath.Join(f.Dir, f.Name)
				if !candidate(&f) || !dropped(canon.path(raw), raw) {
					out = append(out, f)
				}
			}
			res.Files = out
		}
	}
}

// groupExistence answers, for every member of a duplicate group this
// request touches, whether the file still exists per File Station AS THE
// SCAN RECORDED IT. The scan snapshot may be stale — a member deleted or
// moved externally since the scan must not excuse moving the last remaining
// copy, and neither must a member rewritten in place: a survivor is a copy
// of the group's CONTENT, and a file that no longer has the scan's size and
// mtime is not one, whatever its name. Untouched groups are skipped (their
// keep-one outcome cannot change). On a File Station error the map stays
// empty, which fails in the safe direction: unknown existence counts as
// missing, so more is held back, never less.
func groupExistence(sess *fsSession, groups []Group, requested map[string]bool, canon *dirResolver) map[string]bool {
	byShare := map[string][]string{} // share path → canonical members
	want := map[string][]entIdent{}  // share path → identities the scan recorded
	var shares []string
	for _, g := range groups {
		touched := false
		for _, f := range g.Files {
			if requested[canon.path(filepath.Join(f.Dir, f.Name))] {
				touched = true
				break
			}
		}
		if !touched {
			continue
		}
		for _, f := range g.Files {
			cp := canon.path(filepath.Join(f.Dir, f.Name))
			if sp, err := sess.shareSpacePath(cp); err == nil {
				if len(byShare[sp]) == 0 {
					shares = append(shares, sp)
				}
				byShare[sp] = append(byShare[sp], cp)
				// The GROUP ROW's own identity, never another tool's record of
				// the same path: a member rewritten in place and then listed by
				// a later temp-files scan would otherwise pass as a surviving
				// copy of content it no longer holds.
				want[sp] = append(want[sp], identOf(f))
			}
		}
	}
	out := map[string]bool{}
	if len(shares) == 0 {
		return out
	}
	info, err := sess.getInfo(shares, []string{"size", "time"})
	if err != nil {
		return out
	}
	for sp, cps := range byShare {
		e, ok := info[sp]
		if !ok || !e.exists() {
			continue
		}
		if _, same := identMatches(e, want[sp]); !same {
			continue
		}
		for _, cp := range cps {
			out[cp] = true
		}
	}
	return out
}

// keepOneDrops returns, for each duplicate group whose files were all
// requested for moving (and none is a protected reference file, which cannot
// move and therefore always survives), the one path to hold back so a copy
// of the group's content always remains. All comparisons are canonical:
// requested and refDirs must already be resolved, and the cached group paths
// are resolved here — a symlink alias for a group member must not skew the
// survivor count. exists is File Station's view of which members remain on
// disk: an unrequested member only counts as a survivor if it still exists,
// and the held-back copy is chosen among existing members when possible.
// The returned drop keys are canonical too.
//
// isOut (nil: none) names the copies Duplicate Finder itself moved. While a
// group still has an ORIGINAL on disk, only originals count as the copy that
// stays: a moved copy sits in a folder that exists to be emptied, and
// counting it would let the last original follow it there.
func keepOneDrops(groups []Group, requested map[string]bool, refDirs []string, canon *dirResolver, exists map[string]bool, isOut func(string) bool) map[string]bool {
	drops, _, _ := keepOneDropsWhy(groups, requested, refDirs, canon, exists, isOut, nil)
	return drops
}

// keepOneDropsWhy is keepOneDrops that also reports why each drop was held
// back when the plain reason would mislead: outHeld, because the copies left
// in place are moved copies; staleHeld, because a copy left in place failed
// intact — so the refusal can say so rather than name a group the user sees
// two copies of.
//
// intact (nil: not checked) reads a copy and reports whether it still holds
// the group's content, hash. With it, a copy that stays counts only once it
// has been read and matched: existence, size and modified time are what
// File Station can vouch for, and a copy damaged since the scan with all
// three standing would otherwise be the one kept while the good copy moves.
// It is asked lazily — of staying copies until one matches, and of the
// requested copies only when one of them must be held back, to hold back one
// that matches — so a group whose user left one copy unselected costs one
// read.
func keepOneDropsWhy(groups []Group, requested map[string]bool, refDirs []string, canon *dirResolver, exists map[string]bool, isOut func(string) bool, intact func(p, hash string) bool) (drops, outHeld, staleHeld map[string]bool) {
	drops, outHeld, staleHeld = map[string]bool{}, map[string]bool{}, map[string]bool{}
	original := func(p string) bool { return isOut == nil || !isOut(p) }
	for _, g := range groups {
		hash := g.Hash
		if hash == "" && len(g.Files) > 0 {
			hash = g.Files[0].Hash
		}
		paths := make([]string, len(g.Files))
		for i, f := range g.Files {
			paths[i] = canon.path(filepath.Join(f.Dir, f.Name))
		}
		// staying: this request leaves it where it is.
		staying := func(p string) bool { return !requested[p] || isUnder(p, refDirs) }
		stale := false
		holds := func(p string) bool {
			if intact == nil || intact(p, hash) {
				return true
			}
			stale = true
			return false
		}
		// Is an original still on disk? A requested one settles it without a
		// read; a staying one must hold the content to count.
		anyOriginal := false
		for _, p := range paths {
			if !staying(p) && exists[p] && original(p) {
				anyOriginal = true
				break
			}
		}
		for _, p := range paths {
			if anyOriginal {
				break
			}
			if staying(p) && exists[p] && original(p) && holds(p) {
				anyOriginal = true
			}
		}
		// With no original left on disk, every copy counts as before.
		counts := func(p string) bool { return !anyOriginal || original(p) }
		survivors, outSurvivors := 0, 0
		// The copy to hold back, best first: an existing original, any
		// existing copy, an original, any copy — the last path of each kind.
		var tiers [4][]string
		for _, p := range paths {
			if staying(p) {
				if exists[p] {
					if !counts(p) {
						outSurvivors++
					} else if survivors == 0 && holds(p) {
						survivors++
					}
				}
				continue
			}
			if !counts(p) {
				continue // a moved copy may move again; it is never the keeper
			}
			if exists[p] && original(p) {
				tiers[0] = append(tiers[0], p)
			}
			if exists[p] {
				tiers[1] = append(tiers[1], p)
			}
			if original(p) {
				tiers[2] = append(tiers[2], p)
			}
			tiers[3] = append(tiers[3], p)
		}
		if survivors > 0 {
			continue
		}
		var cands []string
		for _, t := range tiers {
			for i := len(t) - 1; i >= 0; i-- {
				cands = append(cands, t[i])
			}
		}
		if len(cands) == 0 {
			continue
		}
		keep := cands[0]
		if intact != nil {
			// Hold back a copy that still holds the content: holding back a
			// damaged one would move every good copy away. When none does, the
			// first is held all the same — one copy stays, whatever it holds.
			for _, p := range cands {
				if exists[p] && intact(p, hash) {
					keep = p
					break
				}
			}
		}
		drops[keep] = true
		switch {
		case stale:
			staleHeld[keep] = true
		case outSurvivors > 0:
			outHeld[keep] = true
		}
	}
	return drops, outHeld, staleHeld
}

// crossVolumeNeed sums the sizes of the request's files that would have to be
// COPIED to reach dest: File Station moves a file to another volume by
// copying it there and deleting the source, so the destination's volume must
// hold every such byte. Within one volume a move between two filesystems (a
// Btrfs shared folder is a subvolume of its own) copies too, one file at a
// time, so the largest such file is added; any other move within a volume
// is a rename and needs nothing. Sizes are
// the scan's own record of each entry — the identity the move is vetted
// against. A junk-only folder's size is the junk it carries with it; paths no
// scan listed contribute nothing here, the vetting refuses those on its own.
// A sparse file counts at its full size: a copy of one cannot be assumed to
// stay sparse.
func (v *moveVet) crossVolumeNeed(files []string, destCanon string) int64 {
	destVol := volumeOf(destCanon, v.vols)
	var need, largest int64
	for _, src := range files {
		cp := v.canon.path(filepath.Clean(src))
		ids := v.idents[cp]
		if destVol == "" || len(ids) == 0 {
			continue
		}
		switch {
		case volumeOf(cp, v.vols) != destVol:
			// From another volume: every such file stays on the destination.
			need += ids[0].size
		case crossesFS(filepath.Dir(cp), destCanon):
			// Same volume, another filesystem (a Btrfs shared folder is a
			// subvolume of its own): each file is copied before its original
			// goes, so the largest must fit, one at a time.
			if ids[0].size > largest {
				largest = ids[0].size
			}
		}
	}
	return need + largest
}

// volumeOf returns the volume root p lives under, or "" when none does.
func volumeOf(p string, vols []string) string {
	for _, r := range vols {
		if p == r || strings.HasPrefix(p, r+"/") {
			return r
		}
	}
	return ""
}

// volumeFree is the free space File Station reports for the volume holding
// p, and whether it could be established at all — an unknown figure refuses
// nothing.
func (s *fsSession) volumeFree(p string) (int64, bool) {
	vols, err := s.listShares()
	if err != nil {
		return 0, false
	}
	for _, v := range vols {
		if v.Total <= 0 {
			continue
		}
		roots := []string{v.Path}
		if rv, err := filepath.EvalSymlinks(v.Path); err == nil && rv != v.Path {
			roots = append(roots, rv)
		}
		if volumeOf(p, roots) != "" {
			return v.Total - v.Used, true
		}
	}
	return 0, false
}

// fmtBytes renders a byte count the way the app does, for a refusal that
// has to name two sizes in one sentence.
func fmtBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTP"[exp])
}
