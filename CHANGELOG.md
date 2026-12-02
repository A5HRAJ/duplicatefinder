# Changelog

Notable changes to Duplicate Finder. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/); versions are the
package versions shown in Package Center.

## [1.1.15] - 2026-12-02

### Fixed
- If the disk an interrupted move came from was unplugged when the next
  scan ran, the tidy-up took the hidden original as already dealt with
  and forgot it, leaving it hidden. It now waits until the disk is back,
  then settles it.
- Before deleting a hidden original, the tidy-up now makes sure its copy
  is saved on the destination disk, and checks the original once more in
  case something changed it after the comparison.
- A hidden holding folder is removed only while it holds nothing but
  Duplicate Finder's own copy; anything else found in it is left alone
  and the report says so.
- A file named `@eaDir` was skipped when a moved folder was compared with
  its copy, as if it were one of DSM's thumbnail folders. Only folders of
  that name are skipped now.
- If File Station's replies were lost twice in a row while an original
  was being hidden or deleted, the app could stop tracking it. It is now
  noted for the tidy-up, and a restart keeps the note.
- If the tidy-up list could not be saved (a full package volume), a
  restart lost what was left to tidy. The move's journal is now kept so
  the next start still knows.
- When a copy has gone missing, the tidy-up now says the original is back
  and is the only copy, instead of "both copies exist".

## [1.1.14] - 2026-12-02

### Changed
- Every move between two disks (to a USB disk, say) now copies each file,
  makes sure the copy is saved on the destination disk, and only then
  deletes the original, with Verify on or off. Small moves between disks
  with Verify off are slower than before, because they now wait for the
  disk. Duplicate Finder's service user now needs read access to the
  destination shared folder for every such move, not only checked ones.

### Fixed
- A power cut during a move between disks could lose files: the original
  was deleted while its copy was still only in the NAS's memory. On a
  DS124, a reset partway through a move to a USB disk lost four files that
  the report listed as moved. The same test now loses nothing.
- Unplugging a USB disk that a move was copying to stopped Duplicate
  Finder, because DSM ends every program holding something open on a disk
  it unmounts. Nothing stays open on a disk during a move now; the app
  keeps running and reports what was and was not moved.
- A duplicates scan that could not read a file (a disk unplugged
  mid-scan, a damaged file) left it out without a word, so its copy
  looked unique and the scan said "completed" with no problems. Such
  files are now listed among the scan's issues, explained as left out of
  the comparison; advice about permissions now appears only for folders
  the app was refused.
- An interrupted move could leave a hidden holding folder
  (`.dupfinder-tmp-…`) at the destination, or an original under a hidden
  name (`.dupfinder-del-…`), for you to remove by hand. The next move or
  scan now tidies these up: an empty holding folder is removed, and a
  hidden original is deleted only when its copy matches it byte for byte;
  otherwise it gets its name back and the report says both copies exist.
- DSM can answer that a delete succeeded when it did not (seen on a
  damaged exFAT USB disk). A delete is now believed only once the item is
  gone.
- A move could act on a list that a newer scan replaced in the moment
  between its checks. It is now refused as "replaced".
- A move whose copy reply from File Station was lost reported "nothing was
  moved" while the copy could still arrive. It now says the files may
  still arrive, and where.
- A move made from rows of an older page could send the newest scan's
  stamp instead of the stamp of the scan the rows came from.
- A scan started inside a folder that files had been moved into missed
  the record of those moves kept in a folder above it, so moved copies
  could look like originals.
- A move of thousands of files with very long paths could write a record
  of the moved files too large to read back.
- A folder holding hundreds of junk files with very long paths could not
  be confirmed empty, because File Station's reply was cut off at 1 MiB.
  Replies up to 16 MiB are now read, and larger ones asked for in smaller
  pages.

## [1.1.13] - 2026-11-17

### Added
- An ⓘ after "Verify file contents after moving" in the move dialog, like
  the ones in DSM's own settings, now explains the choice when the pointer
  rests on it: with Verify on, each file is read again before it moves
  and its copy read back afterwards, safer but slower; with it off, the move
  is faster, but only a quick check is made first and nothing is read back,
  so a changed file or a copy damaged on its way can go unnoticed.

### Fixed
- A move from a list that a newer scan had replaced (one started from
  another window, say) was refused, but the old list stayed on screen, so
  choosing the files again was refused again until you switched views. The
  newer results are now loaded right away, and the notice says nothing was
  moved. Notices passed on from the NAS also start with a capital letter
  now.
- The Scan Issues window cut off the end of its explanation on a NAS where
  the service user's name is long (such as "sc-duplicatefinder"), hiding
  "then a new scan." The explanation now scrolls with the list and is
  always shown in full.
- A folder name containing HTML could run as code in the administrator's
  DSM page when the mouse rested on that folder in the sidebar's scan
  scope. Its tooltip now shows the name as plain text, like every other
  tooltip in the app.
- Since 1.1.12, a folder holding nothing but a read-only reference folder
  (one that held only junk files such as Thumbs.db) was offered as an
  empty folder, and moving it took the reference folder along. With a twin
  folder selected too, both copies of a file could leave. Such a folder is
  no longer offered, and is refused at move time if the reference folder
  was set after the scan.
- The hidden record a move straight into a folder leaves there could be
  copied into another folder, for example by copying a cleanup folder's
  contents back, hidden folder included. Beside the original it then
  marked the original as moved too, and with every copy marked as moved,
  the last original could be moved after them. A record now names the
  folder it was written for and counts only there.
- A verified move to another disk checked, just before deleting the
  original, that it had not changed since its copy was verified, but only
  to the second. A file rewritten in place at the same length within that
  second, such as a download still being written, was deleted, and only
  the older copy survived at the destination. The check is now to the
  nanosecond, and such a file is kept beside its copy.
- A real file saved into an empty folder in the moment between the app's
  last emptiness check and its copying of the folder to another disk was
  copied along and left with the folder. What is copied is now checked
  against the same rule, and the folder stays.
- The hidden record a move straight into a folder leaves there listed
  only the files moved; when a folder was moved (an Empty Folders row),
  the junk files it carried were not listed. Should the app's own records
  be lost, a copy among them could look like an original again. The
  record now lists every file inside a moved folder too.
- A very large move wrote its whole list as one hidden record, which
  could be bigger than the app would read back, and a record that was
  damaged or too big was passed over without a word. A large move now
  writes several records, and a record that cannot be read is listed as
  an issue of the scan, naming its folder. How much a scan reads from
  such records is bounded, so a planted or damaged one cannot exhaust a
  small NAS's memory.
- Stopping a scan right after it had recognised moved copies from their
  folder's record, before it showed any results, threw that away: after
  the package restarted, results from earlier could treat a moved copy as
  an original again. What a scan recognises this way is now saved at once.
- Results saved before 1.1.12 could still list a copy inside the recycle
  bin or a snapshot, from when such a folder could be scanned directly, and
  that copy could count as the one that stays. It never does now, even
  before the next scan.
- With DSM's own protection against cross-site requests turned off (it is
  on by default), a web page on another site could make an administrator's
  browser start a scan or a move, or clear the reference folders. The app
  now accepts such requests only in the form it sends them itself, which a
  browser will not send to another site without its consent.
- The app's gateway passed the administrator's DSM session to whatever was
  listening on the service's port. Had the service stopped and another
  program on the NAS taken its port, that program would have received the
  session. The gateway now checks that the listener belongs to the
  package's own user, and sends nothing otherwise.
- The gateway accepted a request carrying a valid sign-in token followed by
  an empty second one as if it carried one. It still needed a valid
  administrator's token, but it now refuses any request with more than one.
- Moving a file from one user's Cloud Sync folder in their home into another
  user's folder of the same name gave no warning, though it removed the file
  from the first user's synced copy. It now warns, as any other move out of
  a synced folder does.
- Choosing Move Anyway after the synced-folder warning agreed to every
  synced folder, including one that became synced while the question was
  open. It now agrees only to the folders the question named; any other is
  asked about first, and nothing moves until then.
- If another scan replaced the results while a question about a move was
  open (from another window, or by another administrator), the move went
  ahead with whatever files the new scan listed at those places. It now
  moves nothing and asks you to look at the list again.
- When a move onto a full destination failed and DSM's next answer was then
  lost too, the app could report the file as "parked" in a hidden folder and
  drop it from the list, though it had not moved. It now checks that the
  original is still in place first. And it now removes an incomplete copy
  from that hidden folder only when it carries the file's own name.
- After a move, a file that had to be given another name, " (1)" because
  the name was taken or a new name a USB disk chose for it, was not
  mentioned, so you could not tell which file was yours. The report now
  names each one with where it is.
- A move that ended with both "the results could not be saved" and "the
  record could not be left" showed the second warning over the first.
  Both now appear together, in the Move Issues window when there are
  issues, otherwise in one notice.
- When the package stopped just as a file left a hidden holding folder for
  its final name, the report of the cut-short move named only the final
  place, though the file could still be in the holding folder. It now
  names both.
- With "Match by name" turned on, two names for one and the same file (a
  hard link) could show as a duplicate group, and so could such names left
  together after the real copy beside them was moved. They no longer do.
- A move request that did not say whether to verify was not verified. The
  app always says so, but the service itself now verifies unless told not
  to.
- The check that the destination has room before a move began now also
  covers a move between two shared folders on one Btrfs volume, which
  copies each file before removing it.
- On start-up the service cleared leftover temporary files in its own data
  folder by their shape alone, so any file there ending in ".tmp-" and a
  number went too. It now clears only its own.

## [1.1.12] - 2026-11-17

### Added
- A move straight into a folder (not the default "keep folder structure")
  now also leaves a small hidden record in that folder,
  `.duplicate-finder-moved`, listing the files it put there. The app's own
  record of the copies it moved lives in the package's data, which Package
  Center's Repair can erase and which stays behind when the files go to a
  new NAS; without it, a copy moved straight into a folder looked like an
  original again, and the last real copy could then be moved after it. The
  record travels with the folder, and a scan reads it, so those copies stay
  known as moved. Delete the hidden folder if you no longer want that.

### Fixed
- A folder inside the recycle bin (`#recycle`) or a snapshot (`#snapshot`)
  could be added to the scan scope, or as a reference folder, and its files
  then counted as copies that stay — though they disappear when the bin is
  emptied or the snapshot expires. Such folders are now refused, as they
  already were when met inside a scanned folder.
- When the destination filled up partway through a move without
  verification, the app could report the file as "parked" in a hidden
  staging folder and drop it from the list, although the original never
  left; the parked file was an incomplete copy. The app now says the
  original is untouched, removes an incomplete copy it can prove is one,
  and says where File Station may have left another. "No space left" and
  "quota used up" are named as such instead of by error number.
- Empty Folders never listed a folder whose only content was another empty
  folder, and never listed the folder inside it either: a skeleton of empty
  folders left behind after moving files out (2015/01, 2015/02, …) did not
  appear at all. Such a folder is now listed as one row, and the folders
  inside it go with it when it is moved. It is still left off the list when
  anything inside it, at any depth, is a real file, a hidden folder such as
  `.git`, a folder with a junk name such as `.DS_Store`, or a folder that
  cannot be read. The move checks every level again before anything moves,
  and a move to another volume with Verify on now checks the copy at every
  level before the original is removed.
- An empty folder sitting next to a hidden folder (such as `.git`), a
  folder with a junk name, or a shortcut (symlink) was never listed. The
  app checked the folder holding them as a whole, rightly refused it, and
  never looked at the empty folder beside them on its own. That empty
  folder is now listed by itself; the folder holding it still is not.

## [1.1.11] - 2026-11-17

### Added
- Moving files out of a folder that Cloud Sync, Synology Drive, a Hybrid
  Share or ShareSync keeps in step with other places removes them from
  those places too: the cloud account, other computers, another NAS. The
  app now asks DSM which folders are synced before every move and, when a
  move would take files out of one (or move a folder holding one), names
  the folders and services and moves nothing unless you choose Move Anyway.
  A sync service it cannot check counts as "might be synced", so it asks
  then too.

### Fixed
- Files whose names a USB disk cannot store could not be moved onto it.
  exFAT, FAT and NTFS refuse characters such as `?` and `:`, and File
  Station quietly stores such a file under another name ("what?.bin"
  arrives as "what-.bin"). With verification on, the app looked for the
  old name, did not find it, discarded the copy and blamed the disk's
  permissions; with verification off, it recorded the moved copy under a
  name that did not exist, so a later scan could take that copy for an
  original. The app now reads back the name the file really landed with,
  verifies and records it under that name, and mentions permissions only
  when access really was refused.
- On a NAS with little memory the app answered slowly while a scan ran —
  a median of 3 seconds and up to 14 seconds per click on a 1 GB DS124 —
  because the scan's own reads pushed everything else out of the system's
  file cache, the app's program and DSM's own included. Each file the scan
  reads in full is now dropped from the cache once it has been hashed:
  answers stay at about a tenth of a second, and the scan itself is faster.
- A file with two names (hard links) but no other copy was listed as a
  duplicate group headed "1 copies" with 0 B reclaimable. Names that are
  all one file are no longer a duplicate group.
- Empty Files, Temporary Files and Empty Folders listed again the entries
  an earlier move had put away, whenever the destination was inside the
  scan scope. What a move landed is no longer offered again.
- The default scan scope (the first shared folders of the first volume)
  was never saved, so a shared folder created later joined it unseen the
  next time the app opened, and an interrupted scan could then never be
  resumed because its settings had "changed". The default is now saved the
  first time it is filled in.
- Choosing a move destination the package's user has no access to said
  "destination is not a folder". It now says to grant that user access
  under Control Panel → Shared Folder → Edit → Permissions.
- A scan interrupted by a package stop or restart left a half-written
  temporary copy of the hash cache in the package's data folder, one more
  for every interruption. They are cleared when the package starts.

## [1.1.10] - 2026-10-14

### Fixed
- Stopping the package in the middle of a move — or the NAS restarting for
  an update — made the app forget every file that move had already moved,
  whenever the file in progress took longer than a few seconds (a large
  file being verified, or copied to another volume or a USB disk). A file
  moved with "Move all files into same folder" then looked like an original
  at the next scan, and the last real original could follow it into the same
  folder. Each file is now recorded the moment it moves, and the place File
  Station is about to put a file is recorded before it is asked to, so the
  next start finishes the bookkeeping and shows what the cut-short move did:
  what moved, the file that was in progress and where to look for it, and
  what was never reached.

## [1.1.9] - 2026-10-14

### Fixed
- A move whose start File Station never confirmed — the reply lost on the
  way back, as DSM's web server sometimes drops one when busy — was treated
  as never begun once the original was still in place two minutes later.
  A move to another volume or a USB disk that takes longer than that keeps
  the original in place until the very end, so it was reported as failed
  while File Station went on to finish it. The file then arrived without
  being recorded as a copy this app moved, and a later scan could take it
  for an original and let the last original follow it into the same
  folder. The app now asks File Station's own task list whether the move is
  running and follows it to the end. If File Station cannot say, the move
  is reported as unsettled, and the place the file would land is treated as
  holding a copy this app moved, so the copy left behind stays protected.

- The record of which copies the app moved lived only inside the results
  file. Had that file ever become unreadable, the app would have started
  fresh and its next save would have overwritten it, silently forgetting
  which copies it had moved. The record now also has a small file of its
  own, with the previous version kept beside it; a file that cannot be read
  is set aside rather than overwritten; and if no readable copy survives,
  the app says so in a Move Records dialog that stays until you press OK.

### Changed
- Names that may be the only copy of something are no longer counted as
  junk: backups (`*.bak`, `*.old`, an editor's `name~` copy) and editor swap
  files (`*.swp`, `*.swo`). The Temporary Files tool no longer lists them,
  and a folder holding one is no longer reported as an empty folder.
  Results saved by an earlier version drop such rows when the package
  starts, and a move of one is refused.

## [1.1.8] - 2026-10-14

### Fixed
- A shared folder of this same NAS mounted into another one as a remote
  folder made every file in it look like its own duplicate. File Station
  refuses the NAS's own addresses for Mount Remote Folder, but accepts a
  name that resolves to one. Moving either path then took the other with
  it, so the copy meant to stay in place went too. The app now recognises
  such mounts: it skips them when scanning and lists them among the scan
  issues, refuses to move files out of or into them, and never counts a
  copy seen through one as the copy that stays. Remote folders on other
  servers are unaffected.

## [1.1.7] - 2026-10-13

### Fixed
- A verified duplicates move checked the copy it left behind only by its
  size and modified time. A copy that had changed since the scan with both
  standing — damage on a disk without checksums, or a program that restores
  the date — could be the one kept while the good copy moved away. With
  **Verify file contents after moving** ticked, the copy that stays is now
  read too and must still match the scan; if it does not, a copy that still
  matches stays in its place instead. Unverified moves are unchanged.

## [1.1.6] - 2026-10-12

### Fixed
- A verified move onto another volume, a USB disk or another shared folder
  could leave only a damaged copy. File Station moves across filesystems by
  copying and then deleting the original, and verification ran afterwards,
  so a copy damaged on the way was found only once the original was gone.
  The app now copies first, reads the copy back, and removes the original
  only when the copy matches; a damaged copy is discarded and the original
  is left untouched. The files inside a nearly empty folder are checked the
  same way. Moves within one volume, and unverified moves, are unchanged.
- Renaming or reorganising the folder Duplicate Finder had moved copies
  into made those copies look like originals again, so a later Keep Newest
  or move could send the real original into a second cleanup folder. Moved
  copies are now recognised by the file itself, wherever they go within
  their shared folder; a moved file put back where it came from is an
  original again.
- When the connection to a long move dropped, or the app was closed during
  one, its per-file report reached only the daemon log, so a warning such
  as "the copy does not match" could go unseen. The NAS now keeps the
  report of the latest move until the app has shown it: the app shows it
  when the move finishes, follows a move already running when it opens, and
  shows a report nobody has seen the next time it opens.

## [1.1.5] - 2026-10-12

### Fixed
- Empty Folders could list a folder that was not empty. A hidden subfolder
  named like a temporary file (".DS_Store", "._photos") was taken for junk,
  and File Station's own listing hides such names, so a folder holding one —
  with real files inside — was shown as empty and offered for moving. Any
  subfolder other than Synology's thumbnail cache now means the folder is
  not empty.
- A file whose name contains one of a small range of rare private-use
  characters could not be moved: the app read its name back as a different
  name and refused it as "not valid Unicode text". Such names now come back
  exactly as they are.
- A move could be abandoned while File Station was still carrying it out.
  If DSM's web server dropped a single reply — to the request starting the
  move, or to one of the progress checks during a long copy to another
  volume — the app reported the file as failed although it went on to
  arrive: never verified even with verification on, still listed in the
  results, and not remembered as a copy the app had moved, so a later
  Keep Newest could take it for an original. The app now keeps checking
  through up to two minutes of silence and follows the move to its end.

## [1.1.4] - 2026-10-12

### Fixed
- Empty Folders showed every folder's size as "Empty", even a folder that
  still held files. A folder counts as empty when everything left in it has
  a temporary-file name, and those names include *.bak and *.old, which are
  also common names for real backups. Such a folder now shows the total size
  of what it holds, and its tooltip names the files, so a folder of backups
  cannot pass as a bare one.
- Removing the app's own temporary and batch folders after a move could have
  deleted anything still inside them. They are now removed only when empty:
  DSM itself refuses to delete one that still holds a file, and the folder
  stays where you can see it.
- A copy Duplicate Finder had already moved could count as "the copy that
  stays". When the move destination is inside the scanned folders, the next
  scan pairs each moved copy with its original, and Keep Newest / Keep Oldest
  could keep the moved copy and tick the original — so every copy ended up
  in folders meant to be emptied. The app now remembers where it moves
  things (and recognises its older "Duplicates/volume1/…" folders); while an
  original exists, one original always stays in place, moved copies are
  never the one kept and are not ticked to move again, and their location
  says Duplicate Finder moved them there.

## [1.1.3] - 2026-10-11

### Fixed
- The footer read "0 B reclaimable" for almost every selection, whatever
  was ticked: a file that occupies its full size carries no separate on-disk
  figure, and the footer counted that missing figure as zero. It now adds up
  what the selected files actually hold.
- Inside a read-only reference folder, only Duplicate Files showed the
  padlock. Empty Folders, Empty Files and Temporary Files listed the same
  folder's contents with an ordinary checkbox, and moving them could only be
  refused. Those rows now show the padlock and cannot be selected, in every
  view.

## [1.1.2] - 2026-10-11

### Fixed
- A named pipe or a socket in the scan scope (a Docker container's socket, a
  backup of a Linux system) was listed as an Empty File, and moving it with
  Verify on hung the daemon for good: opening a pipe to read it never
  returns, so the move never finished and every later scan and move was
  refused until the package was restarted. Only regular files and folders are
  scanned now, and the content readers refuse anything else at once.
- Sparse files — virtual machine disks, preallocated downloads — were counted
  at their apparent size, so two 1 GB images that occupied nothing were
  reported as 1 GB reclaimable. Reclaimable space is now measured in bytes
  held on disk, per copy, and never promises more than removing all but the
  largest copy would free.
- A file whose name is not valid UTF-8 (a Latin-1 or Shift-JIS name from an
  old Windows or Linux machine) was listed but could never be moved: the
  name lost its bytes on the way to the app, every move was refused with
  "not part of the current scan results", two such files showed as the same
  row twice, and the bytes were lost again in the saved results. Names now
  travel byte for byte in both directions and in the state file, the app
  draws each undecodable byte as �, and such a row is marked unmovable with
  the reason — DSM's File Station cannot address the name — instead of
  failing the move with a message that sends the user in circles.
- A move onto another volume that could not hold the files failed partway,
  one file at a time; it is now refused before anything is created, with the
  free and needed amounts.
- The daemon had no handler for the stop signal, so a package stop, a DSM
  reboot or an upgrade killed it on the spot: a move batch in progress now
  finishes the file it is on, reports the rest as not attempted and saves what
  it moved before exiting. The HTTP server also gained header and idle
  timeouts.

### Added
- `test/audit.sh`, run by the release gate: the real daemon against named
  pipes and sockets, sparse files, names outside UTF-8, Stop, a full
  destination volume and SIGTERM.

## [1.1.1] - 2026-09-05

### Fixed
- The sidebar clipped the longer tool names ("Duplicate Files", "Temporary
  Files", "Conflicting Files") once the tool checkboxes were added beside
  them. Found on a DS916+; the rail is now wide enough for every name with
  its badge at full width, and the toolbar still fits at the window's
  minimum width.

## [1.1.0] - 2026-09-05

### Added
- The scan scope lives in the sidebar, and each tool has a checkbox: one
  Scan runs every ticked tool over a single walk of the scope, and each
  tool's results appear as its pass finishes. Conflicting Files can be
  scanned for on its own.
- Reference folders are one setting shared by every tool and view, owned by
  the daemon; a change takes effect at once, without a rescan.
- Hard links are recognised: rows that share their data with other names
  are labelled, and reclaimable space counts each file once.
- The summary bar links to a dialog listing every issue a scan recorded, not
  only the first one the toast quotes; a state save that failed is reported.
- Conflicting Files decodes JPEGs completely and verifies the checksum
  inside every compressed PDF stream, so Intact means a check covered the
  payload. A corpus test runs the validators over a directory of real files
  and fails on any conviction.
- A release gate, `test/check.sh`, that runs formatting, vet, staticcheck,
  the race-detector unit tests and the headless UI suite, and a GitHub
  Actions workflow that runs it on every push, pull request and release tag.
- This changelog, an architecture document and a development guide, with the
  README rewritten for users.
- Fuzz targets for every reader of untrusted bytes (EXIF, HEIF, QuickTime,
  the PNG/gzip/ZIP/JPEG/PDF/media validators, the byte comparison and the
  daemon's own on-disk files), a `test/fuzz.sh` runner and a weekly `Fuzz`
  workflow; positive tests for the metadata readers, which had none.
- A beta-testing guide and a structured bug-report issue template.

### Fixed
- The Location dropdown of the search menu rendered folder names unescaped,
  so a folder named with markup could have run script in the administrator's
  session.
- Keep-one's survivor check accepted another tool's newer record of a
  rewritten file as a surviving duplicate; it now compares each member with
  its own group row, and every move names the tool whose results it acts on.
- Duplicates results persisted by an older build without content fingerprints
  are dropped at load instead of being moved without the prefix re-read.
- A destination inside a reference folder is refused, and an empty folder is
  confirmed empty again just before it moves.
- File Station moves are no longer given up after twelve hours; a move's
  lost reply is settled by the destination entry's identity; a generic
  failure after a partial directory move is reported instead of splitting
  the folder across two names; an all-failed batch no longer leaves an empty
  tool folder behind.
- Conflicting Files no longer convicts a copy on history alone: a file
  rewritten by a tool that preserved its timestamp was labelled Corrupted
  with "nothing edited this file". Framing-only checks no longer earn
  Intact, a file being saved mid-scan is not convicted, an I/O error is
  retried before it counts, unreadable members of very large families and
  flagged members of oversized sets are no longer dropped from the report,
  and the validators can be stopped mid-file and have no size caps.
- Stop during the final created-date lookup is written into the scan's
  issues instead of storing a silently incomplete result; a failed state save
  keeps the interruption marker; the unreadable-location list keeps 20,000
  entries instead of fifty.
- The empty-folder confirmation reads the directory natively as well as
  through File Station, so a hidden directory rejects the candidate whatever
  the listing shows.
- Switching to an unscanned tool while a page was loading could leave the
  grid masked "Loading…".
- The gateway accepts exactly one SynoToken, confines it to a token's
  alphabet and requires the auth helper to exit cleanly; the start scripts
  re-check the process before a forced kill; the fuzz runner fails when a
  target listing fails.
- The packaging test compared the stamped filename against the literal
  version `1.0.0`, so the test suite could not pass after the 1.0.1 release.
  It now asks `build.sh` for the version.

### Changed
- The Go module is organized by concern: the format readers and validators
  moved to `internal/media` and the pinned directory handle to
  `internal/dirhandle`; the former `main.go` and `scan.go` are split into
  files named for what they hold; and the scan orchestrator, the move
  handler and the UI's window and search-menu builders read as sequences of
  named steps instead of one long function each. No behaviour change.
- Source comments describe the current behaviour and its reasons; they no
  longer refer to internal build numbers or to earlier versions. No
  user-visible behaviour changed. The only code changes are cosmetic: two
  ZIP signature literals written as escape sequences, and two dev-only helper
  files moved behind the `dev` build tag.

## [1.0.1] - 2026-09-04

### Fixed
- The hint shown when a location cannot be read names the account to grant
  shared-folder access to (`sc-duplicatefinder` on the SynoCommunity build)
  instead of assuming the hand-built package's user.

## [1.0.0] - 2026-09-04

First public release.

- Duplicate files by BLAKE3 content hash with optional name, modified-date and
  created-date criteria; one copy of every group is always kept.
- Conflicting files: same size and modified time, different content, with
  per-copy Corrupted / Intact / Undetermined verdicts and the evidence behind
  them. Report only.
- Empty folders (including junk-only folders), empty files and temporary
  files.
- Read-only reference folders.
- Moves executed by File Station with the user's own session, never
  overwriting, with folder structure preserved into a new tool-named folder
  or flat, and optional read-back verification of every moved file.
- CSV export.
- Streaming scans with bounded memory, paged results with server-side search
  and sorting, results that survive restarts, and resumable interrupted
  duplicates scans.
- Packages for x86_64, armv8 and armv7; a SynoCommunity (spksrc) recipe.
