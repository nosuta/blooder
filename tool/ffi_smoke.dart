// Vertical smoke test for blooder's native ABI (Phase 1 gate), using
// only dart:ffi — no Flutter needed. Exercises the same symbols and
// BytesContainer contract the Flutter bridge uses:
//
//   InitializeDartAPI(NativeApi.initializeApiDLData)
//   RPC(port, container)          // container freed right after return
//   pointer address posted back on the Dart port
//   FreeBytesContainer(container)
//
// Covers: Init handshake, unary Ping (with immediate request-container
// free, proving the shim snapshot ownership), Feed stream + port
// cancel, Push, and an Ask reverse call (Dart replies via
// ReverseResponse). Envelopes are hand-encoded protobuf, parsed by a
// minimal hand-written reader.
//
// Run (macOS):
//   blood build blooder.initialize_dart_api --emit cdylib -o /tmp/libblooder.dylib
//   dart tool/ffi_smoke.dart /tmp/libblooder.dylib
//
// Exits 0 on PASS, 1 on any failure. No protobuf package required.

import 'dart:async';
import 'dart:convert';
import 'dart:ffi' as ffi;
import 'dart:isolate';
import 'dart:typed_data';

final class BytesContainer extends ffi.Struct {
  external ffi.Pointer<ffi.Void> message;

  @ffi.Int()
  external int size;
}

typedef _InitNative = ffi.Int64 Function(ffi.Pointer<ffi.Void>);
typedef _InitDart = int Function(ffi.Pointer<ffi.Void>);
typedef _RpcNative = ffi.Void Function(
  ffi.Int64,
  ffi.Pointer<BytesContainer>,
);
typedef _RpcDart = void Function(int, ffi.Pointer<BytesContainer>);
typedef _FreeNative = ffi.Void Function(ffi.Pointer<BytesContainer>);
typedef _FreeDart = void Function(ffi.Pointer<BytesContainer>);
typedef _HotNative = ffi.Int32 Function(
  ffi.Pointer<ffi.Void>,
  ffi.Pointer<ffi.Void>,
);
typedef _HotDart = int Function(ffi.Pointer<ffi.Void>, ffi.Pointer<ffi.Void>);
typedef _MallocNative = ffi.Pointer<ffi.Void> Function(ffi.IntPtr);
typedef _MallocDart = ffi.Pointer<ffi.Void> Function(int);
typedef _FreeMemNative = ffi.Void Function(ffi.Pointer<ffi.Void>);
typedef _FreeMemDart = void Function(ffi.Pointer<ffi.Void>);

// ---------------------------------------------------------------------------
// tiny protobuf writer

void writeVarint(BytesBuilder out, int value) {
  var v = value.toUnsigned(64);
  while (v > 0x7f) {
    out.addByte((v & 0x7f) | 0x80);
    v >>= 7;
  }
  out.addByte(v);
}

void writeTag(BytesBuilder out, int field, int wireType) {
  writeVarint(out, (field << 3) | wireType);
}

void writeBytesField(BytesBuilder out, int field, List<int> bytes) {
  writeTag(out, field, 2);
  writeVarint(out, bytes.length);
  out.add(bytes);
}

void writeStringField(BytesBuilder out, int field, String value) {
  writeBytesField(out, field, utf8.encode(value));
}

void writeIntField(BytesBuilder out, int field, int value) {
  if (value != 0) {
    writeTag(out, field, 0);
    writeVarint(out, value);
  }
}

/// Request { port, init { push_port } }
Uint8List initRequest(int port, int pushPort) {
  final init = BytesBuilder(copy: false);
  writeIntField(init, 1, pushPort);
  final req = BytesBuilder(copy: false);
  writeIntField(req, 5, port);
  writeBytesField(req, 1, init.takeBytes());
  return req.takeBytes();
}

/// Request { port, rpc_request { path, payload } }
Uint8List rpcRequest(int port, String path, List<int> payload) {
  final rpc = BytesBuilder(copy: false);
  writeStringField(rpc, 1, path);
  writeBytesField(rpc, 2, payload);
  final req = BytesBuilder(copy: false);
  writeIntField(req, 5, port);
  writeBytesField(req, 10, rpc.takeBytes());
  return req.takeBytes();
}

/// Request { port, cancel { port: target, code, message } }
Uint8List cancelRequest(int port, int target) {
  final cancel = BytesBuilder(copy: false);
  writeIntField(cancel, 1, 1);
  writeStringField(cancel, 2, 'cancel');
  writeIntField(cancel, 3, target);
  final req = BytesBuilder(copy: false);
  writeIntField(req, 5, port);
  writeBytesField(req, 4, cancel.takeBytes());
  return req.takeBytes();
}

/// Request { port, reverse_response { reverse_port, payload } }
Uint8List reverseResponseRequest(int port, int reversePort, List<int> payload) {
  final rr = BytesBuilder(copy: false);
  writeIntField(rr, 1, reversePort);
  writeBytesField(rr, 2, payload);
  final req = BytesBuilder(copy: false);
  writeIntField(req, 5, port);
  writeBytesField(req, 11, rr.takeBytes());
  return req.takeBytes();
}

// ---------------------------------------------------------------------------
// tiny protobuf reader for Response

class Resp {
  String kind = 'none';
  int code = 0;
  String message = '';
  String pushType = '';
  List<int> payload = const [];
  int reversePort = 0;
}

Resp parseResponse(Uint8List bytes) {
  final resp = Resp();
  var pos = 0;
  int readVarint() {
    var result = 0;
    var shift = 0;
    while (true) {
      final b = bytes[pos++];
      result |= (b & 0x7f) << shift;
      if (b < 0x80) return result;
      shift += 7;
    }
  }

  List<int> readLenBytes() {
    final len = readVarint();
    final out = bytes.sublist(pos, pos + len);
    pos += len;
    return out;
  }

  void parseError(List<int> body) {
    var p = 0;
    int rv() {
      var r = 0;
      var s = 0;
      while (true) {
        final b = body[p++];
        r |= (b & 0x7f) << s;
        if (b < 0x80) return r;
        s += 7;
      }
    }

    while (p < body.length) {
      final tag = rv();
      final field = tag >> 3;
      final wire = tag & 7;
      if (wire == 0) {
        final v = rv();
        if (field == 1) resp.code = v;
      } else if (wire == 2) {
        final len = rv();
        final chunk = body.sublist(p, p + len);
        p += len;
        if (field == 2) resp.message = utf8.decode(chunk);
      } else {
        break;
      }
    }
  }

  while (pos < bytes.length) {
    final tag = readVarint();
    final field = tag >> 3;
    final wire = tag & 7;
    if (wire == 0) {
      final v = readVarint();
      if (field == 12) resp.code = v; // request_port (unused natively)
    } else if (wire == 2) {
      final body = readLenBytes();
      switch (field) {
        case 1:
          resp.kind = 'error';
          parseError(body);
        case 6:
          resp.kind = 'done';
          parseError(body);
        case 7:
          resp.kind = 'push';
          parsePush(body, resp);
        case 10:
          resp.kind = 'rpc';
          resp.payload = parseRpcResponse(body);
      }
    } else {
      break;
    }
  }
  return resp;
}

void parsePush(List<int> body, Resp resp) {
  var p = 0;
  int rv() {
    var r = 0;
    var s = 0;
    while (true) {
      final b = body[p++];
      r |= (b & 0x7f) << s;
      if (b < 0x80) return r;
      s += 7;
    }
  }

  while (p < body.length) {
    final tag = rv();
    final field = tag >> 3;
    final wire = tag & 7;
    if (wire == 0) {
      final v = rv();
      if (field == 3) resp.reversePort = v;
    } else if (wire == 2) {
      final len = rv();
      final chunk = body.sublist(p, p + len);
      p += len;
      if (field == 1) resp.pushType = utf8.decode(chunk);
      if (field == 2) resp.payload = chunk;
    } else {
      break;
    }
  }
}

List<int> parseRpcResponse(List<int> body) {
  var p = 0;
  int rv() {
    var r = 0;
    var s = 0;
    while (true) {
      final b = body[p++];
      r |= (b & 0x7f) << s;
      if (b < 0x80) return r;
      s += 7;
    }
  }

  while (p < body.length) {
    final tag = rv();
    final field = tag >> 3;
    final wire = tag & 7;
    if (wire == 2) {
      final len = rv();
      final chunk = body.sublist(p, p + len);
      p += len;
      if (field == 1) return chunk;
    } else if (wire == 0) {
      rv();
    } else {
      break;
    }
  }
  return const [];
}

// ---------------------------------------------------------------------------

class PortQueue {
  PortQueue(ReceivePort port) {
    _sub = port.listen((dynamic msg) {
      final addr = msg as int;
      final bytes = _readContainer(addr);
      if (_waiter != null) {
        final w = _waiter!;
        _waiter = null;
        w.complete(bytes);
      } else {
        _queue.add(bytes);
      }
    });
  }

  final List<Uint8List> _queue = [];
  Completer<Uint8List>? _waiter;
  late final StreamSubscription<dynamic> _sub;

  Uint8List Function(int addr) _readContainer = (_) => Uint8List(0);

  Future<Uint8List> next() {
    if (_queue.isNotEmpty) return Future.value(_queue.removeAt(0));
    final c = Completer<Uint8List>();
    _waiter = c;
    return c.future.timeout(const Duration(seconds: 10));
  }

  Future<Resp> nextResp() async => parseResponse(await next());

  void dispose() => _sub.cancel();
}

int _failures = 0;

void check(bool cond, String label) {
  if (cond) {
    print('  ok: $label');
  } else {
    _failures++;
    print('  FAIL: $label');
  }
}

Future<void> main(List<String> args) async {
  if (args.isEmpty) {
    print('usage: dart tool/ffi_smoke.dart <libblooder>');
    return;
  }

  final lib = ffi.DynamicLibrary.open(args.first);
  final init = lib.lookupFunction<_InitNative, _InitDart>('InitializeDartAPI');
  final rpc = lib.lookupFunction<_RpcNative, _RpcDart>('RPC');
  final freeContainer = lib.lookupFunction<_FreeNative, _FreeDart>(
    'FreeBytesContainer',
  );
  final hotAdd = lib.lookupFunction<_HotNative, _HotDart>('CalcService_Add');

  final process = ffi.DynamicLibrary.process();
  final malloc = process
      .lookupFunction<_MallocNative, _MallocDart>('malloc');
  final freeMem = process
      .lookupFunction<_FreeMemNative, _FreeMemDart>('free');

  Uint8List readContainer(int addr) {
    final ptr = ffi.Pointer<BytesContainer>.fromAddress(addr);
    final size = ptr.ref.size;
    final bytes = size > 0
        ? Uint8List.fromList(
            ptr.ref.message.cast<ffi.Uint8>().asTypedList(size),
          )
        : Uint8List(0);
    freeContainer(ptr);
    return bytes;
  }

  void sendRequest(int port, Uint8List envelope) {
    final container = malloc(ffi.sizeOf<BytesContainer>())
        .cast<BytesContainer>();
    final buffer = malloc(envelope.length);
    buffer.cast<ffi.Uint8>().asTypedList(envelope.length).setAll(
          0,
          envelope,
        );
    container.ref.message = buffer.cast<ffi.Void>();
    container.ref.size = envelope.length;
    rpc(port, container);
    // The Dart bridge frees the request container as soon as RPC
    // returns; blooder must have snapshotted it in the shim queue.
    freeMem(buffer);
    freeMem(container.cast<ffi.Void>());
  }

  // 0. Initialize.
  final rc = init(ffi.NativeApi.initializeApiDLData);
  check(rc == 0, 'InitializeDartAPI returns 0 (got $rc)');
  if (rc != 0) return;

  final reqPort = ReceivePort();
  final pushPort = ReceivePort();
  final reqQ = PortQueue(reqPort).._readContainer = readContainer;
  final pushQ = PortQueue(pushPort).._readContainer = readContainer;
  final reqNative = reqPort.sendPort.nativePort;
  final pushNative = pushPort.sendPort.nativePort;

  print('init handshake');
  sendRequest(reqNative, initRequest(reqNative, pushNative));
  // Default Phase 1 entry point fails, so an Error precedes Done.
  var resp = await reqQ.nextResp();
  check(resp.kind == 'error', 'init posts Error (no entry point) [${resp.kind}]');
  resp = await reqQ.nextResp();
  check(resp.kind == 'done', 'init posts Done [${resp.kind}]');

  print('unary Ping (request container freed immediately)');
  sendRequest(
    reqNative,
    rpcRequest(reqNative, '/echo.Echo/Ping', utf8.encode('hello-blooder')),
  );
  resp = await reqQ.nextResp();
  check(resp.kind == 'rpc', 'ping rpc_response [${resp.kind}]');
  check(utf8.decode(resp.payload) == 'hello-blooder', 'ping echoes payload');
  resp = await reqQ.nextResp();
  check(resp.kind == 'done', 'ping posts Done [${resp.kind}]');

  print('stream Feed');
  sendRequest(reqNative, rpcRequest(reqNative, '/echo.Echo/Feed', const []));
  for (var i = 0; i < 4; i++) {
    resp = await reqQ.nextResp();
    check(
      resp.kind == 'rpc' && utf8.decode(resp.payload) == 'frame-$i',
      'feed frame $i [${resp.kind} ${utf8.decode(resp.payload, allowMalformed: true)}]',
    );
  }
  resp = await reqQ.nextResp();
  check(resp.kind == 'done', 'feed posts Done [${resp.kind}]');

  print('stream Feed + cancel');
  final feedPort = ReceivePort();
  final feedQ = PortQueue(feedPort).._readContainer = readContainer;
  final feedNative = feedPort.sendPort.nativePort;
  sendRequest(feedNative, rpcRequest(feedNative, '/echo.Echo/Feed', const []));
  resp = await feedQ.nextResp();
  check(resp.kind == 'rpc', 'cancel-feed first frame [${resp.kind}]');
  await Future<void>.delayed(const Duration(milliseconds: 120));
  sendRequest(reqNative, cancelRequest(reqNative, feedNative));
  var frames = 1;
  var doneSeen = false;
  final deadline = DateTime.now().add(const Duration(seconds: 5));
  while (!doneSeen && DateTime.now().isBefore(deadline)) {
    resp = await feedQ.nextResp();
    if (resp.kind == 'rpc') {
      frames++;
    } else if (resp.kind == 'done') {
      doneSeen = true;
    }
  }
  check(doneSeen, 'cancelled feed posts Done');
  check(frames >= 1 && frames < 4, 'cancel stops feed early (frames=$frames)');
  // Drain the cancel request's own Done on reqQ.
  resp = await reqQ.nextResp();
  check(resp.kind == 'done', 'cancel request posts Done [${resp.kind}]');
  feedQ.dispose();
  feedPort.close();

  print('push');
  sendRequest(
    reqNative,
    rpcRequest(reqNative, '/echo.Echo/Push', utf8.encode('tickdata')),
  );
  resp = await reqQ.nextResp();
  check(resp.kind == 'rpc' && utf8.decode(resp.payload) == 'pushed',
      'push rpc_response [${resp.kind}]');
  resp = await reqQ.nextResp();
  check(resp.kind == 'done', 'push posts Done [${resp.kind}]');
  final pushResp = await pushQ.nextResp();
  check(pushResp.kind == 'push', 'push frame arrives [${pushResp.kind}]');
  check(pushResp.pushType == 'echo.tick', 'push type echo.tick');
  check(utf8.decode(pushResp.payload) == 'tickdata', 'push payload');

  print('ask (reverse call)');
  sendRequest(
    reqNative,
    rpcRequest(reqNative, '/echo.Echo/Ask', utf8.encode('question')),
  );
  final askPush = await pushQ.nextResp();
  check(askPush.kind == 'push' && askPush.pushType == 'echo.ask',
      'ask push arrives [${askPush.kind}/${askPush.pushType}]');
  check(askPush.reversePort != 0, 'ask push has reverse_port');
  check(utf8.decode(askPush.payload) == 'question', 'ask push payload');
  sendRequest(
    reqNative,
    reverseResponseRequest(reqNative, askPush.reversePort, utf8.encode('answer')),
  );
  // The reverse-response Done (supervisor) and the ask RpcResponse
  // (handler pool thread) race on the same port; accept either order.
  var sawReplyDone = false;
  var sawAskReply = false;
  for (var i = 0; i < 2; i++) {
    resp = await reqQ.nextResp();
    if (resp.kind == 'done' && !sawReplyDone) {
      sawReplyDone = true;
    } else if (resp.kind == 'rpc' &&
        utf8.decode(resp.payload) == 'answer' &&
        !sawAskReply) {
      sawAskReply = true;
    }
  }
  check(sawReplyDone, 'reverse_response posts Done');
  check(sawAskReply, 'ask rpc_response is the reply');
  resp = await reqQ.nextResp();
  check(resp.kind == 'done', 'ask posts Done [${resp.kind}]');

  print('hot path CalcService_Add (packed i32 add)');
  {
    final reqBuf = malloc(8);
    final respBuf = malloc(8);
    final reqBytes = ByteData.sublistView(reqBuf.cast<ffi.Uint8>().asTypedList(8));
    reqBytes.setInt32(0, 20, Endian.host);
    reqBytes.setInt32(4, 22, Endian.host);
    final status = hotAdd(reqBuf, respBuf);
    check(status == 0, 'hot CalcService_Add status 0 [status=$status]');
    final sum = ByteData.sublistView(
      respBuf.cast<ffi.Uint8>().asTypedList(8),
    ).getInt32(0, Endian.host);
    check(sum == 42, 'hot CalcService_Add 20+22=42 [sum=$sum]');
    check(
      hotAdd(ffi.Pointer<ffi.Void>.fromAddress(0), respBuf) != 0,
      'hot CalcService_Add rejects NULL request',
    );
    freeMem(reqBuf);
    freeMem(respBuf);
  }

  reqQ.dispose();
  pushQ.dispose();
  reqPort.close();
  pushPort.close();

  if (_failures == 0) {
    print('SMOKE PASS');
  } else {
    print('SMOKE FAIL ($_failures failures)');
    throw StateError('smoke failed');
  }
}
