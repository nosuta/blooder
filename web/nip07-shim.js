// blooder NIP-07 page shim (browser main world).
//
// Include from the app page (web/index.html):
//   <script src="nip07-shim.js"></script>
//
// Why this exists: the blooder web worker cannot wait for a
// reverse reply delivered later (delivery-driven dispatch),
// and window.nostr is only reachable from the page. Instead
// the worker, inside host_reverse_wait, writes the request
// {nonce, type, payloadB64} into an OPFS file and polls the
// matching reply file; this shim polls the OPFS request
// files, answers through the browser extension (window.nostr
// signEvent / nip44Encrypt / nip44Decrypt), writes
// {nonce, payloadB64} to the reply file, and truncates the
// request. No Dart bridge involvement: the Dart-side signer
// must NOT also be installed, or the user would be prompted
// twice. (SharedArrayBuffer + BroadcastChannel was tried
// first; Chrome does not deliver SAB-carrying channel
// messages between worker and page. OPFS is shared per
// origin and sync-accessible from the worker.)
//
// Protocol (web/reverse_wait_layout.json, lockstep with
// worker.js): slot = reverse id modulo slots; request file
// blooder-rev-req-<slot>.json, reply file
// blooder-rev-resp-<slot>.json; the reverse id is the nonce,
// so a grown-buffer retry on the worker side never re-asks.
//
// Requires a secure context (OPFS). Without window.nostr (or
// on any failure) the reply payload is empty, which the Blood
// side maps to its usual honest "extension returned no
// event" failure.
(function () {
  "use strict";
  var LAYOUT = {
    slots: 4,
    reqPrefix: "blooder-rev-req-",
    respPrefix: "blooder-rev-resp-",
  };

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

  function b64encode(bytes) {
    var bin = "";
    var CHUNK = 8192;
    for (var i = 0; i < bytes.length; i += CHUNK) {
      bin += String.fromCharCode.apply(null, bytes.subarray(i, i + CHUNK));
    }
    return btoa(bin);
  }

  function b64decode(s) {
    var bin = atob(s);
    var out = new Uint8Array(bin.length);
    for (var i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out;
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
        var ct = await nostr.nip44Encrypt(fieldStr(f, 2), fieldStr(f, 1));
        return encodeReply(String(ct));
      }
      if (pushType.endsWith("/Nip44Decrypt")) {
        var pt = await nostr.nip44Decrypt(fieldStr(f, 2), fieldStr(f, 1));
        return encodeReply(String(pt));
      }
      return empty;
    } catch (_) {
      return empty;
    }
  }

  (async function () {
    var dir;
    try {
      dir = await navigator.storage.getDirectory();
    } catch (_) {
      return;
    }
    var seen = new Set();
    setInterval(async function () {
      for (var slot = 0; slot < LAYOUT.slots; slot++) {
        var reqText;
        try {
          var rq = await dir.getFileHandle(LAYOUT.reqPrefix + slot + ".json");
          var rf = await rq.getFile();
          if (rf.size === 0) continue;
          reqText = await rf.text();
        } catch (_) {
          continue;
        }
        var req;
        try {
          req = JSON.parse(reqText);
        } catch (_) {
          continue;
        }
        var key = slot + ":" + req.nonce;
        if (seen.has(key)) continue;
        seen.add(key);
        if (seen.size > 1024) seen.clear();
        var reply = await handleRequest(req.type, b64decode(String(req.payloadB64 || "")));
        try {
          var rp = await dir.getFileHandle(LAYOUT.respPrefix + slot + ".json", { create: true });
          var w = await rp.createWritable();
          await w.write(JSON.stringify({ nonce: req.nonce, payloadB64: b64encode(reply) }));
          await w.close();
        } catch (_) { /* worker side times out honestly */ }
        try {
          var rq2 = await dir.getFileHandle(LAYOUT.reqPrefix + slot + ".json");
          var rw = await rq2.createWritable();
          await rw.write("");
          await rw.close();
        } catch (_) { /* seen-set guards re-reads */ }
      }
    }, 25);
  })();
})();
