# Architecture

Duplicate Finder is a Go daemon, a CGI gateway and an ExtJS 3.4 desktop app,
packaged for DSM 7. This document describes how the pieces fit together and
the rules that keep the move flow safe. The [README](../README.md) covers
what the app does from a user's point of view; the
[development guide](development.md) covers building and testing it.

## Components

```
DSM desktop app   spk/ui/DuplicateFinder.js  (shipped under a content-stamped name)
        │  fetch api.cgi/…                   same origin; DSM login required
        ▼
spk/ui/api.cgi    verifies the DSM session through authenticate.cgi,
                  requires an administrator, then execs
        ▼
bin/dupfinder -mode cgi     reverse-proxies the request, adding the daemon token, to
        ▼
bin/dupfinder -mode daemon  127.0.0.1:9807, started by start-stop-status as the package user
```

- **The app** (`spk/ui/DuplicateFinder.js`) is a `SYNO.SDS.AppWindow` built
  from DSM's own widget classes (`SYNO.ux.*`, `SYNO.SDS.ModalWindow`, the
  paging toolbar, the file chooser), so it inherits DSM's theme and behaves
  like File Station. It derives its API base from the URL of its own script
  tag, so the same file serves both package ids (`DuplicateFinder` for a
  hand-built package, `duplicatefinder` for the SynoCommunity build).
- **The gateway** (`spk/ui/api.cgi`) runs under DSM's web server for every
  request. It resolves the package id from its own path, validates the
  caller's DSM session with `authenticate.cgi`, requires membership of the
  administrators group, and execs the Go binary in CGI mode. A request that
  carries a SynoToken must validate it; an empty or invalid token never falls
  back to cookie-only authentication.
- **The CGI proxy** (`server/cgi.go`) forwards the request to the
  daemon over loopback, attaching the shared daemon token from
  `var/.authtoken` and the local DSM base URL the session is valid against.
- **The daemon** (`server/`, one Go module, no cgo; the format readers live in
  `internal/media` and the pinned directory handle in `internal/dirhandle`)
  serves `/api/*` on
  loopback only. Every request must carry the daemon token, so other local
  processes cannot drive it. Scans, moves, exports, cancels and changes to
  the reference folders additionally require the caller's DSM session,
  forwarded through the proxy; a raw call with the token alone can read state
  and results, nothing more. Request bodies are bounded in the daemon and in
  the proxy.

The daemon binds its port before it touches the token file, so a second
instance fails immediately and cannot rotate the token out from under the one
that is serving. Once bound and holding its token it writes
`var/dupfinder.ready`, and the start script waits for that file rather than
sleeping, so Package Center never reports a daemon that then died. The log
(`var/dupfinder.log`) rotates at 2 MB with one generation kept.

## Scanning

A scan names a set of tools and runs on one goroutine (`runScan` in
`server/scan.go`). The scope is walked once, and every requested tool consumes
that one walk — the empty-folder frames, the flat tools' bounded lists and the
content pass's spill log — so five tools cost one enumeration rather than
five. Each tool's result is published the moment its pass finishes: a scan
stopped part-way keeps what it had found, and the app shows results as they
land. The tree is never materialized in memory. The passes after the walk
report progress in the frame of a scan run alone, and `setBand` maps each
pass's frame into its share of the bar, so the bar climbs once from start to
finish instead of falling back at every pass boundary.

### The walk

Every scan root is opened as a pinned directory handle
(`server/internal/dirhandle`) and re-checked for containment from the handle's
canonical path, so a root swapped for a symlink after validation is refused
rather than followed. Enumeration goes through the handle; symlinks below a
root are skipped; Synology system directories (`@eaDir`, `#recycle`,
`#snapshot`) and hidden names are skipped. A scan root or reference folder
inside the recycle bin or a snapshot is refused outright, both when it is
chosen and when a stored scope is scanned again: their files disappear on
their own, so a copy there must never be the copy that stays, nor be
protected as a reference. Overlapping or aliased roots are
de-overlapped by canonical path first, so no file is visited twice under two
names. Content reads (hashing, EXIF) open files through the pinned root with
`O_NOFOLLOW` on every path component (`openrel.go` in that package), which works on
DSM's 3.10 kernels without `openat2`.

Only regular files and directories are entries at all: named pipes, sockets
and device nodes are skipped (`scannable` in `walk.go`), since they have no
content to compare and opening one to read it can block forever — a FIFO with
no writer never returns from `open(2)`. The content openers (`dirhandle.OpenRel`
and `dirhandle.OpenFile`) enforce the same rule on their own, opening with
`O_NONBLOCK`, checking the descriptor is a regular file, and clearing the
flag again before use, so a row that became a pipe after the scan is a read
error at move time rather than a move that never returns. Each entry's device
and inode are recorded as well, so hard links — several names for one file —
can be told from copies, and so is what the file occupies on disk (`physOf`:
`st_blocks`, never more than its size), which is what removing it would
actually free. Unreadable locations are
collected into the scan's error list, bounded at 20,000 entries (the figure
the flat tools' lists use) plus a line saying how many more there were; the
app lists every one. A file whose content cannot be read while the duplicates
scan compares it (`groupTop.noteUnreadable`) goes on the same list with its
reason, under the same bound: it cannot be grouped, and neither can the copy
it would have matched, so leaving it out in silence would read as "no
duplicates here". The app's explanation above the list fits what is on it:
the permissions grant for a refused location, "left out of the comparison"
for a failed read.

### Duplicates

1. **Walk.** Every file's record (root index, size, mtime, root-relative
   path) is appended to an unlinked spill file, and its candidate key (size
   plus any requested match criteria) is counted. The counter is exact up to
   about two million keys, then degrades to a fixed 64 MB table of saturating
   two-bit counters. The degraded form can only over-report a collision,
   which costs a needless hash; it can never hide one.
2. **Distil.** The spill is streamed again and the records whose key collided
   are written to a second, smaller spill. Nothing but one record is in memory
   at a time.
3. **Windows.** Candidates are hashed one partition of the key space at a time
   (about 100,000 candidates per window). Every file sharing a key shares a
   partition, so a group is never split across windows, and peak memory
   follows the window rather than the volume. Within a window, files are
   bucketed by a 64 KiB prefix hash and then by the full BLAKE3 hash.
4. **Skewed keys.** A key with more than 25,000 members (every macOS
   `.DS_Store` is 6148 bytes) cannot be partitioned. It is split by content
   instead, first by prefix hash and then by full hash, so every member is
   examined and nothing is truncated silently. Only when a bucket means
   "identical content" does a cap apply, and that cap is the per-group cap.
5. **Groups** accumulate in a bounded heap ordered by reclaimable space, so
   the per-row work a result needs (IDs, capture dates) is spent only on rows
   that survive the stored-results cap of 100,000 files. No single group may
   exceed that budget either. Anything dropped is counted into a truncation
   report the UI shows. Reclaimable space — in the ranking, the totals and
   the group header — is measured in physical copies: names sharing an inode
   count once, and such rows are labelled as hard links; and in bytes held on
   disk: a sparse or compressed copy frees only what it occupies (rows carry
   `alloc` when that is less than the size), and a group's figure is what
   removing every copy but the largest on disk would free, so it never
   promises more than a move can deliver. The daemon sends each page group's
   figure (`reclaim`) so the header and the toolbar total cannot disagree.

Created dates, when matching on them, are fetched from File Station per
window; a file File Station cannot answer for gets a per-path sentinel key and
never groups, and the scan says how many were excluded.

### The hash store, and detection over speed

`server/hashcache.go` keeps every scan's full-content hashes on disk
(`var/hashcache.bin`), but it never lets a scan skip a read: `lookup` answers
only for entries recorded under the current scan's generation, so a hash
served to the grouping was computed from bytes read during that scan. Earlier
generations are history. `record` compares each fresh hash against the stored
entry for the same path, size and mtime, and a difference is the bit-rot
evidence the conflicting-files pass uses. Rot anywhere in a file is therefore
caught by the next scan, at the price of re-reading every candidate every
time. `record` also hands back the content the displaced entry held, which
lets the conflicting-files pass compare a changed copy with its own former
self. The store is capped at 500,000 entries, trimmed oldest generation first
and, mid-scan, current-generation entries first so the history the rest of
the scan still needs survives.

The one sanctioned exception is an explicit **resume** of an interrupted
scan: the interruption marker records the generation the dead run was
recording under, and adopting it makes that run's own reads servable again.
A resume is honoured only while the marker stands and only for a request
identical to the interrupted one (tool, scope, reference folders, recursion,
match criteria). Everything else is a new scan and re-reads everything.

### Conflicting files

When Conflicting Files is requested, the content pass also distils a second
candidate set keyed on size and modified time alone, independent of the match
criteria, and runs `scanCorrupted` (`server/corrupt.go`) over it after the
duplicates result is complete. Members that disagree form a set. Each member
is then judged by a ladder in which only positive evidence convicts:

1. the read failed with an I/O error on two attempts (a read is retried once),
   so the stored bytes cannot be read back;
2. history — the content changed since an earlier scan while its size and
   modified time did not, confirmed by re-checking that both are still
   current on disk — is recorded as evidence, not as a verdict: tools that
   rewrite a file and put its timestamp back (exiftool -P, touch -r, rsync
   with times preserved) leave exactly that trace, so the rungs below decide
   what kind of change it was;
3. the file's own container: PNG chunk CRCs, gzip's CRC and every ZIP
   member's CRC convict a single copy and prove it when they pass; a JPEG is
   decoded completely, and a PDF's compressed streams are inflated so zlib
   checks each Adler-32 trailer — both cover the payload and so both prove;
   ISO base-media files are checked structurally, which catches truncation
   but proves nothing about the samples inside. A container verdict re-checks
   size and mtime first, so a file being saved while the scan reads it is not
   convicted;
4. the shape of a difference. A member whose content moved under a preserved
   timestamp is compared with the sibling that holds exactly its former
   content, so the difference between them is the change itself: a run of
   zeros or a one-or-two-bit flip convicts it and makes the sibling the
   original; a handful of bytes leaves the question open and a spread of them
   is an edit — both described, convicting nobody. When the set holds exactly
   two contents and nothing has been decided, the two are compared: a run of
   NULs on one side is an interrupted copy and that side is the damaged one; a
   flipped bit convicts the side whose content moved, or neither.

A copy whose own payload verified, in a set where another copy is positively
damaged, is marked intact. Everything else stays undetermined, with what was
seen written next to it. Every validator polls the scan's cancel channel and
none has a size cap; decompressed output is bounded so an archive bomb cannot
turn a verdict into an outage, and a JPEG beyond 50 megapixels is left
unproven rather than decoded into a small NAS's memory. Sets whose members
share a filename are listed first, and a set with more members than the cap
keeps the members carrying evidence ahead of the cut. The category is
read-only: the daemon refuses any move that names it. The validators are
fuzzed, and a corpus test runs them over a directory of real files and fails
on any conviction.

### Empty folders, empty files, temporary files

The empty-folder scan keeps one frame per open directory, so its memory
follows tree depth, not tree size. A folder is a candidate when it is the
topmost directory whose subtree holds no real file; junk names (the Temporary
Files list) do not count as content, a zero-byte file does, and a directory
the walk could not read makes it and every ancestor non-empty. Each
candidate is then confirmed through File Station's own listing, which sees
hidden entries the walk skipped, and then through the daemon's own reading of
the directory, so a hidden directory such as `.git` rejects the candidate
whatever the listing chose to show: `@eaDir` is accepted as junk, any other
directory rejects. A confirmation error is reported, never read as "not
empty". A folder is confirmed empty once more just before it is moved.

The two flat tools keep bounded top-K heaps ordered by path, capped at 20,000
rows.

## Results

Results live in daemon memory and are served in pages
(`server/results.go`): 100 whole groups per page for the grouped tools, 1000
rows for the flat ones, matching File Station's paging. Search, the
advanced-search options, match refinement and column sorting are all applied
by the daemon over the whole result set, so totals and order are correct even
though the client holds one page. A page also carries a row budget, so one
enormous group arrives trimmed and labelled with its true size.

File names are bytes to the filesystem and Unicode to JSON. The daemon keeps
every path as the bytes it read and converts only at its JSON boundaries
(`server/bytesafe.go`): each byte that is not part of valid UTF-8 travels as
a private-use character (U+10FF80–U+10FFFF) and comes back as the byte, in
every message in both directions — responses, request bodies, the state
file, the scan marker and File Station's replies. The app carries these
characters unchanged and draws each as � where it shows a name, so a
Latin-1 or Shift-JIS name is listed, searched, exported and told apart from
its neighbours like any other, and survives a restart, instead of arriving as
a name that no longer names the file. Such a row is marked unmovable at scan
time with the reason (`fsCannotAddressPath`): File Station cannot address
the name, and the honest answer is to say so rather than to fail the move
with "no such file".

Reference-folder protection is decided by the daemon per page, on canonical
paths, from its one reference list — the same list the move refuses with —
so the padlocks, the reclaimable totals and the refusals can never describe
different sets. The list is a setting shared by every tool and view: `POST
/api/refs` replaces it at once (refused while a scan runs, since the scan's
completion publishes the list it was started with), the change is persisted,
and it takes effect in every view immediately rather than at the next scan.

## Persistence

Finished scans are saved to `var/results.json.gz` together with the
reference folders, the keep-one survivors and the ID counter, so every
move-safety invariant survives a restart. Writes are atomic: a temporary
file, `fsync`, rename, then a directory sync. Results reach the disk before
the interruption marker is cleared, so a crash during the final save is still
reported as an interruption; a save that fails keeps the marker and is
published to the app, which tells the user the results on screen will not
survive a restart. A state file from a build that had tools this one lacks has
those results dropped, and a duplicates result whose rows carry no content
fingerprint (an older build's) is dropped too, so no row is ever moved
without the prefix re-read the move promises.

The move records — which copies the app moved, and which in-place copies of
dissolved groups must stay — cannot be rebuilt by scanning, so they are kept
three times: in `var/moves.json` (written first, on every save), in
`var/moves.json.prev` (the generation it replaced, and only ever one that
read back whole), and in the results file. At start the copies are merged,
each only ever adding protection. A file that cannot be read is renamed with
a `.damaged` suffix instead of being left for the next save to overwrite, and
a results file that cannot be read is set aside the same way. When no
readable copy carries the newest records, the app shows a Move Records
warning that persists across restarts until the user acknowledges it
(`POST /api/records/ack`).

Those saves happen when a move batch ends, and a daemon told to stop gives a
request in flight only a few seconds. So a batch also keeps `var/moves.journal`
(`server/journal.go`) as it goes: the request, each file as it starts, where
it is about to land — flushed to disk before File Station is asked, because
File Station finishes a move on its own after the daemon is gone — where it
was placed, and its outcome with the records it added. A batch that ends and
saves removes the journal. One found at start is replayed: its records are
merged, a file with no outcome counts as landed wherever it was headed (as for
a move whose answer was lost), the moved rows are pruned, and an interrupted
report says what moved, what was in flight and where to look for it, and what
was never reached. A file whose journal line cannot be written is not moved.

Two things a move cut short can leave behind are tidied up by the app itself
(`server/tidy.go`, listed in `var/tidy.json`): a hidden holding folder
(`.dupfinder-tmp-…`), journaled before it is made, and an original under its
hidden `.dupfinder-del-…` name, journaled with its copy's path before the
rename. Both are settled at the start of the next move or scan, the first
moment a DSM session is at hand and no move can run. An empty holding folder
is removed (recursive=false); one holding anything is left, since the report
names it. A hidden original is deleted only when it matches its copy byte for
byte (a folder: every entry), the copy has been forced onto its disk as
during a move (the file at its path may be a newer one, still in memory),
and the original still has the size and modified time it was compared with
(a program could have written to it meanwhile); anything else puts it back
under its own name — the report saying both copies exist, or that the
original is the only one when the copy has gone — and the latest report is
updated if it is still that move's. A delete is believed only once its
target is gone: DSM can answer that a delete succeeded when the disk refused
it (an exFAT disk unplugged mid-write), and the item stays listed until the
disk lets it go. An item File Station cannot find is settled only once it
lists the item's shared folder: File Station finds nothing on an unplugged
USB disk, and the disk brings its entries back when it returns — or comes
back without folders made moments before it was unplugged. An original whose
retirement lost File Station's answers (a rename or a delete whose outcome
could not be looked up) is listed too, and its journal entry marked, since
it may be under its hidden name whatever the result says. A list that cannot
be saved keeps the journal, whose replay at the next start lists it again.

`var/scan.interrupted` records a scan in flight: its tools, generation and
normalized request. Found at daemon start it means the scan died, and the app
offers **Resume** or **Start Over** at the next Scan click when the run
included Duplicate Files (the other tools read no content, so re-running them
is their resume). A resume must name the same tools, scope, reference folders,
recursion and match criteria. Any admitted scan clears the marker, and a
marker that cannot be removed is neutralized in place.

## Moves and exports

`handleMove` (`server/move.go`) is one long request under a move lock: it
decodes the request, builds the vetting sets once, then runs `moveOne` per
path. The checks run in this order, and every one of them compares
symlink-resolved paths so an alias cannot slip past a prefix test:

1. Every move names the tool whose results it acts on: the allowlist and the
   identities its files must still match are built from that tool's rows
   alone, so another tool's newer record of a rewritten file cannot stand in
   for them. The tool must not be read-only, and in preserve mode its folder
   name comes from the daemon's own table; the client's string is only ever a
   key.
2. No scan may be running (checked cheaply before the destination round trip
   and again, authoritatively, after the lock is taken).
3. The destination is opened, resolved from the opened folder and closed again
   at once (`dirhandle.Resolve`), then checked for containment in the
   volumes and mapped to File Station's share space through the session's
   share table, which is fetched from File Station and never derived by
   string surgery (external shares mount under a directory that differs from
   their name). A destination inside a reference folder is refused: nothing
   leaves a reference folder and nothing is moved into one.
   Nothing after this acts through an open folder — every step goes through
   File Station by the resolved path — so none is held open during the
   batch: DSM's unmount of a USB disk that is unplugged stops every process
   holding something open on it, and a held destination once stopped the
   daemon that way. Each source's folder is resolved the same way.
   Before anything is created, DSM is asked which folders a sync service
   keeps in step elsewhere (Hybrid Share and ShareSync flags on the shared
   folders, Cloud Sync's tasks, Synology Drive's team folders). Those
   folders are located on the volumes through the share table and compared
   with the files' canonical paths. A request that would take files out of
   one, or move a folder holding one, is answered 409 with the folders
   under `synced` and moves nothing; the app asks the user and repeats the
   request with `syncOK`. A service that is installed but cannot be read is
   reported the same way, since none of the files can be ruled out.
4. Every requested path must be in the allowlist built from every stored
   result, and the identity File Station reports for it now (type, size,
   modified time as an epoch value) must match what some scan recorded. For
   duplicates the 64 KiB prefix is re-read and compared too, and with
   verification on the full hash must equal the scan's.
5. Keep-one: for every duplicate group the request touches, File Station is
   asked which members still exist as their own group row recorded them; if
   the request would take the last existing copy, one is held back. With
   verification on, a copy that stays counts only once it has been read and
   still hashes to the group's content (`moveVet.checkStaying`); otherwise a
   requested copy that still does is held back in its place. A
   directory move counts the group members beneath it as requested.
   Survivors of dissolved groups stay protected until the next duplicates
   scan. Reference-folder files are refused. While a group still has an
   original on disk, a copy Duplicate Finder itself moved never counts as the
   copy that stays (`server/moveout.go`): every move records where it landed
   and each landed file's data (shared folder, inode, size, modified time),
   so a copy stays recognised after the user renames or reorganises the
   folder it was moved into, and is an original again once put back where it
   came from. Because that record lives in the package's data folder, which
   Package Center's Repair can erase and a move to a new NAS leaves behind, a
   flat move also leaves a record in the folder the files landed in
   (`server/movedmark.go`): a hidden `.duplicate-finder-moved` folder holding
   one small JSON file per move — written through File Station Upload under a
   fresh name, so nothing is ever overwritten — that lists each landed file's
   name, size and modified time. A scan reads these as it enters each folder,
   before the folder's files, and a file a record lists with that size and
   time joins the app's own record. A preserve-mode move needs none: its
   batch folder's layout identifies it. A path inside a network mount whose server is this NAS
   (`server/selfmount.go`, from `/proc/mounts` and the mount's `addr=`) is
   never a copy that stays, never moves, and is never a destination; scans
   skip such mounts and list them as issues.
6. Names File Station cannot address (`.DS_Store` exactly, and any `._`
   AppleDouble name) are refused with a plain explanation rather than handed
   to File Station, which would report "no such file".
7. An empty-folder row is confirmed empty once more, through File Station and
   natively, just before it moves: its identity check sees only the folder's
   type and modified time, and content that arrived since the scan must not
   ride along into the cleanup folder.

Execution is File Station's (`server/fsapi.go`): `CopyMove` with
`remove_src`, polled to completion with no deadline (a task DSM never finishes
holds the request until the package is restarted, and the log says so every
hour), always without the `overwrite` parameter. A name collision fails into a
staging flow: the file is moved into a fresh `.dupfinder-tmp-*` folder inside
the destination, renamed to the first free ` (n)` name per File Station's own
view, and moved into place. A lost reply is not a failure: the daemon asks
where the file actually is, and calls the move complete only when the entry at
the destination carries the source's type, size and modified time. A generic
File Station failure code goes through the staging retry only when the name is
really taken at the destination; a directory found at both ends is reported as
a partial move rather than staged, which would split it across two names. A
move that ends with the file parked in the staging folder reports the full
path, and with verification on the parked copy is verified there. Failures
that happen after the source is gone still prune the row, so it can never
linger as a phantom survivor. A refused move whose source file is still in
place as the scan recorded it is never reported as parked: what reached the
staging folder is then a copy, and one smaller than the file — cut short,
most often by the destination filling up — is deleted (a single
`recursive=false` delete of that file, then the empty folder); anything else
is left and reported by path. When the destination name was free as the
move began and is taken once File Station refuses it, the report says an
incomplete copy may be there; that file is not deleted, since another writer
may have taken the name.

A move that leaves one filesystem for another — another volume, a USB disk,
a remote folder mounted in a share, or another shared folder on Btrfs, where
each is its own subvolume (`server/transit.go`) — does not use `remove_src`.
File Station's move there is copy-then-delete: a check run afterwards could
only report damage once the original was gone, and the original is deleted
while the copy may still be only in the NAS's memory, so a power cut loses
both (measured on a DS124 with an exFAT USB disk). Instead the entry is
copied into a staging folder at the destination; with Verify on, the copy is
read back and must reproduce the content that left (a file's hash; a
junk-only folder's every entry). The copy is then forced onto its disk
(`server/settle.go`: a flush of the whole destination filesystem, since on
FAT-family disks a file's folder entry is separate from its data, then a
sync of the copy itself so a failed write is reported), put in place, the
rename forced out too, and only then is the original retired: renamed to a
hidden name beside itself — one atomic step that takes it out of reach of
anything still writing to its path — re-checked against what was recorded,
and deleted. A copy that does not match, or cannot be confirmed as saved, is
discarded with its holding folder — only while that folder holds nothing
but the copy, since anything else in it may exist nowhere else — and the
original is untouched; an original that changed meanwhile
is put back under its own name and both copies are reported. Flushing needs
the copy opened, so the package user needs read access to the destination
share whether or not Verify is on. The one recursive delete in the package
belongs to this flow and only ever removes a staging folder whose original
is confirmed in place, or a retired original folder that has just been
compared entry by entry with its copy. A move within one filesystem stays a
single File Station move: it is a rename, and no byte of it travels.

In preserve mode the batch's tool folder is allocated lazily, once per
request, after the first file has cleared every check, so an all-refused
request creates nothing, and a batch whose every file then fails has its
folder removed again once File Station lists it as empty. One case can still
leave an empty folder behind, visible and harmless: a folder-creation reply
lost in transit, since the daemon cannot prove it created the folder it would
be deleting.

Progress is published under the daemon's ordinary state lock, never the move
lock, so `/api/state` stays answerable during a long move; the app polls it
every 700 ms. A second overlapping move is refused with 409 rather than
queued, and scans are refused while a move runs.

Exports upload the CSV through File Station's `Upload` without `overwrite`, so
an existing report gets a numbered sibling. Cells whose first meaningful
character is a formula marker are prefixed with an apostrophe.

## What is asked of File Station, and what stays native

Everything File Station can answer is asked of File Station: collision
probing and ` (n)` naming, creation of the tool folder and the mirrored
origin chain, the move precheck's file info, keep-one survivor existence,
scan-root and destination validation, the empty-folder confirmation, creation
times and the volume overview. Kept native deliberately: content hashing (no
API exists), scan enumeration (`Search` reports no per-path errors and no
symlink indicator, so it would break the empty-folder gate and fabricate
duplicate pairs), hard-link identity and the record of moved copies (device and inode, which
no API reports), on-disk size (`st_blocks`, likewise unreported, and what a sparse
file frees), the file-type check that keeps pipes, sockets and devices out
of the scan and out of the content readers (a listing reports none of it,
and the open that would find out is the one that hangs), the second reading
of a candidate empty folder (so the gate does
not depend on what the listing chooses to show), whether a move crosses
filesystems (the device number, which no API reports) and the reading of a
moved folder's entries for verification (the same native view the empty-folder
gate uses, so `.DS_Store` and its kind are checked too), EXIF capture dates, the
canonical-path containment checks (a security boundary must describe the
filesystem the daemon actually walks) and volume-root discovery (the
`/volume*`, `/volumeUSB*` and `/volumeSATA*` globs that define those walls).

## Security model

- Administrators only, enforced in `api.cgi` by GID and declared in
  `ui/config` (`allUsers: false`), because the package user's permissions are
  shared by everyone who can open the app.
- The daemon listens on loopback and requires the shared token on every
  request; the token is created atomically with no-replace semantics and is
  readable only by the package user.
- Every mutation requires the caller's DSM session and is executed by File
  Station with that session's permissions.
- Paths are vetted on pinned, symlink-resolved objects; content is read
  through pinned roots with `O_NOFOLLOW`.
- Untrusted text is escaped everywhere it reaches HTML, including tooltip
  attributes, which Ext decodes and renders as markup (hence the double
  encoding in `qtipText`); CSV cells are neutralized against formula
  injection.
- Parsers of untrusted file content (HEIF, QuickTime, EXIF, ZIP, PNG, gzip,
  JPEG, all in `server/internal/media`) bound every allocation and loop,
  express bounds as subtractions so they cannot overflow on the 32-bit ARM
  build, and are fuzzed.

## Packaging

`build.sh` cross-compiles the daemon for linux/amd64, arm64 and arm (GOARM=7),
generates the icons with `tools/make_icons.py`, and assembles one `.spk` per
architecture family with a single `bin/dupfinder` each.

The UI script ships under a **content-stamped filename**,
`DuplicateFinder-<version with dashes>-<first 8 hex of md5>.js`, with the
single top-level key of `ui/config` regenerated to match. DSM serves package
UI files with no `Cache-Control` under a URL that does not change on upgrade,
so browsers keep running a previous build's script otherwise. The stamp is the
content hash rather than the version, so the URL changes if and only if the
script changes. No unversioned copy is shipped as a fallback, because it would
anchor a URL that never changes again, and no `postupgrade` sweep is needed
because DSM replaces `target/ui` wholesale on upgrade.

No `style.css` is shipped: DSM would inject it into the whole desktop page.
The app injects its own window-scoped stylesheet at runtime instead, and
deliberately restyles nothing DSM's own theme already paints.

`spksrc/` holds the SynoCommunity recipe, which reproduces the stamp with
`md5sum` and `jq` and ships the same start script; see
[spksrc/README.md](../spksrc/README.md).
