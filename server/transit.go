// Verified moves between filesystems: copy, prove the copy, and only then
// remove the original. File Station moves an entry to another filesystem by
// copying it and deleting the source in one task, so verification run after
// that task can only REPORT damage done in transit — by then the original is
// gone and the damaged copy is all there is. This flow keeps the original in
// place until a copy at the destination has been read back and matched, so
// verification decides whether the original is removed at all.
package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
)

// crossesFS reports whether moving an entry out of the folder srcDir into the
// folder destDir leaves one filesystem for another: another volume, a USB
// disk, a remote folder mounted inside a share, or — on Btrfs, where every
// shared folder is its own subvolume — another shared folder. That is the
// move File Station performs as copy-then-delete. A path that cannot be
// examined counts as crossing: the careful flow is correct on one filesystem
// too, only slower. A variable so the tests can pick either flow.
var crossesFS = func(srcDir, destDir string) bool {
	vols := volumeRootsResolved()
	if volumeOf(srcDir, vols) != volumeOf(destDir, vols) {
		return true
	}
	a, err := os.Stat(srcDir)
	if err != nil {
		return true
	}
	b, err := os.Stat(destDir)
	if err != nil {
		return true
	}
	return linkOf(a).dev != linkOf(b).dev
}

// transitRef is what the copy at the destination must reproduce: a file's
// content hash, or a folder's manifest.
type transitRef struct {
	isDir bool
	hash  string
	man   manifest
	// size and mtimeNs are the original file as the disk itself reported it
	// just before it was hashed, to the nanosecond. Retirement requires the
	// same: File Station's identity is whole seconds, and an in-place write
	// within the same second, after the copy was verified, would otherwise
	// pass and delete the only copy of the newer bytes. 0 when not taken.
	size    int64
	mtimeNs int64
	// readBack is Verify: the copy is read back and must reproduce hash (a
	// file) or man (a folder) before it is used. Without it the copy is still
	// forced onto its disk before the original goes, but its bytes are not
	// read; man is then names, types and sizes only, kept to tell whether the
	// original changed before it is removed.
	readBack bool
}

// manEnt is one entry of a folder manifest, keyed by its path inside the
// folder ("sub/y.tmp"). The folders this flow moves are empty-folder rows:
// junk files, Synology's @eaDir cache, and folders holding only the same.
// A folder inside is an entry of its own, its size and modified time
// standing for what it holds.
type manEnt struct {
	typ   fs.FileMode // the type bits only
	size  int64
	mtime int64  // nanoseconds: a same-second in-place write must show
	hash  string // regular files, when hashed
	link  string // symlinks
}

type manifest map[string]manEnt

// maxManifest bounds a folder manifest, every depth together, as
// emptyCheckMax bounds the empty-folder confirmation: past it the folder is
// refused rather than half-checked.
const maxManifest = 10000

// takeManifest reads every entry of dir at every depth except @eaDir folders —
// Synology's thumbnail cache, regenerated on demand and not reliably carried
// by a copy; anything else of that name is an entry like any other — with each regular file's content hash when hashed is set. A
// folder inside is recorded and then read in turn, so a copy must reproduce
// every level, and an original whose folders gained or lost anything since
// no longer matches. Symlinks are recorded, never followed. Each folder is
// closed before the ones inside it are opened.
func takeManifest(dir string, hashed bool) (manifest, error) {
	m := manifest{}
	todo := []string{""}
	for len(todo) > 0 {
		rel := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		subs, err := readManifestDir(dir, rel, hashed, m)
		if err != nil {
			return nil, err
		}
		todo = append(todo, subs...)
	}
	return m, nil
}

// readManifestDir adds the entries of the folder at rel inside dir to m,
// and returns the folders inside it, as keys, still to be read.
func readManifestDir(dir, rel string, hashed bool, m manifest) ([]string, error) {
	d, err := os.Open(filepath.Join(dir, rel))
	if err != nil {
		return nil, err
	}
	defer d.Close()
	var subs []string
	for {
		ents, rerr := d.ReadDir(256)
		for _, e := range ents {
			if e.Name() == "@eaDir" && e.IsDir() {
				continue
			}
			if len(m) >= maxManifest {
				return nil, fmt.Errorf("the folder holds more than %d entries", maxManifest)
			}
			key := e.Name()
			if rel != "" {
				key = rel + "/" + key
			}
			p := filepath.Join(dir, key)
			fi, err := os.Lstat(p)
			if err != nil {
				return nil, err
			}
			me := manEnt{typ: fi.Mode().Type(), size: fi.Size(), mtime: fi.ModTime().UnixNano()}
			switch {
			case fi.IsDir():
				subs = append(subs, key)
			case fi.Mode().IsRegular() && hashed:
				if me.hash, err = verifyRead(p); err != nil {
					return nil, err
				}
			case fi.Mode()&fs.ModeSymlink != 0:
				if me.link, err = os.Readlink(p); err != nil {
					return nil, err
				}
			}
			m[key] = me
		}
		if rerr == io.EOF {
			return subs, nil
		}
		if rerr != nil {
			return nil, rerr
		}
	}
}

// manifestHoldsOnlyJunk holds a folder's manifest to the empty-folder rule
// that offered it (innerDir and isTempName, as dirHoldsOnlyJunk applies
// them): every folder inside an ordinary one, every other entry a junk FILE.
// The move-time check ran a moment earlier; a real file arriving in between
// would otherwise be hashed into the manifest, copied, verified, and leave
// with the folder.
func manifestHoldsOnlyJunk(m manifest) bool {
	for key, e := range m {
		name := path.Base(key)
		switch {
		case e.typ.IsDir():
			if _, reject := innerDir(name); reject {
				return false
			}
		case e.typ.IsRegular():
			if !isTempName(name) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// copyMatches reports whether a copy's manifest reproduces the original's:
// the same names, and for each the same type and the same content (or link
// target). Modified times are not compared — a copy's are its own business.
func copyMatches(orig, cp manifest) bool {
	if len(orig) != len(cp) {
		return false
	}
	for name, o := range orig {
		c, ok := cp[name]
		if !ok || c.typ != o.typ || c.hash != o.hash || c.link != o.link {
			return false
		}
		if o.typ.IsRegular() && c.size != o.size {
			return false
		}
	}
	return true
}

// unchanged reports whether a folder still holds exactly what it held when
// its manifest was taken: the same names, types, sizes and modified times.
func unchanged(orig, now manifest) bool {
	if len(orig) != len(now) {
		return false
	}
	for name, o := range orig {
		n, ok := now[name]
		if !ok || n.typ != o.typ || n.size != o.size || n.mtime != o.mtime || n.link != o.link {
			return false
		}
	}
	return true
}

// hiddenName is a fresh dot-name for a folder or entry this flow parks out of
// sight: the scanner skips dot-names, so nothing parked is ever offered as a
// result.
func hiddenName(prefix string) (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(buf), nil
}

// readBackFailure says why a copy at the destination could not be read
// back. Only a refused read is a matter of access, and only then is the
// user sent to the share's permissions.
func readBackFailure(err error) string {
	if errors.Is(err, fs.ErrPermission) {
		return "the copy at the destination could not be read back to verify it — grant the package user read access to the destination share"
	}
	return "the copy at the destination could not be read back to verify it (" + err.Error() + ")"
}

// settleFailure says why a copy could not be confirmed as saved on the
// destination disk. Saving it needs it opened, so a refusal there is the
// package user lacking read access to the destination share.
func settleFailure(err error) string {
	if errors.Is(err, fs.ErrPermission) {
		return "the copy could not be confirmed as saved to the destination disk — grant the package user read access to the destination share"
	}
	return "the copy could not be confirmed as saved to the destination disk (" + err.Error() + ")"
}

// renamedInside names an entry of a copied folder that arrived under another
// name because the destination could not store it as it was, "" when the
// copy differs for any other reason. Only names mayBeRenamed flags count, and
// only when the copy holds an entry the original does not: a rename, not a
// loss.
func renamedInside(orig, cp manifest) string {
	extra := false
	for name := range cp {
		if _, ok := orig[name]; !ok {
			extra = true
		}
	}
	if !extra {
		return ""
	}
	for name := range orig {
		if _, ok := cp[name]; !ok && mayBeRenamed(name) {
			return name
		}
	}
	return ""
}

// untouched is the ending of every failure before the original was touched:
// whatever went wrong, the original is exactly where it was.
func untouched(why string) error {
	return errors.New(why + " — nothing was moved; the original is untouched")
}

// transitViaFS moves the entry at srcShare (filesystem path cp) into outShare
// (filesystem path outFS) across filesystems:
//
//  1. COPY it into a fresh hidden staging folder at the destination.
//  2. With Verify, READ THE COPY BACK and require ref — the content that
//     left. A mismatch discards the copy and leaves the original alone.
//  3. Force the copy onto the destination disk (settleOnDisk). Reading it
//     back proves its bytes, but from the NAS's memory.
//  4. Put the copy in place (claimFromStaging: a rename on the destination's
//     filesystem, " (n)" on a name clash, never an overwrite), and force
//     that rename onto the disk too.
//  5. Retire the original (retireOriginal).
//
// It returns the name the copy landed under whenever step 4's rename
// completed, even when a later step failed — the copy IS at the destination,
// and the caller records it as one this app put there. An error before that
// is a plain error and the original is untouched; after it, it is plain when the
// original is still at its path (both copies exist) and movedButError when it
// is not.
func transitViaFS(s *fsSession, cp, srcShare, outShare, outFS string, want entIdent, ref transitRef, note func(string)) (string, error) {
	say := func(stage string) {
		if note != nil {
			note(stage)
		}
	}
	base := filepath.Base(srcShare)
	origBase := base
	tmp, err := hiddenName(".dupfinder-tmp-")
	if err != nil {
		return "", err
	}
	tmpShare := outShare + "/" + tmp
	tmpFS := filepath.Join(outFS, tmp)
	// Journaled before it exists, so a stop right after it is made leaves no
	// folder nothing knows about (tidy.go).
	if err := s.track.staging(tmpShare); err != nil {
		return "", err
	}
	if err := s.createFolder(outShare, tmp, false); err != nil {
		return "", err
	}
	say(" — copying")
	if err := s.copyOnce(srcShare, tmpShare); err != nil {
		return "", s.discardCopy(tmpShare, srcShare, origBase, want, untouched("File Station could not copy it to the destination ("+err.Error()+")"))
	}
	if ref.readBack {
		say(" — verifying the copy")
	}
	// The destination may have stored it under another name (mayBeRenamed).
	// The staging folder is this request's alone, so when the name it was
	// sent under is not there, its one entry is the copy.
	if _, lerr := os.Lstat(filepath.Join(tmpFS, base)); lerr != nil {
		got, there, serr := s.stagedName(tmpShare, base)
		if serr != nil || !there {
			return "", s.discardCopy(tmpShare, srcShare, origBase, want, untouched("File Station reported the copy finished, but it could not be found at the destination"))
		}
		base = got
	}
	staged := filepath.Join(tmpFS, base)
	switch {
	case !ref.readBack:
	case ref.isDir:
		got, merr := takeManifest(staged, true)
		if merr != nil {
			return "", s.discardCopy(tmpShare, srcShare, origBase, want, untouched(readBackFailure(merr)))
		}
		if !copyMatches(ref.man, got) {
			if n := renamedInside(ref.man, got); n != "" {
				return "", s.discardCopy(tmpShare, srcShare, origBase, want, untouched("the destination cannot store every name inside this folder as it is (File Station renamed "+strconv.Quote(n)+"), so the copy was discarded"))
			}
			return "", s.discardCopy(tmpShare, srcShare, origBase, want, untouched("the copy at the destination does not match the original — the data was damaged in transit"))
		}
	default:
		h, herr := verifyRead(staged)
		if herr != nil {
			return "", s.discardCopy(tmpShare, srcShare, origBase, want, untouched(readBackFailure(herr)))
		}
		if h != ref.hash {
			return "", s.discardCopy(tmpShare, srcShare, origBase, want, untouched("the copy at the destination does not match the original — the data was damaged in transit"))
		}
	}
	// Forced onto its disk while it is still in the staging folder, so a copy
	// that cannot be is discarded with the original untouched; the rename
	// that puts it in place is forced out after it.
	say(" — saving the copy to disk")
	if serr := settleOnDisk(staged); serr != nil {
		return "", s.discardCopy(tmpShare, srcShare, origBase, want, untouched(settleFailure(serr)))
	}
	say("")

	// The copy's own identity is what the final hop looks for if its answer
	// is lost: a copied folder's modified time is the copy's, not the
	// original's, so the scan's record cannot recognise it.
	stagedWant := want
	if info, ierr := s.getInfo([]string{tmpShare + "/" + base}, []string{"size", "time"}); ierr == nil {
		if e, ok := info[tmpShare+"/"+base]; ok && e.exists() {
			stagedWant = entIdent{isDir: e.IsDir, size: e.Additional.Size, modUnix: e.Additional.Time.Mtime}
		}
	}
	name, err := s.claimFromStaging(tmpShare, base, outShare, stagedWant)
	if err != nil {
		var pe parkedError
		if errors.As(err, &pe) {
			return "", s.discardCopy(tmpShare, srcShare, origBase, want, untouched("the verified copy could not be put in place ("+pe.cause.Error()+")"))
		}
		// The final hop's answer was lost and the copy is in neither place
		// File Station was asked about. The original was never touched.
		return "", untouched("File Station's answer was lost while putting the verified copy in place — check " + outShare + " for it")
	}
	s.track.placed(outShare + "/" + name)
	if serr := settleOnDisk(filepath.Join(outFS, name)); serr != nil {
		return name, keptBoth(settleFailure(serr))
	}
	return name, s.retireOriginal(srcShare, cp, filepath.Join(outFS, name), want, ref)
}

// discardCopy removes a staging folder whose copy is not going to be used,
// and returns why (the error to report). Only once the original is confirmed
// still in place exactly as the scan recorded it, and only while the staging
// folder holds nothing but the copy (stagingHoldsOnlyCopy): it then holds
// nothing that exists nowhere else. Otherwise it is left — visible by path
// in the report — because it may hold the only copy of something.
func (s *fsSession) discardCopy(tmpShare, srcShare, base string, want entIdent, why error) error {
	if !s.sourceIntact(srcShare, want) {
		return fmt.Errorf("%v (a copy was left in %s — the original could not be confirmed in place, so it was kept)", why, tmpShare)
	}
	if !s.stagingHoldsOnlyCopy(tmpShare, base) {
		return fmt.Errorf("%v (the staging folder %s was left as it is: it holds something other than the copy, which may exist nowhere else)", why, tmpShare)
	}
	if derr := s.removeTree(tmpShare); derr == nil {
		return why
	}
	return fmt.Errorf("%v (the unused copy could not be removed from %s)", why, tmpShare)
}

// stagingHoldsOnlyCopy reports whether a staging folder holds nothing but the
// copy of base — under its own name or the one a destination that cannot
// store it gives it (ownStagedName) — and DSM's own @eaDir thumbnail cache.
// The folder is this request's, under a fresh random name, but nothing stops
// another program writing into it meanwhile; what it put there must not be
// deleted with the copy. A folder that cannot be listed holds unknowns.
func (s *fsSession) stagingHoldsOnlyCopy(tmpShare, base string) bool {
	var data struct {
		Files []struct {
			Name  string `json:"name"`
			IsDir bool   `json:"isdir"`
		} `json:"files"`
		Total int `json:"total"`
	}
	if err := s.call("SYNO.FileStation.List", "list", url.Values{
		"folder_path": {jsonQuote(tmpShare)},
		"offset":      {"0"},
		"limit":       {"10"},
	}, &data); err != nil || data.Total > len(data.Files) {
		return false
	}
	copies := 0
	for _, f := range data.Files {
		switch {
		case f.Name == "@eaDir" && f.IsDir:
		case ownStagedName(base, f.Name):
			copies++
		default:
			return false
		}
	}
	return copies <= 1
}

// retireOriginal removes the original once its verified copy is in place.
// The original is first RENAMED to a hidden name beside itself — one atomic
// step that takes it out of reach of anything still addressing it by path,
// so nothing written there afterwards can be deleted with it — and only then
// re-checked: it must still be what was verified (a file: the scan's type,
// size and modified time; a folder: the same, plus every entry unchanged).
// Anything else puts it back under its own name and leaves both copies.
//
// The hidden name is journaled first, with where the copy is: a stop between
// the rename and the delete leaves the original under that name, and the
// next move or scan finishes the job (tidy.go). copyFS is the copy, placed.
func (s *fsSession) retireOriginal(srcShare, cp, copyFS string, want entIdent, ref transitRef) error {
	q, err := hiddenName(".dupfinder-del-")
	if err != nil {
		return keptBoth("a name to retire it under could not be made")
	}
	qShare := filepath.Dir(srcShare) + "/" + q
	qFS := filepath.Join(filepath.Dir(cp), q)
	it := tidyItem{Retired: qShare, RetiredFS: qFS, OrigShare: srcShare, Copy: copyFS}
	if jerr := s.track.retiring(it); jerr != nil {
		return keptBoth("its record could not be written")
	}
	sure, err := s.retireHidden(srcShare, qShare, qFS, want, ref)
	// The next move or scan settles it (tidy.go) whenever the original may be
	// left under its hidden name: it is, or File Station's answers were lost
	// and it cannot be told. Settling one that is not there costs a lookup.
	var mbe movedButError
	if errors.As(err, &mbe) || !sure {
		s.track.stuck(it)
	}
	return err
}

// retireHidden is retireOriginal from the rename on. sure is false when the
// outcome rests on an answer that was lost: the original may be under its
// hidden name although the error, or nil, says otherwise.
func (s *fsSession) retireHidden(srcShare, qShare, qFS string, want entIdent, ref transitRef) (sure bool, err error) {
	q := filepath.Base(qShare)
	if rerr := s.rename(srcShare, q); rerr != nil {
		// A lost answer may hide a rename that happened.
		if !moveOutcomeUnknown(rerr) {
			return true, keptBoth("File Station could not rename it (" + rerr.Error() + ")")
		}
		there, _, serr := s.statShare(qShare)
		if serr != nil || !there {
			return serr == nil, keptBoth("File Station could not rename it (" + rerr.Error() + ")")
		}
	}
	same := false
	if info, ierr := s.getInfo([]string{qShare}, []string{"size", "time"}); ierr == nil {
		if e, ok := info[qShare]; ok && e.exists() {
			_, same = identMatches(e, []entIdent{want})
		}
	}
	if same && !ref.isDir && ref.mtimeNs != 0 {
		fi, lerr := os.Lstat(qFS)
		same = lerr == nil && fi.Size() == ref.size && fi.ModTime().UnixNano() == ref.mtimeNs
	}
	if same && ref.isDir {
		now, merr := takeManifest(qFS, false)
		same = merr == nil && unchanged(ref.man, now)
	}
	if !same {
		return true, s.restoreOriginal(qShare, srcShare, "it changed while it was being moved")
	}
	var derr error
	if ref.isDir {
		derr = s.removeTree(qShare)
	} else {
		derr = s.removeEmptyFolder(qShare) // on a file: deletes the file
	}
	if derr != nil {
		if there, _, serr := s.statShare(qShare); serr == nil && !there {
			return true, nil // removed; only the answer was lost
		}
		return true, s.restoreOriginal(qShare, srcShare, "File Station could not delete it ("+derr.Error()+")")
	}
	// DSM can answer that a delete succeeded when the disk refused it — seen
	// on an exFAT disk unplugged mid-write, whose damaged folder the kernel
	// would not remove. The original then sits, whole, under its hidden name
	// beside a copy already saved: the next move or scan deletes it once the
	// disk lets it (tidy.go). When even the lookup fails, the delete is taken
	// at its word and the next move or scan checks.
	there, _, serr := s.statShare(qShare)
	if serr == nil && there {
		return true, movedButError{"copied and checked, but the original could not be deleted although File Station said it was — it is at " + qShare + " (the disk may need checking); Duplicate Finder tries again the next time you scan or move files"}
	}
	return serr == nil, nil
}

// restoreOriginal puts a retired original back under its own name after the
// removal was called off. When even that fails, the original sits at its
// hidden name: the source path is empty, so the report says where it is and
// is the movedButError kind.
func (s *fsSession) restoreOriginal(qShare, srcShare, why string) error {
	if err := s.rename(qShare, filepath.Base(srcShare)); err == nil {
		return keptBoth(why)
	}
	if there, _, serr := s.statShare(srcShare); serr == nil && there {
		if gone, _, qerr := s.statShare(qShare); qerr == nil && !gone {
			return keptBoth(why) // renamed back; only the answer was lost
		}
	}
	return movedButError{"copied and verified, but the original was not removed (" + why + ") and could not be put back under its own name — it is at " + qShare + "; rename it back, or delete it once you have checked the copy"}
}

// keptBoth reports a verified copy in place with its original still where it
// was: nothing is lost, but there are now two copies.
func keptBoth(why string) error {
	return errors.New("copied and verified, but the original was left in place (" + why + ") — both copies now exist; delete one once you have checked them")
}
