// Verified transfer helpers over the generated content clients (Node.js).
// readVerified hashes while it reads. Service outcomes other than success
// arrive as OutcomeError.
import {createHash} from 'node:crypto';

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
