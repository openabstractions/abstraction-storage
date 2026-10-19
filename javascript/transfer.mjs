// Verified transfer helpers over the generated content clients (Node.js).
// readVerified hashes while it reads; writeBytes and writeFile hash first and
// then upload in bounded appends. Service outcomes other than success arrive as
// OutcomeError.
import {createHash, randomBytes} from 'node:crypto';
import {open} from 'node:fs/promises';

const CHUNK = 65536;

export class OutcomeError extends Error {
  constructor(operation, outcome) {
    super(`storage: ${operation} ${outcome}`);
    this.name = 'OutcomeError';
    this.operation = operation;
    this.outcome = outcome;
  }
}

export class DigestMismatchError extends Error {
  constructor(digest) {
    super(`storage: content does not match ${digest}`);
    this.name = 'DigestMismatchError';
    this.digest = digest;
  }
}

/** A request identity to retain before writing. */
export function newRequestId() {
  return randomBytes(16).toString('hex');
}

/**
 * Read the whole object named by digest through a ContentReaderClient and
 * return its bytes once they hash to the digest. Opens and closes its own
 * handle and reopens once after a changed or gap outcome.
 */
export async function readVerified(reader, digest) {
  const hash = createHash('sha256'), parts = [];
  let offset = 0n;
  for (let attempt = 0; ; attempt++) {
    const interrupted = await readFrom(reader, digest, offset, (data) => {
      hash.update(data);
      parts.push(data);
      offset += BigInt(data.length);
    });
    if (!interrupted) break;
    if (attempt === 1) throw new OutcomeError('read', interrupted);
  }
  if ('sha256:' + hash.digest('hex') !== digest) throw new DigestMismatchError(digest);
  const out = new Uint8Array(Number(offset));
  let at = 0;
  for (const part of parts) {
    out.set(part, at);
    at += part.length;
  }
  return out;
}

async function readFrom(reader, digest, offset, take) {
  const opened = await reader.open(digest);
  if (opened.outcome !== 'opened') throw new OutcomeError('open', opened.outcome);
  const handle = opened.resource.handle;
  try {
    if (offset > opened.resource.size) throw new DigestMismatchError(digest);
    for (;;) {
      const read = await reader.read(handle, offset, BigInt(CHUNK));
      if (read.outcome === 'changed' || read.outcome === 'gap') return read.outcome;
      if (read.outcome !== 'data') throw new OutcomeError('read', read.outcome);
      take(read.chunk.data);
      offset += BigInt(read.chunk.data.length);
      if (read.chunk.eof) return '';
    }
  } finally {
    // An unreleased handle expires after 30 idle seconds.
    await reader.close(handle).catch(() => {});
  }
}

async function upload(writer, request, digest, size, chunkAt) {
  const begun = await writer.begin(request, digest, BigInt(size));
  if (begun.outcome === 'committed' || begun.outcome === 'present') return begun.stored;
  if (begun.outcome !== 'started') throw new OutcomeError('begin', begun.outcome);
  const handle = begun.upload.handle;
  for (let offset = Number(begun.upload.received); offset < size;) {
    const part = await chunkAt(offset, Math.min(CHUNK, size - offset));
    const appended = await writer.append(handle, BigInt(offset), part);
    if (appended.outcome !== 'accepted' && appended.outcome !== 'out_of_order') throw new OutcomeError('append', appended.outcome);
    offset = Number(appended.received);
  }
  const committed = await writer.commit(handle);
  if (committed.outcome !== 'committed') throw new OutcomeError('commit', committed.outcome);
  return committed.stored;
}

/**
 * Store data under its SHA-256 digest through a ContentWriterClient. Retrying
 * with the same request identity resumes the upload or returns its committed
 * result. It never aborts.
 */
export async function writeBytes(writer, request, data) {
  const digest = 'sha256:' + createHash('sha256').update(data).digest('hex');
  return upload(writer, request, digest, data.length, async (offset, length) => data.subarray(offset, offset + length));
}

/**
 * Store the file at path under its SHA-256 digest, hashing it once and then
 * streaming it in bounded appends. The file must not change while it is
 * written; the service refuses bytes that do not match.
 */
export async function writeFile(writer, request, path) {
  const file = await open(path, 'r');
  try {
    const hash = createHash('sha256'), buffer = new Uint8Array(CHUNK);
    let size = 0;
    for (;;) {
      const {bytesRead} = await file.read(buffer, 0, CHUNK, size);
      if (bytesRead === 0) break;
      hash.update(buffer.subarray(0, bytesRead));
      size += bytesRead;
    }
    return await upload(writer, request, 'sha256:' + hash.digest('hex'), size, async (offset, length) => {
      const part = new Uint8Array(length);
      const {bytesRead} = await file.read(part, 0, length, offset);
      if (bytesRead !== length) throw new Error('storage: file changed while it was written');
      return part;
    });
  } finally {
    await file.close();
  }
}
