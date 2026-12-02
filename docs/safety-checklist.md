# File-safety checklist

Every way Duplicate Finder could lose, damage or wrongly move a file, and
whether a test proves it can't.

**Finished means every line below is ✅.** A bug found later means this
list was missing a line: add the line, add its test, fix it. Don't start a
new open-ended hunt.

| Mark | Meaning |
|---|---|
| ✅ | Proven by an automated test that runs on every release |
| 🟡 | Partly proven: only part of it is tested, or it was checked once by hand on the NAS, or it's only tested in a simulation where the real thing needs the NAS |
| ❌ | The app has a protection, but nothing proves it works |
| ❓ | Nobody has decided yet what the app should do |

*First pass, 2026-10-14.* The ✅ marks come from matching test names and
test steps to each line. Before anything else, check that each listed test
really proves what its sentence says, and downgrade the ones that don't.
On 2026-11-17 an adversarial review checked the proofs of the lines its
three areas touched (moves, scanning, the front door); every one it found
short was fixed then. The other lines still need that check.

**One thing to know first:** the app never deletes your files. It moves
them into a folder you pick, and you decide later whether to delete that
folder. The one exception is a move between disks: the original is
deleted only once its copy is saved on the other disk, and with Verify on,
checked there too (section F).

---

## A. Deciding what counts as a duplicate

If two different files were wrongly called duplicates, moving "the spare"
would take away the only copy of something.

| # | The app must… | | Proof |
|---|---|---|---|
| A1 | Group two files only when every byte matches (a full fingerprint, never just size or name) | ✅ | `TestCandHashDiscriminates`, `TestWindowedScanMatchesWholeScan`. The fingerprint is 256-bit BLAKE3, so two different files matching by chance can be ignored.; `TestFilesDifferingOnlyPastThePrefixAreNotGrouped`: same size, differing only far past the first 64 KiB, not grouped |
| A2 | Read every file again on every scan, never trust a fingerprint from an earlier scan | ✅ | `TestRescanRereadsEverything`, `TestResumeMatchesExactRequestOnly` |
| A3 | Not count two names for one file (hard links) as two copies, and never list names that are all one file as a duplicate group | ✅ | `TestHardLinksCountAsOneCopy`, `TestHardLinksAloneAreNotDuplicates`, smoke hard-link labels; checked on the DS124, 2026-11-17; also when "Match by name" splits a group, or a move leaves only such names (`TestNamesOfOneFileAreNeverAGroupOnAPage`; both were listed until 2026-11-17) |
| A4 | Not count one file reached by two routes (overlapping scan folders, shortcuts) as two copies | ✅ | `TestDirResolverCanonicalizesAliases`, `TestRefineGroupsNeverAliases`; audit "overlapping and aliased scan folders": one file reached through a folder, a folder inside it and a shortcut is not its own duplicate |
| A5 | Not count a NAS folder mounted back into the same NAS as a second copy | ✅ | `TestFindSelfMounts`, audit "mounted into itself" |
| A6 | Not follow shortcuts (symlinks) out of the folders you chose | ✅ | `TestDirHandleSurvivesPathSwap`, `TestOpenRelRefusesSwappedSymlink`, smoke symlink refusals |
| A7 | Never scan the recycle bin (`#recycle`) or snapshots (`#snapshot`). Otherwise a copy in the bin could count as "the copy that stays" and vanish when the bin is emptied | ✅ | Audit "recycle bin and snapshots": copies inside both are never listed or paired, and choosing one directly — as a scan folder, a reference folder, or through a shortcut — is refused (it was accepted until 2026-11-17); `TestACopyInTheRecycleBinNeverStays`: a bin copy in results saved before that is never the copy that stays, and the walk re-checks each root once pinned |
| A8 | Never merge different files when matching by name or created date | ✅ | `TestRefineGroupsByName`, `TestCreatedMatchUnknownNeverGroups`; `TestFilesDifferingOnlyPastThePrefixAreNotGrouped`: same name and size, different content, matching by name, not merged |
| A9 | Compare everything even in huge collections of same-size files, and report rather than silently skip anything over a limit | ✅ | `TestSkewedKeyStillFindsDuplicatesPastTheCap`, `TestKeyCounterDegradesWithoutFalseNegatives`, `TestOversizedGroupIsCappedAndReported` |
| A10 | Keep file names that aren't valid text (old Windows or Mac names) exactly as stored, and never mix them up with a similar-looking neighbour | ✅ | `bytesafe` tests; audit "names outside UTF-8" (runs on Linux in CI) |
| A11 | Never treat pipes, sockets or devices as files (opening one can freeze the app) | ✅ | `TestScannableIsRegularFilesAndDirectories`, `TestOpenRefusesFIFOWithoutBlocking`, audit "special files" |
| A12 | Say which files it could not read while comparing, never just leave them (and the copies they would have matched) out of the results | ✅ | `TestDuplicateScanReportsFilesItCouldNotRead`, `TestSkewedKeyReportsFilesItCouldNotRead` (both fail without the fix), `TestUnreadableReportIsBounded`; smoke "an unreadable file is explained as left out, with no permissions advice". On the DS124 (test builds 1.1.14-9 and -10), a USB disk unplugged while a scan read it: before, the scan ended "completed" with no duplicates and no issues, where the disk held two pairs; now it lists each file it could not read, with the reason (input/output error), under the scan's issues |

## B. Always leaving one copy

| # | The app must… | | Proof |
|---|---|---|---|
| B1 | Hold one copy back when asked to move every copy in a group | ✅ | `TestKeepOneDrops`, smoke "whole duplicate group moves exactly one file" |
| B2 | Keep that rule across separate moves (the copy left by an earlier move is still protected) | ✅ | smoke "survivor of a drained group refused" |
| B3 | Keep that rule when copies are named through a different route | ✅ | `TestKeepOneDropsAlias`, smoke keep-one via alias |
| B4 | Never count a copy the app already moved as the copy that stays, even after its folder is renamed or the NAS restarts | ✅ | `TestKeepOneNeverLetsTheLastOriginalFollowItsMovedCopy`, `TestMovedCopyIsRecognisedByItsData`, audit "moved copies" (three sections) |
| B5 | With Verify on, re-read the copy that stays first, and refuse if it changed since the scan | ✅ | `TestKeepOneReadsTheCopyThatStays`, audit "a changed copy that would stay" |
| B6 | Count duplicates inside a folder being moved as moving too | ✅ | Audit "folders holding the last copy": two junk-only folders holding the same file never both leave — in one request, one after the other, or with a rescan between |
| B7 | Check which copies exist now, not when the scan ran (one deleted outside the app since doesn't count as staying) | ✅ | Audit "copies that went away after the scan": a copy deleted, or rewritten to another size, after the scan never counts as the copy that stays (verification off, so the existence check alone); `TestKeepOneDrops` for the decision itself |
| B8 | Never move anything out of a read-only reference folder, including through a shortcut, or by moving a folder that holds one | ✅ | `TestRefMatcherProtectsThroughAlias`, smoke reference refusals; audit "a reference folder inside a folder offered as empty": such a folder is not offered, and is refused when the reference was set after the scan (both happened until 2026-11-17) |
| B9 | Never move anything into a reference folder | ✅ | Audit "moves into a reference folder": refused into the folder, a folder inside it, and through a shortcut, in both layouts, with nothing created there |
| B10 | Warn you if the record of moved copies is lost or damaged, rather than quietly dropping the protection | ✅ | `TestLostRecordsWarnUntilAcknowledged`, `TestDamagedRecordsRecoveredFromResults`, audit "move records lost"; a folder record that cannot be read is listed as a scan issue naming its folder (`TestAnUnusableRecordIsReported`) |
| B11 | Keep the record of moved copies through an uninstall and reinstall | ✅ | Measured on the DS916+ (DSM 7.4), 2026-10-14: a throwaway package's data survived uninstall and reinstall. This is how DSM behaves, not app code, so one measurement is the proof. Re-measure after a major DSM upgrade |
| B12 | Behave safely when the record of moved copies is gone entirely (Package Center's Repair can reportedly erase it, or a move to a new NAS). The app can't tell that apart from a fresh install, so a copy it moved flat would look like an original again. Copies moved into a batch folder are still recognised by that folder | ✅ | Decided 2026-11-17: a flat move leaves a record in the folder the files landed in (`.duplicate-finder-moved`). `TestFlatMoveLeavesARecordInItsDestination`, `TestRecordedFilesAreRecognisedAndNothingElse`; audit "move records gone entirely": with the app's whole state deleted, the moved copy is still recognised and its original is refused, also after a restart. Checked on real DSM, 2026-11-17, on Btrfs (DS916+), ext4 and an exFAT USB disk (DS124): the record is written through File Station, survives a File Station copy of the folder, and identifies that copy on its own. A record speaks only for the folder it was written in: audit "a folder record copied beside the original" (copied there, it marked the original as moved until 2026-11-17, and with every copy marked, the last original could move). Since 2026-11-17 the record also lists the files inside a moved folder (audit "move records gone entirely" moves a folder), a big move writes several records, and what a scan recovers from them is saved at once (audit "protection recovered by a scan that is then stopped"). Since 2026-11-28 a scan started inside a moved folder reads the records above it, up to its shared folder (`TestARecordAboveTheScanRootIsRead`), and a record is split by its size on disk, so one full of long names is never too big to read back (`TestARecordIsSplitByItsEncodedSize`). Protects flat moves made from 1.1.12 on |

## C. Moving only what you chose

| # | The app must… | | Proof |
|---|---|---|---|
| C1 | Move only files a scan actually listed | ✅ | smoke "move of a file no scan surfaced is refused" |
| C2 | Refuse a file that changed since its scan, even if its size and date look the same | ✅ | `TestMoveIdentityCatchesSameSizeSameMtimeRewrite`, smoke "changed since its scan". With Verify on, the whole file is read again. With Verify off, the size, the date and the first 64 KiB are checked: decided 2026-11-17 that this is right, because the ⓘ beside Verify tells you that a file changed since the scan can go unnoticed with it off |
| C3 | Never move anything from the Conflicting Files list | ✅ | `TestMoveRefusesReadOnlyTool`, smoke read-only tool refusal |
| C4 | Move exactly what's ticked. Changing the ticks while the folder picker is open moves nothing | ✅ | smoke "swapping the selection while the chooser is open"; a move made from results another scan has since replaced moves nothing (`TestMoveFromReplacedResultsIsRefused`, smoke "a move says which scan its files were chosen from"; added 2026-11-17). Since 2026-11-28 also when the newer scan finishes while the move is checking its destination (`TestBeginMoveRefusesResultsReplacedAfterThePrecheck`), and when the app has heard of the newer scan but its rows on screen are still the older one's (smoke "the move names the scan its rows came from") |
| C5 | Never let Keep Newest or Keep Oldest tick a protected file or a copy the app already moved | ✅ | smoke "bulk select never selects protected rows", "Keep Newest never keeps or ticks a moved copy", "Keep Oldest never keeps or ticks a moved copy" |
| C6 | Refuse files File Station can't handle (`.DS_Store`, `._` files) and say why | ✅ | `TestFsCannotAddressMatchesMeasuredDSMBehaviour`, smoke "nomove" |
| C7 | Not move an "empty" folder that has gained a file since the scan, at any depth inside it | ✅ | `TestScanEmptyFoldersHardConfirm`, `TestTransitFolderThatGainedAFileIsKept`, `TestTransitNestedFolderThatGainedAFileIsKept`, audit "folders holding only empty folders"; `TestTransitRefusesAFolderThatGainedARealFileBeforeItsCopy`: with Verify on across disks, what is read for the copy is held to the same rule, so a file arriving after the check is not copied along (until 2026-11-17 it was) |
| C8 | Count a hidden folder (e.g. `.git`), a zero-byte file, or a folder named like junk as real content, at any depth inside a folder of empty folders | ✅ | `TestNativeJunkCheckRejectsJunkNamedDirectories`, `TestConfirmEmptyLooksInsideFolders`, `TestPassedOverIsContentMatchesTheConfirmation`, `TestJunkNamedFolderIsContentForItsParent`, `TestZeroByteFileIsNotJunk`, smoke "hiddenonly", audit "folders holding only empty folders" |
| C9 | Not call a folder empty just because it, or a folder inside it, couldn't be read, or held too much to read in full | ✅ | smoke "unreadable folder not reported as empty", `TestConfirmEmptyIsBoundedAndFailsClosed`; 2026-11-28: a listing too large to read in one reply (very long names) is asked for in smaller pages, and one entry too large on its own still fails closed — `TestFolderHoldsOnlyJunkShrinksAPageTooLargeToRead` |
| C10 | Never list backup files (`.bak` etc.) as junk, and refuse a temporary-file row that no longer looks like junk | ✅ | `TestBackupNamesAreNotJunk`, `TestMoveRefusesATempRowNoLongerJunk` |
| C11 | Let only NAS administrators move anything | ✅ | `test/gateway.sh` runs the real front door (`spk/ui/api.cgi`) against stand-ins for DSM's sign-in module and group lookup: no session, a non-administrator, a group merely named like administrators, a token that fails (never falling back to the cookie), a helper that fails after printing a name, and an empty, duplicated or smuggled token are all refused before the app is reached; `TestAuthMiddleware` for the daemon's own lock; the gateway hands the session on only to a listener owned by its own user (`TestTheSessionGoesOnlyToTheDaemonsOwnUser`; until 2026-11-17 to anything on the daemon's port) |
| C12 | Never run a scan and a move at once | ✅ | `TestScanRefusedWhileMoveActive`, `TestBeginMoveRefusesAScanThatStartedAfterThePrecheck` |
| C13 | Never run two moves at once | ✅ | Audit "a move cut short by a stop": while a move runs, the daemon refuses a second one at once and moves nothing; smoke for the window |
| C14 | Never let a file or folder name run as code in the administrator's DSM page — a script there could move or delete anything | ✅ | smoke "tooltips are TEXT": evidence, status and scope-list tooltips decode to text, never markup (the scope list's did not until 2026-11-17) |
| C15 | Never let a page on another site act with the administrator's DSM session, even with DSM's own cross-site protection turned off | ✅ | `TestStateChangesMustBeJSON`: the daemon accepts a request that changes anything only as JSON, which a browser will not send to another site without its consent (any content type was accepted until 2026-11-17) |

## D. Where files land

| # | The app must… | | Proof |
|---|---|---|---|
| D1 | Never overwrite a file already at the destination: a clashing name gets " (1)" | ✅ | `TestMoveViaFSCollisionStagesAndRenames`, `TestTransitNameClashLandsBesideTheExistingFile` |
| D2 | Refuse a destination outside the NAS's volumes (including through a shortcut) | ✅ | smoke "symlinked-out-of-volume dest rejected" |
| D3 | Refuse a destination inside the folder being moved | ✅ | `TestMoveRefusesADestinationInsideTheFolderBeingMoved`; audit "a folder moved into itself" (both layouts, nothing created) |
| D4 | Refuse moving a file into the folder it's already in | ✅ | smoke "plain move into the folder the file already sits in" |
| D5 | Give each batch its own folder, never mixing into an earlier batch's | ✅ | `TestAllocBatchFolder*`, smoke "second batch gets its own numbered folder" |
| D6 | When a name gets too long to add " (1)", leave the file in a clearly reported holding folder, never lose it | ✅ | Audit "a name too long for ' (1)'": a 255-byte name clashing at the destination ends in a holding folder the report names, verified intact, with the file already there untouched; `TestStagedMoveLostReplyParksInsteadOfDeleting` |
| D7 | Tell you where every file went, and keep that report until you've seen it, across a restart | ✅ | `TestMoveReportIsKeptUntilShownAndSurvivesARestart`, smoke kept report; a file put down under another name (" (1)", or the name a USB disk gives it) is named with where it is now (audit "a move under a new name is reported"; added 2026-11-17) |
| D8 | Refuse before starting if the destination doesn't have room | ✅ | audit "free space"; also a move between two shared folders of one Btrfs volume, which copies each file before removing it (`TestFreeSpaceIsCheckedForCopiesBetweenSubvolumes`; added 2026-11-17) |
| D9 | Put files on USB and external shares where you chose, even when the folder name differs from the share name | ✅ | `TestShareSpacePathUsesShareNamesNotDirectories`, smoke USB move |
| D10 | When the destination cannot store a file's name (FAT, exFAT and NTFS refuse characters such as `?`, `:` and `*`, and File Station silently swaps them for "-"), verify and record the copy under the name it really landed with, and never blame permissions for it | ✅ | `TestTransitFollowsANameTheDestinationChanged`, `TestUnverifiedMoveFollowsANameTheDestinationChanged`, `TestTransitFolderWithNamesTheDestinationChangesSaysSo`; the renaming measured on the DS124's exFAT USB disk, 2026-11-17 |

## E. Files arrive undamaged

| # | The app must… | | Proof |
|---|---|---|---|
| E1 | With Verify on, read the moved file back and compare it with the scan | ✅ | `TestMoveVerifyHappyPath`, `TestMoveVerifyCatchesTransitCorruption` and the other `TestMoveVerify*` tests |
| E2 | Between disks, delete the original only after its copy has been checked | ✅ | `TestTransitRemovesTheOriginalOnlyAfterTheCopyVerifies`; tested on the USB disk, 2026-10-11 |
| E3 | Leave the original untouched if the copy is damaged | ✅ | `TestTransitDamagedCopyLeavesTheOriginalUntouched`, smoke "damaged on its way to another volume" |
| E4 | Keep both if the original changes while being copied | ✅ | `TestTransitOriginalChangedAfterTheCopyIsKept`; `TestTransitKeepsANewerVersionWrittenInTheSameSecond` and its folder twin: a same-length rewrite within the same second, after the copy was verified, is caught by a nanosecond comparison (until 2026-11-17 the newer bytes were deleted) |
| E5 | Check moved folders file by file, at every depth | ✅ | `TestTransitFolderIsCheckedFileByFileThenRemoved`, `TestTransitDamagedFileInsideAFolderKeepsTheFolder`, `TestTransitFolderOfFoldersIsCheckedThenRemoved`, `TestTransitDamagedFileInANestedFolderKeepsTheFolder` |
| E6 | Refuse to move a file that has decayed since the scan | ✅ | `TestMoveVerifyRefusesDeepRotBeforeMoving`, `TestMoveVerifyRefusesUnreadableSource` |
| E7 | Never copy bytes for a move on the same disk (it's a rename) | ✅ | `TestVerifiedMoveOnOneFilesystemDoesNotCopy`; `TestTwoFoldersOnOneFilesystemDoNotCross` checks the real filesystem test, not a stub |
| E8 | Keep Verify on by default and never turn it off by itself | ✅ | smoke move dialog; the daemon too: a request that does not say verifies (`TestAMoveThatDoesNotSayVerifies`; until 2026-11-17 it did not) |
| E9 | Never change a scanned file: a scan only reads | ✅ | Audit "a scan only reads": every entry on both volumes fingerprinted before and after a scan with all five tools — type, permissions, size, modified time, inode change time, link count, inode and the whole content of every file |

## F. The app's own deletes

| # | The app must… | | Proof |
|---|---|---|---|
| F1 | Remove its own temporary folders only when they're empty (DSM refuses otherwise) | ✅ | `TestStagingCleanupNeverDeletesAFileLeftBehind`; DSM's refusal measured on the NAS for 1.1.4 |
| F2 | Use its one "delete folder and everything in it" only on a copy proven spare | ✅ | `TestTransit*` |
| F3 | If stopped between hiding an original and deleting it, say where the hidden original is | ✅ | Simulation (`TestTransit*` checks the `.dupfinder-del-` name). On the DS124 on 2026-11-29 (1.1.14 test build): the app was frozen and killed the instant an original took its hidden name, during a checked move to a USB disk. After the restart the hidden original and the copy were both whole, the report named where the copy is and said to look for a `.dupfinder-del-` name, and a scan offered neither. Since 2026-12-01 the app also finishes the job itself: the hidden name is written to its journal before the rename, and at the next move or scan the hidden original is deleted if it matches its copy byte for byte, and otherwise put back under its own name, with the report updated either way (`TestRetireRecordsTheHiddenNameBeforeRenaming`, `TestHiddenOriginalIsDeletedWhenItMatchesItsCopy`, `TestHiddenOriginalIsPutBackWhenItsCopyDoesNotMatch`, `TestHiddenFolderIsDeletedOnlyWhenEveryEntryMatches`). On the DS124 on 2026-12-01 (1.1.14 test build), the same freeze-and-kill repeated twice: with the copy untouched, the next scan deleted the hidden original and the report changed to moved (copy identical to the original's fingerprint); with one byte of the copy changed first, the next scan put the original back, identical, and the report said both copies exist. Since 2026-12-02 (Codex review of 1.1.14) that tidy-up also forces the copy onto its disk before deleting the original, re-checks that the original was not written to after the comparison, says "the only copy" rather than "both copies" when the copy has gone, compares a file named `@eaDir` like any other (only a folder of that name is DSM's cache), notes an original whose rename or delete lost File Station's answers, and keeps the journal when its list cannot be saved (`TestTidySavesTheCopyToDiskBeforeDeletingTheOriginal`, `TestTidyKeepsAnOriginalThatChangedAfterTheComparison`, `TestAFileNamedEaDirIsComparedLikeAnyOther`, `TestRetirementWithLostAnswersIsNotedForTidying`, `TestReplayNotesAnOriginalMarkedForChecking`, `TestJournalStaysWhenTheTidyListCannotBeSaved`) |
| F4 | Never overwrite an earlier report when exporting | ✅ | `TestExportViaFSCollisionRenames`, smoke "second export steps to a (1) name" |

## G. Interruptions

| # | The app must… | | Proof |
|---|---|---|---|
| G1 | When the package is stopped mid-move, keep the records and report what moved, what was in flight and what wasn't reached | ✅ | `TestReplay*`, audit "a move cut short by a stop"; checked on the NAS for 1.1.10; a file stopped on its last hop out of a hidden holding folder is reported at both places it can be (`TestReplayNamesTheHoldingFolderOfAFileCutShortOnItsLastHop`; added 2026-11-17) |
| G2 | Survive a power cut or crash mid-move with no warning: the same promise as G1, without the few seconds' grace | 🟡 | Each file's destination is written to disk before the file moves (`TestMoveRecordsWhereItWillLandBeforeFileStationMovesIt`, `TestJournalCutOffMidLineIsNotDamage`). On the DS124 on 2026-11-29 (1.1.14 test build), a crash (the app killed outright 20 s into a checked move of 30 files to a USB disk) lost nothing, and the report after the restart was exact. It left an empty hidden holding folder in the destination that nothing reported; since 2026-12-01 such a folder is journaled before it is made and removed at the next move or scan while empty (`TestLeftoverStagingFoldersAreRemovedOnlyWhenEmpty`, `TestStagingFolderIsJournaledBeforeItIsMade`; on the DS124 the app was killed the instant a holding folder appeared on the USB disk, and the next scan removed it). **A power cut LOST FILES**: the NAS was reset instantly 15 s into a checked move of 19 files to an exFAT USB disk, and 4 files were gone from both places while the report listed them as moved. The check reads the copy back from the NAS's memory, and the original's deletion reaches the NAS's own disk before the copy reaches the USB disk. Fixed for checked moves on 2026-11-30: the copy is now forced onto its disk (and the disk asked to confirm it) before the original is deleted, and if that can't be confirmed both copies are kept (`TestTransitSavesTheCopyToDiskBeforeRemovingTheOriginal`, `TestTransitKeepsTheOriginalWhenTheCopyCannotBeSaved`, `TestTransitFolderIsSavedToDiskBeforeItsOriginalGoes`). The same reset repeated on a 1.1.14 test build lost nothing: the 4 files reported moved were whole on the USB disk and the rest were still at the source, and the next scan offered only the originals. With Verify off, moves between disks used DSM's own move, which deletes the original before the copy is on the disk: the same reset during a 40-file move to the USB disk lost 4 files on 2026-11-30. Fixed the same day: Verify-off moves between disks now take the same copy, save, delete route, skipping only the read-back (`TestUnverifiedTransitCopiesSavesThenRemovesWithoutReadingBack`, `TestTransitKeepsBothWhenThePlacedCopyCannotBeSaved`). The same reset repeated on a 1.1.14 test build lost nothing: 4 files moved and whole on the USB disk, 36 still at the source, the file caught mid-move whole in the hidden holding folder with its original still in place, and the report after the restart said exactly that. Partly proven only because a real power cut can only be tested by hand on the NAS |
| G3 | Keep following a move when DSM's reply goes missing, never giving up on it or reporting a false failure | ✅ | `TestLostProgressReplyDoesNotAbandonARunningMove`, `TestLostStartReply*`; also when the move goes through a hidden holding folder because the name is taken: an answer lost with the original still in place is reported as "may still arrive", the holding folder is kept for it, and where it would land is recorded (`TestLostStartReplyOfAStagedMoveIsUnsettled`; until 2026-11-28 it said "nothing was moved" while File Station could still finish the move) |
| G4 | Lose nothing if a USB disk is unplugged mid-move | 🟡 | Safe by design (the original stays until its copy is checked). On the DS124 on 2026-11-29 (1.1.14 test build): the USB disk was cut off by the kernel 50 MB into a checked 300 MB move. The app answered that the copy couldn't be read back, nothing was moved and the original was untouched, which was true byte for byte. The report said the same, and the next scan offered the file again. Only an empty hidden holding folder was left on the disk once it came back. Repeated on 2026-12-01 (1.1.14 test build), the original was again untouched, but this time DSM stopped Duplicate Finder: unmounting a vanished disk kills every process holding something on it, and a move holds its destination folder open for the whole batch (a guard against the folder being swapped mid-move). The restart replayed the journal and the report said where to look. The holding folder came back damaged by the unplug: listed as empty, but the kernel refused to remove it ("Directory not empty") until the disk is checked, and DSM's delete answered success anyway. The app now believes a delete only once its target is gone, and keeps such a folder listed until the disk lets it go (`TestADeleteIsBelievedOnlyOnceItsTargetIsGone`; proven on the DS124 against that folder). Since 2026-12-02 a move holds no folder open: the destination and each source's folder are resolved and closed at once (`TestResolveLeavesNothingOpen`). On the DS124 (test builds 1.1.14-7 and -8) the same unplug twice stopped only File Station's own copy; Duplicate Finder kept running and answered that nothing was moved, and the original was identical. A holding folder whose own folder never came back with the disk is no longer kept on the tidy list for ever (`TestStagingFolderWhoseFolderNeverCameBackIsSettled`, proven on the DS124). A scan of the disk unplugged mid-read didn't stop the app either. Unchecked moves weren't tried. Since 2026-12-02 (Codex review of 1.1.14) a hidden original on a USB disk the move came FROM, unplugged before the next scan, stays on the tidy list until the disk is back instead of being dropped as already deleted (`TestHiddenOriginalOnAnUnpluggedDiskIsSettledWhenItComesBack`); a holding folder made at the top of a USB shared folder is kept listed too, the unplugged disk leaving an empty mount point above it (`TestStagingFolderUnderAnEmptyMountPointMayRemain`); and a copy that is discarded takes its holding folder with it only while that folder holds nothing else (`TestDiscardedCopyLeavesAStagingFolderHoldingAnythingElse`) |
| G5 | Lose nothing if the destination fills up mid-move (something else writing to it) | ✅ | `TestDestinationFillingUpMidMoveLosesNothing`; audit "the destination fills up mid-move": verified or not, with "no space left" or a bare failure code, the original stays byte for byte, stays listed, is never taken for a moved copy, and the report says where any incomplete copy is. Until 2026-11-17 an unverified move could report the file "parked" and drop it from the list while the original never left. Since 2026-11-17 a cut-short copy is removed only under the file's own name or the name a USB disk gives it (`TestOnlyTheFilesOwnCutShortCopyIsRemoved`), and a lost answer while looking into the staging folder does not report the file as parked (`TestALostLookIntoStagingDoesNotCallTheFileParked`). File Station's own behaviour when a disk fills is simulated, not measured |
| G6 | Set aside a damaged results file instead of overwriting it, keeping the move records | ✅ | `TestDamagedResultsSetAsideRecordsKept`, `TestDamagedJournalWarnsAndIsKept` |
| G7 | Resume a stopped scan only with identical settings, never reusing old fingerprints otherwise | ✅ | `TestResumeMatchesExactRequestOnly`, release-gate resume checks |
| G8 | Tell you when results couldn't be saved | ✅ | smoke "a failed save is announced"; a failed save is never hidden by another warning shown after it (smoke "a move report says everything, once"; added 2026-11-17); audit "a save that fails is announced": a real failed save, read back from the daemon's state |
| G9 | Keep the move records through a package upgrade | 🟡 | Checked by hand on the DS916+ at every release. On the DS124 on 2026-11-29: DSM's full upgrade sequence (same-version `synopkg install`) left the app's move history, its backup and the last move report byte-for-byte unchanged. The report still opened, and with the destination's own record hidden, the moved files were still recognised from the history alone (with the history wiped too, all were offered). No automated test |

## H. Hardware

| # | The app must… | | Proof |
|---|---|---|---|
| H1 | Pass all of the above on an Intel NAS | 🟡 | Installed and spot-checked on the DS916+ at every release; for 1.1.14 (2026-12-02, after its pool was rebuilt) a fresh install, then moves of every kind on Btrfs: duplicates flat with Verify on and kept-structure with Verify off, junk files and an empty folder, each copy identical afterwards and flagged as moved by the next scan. The automated tests run on the Mac and in CI, not on the NAS |
| H2 | …on a 64-bit ARM NAS (e.g. DS124) | 🟡 | The beta checklist walked on a DS124 (DSM 7.4.1), 2026-11-16 and 17: scans, verified moves, keep-one, reference folders, stops mid-scan and mid-move, hard links, an exFAT USB disk; the 1.1.12 changes (folder records, recycle-bin refusal, empty folders of folders) checked there by hand the same day, and the 1.1.13 fixes the same night. The automated tests run under emulation, not on the NAS |
| H3 | …on a 32-bit ARM NAS | 🟡 | Emulation only, and no hardware planned |
| H4 | …on both Btrfs and ext4 volumes | 🟡 | The DS916+'s main volume is Btrfs (copy-on-write shares); the DS124's is ext4, checked by hand there. USB disks checked by hand: ext4 on the DS916+, exFAT on the DS124 |

## I. Outside the app, but your files' fate

| # | Item | | Note |
|---|---|---|---|
| I1 | Moving a file out of a folder that Cloud Sync, Synology Drive, Hybrid Share or ShareSync keeps in step with other places removes it from those places too (the cloud account, other computers, another NAS). The app must ask before such a move, naming the folders and services, and move nothing unless you choose Move Anyway. A sync service it cannot check counts as "might be synced", so it asks then too | 🟡 | Decided 2026-10-14: warn. `TestSyncedFolders*`, `TestSyncHits*`, `TestDrive*`; smoke "a move out of a synced folder asks first", "Cancel moves nothing", "a service that did not answer still asks". Agreeing covers only the folders shown: one synced meanwhile is asked about (`TestSyncConsentCoversOnlyWhatWasShown`, smoke "a folder that became synced meanwhile is asked about"), and a move between two users' synced home folders is warned about (`TestSyncHitsSeesThroughTheTwoNamesOfAHome`); both added 2026-11-17. All of that runs against a simulated NAS. On the DS916+ only the shared-folder flags and an empty Cloud Sync list were seen. A real Cloud Sync task and Synology Drive have never been read from a real NAS |
| I2 | Suggest taking a snapshot before a large cleanup? | — | Decided 2026-10-14: no |

---

## Tally (2026-12-02)

| | Count |
|---|---|
| ✅ Proven | 68 |
| 🟡 Partly proven | 8 |
| ❌ Protected but unproven, or not yet protected | 0 |
| ❓ Undecided | 0 |
| Decided against | 1 (I2) |
| **Total** | **77** |
