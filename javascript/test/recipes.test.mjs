import '../../../abstraction-identity/javascript/test/runtime-isolation.mjs';
import assert from 'node:assert/strict';
import test from 'node:test';
import {createHash} from 'node:crypto';
import {Store, StepError} from '../js/abstraction/storage/recipes/content_recipes.mjs';

const encoder = new TextEncoder(), decoder = new TextDecoder();

// A content-writer@1 that keeps objects in memory and answers frames as the
// service does.
function writerTransport() {
  const held = new Set(), uploads = new Map(), appends = [];
  const answer = (call, payload) => encoder.encode(JSON.stringify({version: 1, service: call.service, method: call.method, ok: true, payload: {value: payload}}));
  return {
    held, appends,
    async writeFrame() {},
    async exchangeFrame(frame) {
      const call = JSON.parse(decoder.decode(frame)), a = call.arguments;
      switch (call.method) {
        case 'Begin':
          if (held.has(a.digest)) return answer(call, {outcome: 'present', stored: {digest: a.digest, size: a.size, evidence: 'named'}, limit: 1 << 30});
          uploads.set('u-' + a.request, {digest: a.digest, size: a.size, bytes: []});
          return answer(call, {outcome: 'started', upload: {handle: 'u-' + a.request, digest: a.digest, size: a.size, received: 0}, limit: 1 << 30});
        case 'Append': {
          const u = uploads.get(a.handle), data = Buffer.from(a.data, 'base64');
          appends.push(data.length);
          if (a.offset !== u.bytes.length) return answer(call, {outcome: 'out_of_order', received: u.bytes.length});
          u.bytes.push(...data);
          return answer(call, {outcome: 'accepted', received: u.bytes.length});
        }
        case 'Commit': {
          const u = uploads.get(a.handle), digest = 'sha256:' + createHash('sha256').update(Buffer.from(u.bytes)).digest('hex');
          if (digest !== u.digest) return answer(call, {outcome: 'mismatch', received: 0});
          held.add(digest);
          return answer(call, {outcome: 'committed', stored: {digest, size: u.bytes.length, evidence: 'hashed'}, received: u.bytes.length});
        }
        case 'Abort':
          uploads.delete(a.handle);
          return answer(call, {outcome: 'aborted'});
      }
      throw new Error('unexpected ' + call.method);
    },
  };
}

test('Store reads a stream piece by piece and sends a held object no more', async () => {
  const body = Buffer.from('piece-by-piece '.repeat(20000));
  const digest = 'sha256:' + createHash('sha256').update(body).digest('hex');
  async function* chunks() { for (let at = 0; at < body.length; at += 10000) yield body.subarray(at, at + 10000); }
  const contentWriter = writerTransport();
  const out = await Store({contentWriter}, {request: 'store-recipe-request-1', digest, size: BigInt(body.length), data: chunks()});
  assert.equal(out.begun, 'started');
  assert.ok(contentWriter.held.has(digest));
  assert.ok(contentWriter.appends.every((n) => n <= 65536));
  assert.equal(contentWriter.appends.reduce((a, b) => a + b), body.length);
  const again = await Store({contentWriter}, {request: 'store-recipe-request-2', digest, size: BigInt(body.length), data: chunks()});
  assert.equal(again.begun, 'present');
  assert.equal(contentWriter.appends.length, Math.ceil(body.length / 65536));
  const wrong = 'sha256:' + '0'.repeat(64);
  await assert.rejects(Store({contentWriter}, {request: 'store-recipe-request-3', digest: wrong, size: BigInt(body.length), data: body}),
    (e) => e instanceof StepError && e.step === 'commit');
});
