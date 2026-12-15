"""Fixed content reader and writer with explicit outcomes and bounded bytes."""
import hashlib

import abstraction.storage.content as wire

MAX_APPEND_BYTES = wire.MAX_APPEND_BYTES


def _require(ok, message):
    if not ok:
        raise ValueError(message)


def _valid_digest(value):
    return (isinstance(value, str) and len(value) == 71
            and value.startswith("sha256:")
            and all(c in "0123456789abcdef" for c in value[7:]))


def _valid_resource(value):
    return (isinstance(value, wire.Resource) and isinstance(value.handle, str)
            and 0 < len(value.handle.encode("utf-8")) <= 128
            and _valid_digest(value.digest) and type(value.size) is int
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

    def __getattr__(self, name):
        """Every other content-reader@1 method, such as missing, is the generated client's."""
        if name.startswith("_"):
            raise AttributeError(name)
        return getattr(self._client, name)

    def open(self, naming_digest):
        _require(_valid_digest(naming_digest), "canonical SHA256 digest required")
        result = self._client.open(naming_digest)
        if result.resource is not None:
            _require(_valid_resource(result.resource) and result.resource.digest == naming_digest,
                    "inconsistent resource")
        return result

    def read(self, value, offset, max_bytes):
        _require(_valid_resource(value) and type(offset) is int and 0 <= offset <= value.size
                and type(max_bytes) is int and 1 <= max_bytes <= 65536,
                "invalid read bounds")
        result = self._client.read(value.handle, offset, max_bytes)
        if result.chunk is not None:
            chunk = result.chunk
            _require(chunk.offset == offset and chunk.total == value.size
                    and len(chunk.data) <= max_bytes
                    and len(chunk.data) <= value.size - offset
                    and chunk.eof == (offset + len(chunk.data) == value.size)
                    and (chunk.data or chunk.eof), "inconsistent content chunk")
        return result

    def close(self, value):
        _require(_valid_resource(value), "invalid resource")
        return self._client.close(value.handle)

    def copy(self, value, destination):
        """Copy a resource to destination; caller closes handle and verifies the digest.

        Each round trip gets the transport's per-call budget; a deadline on
        the binding bounds the whole copy. A partial write or non-data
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
                    _require(type(written) is int and 0 <= written <= len(chunk.data),
                            "invalid writer count")
                    confirmed += written
                    _require(written == len(chunk.data), "short write")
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
            _require(written is None or written == len(data), "short write")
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


def _valid_request_id(value):
    return (isinstance(value, str) and 16 <= len(value) <= 128
            and all(c.isascii() and (c.isalnum() or c in "_-") for c in value))


def _valid_upload(value):
    return (isinstance(value, wire.Upload) and isinstance(value.handle, str)
            and 0 < len(value.handle.encode("utf-8")) <= 128 and _valid_digest(value.digest)
            and type(value.size) is int and type(value.received) is int
            and 0 <= value.received <= value.size < 2**63)


class Writer:
    """Bounded authorized uploads through one content-writer binding."""

    def __init__(self, transport):
        self._transport = transport
        self._client = wire.ContentWriterClient(transport)

    def begin(self, request, naming_digest, size):
        _require(_valid_request_id(request) and _valid_digest(naming_digest) and type(size) is int
                and 0 <= size < 2**63, "invalid write request")
        result = self._client.begin(request, naming_digest, size)
        stored_outcome = result.outcome in ("committed", "present")
        _require(stored_outcome == (result.stored is not None)
                and type(result.limit) is int and result.limit >= 0,
                "inconsistent begin result")
        if result.upload is not None:
            _require(_valid_upload(result.upload) and result.upload.digest == naming_digest
                    and result.upload.size == size, "inconsistent upload")
        if result.stored is not None:
            stored = result.stored
            _require(stored.digest == naming_digest
                    and (result.outcome == "committed") == (stored.evidence == "hashed")
                    and (result.outcome != "committed" or stored.size == size),
                    "inconsistent stored result")
        return result

    def append(self, value, offset, data):
        _require(_valid_upload(value) and type(offset) is int and offset >= 0
                and isinstance(data, bytes) and 1 <= len(data) <= MAX_APPEND_BYTES,
                "invalid append bounds")
        result = self._client.append(value.handle, offset, data)
        if result.outcome == "accepted" and result.received != offset + len(data):
            # The store accepted the bytes without moving past them: it made
            # no progress, and a later try may work.
            raise OutcomeError("unavailable")
        if result.outcome == "accepted":
            ok = result.received <= value.size
        elif result.outcome in ("out_of_order", "too_large"):
            ok = 0 <= result.received <= value.size
        else:
            ok = result.received == 0
        _require(ok, "inconsistent append result")
        return result

    def commit(self, value):
        _require(_valid_upload(value), "invalid upload")
        result = self._client.commit(value.handle)
        stored = result.stored
        _require((stored is None or (stored.digest == value.digest
                                        and stored.size == value.size
                                        and stored.evidence == "hashed"))
                and (result.outcome == "incomplete" or result.received == 0)
                and 0 <= result.received <= value.size, "inconsistent commit result")
        return result

    def abort(self, value):
        _require(_valid_upload(value), "invalid upload")
        return self._client.abort(value.handle)

    def usage(self):
        """The bound calling program's own room: free bytes, floor, used bytes and budget."""
        return self._client.usage()

    def write(self, request, naming_digest, content):
        """Upload bytes under a caller-retained identity.

        Each round trip gets the transport's per-call budget; a deadline set
        on the binding bounds the whole upload. Retrying with the same
        identity after an uncertain failure resumes the live upload or returns
        its committed result. write never aborts.
        """
        _require(isinstance(content, bytes), "content must be bytes")
        return self._upload(request, naming_digest, len(content),
                            lambda offset, size: content[offset:offset + size])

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
            if appended.received <= offset:
                # out_of_order naming the offset just sent or an earlier one: no progress.
                raise OutcomeError("unavailable")
            offset = appended.received
        committed = self.commit(value)
        if committed.outcome != "committed":
            raise OutcomeError(committed.outcome)
        return committed.stored
