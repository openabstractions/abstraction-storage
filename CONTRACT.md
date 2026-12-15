# abstraction.storage contract

Remote profile: the current service methods retain `local` (explicit or
default); the general paired listener does not offer this capability. Retained
capability-specific delegation keeps its existing contract and is separate
from that listener. Held by: `idl/gen/service_test.go`
(`TestDispatcherTableCarriesRemoteProfile`) and `serve/runtime_remote_test.go`
(`TestRemoteRuntimeDescribeUsesLiveGrantAndExplicitServices`).

**Paired chat text.** `content.thrift` methods keep `local` as their published profile. One listener offers five of them to paired keys: the runtime's paired listener serves `content-reader@1` `Missing` and `content-writer@1` `Begin`, `Append`, `Commit` and `Abort` to a paired key for the chat input a relaying runtime writes before it starts that chat (`decisions/RULING-2026-12-22-requests-stream.md`, B8). The listener marks those methods `call` itself, after its own receiving check and audit, and runs each through the runtime's one storage writer as the paired key's own subject (STO-W20). Every other method, and every other listener, keeps `local`. The profile stays `local` in `content.thrift` because a general paired listener offers no store: this is the one listener that does, for one purpose. Held by: `serve/runtime_remote_content_test.go` (`TestPairedKeyStoresOnlyItsOwnChatText`).

A host that names its caller without a local process, such as a paired key, gets the content reader and writer for that caller's subject; its scope is that subject, and the disk floor, the per-app budget and the request records apply to it as to a local app. Held by: `go/service/caller_test.go` (`TestPairedKeyWritesThroughTheOneWriter`, `TestPairedScopeNeverEqualsALocalScope`, `TestNoPeerServesReaderAndWriterOnly`).

Binds: `content.thrift`

`content.thrift` defines [`abstraction.storage/content-reader@1`](https://openabstractions.github.io/reference.html#concept-storage.content-reader-service),
[`content-writer@1`](https://openabstractions.github.io/reference.html#concept-storage.content-writer-service), `content-changes@1` and `inventory@1`: read, write,
observe and compose shared content by its canonical digest, while the
service keeps backend paths and file permissions private. It also defines
`inventory-source@1`, `manifests@1`, `holds@1` and `content-remover@1`,
covered in [Not built](#not-built). `storage.thrift`'s `Store`, `Local` and
`Writable` interfaces are the native provider building blocks these services
compose; a program selecting one of those directly owns its own filesystem
access, outside this contract's promises. [README.md](README.md) holds the
walkthrough: setup, a worked read, write and observe.

## Reading this page

The conventions every OA contract carries are stated once in [CONVENTIONS.md](https://github.com/openabstractions/abstractions/blob/main/idl/CONVENTIONS.md); a rule here that applies one cites its `CONV-` id.

The rule ids below, such as `STO-R1`, are what tests and refusals cite.
Rules are grouped by the service they belong to: reader, writer, changes,
inventory, then retention and locations.

| letter | topic |
|---|---|
| R | content-reader@1 |
| W | content-writer@1 |
| O | content-changes@1 (observation) |
| I | inventory@1 |
| T | retention (`research/storage-classes/DECISION.md` §8) |
| L | locations: where OA keeps files on a device (the `layout` package) |
| D | content-transfer@1: fill, proof, seal and the mapping kind (not built) |

`A` (admission) and `E` (error and outcome) are reserved with one meaning in
every contract (S12) and are not separately declared here: every rule below
states its own admission and outcome inline. `X` (extension) is unused.

The key words MUST, MUST NOT, REQUIRED, SHALL, SHALL NOT, SHOULD, SHOULD NOT,
RECOMMENDED, NOT RECOMMENDED, MAY and OPTIONAL in this page are to be
interpreted as described in BCP 14 (RFC 2119, RFC 8174) when, and only when,
they appear in all capitals, as shown here.

This page renames two words in prose only, with no wire change: `resource`
(the reader's open handle) is `handle`; `scope` (the account-plus-program a
policy decision is about) is `subject`. Neither word waits on a later wire
version, so this page carries no prose-to-wire table.

## Reader

- **[STO-R1] Removed object.** The service MUST answer `not_found` on `Open`
  of a removed digest and MUST NOT change bytes under an already-open
  handle.
- **[STO-R2] Explicit policy required.** `Listen(endpoint, store, policy)`
  MUST require an explicit content policy; the service MUST NOT discover
  owner stores by itself.
- **[STO-R3] Subject from native evidence.** The receiving service MUST
  obtain native [Program](https://openabstractions.github.io/reference.html#concept-identity.listener-program-need) evidence and MUST require the service account. The
  account and observed executable path form the subject the policy decides
  on. This identity check MUST NOT by itself grant any permission to stored
  bytes.
- **[STO-R4] Policy checked before and on every read.** Policy MUST be
  evaluated with the native peer and requested digest before `Find` or file
  opening, and again before each `Read`. Policy MUST be concurrent-safe,
  bounded and context-aware. Release of an owned handle MUST remain
  available after policy revocation.
- **[STO-R5] Missing Local support.** A configured provider with no `Local`
  support MUST answer `unsupported`.
- **[STO-R6] Policy outage against refusal.** A failed policy lookup MUST
  report `unavailable`; an evaluated refusal MUST report `forbidden`.
  Neither outcome MUST expose content or substitute a cached permit. A later
  explicit read MAY retry a recovered policy service against the same live
  handle.
- **[STO-R7] Open returns an unverified handle.** `Open` MUST require
  canonical lowercase SHA-256 naming and MUST return an opaque random
  handle, the requested digest, the observed size and
  `verification=unverified`. `Find` discovers a name; it MUST NOT hash
  bytes. The caller MUST hash the completed bytes before treating them as
  the requested content.
- **[STO-R8] Handle lifetime and limits.** A handle MUST belong to one
  provider lifetime and one authenticated account/program. The service MUST
  hold at most 32 handles globally and eight per subject, at most 32 active
  framed connections, at most 1 MiB per control frame and 1..65536 bytes per
  read. A handle MUST expire after 30 idle seconds, swept within one second
  of expiry. A lookup in a new instance, after expiry or after release, MUST
  return `gap`. Another program MUST NOT read or release a known handle. A
  lost `Open` reply MAY retain its slot until expiry; a client MUST NOT
  retry it automatically.
- **[STO-R9] Read against exact offsets.** `Read` MUST compare the exact
  offset and total against the issued size and MUST report EOF only on
  successful data at that size.
- **[STO-R10] Mutation detection invalidates the handle.** The service MUST
  check regular file type before and after open, MUST retain the opened
  file identity, and MUST compare size and modification metadata around
  each read. Observed mutation MUST return `changed` and MUST invalidate
  the handle; the caller MUST discard previously read chunks when `changed`
  occurs. This is advisory mutation detection, not an immutable snapshot
  (see [Divergences](#divergences)); final hash verification remains the
  caller's own obligation.
- **[STO-R11] Close and shutdown.** Service `Close` MUST stop admission,
  cancel contexts and close the files behind open handles, and `Serve` MUST
  join its handlers before returning. Policy MUST run outside the global
  handle mutex.
- **[STO-R12] No private paths in errors.** An error returned over the
  protocol MUST NOT expose a private backing path.
- **[STO-R13] Caller-retained handles.** A handle is a caller-retained
  value; the client MUST maintain no private path cache.
- **[STO-R14] Batch existence.** `Missing(digests)` names 1 to 256
  canonical digests and MUST answer `invalid` when any is not canonical.
  The service MUST decide every distinct digest under the read policy `Open`
  uses before it looks any digest up. A digest the policy refuses MUST be
  reported missing, so the answer reveals the store's contents only for
  digests the caller may read (ruling 2026-11-22, STORAGE-MISSING-BATCH). The
  call MUST answer `forbidden` for an unproven caller and for a caller the
  policy refuses every asked digest, and `unavailable` when any decision
  cannot be made, with an empty list for each of these. `answered` lists the
  missing digests in the order asked with repeats removed. `Missing` opens no
  handle and holds no handle slot; a policy that marks content as being read
  MAY tell its decisions apart (`service.MissingCallFrom`). A service from
  before `Missing` answers `unknown_method`. Held by
  `go/service/missing_test.go` (`TestMissingDecidesBeforeLookup`) and
  `serve/runtime_content_missing_test.go`
  (`TestRuntimeContentMissingAnswersUnderReadRights`).

Native Go `Store`/`Local` lack context parameters and remain trusted bounded
provider callbacks: this wrapper cannot forcibly cancel a blocking custom
native provider or filesystem operation. C++ packaging defaults to the service
client (`ABSTRACTION_STORAGE_BUILD_SERVICE=ON`,
`ABSTRACTION_STORAGE_BUILD_LEGACY=OFF`); its
`abstraction_storage_content` package exports `abstraction::storage_content`
(protocol) and `abstraction::storage_client` (shared IPC). C++ package 0.2.0
retires the separate direct provider, header, target and native package at an
explicit source-breaking minor boundary from 0.1.0. The CMake input
`ABSTRACTION_STORAGE_BUILD_LEGACY=ON` is refused with the service-client migration
direction; explicit OFF input is accepted. The versioned content package uses
SameMinorVersion compatibility.
Old immutable sources/releases retain their API. Service failure remains a
service/transport refusal, with content state held by its Go owner.

<a id="writer"></a>

## [ContentWriter](https://openabstractions.github.io/reference.html#concept-storage.content-writer-service)

- **[STO-W1] Class at commit.** A committed object is `cache` until a hold
  names it; `Begin` MUST NOT carry a class. Lands with `holds@1` (see
  [Not built](#not-built)). Request input written under an input profile is
  `tmp` under `STO-T7`.
- **[STO-W2] Separate write policy.** `EnableWriter(policy, limit)` MUST
  register a write policy separate from the read policy; a read permit MUST
  grant no write. The configured provider MUST implement `Store`, `Local`
  and `Writable`. Incomplete writer configuration MUST refuse before any
  listener opens.
- **[STO-W3] Policy checked before every effect.** `Begin` MUST evaluate
  write policy before `Find`, `Place` or any file effect. A declared size
  above the configured limit MUST return `too_large` with the limit. `Place`
  MUST create only the provider's own staging file; `Find` MUST NOT report
  staged bytes, so a reader observes `not_found`.
- **[STO-W4] Append is bounded and ordered.** `Append` MUST accept
  1..65536 bytes at exactly the received offset, with policy rechecked
  before bytes are staged. Another offset MUST return `out_of_order` with
  the count received. Bytes beyond the declared size MUST return
  `too_large` and MUST stage nothing. A failed write MUST discard the
  upload.
- **[STO-W5] Commit verifies and publishes once.** `Commit` MUST recheck
  policy, MUST require every declared byte, MUST compare the running
  SHA-256 of accepted bytes with the digest, and MUST then call the
  provider's `Commit` exactly once. A reader MUST see either no object or
  the whole object; a mismatch MUST discard the upload. A committed result
  MUST report `evidence=hashed`.
- **[STO-W6] Identity resumes a live or committed upload.** A request
  identity is 16..128 characters from `A-Z a-z 0-9 _ -`, bound to the
  subject: the account and canonical native Program established by receiving
  `SubjectOf`. The observed executable remains an observation. Repeating `Begin` with the
  same digest and size MUST resume the live upload at its received count,
  or MUST return the committed result. A different digest or size MUST
  return `conflict` with zero provider effects. Another live upload of the
  same digest MUST return `busy`. An existing provider naming match MUST
  return `present` with `evidence=named`, an unverified naming claim.
  Content addressing keeps one object per digest. A write policy MAY permit
  `Begin` only on proof of the bytes (`ErrRequireBytes`); such a writer
  MUST NOT be answered `present`, nor a recorded `present` replayed for it.
  `Begin` answers `started` whether or not the object exists, and the
  upload stages and verifies every byte. For an existing object it stages
  beside the writer's records, and `Commit` publishes nothing new: it
  reports `committed` with `hashed` evidence, keeps the stored bytes and
  journals no `added`. Startup removes such staging left by a crash.
- **[STO-W7] Writer limits and expiry.** The service MUST hold at most 16
  uploads globally, four per subject and 256 request records. An upload
  MUST expire after 30 idle seconds; expiry, `Abort`, a mismatch and
  provider shutdown MUST remove staged bytes. `Abort` of an owned upload
  MUST remain available after write revocation.
- **[STO-W8] Request identities are durable.** `EnableWriter` MUST take a
  CAS `Store` and an absolute record path; `Begin` MUST record the identity
  before any provider lookup or staging effect, and MUST refuse with
  `unavailable` when that record cannot be written. A committed or
  `present` result MUST be recorded when it occurs. `Abort` and a mismatch
  MUST forget the identity. An expired upload, a failed append and provider
  shutdown MUST leave the identity unfinished: the same digest and size
  start a new upload, and a different digest or size returns `conflict`.
  Each identity MUST be retained for ten minutes after its last `Begin` or
  result, across provider restarts. The host MUST be the record file's only
  writer; a record file changed by another writer MUST fence this lifetime,
  so a later identity change returns `unavailable`. A malformed or oversized
  record file MUST refuse writer startup.
  New native records use the private `abstraction.storage/writer-records@2`
  profile and capture account kind, account, canonical Program and observed
  executable. Under the existing writer transaction, admission MUST check
  both the canonical request namespace and the exact current executable's
  earlier namespace before staging or publication. A matching earlier request
  retains its original stored value, upload and record identity. A changed intent
  or ambiguous distinct retained records MUST refuse before provider effects.
  Earlier `@1` records MUST remain readable under their original closed shape;
  they gain no inferred canonical provenance and MUST NOT transfer across
  package versions. New metadata counts toward the existing record-file bound.
  A native receiving site without canonical provenance MUST refuse instead of
  falling back to earlier admission. Trusted subject-less and remote
  composition retain their existing scope. Read and upload handles retain the
  selected original owner; incompatible old listing/inventory continuations
  MUST refuse explicitly rather than be reinterpreted. Epoch change cursors
  retain their existing per-call authorization and filtering.
- **[STO-W9] Startup reconciles unfinished uploads.** Startup MUST restore
  unexpired identities and MUST remove the provider reservation of every
  unfinished identity whose digest is not findable. `Place` MUST choose a
  location without effects, so a crash leftover always belongs to a
  recorded digest.
- **[STO-W10] Commit's own crash window.** `Commit` MUST record the
  committed result before the provider publishes. When that record cannot
  be saved, `Commit` MUST return `unavailable` and MUST publish nothing.
  When publishing fails, the record MUST be demoted to unfinished. A crash
  between the save and the publish MUST leave a recorded result without
  content; startup MUST demote it, and the next `Begin` with that identity
  starts a new upload. A retry after a completed publish MUST read
  `committed` with `hashed` evidence whether or not any later save
  succeeds.
- **[STO-W11] Each write decision names its call.** The writer MUST pass
  the write policy the call it decides: `Begin`, `Append` or `Commit`
  before verification, each with the declared size. After `Commit` has
  matched every byte to the digest, and before it records or publishes
  anything, the writer MUST decide the call once more as publication,
  carrying the first 512 verified bytes and whether the store already held
  the object. A refusal at publication MUST
  publish nothing and MUST leave the upload live until its idle expiry, as
  a refusal before verification does. A policy that ignores the call
  decides by digest alone. Go: `service.WriteCallFrom`, `WithWriteCall`.
- **[STO-W12] Request input under an input profile.** Content an
  application uploads as the input of a request is written under an input
  profile: `input:image` for an edit input, an edit mask, a vision image or
  a video's first frame (PNG, JPEG, GIF or WebP), and `input:audio` for
  audio to transcribe (WAV, MP3, MP4, WebM, Ogg or FLAC). An application
  holds a profile with both `abstraction.storage/content.write` and
  `abstraction.storage/content.read` on its resource. An exact-digest
  `content.write` rule MUST decide first; only its absence lets a profile
  decide, and an explicit denial or a policy outage MUST NOT fall back to a
  profile. Before verification, holding either profile admits the upload
  only on proof of the bytes (`STO-W6`): a profile writer learns nothing
  from presence and never gains a read it did not earn by supplying the
  bytes. At publication the verified bytes name the one profile that MUST
  be held; bytes that fit neither are refused. The runtime MUST durably
  record the original account, proven program, digest and profile before
  publication; a failed record refuses with `unavailable`. The record owns
  the object only when its own write published the bytes; a write that
  proved bytes the store already held owns nothing. The record authorizes
  only a read the runtime makes for a request the same subject starts that
  consumes the recorded profile (image input for an image edit, vision or
  video request, audio for transcription), while that subject holds
  `content.read` on that profile, rechecked on each access. A direct
  `content-reader@1` `Open` and every other subject gain nothing from it.
  The gateway window's own storage of uploaded bytes follows the same rule,
  deciding ownership under the store lock it publishes under. The grant is
  evaluated where the store lives, for the subject that machine binds: a
  delegated request carries only the digest to a remote runtime, which
  reads its own store under its own records (`abstraction-inference`
  INF-V3), and no binding or record crosses machines.
- **[STO-W13] Ask before writing input.** A native application that writes
  request input under `STO-W12` asks before it begins. It calls
  `abstraction.asks/permission@1` `Request` for
  `abstraction.storage/content.write` on the exact profile it will write,
  `input:image` or `input:audio`, under the legacy exact resource profile.
  The runtime raises or joins that profile's paired first-use question
  (`content.write` and `content.read`), and the application follows the
  question with `ObserveQuestion` within its own budget. It begins the
  upload once the runtime reports the profile permitted. `Begin` raises no
  question, since no profile is known before the bytes, and its `forbidden`
  names none. Go `client.UploadInput` and `Machine.UploadInput` in
  `abstraction-facade` perform these steps: request, wait, then write. They
  first read the leading bytes and ask nothing for bytes that fit another
  profile or none.
- **[STO-W14] The disk's floor.** Rulings 2026-11-22
  (STORAGE-HOLDS-AND-QUOTA) apply download `DL-R45` to every app's writes. A
  host that configures the write guard keeps a floor of free space on the
  volume that holds its store; the runtime's floor is the smaller of 1 GiB
  and 2% of the volume. `Begin` of bytes the store does not hold MUST return
  `exhausted` when its declared size would leave less free space than the
  floor, before any byte is staged. The bytes its live uploads have not yet
  written count as used. The refusal reads `resource_exhausted` in every
  translation (`abstraction-ipc` IPC-E2), and the host writes one log line
  naming the bytes the write needs, the bytes the disk has free and the
  floor. Content the store already holds and a declared size of zero are
  never refused for room. A volume whose space cannot be read takes the
  write. `Usage` names the caller's free bytes and the floor. `Usage` is a
  method added to the published `content-writer@1`, the additive CONV-V1
  route the 0.8.1 wire ruling takes
  (`decisions/RULING-2026-11-23-081-wire-compat.md`),
  since `BeginResult` refuses unknown fields.
- **[STO-W15] The per-app budget.** The person's `storage_app_budget`
  setting (`abstraction-config`) bounds each program's bytes, and it is off
  by default: the floor protects the disk without a guess at each app's
  needs. A program's bytes are the present objects it committed through
  this writer or names with an active declared hold, each counted once for
  that program. With the budget on, `Begin` of bytes that program does not
  already hold MUST return `exhausted` when its bytes, its live uploads'
  remaining bytes and the declared size together exceed the budget, with
  one log line naming the program, its bytes and the budget. The record of
  who committed what is accounting: a record that does not read starts
  afresh, and a full one leaves a commit unattributed with one log line.
  `Usage` names the caller's bytes and the budget, which is absent when
  off.
- **[STO-W16] The operator's removal and usage.** On Windows the runtime
  serves `holds@1`, `content-remover@1` and the operator's private removal
  catalogue (`inventory-source@1` under `RemovalInventoryGuarantee`) on its
  storage endpoint, under the rights actions
  `abstraction.storage/holds.manage` and `abstraction.storage/content.remove`;
  the operator resolves them with `ResolveStorageRemover` and
  `ResolveStorageRemovalInventory`. Holds name committed content of the
  runtime's own store. The remover and the catalogue answer its bound Panel
  alone. The catalogue lists the runtime's committed content and OA's
  model files (store `oa-models`), largest first; a model file's locator is
  the store's name, its digest and its file name, joined by `/`. Listing,
  checking a candidate and `Usage` decide only the Panel's read admission
  and ask nothing. `Remove` decides `abstraction.storage/content.remove`:
  the exact rule on resource `account` is the person's lasting answer to the
  question "Allow OpenAbstractions Panel to remove models and files?", which
  the first removal asks once and which refuses that removal `forbidden`
  until it is answered. A store's own rule refuses only when the person
  denied it. Every removal runs under a ticket bound to the object as the
  check observed it, records the person's click in the Asks book before any
  file goes, and holds no lease the resource service grants on its digest.
  A ticket that aged since its check still names its object: the removal is
  then decided by a fresh pair of checks made after the click, within the
  caller's time, and removes nothing unless the object is still the one the
  ticket names. A ticket is bound to the process that listed its row: once
  that Panel window closes, its tickets remove nothing.
  A model file is removed by its store's owner under the lock the model
  catalogue's settle pass takes (provider kit INF-MP16), so the two never
  both decide over one file: each plain file goes with every recorded name,
  then each package. A model an app reads by its path is `held` and keeps
  every file. A file a loader holds open stops the removal `busy`, and the
  model keeps what remains. `Usage` lists, for at most 256 programs, the
  bytes `STO-W15` counts, with the bytes no program committed or holds.
- **[STO-W17] Each writer owns its reservation.** `storage.thrift`'s
  optional `Reserving` interface (`abstraction.storage/reserving@1`) gives a
  direct provider one reservation per writer: `Reserve(digest, size)` and
  `Discard(reference)`. A provider offering `Reserving` MUST give each
  `Reserve` its own reservation, created exclusively, and MUST NOT
  truncate, remove or publish another reservation's bytes through `Discard`
  or `Commit`. `Writable.Commit` on a reserved `Ref` publishes that
  reservation alone, and never replaces an object already under its
  digest: it then discards the reservation and acknowledges the object.
  When the writer's provider offers `Reserving`, each upload stages in its
  own reservation, opened without truncation and discarded by its own
  `Ref`. At startup the writer asks the provider to remove the stopped
  reservations of each unfinished upload's digest, whatever their size,
  and leaves `Place`'s shared location to its own writer. A provider
  offering only `Place` keeps its shared location. Go: `storage.Reserving`,
  `ContentStore.Reserve`, `ContentStore.Discard`.
- **[STO-W18] A stopped writer's reservation is recovered.** A provider MUST
  remove a stopped writer's reservation, or publish it only after its bytes
  hash to the digest. It MUST NOT publish unverified bytes, and it MUST NOT
  touch a committed object. `ContentStore` keeps an owner record beside
  each reservation naming the writer's host, process id and process
  creation time; the host is its name and, on Windows and Linux, a hash of
  its machine id. A writer on this host is stopped when no process with that
  id and creation time exists. A writer on another host, or one whose
  process cannot be read, is stopped once neither its reservation nor its
  record changed for one hour. Store open removes stopped reservations
  short of their declared size. `Reserve` first hashes the digest's stopped
  full-size reservations and a read-only full-size shared one, publishes a
  match and removes the rest. Each removal and publication writes one log
  line naming the digest and the cause.
- **[STO-W19] The operator keeps a model file in the download archive.**
  (Ruling m-2, `decisions/RULING-2026-12-05-big-batch.md` section 2.) On the
  storage endpoint of `STO-W16`, the private Panel protocol
  `OA/storage-archive-keep@1` reads whether the person's download archive
  holds one of OA's model files, starts or resumes a copy of it there, and
  removes the PC's copy. Read names the file's digest and decides only the
  Panel's read admission; it removes nothing and asks nothing. A read that
  names the state it last saw waits on the archive's change events and on
  the end of the file's removal, within the call's deadline, and runs no
  timer. Copy writes to the person's archive and is admitted as
  `OA/storage-archive-restore@1` admits the Panel. Remove takes the file's
  removal ticket and runs `STO-W16`'s model removal. After the person's
  click is recorded, the keeper reads the archive copy in full and compares
  its SHA-256 with the file's; the call answers `verifying` and the removal
  goes on for the endpoint's lifetime. Under the model catalogue's lock,
  right before any file goes, the archive copy must still be the occurrence
  that hash read. Otherwise the removal ends `not_kept` with nothing
  removed. The next read of the file answers the removal's outcome once.
  Storage names no archive folder: the runtime supplies the download
  archive (`DL-R62`) as the keeper. Go: `service.ArchiveKeep`,
  `RemovalOptions.ArchiveKeep`.
- **[STO-W20] Text request input.** `input:text` is a request input profile beside
  `input:image` and `input:audio`, under the STO-W12 record and STO-T7 lifetime rules. At
  publication, bytes that are valid UTF-8 and match no `input:image` or `input:audio` form
  name `input:text`. The upload needs no rule of its own: it is admitted for a proven program
  of the runtime's own account that no live Block names, and for a paired key writing to its
  own records. The record authorizes a read the runtime makes for a chat request the same
  subject starts, and a read the local model host makes for such a request while the runtime
  has relayed it there and it names the object (`abstraction-inference` INF-V7). Each object
  is sealed as it is appended: AES-256-GCM in 64 KiB chunks under a fresh data key, wrapped
  by `wrap@1` (`abstraction-credentials` CRED-W1) for the writer's account and program with
  the digest and profile bound. It lives in the account's private, no-backup request-input
  folder; it is never placed on a remote store, an archive or a keep location, and never
  enters a log, a diagnostic bundle or an evidence file.

Go `client.NewWriter`, `NewRequestID` and `Writer.Begin/Append/Commit/Abort`
validate result invariants; `Writer.Write` resumes by identity, follows
`out_of_order` and returns `*OutcomeError` for other outcomes, never
aborting. C++ `storage::Writer` provides the same calls in snake_case and
throws `WriteOutcome` from `write`. Facade resolution uses
`Machine.ResolveStorageWriter` and C++ `facade::resolve_storage_writer`.
Python `Writer` resolves through `Machine().resolve_storage_writer` and Rust
through `resolve_storage_writer`; JavaScript has the generated writer codec
and protocol client only.
Go `blob.Put` runs `STO-W17`'s writer side, keeps a Place-only provider's shared location, and verifies size and digest before `Commit`.

## Changes

- **[STO-O1] Removal journaled.** The service MUST append `removed` once
  per removal, updating the known-object set in the same step. This covers
  both a deletion made outside the service and one the retention collector
  makes under `STO-T3`/`STO-T4`.
- **[STO-O2] One journal per provider lifetime.** `EnableChanges(observe,
  interval, capacity)` MUST register one journal per provider lifetime,
  keyed by a random epoch with a sequence increasing from zero. The journal
  MUST retain at most `capacity` recent changes (default 4096) and MUST
  keep no per-subscriber queue.
- **[STO-O3] Commits and listing produce entries.** A writer commit MUST
  append `added` when the provider publishes a new object. A provider
  implementing the optional native `storage.Lister` capability MUST be
  polled every `interval` (default one second) once changes are enabled:
  an object that appeared since the previous listing appends `added`, one
  that disappeared appends `removed`. A change made and undone between two
  polls MUST NOT be reported. A listing that fails or exceeds 65536 objects
  MUST make `Observe` and `List` `unavailable` until a later listing
  succeeds; no partial listing is treated as deletions.
- **[STO-O4] Observe advances by cursor.** `Observe(cursor, max_changes,
  wait_ms)` MUST check the observe policy on every call. An empty cursor
  MUST start at the current journal end. A cursor names the epoch and the
  last examined sequence; a cursor from another epoch or older than the
  retained journal MUST return `gap`, recovered only by `List`, never by
  silently skipping changes. Every entry MUST be filtered through the read
  policy for its digest: an entry the caller may not read is omitted
  without a count, and the returned cursor still advances past it. A read
  decision outage MUST return `unavailable` and MUST NOT advance. At the
  current end, a call MUST wait at most `wait_ms` for an append, reread
  once, and recheck the observe policy before returning changes. At most 16
  calls MAY wait at once; a further call MUST return `unavailable`. Caller
  disconnection or cancellation MUST end only the wait.
- **[STO-O5] List freezes a snapshot.** `List(continuation, limit)` MUST
  build its initial state without racing observation. An empty continuation
  MUST freeze a snapshot of the known objects together with the change
  cursor at that moment; every page of that snapshot carries the same
  cursor, and observing from it reports every later change. Pages MUST be
  in digest order and filtered by the read policy. The service MUST retain
  at most eight snapshots, each for 30 idle seconds, bound to the caller
  subject; an unknown, expired or restarted snapshot MUST return `gap`, and
  another subject's continuation MUST return `forbidden`.
- **[STO-O6] Restart starts a new epoch.** A provider restart MUST start a
  new epoch: every earlier cursor MUST return `gap`, and the new snapshot
  lists present objects without journaling them. A change notice carries an
  unverified digest naming key and grants no access; the caller MUST still
  `Open` and verify content.

Go `client.Changes` (`Observe`, `List`, `Snapshot`), C++
`storage::Changes` and Python `Changes` validate page shapes. Facade
resolution uses `Machine.ResolveStorageChanges`, C++
`facade::resolve_storage_changes`, Python
`Machine().resolve_storage_changes` and Rust `resolve_storage_changes`. A host
serves `content-changes@1` when it calls `EnableChanges`; the
`openabstractions` runtime does not, and resolving it against the runtime
finds no server.

## Inventory

- **[STO-I1] Sources are designated, not discovered.** `EnableInventory(gate,
  sources)` composes only the `sources` designated at call time; the
  composition MUST discover none by itself. Each source carries its bound
  program and the store names the runtime accepted under
  `abstraction.storage/inventory.provide`. A record of any other store MUST
  be dropped: acceptance is per store, and a source reporting one it was not
  given reports nothing here.
- **[STO-I2] The composition owns freezing and rewriting.** Everything on a
  page besides freezing, paging, store acceptance and the holder rewrite is
  what a source supplied, unchanged. An empty continuation for `List` MUST
  drain every source's `Snapshot` once; `ListStore` MUST drain only sources
  accepted for its exact store. Each freezes the result with the change
  cursor of that moment; pages are the frozen records in source order, then
  store and id order. The service MUST retain at most eight compositions, each for 30
  idle seconds and bound to the caller subject; an unknown or expired one
  MUST return `gap`, another subject's MUST return `forbidden`.
- **[STO-I3] Page bound and outage.** `limit` counts manifests, stray
  objects and dangling references together, so a page is bounded whatever
  mix it carries. One composition MUST hold at most 65536 records; a larger
  one is `unavailable`. The gate MUST be checked before any source is read
  and again before a page returns.
- **[STO-I4] Records filtered by digest.** Each record MUST be filtered
  through the read policy for the digests it carries: a record whose every
  digest is permitted is included, one with a refused digest is omitted
  without a count, and a read decision outage returns `unavailable`. A
  record carrying no digest MUST be included: local stores publish a digest
  only where the program's own index names one, and filtering those out
  would empty the inventory rather than protect it.
- **[STO-I5] Holds are observations, rewritten.** Every hold a source
  reports is an observation: one whose attestation is not `observed`, or
  which carries no basis, MUST NOT be carried. `established_by` MUST be
  rewritten from the bound source program on every hold and on every
  dangling reference's holder; no other value is honored.
- **[STO-I6] A source failure refuses the whole composition.** A source
  that does not answer, or answers anything but a page, MUST refuse the
  whole composition with `unavailable`: an inventory that silently dropped
  a designated source would report an absence it cannot see. A store the
  source could not read entirely is different: its errors travel on its own
  `Store` record and the page still carries everything else, as the source
  profile states. The runtime's own composition for its model catalogue and
  model host (`Compose`, never served to an application) reads every source
  at once and treats a source that does not answer the same way: each store
  the source was accepted for carries the error "the inventory source did
  not answer in time", the composition names the source incomplete, and the
  other sources' records stand. It refuses only when no source answers. A
  source that answers from an earlier observation while a newer one runs
  puts the error "answered from an earlier observation, taken at <RFC 3339
  time>" on each store it reports (`storage.StaleObservationError`). The
  runtime keeps what it last knew of a store unread either way for at most
  ten refreshes in a row, five minutes, then counts the store as read and
  empty until its source reads it again.
- **[STO-I7] Holders and Find observe live.** `cursor` is the content-changes
  cursor the composition was frozen at, empty when the host serves no
  change journal. `Holders` MUST re-read one target through each source's
  `Verify` and MUST return those observations as `verified`; nothing is
  served from a frozen composition. `Find` MUST compose once at call time
  and MUST return one page.
- **[STO-I8] Unheld needs two agreeing observations.** This composition
  keeps no declared-hold table and no observation history, so `Unheld` MUST
  return `unavailable` rather than report content as unheld on one reading.
  `grace_ms` and `audit_retention_ms` MUST be zero on every page.
  Amended by `STO-I10` (2026-11-23).
- **[STO-I9] Store-scoped List avoids unrelated sources.** `ListStore(store,
  continuation, limit)` MUST authorize before reading a source, then invoke
  only designated sources whose accepted store set includes the exact
  requested store. A store not designated MUST return `invalid` without
  invoking any source. Records and the first-page store record MUST be
  filtered to that exact store; dangling references are omitted because they
  do not identify a store. The frozen continuation MUST bind both caller and
  store. The global `List` behavior is unchanged.
- **[STO-I10] Unheld answers where holds are kept.** A host that serves
  `holds@1` keeps the declared-hold table `STO-I8` finds missing, and its
  `Unheld` answers. An item is a cleanup candidate once two compositions at
  least `grace_ms` apart agree that no program holds it: no active declared
  hold names it or one of its digests, no source reports a hold on it, and
  no dangling reference expects its digest. A declared hold that ended
  after the first of the two restarts the wait. The runtime's own
  committed content joins the sources' records. Candidates come oldest
  first by modification time, then items without one. Pages carry the
  host's `grace_ms` and `audit_retention_ms`. A host without the table
  answers `unavailable` as `STO-I8` states. A candidate is a removal
  candidate under its class (`STO-T8`); classification still grants no
  removal, which `STO-W16` decides.
- **[STO-I11] The operator reads every record.** `abstraction.storage/operator@1` serves `List`, `ListStore`,
  `Holders`, `Unheld` and `Find`. Each MUST answer as its inventory@1 namesake under STO-I1 to STO-I3 and STO-I5 to
  STO-I10, and MUST filter no record by digest. Each call MUST decide `abstraction.storage/operator.read` on the
  resource `abstraction.storage/operator@1`, with no cached permit, before any source is read and again before a
  page returns. A refusal answers `forbidden`; a rights check that cannot complete answers `unavailable`. The service
  returns records and never bytes, and `operator.read` implies no `content.read`. The runtime's operator programs
  hold it by installation, the question presenter excepted. It raises no question, and every other caller is
  refused. Its profile is `local`. Held by: `go/service/inventory_operator_test.go`
  (`TestOperatorReadsEveryRecordAndNoBytes`).
- **[STO-I12] A continuation stays in its service.** A continuation operator@1 returns MUST be bound to its caller
  and to operator@1. inventory@1 MUST answer `forbidden` to it, and operator@1 MUST answer `forbidden` to a
  continuation inventory@1 returned. Held by: `go/service/inventory_operator_test.go`
  (`TestOperatorContinuationStaysInItsService`).
- **[STO-I13] The owner's hash decides a damage report.** inventory@1 `ReportDamage(digest, target)` MUST answer
  `not_found` to a caller without `abstraction.storage/content.read` on the digest, and MUST pass the report to
  each designated source's inventory-source@1 `Recheck`. A source MUST hash each named file in the background from
  a handle it opens for that hash, at most once per file stamp, and record the digest the bytes have with a
  rechecked mark. A file whose bytes hash to the reported digest keeps its record and listing. A file whose bytes
  differ is listed under the digest they have, and `Find` of the reported digest stops naming it. A report MUST
  NOT change or remove any file. A source without `Recheck` answers `unknown_method`; the runtime then answers
  `unavailable` and writes one log line. Its profile is `local`. Held by: `serve/report_damage_windows_test.go`
  (`TestReportedDamageNeverForgetsAGoodFile`).

Cross-account content grants, public release pins and remote transports
remain separate obligations. Current macOS source supplies Program proof
over XPC; no macOS transcript records it yet. Generated inference
output uses bounded, original-subject grants on `output:speech`,
`output:live`, `output:image` and `output:video` under both
`abstraction.storage/content.write` and `abstraction.storage/content.read`.
The runtime preflights both grants before upstream work and returns a
single-use internal commit capability. Commit rechecks both resources for
revocation, verifies digest and size, and commits through the shared content
store. It durably records the original account, proven program, digest and
output profile before publication; a failed provenance write withholds the
result. The record is a publication fact, not a copied right. On Open and
each Read, an exact-digest permit authorizes access, while an absent exact
rule permits a matching generated output only under its current profile read
grant. Explicit digest denial or policy outage never falls back to profile
permission. Digest-scoped uploads gain no read authority from a write.
Request input mirrors this on the input profiles of `STO-W12`.

## Retention

`research/storage-classes/DECISION.md` §8. Subject letter `T` is added to
S12 in the same commit that adds these ids.

- **[STO-T1] Four classes.** Four storage classes: `data` (until its owner
  removes it), `cache` (while free space allows, recreatable from a source
  the runtime can name), `tmp` (while its kind's own lifetime rule stands,
  then `tmp_max_retention`) and `logs` (under `logs_max_use`, oldest first).
- **[STO-T2] Class by kind.** Each module's contract MUST state the class of
  every kind it keeps; no object carries a class.
- **[STO-T3] Order.** The collector MUST remove in the order `tmp`, `cache`,
  `logs` and MUST NOT touch `data`.
- **[STO-T4] Cache candidates.** The collector MUST offer a `cache` object
  only when no unexpired declared hold names it or a manifest containing
  it, every observed hold re-reads absent, and no open handle or live
  upload names it, ordered by the runtime's last-`Open` stamp, and MUST NOT
  remove one without a person's confirmation.
- **[STO-T5] Cadence.** The collector MUST run daily and under low free
  space (15% of the file system, capped at 4G).
- **[STO-T6] Record.** Each removal MUST be one log record naming class,
  key and level.
- **[STO-T7] Request input is `tmp`.** An object a request input record
  owns (`STO-W12`) is `tmp`. Its lifetime rule holds it while any recorded
  writer's identity retention lasts (`STO-W8`, ten minutes after that
  writer's last write or a `Begin` naming the digest) and while a request
  or job that has not reached its terminal state names it
  (`abstraction-inference` INF-V4). When the rule ends the runtime MUST
  remove the record, and the object too unless generated-output provenance
  names it or an exact-digest write named it. An exact-digest write marks
  the digest whether or not request input has named it yet. Each sweep
  reads every holder once; a holder that cannot answer, a job whose input
  cannot be decoded included, keeps every object for that sweep. Each
  removal leaves one `STO-T6` record. A store that serves
  `content-changes@1` reports the removal at its next listing (`STO-O3`);
  the runtime's own store serves none. A request that starts after the
  decision may read the object as `not_found`; the application uploads it
  again. Until the collector exists, the runtime looks once a minute.
- **[STO-T8] Inventory class follows holds.** For retention presentation,
  an inventory item's hold with purpose `cache` maps to `cache`; another
  hold with lifetime `lease` maps to `tmp`; every other hold maps to `data`.
  The strongest hold wins, in order `data`, `tmp`, `cache`. Purpose remains
  an open catalogue: an unnamed purpose maps by its lifetime. An item with
  no holds is `cache` only under STO-T4's content-reference conditions;
  `Inventory.Unheld` supplies the grace-checked cleanup candidates.
  Classification supplies no removal authority and changes no hold lifetime.
  Logging owns the `logs` class and its retention. A Panel using this
  inventory reports the content store and logs; working folders and staging
  outside the store remain under their owning module's collection rules.
- **[STO-T9] Scrub.** On the collector's daily cadence (`STO-T5`) the
  runtime MUST rehash committed blobs of its own content store in name
  order, continuing after the last blob the previous pass finished. One pass
  hashes at no more than 64 MiB a second, starts no blob once it has hashed
  16 GiB, and ends within two hours. A blob whose bytes do not hash
  to its name MUST move to the store's `quarantine` folder under a fresh name,
  bytes intact, and MUST leave one `STO-T6` record: `class` (`tmp` when
  request input or generated-output provenance names it, otherwise `cache`),
  `key`, `level` `default`, `kind` `scrub`, the `actual` digest and the
  quarantine `name`, at warning level. A scrub MUST NOT delete, MUST NOT
  follow a link or junction, and moves a blob only while its name still holds
  the exact file it hashed, unchanged. A moved blob reads as `not_found`
  (`STO-R1`); a store serving `content-changes@1` reports it `removed` at its
  next listing (`STO-O3`). Held by `go/content_scrub_test.go`,
  `go/content_scrub_windows_test.go` and
  `serve/runtime_content_scrub_test.go`
  (`TestRuntimeContentScrubQuarantinesCorruptBlob`).

`abstraction-logging/CONTRACT.md` `LOG-S14`, `abstraction-config/CONTRACT.md`
`CFG-R4` and `CFG-S2`, and `abstraction-download/CONTRACT.md` `DL-R37`
complete this design outside this contract's own module.

## Locations

The owner decided where OA keeps files in sto-r2 (0.8.0 plan theme T9,
2026-10-19).
Subject letter `L` is added to S12 in the same commit that adds these ids.
The Go package `layout` in this module implements the section;
[`testdata/locations`](testdata/locations/README.md) holds a scenario per
rule for any implementation.

A root is named by its **location** and its class. The locations are
`machine` (one per device), `user` (one per account) and `isolated` (one
runtime started with an explicit root: `--state-dir`, `--isolated`, a test,
a container). The classes are STO-T1's four, `data`, `cache`, `tmp` and
`logs`, and runtime state is `data`. Four record kinds have folders of their
own: `config` (the `config` row), `secret` (the credentials in
`runtime-v1`), `endpoint` (the engine sockets row; a Windows named pipe has
no folder) and `component` (`engines`). The `config` module's `process` location is the environment
layer of settings precedence and has no folder. An application is a key inside OA's
stores and owns no folder in OA's roots; its own files stay in folders its
installer owns. An account has one data root under any number of
installations: the runtime reads the declarations of the installation that
started it.

Every OA folder is named `openabstractions`. Kinds whose contract names a
path-length limit live under the short root `oa` on Windows and in an
isolated root; a macOS or Linux user location has no short root. Installer-owned names
(Program Files, the registry, the Apps list) keep `OpenAbstractions`.

| root | Windows | macOS | Linux |
|---|---|---|---|
| `D` data | `%LOCALAPPDATA%\openabstractions` | `~/Library/Application Support/openabstractions` | `$XDG_DATA_HOME/openabstractions` |
| runtime state | `D\runtime-v1` | `D/runtime-v1` | `D/runtime-v1` |
| `config` | `D\config` | `D/config` | `$XDG_CONFIG_HOME/openabstractions` |
| settings file | `<config>\config.json` | `<config>/config.json` | `<config>/config.json` |
| cache | `D\cache` | `~/Library/Caches/openabstractions` | `$XDG_CACHE_HOME/openabstractions` |
| logs | `D\logs` | `~/Library/Logs/openabstractions` | `$XDG_STATE_HOME/log/openabstractions` |
| tmp | `%TEMP%\openabstractions` | `$TMPDIR/openabstractions` | `$TMPDIR/openabstractions-<uid>`, else `/var/tmp/openabstractions-<uid>` |
| short | `%LOCALAPPDATA%\oa` | none | none |
| engine sockets | `%LOCALAPPDATA%\oa\s` | `$TMPDIR/oa`, else `/tmp/oa-<uid>` when `$TMPDIR` is unset or not owner-only | `$XDG_RUNTIME_DIR/oa`, else `/tmp/oa-<uid>` when `$XDG_RUNTIME_DIR` is unset or not owner-only |

Windows reads `FOLDERID_LocalAppData` and `FOLDERID_ProgramData` through the
process token after the profile-view probe, and tmp from `GetTempPath2`,
which reads `TMP`, `TEMP` and `USERPROFILE`. `layout` reads none of the
`LOCALAPPDATA`, `APPDATA` and `ProgramData` variables itself. The
profile-view probe it runs (facade's `bootstrap.CurrentProfileView`) still
creates its probe file in `%LOCALAPPDATA%` as the variable names it, so a
redirected variable sends the probe to another folder; 0.8.0 plan ST-2
part 1 moves the probe to the known folder. A known folder or a temporary
folder that cannot be read, or is not absolute, refuses its location with
`no_profile_folder`; no root of that location is returned. On Windows an absolute path begins with a drive
letter, a colon and a separator, or with `\\` (a UNC path); `\x` and `C:x`
are relative.

macOS and Linux read `$HOME` and the XDG Base Directory variables. The user
location there needs an absolute `$HOME`, whatever the XDG variables hold;
the machine location reads no `$HOME`. An XDG variable, `$TMPDIR` or
`$XDG_RUNTIME_DIR` that is empty or relative counts as unset: an XDG
variable then takes the specification's default (`~/.local/share`,
`~/.config`, `~/.cache`, `~/.local/state`), and tmp and the engine socket
root take their fallbacks. On macOS without an absolute `$TMPDIR`, tmp is
`/var/tmp/openabstractions-<uid>` and the engine socket root
`/tmp/oa-<uid>`. The `user` location reads these variables only; the
owner-only test of a `$TMPDIR` or `$XDG_RUNTIME_DIR` folder (`STO-L9`) is
made when the folder is created.

Every root and every path `layout` returns is cleaned lexically: a doubled
or trailing separator, `.` and `..` are removed. Classifying a path names
the longest root its cleaned spelling begins with (`data`, `runtime`,
`config`, `cache`, `logs`, `tmp`, `short` or `sockets`; a child of `D` is
`data`), or none for a relative path. It compares spellings exactly, with no
case folded: whether an existing file lies in a root is asked of the file
system (identity's `Within`, `VISION.md` L623).

Children of `D`: `runtime-v1` (rights, asks, jobs, the content store,
credentials and the other runtime records), `provider-data/<provider>`,
`engines/<provider>/<version>`, `models/<set>`, `setup` (Setup journals and
receipts), `mcp-gateway` (gateway job handles), `install` (macOS and Linux
installer bookkeeping) and `upgrade-v1` (Windows, a frozen protocol path).
`runtime-v1` keeps its 0.4.0 location on every platform, and the CRED-B1
marker and every CAS `.lock` stay with their files.

Path-bound kinds:

| kind | name | Windows, and an isolated root | macOS and Linux user location | limit |
|---|---|---|---|---|
| engine sockets | `s` | `<short>/s` | the engine sockets root | the socket path `<folder>/<8 hex digits>/e.sock` at most 107 bytes (`sun_path`), every platform |
| engines a GPU library opens without long paths | `e` | `<short>/e/<provider>/<version>` | `D/engines/<provider>/<version>` | the folder at most 87 UTF-16 code units, on Windows |
| those providers' state | `p` | `<short>/p/<provider>` | `D/provider-data/<provider>` | the same |
| Setup's model stages for those engines | `m` | `<short>/m/...` | `D/models/...` | the same |

A path-bound path is its kind's folder joined with the caller's elements
(`<provider>`, `<version>`, ...), each one folder name. An element that is
empty or made only of dots, or holds a `/` (on Windows also `\` or `:`), is
refused with `outside_root`. The limit measures that path, for engine sockets with
the 16 bytes of `/<8 hex digits>/e.sock` added. A path at the limit fits; a
longer one is refused with `path_too_long` (`STO-L6`). Only a path-bound
path is measured: resolving a location's roots refuses no long root.

An isolated root `S` is the runtime state folder and the data root, and
every other root is a reserved child: `S/config` (settings file
`S/config/config.json`), `S/cache`, `S/logs`, `S/tmp`, `S/provider-data`,
`S/engines`, `S/models`, `S/setup`, `S/mcp-gateway` and the short root
`S/oa`. An isolated location has no `install` and no `upgrade-v1`.

| machine | Windows | macOS | Linux |
|---|---|---|---|
| `M` | `%ProgramData%\openabstractions` | `/Library/Application Support/openabstractions` | `/etc/openabstractions` |
| machine settings file | `M\config\config.json` | `M/config/config.json` | `/etc/openabstractions/config.json` |
| 0.4.0 machine settings file, read until moved | `%ProgramData%\abstraction\config.json` | `/etc/abstraction/config.json` | `/etc/abstraction/config.json` |
| machine service state, reserved | `M` | `M` | `/var/lib/openabstractions` |
| frozen `upgrade-v1` | `%ProgramData%\abstraction\upgrade-v1` | none | none |

The machine root holds administrator records only: the machine settings
file and installer records. The frozen `upgrade-v1` keeps its 0.4.0 folder
beside the 0.4.0 machine settings file. No secret is written at the machine
location. A machine service's state folder is named and reserved: no 0.8
process writes it. A machine service's shared content, cache, logs and
endpoints have no folder yet. On Windows the
elevated installer creates `M`, takes ownership for Administrators, replaces
its DACL with inheritance broken and removes children it did not create, or
fails the install naming the folder's owner. On macOS and Linux the machine
level exists when a root-owned machine root passes `STO-L4`, whoever created
it; administrators write it.

A person's folder (Pictures, Documents, Downloads, Music, Videos, Desktop)
is found for a caller that offers it as a destination. Windows reads the
known folders `FOLDERID_Pictures`, `FOLDERID_Documents`,
`FOLDERID_Downloads`, `FOLDERID_Music`, `FOLDERID_Videos` and
`FOLDERID_Desktop` through the process token. macOS takes `$HOME/Pictures`,
`Documents`, `Downloads`, `Music`, `Movies` (for videos) and `Desktop`.
Linux reads `user-dirs.dirs` in `$XDG_CONFIG_HOME` (default `~/.config`),
keys `XDG_PICTURES_DIR`, `XDG_DOCUMENTS_DIR`, `XDG_DOWNLOAD_DIR`,
`XDG_MUSIC_DIR`, `XDG_VIDEOS_DIR` and `XDG_DESKTOP_DIR`, each `"$HOME/..."`
or an absolute path; a missing file or key gives `$HOME/Pictures`,
`Documents`, `Downloads`, `Music`, `Videos` or `Desktop`. A folder that
cannot be read, is relative, or is `$HOME` itself (the specification's way
to switch one off) is refused with `no_profile_folder`. A person's folder
belongs to the person, and neither a sandbox nor a profile view refuses
it.

- **[STO-L1] Roots by location and class.** Every file at a location OA
  chooses MUST lie under one root named by its location and its class or
  record kind, at the place the tables above give for the platform. A
  location a caller or an operator names (a download destination, DL-R20
  and DL-R30; the NAS store, whose root reaches the runtime as a launch flag;
  a folder adopted in place; ComfyUI's output folder) lies outside this
  rule and follows its owning contract.
- **[STO-L2] One resolver.** An OA process MUST obtain a root from `layout`
  or from its supervisor's launch flags, and MUST NOT read profile folders,
  XDG variables or the temporary directory by other means. The runtime
  passes each provider it launches its roots as launch flags; roots never
  travel in environment variables. A provider computes roots through
  `layout` only when started by hand.
- **[STO-L3] Refusal, never substitution.** When a root cannot be resolved
  (no profile folder, a relative `$HOME`, a virtualized profile view, a
  profile view that cannot be read, an App Sandbox container, a Flatpak or a
  Snap), `layout` MUST refuse with a typed reason (`no_profile_folder`,
  `virtualized_profile`, `unknown_profile_view`, `sandboxed`) and MUST NOT
  substitute the temporary directory, the home folder or another location.
  The checks run in this order: a sandbox (`sandboxed`), a profile view
  that cannot be read (`unknown_profile_view`), a virtualized view
  (`virtualized_profile`), then a folder or variable that is missing or
  relative (`no_profile_folder`). Every call that resolves the user or the
  machine location refuses so: the user roots, the machine roots,
  classifying a path, and a path-bound path of the user location. An
  isolated root is named, so neither a sandbox nor a view refuses it.
- **[STO-L4] Machine trust.** A `machine` file MUST be read only when it and
  every folder from it up to the machine root are owned by, and writable
  only by, an administrator: SYSTEM, Administrators or TrustedInstaller on
  Windows, root on Unix. On Windows a write is a right to change or remove
  what is there (write or append data, delete, a folder's delete-child,
  change permissions or owner); a right to add a new entry to a folder is
  not one, since each file read is checked itself. Each entry is the object
  a reader opens, links followed; who may read it is not judged. This
  account is never an administrator, even in an elevated process. Every
  entry that exists is judged first, and one owned or writable by anyone
  other than an administrator gives `machine_untrusted`. Only then does a
  missing file or folder, or no file named, give `machine_absent`. Either
  reason leaves the machine level absent. Nothing falls back. The `config` module's
  provenance (`CFG-P1`) carries the reason, so an administrator sees why policy is
  absent.
- **[STO-L5] Places OA never writes.** No file or folder OA names is
  created as a direct child of the home folder, in the roaming profile
  (`%APPDATA%`), or in a person's folder (Pictures, Documents, Downloads,
  Music, Videos, Desktop) except at a destination a caller named. An agent
  picture tool's default destination, `OpenAbstractions` in the Pictures
  folder, is such a destination; the tool's own process writes it, and the
  runtime writes nothing in a person's folder (`backlog/PICTURES-STORAGE.md`
  ruling 2). Platform
  convention folders such as `~/.local/share` and `~/Library` hold OA's
  folders.
- **[STO-L6] Isolated root.** A runtime given an isolated root `S` MUST place
  every `user` kind under it and its short-root kinds under `S/oa`, MUST pass
  it to every provider it launches, and MUST NOT read or write the account's
  `user` roots or the machine level. A computed path over its kind's limit
  is refused with `path_too_long`; tests that start engines use a short `S`.
  Two runtimes never share one `S`.
- **[STO-L7] Backup marks.** The cache root, the `engines` folder of `D`
  and the short root's `e` folder (each the folder that holds every
  engine), and each model set
  its source can fetch again by digest MUST carry the platform's no-backup
  mark from its creation: `CACHEDIR.TAG` (https://bford.info/cachedir/) on
  every platform and the sticky Time Machine exclusion on macOS. A gated
  set, a withdrawn upload and a person's import carry none.
- **[STO-L8] Removal levels (pending the owner's D26).** Uninstall removes the
  installation and its registrations; an account's roots are removed only
  by that account's removal action, and the machine root only by an
  administrator. Under every D26 option, an account's removal leaves the
  installer's `install` and `upgrade-v1` children while an installation
  exists.
- **[STO-L9] Owner-only roots.** Every `user` and `isolated` root, and every
  child `layout` creates, MUST be created owner-only. An owner-only folder
  is a folder private to the account as identity `ID-D1` defines it, made
  and checked by its `privatedir` package: mode 0700 on POSIX; on Windows
  owned by the account with a protected DACL of the account and SYSTEM, set
  at creation. `layout` judges a root or child in this order: a relative
  path is refused (`not_absolute`); a missing folder is created; an
  existing one MUST be refused when it is a link or junction (`link`), not
  a folder (`not_directory`), owned by another account (`not_owner`), or
  writable by another account (`open_to_others`); one already owner-only
  that no other account can read is kept; any other MUST be tightened to
  that descriptor (`privatedir.Tighten`). Tightening writes the folder's
  own descriptor through a handle opened as the folder, and what the folder
  already holds keeps its descriptor, an `ID-D3` model folder included. On
  Windows a folder Administrators or SYSTEM own counts as the account's
  and is tightened, since only an administrator, such as the account's own
  elevated process, could have made it; tightening makes the account its
  owner. On macOS and Linux a root-owned folder belongs to another account,
  except for a process that runs as root. An administrator among a folder's
  writers refuses nothing, since an administrator can write every folder. A
  0.4.0 data root carries Administrators in its DACL and loses that entry
  when it is tightened. A folder whose cleaned spelling does not lie under
  the root it is made under is refused with `outside_root`. `--state-dir S` follows the rule. On macOS
  and Linux the engine socket root is a child of `$TMPDIR` or
  `$XDG_RUNTIME_DIR` only while that folder is the account's and open to no
  group or other, the check inference `INF-EL2` applies; otherwise it is
  `/tmp/oa-<uid>`. When another account holds
  `/var/tmp/openabstractions-<uid>`, tmp is
  `$XDG_RUNTIME_DIR/openabstractions/tmp` under the same check, otherwise a
  fresh 0700 folder `/var/tmp/openabstractions-<uid>-<random>`.

Locations of data whose owner lies elsewhere:

| data | location |
|---|---|
| NAS download store (`nas_store`) | named by the operator, outside STO-L1; the `config` module names its key |
| ComfyUI output folder | the ComfyUI installer's folder, or the person's choice recorded by Setup |
| ComfyUI `user` (workflows) on macOS and Linux | the application's own data folder; `input`, `temp` and `launch` are cache |
| TheNoise engine | the short root's `e/thenoise/<version>` from its next engine version |
| inventoryd digests (Linux) | the cache root; the old file is recomputable and is deleted |
| resource audit | stays in the runtime state and counts toward the logs budget |
| MCP gateway handles under an isolated root | `S/mcp-gateway` |
| extension installs | the host application's installer owns the folder |

A remote runtime's roots are its serving account's roots on the remote
host, and a client learns endpoints, handles and typed outcomes, never
paths. A headless Linux runtime answers `no_secure_store` for secrets until
its operator opts in to `file-0600`; people who share one remote runtime
are separated by the services' keys. A job's lease tokens sit with the
job record whose lease they hold, under the job store
(`abstraction-job/CONTRACT.md`).

## Outcomes

| service | call | outcomes |
|---|---|---|
| content-reader@1 | `Open` | `opened`, `not_found`, `forbidden`, `invalid`, `unsupported`, `unavailable`, `exhausted` |
| content-reader@1 | `Read` | `data`, `gap`, `forbidden`, `invalid`, `unavailable`, `changed` |
| content-reader@1 | `Close` | `closed`, `gap`, `forbidden` |
| content-reader@1 | `Missing` | `answered`, `forbidden`, `invalid`, `unavailable` |
| content-writer@1 | `Begin` | `started`, `committed`, `present`, `forbidden`, `invalid`, `conflict`, `too_large`, `busy`, `unsupported`, `unavailable`, `exhausted` |
| content-writer@1 | `Append` | `accepted`, `gap`, `forbidden`, `invalid`, `out_of_order`, `too_large`, `unavailable` |
| content-writer@1 | `Commit` | `committed`, `gap`, `forbidden`, `incomplete`, `mismatch`, `unavailable` |
| content-writer@1 | `Abort` | `aborted`, `gap`, `forbidden` |
| content-changes@1 | `Observe`/`Snapshot` | `page`, `gap`, `forbidden`, `invalid`, `unavailable` |
| inventory@1 | `List`/`Holders`/`Unheld`/`Find` | `page`, `gap`, `forbidden`, `invalid`, `unavailable` |
| content-writer@1 | `Usage` | `available`, `forbidden`, `invalid`, `unavailable` |
| content-remover@1 | `Remove` | `removed`, `not_found`, `held`, `busy`, `unsupported`, `forbidden`, `invalid`, `unavailable` |
| content-remover@1 | `Usage` | `available`, `forbidden`, `invalid`, `unavailable` |
| holds@1 | `Hold` | `held`, `unknown_target`, `conflict`, `forbidden`, `invalid`, `exhausted`, `unavailable` |
| holds@1 | `Release` | `released`, `unknown`, `forbidden`, `invalid`, `unavailable` |
| holds@1 | `Renew` | `renewed`, `unknown`, `expired`, `forbidden`, `invalid`, `unavailable` |

`evidence`: `hashed`, `named`, `foreign`, `none`. `verification`:
`unverified`. `ChangeKind`/`SourceChangeKind`: `added`, `removed` (and, on a
source, `held`, `released`, `store_changed`).

## Lending profile

`lend@2` (0.9.1, decisions/RULING-2026-12-08-storage-lending-one-contract.md) lends
stored content to a process and replaces this service.

[`lend.thrift`](lend.thrift) owns `abstraction.storage/lend@1` and its generated
types. A provider lends an inventory object to a registered model server and
keeps a reversible placement ledger. Applications reach it through the runtime,
which applies caller rights. Providers admit designated runtime programs.
The initial implementation and placement guarantees are documented in
[modelbridge's contract](https://github.com/openabstractions/abstraction-provider-modelbridge/blob/main/CONTRACT.md).
An independent provider implements the storage API without importing modelbridge.

## Model span records

**[INF-MS7] Span record.** OA's own record of an object is its `sha256:`
digest, its length and the SHA-256 of each `ChunkSize` span of its bytes,
made only when OA hashed every byte: by a fill that hashed the whole object
(INF-MS2, INF-MS8) and by the packer, which hashes the object it packs
(INF-MP6). Storage's `SpanRecords` keeps one record per digest in a folder
of the provider host's private state, bound to the span size, and is the
one place OA reads span digests from before it trusts them (INF-MP1). A
record that does not parse, names another digest or span size, or holds the
wrong number of spans is no record: the next fill hashes the whole object.
A record that could not be written leaves no record, and the fill that
made it reports the failure on its section (`Section.RecordErr`, INF-MS8).
A record is written to a `.record-` file in the folder and renamed into
place; opening the folder removes such files a killed writer left, each
over an hour old, and leaves a younger one another process is writing. The
folder is private to this account through OA's one private-folder helper,
abstraction-identity's `go/privatedir` (identity ID-D1), the same one the
engine socket root uses (INF-EL2): created with a protected DACL that allows this
account and SYSTEM, set at CreateDirectory, on Windows and mode 0700
elsewhere; a folder that is a file or a link, that another principal owns,
or whose DACL is inherited or admits anyone else (any group or other bit,
elsewhere) is refused (`privatedir.ErrNotPrivate`). The account stays the
boundary, as for the section itself (INF-MS3). The record lives with the fill and
the span size, beside the engine-file records the same host keeps (INF-F2),
and never crosses machines; `abstraction.storage` keeps the object's
identity (MEMORY-LENDING.md §2, §3).

## Model pack storage

The 2026-11-30 Storage model-file ruling governs service authority, choice,
and repair for the 0.9.0 cut. These requirements specify the existing pack
operations that Storage owns.

**[INF-MP13] Admission.** Rulings 2026-11-22 §2 (Decoding devices: proof is
paid once, never at load). A package is admitted as a representation of
file digest D once, when it enters OA's store, off the load path, and a
load trusts the admission. `Admit` takes the archive's absolute path, D,
and the archive's bytes digest when the catalogue vouches for one. It opens
the archive with other writers and deleters refused on Windows (elsewhere
the account stays the boundary), notes the file's identity (volume and file
ID and last-write time on Windows; device, inode and modification time
elsewhere) and hashes all of its bytes; a vouched digest that differs is
refused (`modelfiles.ErrDigest`) before anything is parsed. It reads the
archive through the same handle with `ReadZip`'s checks (INF-MP6) and
refuses an archive holding no file of D (`modelfiles.ErrDigest`), a file of
delta units (`errors.ErrUnsupported`; delta units stay out of 0.9.0), and
an index whose length or spans differ from OA's existing span record of D
(`modelfiles.ErrDigest`). A package with no vouched digest is decoded whole
(`Restore`); every span and the whole object must hash to the index's
spans and to D, and the index's spans then become OA's span record of D
when none exists (INF-MS7). A vouched package is not decoded and writes no
span record: its first load's first proof hashes it whole (INF-MS10).
A package OA's own pack wrote (INF-MP15) is admitted as `packed`: other
bytes than the digest the pack computed as it wrote are refused as for a
vouched package, and the package is then decoded whole as an unvouched one
is, its spans becoming OA's span record of D when none exists.
`Admit` then records the admission: the archive's bytes digest, D, the
archive's absolute path and identity, its size, the SHA-256 of its index
entry's bytes, the entry, and how it was admitted (`vouched`, `decoded` or
`packed`).
`Admissions` keeps one admission per archive and object in a folder of the
Storage's model-store state, through `privatedir` as `SpanRecords` does,
written to an `.admission-` file and renamed into place; opening the folder
removes such files a killed writer left, each over an hour old, and leaves a
younger one another process is writing, and an admission that does not
parse or names another archive or object is no admission. `FillAdmitted`
takes the archive's bytes digest and D and reads the file at the path the
admission names. Before a section exists, with `release` called once, it
refuses (`ErrNotAdmitted`) a package with no admission, a file whose
identity, size, index bytes or entry for D differ from the admitted ones,
and OA's span record of D where it differs from the admitted index. A file
replaced or written since its admission therefore loads only after it is
admitted again. It reads the archive with `ReadZip`'s checks on every load
and decodes its units as `FillZipWith` does, a `FixedDevice` included and
every escape applied, through `SpanRecords.FillAdmitted` (INF-MS10): no
hash runs on the path to the loan, and the section's proof runs after it.
A device's output reaches the same background proof, and a device is used
only after its self-test (INF-MP10). `FillOptions.Length`, when above
zero, is the object's length the caller counted the section's memory at, and
an index of another length is refused (`ErrNotAdmitted`) before a section
exists. Provider hosts load through `FillAdmitted` as INF-MP17 says.

**[INF-MP15] Pack on ingest.** Rulings 2026-11-22 §2 (Store and catalogue:
when OA packs; Decoding devices: when OA packs the file, the pack checks
every unit's digest as it writes it). A `Packer` takes a model file whose
download is proven, its absolute path and digest D, through `Proven`, and
`Run` packs the queued files one at a time in the background.
`PackOnIngest` is one attempt, and it never changes or removes the file.

- **When.** The pack waits (`deferred`) while the machine is on battery,
  while the disk of the file's volume or the package folder's volume is
  busier than `disk_busy_max` over `disk_window_ms`, while the lease reads
  held, and while another program holds the file open for writing. The
  lease is a no-yield acquire of the pack's working set on
  `lease_resource`, system `memory` (RES-L6): `ResourceLease` takes it from
  the resource service, labels it, and renews it every `watch_every_ms`,
  held between 10 ms and 10 s. It answers no yield: the working set is
  below the instrument's floor, so a yield asked of it reads unanswered and
  the book ends the lease (RES-L3). A running pack stops and waits when the
  machine goes on battery or the lease ends, in either of `WriteZip`'s
  passes, between batches of units. A rate measurement that fails also
  waits, `measure_tries` times for one file; the file then stays plain with
  its span record, and the reason is logged. Run tries a deferred file
  again after `retry_after_ms`. `packpolicy.json`
  holds these values, and `ParsePackPolicy` refuses values out of bounds.
  Readings come from resource's platform binding (RES-P1). A reading that
  fails counts as mains power and an idle disk and is logged.
- **Which files.** A file a path-reading app also uses stays plain. So do
  a file that is no safetensors or GGUF file, a file with no tensor this
  machine encodes faster than its disk reads (a quantised GGUF), and a file
  whose units all stay stored by INF-MP2 after the first pass. A plain file
  keeps OA's span record of D beside it (INF-MS7): an existing record is
  kept. Otherwise each span is copied once into a private buffer, the span
  and the whole digest are both hashed from that copy, and the record is
  made once the whole hashes to D.
- **The proof as it writes.** The file is mapped read-only through a
  handle that refuses other writers and deleters on Windows. Each of
  `WriteZip`'s two passes checks every 16 MiB span against OA's span record
  of D as the span is hashed, and the whole digest against D at the end. A
  span of other bytes stops the pass before its next batch of units is
  written. The first pass ends before any byte of the package is written,
  so other bytes refuse the pack (`modelfiles.ErrDigest`) with nothing
  written. Every encoded unit is decoded and compared before it is written
  (INF-MP2). The pack writes no span record. The packed admission decodes
  the finished package whole, and only that decode makes the record, so a
  file that changed between two reads of one pass is caught there.
  Outside Windows, and on a network share, nothing keeps other writers out
  of the file, and the decode is what proves the package.
- **Faults.** A memory fault reading the mapped file fails the pack and
  leaves the process running (`debug.SetPanicOnFault` on every goroutine
  that reads it). A fault can come from a volume that went away, a sector
  that could not be read, or a file cut short.
- **The package.** The pack writes the archive under a `.pack-` name in the
  package folder, a folder private to this account (`privatedir`), hashing
  its bytes as it writes. It renames the archive to its bytes digest
  (`<hex>.oa.zip`) and admits it as `packed` (INF-MP13). A package already
  standing under that name is admitted in place. One that no longer hashes
  to its name is OA's own damaged package, and the new package replaces
  it. Opening a packer removes the `.pack-` files a killed pack left. One it
  cannot remove is logged and left. One Packer writes in a folder.
- **The file's path.** The caller passes the path its download wrote.
  Every byte the pack reads is checked against D, and the package is
  decoded whole before admission, so the file's location bounds nothing
  about the package's integrity. The pack opens the plain file read-only
  and never changes or removes it.
- **Disk floor.** A packer given a space check asks it, before the first
  byte of a package, for the plain file's size plus the archive's index
  allowance on the package folder's volume. A refusal defers the pack. The
  runtime passes the local download floor (download DL-R45).
- **Fail open.** A pack that fails or is stopped removes what it wrote,
  admits nothing and leaves the plain file in use. Every outcome is logged:
  `packed`, `plain`, `deferred` or `failed`.
- **The plain file stays.** The pack never removes the plain file. The
  catalogue removes it once its package's fill is proven (INF-MP16).
- **Where the runtime packs.** The runtime queues each safetensors or GGUF
  file its download service proves and delivers (download DL-R51) on a
  queue of 256 that never blocks the download; a file that finds it full
  stays plain with one log line. Its packer keeps its span records,
  admissions, catalogue and packages under `models/` in the runtime's
  private state. Its lease reads what the runtime's lease book could grant
  on `memory` without a yield (`Book.Free`, RES-L6) and holds no lease of
  its own; a book that cannot answer reads held. While a pack runs, the
  book is read again every `watch_every_ms`, and the lease reads lost once
  nothing is free. A file another app than OA's own programs submitted,
  or whose app is unknown, is that app's to read by path: the catalogue
  records it as read by path (`RecordPathRead`) with no pin, hash or
  package. OA's own file also counts as read by path, and stays plain with
  its span record, while a picture app is given OA's picture-model folders
  (Setup's `model-paths.json`) or that file cannot be read: the runtime
  cannot tell at the proof where the file is linked next. A packer that
  cannot open is logged, and the queue is drained.

**[INF-MP16] Catalogue representations.** Rulings 2026-11-22 §2 (Store and
catalogue; Which copy is kept). OA's catalogue of the model files a machine
holds keeps one entry per decoded digest D, in a folder private to this
account (`privatedir`), one file per D. An entry carries D, the file's
length, whether a path-reading app uses it, and its representations, at
most 16. Each representation has a kind (`plain` or `oa-archive`), its own
bytes digest and size, its file's absolute path and identity (volume, file
ID and last-write time), and for an archive the entry holding D and the
encodings its units use beside `stored`. A plain representation's digest
is D. An archive's digest is the package's bytes digest, which differs
from D. The model contract's `representations` (MODEL-K13) are the same
words on the wire.

- **Recording.** After each `plain` and `packed` outcome the packer records
  the plain file, with the identity read while its handle refused other
  writers, and for `packed` the admitted package. A representation of the
  same kind and path replaces the older one. A failure to record is
  logged, and the outcome stands.
- **Path readers are sticky.** An entry is read by path once any copy of D
  is, and no later record clears it. A pack of D then builds no package,
  and no plain file of D is removed.
- **Reading.** An entry that does not parse, names another D, or carries a
  representation out of bounds reads as none, with one log line. The next
  pack records it again.
- **Choosing.** `Choose(D, byPath)` is the representation a loader fills
  from. A loader that hands an engine a path gets the plain file. Any other
  loader gets an archive admitted for D first, its fill being the faster
  one, then the plain file. A representation whose file is gone or holds
  another identity, and an archive with no admission at its path, is
  passed over. `FillAdmitted` checks the archive against its admission on
  every load (INF-MP13).
- **Which copy is kept.** A loader that filled D from an archive with
  `FillAdmitted` and proved the section (`Section.Prove`) reports it with
  `FillProven`. An unproven section is refused. The archive is then marked
  fill-proven, and each plain file of D is removed when all of these hold:
  - `replace_plain` in `packpolicy.json` is true. It says every loader of
    OA's chooses a representation;
  - a fill-proven archive of D is one a loader could choose now: not
    damaged, its file holding the recorded identity and, in the runtime's
    catalogue, which knows the admissions, admitted at its path;
  - no path-reading app uses D, by the entry and by the catalogue's
    path-reader check of each name of that file at that moment;
  - every name of the file is a recorded plain representation of D, and
    the file is a regular file whose size and identity are the recorded
    ones.

  The shipped policy keeps `replace_plain` off until Storage-backed model
  loads, copy checks, repair, source checks, outside-owner checks, and
  checked removal are qualified and the security review passes.

  A plain file is all its names (below, "Names of one file"): the
  recorded names sharing one identity and size are one file, removed
  together. One name a path reader reads keeps every name. Each name is
  removed only while the file holds exactly the names still to remove, so
  a name nobody recorded keeps the file and its other names. A recorded
  name that is gone leaves the entry. One that holds another file stays in
  the entry and is never removed by that record. On Windows each name is
  opened for deletion with other writers and deleters refused, checked
  through that handle (its link count included) and deleted through it. A
  file a loader holds open is a sharing violation and stays. Every plain
  file kept is logged with its reason, and a removed one leaves the entry.
  Outside Windows the parent folder is opened without following a link,
  the entry is read through that folder's descriptor without following a
  link, and the name is unlinked through the same descriptor; only a
  program of the person's account can replace the name between the check
  and the unlink.

- **Removal.** The person removes a model file from the Panel's Storage
  page (storage STO-W16). The runtime's catalogue (`Remove`) takes the
  folder's lock for that entry, as the settle pass does for each entry, so
  the two never both decide over one file: a pass after a removal finds no
  entry, and a removal after a pass finds the plain names gone and passes
  over them. Every name is checked first: an entry read by path, or a plain
  file a path-reading app reads now, refuses the removal and keeps every
  file. Each plain file then goes with all its recorded names, through the
  same checked deletion as the settle pass, and then each package. A file a
  loader holds open stops the removal there, and the entry keeps what
  remains, so the model stays loadable. The entry goes once nothing of it
  remains. Usage counts what is on disk now (`OnDisk`): each plain file
  once, whatever its names, and each package. A provider host's catalogue
  removes nothing.
- **Who removes.** A provider host opens the catalogue with `KeepPlain`:
  its `FillProven` marks the archive fill-proven and removes nothing. The
  runtime's catalogue, which holds the path-reader check, settles every
  entry with a fill-proven archive (`Settle`) when its packer opens and
  every `retry_after_ms` after that. The pass logs removals and failures
  alone; with `replace_plain` off it removes nothing and writes no line.
- **Writers in several processes.** The runtime's packer and each provider
  host write the same folder. Every read, change and write of an entry
  holds an exclusive lock on the folder's `.lock` file (`LockFileEx` on
  Windows, `flock` elsewhere) beside the process's own mutex, so no writer
  puts back an entry another changed meanwhile, the sticky path reader
  above all. Opening a catalogue removes partly written entries under the
  same lock. A record of another length than the entry is refused, and an
  entry file that stands and does not read is rebuilt as read by path.
- **Damaged packages.** A loader whose proof finds other bytes marks the
  archive damaged (`MarkDamaged`): it loses its proven fill, `Choose`
  passes it over, and the settle pass never counts it, until a pack records
  the package again under another identity.
- **Recorded path readers.** Beside another app's download and a picture
  app's use of OA's folders (INF-MP15), OA's own loaders that read a file by
  path record it (`ReadsByPath`, INF-MP17). The record is made when the
  file is placed, before any launch, and again at each load:
  - the model host's `models install` records each file of a video set
    sd-server reads, proved where it lies, under its pin;
  - the model host, when it is made, records each allowlisted chat model's
    file, its vision projector and each placed video file. These are not
    proved there, so none is recorded under a digest of its own:
    `RecordPathReadOf(path)` records each entry one of whose plain files
    is that file, by path or file identity (a hard link), and a file no
    entry holds records nothing;
  - each llama-server load records a pinned model under its pin after the
    launch proved it, and an unpinned model and a projector by identity;
  - the PyTorch provider without sections records each file a load holds
    and proves where it lies.
- **`RecordAdmitted`** records a package `Admit` admitted from the NAS, a
  peer or a mirror as an archive representation of its object, once the
  file is checked against its admission as `FillAdmitted` checks it.
- **Other programs' folders.** The runtime's path-reader check counts a
  plain file as read when, at the moment of removal, any of these holds:
  - a picture app is given OA's picture-model folders (Setup's
    `model-paths.json`);
  - the file lies in a local store the storage inventory reads for
    another program: a chat-model runner's store, the Hugging Face cache,
    a picture app's models tree, an extra root;
  - the file lies in one of Setup's own stores (`oa-catalogue`,
    `oa-picture`, `oa-chat-<24 hex>`) that a model host entry serves a
    model from, by the entries read at that moment;
  - the file lies in a folder a live kept application publishes as an
    entity of the App Model kind `model_folders`, read through `app_read`
    (architect ruling 2026-11-24 item 49.4). Each entity's properties name
    one absolute folder as `{"path": "<folder>"}`. An application opts in by
    declaring the kind in its served description. The runtime parses no
    application's configuration file. A folder on no local volume (a UNC or
    device path) is left out with one log line and never opened;
  - a link or junction inside any of those folders, or inside a folder
    such a link reaches, resolves to the file or to a folder holding it;
  - a link in the model bridge's ledger (`lend@1`) is that file.

  The file and each folder are compared by their handles' final paths,
  through every link and junction on the way. Setup's own stores hold OA's
  own downloads, which OA's loaders choose a representation of; they count
  only through the readers above. A file that lies outside OA's own model
  folders, the runtime's job store and Setup's own stores by the
  composition read at that moment, counts as read whatever the readers
  above say: `LinkResult` names a download in whatever folder OA's program
  asks for, such as an engine's own folder, and an engine OA's loaders do
  not serve reads it there by path. Every reading that fails counts the file
  as read, with one log line: the time before the runtime's inventory is
  first read; a composition that left out a declared source or a store a
  source declares and the person did not grant (`inventory.provide`),
  answered a store from an earlier observation or names a local store with
  no folder;
  model host entries that cannot be read (every Setup store then counts);
  an application that declares `model_folders` and does not answer its
  read within the runtime's bound (ten seconds) with a page, publishes an
  entity with no absolute folder, or publishes more than 1,024 folders (4,096
  for every application together); a final path or a link that cannot be
  read; folders holding more than two million entries; and a lend ledger or
  lent link that cannot be read. One reading of the links in the folders
  serves the checks of one removal pass, at most a minute; each pass reads
  them afresh. Each pass reads the applications' `model_folders` before it
  takes the catalogue's lock, and that reading, its failure included, serves
  the checks for at most a minute. Applications are asked only about a file
  in OA's own folders.
- **A plain file that left.** A load that cannot fill a section from the
  package after the plain file left still loads. `RestorePlain` decodes
  the admitted package again into a new plain file where the file was
  placed: through a handle that refuses other writers on Windows, every
  span and the object hashed against the package's index as the bytes
  pass, under a temporary name in that folder, and given its name only
  once complete, by a hard link or, on a volume without them, a move that
  never replaces (Windows), so no standing file is ever replaced. The
  folder's volume must hold the file and 2 GiB beside it, or what the
  loader's `CheckSpace` asks. The file comes back open through a handle
  that refuses other writers on Windows and is checked to hold the file the
  restore wrote; a host lends that handle. The catalogue then records the
  file as read by path, and it stays. A decode that finds other
  bytes marks the package damaged. A package marked damaged is never
  decoded into a plain file (`ErrNoPackage`): its model loads from the
  download archive, which reaches the NAS, or the person downloads it
  again. A restore partly written by a killed process is removed by the
  next restore in its folder once it is six hours old. The PyTorch provider
  restores a file on an engine without sections and when the memory count
  refuses the package's section (abstraction-provider-pytorch PYTORCH-T12).

- **Names of one file.** Setup's downloads land in the runtime's job store
  and are hard-linked into Setup's model folders (`LinkResult`, JOB-A17).
  The job service keeps its own name while another name stands (JOB-A11),
  so the file has two names. The runtime's job service tells the runtime of
  each name `LinkResult` makes (`Provider.SetResultLinked`), and the
  runtime records a name of a safetensors or GGUF file in its catalogue
  (`RecordName`): every entry one of whose plain files has that file's
  identity and size gains a plain representation at that name. A name
  linked before its file's pack recorded the entry waits, at most 256 of
  them, and is recorded after the next pack result; a name that finds the
  queue full, or is pushed out, stays unrecorded, and its file keeps every
  name. The removal above takes the job store's name and Setup's name
  together, and the job's result then reads as lost (JOB-A10). The disk
  holds the package alone.
- **Listing.** The runtime tells its router, beside what the storage
  inventory holds, each object of its catalogue that `Choose` answers with
  an admitted archive and one of whose admitted archives a loader's fill
  proved, the archive the settle pass counts (`Catalogue.Packaged`): store
  `oa-models`, the object's digest, `hashed` evidence, since the proof
  hashed the whole object. The name `oa-models` is the runtime's own: a
  declaration that names it, as an inventory source's store or a
  file-backed store, has that store refused with one log line, so no
  program stands in for OA's packages in the listing. A recipe naming the object by digest
  stays installed (ROUTE-E1) once its plain file left, and its model stays
  listed and offered. A package no loader filled, such as one of a model an
  engine reads by path, lists nothing; the plain file is removed only after
  a proven fill, so no model loses its listing. A package `Choose` passes
  over (damaged, gone, changed or no longer admitted) lists nothing, and
  its model then leaves the listing until a plain file or package of it is
  held again. Setup counts a picture model file as placed while it lies in
  OA's picture folder at its pinned size or OA's model store holds such a
  package of it, read through `OpenLoader` (`Loader.Packaged`), so its
  PyTorch registration keeps serving the set. With a model store Setup
  cannot read, Setup counts the sets on disk, keeps each set the
  registration serves and logs one line; an isolated Setup home reads no
  model store. A set whose files are packages keeps the provider's earlier proof
  of where it lies across an engine update (`pytorchd models install`
  reads only files on disk).

  The shipped 0.9.0 policy sets `replace_plain` to false. With that policy,
  automatic settling keeps every loose file.

  Open item: a real memory lease for the
  runtime's own pack, in place of its read of `Book.Free`, needs an
  architect ruling on a hold right on `memory` for the runtime's own
  program.

**[INF-MP17] Loading from packages.** Rulings 2026-11-22 §2 (Decoding
devices: a load decodes and lends at once; Loans; amendment to loading
ruling A4). A provider host loads model files through OA's model store,
the folder the runtime's packer writes under its private state
(`modelplace.ModelStoreIn`, `models/`: `spans`, `admissions`,
`catalogue`, `packages`, `modelpack.Folders`). `OpenLoader` opens it, and
a store with no catalogue folder yet is `ErrNoStore`: the host then loads
every file from where it is held, with one log line. The loader's
catalogue is opened with `KeepPlain`.

- **Choosing.** `Package(D)` is the admitted archive a host whose engine
  receives bytes as a loan fills D from (`Catalogue.Choose`). With none,
  the host loads the plain file, and the loader logs why: no entry, no
  package, a package gone, changed or not admitted, or a package whose
  proof found other bytes in this process.
- **Filling.** `Fill` fills the section through `FillAdmitted` with the
  loader's `DeviceChoice`, by the decode policy its profile names
  (INF-MP14), and the object length the host counted the section at. No
  hash runs on the way, and the section is lent at once with `Proven`
  false. That holds for a package with a proven fill on this computer. A
  fill from a package with none is checked beside the fill on the bytes it
  places: each span against the index as soon as its bytes are final,
  whichever processor or card decoded them, and the whole object against
  its digest in order, with no read from disk and no wait in the fill. A
  call that read its loan holds its terminal state until the check's
  outcome arrives on the ended pipe (STO-L10).
- **Proving.** The host calls `Prove` before it lends the section. Prove
  takes a hold on the section (`Section.Hold`) at once, so an engine that
  copies the bytes and releases its loan leaves the proof its section,
  and the section is freed when the proof ends (INF-MS5). The proof runs
  on a thread in Windows' background processing mode, one at a time per
  loader. On battery the proof is deferred to the next fill and the hold
  ends. A proof that finds another running lets its section go at once and
  waits for a proof from disk: once the running proof ends, each waiting
  package is checked against its admission and decoded whole on one
  background-mode worker (`Restore`), every span and the object hashed, and
  OA's span record written when none exists. A proven fill, from a section
  or from disk, is reported to the catalogue (`FillProven`). Bytes of
  another digest, or units that do not decode, mark the package damaged in
  the catalogue (`MarkDamaged`), which every loader then passes over, and
  the host restarts the section's borrowers on a fill from the plain file.
  A read the operating system failed proves nothing either way, and the
  next fill proves the package again. The PyTorch provider's next fill waits for the engine's loan of the
  section before it, never for its proof.
- **Path readers.** A host whose engine reads a file by path calls
  `ReadsByPath(D, path)`: the catalogue records the file as read by path
  once, and the loader logs when it passes a package over.
- **Regions.** `AdmittedRegion` opens an admitted entry of stored units
  alone as a region of the package file: the handle refuses other writers
  and deleters on Windows, the units must be the object's bytes in order,
  and OA must hold its span record of D (`ErrUnrecorded` otherwise; an
  encoded entry is `ErrEncoded`). The package file must lie on a local
  volume, by its path and, on Windows, by its handle's final path through
  any link or junction (`fileid.LocalPath`; `ErrNotLocal` otherwise): a
  file on a network share can change from another machine under a loan
  made with no hash. A host that lends a region calls `ProveRegion`: the
  package is checked against its admission and its entry hashed whole from
  disk after the loan, on the loader's one background-mode proof worker,
  deferred on battery. A proven region is reported with `FillProven`, and
  other bytes mark the package damaged and restart the region's borrowers,
  as a section's proof does. It is the `file-fd` loan of a STORED entry
  (macOS rulings A2). No engine OA launches takes it yet: the PyTorch
  engine takes a model file's bytes at offset zero alone, so a STORED entry
  is filled into a section as an encoded one is.
- **Hosts.** The PyTorch provider fills each model file it lends as a
  section from its admitted package when the store holds one, and serves a
  file missing where it was placed from its package before the download
  archive (abstraction-provider-pytorch PYTORCH-T12). A file missing where
  it was placed whose section cannot be made is decoded again into its
  plain file (`RestorePlain`, INF-MP16). The model host's engines read
  files by path (MODELHOST-L1): their files are recorded when placed and
  at each load (INF-MP16, "Recorded path readers"), and the memory binding
  of a section it fills reports `Proven` beside its chunk digests
  (abstraction-provider-modelbridge MODELBRIDGE-L19).

## Model loans

`lend@2` (0.9.1, decisions/RULING-2026-12-08-storage-lending-one-contract.md) lends
stored content to a process and replaces this service.

[`loan.thrift`](loan.thrift) owns `abstraction.storage/loan@1` (architect
rulings 2026-11-23, A1 to A7). A loan lends a model, named by its storage
manifest id, to an engine an engine provider is about to launch. The lender
decides where the bytes come from; files, packages and sections stay
lender-internal. Model residency (`oa:residency`, provider kit "Model
residency", KIT-MR1..KIT-MR8) is the lender OA ships.

- **[STO-N1] The lent object.** A `Loan` names one model by manifest id and
  carries its entries by manifest role (`weights`, `projector`,
  `weights.config`, `template`) as `Part`s. A part's `digest` is its
  `sha256:` digest and `length` its size in bytes.
- **[STO-N2] Deliveries.** A part is one of the STO-D5 kinds. A `mapping`
  part names a read-only object by `handle` with its `backing`: a sealed
  pagefile-backed `section` (Windows), a sealed `memfd` (Linux) or a
  read-only `file` region; its bytes are `offset` to `offset + length`, and
  `writable` is false. A `device` part names an exportable device-memory
  handle of a stated `device` type. `bytes` and `promise` are declared and
  refused until built.
- **[STO-N3] Who borrows.** `Borrow` is gated by `abstraction.storage/borrow`
  on resource `model:<manifest id>`. The runtime installs exact rules for
  shipped engine providers, and `residencyd` asks Rights for the authenticated
  borrower before lending. An exact Block reads `not_permitted` with the
  Rights `RefusalDetail`. A foreign account reads `forbidden`. The lender
  answers handles duplicated into the borrowing process. The borrower
  passes them to the engine it launches
  through supervision's handle list (FAC-P1). No application receives a
  handle.
- **[STO-N4] How an engine receives a loan.** The engine's model argument is
  `oa-loan:<N>`, where `N` is an inherited read handle. The generated
  receiver (`idl/LANGUAGE.md` DEF-A14) reads one encoded `Loan` of at most
  `max_loan_bytes` (65,536) from it, closes it, decodes it, checks each
  `mapping` part against its handle and maps it read-only. It answers each
  role's bytes. Every refusal after the decode closes every handle the
  document names, the lease included.
- **[STO-N5] The lease.** `lease` is the engine's end of the loan's lease
  pipe (provider kit KIT-MB4). The engine closing it, by release or exit,
  ends the loan; `Return` ends it from the borrower's side. The lender keeps
  the holding after a loan ends while memory allows (STO-D6).
- **[STO-N6] Handles stay local.** `handle` and `lease` carry
  `local="handle"`: values in one process on one machine, never sent to
  another machine. A remote runtime runs its own lender.
- **[STO-N7] Device parts.** A loan of a model held in device memory carries
  for role `weights` one `mapping` part for the whole object and one or more
  parts of the same role with `delivery` `device`, a `device` type and no
  `backing`. Each device part names one exported allocation, which holds
  bytes `offset` to `offset + length` of the role's object from its own byte
  0, in the coordinates of that role's mapping part. Device parts of a role
  ascend by `offset`, are disjoint and lie inside the mapping part's length;
  gaps are allowed. A device part's `digest` is the `sha256:` of its own
  bytes, as STO-N1 states for every part. `writable` follows architect
  ruling 2026-11-24, 4c. A loan carries 1 to 128 parts. The generated
  receiver refuses a device part that breaks this rule with `bad_value`
  (`Part` annotation `device_span`, `idl/LANGUAGE.md` DEF-A14).
- **[STO-N8] The borrower names its lease.** `Borrow`'s `resource_lease` is
  the borrower's own `abstraction.resource` lease for the engine it is about
  to launch, empty for none. Lease ids are listed in `Table`; the lender
  confirms from a `Table` read that the lease's holder is the borrowing
  program before it records the lease in a lease group (`AddBorrower`,
  RES-L11; architect ruling 2026-11-24, 4a).

## Lending

[`lend2.thrift`](lend2.thrift) owns `abstraction.storage/lend@2` (architect
ruling 2026-12-08, storage lends stored content to a process). It is its own
definition beside `lend.thrift`, because a definition holds one received
document and `lend.thrift` keeps `lend@1` as written.

- STO-L1. `Lend(store, object, program, accepts, devices, resource_lease)`
  lends stored content to one process. `store` and `object` name it as
  `lend@1` does: a manifest id, the store's name for a manifest, or an object
  locator, and never a path. A manifest is lent as one part per entry, by
  role; one object is lent as one part. `program` is the holding process's
  program in the holder vocabulary.
- STO-L2. Each part uses the first delivery in `accepts` the lender can make,
  or the call answers `no_acceptable_delivery`. `stream` is a
  `content-reader@1` stream; `mapping`, `device` and `promise` keep `loan@1`'s
  meaning; `link` and `copy` place the file in the program's own folder and
  carry `path`.
- STO-L3. The process reads its `Loan` from an inherited handle named
  `oa-loan:<N>`, at most `max_loan_bytes`, through OA's generated code. The
  document keeps `loan@1`'s names except `object` for `model`, the new
  `store` and `program`, and `stream` for `bytes`.
- STO-L4. The loan is held by the process holding the lease handle; its exit
  or `Return` ends it. `Return` removes any link or copy the loan placed and
  leaves the source.
- STO-L5. Model residency (`oa:residency`) serves `lend@2` on its endpoint
  beside `loan@1`, from one ledger. In 0.9.1 it lends `mapping` and `device`
  parts of a manifest named by its manifest id; `link` and `copy` read
  `no_acceptable_delivery` until modelbridge's placement code moves under it.
  Rights check it as `loan@1` until the security review folds
  `abstraction.storage/borrow` into `abstraction.storage/lend`.
- **[STO-L10] A promise part.** A `promise` part is a device part still
  being filled. Its `ready` is the read end of a pipe whose only write end
  the lender holds: one byte means filled, end of file means the part will
  never arrive and the loan has ended. The process reads none of the part
  before the byte. Before the byte, every byte the process can reach is zero
  or the part's own. The lender makes a `promise` only when `accepts` lists
  it, and only for a part it is still filling. A `promise` part's `digest`
  is the digest of its role's object, the value of that role's `mapping`
  part; every other part's is that of its own bytes (STO-N1). The lender
  proves the filled bytes alongside the fill and after it, and loading never
  waits for that proof (STO-L11 carries the outcome). A borrower reads a `promise`
  part's kind as "proof pending". Every other delivery's bytes were proven
  before the loan. A borrower that receives `d` on the ended pipe of a loan
  with a `promise` part ends every call that read that part as failed with
  detail `part:proof_failed`, drops what it computed from the part, and
  returns the loan. A call that read a loan whose `proven` is false holds
  its terminal state until the loan's ended pipe carries a release byte, a
  cause byte or end of file (STO-L11).
- **[STO-L11] The ended pipe.** `LendResult.ended` is the read end of a pipe
  whose only write end the lender holds. One byte, `d` or `r`, then end of
  file means the lender ended the loan; end of file alone means the lender
  exited. The caller keeps it and passes it to no other process. On a loan
  with `proven` false the lender writes one release byte before any cause
  byte: `p` when every lent byte matched its digest or when a span record
  of the object holds the file's binding, and `u` when its proof stopped
  without an outcome. The pipe stays open after it. While a borrower's call
  waits for that byte, the proof runs at normal priority. On battery the
  lender writes `u` at once. A restarted lender
  adopts no loans; a borrower whose ended pipe reached end of file gets a
  new pipe with its next Lend.
- **[STO-L12] A loan that wants no holding after it.** A `Lend` with
  `give_up_after` true marks its loan as wanting no holding after it. When
  such a loan ends, the lender gives the holding up once its proof has
  ended, provided every loan of the holding since it was placed carried the
  flag and no loan is in force, no borrow is reserved and no borrow waits
  for its fill. Otherwise the holding is kept as it would be without the
  flag.
- **[STO-L13] One stored object by its digest.** Model residency also lends
  one stored object named by its sha256 digest. When the caller may not
  borrow `model:<digest>`, residency takes the stored manifests that list an
  entry of that digest and that the caller may borrow, without raising a
  question, preferring one it holds in memory, and lends that entry as the
  one part, from that manifest's holding. The loan's `object` is the digest
  Lend received. When no such manifest exists, the answer is the one a
  manifest id the caller may not borrow gets.

## Bounds

Reader: 32 handles globally, eight per subject, 32 active framed
connections, 1 MiB control frames, 1..65536 bytes per read, 30 idle seconds
to expiry, a one-second sweep. Writer: 16 uploads globally, four per
subject, 256 request records, 1..65536 bytes per `Append`, 30 idle seconds
to expiry, identities retained ten minutes past their last `Begin` or
result. A `Begin` beyond the 16 global or four per-subject uploads waits, in arrival order, until an upload ends by commit, `Abort`, a mismatch or expiry, and answers `exhausted` when the caller's time ends first; one subject never holds more than four of the 16 uploads, so other subjects still find places. The 256 request records stay a refusal. Changes: capacity default 4096 entries, interval default one
second, at most 16 concurrent `Observe` waiters, `wait_ms` 0..30000. List:
at most eight snapshots, each 30 idle seconds. Inventory: at most 65536
records per composition, at most eight compositions, each 30 idle seconds.
Retention: low free space is 15% of the file system capped at 4G; the
collector runs daily and under that pressure; `tmp_max_retention` defaults
`10d`; `logs_max_use` defaults 10% of the file system capped at 4G. Request
input: 512 head bytes at publication, records of at most 64 KiB per digest,
a sweep once a minute.

Write guard (`STO-W14`, `STO-W15`): the runtime's floor is the smaller of
1 GiB and 2% of the volume; the person's budget is read at most every five
seconds; the record of who committed what holds at most 16384 objects, each
attributed to at most eight programs, in at most 4 MiB. Operator usage lists
at most 256 programs. Declared holds: at most 4096, released and expired
ones kept 24 hours.

## Divergences

- **`Local.Path`.** This optional direct-provider interface is an explicit
  local-binding extension. It projects that provider's own reference to a
  path on the same machine; `Store` does not imply it. The path is a
  machine-local reference, and authority stays with the caller's existing rights.
- **Lend's `link`.** `Lend.link` is an explicit local-binding extension
  describing the placement in the serving engine's directory. It is an
  absolute path on that machine, valid only there; access to it stays with
  the lending profile. The source remains named by its store and object; see
  [Lending profile](#lending-profile).
- **STO-R10.** Mutation detection is advisory, not an immutable snapshot:
  same-size writes with restored metadata may evade it. A content-addressed
  store that guarantees immutability by construction is the usual pattern;
  this service departs from it and leaves final hash verification to the
  caller.
- **STO-R7.** A digest is an identifier this service returns, not proof of
  the bytes behind it: a caller that requires byte integrity verifies the
  assembled digest itself, rather than trusting the name the way a fully
  content-addressed store's own guarantee would let it.
- **STO-T4.** Android's own `cacheDir` deletes by age with no in-use
  exemption and tells the app to check existence before every read
  (`research/storage-classes/PRIOR-ART.md` §11). This collector never
  removes a `cache` object an open handle or live upload names; Android's
  guidance does not carry over.
- **`Reserving.Reserve(digest)`.** The canonical-digest bound of 1..128
  bytes holds in prose and in the provider's check, and `storage.thrift`
  declares no length on it, since that needs a refusal renumbering this
  frozen definition does not take.

## Content transfer (not built)

`abstraction.storage/content-transfer@1` delivers an object's bytes as a
typed reference (VISION 2026-09-15; designed in
`research/feedback-archive-2026-09-24/result-transfer-by-reference.md`;
architect ruling 2026-11-12). No service answers it yet. The rules below
state what a fill, its proof, its seal and the `mapping` kind mean wherever
OA builds them; the provider kit's `modelfiles` is today's one
implementation, for engines OA launches (provider kit CONTRACT.md INF-MS1..
INF-MS9, KIT-MB1..KIT-MB6).

- **[STO-D1] Sources.** A fill reads from a storage `Ref`
  (`storage.thrift`), bytes located in the store that issued it, or from a
  promise, bytes requested: a download request (`request.thrift`) or a want
  the inventory records (`content.thrift` `Dangling`), naming the digest
  and size. A reference the store does not find is a promise. Which
  reference or promise serves a digest is a later design; a fill reads the
  one its caller names. A fill from a promise is not built.
- **[STO-D2] Fill.** The bytes are placed in an unnamed memory object the
  filling process owns: a pagefile-backed section on Windows, a `memfd` on
  Linux. No file is written. The object's whole size is counted on
  `abstraction.resource` before its pages are touched. A download archive
  entry (abstraction-download DL-R44) is a located source like any other:
  its bytes are copied into the object and proved, and no engine maps or
  reads the archive file in place.
- **[STO-D3] Prove.** Every byte placed is hashed. The object is lent only
  when the SHA-256 of all its bytes equals the digest, or, for an object
  OA hashed whole before, when every span's SHA-256 equals OA's own record
  of the object. A mismatch frees the object. A stream that exposes bytes
  before the fill ends exposes only spans proved against a chunk manifest
  OA trusts; it is not built.
- **[STO-D4] Seal.** After the proof no writable view of the object exists,
  and no process can make one: on Windows the section carries the protected
  descriptor `D:P(A;;0x5;;;OW)` and every handle to it maps for reading
  only; on Linux the `memfd` carries `F_SEAL_WRITE`, `F_SEAL_GROW`,
  `F_SEAL_SHRINK` and `F_SEAL_SEAL`. The proof holds for the object's
  lifetime.
- **[STO-D5] The mapping kind.** A delivery's kind is one of `bytes`,
  `mapping`, `device` and `promise`; the caller lists the kinds it accepts
  in order and receives one of them or a typed refusal, never another. A
  `mapping` is a read-only descriptor of a sealed object with its length
  and digest. An engine OA launches receives it as a model bytes URI
  (provider kit KIT-MB1); another verified process receives it duplicated
  into that process, which is not built.
- **[STO-D6] Release.** A mapping is held until its receiver releases it or
  exits (provider kit KIT-MB4); the object is then freed, or kept while
  memory is free under the residency rules, and its count on
  `abstraction.resource` ends with it.

## Not built

The remote form: an application reaching this service on another machine's
runtime has no binding; no remote `content-reader@1` or `content-writer@1`
exists, and a delegated request carries only digests (`abstraction-inference`
INF-V3). When it is built, a remote receiver MUST refuse every request that
needs a person with the outcome `forbidden` ([Outcomes](#outcomes)) and the
reason "no person reachable on this runtime", until remote questions exist. A forwarded caller is the forwarding runtime's
certificate subject; the agent behind it is an unverified label.

The runtime's enablement of `content-changes@1`: `openabstractions` sets no
`StorageChangesPolicy` on its host, so no runtime calls `EnableChanges`
([Changes](#changes)).

`Manifests` (`abstraction.storage/manifests@1`, `Describe`/`Publish`),
`Holds` (`abstraction.storage/holds@1`, `Hold`/`Release`/`Renew`) and
`ContentRemover` (`abstraction.storage/content-remover@1`, `Remove`) have a
generated codec and wire-level client in every language and no server, no
facade resolve method and no rights catalogue action. `Holds` is `STO-W1`'s
own dependency: until it exists, no committed object is a removal candidate
by class, because a class declared at `Begin` would be an unverifiable
claim. `InventorySource` is served by the sibling layer
`abstraction-storage-over-local-stores`; see its own
[CONTRACT.md](https://github.com/openabstractions/abstraction-storage-over-local-stores/blob/main/CONTRACT.md).

Amended by `STO-W16` and `STO-I10` (2026-11-23).

Locations: `layout` resolves, creates and checks every root, and the
`config` module's Go machine reader applies its `STO-L4` check. The modules that still compute
their own folders are listed with their owners in
`scripts/layout_sites.allowlist` and move to `layout` with the one-way
migration of their records. Not built yet: the reason in the `config`
module's provenance (`STO-L4`), the Windows installer taking ownership of
the machine root,
providers receiving their roots as launch flags (`STO-L2`), the runtime's
refusal when a second installation's runtime finds the account served, and
the removal levels (`STO-L8`, pending D26). The Python reader
(`abstraction-config/python/abstraction_config.py` and ComfyUI's vendored
copy) still checks the owner of the file and its folder only, and on
Windows no writers: a file Administrators own that Users may change is read
there and ignored by the Go reader until the 0.8.0 plan's W1-09, which owns
that reader, applies `STO-L4`.
