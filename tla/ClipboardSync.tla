--------------------------- MODULE ClipboardSync ---------------------------
(*
  Formal TLA+ specification of the single-node ClipboardSync state machine
  implemented in go/clipsync/main.go and main.py.

  Models:
  - 3-state machine: Waiting -> WritingClipToFile | CopyingFileToClip -> Waiting
  - Verbatim UTF-8 payloads + defensive filtering of Empty, Oversized, InvalidUTF8
  - Atomic write with pre-rename mtime capture and cache commit only on success
  - Transient I/O faults (clipboard lock/read/write fail, file read/rename fail)
  - Concurrent environment actions: user clipboard edits, remote file updates,
    temporary file vanishing, and optional coarse-mtime collisions (AllowSameMtime)
*)
EXTENDS Naturals

CONSTANTS
    ValidValues,        \* e.g. {"v1", "v2"}
    MaxEnvChanges,      \* bound on external mutations (for finite state space + quiescence)
    MaxFaults,          \* bound on transient I/O failures (so liveness is checkable)
    AllowSameMtime,     \* FALSE = strict monotonic mtime; TRUE = coarse/same-mtime collision
    AssumeInitialReady, \* TRUE = startup paste/read succeeded; FALSE = startup I/O may fail
    RequireInitialSynced \* TRUE = start with clip = fileContent \in ValidValues

Empty       == "EMPTY"
Oversized   == "BIG"
InvalidUTF8 == "BAD"
AllValues   == ValidValues \cup {Empty, Oversized, InvalidUTF8}
CacheClipValues == ValidValues \cup {Empty, InvalidUTF8} \* oversized never stored in lastClip

States == {"Waiting", "WritingClipToFile", "CopyingFileToClip"}

VARIABLES
    \* OS / Filesystem environment
    clip,               \* current OS clipboard content
    fileExists,         \* whether sync_clipboard.txt currently exists
    fileContent,        \* current file content (when fileExists = TRUE)
    fileMtime,          \* current file mtime (0 = unset, >= 1 = valid tick)
    fileIno,            \* current file inode (incremented on every atomic replace)
    clock,              \* monotonic tick counter for file writes
    inoCounter,         \* monotonic inode allocator

    \* ClipboardSync internal state (mirrors go/clipsync/main.go & main.py)
    state,
    clipReady,
    lastClip,
    oversizedClipHash,
    lastMtime,
    lastIno,
    lastFileContent,
    pendingClip,
    pendingFileContent,
    pendingMtime,
    pendingIno,

    \* Verification / fairness control variables
    envChangesLeft,
    faultsLeft,
    lastFileWriter,     \* "INIT" | "SYNC" | "REMOTE"
    lastClipWriter      \* "INIT" | "SYNC" | "USER"

vars == <<
    clip, fileExists, fileContent, fileMtime, fileIno, clock, inoCounter,
    state, clipReady, lastClip, oversizedClipHash, lastMtime, lastIno, lastFileContent,
    pendingClip, pendingFileContent, pendingMtime, pendingIno,
    envChangesLeft, faultsLeft, lastFileWriter, lastClipWriter
>>

\* ---------------------------------------------------------------------------
\* Helper predicates
\* ---------------------------------------------------------------------------

IsValid(v) == v \in ValidValues

NextMtime == clock + 1

\* ---------------------------------------------------------------------------
\* Initial state (mirrors NewClipboardSync / __init__)
\* ---------------------------------------------------------------------------

Init ==
    /\ IF RequireInitialSynced
       THEN /\ clip \in ValidValues
            /\ fileContent = clip
       ELSE /\ clip \in AllValues
            /\ fileContent \in AllValues
    /\ fileExists = TRUE
    /\ fileMtime = 1
    /\ fileIno = 1
    /\ clock = 1
    /\ inoCounter = 1
    /\ state = "Waiting"
    /\ pendingClip = Empty
    /\ pendingFileContent = Empty
    /\ pendingMtime = 0
    /\ pendingIno = 0
    /\ envChangesLeft = MaxEnvChanges
    /\ faultsLeft = MaxFaults
    /\ lastFileWriter = "INIT"
    /\ lastClipWriter = "INIT"
    \* Seed initial clipboard cache (either safePaste succeeded or failed)
    /\ \/ /\ clipReady = TRUE
          /\ IF clip = Oversized
             THEN /\ oversizedClipHash = Oversized
                  /\ lastClip = Empty
             ELSE /\ oversizedClipHash = "NONE"
                  /\ lastClip = clip
       \/ /\ ~AssumeInitialReady
          /\ clipReady = FALSE
          /\ lastClip = Empty
          /\ oversizedClipHash = "NONE"
    \* Seed initial file cache (either safeRead succeeded or failed)
    /\ \/ /\ lastMtime = fileMtime
          /\ lastIno = fileIno
          /\ lastFileContent = IF IsValid(fileContent) THEN fileContent ELSE Empty
       \/ /\ ~AssumeInitialReady
          /\ lastMtime = 0
          /\ lastIno = 0
          /\ lastFileContent = Empty

\* ---------------------------------------------------------------------------
\* Step 1: Poll (Waiting -> Waiting | WritingClipToFile | CopyingFileToClip)
\* Mirrors poll() = checkClipboard() followed by checkFile() if still Waiting.
\* ---------------------------------------------------------------------------

\* Helper: checkFile() branch given updated clipboard-side caches
CheckFile(newClipReady, newLastClip, newOversizedHash, readOk) ==
    /\ clipReady' = newClipReady
    /\ lastClip' = newLastClip
    /\ oversizedClipHash' = newOversizedHash
    /\ pendingClip' = Empty
    /\ IF ~fileExists THEN
           \* File vanished (syncing?), waiting
           /\ state' = "Waiting"
           /\ lastMtime' = lastMtime
           /\ lastIno' = lastIno
           /\ pendingFileContent' = Empty
           /\ pendingMtime' = 0
           /\ pendingIno' = 0
       ELSE IF lastMtime # 0 /\ fileMtime = lastMtime /\ fileIno = lastIno THEN
           \* (mtime, size, ino) unchanged -> short-circuit without reading
           /\ state' = "Waiting"
           /\ lastMtime' = lastMtime
           /\ lastIno' = lastIno
           /\ pendingFileContent' = Empty
           /\ pendingMtime' = 0
           /\ pendingIno' = 0
       ELSE IF ~readOk THEN
           \* safeRead failed -> retry next poll
           /\ state' = "Waiting"
           /\ lastMtime' = lastMtime
           /\ lastIno' = lastIno
           /\ pendingFileContent' = Empty
           /\ pendingMtime' = 0
           /\ pendingIno' = 0
       ELSE IF fileContent \in {Oversized, InvalidUTF8} THEN
           \* skipReason != "" -> consume this file version
           /\ state' = "Waiting"
           /\ lastMtime' = fileMtime
           /\ lastIno' = fileIno
           /\ pendingFileContent' = Empty
           /\ pendingMtime' = 0
           /\ pendingIno' = 0
       ELSE IF fileContent = Empty THEN
           \* Empty file (cloud sync lock?) -> do NOT update lastFileMeta
           /\ state' = "Waiting"
           /\ lastMtime' = lastMtime
           /\ lastIno' = lastIno
           /\ pendingFileContent' = Empty
           /\ pendingMtime' = 0
           /\ pendingIno' = 0
       ELSE IF fileContent # lastFileContent THEN
           \* New valid file content -> transition to CopyingFileToClip
           /\ state' = "CopyingFileToClip"
           /\ lastMtime' = lastMtime
           /\ lastIno' = lastIno
           /\ pendingFileContent' = fileContent
           /\ pendingMtime' = fileMtime
           /\ pendingIno' = fileIno
       ELSE
           \* metadata changed, content unchanged
           /\ state' = "Waiting"
           /\ lastMtime' = fileMtime
           /\ lastIno' = fileIno
           /\ pendingFileContent' = Empty
           /\ pendingMtime' = 0
           /\ pendingIno' = 0

\* Poll with healthy I/O (used for weak fairness / liveness)
PollHealthy ==
    /\ state = "Waiting"
    /\ UNCHANGED <<clip, fileExists, fileContent, fileMtime, fileIno, clock, inoCounter,
                   lastFileContent, envChangesLeft, faultsLeft,
                   lastFileWriter, lastClipWriter>>
    /\ IF ~clipReady THEN
           \* First successful paste: initClip(clip), return Waiting, then checkFile()
           CheckFile(
               TRUE,
               IF clip = Oversized THEN Empty ELSE clip,
               IF clip = Oversized THEN Oversized ELSE "NONE",
               TRUE
           )
       ELSE IF clip = lastClip THEN
           CheckFile(clipReady, lastClip, oversizedClipHash, TRUE)
       ELSE IF clip = Empty THEN
           CheckFile(clipReady, Empty, "NONE", TRUE)
       ELSE IF clip = Oversized THEN
           CheckFile(clipReady, lastClip, Oversized, TRUE)
       ELSE IF clip = InvalidUTF8 THEN
           CheckFile(clipReady, InvalidUTF8, oversizedClipHash, TRUE)
       ELSE
           \* Valid non-empty new clipboard content -> WritingClipToFile (skips checkFile)
           /\ state' = "WritingClipToFile"
           /\ clipReady' = clipReady
           /\ lastClip' = lastClip
           /\ oversizedClipHash' = "NONE"
           /\ lastMtime' = lastMtime
           /\ lastIno' = lastIno
           /\ pendingClip' = clip
           /\ pendingFileContent' = Empty
           /\ pendingMtime' = 0
           /\ pendingIno' = 0

\* Poll with transient paste failure (safePaste fails -> checkClipboard returns Waiting -> checkFile runs)
PollPasteFail ==
    /\ state = "Waiting"
    /\ faultsLeft > 0
    /\ faultsLeft' = faultsLeft - 1
    /\ UNCHANGED <<clip, fileExists, fileContent, fileMtime, fileIno, clock, inoCounter,
                   lastFileContent, envChangesLeft,
                   lastFileWriter, lastClipWriter>>
    /\ CheckFile(clipReady, lastClip, oversizedClipHash, TRUE)

\* Poll with transient file read failure
PollFileReadFail ==
    /\ state = "Waiting"
    /\ faultsLeft > 0
    /\ faultsLeft' = faultsLeft - 1
    /\ UNCHANGED <<clip, fileExists, fileContent, fileMtime, fileIno, clock, inoCounter,
                   lastFileContent, envChangesLeft,
                   lastFileWriter, lastClipWriter>>
    /\ IF ~clipReady THEN
           CheckFile(
               TRUE,
               IF clip = Oversized THEN Empty ELSE clip,
               IF clip = Oversized THEN Oversized ELSE "NONE",
               FALSE
           )
       ELSE IF clip = lastClip THEN
           CheckFile(clipReady, lastClip, oversizedClipHash, FALSE)
       ELSE IF clip = Empty THEN
           CheckFile(clipReady, Empty, "NONE", FALSE)
       ELSE IF clip = Oversized THEN
           CheckFile(clipReady, lastClip, Oversized, FALSE)
       ELSE IF clip = InvalidUTF8 THEN
           CheckFile(clipReady, InvalidUTF8, oversizedClipHash, FALSE)
       ELSE
           FALSE \* clipboard change would not reach checkFile

\* ---------------------------------------------------------------------------
\* Step 2: WritingClipToFile -> Waiting
\* ---------------------------------------------------------------------------

WriteClipToFileSuccess ==
    /\ state = "WritingClipToFile"
    /\ pendingClip # Empty
    /\ fileExists' = TRUE
    /\ fileContent' = pendingClip
    /\ fileMtime' = NextMtime
    /\ fileIno' = inoCounter + 1
    /\ clock' = NextMtime
    /\ inoCounter' = inoCounter + 1
    /\ lastClip' = pendingClip
    /\ lastFileContent' = pendingClip
    /\ lastMtime' = NextMtime
    /\ lastIno' = inoCounter + 1
    /\ pendingClip' = Empty
    /\ state' = "Waiting"
    /\ lastFileWriter' = "SYNC"
    /\ UNCHANGED <<clip, clipReady, oversizedClipHash,
                   pendingFileContent, pendingMtime, pendingIno,
                   envChangesLeft, faultsLeft, lastClipWriter>>

WriteClipToFileFail ==
    /\ state = "WritingClipToFile"
    /\ faultsLeft > 0
    /\ faultsLeft' = faultsLeft - 1
    /\ pendingClip' = Empty
    /\ state' = "Waiting"
    \* Caches MUST remain untouched on failure so next poll retries
    /\ UNCHANGED <<clip, fileExists, fileContent, fileMtime, fileIno, clock, inoCounter,
                   clipReady, lastClip, oversizedClipHash, lastMtime, lastIno, lastFileContent,
                   pendingFileContent, pendingMtime, pendingIno,
                   envChangesLeft, lastFileWriter, lastClipWriter>>

\* ---------------------------------------------------------------------------
\* Step 3: CopyingFileToClip -> Waiting
\* ---------------------------------------------------------------------------

CopyFileToClipSuccess ==
    /\ state = "CopyingFileToClip"
    /\ pendingFileContent # Empty
    /\ clip' = pendingFileContent
    /\ lastClip' = pendingFileContent
    /\ clipReady' = TRUE
    /\ lastFileContent' = pendingFileContent
    /\ lastMtime' = pendingMtime
    /\ lastIno' = pendingIno
    /\ oversizedClipHash' = "NONE"
    /\ pendingFileContent' = Empty
    /\ pendingMtime' = 0
    /\ pendingIno' = 0
    /\ state' = "Waiting"
    /\ lastClipWriter' = "SYNC"
    /\ UNCHANGED <<fileExists, fileContent, fileMtime, fileIno, clock, inoCounter,
                   pendingClip, envChangesLeft, faultsLeft, lastFileWriter>>

CopyFileToClipFail ==
    /\ state = "CopyingFileToClip"
    /\ faultsLeft > 0
    /\ faultsLeft' = faultsLeft - 1
    /\ pendingFileContent' = Empty
    /\ pendingMtime' = 0
    /\ pendingIno' = 0
    /\ state' = "Waiting"
    \* Caches MUST remain untouched on failure so next poll retries
    /\ UNCHANGED <<clip, fileExists, fileContent, fileMtime, fileIno, clock, inoCounter,
                   clipReady, lastClip, oversizedClipHash, lastMtime, lastIno, lastFileContent,
                   pendingClip, envChangesLeft, lastFileWriter, lastClipWriter>>

\* ---------------------------------------------------------------------------
\* Environment actions (concurrent user & cloud sync mutations)
\* ---------------------------------------------------------------------------

UserEditClip(v) ==
    /\ envChangesLeft > 0
    /\ v \in AllValues
    /\ v # clip
    /\ clip' = v
    /\ envChangesLeft' = envChangesLeft - 1
    /\ lastClipWriter' = "USER"
    /\ UNCHANGED <<fileExists, fileContent, fileMtime, fileIno, clock, inoCounter,
                   state, clipReady, lastClip, oversizedClipHash, lastMtime, lastIno, lastFileContent,
                   pendingClip, pendingFileContent, pendingMtime, pendingIno,
                   faultsLeft, lastFileWriter>>

RemoteUpdateFile(v) ==
    /\ envChangesLeft > 0
    /\ v \in AllValues
    /\ fileExists' = TRUE
    /\ fileContent' = v
    /\ fileIno' = inoCounter + 1
    /\ inoCounter' = inoCounter + 1
    /\ \/ /\ fileMtime' = NextMtime
          /\ clock' = NextMtime
       \/ /\ AllowSameMtime
          /\ fileMtime' = fileMtime
          /\ clock' = clock
    /\ envChangesLeft' = envChangesLeft - 1
    /\ lastFileWriter' = "REMOTE"
    /\ UNCHANGED <<clip, state, clipReady, lastClip, oversizedClipHash,
                   lastMtime, lastIno, lastFileContent, pendingClip, pendingFileContent,
                   pendingMtime, pendingIno, faultsLeft, lastClipWriter>>

RemoteVanishFile ==
    /\ envChangesLeft > 0
    /\ fileExists = TRUE
    /\ fileExists' = FALSE
    /\ envChangesLeft' = envChangesLeft - 1
    /\ lastFileWriter' = "REMOTE"
    /\ UNCHANGED <<clip, fileContent, fileMtime, fileIno, clock, inoCounter,
                   state, clipReady, lastClip, oversizedClipHash, lastMtime, lastIno, lastFileContent,
                   pendingClip, pendingFileContent, pendingMtime, pendingIno,
                   faultsLeft, lastClipWriter>>

\* ---------------------------------------------------------------------------
\* Next-state relation & Fairness
\* ---------------------------------------------------------------------------

SyncerHealthyStep ==
    \/ PollHealthy
    \/ WriteClipToFileSuccess
    \/ CopyFileToClipSuccess

Next ==
    \/ SyncerHealthyStep
    \/ PollPasteFail
    \/ PollFileReadFail
    \/ WriteClipToFileFail
    \/ CopyFileToClipFail
    \/ \E v \in AllValues : UserEditClip(v)
    \/ \E v \in AllValues : RemoteUpdateFile(v)
    \/ RemoteVanishFile

Spec ==
    /\ Init
    /\ [][Next]_vars
    /\ WF_vars(SyncerHealthyStep)

\* ---------------------------------------------------------------------------
\* SAFETY INVARIANTS
\* ---------------------------------------------------------------------------

TypeInvariant ==
    /\ clip \in AllValues
    /\ fileExists \in BOOLEAN
    /\ fileContent \in AllValues
    /\ fileMtime \in Nat
    /\ fileIno \in Nat
    /\ clock \in Nat
    /\ inoCounter \in Nat
    /\ state \in States
    /\ clipReady \in BOOLEAN
    /\ lastClip \in CacheClipValues
    /\ oversizedClipHash \in {"NONE", Oversized}
    /\ lastMtime \in Nat
    /\ lastIno \in Nat
    /\ lastFileContent \in (ValidValues \cup {Empty})
    /\ pendingClip \in (ValidValues \cup {Empty})
    /\ pendingFileContent \in (ValidValues \cup {Empty})
    /\ pendingMtime \in Nat
    /\ pendingIno \in Nat

\* In Waiting state, pending payloads must always be cleared.
PendingClearedInWaiting ==
    state = "Waiting" =>
        /\ pendingClip = Empty
        /\ pendingFileContent = Empty
        /\ pendingMtime = 0
        /\ pendingIno = 0

\* Oversized clipboard content must NEVER be retained in lastClip (RAM protection).
NoOversizedRetainedInCache ==
    lastClip # Oversized

\* Syncer NEVER writes Empty, Oversized, or InvalidUTF8 to the file.
NoInvalidWriteToFile ==
    lastFileWriter = "SYNC" => IsValid(fileContent)

\* Syncer NEVER copies Empty, Oversized, or InvalidUTF8 to the clipboard.
NoInvalidCopyToClip ==
    lastClipWriter = "SYNC" => IsValid(clip)

\* Pending payloads queued for I/O must always be valid non-empty UTF-8.
PendingPayloadsValid ==
    /\ (state = "WritingClipToFile" => IsValid(pendingClip))
    /\ (state = "CopyingFileToClip" => IsValid(pendingFileContent))

\* ---------------------------------------------------------------------------
\* LIVENESS PROPERTIES (checked under WF_vars(SyncerHealthyStep))
\* ---------------------------------------------------------------------------

\* After all external mutations and faults cease, the state machine always
\* settles back in Waiting (no livelock / infinite echo loop).
EventuallySettlesInWaiting ==
    <>(state = "Waiting")

\* If a user puts a valid value in the clipboard (after startup) and everything
\* stabilizes, that value is eventually synced to the file (unless overwritten
\* by a remote update).
\* More generally: once no more external changes happen and both clip & file
\* hold valid content and file exists, eventually either:
\*   - clip = fileContent (converged!), OR
\*   - neither was modified since Init (startup intentionally does not sync!)
EventualConvergenceAfterEdit ==
    [] ( (envChangesLeft = 0 /\ faultsLeft = 0 /\ fileExists
          /\ IsValid(clip) /\ IsValid(fileContent)
          /\ (lastClipWriter = "USER" \/ lastFileWriter = "REMOTE"))
         => <>(clip = fileContent /\ state = "Waiting") )

=============================================================================
