// blooder page shim (browser main world): NIP-07 signer bridge
// and WebSocket relay bridge for the blooder web worker.
//
// Include from the app page BEFORE the app bootstrap creates
// its worker (web/index.html puts this script tag ahead of
// flutter_bootstrap.js):
//   <script src="web-shim.js"></script>
//
// Why this exists: the blooder web worker runs handlers
// synchronously inside one gd_deliver, so it cannot receive
// replies through later deliveries, and window.nostr plus
// browser WebSockets are only reachable from the page. The
// shim creates a SharedArrayBuffer, captures the app's Worker
// instances (constructor wrap below), posts the SAB directly
// to the blooder worker (MessagePort delivery works; in
// Chrome, BroadcastChannel silently drops SAB-carrying
// messages), and then polls the shared slots: reverse-call
// requests are answered through window.nostr
// (signEvent / nip44 encrypt+decrypt), and WebSocket
// connect/send/close commands run against real sockets whose
// inbound messages land in per-slot inboxes. The worker
// blocks in Atomics.wait on slot states — the same
// synchronous semantics as native. (OPFS files were tried
// first: the worker's sync access handles lock files against
// shim writes for the whole handler duration.)
//
// No Dart bridge involvement: the Dart-side signer must NOT
// also be installed, or the user would be prompted twice.
// Layout is locked by web/sab_layout.json (mirrored below).
//
// Requires a secure context with cross-origin isolation
// (SharedArrayBuffer). Without it — or without window.nostr
// — operations fail honestly on the Blood side (timeouts /
// empty replies), exactly like a missing extension.
(function () {
  "use strict";

  // --- capture the app's workers -------------------------------------------
  // Installed at script load, before flutter_bootstrap creates
  // the blooder worker, so the constructor wrap sees it.
  var capturedWorkers = [];
  try {
    var RealWorker = window.Worker;
    if (RealWorker) {
      window.Worker = function (scriptURL, options) {
        var w = new RealWorker(scriptURL, options);
        capturedWorkers.push(w);
        offerSab();
        return w;
      };
      window.Worker.prototype = RealWorker.prototype;
    }
  } catch (_) { /* no Worker: shim stays inert */ }

  // --- shared buffer ---------------------------------------------------------
  var SAB_LAYOUT = {
    totalBytes: 18089408,
    headerBytes: 64,
    reverse: { slots: 4, slotBytes: 65600, headerBytes: 64, maxPayload: 65536, offset: 64 },
    wsCmd: { offset: 262464, slotBytes: 1048640, headerBytes: 64, maxPayload: 1048576 },
    wsResp: { offset: 1311104, slotBytes: 64 },
    wsInbox: { slots: 16, slotBytes: 1048640, headerBytes: 64, maxPayload: 1048576, offset: 1311168 },
  };
  var sab = null;
  var i32 = null;
  var u8 = null;
  try {
    sab = new SharedArrayBuffer(SAB_LAYOUT.totalBytes);
    i32 = new Int32Array(sab);
    u8 = new Uint8Array(sab);
  } catch (_) {
    sab = null;
  }

  function offerSab() {
    if (!sab || !i32) return;
    if (Atomics.load(i32, 0) === 1) return;
    for (var i = 0; i < capturedWorkers.length; i++) {
      try {
        capturedWorkers[i].postMessage({ type: "blooder-sab", sab: sab });
      } catch (_) { /* worker gone; retry next tick */ }
    }
  }
  if (sab) setInterval(offerSab, 250);

  // --- minimal protobuf helpers (Nip07ReverseService payloads) -------------
  function readVarint(buf, pos) {
    var value = 0;
    var shift = 0;
    for (;;) {
      var b = buf[pos++];
      value |= (b & 0x7f) << shift;
      if (!(b & 0x80)) break;
      shift += 7;
    }
    return [value >>> 0, pos];
  }

  function parseFields(buf) {
    var out = new Map();
    var pos = 0;
    while (pos < buf.length) {
      var tag = readVarint(buf, pos);
      pos = tag[1];
      var field = tag[0] >>> 3;
      var wire = tag[0] & 7;
      if (wire === 0) {
        var nv = readVarint(buf, pos);
        out.set(field, nv[0]);
        pos = nv[1];
      } else if (wire === 2) {
        var len = readVarint(buf, pos);
        pos = len[1];
        out.set(field, buf.subarray(pos, pos + len[0]));
        pos += len[0];
      } else {
        break;
      }
    }
    return out;
  }

  function varintBytes(v) {
    var out = [];
    var x = v >>> 0;
    do {
      var b = x & 0x7f;
      x >>>= 7;
      if (x) b |= 0x80;
      out.push(b);
    } while (x);
    return out;
  }

  function encodeReply(text) {
    var payload = new TextEncoder().encode(text);
    var head = [0x0a].concat(varintBytes(payload.length));
    var out = new Uint8Array(head.length + payload.length);
    out.set(head, 0);
    out.set(payload, head.length);
    return out;
  }

  function fieldStr(fields, n) {
    var v = fields.get(n);
    return v ? new TextDecoder().decode(v) : "";
  }

  async function handleRequest(pushType, payload) {
    var empty = new Uint8Array(0);
    try {
      var nostr = window.nostr;
      if (!nostr) return empty;
      var f = parseFields(payload);
      if (pushType.endsWith("/SignEvent")) {
        var event = JSON.parse(fieldStr(f, 1));
        var signed = await nostr.signEvent(event);
        return encodeReply(JSON.stringify(signed));
      }
      if (pushType.endsWith("/Nip44Encrypt")) {
        var peer = fieldStr(f, 2);
        var plain = fieldStr(f, 1);
        var ct = nostr.nip44 && typeof nostr.nip44.encrypt === "function"
          ? await nostr.nip44.encrypt(peer, plain)
          : await nostr.nip44Encrypt(peer, plain);
        return encodeReply(String(ct));
      }
      if (pushType.endsWith("/Nip44Decrypt")) {
        var peer2 = fieldStr(f, 2);
        var cipher = fieldStr(f, 1);
        var pt = nostr.nip44 && typeof nostr.nip44.decrypt === "function"
          ? await nostr.nip44.decrypt(peer2, cipher)
          : await nostr.nip44Decrypt(peer2, cipher);
        return encodeReply(String(pt));
      }
      return empty;
    } catch (_) {
      return empty;
    }
  }

  // --- reverse-call slots ----------------------------------------------------
  if (sab) {
    var revBusy = false;
    setInterval(async function () {
      if (revBusy) return;
      revBusy = true;
      try {
        var R = SAB_LAYOUT.reverse;
        for (var slot = 0; slot < R.slots; slot++) {
          var base = R.offset + slot * R.slotBytes;
          var w = base / 4;
          if (Atomics.load(i32, w) !== 1) continue;
          var typeLen = i32[w + 3];
          var len = i32[w + 1];
          var nonce = i32[w + 2];
          var type = new TextDecoder().decode(u8.subarray(base + 16, base + 16 + typeLen).slice());
          var payload = u8.subarray(base + R.headerBytes, base + R.headerBytes + len).slice();
          var reply = await handleRequest(type, payload);
          if (reply.length <= R.maxPayload) {
            u8.set(reply, base + R.headerBytes);
            i32[w + 1] = reply.length;
          } else {
            i32[w + 1] = 0;
          }
          i32[w + 2] = nonce;
          Atomics.store(i32, w, 2);
          Atomics.notify(i32, w);
        }
      } finally {
        revBusy = false;
      }
    }, 5);
  }

  // --- WebSocket relay bridge --------------------------------------------------
  var wsBySlot = new Map();

  function wsDrain(slot) {
    var entry = wsBySlot.get(slot);
    if (!entry) return;
    var IN = SAB_LAYOUT.wsInbox;
    var base = IN.offset + slot * IN.slotBytes;
    var w = base / 4;
    if (Atomics.load(i32, w) !== 0) return;
    if (entry.queue.length) {
      var bytes = entry.queue.shift();
      if (bytes.length > IN.maxPayload) {
        Atomics.store(i32, w, 3);
      } else {
        u8.set(bytes, base + IN.headerBytes);
        i32[w + 1] = bytes.length;
        Atomics.store(i32, w, 2);
      }
      Atomics.notify(i32, w);
      return;
    }
    if (entry.closed) {
      wsBySlot.delete(slot);
      Atomics.store(i32, w, 3);
      Atomics.notify(i32, w);
    }
  }

  async function wsConnect(url) {
    var IN = SAB_LAYOUT.wsInbox;
    var slot = -1;
    for (var i = 0; i < IN.slots; i++) {
      if (!wsBySlot.has(i)) {
        slot = i;
        break;
      }
    }
    if (slot < 0) return { ok: false, conn: 0 };
    var ws;
    try {
      ws = new WebSocket(url);
    } catch (_) {
      return { ok: false, conn: 0 };
    }
    ws.binaryType = "arraybuffer";
    // Clear stale state from the slot's previous occupant.
    Atomics.store(i32, (SAB_LAYOUT.wsInbox.offset + slot * SAB_LAYOUT.wsInbox.slotBytes) / 4, 0);
    var entry = { ws: ws, queue: [], closed: false };
    wsBySlot.set(slot, entry);
    ws.onmessage = function (ev) {
      entry.queue.push(
        typeof ev.data === "string" ? new TextEncoder().encode(ev.data) : new Uint8Array(ev.data),
      );
      wsDrain(slot);
    };
    ws.onclose = function () {
      entry.closed = true;
      wsDrain(slot);
    };
    return await new Promise(function (resolve) {
      var done = false;
      var timer = setTimeout(function () {
        if (done) return;
        done = true;
        try { ws.close(); } catch (_) { /* ignore */ }
        wsBySlot.delete(slot);
        resolve({ ok: false, conn: 0 });
      }, 10000);
      ws.onopen = function () {
        if (done) return;
        done = true;
        clearTimeout(timer);
        resolve({ ok: true, conn: slot });
      };
      ws.onerror = function () {
        if (done) return;
        done = true;
        clearTimeout(timer);
        wsBySlot.delete(slot);
        resolve({ ok: false, conn: 0 });
      };
    });
  }

  async function wsCmdHandle(op, conn, payload, code) {
    if (op === 1) {
      return wsConnect(new TextDecoder().decode(payload));
    }
    if (op === 2) {
      var entry = wsBySlot.get(conn);
      if (!entry || entry.ws.readyState !== 1) return { ok: false, conn: 0 };
      try {
        entry.ws.send(new TextDecoder().decode(payload));
        return { ok: true, conn: conn };
      } catch (_) {
        return { ok: false, conn: 0 };
      }
    }
    if (op === 3) {
      var closing = wsBySlot.get(conn);
      if (closing) {
        try { closing.ws.close(code || 1000, new TextDecoder().decode(payload)); } catch (_) { /* ignore */ }
      }
      return { ok: true, conn: conn };
    }
    return { ok: false, conn: 0 };
  }

  if (sab) {
    var wsBusy = false;
    setInterval(async function () {
      if (wsBusy) return;
      wsBusy = true;
      try {
        for (var slot of Array.from(wsBySlot.keys())) {
          wsDrain(slot);
        }
        var C = SAB_LAYOUT.wsCmd;
        var cw = C.offset / 4;
        if (Atomics.load(i32, cw) !== 1) return;
        var op = i32[cw + 2];
        var conn = i32[cw + 3];
        var len = i32[cw + 1];
        var code = i32[cw + 4];
        var payload = u8.subarray(C.offset + C.headerBytes, C.offset + C.headerBytes + len).slice();
        var res = await wsCmdHandle(op, conn, payload, code);
        var rw = SAB_LAYOUT.wsResp.offset / 4;
        i32[rw + 2] = res.ok ? 1 : 0;
        i32[rw + 3] = res.conn || 0;
        Atomics.store(i32, cw, 0);
        Atomics.store(i32, rw, 1);
        Atomics.notify(i32, rw);
      } finally {
        wsBusy = false;
      }
    }, 5);
  }
})();
