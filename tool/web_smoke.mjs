// Node smoke for the blooder web worker (Phase 5): loads
// web/worker.js in a vm context, instantiates the bare-runtime wasm
// (scripts/build_web.sh output) against a capturing fake
// postMessage, and drives the full envelope protocol the Dart web
// bridge speaks — startup Done, unary, Init, malformed, stream,
// cancel, push, reverse (web deviation), and the SharedArrayBuffer
// ring (writer side in the JS host, fallback to envelope).
//
// Usage: node tool/web_smoke.mjs [worker.wasm]
//   (default: build/web/worker.wasm)

import { readFileSync } from 'node:fs';
import vm from 'node:vm';
import assert from 'node:assert/strict';

const wasmPath = process.argv[2] ?? 'build/web/worker.wasm';

// --- layout JSON ------------------------------------------------------------
const blooderLayout = JSON.parse(readFileSync(new URL('../web/shared_ring_layout.json', import.meta.url), 'utf8'));
assert.deepEqual(blooderLayout, { controlBytes: 16, usedOffset: 0, frameHeaderBytes: 4 });

// --- load worker.js factory --------------------------------------------------
const sandbox = { console, WebAssembly, TextEncoder, TextDecoder, BigInt, crypto, SharedArrayBuffer, Atomics, BroadcastChannel };
vm.createContext(sandbox);
vm.runInContext(readFileSync(new URL('../web/worker.js', import.meta.url), 'utf8'), sandbox, {
  filename: 'worker.js',
});
const createBlooderHost = sandbox.__createBlooderHost;
assert.equal(typeof createBlooderHost, 'function', 'worker.js did not expose the host factory');

// --- minimal protobuf encode/decode for the envelope -------------------------
const enc = new TextEncoder();
const dec = new TextDecoder();

function varint(v) {
  const out = [];
  let x = v >>> 0;
  do {
    let b = x & 0x7f;
    x >>>= 7;
    if (x) b |= 0x80;
    out.push(b);
  } while (x);
  return Uint8Array.from(out);
}
function tag(field, wire) {
  return varint(field * 8 + wire);
}
function concat(...parts) {
  const total = parts.reduce((n, p) => n + p.length, 0);
  const out = new Uint8Array(total);
  let off = 0;
  for (const p of parts) {
    out.set(p, off);
    off += p.length;
  }
  return out;
}
function lenField(field, bytes) {
  return concat(tag(field, 2), varint(bytes.length), bytes);
}
function strField(field, s) {
  return lenField(field, enc.encode(s));
}
function varField(field, v) {
  return v === 0 ? new Uint8Array(0) : concat(tag(field, 0), varint(v));
}

function reqRpc(port, path, payload) {
  const body = concat(strField(1, path), lenField(2, payload));
  return concat(varField(5, port), lenField(10, body));
}
function reqInit(port, pushPort) {
  return concat(varField(5, port), lenField(1, varField(1, pushPort)));
}
function reqCancel(port, target) {
  const body = concat(varField(1, 1), strField(2, 'cancel'), varField(3, target));
  return concat(varField(5, port), lenField(4, body));
}

function readVarint(bytes, pos) {
  let value = 0;
  let shift = 0;
  while (pos < bytes.length) {
    const b = bytes[pos++];
    value |= (b & 0x7f) << shift;
    if ((b & 0x80) === 0) return [value, pos];
    shift += 7;
  }
  return [null, pos];
}
function fields(bytes) {
  const out = [];
  let pos = 0;
  while (pos < bytes.length) {
    const [t, p1] = readVarint(bytes, pos);
    if (t === null) break;
    pos = p1;
    const field = t >> 3;
    const wire = t & 7;
    if (wire === 0) {
      const [v, p2] = readVarint(bytes, pos);
      out.push([field, wire, v]);
      pos = p2;
    } else if (wire === 2) {
      const [len, p2] = readVarint(bytes, pos);
      out.push([field, wire, bytes.subarray(p2, p2 + len)]);
      pos = p2 + len;
    } else {
      break;
    }
  }
  return out;
}
function decodeResponse(bytes) {
  let port = 0;
  let result = { port: 0, kind: 'none' };
  for (const [field, wire, v] of fields(bytes)) {
    if (field === 12) port = v;
    else if (field === 1) {
      let code = 0;
      let message = '';
      for (const [f2, , v2] of fields(v)) {
        if (f2 === 1) code = v2;
        if (f2 === 2) message = dec.decode(v2);
      }
      result = { kind: 'error', code, message };
    } else if (field === 6) result = { kind: 'done' };
    else if (field === 7) {
      let type = '';
      let payload = new Uint8Array(0);
      let reverse = 0;
      for (const [f2, , v2] of fields(v)) {
        if (f2 === 1) type = dec.decode(v2);
        if (f2 === 2) payload = v2;
        if (f2 === 3) reverse = v2;
      }
      result = { kind: 'push', type, payload: dec.decode(payload), reverse };
    } else if (field === 10) {
      let payload = new Uint8Array(0);
      for (const [f2, , v2] of fields(v)) {
        if (f2 === 1) payload = v2;
      }
      result = { kind: 'rpc', payload: dec.decode(payload) };
    }
    void wire;
  }
  return { port, ...result };
}

// --- drive the host ------------------------------------------------------------
const messages = [];
const host = createBlooderHost(readFileSync(wasmPath), {
  postMessage: (msg, transfer) => messages.push({ msg, transfer }),
});
await host.init();

function frames() {
  // ArrayBuffer.isView (not instanceof): worker.js runs in a vm
  // context, so its Uint8Array is a different realm's constructor.
  return messages.filter((m) => ArrayBuffer.isView(m.msg)).map((m) => decodeResponse(m.msg));
}
function signals() {
  return messages.filter((m) => typeof m.msg === 'number').map((m) => m.msg);
}
function reset() {
  messages.length = 0;
}
function expectFrames(want, label) {
  assert.deepEqual(frames(), want, label);
}

const done = (port) => ({ port, kind: 'done' });
const rpc = (port, payload) => ({ port, kind: 'rpc', payload });
const err = (port, code, message) => ({ port, kind: 'error', code, message });

// Startup handshake: Done on port 0 (bridge answers with Init).
expectFrames([done(0)], 'startup Done');
reset();

// Unary Ping echoes, then Done — both stamped with the request port.
host.handleMessage([reqRpc(11, '/echo.Echo/Ping', enc.encode('hello'))]);
expectFrames([rpc(11, 'hello'), done(11)], 'Ping');
reset();

// Init against the bare runtime's NoopEntryPoint: Error 500 + Done.
host.handleMessage([reqInit(55, 77)]);
expectFrames([err(55, 500, 'entry point failed'), done(55)], 'Init');
reset();

// Malformed envelope: global Error on port 0, no Done.
host.handleMessage([Uint8Array.from([0xff, 0xff])]);
expectFrames([err(0, 0, 'malformed envelope')], 'malformed');
reset();

// Server stream: four stamped frames then Done.
host.handleMessage([reqRpc(12, '/echo.Echo/Feed', enc.encode('x'))]);
expectFrames(
  [rpc(12, 'frame-0'), rpc(12, 'frame-1'), rpc(12, 'frame-2'), rpc(12, 'frame-3'), done(12)],
  'Feed envelope',
);
reset();

// Cancel of a completed/unknown target: just this job's Done.
host.handleMessage([reqCancel(77, 999)]);
expectFrames([done(77)], 'Cancel');
reset();

// Push: global Push (stamp 0) precedes the unary response.
host.handleMessage([reqRpc(13, '/echo.Echo/Push', enc.encode('x'))]);
expectFrames(
  [
    { port: 0, kind: 'push', type: 'echo.tick', payload: 'x', reverse: 0 },
    rpc(13, 'pushed'),
    done(13),
  ],
  'Push',
);
reset();

// Reverse call on web (documented deviation): Push posted, handler
// sees failure — no blocking wait for a Dart reply exists on wasm.
host.handleMessage([reqRpc(14, '/echo.Echo/Ask', enc.encode('q'))]);
expectFrames(
  [
    { port: 0, kind: 'push', type: 'echo.ask', payload: 'q', reverse: 1 },
    err(14, 500, 'reverse call failed'),
    done(14),
  ],
  'Ask (web reverse deviation)',
);
reset();

// SharedArrayBuffer ring: frames land in the ring, bare numeric
// signals carry the port, no envelopes are posted.
{
  const slots = 8;
  const slotSize = 16384;
  const sab = new SharedArrayBuffer(blooderLayout.controlBytes + slots * slotSize);
  host.handleMessage([reqRpc(21, '/echo.Echo/Feed', enc.encode('x')), sab, slots, slotSize]);
  assert.deepEqual(frames(), [], 'ring frames must not use the envelope');
  assert.deepEqual(signals(), [21, 21, 21, 21, 21], 'ring signals');
  const words = new Int32Array(sab);
  const view = new Uint8Array(sab);
  assert.equal(Atomics.load(new Int32Array(sab, 0, 1), 0), 5, 'ring used count');
  const decoded = [];
  for (let i = 0; i < 5; i++) {
    const base = blooderLayout.controlBytes + i * slotSize;
    const len = words[base / 4];
    decoded.push(decodeResponse(view.subarray(base + blooderLayout.frameHeaderBytes, base + blooderLayout.frameHeaderBytes + len)));
  }
  assert.deepEqual(
    decoded,
    [rpc(21, 'frame-0'), rpc(21, 'frame-1'), rpc(21, 'frame-2'), rpc(21, 'frame-3'), done(21)],
    'ring contents',
  );
  reset();
}

// Ring fallback is per-frame (mirrors shared.go): slotSize=16 fits
// only the tiny Done frame (4 bytes), so the four payload frames go
// to the envelope while Done lands in the ring with one signal.
{
  const sab = new SharedArrayBuffer(16 + 4 * 16);
  host.handleMessage([reqRpc(22, '/echo.Echo/Feed', enc.encode('x')), sab, 4, 16]);
  assert.deepEqual(signals(), [22], 'fallback Done signal');
  expectFrames(
    [rpc(22, 'frame-0'), rpc(22, 'frame-1'), rpc(22, 'frame-2'), rpc(22, 'frame-3')],
    'Feed fallback frames',
  );
  const words = new Int32Array(sab);
  const view = new Uint8Array(sab);
  assert.equal(Atomics.load(new Int32Array(sab, 0, 1), 0), 1, 'ring used count (Done only)');
  const len = words[(16) / 4];
  assert.deepEqual(
    decodeResponse(view.subarray(16 + 4, 16 + 4 + len)),
    done(22),
    'ring Done frame',
  );
  reset();
}

// Pump is a safe no-op between deliveries.
host.pump();
assert.deepEqual(messages, [], 'pump must not post');

// Pump is a safe no-op between deliveries.
host.pump();
assert.deepEqual(messages, [], 'pump must not post');

// --- WASI filesystem host ---------------------------------------------------
// The FS env satisfies the libc-named imports (open/pread/...) from
// an in-memory store (OPFS image where available). Drive it
// directly against a fake memory: create/write/read/stat/rename/
// unlink plus the image codec round-trip.
{
  const internals = sandbox.__blooderWebInternals;
  assert.equal(typeof internals.createWasiFs, 'function', 'worker.js must expose the FS host');
  const fakeMemory = { buffer: new ArrayBuffer(65536) };
  const mem = new Uint8Array(fakeMemory.buffer);
  const dv = new DataView(fakeMemory.buffer);
  const putStr = (ptr, s) => {
    const b = enc.encode(s);
    mem.set(b, ptr);
    mem[ptr + b.length] = 0;
    return ptr;
  };
  const store = internals.createFsStore();
  const fsEnv = internals.createWasiFs(store, () => fakeMemory, () => {}).env;

  const fd = fsEnv.open(putStr(100, 'dir/db.bin'), 0, 0);
  assert.ok(fd >= 4, 'open returns a fresh fd');
  mem.set(enc.encode('hello'), 1000);
  assert.equal(fsEnv.write(fd, 1000, 5), 5, 'write count');
  assert.equal(fsEnv.pread(fd, 2000, 5, 0), 5, 'pread count');
  assert.deepEqual([...mem.subarray(2000, 2005)], [...enc.encode('hello')], 'pread bytes');
  assert.equal(fsEnv.fstat(fd, 3000), 0, 'fstat ok');
  assert.equal(dv.getBigUint64(3000 + 32, true), 5n, 'fstat size (preview1 offset)');
  assert.equal(dv.getUint32(3000 + 16, true) & 0xf000, 0x8000, 'fstat mode regular');
  assert.equal(fsEnv.close(fd), 0, 'close ok');
  const fd2 = fsEnv.open(putStr(100, 'dir/db.bin'), 0, 0);
  assert.equal(fsEnv.pread(fd2, 2000, 5, 0), 5, 'reopen pread count');
  assert.deepEqual([...mem.subarray(2000, 2005)], [...enc.encode('hello')], 'data persists in store');
  assert.equal(fsEnv.rename(putStr(100, 'dir/db.bin'), putStr(200, 'dir/db2.bin')), 0, 'rename ok');
  assert.equal(fsEnv.lstat(putStr(100, 'dir/db.bin'), 3000), -1, 'old path gone');
  assert.equal(fsEnv.lstat(putStr(200, 'dir/db2.bin'), 3000), 0, 'new path stats');
  assert.equal(fsEnv.unlink(putStr(200, 'dir/db2.bin')), 0, 'unlink ok');
  assert.equal(fsEnv.lstat(putStr(200, 'dir/db2.bin'), 3000), -1, 'unlinked path misses');
  assert.equal(fsEnv.__wasi_clock_time_get(0, 0, 4000), 0, 'clock ok');
  assert.ok(dv.getBigUint64(4000, true) > 0n, 'clock wrote a timestamp');
  assert.equal(fsEnv.getentropy(5000, 16), 0, 'getentropy ok');
  // Image codec round-trip preserves files.
  const fd3 = fsEnv.open(putStr(100, 'keep.bin'), 0, 0);
  mem.set(enc.encode('payload!'), 1000);
  fsEnv.write(fd3, 1000, 8);
  fsEnv.close(fd3);
  const restored = internals.fsParseImage(internals.fsSerializeImage(store));
  assert.ok(restored, 'image parses');
  assert.deepEqual([...restored.files.get('keep.bin')], [...enc.encode('payload!')], 'image file bytes');
  assert.ok(restored.dirs.has('dir'), 'image keeps dirs');
}

// --- JS SQLite host -----------------------------------------------------
// No sqlite3 assets/importScripts in the node vm: initialization
// fails soft (cached), DB requests return typed error responses,
// and the bare-runtime protocol above is unaffected.
{
  const internals = sandbox.__blooderWebInternals;
  assert.equal(typeof internals.createJsDb, 'function', 'worker.js must expose the JS SQLite host');
  const jsDb = internals.createJsDb();
  let initFailed = false;
  try {
    await jsDb.ensureSqlite();
  } catch (_) {
    initFailed = true;
  }
  assert.ok(initFailed, 'sqlite init fails soft without assets/importScripts');
  const openResp = jsDb.request(0, { op: 'open', path: '/test.db' });
  assert.equal(openResp.ok, false, 'open without sqlite reports failure');
  assert.equal(typeof openResp.error, 'string', 'open failure carries an error message');
  const badOp = jsDb.request(1, { op: 'bogus' });
  assert.equal(badOp.ok, false, 'unknown op reports failure');
  const badDb = jsDb.request(999, { op: 'exec', sql: 'SELECT 1', params: [] });
  assert.equal(badDb.ok, false, 'exec on unknown db id reports failure');
}

// --- reverse-call waiter ---------------------------------------------------
// Layout lockstep with web/reverse_wait_layout.json. In node
// there is no OPFS sync access handle, so prepare() reports
// not-ready and waitFor fails fast with -1n (the browser path
// is covered by the CDP harness, not this smoke).
{
  const internals = sandbox.__blooderWebInternals;
  assert.equal(typeof internals.createReverseWaiter, 'function', 'worker.js must expose the reverse waiter');
  const layout = JSON.parse(readFileSync(new URL('../web/reverse_wait_layout.json', import.meta.url), 'utf8'));
  assert.deepEqual(JSON.parse(JSON.stringify(internals.REVERSE_WAIT_LAYOUT)), layout, 'reverse wait layout lockstep');
  const fakeMemory = { buffer: new ArrayBuffer(65536) };
  const waiter = internals.createReverseWaiter(() => fakeMemory);
  await waiter.prepare();
  assert.equal(waiter.ready(), false, 'no OPFS sync access in node: waiter not ready');
  assert.equal(waiter.waitFor(9n, 1000, 9, 1100, 12, 2000, 100, 100), -1n, 'unavailable waiter returns -1n');
}

console.log('web_smoke: PASS', wasmPath);
