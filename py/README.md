# Content service client

*For Python applications.*

Read and write worked examples are in [../README.md](../README.md#reading-content)
under Reading content and Writing content. This page covers the Python
client's own scope, waiting and recovery rules.

Install the current abstraction-storage-content package with the facade storage
extra and shared IPC package. `Machine().resolve_storage(scope=Scope.LOCAL)` selects
one authorized content reader; absence and authorization refusals are explicit.
`open`, `read`, `close` use generated request/reply codecs. `copy(resource, writer)`
streams at most 64 KiB per request, each request under the per-call wait budget,
and reports partial confirmed writes through CopyError. A cancelled wait leaves
the resource open; close remains explicit and is permitted after authorization
revocation. `read_verified(digest, writer)` opens, copies, closes and checks the
digest itself, reopening once after `changed` or `gap`; a mismatch raises
DigestMismatchError.

`Machine().resolve_storage_writer(scope=Scope.LOCAL)` selects the separate content
writer. `begin`, `append`, `commit` and `abort` validate inputs before any
exchange and check result consistency; write authorization remains the
service's decision. `write(request, digest, data)` uploads at most 64 KiB per
append, each append under the per-call wait budget, and raises OutcomeError on a
non-success outcome. Keep the request identity from the generated
`abstraction.storage.content.new_idempotency_key()`: retrying the same identity
resumes a live upload or returns its committed result, and write never aborts.
The caller computes the digest.

Resources contain opaque handles, naming digests and observed sizes. Content is
unverified; verify the assembled digest. A gap requires explicit reopen. The
client reads no provider files and performs no automatic fallback. The legacy
storage provider module remains an explicit independent provider API.

Default individual calls, including each round trip of `copy` and `write`, have
fresh transport timeouts. An explicit absolute deadline is retained and bounds
the whole transfer. `Client(binding.with_waiting(...))` and
`Writer(binding.with_waiting(...))` select a fresh waiting policy and replace
cancellation, while keeping the selected endpoint. Python currently uses the
shared native library; no Python platform pipe/socket implementation is added.
