"use strict";

// JS host for the blooder web worker (Phase 5). Replaces godash's
// wasm_exec.js bootstrap: this classic worker script instantiates
// the Blood wasm module (worker.wasm beside it), satisfies its
// imports, owns postMessage envelope routing, and stamps nothing —
// the Blood side stamps Response.request_port (web/js_host.blood)
// and passes the target port to host_post for ring routing.
//
// Wire contract is unchanged from ../godash: the Dart bridge
// (lib/bridge/bridge_web.dart, type=classic worker) sends
// [Uint8Array, SharedArrayBuffer?, slots?, slotBytes?] messages and
// receives binary Response envelopes (transferable), bare numeric
// ring signals, and fatal reports on the "__godash_worker_fatal__ "
// string prefix. Keep that prefix byte-identical: the Dart side is
// unchanged by design.
//
// SharedArrayBuffer ring: the writer side lives here (Atomics are
// available in the worker host, and the TODO Phase 5 decision puts
// it here). Layout constants mirror web/shared_ring_layout.json
// (byte-identical to ../godash/web/shared_ring_layout.json; the
// node smoke asserts the JSON files match). Frames that do not fit
// or arrive when the ring is full fall back to the transferable
// envelope, exactly as ../godash/web/shared.go does — the consumer
// emits one message per frame, in order, and only drains a ring on
// numeric signals.
//
// SQLite on web (OPFS) is NOT here: it arrives via concord-blood's
// store shim as a separate import set composed through
// options.env (see ../concord-blood docs/TODO.md "Web persistence
// (later, with blooder)"). App EntryPoint layers must therefore
// not open a database on web until that shim lands.

const GODASH_FATAL_PREFIX = "__godash_worker_fatal__ ";
const SHARED_USED_OFFSET = 0;
const SHARED_PAYLOAD_BASE = 16;
const SHARED_FRAME_HEADER = 4;

// --- protobuf field scanning (request port / response Done) --------------
// The host needs the request port (Request.port, field 5) to key the
// per-stream ring descriptor that arrives beside the envelope, and
// needs to know when a frame is the terminal Done (Response.Done,
// field 6) to retire the ring. Both are fixed wire fields; a small
// scanner suffices. Malformed input yields null (envelope path).

function readVarint(bytes, pos) {
  let value = 0;
  let shift = 0;
  while (pos < bytes.length) {
    const b = bytes[pos++];
    value |= (b & 0x7f) << shift;
    if ((b & 0x80) === 0) return [value, pos];
    shift += 7;
    if (shift > 28) return [null, pos];
  }
  return [null, pos];
}

// Calls visit(field, wireType, valueOrNull) per field; stops early
// when visit returns false.
function scanFields(bytes, visit) {
  let pos = 0;
  while (pos < bytes.length) {
    const [tag, p1] = readVarint(bytes, pos);
    if (tag === null) return;
    pos = p1;
    const field = tag >> 3;
    const wire = tag & 7;
    let value = null;
    if (wire === 0) {
      const [v, p2] = readVarint(bytes, pos);
      if (v === null) return;
      value = v;
      pos = p2;
    } else if (wire === 1) {
      pos += 8;
    } else if (wire === 2) {
      const [len, p2] = readVarint(bytes, pos);
      if (len === null) return;
      pos = p2 + len;
    } else if (wire === 5) {
      pos += 4;
    } else {
      return;
    }
    if (pos > bytes.length) return;
    if (visit(field, wire, value) === false) return;
  }
}

function parseRequestPort(bytes) {
  let port = null;
  scanFields(bytes, (field, wire, value) => {
    if (field === 5 && wire === 0) {
      port = value;
      return false;
    }
    return true;
  });
  return port;
}

function isDoneFrame(bytes) {
  let done = false;
  scanFields(bytes, (field, wire) => {
    if (field === 6 && wire === 2) {
      done = true;
      return false;
    }
    return true;
  });
  return done;
}

// --- SharedArrayBuffer ring writer (mirrors ../godash/web/shared.go) -----

class SharedRingWriter {
  constructor(sab, slots, slotSize) {
    this.ctrl = new Int32Array(sab, SHARED_USED_OFFSET, 1);
    this.words = new Int32Array(sab);
    this.view = new Uint8Array(sab);
    this.slots = slots;
    this.slotSize = slotSize;
    this.cursor = 0;
  }

  // Attempts to publish message. Returns false when the frame
  // cannot be published (too large or the ring is full); the caller
  // falls back to a transferable envelope postMessage.
  write(portNumber, bytes, signal) {
    if (bytes.length > this.slotSize - SHARED_FRAME_HEADER) return false;
    if (Atomics.load(this.ctrl, SHARED_USED_OFFSET) >= this.slots) return false;
    const base = SHARED_PAYLOAD_BASE + this.cursor * this.slotSize;
    this.words[base / 4] = bytes.length;
    if (bytes.length > 0) {
      this.view.set(bytes, base + SHARED_FRAME_HEADER);
    }
    Atomics.add(this.ctrl, SHARED_USED_OFFSET, 1);
    this.cursor = (this.cursor + 1) % this.slots;
    // Bare numeric signal carrying the request port: selects the
    // stream's ring on the Dart side. Ports are small integers, far
    // below 2^53, so the JS number conversion is exact.
    signal(portNumber);
    return true;
  }
}

function makeRingWriter(sab, slots, slotSize) {
  if (!sab || typeof sab.byteLength !== 'number') return null;
  slots = Number(slots);
  slotSize = Number(slotSize);
  if (!(slots > 0) || !(slotSize > SHARED_FRAME_HEADER) || slotSize % 4 !== 0) return null;
  if (sab.byteLength < SHARED_PAYLOAD_BASE + slots * slotSize) return null;
  return new SharedRingWriter(sab, slots, slotSize);
}

// --- host factory ----------------------------------------------------------

/**
 * Create the host driving one blooder wasm module instance.
 *
 * wasmSource: ArrayBuffer/Uint8Array of worker.wasm (or a compiled
 *   WebAssembly.Module).
 * options:
 *   postMessage: (msg, transfer?) => void (default: global
 *     postMessage of the worker scope; injectable for tests)
 *   nowMs: clock in ms (default Date.now)
 *   env: extra import-object entries (e.g. a future concord-blood
 *     OPFS shim); host_post/host_now_ms here win unless overridden
 *     is intentional — extra entries only fill missing imports.
 */
function createBlooderHost(wasmSource, options = {}) {
  const postMessage =
    options.postMessage ?? ((msg, transfer) => self.postMessage(msg, transfer));
  const nowMs = options.nowMs ?? (() => Date.now());
  const extraEnv = options.env ?? {};

  let instance = null;
  let ex = null;
  let state = 0n;
  let busy = false;
  const pending = [];
  const rings = new Map(); // String(port) -> SharedRingWriter

  function reportFatal(kind, detail) {
    const text = GODASH_FATAL_PREFIX + kind + (detail ? ": " + detail : "");
    try {
      console.error(text);
    } catch (_) { /* ignore */ }
    try {
      postMessage(text);
    } catch (_) { /* ignore */ }
    try {
      postMessage(undefined);
    } catch (_) { /* ignore */ }
  }

  function memory() {
    return instance.exports.memory;
  }
  function view(ptr, len) {
    return new Uint8Array(memory().buffer, ptr, len);
  }

  function routeFrame(portBigInt, bytes) {
    const portNumber = Number(portBigInt);
    const key = String(portNumber);
    const done = isDoneFrame(bytes);
    const ring = rings.get(key);
    if (ring && ring.write(portNumber, bytes, (n) => postMessage(n))) {
      if (done) rings.delete(key);
      return;
    }
    // Transferable envelope: bytes is a fresh copy out of wasm
    // memory, so its buffer can be transferred outright.
    postMessage(bytes, [bytes.buffer]);
    if (done) rings.delete(key);
  }

  const env = {
    host_post(port, ptr, len) {
      const bytes = view(ptr, len).slice();
      routeFrame(port, bytes);
      return 0;
    },
    host_now_ms() {
      return BigInt(Math.trunc(nowMs()));
    },
  };
  for (const [name, fn] of Object.entries(extraEnv)) {
    if (!(name in env)) env[name] = fn;
  }

  // Serialize export calls: deliveries are queued while an export
  // is on the stack (host imports must not reenter wasm).
  function dispatch(task) {
    if (busy) {
      pending.push(task);
      return;
    }
    busy = true;
    try {
      task();
    } finally {
      busy = false;
      while (pending.length > 0) {
        const next = pending.shift();
        busy = true;
        try {
          next();
        } finally {
          busy = false;
        }
      }
    }
  }

  function deliverBytes(bytes) {
    dispatch(() => {
      const ptr = ex.blood_alloc(Math.max(bytes.length, 1), 1) >>> 0;
      try {
        if (bytes.length > 0) view(ptr, bytes.length).set(bytes);
        state = ex.gd_deliver(state, ptr, bytes.length);
      } finally {
        ex.blood_free(ptr, Math.max(bytes.length, 1));
      }
    });
  }

  const api = {
    get state() {
      return state;
    },
    async init() {
      const mod =
        wasmSource instanceof WebAssembly.Module
          ? wasmSource
          : await WebAssembly.compile(wasmSource);
      // Native-only shim symbols (GoDash_*/GoDart_*/Dart_*) are
      // imports of the wasm module but unreachable on web (web
      // dispatch uses host_post only). Fill whatever the compiled
      // module still imports with inert stubs so instantiation
      // succeeds; a stub that ever gets called returns 0.
      for (const imp of WebAssembly.Module.imports(mod)) {
        if (imp.module === 'env' && !(imp.name in env)) {
          env[imp.name] = () => 0;
        }
      }
      const created = await WebAssembly.instantiate(mod, { env });
      instance = created;
      ex = instance.exports;
      if (ex.__wasm_call_ctors) ex.__wasm_call_ctors();
      // Posts the startup Done (port 0) through host_post.
      dispatch(() => {
        state = ex.gd_init();
      });
      return api;
    },
    // One worker message: [Uint8Array, SharedArrayBuffer?, slots?,
    // slotBytes?] as posted by the Dart bridge.
    handleMessage(data) {
      try {
        const bytes = data[0] instanceof Uint8Array ? data[0] : new Uint8Array(data[0]);
        if (data.length > 1) {
          const port = parseRequestPort(bytes);
          const ring = makeRingWriter(data[1], data[2], data[3]);
          if (port !== null && ring) rings.set(String(port), ring);
        }
        deliverBytes(bytes);
      } catch (e) {
        reportFatal('deliver', e && e.message ? e.message : String(e));
      }
    },
    pump() {
      dispatch(() => {
        state = ex.gd_pump(state, BigInt(Math.trunc(nowMs())));
      });
    },
  };
  return api;
}

// Expose the factory for the node smoke (tool/web_smoke.mjs loads
// this classic script in a vm context and retrieves the factory).
if (typeof globalThis !== 'undefined') {
  globalThis.__createBlooderHost = createBlooderHost;
  globalThis.__blooderWebInternals = { parseRequestPort, isDoneFrame, makeRingWriter };
}

// --- classic worker bootstrap ---------------------------------------------
// Runs only inside a dedicated worker with this script as its entry
// (the Dart bridge creates the worker with type=classic and points
// it at this file; worker.wasm sits beside it).

if (
  typeof DedicatedWorkerGlobalScope !== 'undefined' &&
  typeof self !== 'undefined' &&
  self instanceof DedicatedWorkerGlobalScope
) {
  const baseUrl = self.location.href.substring(0, self.location.href.lastIndexOf('/') + 1);
  const search = self.location.search;
  (async () => {
    try {
      const resp = await fetch(baseUrl + 'worker.wasm' + search);
      if (!resp.ok) throw new Error('worker.wasm fetch failed: HTTP ' + resp.status);
      const bytes = await resp.arrayBuffer();
      const host = createBlooderHost(bytes, {
        postMessage: (msg, transfer) => self.postMessage(msg, transfer),
      });
      self.onmessage = (event) => host.handleMessage(event.data);
      await host.init();
    } catch (e) {
      console.error('blooder worker bootstrap failed:', e);
      try {
        postMessage(GODASH_FATAL_PREFIX + 'bootstrap: ' + (e && e.message ? e.message : e));
      } catch (_) { /* ignore */ }
      try {
        postMessage(undefined);
      } catch (_) { /* ignore */ }
    }
  })();
  // Messages cannot arrive before onmessage is set above; the Dart
  // bridge additionally waits for the startup Done before sending
  // its first (Init) request.
}
