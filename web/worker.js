"use strict";

// JS host for the blooder web worker (Phase 5). Replaces blooder's
// wasm_exec.js bootstrap: this classic worker script instantiates
// the Blood wasm module (worker.wasm beside it), satisfies its
// imports, owns postMessage envelope routing, and stamps nothing —
// the Blood side stamps Response.request_port (web/js_host.blood)
// and passes the target port to host_post for ring routing.
//
// Wire contract: the Dart bridge
// (lib/bridge/bridge_web.dart, type=classic worker) sends
// [Uint8Array, SharedArrayBuffer?, slots?, slotBytes?] messages and
// receives binary Response envelopes (transferable), bare numeric
// ring signals, and fatal reports on the "__blooder_worker_fatal__ "
// string prefix. Keep that prefix byte-identical: the Dart side is
// unchanged by design.
//
// SharedArrayBuffer ring: the writer side lives here (Atomics are
// available in the worker host, and the TODO Phase 5 decision puts
// it here). Layout constants mirror web/shared_ring_layout.json
// (the node smoke asserts the JSON values). Frames that do not fit
// or arrive when the ring is full fall back to the transferable
// envelope — the consumer
// emits one message per frame, in order, and only drains a ring on
// numeric signals.
//
// Filesystem on web: the WASI libc imports (open/pread/...) are
// satisfied by the in-host store below — in-memory by default,
// persisted as one OPFS image file where sync access handles
// exist (browser workers; options.fs selects). Ownership (this
// host vs concord-blood) was the open question in concord-blood's
// docs/TODO.md — decided here: the generic host owns the FS
// surface, the store layer stays portable. Caveat, spike-verified
// 2026-12-29: Blood 0.0.25's own wasm Fs write path never reaches
// the host (buffered writes are dropped; sql.sqlite's Open fails
// after create+stat with no further syscalls), so web Init still
// fails closed until the toolchain's wasm Fs/sqlite works — the
// host surface above is ready for that fix unchanged.

const BLOODER_FATAL_PREFIX = "__blooder_worker_fatal__ ";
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

// --- SharedArrayBuffer ring writer ---------------------------------------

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

// --- WASI filesystem host --------------------------------------------------
// Blood wasm links wasi-libc with libc-named imports (open/openat/
// pread/...). Stubbing them to 0 made sql.sqlite's Open fail (web
// Init 500). The host satisfies them from a synchronous store: an
// in-memory map, optionally persisted as a single OPFS image file
// (sync access handle, flushed on fsync/writable close) — the
// export/import-image shape concord-blood's web-persistence TODO
// asks for. Semantics are deliberately permissive (the Blood/
// SQLite callers here open read-write and manage their own
// journaling): opens auto-create, TRUNC is honored only on the
// linux bit, access modes are not enforced.

const FS_IMAGE_NAME = "blooder-fs.img";
const FS_IMAGE_MAGIC = "BFS1";

function fsNormalizePath(base, rel) {
  const joined = rel.startsWith("/") ? rel : (base ? `${base}/${rel}` : rel);
  const parts = [];
  for (const part of joined.split("/")) {
    if (part === "" || part === ".") continue;
    if (part === "..") {
      parts.pop();
      continue;
    }
    parts.push(part);
  }
  return parts.join("/");
}

function fsParentDirs(path) {
  const parts = path.split("/").filter((p) => p !== "");
  const out = [];
  let acc = "";
  for (let i = 0; i < parts.length - 1; i++) {
    acc = acc ? `${acc}/${parts[i]}` : parts[i];
    out.push(acc);
  }
  return out;
}

function createFsStore() {
  return { files: new Map(), dirs: new Set([""]), inos: new Map(), nextIno: 1 };
}

function fsIno(store, path) {
  let ino = store.inos.get(path);
  if (ino === undefined) {
    ino = store.nextIno++;
    store.inos.set(path, ino);
  }
  return ino;
}

function fsEnsureDirs(store, path) {
  for (const dir of fsParentDirs(path)) store.dirs.add(dir);
}

function fsSerializeImage(store) {
  const enc = new TextEncoder();
  const chunks = [];
  const pushU32 = (v) => {
    const b = new Uint8Array(4);
    new DataView(b.buffer).setUint32(0, v, true);
    chunks.push(b);
  };
  const head = new TextEncoder().encode(FS_IMAGE_MAGIC);
  chunks.push(head);
  const entries = [];
  for (const dir of store.dirs) {
    if (dir !== "") entries.push({ path: dir, dir: true, data: null });
  }
  for (const [path, data] of store.files) {
    entries.push({ path, dir: false, data });
  }
  pushU32(entries.length);
  for (const e of entries) {
    const pb = enc.encode(e.path);
    chunks.push(Uint8Array.of(e.dir ? 1 : 0));
    pushU32(pb.length);
    chunks.push(pb);
    pushU32(e.dir ? 0 : e.data.length);
    if (!e.dir && e.data.length > 0) chunks.push(e.data);
  }
  const total = chunks.reduce((n, c) => n + c.length, 0);
  const out = new Uint8Array(total);
  let off = 0;
  for (const c of chunks) {
    out.set(c, off);
    off += c.length;
  }
  return out;
}

function fsParseImage(bytes) {
  try {
    const magic = new TextDecoder().decode(bytes.subarray(0, 4));
    if (magic !== FS_IMAGE_MAGIC) return null;
    const dv = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
    let pos = 4;
    const count = dv.getUint32(pos, true);
    pos += 4;
    const store = createFsStore();
    const dec = new TextDecoder();
    for (let i = 0; i < count; i++) {
      const kind = bytes[pos++];
      const pathLen = dv.getUint32(pos, true);
      pos += 4;
      const path = dec.decode(bytes.subarray(pos, pos + pathLen));
      pos += pathLen;
      const size = dv.getUint32(pos, true);
      pos += 4;
      if (kind === 1) {
        store.dirs.add(path);
      } else {
        store.files.set(path, bytes.slice(pos, pos + size));
        pos += size;
      }
    }
    return store;
  } catch (_) {
    return null;
  }
}

// Loads the OPFS image (if any) into a fresh store and returns a
// save function writing the whole image back synchronously.
// Returns null when OPFS sync access is unavailable.
async function createOpfsFsImage() {
  try {
    if (typeof navigator === "undefined" || !navigator.storage || typeof navigator.storage.getDirectory !== "function") {
      return null;
    }
    if (typeof FileSystemSyncAccessHandle === "undefined") return null;
    const root = await navigator.storage.getDirectory();
    const handle = await root.getFileHandle(FS_IMAGE_NAME, { create: true });
    const sync = await handle.createSyncAccessHandle();
    const size = sync.getSize();
    let store = createFsStore();
    if (size > 0) {
      const image = new Uint8Array(size);
      sync.read(image, { at: 0 });
      const parsed = fsParseImage(image);
      if (parsed) store = parsed;
    }
    const save = (s) => {
      try {
        const image = fsSerializeImage(s);
        sync.write(image, { at: 0 });
        sync.truncate(image.length);
        sync.flush();
      } catch (_) { /* persistence is best-effort */ }
    };
    return { store, save };
  } catch (_) {
    return null;
  }
}

function createWasiFs(store, getMemory, onFlush) {
  const fds = new Map();
  fds.set(3, { path: "", isDir: true, offset: 0 });
  let nextFd = 4;

  const mem = () => new Uint8Array(getMemory().buffer);
  const cstr = (ptr) => {
    const m = mem();
    let end = ptr;
    while (end < m.length && end < ptr + 4096 && m[end] !== 0) end++;
    return new TextDecoder().decode(m.subarray(ptr, end));
  };
  const readBytes = (ptr, len) => mem().slice(ptr, ptr + len);
  const writeBytes = (ptr, bytes) => {
    mem().set(bytes, ptr);
    return bytes.length;
  };
  const writeStat = (ptr, path, isDir, size) => {
    // Hedge both layouts consumers use: preview1 filestat
    // (filetype u8 @16, size @32, times @40/48/56) and
    // wasi-libc struct stat (mode u32 @16 with S_IFMT bits,
    // nlink @24, times @32/40/48, size @56). The mode word
    // carries both: low byte = preview1 filetype, bits
    // 12-15 = S_IFREG/S_IFDIR.
    const buf = new Uint8Array(64);
    const dv = new DataView(buf.buffer);
    dv.setBigUint64(0, 1n, true);
    dv.setBigUint64(8, BigInt(fsIno(store, path)), true);
    dv.setUint32(16, (isDir ? 0x4000 : 0x8000) | (isDir ? 3 : 4), true);
    dv.setBigUint64(24, 1n, true);
    dv.setBigUint64(32, BigInt(size), true);
    const now = BigInt(Date.now()) * 1000000n;
    dv.setBigUint64(40, now, true);
    dv.setBigUint64(48, now, true);
    dv.setBigUint64(56, now, true);
    // libc st_size lives at 56 (preview1 ctim's slot) — the
    // size wins there; ctim is not read by either consumer.
    dv.setBigUint64(56, BigInt(size), true);
    writeBytes(ptr, buf);
  };
  const num = (v) => (typeof v === "bigint" ? Number(v) : Number(v));

  function allocFd(entry) {
    const fd = nextFd++;
    fds.set(fd, entry);
    return fd;
  }

  function statOf(path) {
    if (path === "" || store.dirs.has(path)) return { isDir: true, size: 0 };
    const data = store.files.get(path);
    if (data) return { isDir: false, size: data.length };
    return null;
  }

  function openInternal(path, flags) {
    const st = statOf(path);
    if (st && st.isDir) {
      return allocFd({ path, isDir: true, offset: 0 });
    }
    if (!st) {
      fsEnsureDirs(store, path);
      store.files.set(path, new Uint8Array(0));
    }
    if ((flags & 512) !== 0) {
      store.files.set(path, new Uint8Array(0));
    }
    return allocFd({ path, isDir: false, offset: 0 });
  }

  function dirBase(dirfd) {
    const entry = fds.get(Number(dirfd));
    return entry ? entry.path : "";
  }

  function readAt(entry, offset, len) {
    const data = store.files.get(entry.path) ?? new Uint8Array(0);
    if (offset >= data.length) return new Uint8Array(0);
    return data.slice(offset, Math.min(data.length, offset + len));
  }

  function writeAt(entry, offset, bytes) {
    let data = store.files.get(entry.path) ?? new Uint8Array(0);
    const end = offset + bytes.length;
    if (end > data.length) {
      const grown = new Uint8Array(end);
      grown.set(data, 0);
      data = grown;
      store.files.set(entry.path, data);
    }
    data.set(bytes, offset);
    return bytes.length;
  }

  const env = {
    open(pathPtr, flags) {
      return openInternal(fsNormalizePath("", cstr(Number(pathPtr))), Number(flags));
    },
    openat(dirfd, pathPtr, flags) {
      return openInternal(fsNormalizePath(dirBase(dirfd), cstr(Number(pathPtr))), Number(flags));
    },
    close(fd) {
      const entry = fds.get(Number(fd));
      if (!entry) return -1;
      fds.delete(Number(fd));
      if (!entry.isDir) onFlush();
      return 0;
    },
    read(fd, bufPtr, len) {
      const entry = fds.get(Number(fd));
      if (!entry || entry.isDir) return -1;
      const bytes = readAt(entry, entry.offset, Number(len));
      entry.offset += bytes.length;
      return writeBytes(Number(bufPtr), bytes);
    },
    write(fd, bufPtr, len) {
      const entry = fds.get(Number(fd));
      if (!entry || entry.isDir) return -1;
      const n = writeAt(entry, entry.offset, readBytes(Number(bufPtr), Number(len)));
      entry.offset += n;
      return n;
    },
    pread(fd, bufPtr, len, offset) {
      const entry = fds.get(Number(fd));
      if (!entry || entry.isDir) return -1;
      const bytes = readAt(entry, num(offset), Number(len));
      return writeBytes(Number(bufPtr), bytes);
    },
    rename(oldPtr, newPtr) {
      const oldPath = fsNormalizePath("", cstr(Number(oldPtr)));
      const newPath = fsNormalizePath("", cstr(Number(newPtr)));
      const data = store.files.get(oldPath);
      if (!data) return -1;
      fsEnsureDirs(store, newPath);
      store.files.set(newPath, data);
      store.files.delete(oldPath);
      onFlush();
      return 0;
    },
    unlinkat(dirfd, pathPtr) {
      const path = fsNormalizePath(dirBase(dirfd), cstr(Number(pathPtr)));
      if (!store.files.delete(path)) return -1;
      onFlush();
      return 0;
    },
    fchmod() {
      return 0;
    },
    pwrite(fd, bufPtr, len, offset) {
      const entry = fds.get(Number(fd));
      if (!entry || entry.isDir) return -1;
      return writeAt(entry, num(offset), readBytes(Number(bufPtr), Number(len)));
    },
    fstat(fd, bufPtr) {
      const entry = fds.get(Number(fd));
      if (!entry) return -1;
      const st = entry.isDir
        ? { isDir: true, size: 0 }
        : { isDir: false, size: (store.files.get(entry.path) ?? new Uint8Array(0)).length };
      writeStat(Number(bufPtr), entry.path, st.isDir, st.size);
      return 0;
    },
    fstatat(dirfd, pathPtr, bufPtr) {
      const path = fsNormalizePath(dirBase(dirfd), cstr(Number(pathPtr)));
      const st = statOf(path);
      if (!st) return -1;
      writeStat(Number(bufPtr), path, st.isDir, st.size);
      return 0;
    },
    lstat(pathPtr, bufPtr) {
      const path = fsNormalizePath("", cstr(Number(pathPtr)));
      const st = statOf(path);
      if (!st) return -1;
      writeStat(Number(bufPtr), path, st.isDir, st.size);
      return 0;
    },
    mkdir(pathPtr) {
      const path = fsNormalizePath("", cstr(Number(pathPtr)));
      if (store.files.has(path)) return -1;
      fsEnsureDirs(store, path);
      store.dirs.add(path);
      onFlush();
      return 0;
    },
    rmdir(pathPtr) {
      const path = fsNormalizePath("", cstr(Number(pathPtr)));
      if (path === "" || !store.dirs.has(path)) return -1;
      const prefix = `${path}/`;
      for (const f of store.files.keys()) {
        if (f.startsWith(prefix)) return -1;
      }
      for (const d of store.dirs) {
        if (d !== path && d.startsWith(prefix)) return -1;
      }
      store.dirs.delete(path);
      onFlush();
      return 0;
    },
    unlink(pathPtr) {
      const path = fsNormalizePath("", cstr(Number(pathPtr)));
      if (!store.files.delete(path)) return -1;
      onFlush();
      return 0;
    },
    ftruncate(fd, size) {
      const entry = fds.get(Number(fd));
      if (!entry || entry.isDir) return -1;
      const n = num(size);
      let data = store.files.get(entry.path) ?? new Uint8Array(0);
      if (n < data.length) {
        data = data.slice(0, n);
      } else if (n > data.length) {
        const grown = new Uint8Array(n);
        grown.set(data, 0);
        data = grown;
      }
      store.files.set(entry.path, data);
      onFlush();
      return 0;
    },
    fsync() {
      onFlush();
      return 0;
    },
    fcntl() {
      return 0;
    },
    __wasi_clock_time_get(_id, _precision, resultPtr) {
      const buf = new Uint8Array(8);
      new DataView(buf.buffer).setBigUint64(0, BigInt(Date.now()) * 1000000n, true);
      writeBytes(Number(resultPtr), buf);
      return 0;
    },
    getentropy(ptr, len) {
      const view = mem().subarray(Number(ptr), Number(ptr) + Number(len));
      try {
        crypto.getRandomValues(view);
      } catch (_) { /* leave zeros */ }
      return 0;
    },
  };

  return { env, flush: onFlush };
}

// --- JS SQLite host ----------------------------------------------------------
//
// The Blood wasm backend talks to SQLite through the host_db_request
// import (JSON request/response, see concord-blood's JsDb layer)
// instead of bsqlite's C file VFS: on wasm32-unknown-unknown the
// Blood runtime's libc write path never reaches the host, so a
// file-backed bsqlite cannot open its database (web Init fails).
// The official SQLite JS/Wasm build (sqlite3.js + sqlite3.wasm +
// sqlite3-opfs-async-proxy.js, downloaded next to worker.js by
// `blooder lib web` / `blooder web` — the godash distribution)
// provides the OPFS VFS; connections are cached per path for the
// worker's lifetime (sync access handle held, reload conflicts
// absorbed by open retry, mirroring godash's go-wasmsqlite).
// When the assets or OPFS are unavailable (node smokes), every
// request fails with a typed error response and the app stays
// fail-closed exactly as before.
function createJsDb() {
  let sqliteMod = null;
  let sqlitePromise = null;
  let sqliteErr = null;
  const byPath = new Map(); // path -> {id, db, refs}
  const byId = new Map(); // id -> entry
  let nextId = 1;

  async function ensureSqlite() {
    if (sqliteMod) return sqliteMod;
    if (sqliteErr) throw sqliteErr;
    if (!sqlitePromise) {
      sqlitePromise = (async () => {
        if (typeof importScripts !== "function") {
          throw new Error("sqlite3.js unavailable (no importScripts)");
        }
        const base =
          typeof self !== "undefined" && self.location && self.location.href
            ? new URL(".", self.location.href).href
            : "";
        importScripts(new URL("sqlite3.js", base).href);
        const init = globalThis.sqlite3InitModule;
        if (typeof init !== "function") {
          throw new Error("sqlite3InitModule missing (sqlite3.js not loaded)");
        }
        sqliteMod = await init({ locateFile: (f) => new URL(f, base).href });
        return sqliteMod;
      })().catch((e) => {
        sqliteErr = e;
        throw e;
      });
    }
    return sqlitePromise;
  }

  function busyWait(ms) {
    const end = Date.now() + ms;
    try {
      Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, ms);
    } catch (_) {
      while (Date.now() < end) { /* spin */ }
    }
  }

  function openOpfs(path) {
    const OpfsDb = sqliteMod && sqliteMod.oo1 && sqliteMod.oo1.OpfsDb;
    if (!OpfsDb) throw new Error("OPFS VFS unavailable in sqlite3 build");
    let lastErr;
    for (let attempt = 0; attempt < 20; attempt++) {
      try {
        return new OpfsDb(path, "c");
      } catch (e) {
        lastErr = e;
        busyWait(100);
      }
    }
    throw lastErr;
  }

  function openConn(path) {
    const cached = byPath.get(path);
    if (cached) {
      cached.refs++;
      return cached;
    }
    const db = openOpfs(path);
    db.exec({
      sql: "PRAGMA journal_mode=TRUNCATE; PRAGMA foreign_keys=ON; PRAGMA busy_timeout=5000;",
    });
    const entry = { id: nextId++, db, refs: 1 };
    byPath.set(path, entry);
    byId.set(entry.id, entry);
    return entry;
  }

  function encodeVal(v) {
    if (v === null || v === undefined) return { t: "null" };
    if (typeof v === "boolean") return { t: "bool", v };
    if (typeof v === "bigint") return { t: "int", v: v.toString() };
    if (typeof v === "number") {
      if (Number.isInteger(v) && Math.abs(v) <= 9007199254740991) {
        return { t: "int", v: String(Math.trunc(v)) };
      }
      return { t: "float", v };
    }
    if (typeof v === "string") return { t: "text", v };
    if (v instanceof Uint8Array) return { t: "blob", v: b64encode(v) };
    if (ArrayBuffer.isView(v)) {
      return { t: "blob", v: b64encode(new Uint8Array(v.buffer, v.byteOffset, v.byteLength)) };
    }
    return { t: "text", v: String(v) };
  }

  function b64encode(bytes) {
    let bin = "";
    const CHUNK = 8192;
    for (let i = 0; i < bytes.length; i += CHUNK) {
      bin += String.fromCharCode.apply(null, bytes.subarray(i, i + CHUNK));
    }
    return btoa(bin);
  }

  function b64decode(s) {
    const bin = atob(s);
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out;
  }

  function decodeParam(p) {
    if (!p || typeof p !== "object") return null;
    switch (p.t) {
      case "null": return null;
      case "bool": return p.v ? 1 : 0;
      case "int": return BigInt(p.v);
      case "float": return Number(p.v);
      case "text": return String(p.v);
      case "blob": return b64decode(String(p.v));
      default: return null;
    }
  }

  function errInfo(e) {
    let code = 1;
    if (e && typeof e.resultCode === "number") code = e.resultCode;
    else if (e && typeof e.code === "number") code = e.code;
    return { code, error: String((e && e.message) || e) };
  }

  function lastRowidOf(db) {
    const stmt = db.prepare("SELECT last_insert_rowid() AS id;");
    try {
      if (!stmt.step()) return 0;
      const v = stmt.get(0);
      return typeof v === "bigint" ? v.toString() : String(Math.trunc(Number(v) || 0));
    } finally {
      stmt.finalize();
    }
  }

  function runOp(db, sql, params, collectRows) {
    const before = db.changes();
    const stmt = db.prepare(sql);
    try {
      if (params.length) stmt.bind(params.map(decodeParam));
      const columns = collectRows ? stmt.getColumnNames([]) : [];
      const rows = [];
      let more = false;
      do {
        more = stmt.step();
        if (more && collectRows) rows.push(stmt.get([]).map(encodeVal));
      } while (more);
      return {
        ok: true,
        columns,
        rows,
        changes: db.changes() - before,
        lastRowid: lastRowidOf(db),
      };
    } finally {
      stmt.finalize();
    }
  }

  function request(dbId, req) {
    try {
      if (!req || typeof req !== "object") throw new Error("bad request");
      switch (req.op) {
        case "open": {
          if (!sqliteMod) throw new Error("sqlite not initialized: " + String((sqliteErr && sqliteErr.message) || "assets missing"));
          const entry = openConn(String(req.path));
          return { ok: true, db: entry.id };
        }
        case "close": {
          const entry = byId.get(Number(dbId));
          if (entry) entry.refs = Math.max(0, entry.refs - 1);
          return { ok: true };
        }
        case "exec_script": {
          const entry = byId.get(Number(dbId));
          if (!entry) throw new Error("unknown db id");
          entry.db.exec({ sql: String(req.sql) });
          return { ok: true, changes: entry.db.changes(), lastRowid: lastRowidOf(entry.db) };
        }
        case "exec":
        case "query": {
          const entry = byId.get(Number(dbId));
          if (!entry) throw new Error("unknown db id");
          return runOp(entry.db, String(req.sql), Array.isArray(req.params) ? req.params : [], req.op === "query");
        }
        default:
          throw new Error("unknown op: " + String(req.op));
      }
    } catch (e) {
      return { ok: false, ...errInfo(e) };
    }
  }

  return { ensureSqlite, request };
}

// --- reverse-call waiter -----------------------------------------------------
//
// Web reverse calls (NIP-07 signing) cannot complete through a
// later delivery: the handler runs synchronously inside one
// gd_deliver and the reply only arrives afterwards. Instead the
// Blood side posts the Push and then BLOCKS the worker thread
// in host_reverse_wait polling an OPFS reply file: a page-side
// companion script (web/nip07-shim.js, no Dart/bridge changes)
// polls the OPFS request file, answers it through the browser
// extension (window.nostr), and writes the reply file; the
// waiter copies it out and the handler resumes — the same
// synchronous semantics as native reverse_call. (SharedArrayBuffer
// slots + BroadcastChannel were tried first; Chrome does not
// deliver SAB-carrying BroadcastChannel messages worker<->page.
// OPFS is shared per origin and works in both directions.)
// File naming is locked by web/reverse_wait_layout.json
// (asserted in tool/web_smoke.mjs). One reverse call is
// outstanding at a time (delivery-driven single thread), slots
// are keyed by reverse id modulo the slot count, and the
// reverse id doubles as the request nonce so a grown-buffer
// retry never re-signs.
const REVERSE_WAIT_LAYOUT = {
  slots: 4,
  reqPrefix: "blooder-rev-req-",
  respPrefix: "blooder-rev-resp-",
};

function createReverseWaiter(getMemory) {
  const L = REVERSE_WAIT_LAYOUT;
  let reqHandles = [];
  let respHandles = [];
  let ready = false;

  async function prepare() {
    try {
      if (
        typeof navigator === "undefined" ||
        !navigator.storage ||
        typeof navigator.storage.getDirectory !== "function" ||
        typeof FileSystemSyncAccessHandle === "undefined"
      ) {
        return;
      }
      const dir = await navigator.storage.getDirectory();
      const reqs = [];
      const resps = [];
      for (let i = 0; i < L.slots; i++) {
        const rq = await dir.getFileHandle(L.reqPrefix + i + ".json", { create: true });
        const rp = await dir.getFileHandle(L.respPrefix + i + ".json", { create: true });
        reqs.push(await rq.createSyncAccessHandle());
        resps.push(await rp.createSyncAccessHandle());
      }
      reqHandles = reqs;
      respHandles = resps;
      ready = true;
    } catch (_) {
      ready = false;
    }
  }

  function b64encode(bytes) {
    let bin = "";
    const CHUNK = 8192;
    for (let i = 0; i < bytes.length; i += CHUNK) {
      bin += String.fromCharCode.apply(null, bytes.subarray(i, i + CHUNK));
    }
    return btoa(bin);
  }

  function b64decode(s) {
    const bin = atob(s);
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out;
  }

  const scratch = (() => {
    try {
      return new Int32Array(new SharedArrayBuffer(4));
    } catch (_) {
      return null;
    }
  })();

  function sleepSlice(ms) {
    if (scratch) {
      Atomics.wait(scratch, 0, 0, ms);
    } else {
      const end = Date.now() + ms;
      while (Date.now() < end) { /* spin fallback */ }
    }
  }

  function readReply(slot, nonce) {
    const h = respHandles[slot];
    const buf = new Uint8Array(4 * 1024 * 1024);
    let n = 0;
    try {
      n = h.read(buf, { at: 0 });
    } catch (_) {
      return null;
    }
    if (!n) return null;
    try {
      const parsed = JSON.parse(new TextDecoder().decode(buf.subarray(0, n)));
      if (!parsed || parsed.nonce !== nonce) return null;
      return b64decode(String(parsed.payloadB64 || ""));
    } catch (_) {
      return null;
    }
  }

  // Block until the page shim answers the reverse call with
  // this id, copy the reply to outPtr, return its length as
  // BigInt (i64 ABI). -2n = outCap too small (reply file stays
  // for a grown retry), -1n = timeout/unavailable.
  function waitFor(id, typePtr, typeLen, payloadPtr, payloadLen, outPtr, outCap, timeoutMs) {
    if (!ready) return -1n;
    const slot = (((Number(id) % L.slots) + L.slots) % L.slots);
    const nonce = String(id);
    // A previous attempt may have left the reply behind (the
    // caller retries with a bigger buffer): consume it first
    // without re-asking the shim.
    const existing = readReply(slot, nonce);
    if (!existing) {
      const mem = () => new Uint8Array(getMemory().buffer);
      const typeText = new TextDecoder().decode(
        mem().subarray(Number(typePtr), Number(typePtr) + Number(typeLen)),
      );
      const payload = mem()
        .subarray(Number(payloadPtr), Number(payloadPtr) + Number(payloadLen))
        .slice();
      const reqText = JSON.stringify({
        nonce,
        type: typeText,
        payloadB64: b64encode(payload),
      });
      const reqBytes = new TextEncoder().encode(reqText);
      const rq = reqHandles[slot];
      rq.truncate(0);
      rq.write(reqBytes, { at: 0 });
      rq.flush();
    }
    const deadline = Date.now() + Math.max(0, Number(timeoutMs));
    for (;;) {
      const reply = readReply(slot, nonce);
      if (reply) {
        if (reply.length > Number(outCap)) return -2n;
        new Uint8Array(getMemory().buffer, Number(outPtr), reply.length).set(reply);
        try {
          respHandles[slot].truncate(0);
          respHandles[slot].flush();
        } catch (_) { /* stale reply is nonce-mismatched next time */ }
        return BigInt(reply.length);
      }
      const remain = deadline - Date.now();
      if (remain <= 0) return -1n;
      sleepSlice(Math.min(remain, 10));
    }
  }

  return { prepare, waitFor, ready: () => ready };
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
 *   fs: 'memory' | 'opfs' (default auto: OPFS image where sync
 *     access handles exist, else in-memory)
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
    const text = BLOODER_FATAL_PREFIX + kind + (detail ? ": " + detail : "");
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

  // WASI filesystem (see createWasiFs): in-memory by default,
  // OPFS-image-backed where available (options.fs: 'memory' |
  // 'opfs' | auto). Loaded before instantiation in init().
  const fsStore = createFsStore();
  let fsSave = () => {};
  const fsMode = options.fs ?? "auto";
  async function prepareFs() {
    if (fsMode === "memory") return;
    const loaded = await createOpfsFsImage();
    if (loaded) {
      fsStore.files = loaded.store.files;
      fsStore.dirs = loaded.store.dirs;
      fsStore.inos = loaded.store.inos;
      fsStore.nextIno = loaded.store.nextIno;
      fsSave = loaded.save;
    }
  }
  const wasiFs = createWasiFs(fsStore, memory, () => fsSave(fsStore));
  const jsDb = createJsDb();
  const reverseWaiter = createReverseWaiter(memory);
  // Session-scoped string KV for the wasm side (e.g. std.hot
  // box handles that must be rediscovered across gd_* calls).
  // In-memory only: same lifetime as the boxes it locates.
  const hostState = new Map();

  const env = {
    host_post(port, ptr, len) {
      const bytes = view(ptr, len).slice();
      routeFrame(port, bytes);
      return 0;
    },
    host_now_ms() {
      return BigInt(Math.trunc(nowMs()));
    },
    host_is_web() {
      return 1;
    },
    // Session KV: returns byte count written (-1 absent, -2
    // buffer too small). Key/value are raw byte strings.
    host_state_get(keyPtr, keyLen, outPtr, outCap) {
      const key = new TextDecoder().decode(view(Number(keyPtr), Number(keyLen)));
      const v = hostState.get(key);
      if (v === undefined) return -1n;
      const bytes = new TextEncoder().encode(v);
      if (bytes.length > Number(outCap)) return -2n;
      view(Number(outPtr), bytes.length).set(bytes);
      return BigInt(bytes.length);
    },
    host_state_set(keyPtr, keyLen, valPtr, valLen) {
      const key = new TextDecoder().decode(view(Number(keyPtr), Number(keyLen)));
      const val = new TextDecoder().decode(view(Number(valPtr), Number(valLen)));
      hostState.set(key, val);
      return 0;
    },
    // Block the delivery thread until the page shim answers a
    // reverse call (see createReverseWaiter). Returns the reply
    // byte count (BigInt, i64 ABI), -2n when outCap is too
    // small, -1n on timeout/unavailable.
    host_reverse_wait(id, typePtr, typeLen, payloadPtr, payloadLen, outPtr, outCap, timeoutMs) {
      return reverseWaiter.waitFor(Number(id), Number(typePtr), Number(typeLen), Number(payloadPtr), Number(payloadLen), Number(outPtr), Number(outCap), Number(timeoutMs));
    },
    // JSON request/response against the JS SQLite host (see
    // createJsDb). Returns the response byte count written to
    // outPtr, -2 when outCap is too small (caller grows and
    // retries), or -1 on a transport-level failure.
    host_db_request(dbId, reqPtr, reqLen, outPtr, outCap) {
      let resp;
      try {
        const reqText = new TextDecoder().decode(view(Number(reqPtr), Number(reqLen)));
        resp = jsDb.request(Number(dbId), JSON.parse(reqText));
      } catch (e) {
        resp = { ok: false, code: 1, error: String((e && e.message) || e) };
      }
      const bytes = new TextEncoder().encode(JSON.stringify(resp));
      if (bytes.length > Number(outCap)) return -2n;
      view(Number(outPtr), bytes.length).set(bytes);
      return BigInt(bytes.length);
    },
  };
  for (const [name, fn] of Object.entries(wasiFs.env)) {
    if (!(name in env)) env[name] = fn;
  }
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
      await prepareFs();
      // Best-effort: assets may be absent (bare runtime, node
      // smokes); DB requests then fail with typed errors instead
      // of breaking instantiation.
      await jsDb.ensureSqlite().catch(() => {});
      await reverseWaiter.prepare();
      const mod =
        wasmSource instanceof WebAssembly.Module
          ? wasmSource
          : await WebAssembly.compile(wasmSource);
      // Native-only shim symbols (Blooder_*/GoDart_*/Dart_*) are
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
  globalThis.__blooderWebInternals = { parseRequestPort, isDoneFrame, makeRingWriter, createWasiFs, createFsStore, fsSerializeImage, fsParseImage, createJsDb, createReverseWaiter, REVERSE_WAIT_LAYOUT };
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
        postMessage(BLOODER_FATAL_PREFIX + 'bootstrap: ' + (e && e.message ? e.message : e));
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
