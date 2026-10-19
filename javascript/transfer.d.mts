import type {ContentReaderClient} from './js/abstraction/storage/content/index.mjs';

/** A service outcome other than success ended the transfer. */
export declare class OutcomeError extends Error {
  readonly operation: 'open' | 'read' | 'begin' | 'append' | 'commit';
  readonly outcome: string;
}

/** The bytes read do not hash to the digest they were read by. */
export declare class DigestMismatchError extends Error {
  readonly digest: string;
}

/** Read the whole object and return its bytes once they hash to digest. */
export declare function readVerified(reader: ContentReaderClient, digest: string): Promise<Uint8Array>;
