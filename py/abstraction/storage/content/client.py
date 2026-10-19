"""Fixed content reader and writer with explicit outcomes and bounded bytes."""
import hashlib
import secrets

import abstraction.storage.content as wire

MAX_APPEND_BYTES = wire.MAX_APPEND_BYTES


def require(ok, message):
    if not ok:
        raise ValueError(message)


def digest(value):
    return (isinstance(value, str) and len(value) == 71
            and value.startswith("sha256:")
            and all(c in "0123456789abcdef" for c in value[7:]))


def resource(value):
    return (isinstance(value, wire.Resource) and isinstance(value.handle, str)
            and 0 < len(value.handle.encode("utf-8")) <= 128
            and digest(value.digest) and type(value.size) is int
            and 0 <= value.size < 2**63 and value.verification == "unverified")


class CopyError(RuntimeError):
    def __init__(self, confirmed, cause):
        super().__init__(str(cause))
        self.confirmed, self.cause = confirmed, cause


class OutcomeError(RuntimeError):
    def __init__(self, outcome):
        super().__init__(outcome)
        self.outcome = outcome


class DigestMismatchError(ValueError):
    """Bytes read do not hash to the digest they were read by (STO-R7)."""

    def __init__(self, naming_digest):
        super().__init__("content does not match " + naming_digest)
        self.digest = naming_digest


class Client:
    def __init__(self, transport):
        self._transport = transport
        self._client = wire.ContentReaderClient(transport)

    def with_waiting(self, *, deadline=None, cancellation=None):
        return Client(self._transport.with_waiting(
            deadline=deadline, cancellation=cancellation))

    def open(self, naming_digest):
        require(digest(naming_digest), "canonical SHA256 digest required")
        result = self._client.open(naming_digest)
        if result.resource is not None:
            require(resource(result.resource) and result.resource.digest == naming_digest,
                    "inconsistent resource")
        return result

    def read(self, value, offset, max_bytes):
        require(resource(value) and type(offset) is int and 0 <= offset <= value.size
                and type(max_bytes) is int and 1 <= max_bytes <= 65536,
                "invalid read bounds")
        result = self._client.read(value.handle, offset, max_bytes)
        if result.chunk is not None:
            chunk = result.chunk
            require(chunk.offset == offset and chunk.total == value.size
                    and len(chunk.data) <= max_bytes
                    and len(chunk.data) <= value.size - offset
                    and chunk.eof == (offset + len(chunk.data) == value.size)
                    and (chunk.data or chunk.eof), "inconsistent content chunk")
        return result

    def close(self, value):
        require(resource(value), "invalid resource")
        return self._client.close(value.handle)

    def copy(self, value, destination):
        """Copy a resource to destination; caller closes handle and verifies the digest.

        Each round trip gets the transport's per-call budget; a deadline set
        with with_waiting bounds the whole copy. A partial write or non-data
        outcome stops immediately. confirmed counts bytes acknowledged by the
        writer; cancellation only ends this call.
        """
        confirmed = 0
        try:
            while True:
                result = self.read(value, confirmed, 65536)
                if result.outcome != "data":
                    raise OutcomeError(result.outcome)
                chunk = result.chunk
                if chunk.data:
                    written = destination.write(chunk.data)
                    require(type(written) is int and 0 <= written <= len(chunk.data),
                            "invalid writer count")
                    confirmed += written
                    require(written == len(chunk.data), "short write")
                if chunk.eof:
                    return confirmed
        except Exception as cause:
            raise CopyError(confirmed, cause) from cause


    def read_verified(self, naming_digest, destination):
        """Copy the object named by naming_digest to destination and verify it.

        Hashes while it reads, opens and closes its own handle, and reopens
        once after a changed or gap outcome. Returns the byte count once the
        bytes match. Refusals raise OutcomeError; a mismatch raises
        DigestMismatchError after the bytes reached destination.
        """
        hasher, state = hashlib.sha256(), {"offset": 0}

        def take(data):
            written = destination.write(data)
            require(written is None or written == len(data), "short write")
            hasher.update(data)
            state["offset"] += len(data)

        for attempt in range(2):
            interrupted = self._read_from(naming_digest, state["offset"], take)
            if not interrupted:
                break
            if attempt == 1:
                raise OutcomeError(interrupted)
        if "sha256:" + hasher.hexdigest() != naming_digest:
            raise DigestMismatchError(naming_digest)
        return state["offset"]

    def _read_from(self, naming_digest, offset, take):
        opened = self.open(naming_digest)
        if opened.outcome != "opened":
            raise OutcomeError(opened.outcome)
        value = opened.resource
        try:
            if offset > value.size:
                raise DigestMismatchError(naming_digest)
            while True:
                result = self.read(value, offset, 65536)
                if result.outcome in ("changed", "gap"):
                    return result.outcome
                if result.outcome != "data":
                    raise OutcomeError(result.outcome)
                take(result.chunk.data)
                offset += len(result.chunk.data)
                if result.chunk.eof:
                    return ""
        finally:
            try:
                self.close(value)
            except Exception:
                pass  # an unreleased handle expires after 30 idle seconds


def _cursor(value):
    return isinstance(value, str) and len(value.encode("utf-8")) <= 256


class Changes:
    """Objects a store gains or loses through one content-changes binding.

    observe starts at the current end for an empty cursor. A gap requires
    rebuilding state from snapshot. Calls are never retried.
    """

    def __init__(self, transport):
        self._transport = transport

    def observe(self, cursor, max_changes, wait_ms):
        require(_cursor(cursor) and type(max_changes) is int and 1 <= max_changes <= 256
                and type(wait_ms) is int and 0 <= wait_ms <= 30000, "invalid change request")
        transport = self._transport
        if transport.deadline is None:
            import time
            transport = transport.with_waiting(deadline=time.monotonic() + transport.timeout + wait_ms / 1000,
                                               cancellation=transport.cancellation)
        page = wire.ContentChangesClient(transport).observe(cursor, max_changes, wait_ms)
        if page.outcome != "page":
            require(not page.changes and page.next == cursor and not page.at_end, "inconsistent change refusal")
            return page
        require(len(page.changes) <= max_changes and page.next and _cursor(page.next), "inconsistent change page")
        last = 0
        for change in page.changes:
            require(type(change.sequence) is int and change.sequence > last and digest(change.digest)
                    and type(change.size) is int and change.size >= 0
                    and change.kind in ("added", "removed"), "inconsistent change entry")
            last = change.sequence
        return page

    def list(self, continuation, limit):
        require(_cursor(continuation) and type(limit) is int and 1 <= limit <= 256, "invalid listing request")
        page = wire.ContentChangesClient(self._transport).list(continuation, limit)
        if page.outcome != "page":
            require(not page.objects and not page.continuation and not page.cursor and not page.complete,
                    "inconsistent listing refusal")
            return page
        require(len(page.objects) <= limit and page.cursor and page.complete == (not page.continuation)
                and _cursor(page.continuation), "inconsistent listing page")
        previous = ""
        for listed in page.objects:
            require(digest(listed.digest) and type(listed.size) is int and listed.size >= 0
                    and listed.digest > previous, "inconsistent listed object")
            previous = listed.digest
        return page

    def snapshot(self, limit=256):
        """Every object of one snapshot and the cursor to observe from; refusal or gap raises OutcomeError."""
        objects, continuation, cursor = [], "", ""
        while True:
            page = self.list(continuation, limit)
            if page.outcome != "page":
                raise OutcomeError(page.outcome)
            require(not cursor or page.cursor == cursor, "snapshot cursor changed between pages")
            cursor = page.cursor
            objects.extend(page.objects)
            if page.complete:
                return objects, cursor
            continuation = page.continuation


def new_request_id():
    """A caller-retained identity; keep it before begin to reconcile a lost reply."""
    return secrets.token_hex(16)


def request_id(value):
    return (isinstance(value, str) and 16 <= len(value) <= 128
            and all(c.isascii() and (c.isalnum() or c in "_-") for c in value))


def upload(value):
    return (isinstance(value, wire.Upload) and isinstance(value.handle, str)
            and 0 < len(value.handle.encode("utf-8")) <= 128 and digest(value.digest)
            and type(value.size) is int and type(value.received) is int
            and 0 <= value.received <= value.size < 2**63)


class Writer:
    """Bounded authorized uploads through one content-writer binding."""

    def __init__(self, transport):
        self._transport = transport
        self._client = wire.ContentWriterClient(transport)

    def with_waiting(self, *, deadline=None, cancellation=None):
        return Writer(self._transport.with_waiting(
            deadline=deadline, cancellation=cancellation))

    def begin(self, request, naming_digest, size):
        require(request_id(request) and digest(naming_digest) and type(size) is int
                and 0 <= size < 2**63, "invalid write request")
        result = self._client.begin(request, naming_digest, size)
        stored_outcome = result.outcome in ("committed", "present")
        require(stored_outcome == (result.stored is not None)
                and type(result.limit) is int and result.limit >= 0,
                "inconsistent begin result")
        if result.upload is not None:
            require(upload(result.upload) and result.upload.digest == naming_digest
                    and result.upload.size == size, "inconsistent upload")
        if result.stored is not None:
            stored = result.stored
            require(stored.digest == naming_digest
                    and (result.outcome == "committed") == (stored.evidence == "hashed")
                    and (result.outcome != "committed" or stored.size == size),
                    "inconsistent stored result")
        return result

    def append(self, value, offset, data):
        require(upload(value) and type(offset) is int and offset >= 0
                and isinstance(data, bytes) and 1 <= len(data) <= MAX_APPEND_BYTES,
                "invalid append bounds")
        result = self._client.append(value.handle, offset, data)
        if result.outcome == "accepted":
            ok = result.received == offset + len(data) and result.received <= value.size
        elif result.outcome in ("out_of_order", "too_large"):
            ok = 0 <= result.received <= value.size
        else:
            ok = result.received == 0
        require(ok, "inconsistent append result")
        return result

    def commit(self, value):
        require(upload(value), "invalid upload")
        result = self._client.commit(value.handle)
        stored = result.stored
        require((stored is None or (stored.digest == value.digest
                                        and stored.size == value.size
                                        and stored.evidence == "hashed"))
                and (result.outcome == "incomplete" or result.received == 0)
                and 0 <= result.received <= value.size, "inconsistent commit result")
        return result

    def abort(self, value):
        require(upload(value), "invalid upload")
        return self._client.abort(value.handle)

    def write(self, request, naming_digest, content):
        """Upload bytes under a caller-retained identity.

        Each round trip gets the transport's per-call budget; a deadline set
        with with_waiting bounds the whole upload. Retrying with the same
        identity after an uncertain failure resumes the live upload or returns
        its committed result. write never aborts.
        """
        require(isinstance(content, bytes), "content must be bytes")
        return self._upload(request, naming_digest, len(content),
                            lambda offset, size: content[offset:offset + size])

    def write_bytes(self, request, content):
        """Upload bytes under their own SHA-256 digest; see write."""
        require(isinstance(content, bytes), "content must be bytes")
        return self.write(request, "sha256:" + hashlib.sha256(content).hexdigest(), content)

    def write_file(self, request, path):
        """Upload the file at path under its SHA-256 digest; see write.

        Hashes the file once, then streams it in bounded appends without
        holding it in memory. The file must not change while it is written;
        the service refuses bytes that do not match.
        """
        with open(path, "rb") as source:
            hasher = hashlib.sha256()
            for block in iter(lambda: source.read(1 << 20), b""):
                hasher.update(block)
            size = source.tell()

            def chunk_at(offset, length):
                source.seek(offset)
                data = source.read(length)
                require(len(data) == length, "file changed while it was written")
                return data
            return self._upload(request, "sha256:" + hasher.hexdigest(), size, chunk_at)

    def _upload(self, request, naming_digest, size, chunk_at):
        begun = self.begin(request, naming_digest, size)
        if begun.outcome in ("committed", "present"):
            return begun.stored
        if begun.outcome != "started":
            raise OutcomeError(begun.outcome)
        value, offset = begun.upload, begun.upload.received
        while offset < size:
            appended = self.append(value, offset, chunk_at(offset, min(MAX_APPEND_BYTES, size - offset)))
            if appended.outcome not in ("accepted", "out_of_order"):
                raise OutcomeError(appended.outcome)
            offset = appended.received
        committed = self.commit(value)
        if committed.outcome != "committed":
            raise OutcomeError(committed.outcome)
        return committed.stored
