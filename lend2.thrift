namespace * abstraction.storage.lend2
include "../abstraction-rights/rights.thrift"
// The residency provider lends stored content, a model's parts, to an engine
// process as handles; the process reads a part once it holds the loan, and a
// promise part once that part's ready pipe gives its byte.
// Storage lending, lend@2. Its own definition beside lend.thrift because a
// definition holds one document struct and lend.thrift (frozen) already names
// LendResult; the wire name continues lend.thrift's service.
encoding json { escape="minimal" indent="2" map_keys="utf8-bytes" numbers="integer-decimal" opaque="verbatim" terminator="newline" duplicate_keys="refuse" depth_limit="64" }
refusal {
 1: malformed(stage="grammar")
 2: bad_string(stage="grammar")
 3: number_spelling(stage="grammar")
 4: wrong_type(stage="grammar")
 5: depth_exceeded(stage="grammar")
 6: duplicate_key(stage="grammar")
 7: duplicate_field(stage="structure")
 8: unknown_field(stage="structure")
 9: missing_field(stage="structure")
 10: bad_enum(stage="structure")
 11: bad_value(stage="structure")
 12: trailing_bytes(stage="document")
}

// lend@2 (storage CONTRACT.md "Lending"; architect ruling 2026-12-08,
// decisions/RULING-2026-12-08-storage-lending-one-contract.md). Storage lends
// stored content to a process. lend.thrift keeps lend@1, its wire and its text.
// The process reads its Loan from an inherited handle named oa-loan:<N>.
const list<string> lending_error_codes = ["caller_unavailable", "identity_required"]
// The largest encoded Loan a process reads from its oa-loan handle.
const i32 max_loan_bytes = 65536

typedef string Role(length="1..128",pattern="ascii_lower_token")
typedef string Digest(length="71..71",pattern="ascii_lower_token")

// Delivery is how a process receives one part: stream (a content-reader@1
// stream), mapping (a read-only mapping of a sealed object), device (an
// exportable device-memory handle), promise (the part's memory is lent before
// its bytes have arrived), link (a
// link placed in the program's own folder) or copy (a copy placed there).
enum Delivery { 1: stream 2: mapping 3: device 4: promise 5: link 6: copy }(unknown="refuse",reader="act")
// Backing is the object a mapping part's handle names: a sealed
// pagefile-backed section (Windows), a sealed memfd (Linux), or a read-only
// file region. The generated code that reads a loan checks it against the handle.
enum Backing { 1: section 2: memfd 3: file }(unknown="refuse",reader="act")
// DeviceHandle is the type of a device part's handle.
enum DeviceHandle { 1: vk_nt 2: vk_fd 3: hip_ipc 4: cuda_vmm 5: d3d12_heap 6: dmabuf 7: metal_shared }(unknown="refuse",reader="act")
// Residence says where the lender holds the lent bytes.
enum Residence { 1: stored 2: memory 3: device }(unknown="grant",reader="display")
// LinkType says how a link part reaches the program's folder.
enum LinkType { 1: symbolic 2: hard }(unknown="refuse",reader="act")

struct Part {
 1: required Role role
 2: required Digest digest
 3: required i64 length(range="1..9223372036854775807")
 4: required Delivery delivery
 5: optional Backing backing(omit="absent")
 6: optional DeviceHandle device(omit="absent")
 7: required i64 handle(local="handle",range="0..9223372036854775807")
 8: required i64 offset(range="0..9223372036854775807")
 9: required bool writable
 10: optional string path(omit="absent",local="path",length="1..4096",pattern="no_control")
 11: optional LinkType link_type(omit="absent")
 12: optional i64 ready(local="handle",omit="absent",range="0..9223372036854775807")
}(unknown_fields="refuse",map="handle offset length backing",map_when="delivery=mapping",map_readonly="writable",map_key="role",device_span="role",map_ready="ready promise",doc="One part of the lent content: one manifest entry, by its role, or the one object lent. digest is the part's sha256: digest. A promise part's digest is its role's object's, the mapping part's value; its bytes are offset..offset+length of that object, and their own digest exists only after the fill. length is its size in bytes. handle is a per-process operating-system handle in the holding process: a HANDLE value on Windows, a file descriptor elsewhere, never meaningful in another process or on another machine. A link or copy part carries handle 0 and reads its bytes from path. A mapping part carries backing and no device; its bytes are offset..offset+length of the object handle names, and writable is false. A device part carries device and no backing. A promise part carries device, no backing, and ready. ready is the read end of a pipe, passed like handle; present on promise parts only. The lender writes one byte when all bytes of this part are in place. End of file without a byte means they will never come. Read nothing of the part before the byte. The byte says nothing about the digest check, which may still be running. The process needs no timeout: if the lender dies, the pipe ends. A link or copy part carries path, the file the loan placed in the program's own folder, and a link part carries link_type. The generated code checks every mapping part against its handle before the process reads a byte.")

struct Loan {
 1: required string id(length="1..64",pattern="ascii_name")
 2: required string store(length="..128",pattern="no_control")
 3: required string object(length="1..256",pattern="no_control")
 4: required string program(length="1..128",pattern="no_control")
 5: required list<Part> parts(length="1..128")
 6: required i64 lease(local="handle",range="0..9223372036854775807")
 7: required Residence residence
 8: required bool proven
}(document="true",unknown_fields="refuse",receive="65536",doc="One loan of stored content to one process. id names the loan and is what Return takes. store and object name the lent content as Lend received them, with object resolved to the manifest id when the store publishes one. program is the holding process's program in the holder vocabulary. parts are the manifest's entries by role, or the one object. lease is the process's end of the lease: the process closing it, by release or exit, ends the loan. residence says where the lender holds the bytes; proven is true when every lent byte matched its digest. A process receives the encoded Loan through an inherited read handle named oa-loan:<N>.")

enum LendOutcome { 1: lent 2: already_lent 3: unknown_object 4: link_refused 5: no_acceptable_delivery 6: busy 7: not_permitted 8: forbidden 9: invalid 10: unavailable }(unknown="refuse",reader="act")
struct LendResult {
 1: required LendOutcome outcome
 2: optional Loan loan(omit="absent")
 3: required string detail(length="..512",pattern="no_control")
 4: optional rights.RefusalDetail refusal(omit="absent")
 5: optional i64 ended(local="handle",omit="absent",range="0..9223372036854775807")
}(unknown_fields="refuse",doc="loan is present exactly for lent and already_lent. Its handles are values in the calling process, duplicated there by the lender; the caller passes them to the process it launches. detail is display-grade text naming the refused case, never a path; it is empty for lent. refusal carries the Rights decision for abstraction.storage/lend when one was refused. ended, present with loan, is the read end of a pipe whose only write end the lender holds (STO-L11): one cause byte, d for damaged bytes or r for a Return or a ledger end, then end of file means the lender ended the loan; end of file alone means the lender exited. Before its cause, a loan with proven false carries one release byte: p, proven or trusted by its bound record, or u, released unproven. The caller keeps ended and passes it to no other process.")

enum ReturnOutcome { 1: returned 2: unknown 3: not_permitted 4: invalid 5: unavailable 6: forbidden }(unknown="refuse",reader="act")
struct ReturnResult {
 1: required ReturnOutcome outcome
 2: required string detail(length="..512",pattern="no_control")
}(unknown_fields="refuse",doc="returned means the loan has left the ledger, its lease is closed on the lender's side, and any link or copy it placed is gone with the source untouched. unknown is a loan no ledger row names, including one already returned or ended by the process's exit. detail is display-grade and empty for returned.")

enum LoansOutcome { 1: page 2: not_permitted 3: invalid 4: unavailable 5: forbidden }(unknown="refuse",reader="act")
struct LoanPage {
 1: required LoansOutcome outcome
 2: required list<Loan> loans(length="..64")
 3: required string continuation(length="..256",pattern="ascii_name")
 4: required bool complete
}(unknown_fields="refuse",doc="One page of the caller's loans in force, oldest first, with their handles as they were lent. complete means the ledger is exhausted; otherwise continuation is nonempty. Refusals carry no loans, an empty continuation and complete false.")

service Lending {
 LendResult Lend(1:string store(length="..128",pattern="no_control"),2:string object(length="1..256",pattern="no_control"),3:string program(length="1..128",pattern="no_control"),4:list<Delivery> accepts(length="1..6"),5:list<DeviceHandle> devices(length="..7"),6:string resource_lease(length="..128",pattern="no_control"),7:optional bool give_up_after(omit="absent"))(idempotent="false",doc="Lend stored content to the process the caller is about to launch or already supervises. store and object name the content: a manifest id, the store's name for a manifest, or an object locator, and never a path; an empty store takes any store holding a content-addressed object. A manifest is lent as one part per entry, by role; one object is lent as one part. program names the holding process's program in the holder vocabulary. accepts lists the deliveries the process takes, in order of preference; each part uses the first one the lender can make, or the call answers no_acceptable_delivery. devices lists the device handle types the process imports. Gated by abstraction.storage/lend on the object and the program. Content no store holds is unknown_object; busy is a holding being filled for another caller past the caller's deadline. give_up_after true says this loan's borrower needs the holding no longer than the loan. When the loan ends and the holding's proof has ended, the lender gives the holding up, provided nothing else wants it. Absent or false keeps today's behaviour.")
 ReturnResult Return(1:string loan(length="1..64",pattern="ascii_name"))(idempotent="true",doc="End a loan before its process releases it: the lender closes its end of the lease, removes any link or copy the loan placed and drops the ledger row. A loan also ends when the process closes its lease end, by release or by exit. Only the caller that took a loan returns it.")
 LoanPage Loans(1:string continuation(length="..256",pattern="ascii_name"),2:i64 limit(range="1..64"))(readonly="true",doc="The caller's loans in force. limit is 1..64. Continuations are at most 256 bytes and name a retained page position; an unknown one is invalid.")
}(wire_name="abstraction.storage/lend@2",error_codes="lending_error_codes",doc="Storage lends stored content to a process, served by the residency provider (oa:residency). The provider listens on the shared identity-bound transport. A call whose peer identity could not be obtained fails with caller_unavailable, insufficient program proof with identity_required. Only registered provider programs receive handles; no application receives a handle.")
