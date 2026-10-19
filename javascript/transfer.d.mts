import type {ContentReaderClient, ContentWriterClient, Stored} from './js/abstraction/storage/content/index.mjs';

/** A service outcome other than success ended the transfer. */
export declare class OutcomeError extends Error {
  readonly operation: 'open' | 'read' | 'begin' | 'append' | 'commit';
  readonly outcome: string;
}

/** The bytes read do not hash to the digest they were read by. */
export declare class DigestMismatchError extends Error {
  readonly digest: string;
}

/** A request identity to retain before writing. */
export declare function newRequestId(): string;

/** Read the whole object and return its bytes once they hash to digest. */
export declare function readVerified(reader: ContentReaderClient, digest: string): Promise<Uint8Array>;

/** Store data under its SHA-256 digest; retry with the same request to resume. */
export declare function writeBytes(writer: ContentWriterClient, request: string, data: Uint8Array): Promise<Stored>;

/** Store the file at path under its SHA-256 digest, streaming it in bounded appends. */
export declare function writeFile(writer: ContentWriterClient, request: string, path: string): Promise<Stored>;
