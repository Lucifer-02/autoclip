--------------------------- MODULE MultiNodeSync ---------------------------
(*
  Formal TLA+ specification of the end-to-end multi-node autoclip system:
    Node 1 (ClipboardSync + bisync.sh) <--> Cloud Drive <--> Node 2 (ClipboardSync + bisync.sh)

  Models:
  - Two independent machines running ClipboardSync (go/clipsync/main.go / main.py)
  - Independent rclone bisync loops (bisync.sh) with:
      --conflict-resolve newer --conflict-loser delete
      --resync --resync-mode newer fallback after MAX_FAILURES consecutive failures
  - Concurrent user clipboard edits on both machines
  - Transient bisync network failures

  Verifies:
  - Safety: TypeInvariant, NoEmptyOverwrite
  - Liveness: No infinite ping-pong / echo storm between nodes, and
              EventualGlobalConsistency across all clipboards, local files, and cloud.
*)
EXTENDS Naturals

CONSTANTS
    Nodes,              \* e.g. {"n1", "n2"}
    Values,             \* e.g. {"v1", "v2"}
    InitValue,          \* e.g. "v1"
    MaxUserEdits,       \* bound on user edits to test convergence under quiescence
    MaxNetFaults,       \* bound on transient bisync failures
    MaxBisyncFailures   \* mirrors MAX_FAILURES in bisync.sh (scaled down, e.g. 2)

Empty == "EMPTY"
States == {"Waiting", "WritingClipToFile", "CopyingFileToClip"}

VARIABLES
    \* Shared cloud storage
    cloudContent,
    cloudMtime,

    \* Global monotonic clock (distinct mtime per write)
    clock,

    \* Per-node OS & filesystem state
    clip,
    fileContent,
    fileMtime,

    \* Per-node ClipboardSync state
    state,
    lastClip,
    lastMtime,
    lastFileContent,
    pendingClip,
    pendingFileContent,
    pendingMtime,

    \* Per-node bisync.sh / rclone bisync tracking state
    bisyncLocalMtime,   \* last local mtime recorded by rclone bisync listing
    bisyncCloudMtime,   \* last cloud mtime recorded by rclone bisync listing
    bisyncFailures,     \* consecutive failure counter in bisync.sh

    \* Verification budgets
    userEditsLeft,
    netFaultsLeft

vars == <<
    cloudContent, cloudMtime, clock,
    clip, fileContent, fileMtime,
    state, lastClip, lastMtime, lastFileContent,
    pendingClip, pendingFileContent, pendingMtime,
    bisyncLocalMtime, bisyncCloudMtime, bisyncFailures,
    userEditsLeft, netFaultsLeft
>>

\* ---------------------------------------------------------------------------
\* Initial state (after initial `bisync.sh` resync + `clipsync` startup)
\* ---------------------------------------------------------------------------

Init ==
    /\ cloudContent = InitValue
    /\ cloudMtime = 1
    /\ clock = 1
    /\ clip = [n \in Nodes |-> InitValue]
    /\ fileContent = [n \in Nodes |-> InitValue]
    /\ fileMtime = [n \in Nodes |-> 1]
    /\ state = [n \in Nodes |-> "Waiting"]
    /\ lastClip = [n \in Nodes |-> InitValue]
    /\ lastMtime = [n \in Nodes |-> 1]
    /\ lastFileContent = [n \in Nodes |-> InitValue]
    /\ pendingClip = [n \in Nodes |-> Empty]
    /\ pendingFileContent = [n \in Nodes |-> Empty]
    /\ pendingMtime = [n \in Nodes |-> 0]
    /\ bisyncLocalMtime = [n \in Nodes |-> 1]
    /\ bisyncCloudMtime = [n \in Nodes |-> 1]
    /\ bisyncFailures = [n \in Nodes |-> 0]
    /\ userEditsLeft = MaxUserEdits
    /\ netFaultsLeft = MaxNetFaults

\* ---------------------------------------------------------------------------
\* Per-node ClipboardSync transitions
\* ---------------------------------------------------------------------------

NodePoll(n) ==
    /\ state[n] = "Waiting"
    /\ UNCHANGED <<cloudContent, cloudMtime, clock, clip, fileContent, fileMtime,
                   lastClip, lastFileContent,
                   bisyncLocalMtime, bisyncCloudMtime, bisyncFailures,
                   userEditsLeft, netFaultsLeft>>
    /\ IF clip[n] # lastClip[n] /\ clip[n] # Empty THEN
           \* Clipboard changed -> WritingClipToFile
           /\ state' = [state EXCEPT ![n] = "WritingClipToFile"]
           /\ pendingClip' = [pendingClip EXCEPT ![n] = clip[n]]
           /\ UNCHANGED <<lastMtime, pendingFileContent, pendingMtime>>
       ELSE IF fileMtime[n] # lastMtime[n] THEN
           IF fileContent[n] # lastFileContent[n] /\ fileContent[n] # Empty THEN
               \* File changed with new content -> CopyingFileToClip
               /\ state' = [state EXCEPT ![n] = "CopyingFileToClip"]
               /\ pendingFileContent' = [pendingFileContent EXCEPT ![n] = fileContent[n]]
               /\ pendingMtime' = [pendingMtime EXCEPT ![n] = fileMtime[n]]
               /\ UNCHANGED <<lastMtime, pendingClip>>
           ELSE
               \* File mtime changed but content unchanged -> update lastMtime
               /\ lastMtime' = [lastMtime EXCEPT ![n] = fileMtime[n]]
               /\ UNCHANGED <<state, pendingClip, pendingFileContent, pendingMtime>>
       ELSE
           \* Nothing changed -> no-op
           FALSE

NodeWriteClipToFile(n) ==
    /\ state[n] = "WritingClipToFile"
    /\ pendingClip[n] # Empty
    /\ LET t == clock + 1 IN
       /\ clock' = t
       /\ fileContent' = [fileContent EXCEPT ![n] = pendingClip[n]]
       /\ fileMtime' = [fileMtime EXCEPT ![n] = t]
       /\ lastClip' = [lastClip EXCEPT ![n] = pendingClip[n]]
       /\ lastFileContent' = [lastFileContent EXCEPT ![n] = pendingClip[n]]
       /\ lastMtime' = [lastMtime EXCEPT ![n] = t]
       /\ pendingClip' = [pendingClip EXCEPT ![n] = Empty]
       /\ state' = [state EXCEPT ![n] = "Waiting"]
    /\ UNCHANGED <<cloudContent, cloudMtime, clip,
                   pendingFileContent, pendingMtime,
                   bisyncLocalMtime, bisyncCloudMtime, bisyncFailures,
                   userEditsLeft, netFaultsLeft>>

NodeCopyFileToClip(n) ==
    /\ state[n] = "CopyingFileToClip"
    /\ pendingFileContent[n] # Empty
    /\ clip' = [clip EXCEPT ![n] = pendingFileContent[n]]
    /\ lastClip' = [lastClip EXCEPT ![n] = pendingFileContent[n]]
    /\ lastFileContent' = [lastFileContent EXCEPT ![n] = pendingFileContent[n]]
    /\ lastMtime' = [lastMtime EXCEPT ![n] = pendingMtime[n]]
    /\ pendingFileContent' = [pendingFileContent EXCEPT ![n] = Empty]
    /\ pendingMtime' = [pendingMtime EXCEPT ![n] = 0]
    /\ state' = [state EXCEPT ![n] = "Waiting"]
    /\ UNCHANGED <<cloudContent, cloudMtime, clock, fileContent, fileMtime,
                   pendingClip, bisyncLocalMtime, bisyncCloudMtime, bisyncFailures,
                   userEditsLeft, netFaultsLeft>>

\* ---------------------------------------------------------------------------
\* Per-node bisync.sh / rclone bisync transitions
\* ---------------------------------------------------------------------------

BisyncRun(n) ==
    /\ bisyncFailures[n] < MaxBisyncFailures
    /\ LET localChanged == fileMtime[n] # bisyncLocalMtime[n]
           cloudChanged == cloudMtime # bisyncCloudMtime[n]
       IN
       /\ (localChanged \/ cloudChanged) \* only fire when there is actual work
       /\ IF localChanged /\ ~cloudChanged THEN
              \* Upload local -> cloud
              /\ cloudContent' = fileContent[n]
              /\ cloudMtime' = fileMtime[n]
              /\ bisyncLocalMtime' = [bisyncLocalMtime EXCEPT ![n] = fileMtime[n]]
              /\ bisyncCloudMtime' = [bisyncCloudMtime EXCEPT ![n] = fileMtime[n]]
              /\ UNCHANGED <<fileContent, fileMtime>>
          ELSE IF ~localChanged /\ cloudChanged THEN
              \* Download cloud -> local
              /\ fileContent' = [fileContent EXCEPT ![n] = cloudContent]
              /\ fileMtime' = [fileMtime EXCEPT ![n] = cloudMtime]
              /\ bisyncLocalMtime' = [bisyncLocalMtime EXCEPT ![n] = cloudMtime]
              /\ bisyncCloudMtime' = [bisyncCloudMtime EXCEPT ![n] = cloudMtime]
              /\ UNCHANGED <<cloudContent, cloudMtime>>
          ELSE
              \* Both changed -> --conflict-resolve newer --conflict-loser delete
              IF fileMtime[n] > cloudMtime THEN
                  \* Local is newer -> local wins
                  /\ cloudContent' = fileContent[n]
                  /\ cloudMtime' = fileMtime[n]
                  /\ bisyncLocalMtime' = [bisyncLocalMtime EXCEPT ![n] = fileMtime[n]]
                  /\ bisyncCloudMtime' = [bisyncCloudMtime EXCEPT ![n] = fileMtime[n]]
                  /\ UNCHANGED <<fileContent, fileMtime>>
              ELSE
                  \* Cloud is newer (or equal tie-break path1) -> cloud wins
                  /\ fileContent' = [fileContent EXCEPT ![n] = cloudContent]
                  /\ fileMtime' = [fileMtime EXCEPT ![n] = cloudMtime]
                  /\ bisyncLocalMtime' = [bisyncLocalMtime EXCEPT ![n] = cloudMtime]
                  /\ bisyncCloudMtime' = [bisyncCloudMtime EXCEPT ![n] = cloudMtime]
                  /\ UNCHANGED <<cloudContent, cloudMtime>>
    /\ bisyncFailures' = [bisyncFailures EXCEPT ![n] = 0]
    /\ UNCHANGED <<clock, clip, state, lastClip, lastMtime, lastFileContent,
                   pendingClip, pendingFileContent, pendingMtime,
                   userEditsLeft, netFaultsLeft>>

BisyncFail(n) ==
    /\ netFaultsLeft > 0
    /\ bisyncFailures[n] < MaxBisyncFailures
    /\ bisyncFailures' = [bisyncFailures EXCEPT ![n] = bisyncFailures[n] + 1]
    /\ netFaultsLeft' = netFaultsLeft - 1
    /\ UNCHANGED <<cloudContent, cloudMtime, clock, clip, fileContent, fileMtime,
                   state, lastClip, lastMtime, lastFileContent,
                   pendingClip, pendingFileContent, pendingMtime,
                   bisyncLocalMtime, bisyncCloudMtime, userEditsLeft>>

\* Fallback `--resync --resync-mode newer` when failures >= MAX_FAILURES
BisyncResync(n) ==
    /\ bisyncFailures[n] >= MaxBisyncFailures
    /\ IF fileMtime[n] > cloudMtime THEN
           /\ cloudContent' = fileContent[n]
           /\ cloudMtime' = fileMtime[n]
           /\ bisyncLocalMtime' = [bisyncLocalMtime EXCEPT ![n] = fileMtime[n]]
           /\ bisyncCloudMtime' = [bisyncCloudMtime EXCEPT ![n] = fileMtime[n]]
           /\ UNCHANGED <<fileContent, fileMtime>>
       ELSE
           /\ fileContent' = [fileContent EXCEPT ![n] = cloudContent]
           /\ fileMtime' = [fileMtime EXCEPT ![n] = cloudMtime]
           /\ bisyncLocalMtime' = [bisyncLocalMtime EXCEPT ![n] = cloudMtime]
           /\ bisyncCloudMtime' = [bisyncCloudMtime EXCEPT ![n] = cloudMtime]
           /\ UNCHANGED <<cloudContent, cloudMtime>>
    /\ bisyncFailures' = [bisyncFailures EXCEPT ![n] = 0]
    /\ UNCHANGED <<clock, clip, state, lastClip, lastMtime, lastFileContent,
                   pendingClip, pendingFileContent, pendingMtime,
                   userEditsLeft, netFaultsLeft>>

\* ---------------------------------------------------------------------------
\* External user clipboard edits
\* ---------------------------------------------------------------------------

UserCopy(n, v) ==
    /\ userEditsLeft > 0
    /\ v \in Values
    /\ v # clip[n]
    /\ clip' = [clip EXCEPT ![n] = v]
    /\ userEditsLeft' = userEditsLeft - 1
    /\ UNCHANGED <<cloudContent, cloudMtime, clock, fileContent, fileMtime,
                   state, lastClip, lastMtime, lastFileContent,
                   pendingClip, pendingFileContent, pendingMtime,
                   bisyncLocalMtime, bisyncCloudMtime, bisyncFailures,
                   netFaultsLeft>>

\* ---------------------------------------------------------------------------
\* Next-state relation & Fairness
\* ---------------------------------------------------------------------------

NodeStep(n) ==
    \/ NodePoll(n)
    \/ NodeWriteClipToFile(n)
    \/ NodeCopyFileToClip(n)

BisyncHealthyStep(n) ==
    \/ BisyncRun(n)
    \/ BisyncResync(n)

Next ==
    \/ \E n \in Nodes : NodeStep(n)
    \/ \E n \in Nodes : BisyncHealthyStep(n)
    \/ \E n \in Nodes : BisyncFail(n)
    \/ \E n \in Nodes, v \in Values : UserCopy(n, v)

Spec ==
    /\ Init
    /\ [][Next]_vars
    /\ \A n \in Nodes : WF_vars(NodeStep(n))
    /\ \A n \in Nodes : WF_vars(BisyncHealthyStep(n))

\* ---------------------------------------------------------------------------
\* SAFETY INVARIANTS
\* ---------------------------------------------------------------------------

TypeInvariant ==
    /\ cloudContent \in Values
    /\ cloudMtime \in Nat
    /\ clock \in Nat
    /\ clip \in [Nodes -> Values]
    /\ fileContent \in [Nodes -> Values]
    /\ fileMtime \in [Nodes -> Nat]
    /\ state \in [Nodes -> States]
    /\ lastClip \in [Nodes -> Values]
    /\ lastMtime \in [Nodes -> Nat]
    /\ lastFileContent \in [Nodes -> Values]
    /\ pendingClip \in [Nodes -> Values \cup {Empty}]
    /\ pendingFileContent \in [Nodes -> Values \cup {Empty}]
    /\ pendingMtime \in [Nodes -> Nat]
    /\ bisyncLocalMtime \in [Nodes -> Nat]
    /\ bisyncCloudMtime \in [Nodes -> Nat]
    /\ bisyncFailures \in [Nodes -> 0..MaxBisyncFailures]

NoEmptyOverwrite ==
    /\ cloudContent # Empty
    /\ \A n \in Nodes : fileContent[n] # Empty /\ clip[n] # Empty

\* ---------------------------------------------------------------------------
\* LIVENESS PROPERTIES
\* ---------------------------------------------------------------------------

\* Once user edits and network faults stop, every node settles in Waiting
\* and all clipboards, local files, and cloud storage converge to the exact same value!
EventualGlobalConsistency ==
    <> ( /\ \A n \in Nodes : state[n] = "Waiting"
         /\ \A n \in Nodes : fileContent[n] = cloudContent
         /\ \A n \in Nodes : clip[n] = cloudContent )

=============================================================================
