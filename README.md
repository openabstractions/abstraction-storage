# abstraction-storage

*For applications that store and read shared bytes. Provider authors start at
[Explicit native providers](#explicit-native-providers).*

Content is named by a SHA-256 digest. A writer commits bytes only when they
match it; a provider may name an existing object by digest (`evidence=named`).
The storage service keeps backend paths and file permissions private. A client
opens content by its canonical identifier, transfers bounded chunks and closes
its own handle. The same application API can sit over a local store or another
authorized provider.

**What's new here:** One copy per digest: a writer whose bytes the store
already holds is answered `present` or `committed`, and the store keeps no
second copy. Readers open content by its digest and see no path.

[Reading content](#reading-content) and [Writing content](#writing-content)
have worked examples. [Model bytes](#model-bytes) says where models live.

Choose the service that matches the application:

| Need | Contract |
| --- | --- |
| Read bytes by canonical digest | `abstraction.storage/content-reader@1` |
| Store bytes atomically under their SHA-256 digest | `abstraction.storage/content-writer@1` |
| Observe the latest content inventory and changes | `abstraction.storage/content-changes@1` |

`abstraction.storage/inventory@1` offers both a machine-wide `List` and a
store-scoped `ListStore`. Use `ListStore` when an operation is authorized for
one registered store: it reads only the designated source or sources that
serve that store, and binds page continuations to the same store and caller.

Each service is resolved independently through the facade. Rights are checked
at the service that owns the content. A digest is an identifier; callers that
require byte integrity verify the assembled digest or require hashed evidence.

## Application clients

Select `abstraction.storage/content-reader@1` through the facade and use its typed storage
client. Go, C++, Python and Rust clients validate results over the shared IPC boundary;
JavaScript binds the generated `ContentReaderClient` directly.
[C++ service package proof](cpp/test/service/README.md), [Python protocol setup](py/README.md)
and the [facade packages](https://github.com/openabstractions/abstraction-facade)
describe independent adoption and waiting/trust configuration.

CMake builds the service client by default. Stage `cpp/` into an application
build or a private package prefix with the shared `abstraction_ipc` dependency
installed (or the sibling identity source available). No dependency is fetched.
An installed consumer uses:

```cmake
find_package(abstraction_storage_content 0.9 CONFIG REQUIRED)
target_link_libraries(my_application PRIVATE abstraction::storage_client)
```

`abstraction::storage_content` exports the generated protocol; the client adds
the shared native transport. The C++ package has no direct local provider; the
Go service owns content state and write policy, and
`ABSTRACTION_STORAGE_BUILD_LEGACY=ON` refuses configuration.

The receiving service authorizes content access. Revocation, unavailable authority,
expired resources and changed content have explicit refusal/gap outcomes. A content
name alone does not grant access or prove the returned bytes: verify the assembled
digest where that guarantee is required.

A download job writes to the sink its request names, outside the content root.
To make a downloaded file readable through `content-reader@1`, an application
pages the bytes out of the job's `ReadResult` and hands them to
`content-writer@1`; [the worked
bridge](https://github.com/openabstractions/abstraction-download#into-the-content-store)
is on the download layer's page.

### Reading content

`abstraction.storage/content-reader@1` reads bytes by their canonical SHA-256
digest. Resolve it with Go `Machine.ResolveStorage` or Python
`Machine().resolve_storage(scope=Scope.LOCAL)`. `Open` returns a `Resource` handle
bound to that digest; `Read` transfers bounded chunks against the handle,
never the digest, so the object cannot change under a resumed read; `Close`
releases it. A `changed` outcome on `Read` reports that the stored object no
longer matches what `Open` bound (STO-R10): reopen by digest rather than
continue the chunk sequence. A `gap` outcome on `Read` reports an unknown or
expired handle (STO-R8): open the digest again. `Open` itself
answers `not_found`, `forbidden`, `unsupported` or `unavailable` when there is
no handle to return.

`ReadVerified` does the whole read: it opens the digest, reads every chunk,
hashes as it goes, closes the handle and reopens once after `changed` or
`gap`. It returns only when the bytes match the digest, which is the check
STO-R7 asks of every caller. A refusal arrives as `*client.OutcomeError`; bytes
that do not match arrive as `client.ErrDigestMismatch` after they were
written, so discard them.

```go
import (
	"bytes"
	"fmt"

	facade "github.com/openabstractions/abstraction-facade/go"
)

digest := "sha256:..." // the digest of the bytes to read

reader, err := facade.Discover().ResolveStorage(ctx, facade.Requirements{})
if err != nil {
	return err
}
var buf bytes.Buffer
if _, err := reader.ReadVerified(ctx, digest, &buf); err != nil {
	return err
}
fmt.Println(buf.Len(), "bytes read")
```

```python
import io
from abstraction.facade import Scope
from abstraction.facade.client import Machine

reader = Machine().resolve_storage(scope=Scope.LOCAL)
data = io.BytesIO()
reader.read_verified(digest, data)  # OutcomeError or DigestMismatchError
print(len(data.getvalue()), "bytes read")
```

Python's `Client.copy(resource, destination)` and Rust's `Client::copy` copy
one open handle without the digest check, each round trip under the per-call
wait budget, and stop on a non-`data` outcome, including `changed` and `gap`.

### Writing content

[`abstraction.storage/content-writer@1`](https://openabstractions.github.io/reference.html#concept-storage.content-writer-service) stores bytes under their SHA-256 digest.
Resolve it with Go `Machine.ResolveStorageWriter` or C++
`facade::resolve_storage_writer`. Create a request identity with
`client.NewRequestID` and retain it before writing. `Writer.Write` stages the
bytes in bounded appends and commits once every byte matches the digest. After
an uncertain failure, call `Write` again with the same identity to resume the
upload or read its committed result. Other service outcomes, such as
`too_large`, `busy`, `conflict`, `forbidden` or `unavailable`, arrive as
`*client.OutcomeError`. Readers see either no object or the whole object.

**Limits.** Sixteen uploads run service-wide at once, four per subject; each
`Append` carries at most 64 KiB (65536 bytes); the Go, Python and Rust writers
hold each call to a 5-second wait budget by default, and a caller's deadline
bounds the whole upload. The runtime's own writer accepts objects of at most 16 MiB; a larger
declared size returns `too_large` before any byte is staged
([Model bytes](#model-bytes)).

```go
import (
	"errors"
	"fmt"
	"os"

	facade "github.com/openabstractions/abstraction-facade/go"
	"github.com/openabstractions/abstraction-storage/go/client"
	"github.com/openabstractions/abstraction-storage/go/digest"
)

path := "model.gguf" // the file to store

writer, err := facade.Discover().ResolveStorageWriter(ctx, facade.Requirements{})
if err != nil {
	return err
}
request, err := client.NewRequestID() // retain before writing
if err != nil {
	return err
}
file, err := os.Open(path)
if err != nil {
	return err
}
defer file.Close()
size, sum, err := digest.File(ctx, path, nil) // hash once; the file must not change
if err != nil {
	return err
}
stored, err := writer.Write(ctx, request, sum, file, size)
var outcome *client.OutcomeError
if errors.As(err, &outcome) {
	return fmt.Errorf("storage refused %s: %s", outcome.Operation, outcome.Outcome)
}
fmt.Println(stored.Digest, stored.Size, stored.Evidence)
```

`Write` takes a digest the caller computed and any `io.ReaderAt`, and streams
it in bounded appends. The service refuses bytes that do not match the digest.

The Go package `github.com/openabstractions/abstraction-storage/go/digest`
is the one Go owner of the digest form (STO-D1): `digest.Valid` checks
`sha256:` and 64 lowercase hex digits, `digest.Normalize` reads a foreign
store's spelling, and `digest.Hex` and `digest.File` produce the form.

`evidence=hashed` means the service hashed the bytes. `present` with
`evidence=named` reports an existing object the provider names by that digest.

Python and Rust resolve the same contract with a validating wrapper of their own.
Python `Machine().resolve_storage_writer(scope=Scope.LOCAL)` returns a `Writer` whose
`write` takes a digest the caller computed and raises `OutcomeError` for other
outcomes. Rust `StorageMachine::resolve_storage_writer(vec![], Scope::Local)`
returns a `Writer` whose `write` takes a digest the caller computed and returns
`Error::Outcome`. Both resume by request identity and never abort.

```python
import hashlib

from abstraction.facade import Scope
from abstraction.facade.client import Machine
from abstraction.storage.content import new_idempotency_key
from abstraction.storage.content.client import OutcomeError

writer = Machine().resolve_storage_writer(scope=Scope.LOCAL)
request = new_idempotency_key()  # retain before writing
try:
    stored = writer.write(request, "sha256:" + hashlib.sha256(data).hexdigest(), data)
    print(stored.digest, stored.size, stored.evidence)
except OutcomeError as error:
    print("storage refused:", error.outcome)
```

```rust
use abstraction_facade_native::{Machine, Scope};
use abstraction_facade_storage::{wire::{self, ContentWriter as _}, StorageMachine};

fn store(endpoint: &str, digest: &str, data: &[u8]) -> Result<(), String> {
    let writer = Machine::new(endpoint)
        .resolve_storage_writer(vec![], Scope::Local)
        .map_err(|e| format!("{e:?}"))?;
    let request = wire::new_idempotency_key().map_err(|e| e.to_string())?; // retain before writing
    let begun = writer.begin(request, digest.into(), data.len() as i64).map_err(|e| format!("{e:?}"))?;
    let stored = match (begun.outcome.as_str(), begun.upload) {
        ("committed" | "present", _) => begun.stored,
        ("started", Some(upload)) => {
            let mut offset = upload.received;
            while (offset as usize) < data.len() {
                let end = (offset as usize + wire::MAX_APPEND_BYTES as usize).min(data.len());
                let appended = writer
                    .append(upload.handle.clone(), offset, data[offset as usize..end].to_vec())
                    .map_err(|e| format!("{e:?}"))?;
                if !matches!(appended.outcome.as_str(), "accepted" | "out_of_order") {
                    return Err(format!("storage refused: {}", appended.outcome));
                }
                offset = appended.received;
            }
            writer.commit(upload.handle).map_err(|e| format!("{e:?}"))?.stored
        }
        (outcome, _) => return Err(format!("storage refused: {outcome}")),
    };
    let stored = stored.ok_or("upload did not commit")?;
    println!("{} {} {}", stored.digest, stored.size, stored.evidence);
    Ok(())
}
```

JavaScript binds the generated clients from `@openabstractions/storage-content`.
The caller hashes its bytes and stages them with `begin`, `append` and `commit`
under a key from the generated `newIdempotencyKey`. The Node.js `transfer`
entry's `readVerified` returns verified bytes, and its refusals throw
`OutcomeError`.

```js
import {Machine} from '@openabstractions/facade';
import {NativeConnector} from '@openabstractions/ipc';
import {createHash} from 'node:crypto';
import {ContentReaderClient, ContentWriterClient, newIdempotencyKey} from '@openabstractions/storage-content';
import {readVerified} from '@openabstractions/storage-content/transfer';

const connector = new NativeConnector();
const machine = new Machine(connector.runtimeEndpoint(), {connector});
const writer = (await machine.resolveService('abstraction.storage/content-writer@1')).client(ContentWriterClient);
const digest = 'sha256:' + createHash('sha256').update(data).digest('hex');
const begun = await writer.begin(newIdempotencyKey(), digest, BigInt(data.length)); // retain the key to resume
let stored = begun.stored;
if (begun.outcome === 'started') {
  for (let at = Number(begun.upload.received); at < data.length;) {
    at = Number((await writer.append(begun.upload.handle, BigInt(at), data.subarray(at, at + 65536))).received);
  }
  stored = (await writer.commit(begun.upload.handle)).stored;
}
const reader = (await machine.resolveService('abstraction.storage/content-reader@1')).client(ContentReaderClient);
const bytes = await readVerified(reader, stored.digest);
```

### Observing changes

`abstraction.storage/content-changes@1` reports objects `added` and `removed`.
Resolve it with Go `Machine.ResolveStorageChanges`, Python
`Machine().resolve_storage_changes`, C++ `facade::resolve_storage_changes` or
Rust `resolve_storage_changes`. A host serves it when it enables it
(`EnableChanges`); the `openabstractions` runtime does not enable it, and a
resolve against the runtime finds no `content-changes@1` server. `Snapshot` lists every object
and returns the cursor at which the list was taken. `Observe(ctx, cursor, max,
waitMS)` returns later changes and the next cursor, waiting up to `waitMS`
milliseconds when none are ready. A `gap` outcome means changes were missed:
rebuild from a fresh `Snapshot`. The service polls its provider, and a change
made and undone between two polls is not reported.

```go
import (
	"fmt"

	facade "github.com/openabstractions/abstraction-facade/go"
	content "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

changes, err := facade.Discover().ResolveStorageChanges(ctx, facade.Requirements{})
if err != nil {
	return err
}
objects, cursor, err := changes.Snapshot(ctx, 256)
if err != nil {
	return err
}
fmt.Println(len(objects), "objects")
for {
	page, err := changes.Observe(ctx, cursor, 64, 30000)
	if err != nil {
		return err
	}
	if page.Outcome != content.ChangePageOutcomePage {
		return fmt.Errorf("observe: %s", page.Outcome) // gap: take a new Snapshot
	}
	for _, change := range page.Changes {
		fmt.Println(change.Kind, change.Digest, change.Size)
	}
	cursor = page.Next
}
```

The rights service authorizes writes with `abstraction.storage/content.write` on
the digest and observation with `abstraction.storage/content.observe` on
`abstraction.storage/changes`. A read permit grants neither.

Read [CONTRACT.md](CONTRACT.md) and [content.thrift](content.thrift) for exact
outcomes, bounds and authority semantics.

## Model bytes

The runtime's `content-writer@1` holds application content, such as chat
images and transcription audio, at most 16 MiB per object
(`runtimeContentLimit` in `serve/runtime_content.go`). Output the runtime
generates for an application, such as speech and pictures, is at most 64 MiB
per object. Model files are larger and live elsewhere.

Model bytes live in stores the inventory lists:

- **OA's model store**, store `oa-models`: OA's own model files and the
  packages its loader fills from.
- **Other programs' stores** (local model servers' folders, the Hugging Face cache),
  which `inventoryd` from
  [abstraction-storage-over-local-stores](https://github.com/openabstractions/abstraction-storage-over-local-stores)
  reports by digest without copying them.
- **The download archive**, the folder the person names in the Panel, often a
  NAS share. A download job checks it before any source (abstraction-download
  DL-R44).

Two services give a model's bytes to an engine without copying them into an
application:

- **`abstraction.storage/lend@1`** places a model from a store into a
  registered model server's own folder as a link or a copy, and keeps a ledger
  to take it back. `openabstractions models lend <store>/<id> --to ENGINE`
  uses it; [Lending profile](CONTRACT.md#lending-profile) has the rules.
- **`abstraction.storage/loan@1`** lends a model, named by its manifest id,
  as read-only memory to an engine an engine provider is about to launch.
  Model residency (`residencyd`) is the lender OA ships. Only registered
  engine-provider programs hold `abstraction.storage/borrow`, and no
  application receives a handle. [Model loans](CONTRACT.md#model-loans) has
  the rules.

## Content references: manifests, holds, inventory

[`content.thrift`](content.thrift) also defines five services for what a
machine holds and who depends on it: `Manifests`
(`abstraction.storage/manifests@1`, `Describe`/`Publish`), `Holds`
(`abstraction.storage/holds@1`, `Hold`/`Release`/`Renew`), `Inventory`
(`abstraction.storage/inventory@1`, `List`/`Holders`/`Unheld`/`Find`),
`ContentRemover` (`abstraction.storage/content-remover@1`, `Remove`) and
`InventorySource` (`abstraction.storage/inventory-source@1`,
`Describe`/`Snapshot`/`Observe`/`Verify`/`Remove`). A `Manifest` names a set of `Entry` objects by role,
digest and locator, content-addressed or name-addressed until a digest
arrives. A `Hold` records one program's declared or observed dependence on a
manifest or digest, carried by a `Holder`. `Dangling` records an index entry
naming content no store holds.

Every one of the five services has a generated codec and wire-level client in
Go, C++, Python, Rust and JavaScript, starting in
[`go/abstraction/storage/content/rec.go`](go/abstraction/storage/content/rec.go).
Service availability depends on runtime composition:

- **`Inventory`** composes designated sources into one read. `go/service`
  registers it with `Component.EnableInventory`, and the facade resolves it
  with `Machine.ResolveStorageInventory`. The Windows runtime also considers
  its reports when deciding whether it can remove content.
- **`InventorySource`** is served by `inventoryd` from
  [abstraction-storage-over-local-stores](https://github.com/openabstractions/abstraction-storage-over-local-stores).
  The runtime accepts a source only under an
  `abstraction.storage/inventory.provide` rule.
- **`Holds`** — in the Windows runtime that composes Storage removal, the
  bound program can declare, release, and renew its own holds
  (`abstraction.storage/holds.manage` on the literal resource `self`).
- **`ContentRemover`** — the Windows Storage removal composition exposes
  `abstraction.storage/content.remove`.
- **`Manifests`** — no server registers it.

## Explicit native providers

The existing provider `Store`, `Local` and `Writable` interfaces
([`go/storage.go`](go/storage.go)) are provider building blocks, with
`NewContentStore` ([`go/content.go`](go/content.go)) and `NewForeignStore`
([`go/foreign.go`](go/foreign.go)) as the shipped constructors composed by
`New(stores...)` ([`go/stores.go`](go/stores.go)). A program deliberately
selecting such a provider owns its filesystem access and lifecycle. The
service composes these providers; normal clients use the content-reader
contract. Existing provider data need not be copied into an application-owned
store to use the service.

## Obtain

Install the runtime first: https://openabstractions.org/adopt.html

- **Go.** `go get github.com/openabstractions/abstraction-storage/go`. Every
  OA package carries the release's one version from 0.8.0.
- **C++, Python, Rust, JavaScript.** Generated protocol, codec and client
  packages live in this repository under `cpp/`, `py/`, `rs/` (records) and
  `javascript/` (published as `@openabstractions/storage-content`). `rust/`
  builds the generated records only. See the facade packages for the resolved
  clients shown above.

## Today

Content-reader and content-writer are implemented, tested and reachable
through the facade in Go, C++, Python and Rust, and through the generated
protocol client in JavaScript. Content-changes has the same clients and is
served only by a host that enables it; the runtime does not. Service support
and language clients are separate from published package availability and
native platform qualification. Current macOS source supplies
[Program](https://openabstractions.github.io/reference.html#concept-identity.listener-program-need)
proof over XPC; no macOS transcript records it yet.

An application reaching this service on another machine's runtime is not
built: no remote binding of `content-reader@1` or `content-writer@1` exists.
When it is built, a remote receiver refuses every request that needs a
person, with the reason "no person reachable on this runtime", until remote
questions exist. A forwarded caller is the forwarding runtime's certificate
subject; the agent behind it is an unverified label.

## Requirements

**Go** 1.26 or later ([`go/go.mod`](go/go.mod)), plus
[`abstraction-cas`](https://github.com/openabstractions/abstraction-cas) and
[`abstraction-identity`](https://github.com/openabstractions/abstraction-identity).
**C++, Python, Rust and JavaScript** requirements are those of the resolving
facade package; see [the facade packages](https://github.com/openabstractions/abstraction-facade)
and [`cpp/test/service/README.md`](cpp/test/service/README.md) /
[`py/README.md`](py/README.md) for build and setup.

## Licence

[Apache-2.0](LICENSE)

<!-- BEGIN GENERATED PERMISSION DEFINITIONS -->

## Permission definitions

Generated from the existing compiled catalogue. [RIGHTS.json](RIGHTS.json) contains the complete action/profile records, disclosure, lifecycle, first-use behavior, selector support and finite bundles.

This reference records compiled receiving support; RIGHTS.json names the compilation context. A connected runtime advertises current availability and selector support. These definitions supply no grant.

| Action | Resource profile | Owning operations | First-use targets | Compiled receiver |
|---|---|---|---|---|
| `abstraction.storage/borrow` | `abstraction.rights/legacy-exact-string@1` | `abstraction.storage/loan@1#Borrow` | `none` | served in compiled context |
| `abstraction.storage/content.observe` | `abstraction.rights/legacy-exact-string@1` | `abstraction.storage/content-changes@1#Observe`, `abstraction.storage/content-changes@1#List` | `none` | served in compiled context |
| `abstraction.storage/content.read` | `abstraction.rights/legacy-exact-string@1` | `abstraction.storage/content-reader@1#Open`, `abstraction.storage/content-reader@1#Read`, `abstraction.storage/content-reader@1#Missing`, `abstraction.storage/inventory@1#List`, `abstraction.storage/inventory@1#ListStore`, `abstraction.storage/inventory@1#Holders`, `abstraction.storage/inventory@1#Unheld`, `abstraction.storage/inventory@1#Find` | `none` | served in compiled context |
| `abstraction.storage/content.remove` | `abstraction.rights/legacy-exact-string@1` | `abstraction.storage/content-remover@1#Remove` | Legacy `exact` | served in compiled context |
| `abstraction.storage/content.write` | `abstraction.rights/legacy-exact-string@1` | `abstraction.storage/content-writer@1#Begin`, `abstraction.storage/content-writer@1#Append`, `abstraction.storage/content-writer@1#Commit` | Legacy `consuming_paired` | served in compiled context |
| `abstraction.storage/holds.manage` | `abstraction.storage/holds-self@1` | `abstraction.storage/holds@1#Hold`, `abstraction.storage/holds@1#Release`, `abstraction.storage/holds@1#Renew` | `none` | served in compiled context |
| `abstraction.storage/inventory.provide` | `abstraction.rights/legacy-exact-string@1` | `abstraction.storage/inventory-source@1#Describe`, `abstraction.storage/inventory-source@1#Snapshot`, `abstraction.storage/inventory-source@1#Observe`, `abstraction.storage/inventory-source@1#Verify`, `abstraction.storage/inventory-source@1#Remove` | `none` | served in compiled context |
| `abstraction.storage/inventory.read` | `abstraction.rights/legacy-exact-string@1` | `abstraction.storage/inventory@1#List`, `abstraction.storage/inventory@1#ListStore`, `abstraction.storage/inventory@1#Holders`, `abstraction.storage/inventory@1#Unheld`, `abstraction.storage/inventory@1#Find` | `none` | served in compiled context |
| `abstraction.storage/lend` | `abstraction.rights/legacy-exact-string@1` | `abstraction.storage/lend@1#Lend`, `abstraction.storage/lend@1#Unlend`, `abstraction.storage/lend@1#Lends` | Legacy `exact` | served in compiled context |
| `abstraction.storage/operator.read` | `abstraction.rights/legacy-exact-string@1` | `abstraction.storage/operator@1#List`, `abstraction.storage/operator@1#ListStore`, `abstraction.storage/operator@1#Holders`, `abstraction.storage/operator@1#Unheld`, `abstraction.storage/operator@1#Find` | `none` | served in compiled context |

<!-- END GENERATED PERMISSION DEFINITIONS -->
