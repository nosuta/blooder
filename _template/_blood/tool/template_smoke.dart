// End-to-end smoke test for the _template/_blood app library:
// Init handshake, Echo unary, Echo server-stream, Counter
// increment/get (envelope), and the CalcService_Add hot path.
// Raw dart:ffi only, like blooder's tool/ffi_smoke.dart.
//
// Run (from a workspace containing blooder + this app):
//   blood build blooderapp.initialize_dart_api --emit cdylib -o /tmp/libblooderapp.dylib
//   dart tool/template_smoke.dart /tmp/libblooderapp.dylib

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
typedef _RpcNative = ffi.Void Function(ffi.Int64, ffi.Pointer<BytesContainer>);
typedef _RpcDart = void Function(int, ffi.Pointer<BytesContainer>);
typedef _FreeNative = ffi.Void Function(ffi.Pointer<BytesContainer>);
typedef _FreeDart = void Function(ffi.Pointer<BytesContainer>);
typedef _HotNative = ffi.Int32 Function(ffi.Pointer<ffi.Void>, ffi.Pointer<ffi.Void>);
typedef _HotDart = int Function(ffi.Pointer<ffi.Void>, ffi.Pointer<ffi.Void>);
typedef _MallocNative = ffi.Pointer<ffi.Void> Function(ffi.IntPtr);
typedef _MallocDart = ffi.Pointer<ffi.Void> Function(int);
typedef _FreeMemNative = ffi.Void Function(ffi.Pointer<ffi.Void>);
typedef _FreeMemDart = void Function(ffi.Pointer<ffi.Void>);

void _writeVarint(BytesBuilder out, int value) {
  var v = value.toUnsigned(64);
  while (v > 0x7f) {
    out.addByte((v & 0x7f) | 0x80);
    v >>= 7;
  }
  out.addByte(v);
}

void _bytesField(BytesBuilder out, int field, List<int> bytes) {
  _writeVarint(out, (field << 3) | 2);
  _writeVarint(out, bytes.length);
  out.add(bytes);
}

Uint8List _request(int port, List<int> body, int field) {
  final req = BytesBuilder(copy: false);
  if (port != 0) {
    _writeVarint(req, (5 << 3) | 0);
    _writeVarint(req, port);
  }
  _bytesField(req, field, body);
  return req.takeBytes();
}

Uint8List _initRequest(int port, int pushPort) {
  final init = BytesBuilder(copy: false);
  _writeVarint(init, (1 << 3) | 0);
  _writeVarint(init, pushPort);
  return _request(port, init.takeBytes(), 1);
}

Uint8List _rpcRequest(int port, String path, List<int> payload) {
  final rpc = BytesBuilder(copy: false);
  _bytesField(rpc, 1, utf8.encode(path));
  if (payload.isNotEmpty) _bytesField(rpc, 2, payload);
  return _request(port, rpc.takeBytes(), 10);
}

Uint8List _echoRequest(String message) {
  final m = BytesBuilder(copy: false);
  if (message.isNotEmpty) _bytesField(m, 1, utf8.encode(message));
  return m.takeBytes();
}

Uint8List _incrementRequest(int delta) {
  final m = BytesBuilder(copy: false);
  _writeVarint(m, (1 << 3) | 0);
  _writeVarint(m, delta);
  return m.takeBytes();
}

String _stringField(List<int> body, int wantField) {
  var p = 0;
  int rv() {
    var r = 0;
    var shift = 0;
    while (true) {
      final b = body[p++];
      r |= (b & 0x7f) << shift;
      if (b < 0x80) return r;
      shift += 7;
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
      if (field == wantField) return utf8.decode(chunk);
    } else if (wire == 0) {
      rv();
    } else {
      break;
    }
  }
  return '';
}

int _intField(List<int> body, int wantField) {
  var p = 0;
  int rv() {
    var r = 0;
    var shift = 0;
    while (true) {
      final b = body[p++];
      r |= (b & 0x7f) << shift;
      if (b < 0x80) return r;
      shift += 7;
    }
  }

  while (p < body.length) {
    final tag = rv();
    final field = tag >> 3;
    final wire = tag & 7;
    if (wire == 0) {
      final v = rv();
      if (field == wantField) return v;
    } else if (wire == 2) {
      final len = rv();
      p += len;
    } else {
      break;
    }
  }
  return 0;
}

class Resp {
  String kind = 'none';
  List<int> payload = const [];
  String errorMessage = '';
}

Resp _parseResponse(Uint8List bytes) {
  final resp = Resp();
  var pos = 0;
  int rv() {
    var r = 0;
    var shift = 0;
    while (true) {
      final b = bytes[pos++];
      r |= (b & 0x7f) << shift;
      if (b < 0x80) return r;
      shift += 7;
    }
  }

  while (pos < bytes.length) {
    final tag = rv();
    final field = tag >> 3;
    final wire = tag & 7;
    if (wire == 0) {
      rv();
    } else if (wire == 2) {
      final len = rv();
      final body = bytes.sublist(pos, pos + len);
      pos += len;
      switch (field) {
        case 1:
          resp.kind = 'error';
          resp.errorMessage = _stringField(body, 2);
        case 6:
          resp.kind = 'done';
        case 10:
          resp.kind = 'rpc';
          resp.payload = _payloadOf(body);
      }
    } else {
      break;
    }
  }
  return resp;
}

List<int> _payloadOf(List<int> body) {
  var p = 0;
  int rv() {
    var r = 0;
    var shift = 0;
    while (true) {
      final b = body[p++];
      r |= (b & 0x7f) << shift;
      if (b < 0x80) return r;
      shift += 7;
    }
  }

  while (p < body.length) {
    final tag = rv();
    if ((tag & 7) == 2) {
      final len = rv();
      final chunk = body.sublist(p, p + len);
      if ((tag >> 3) == 1) return chunk;
      p += len;
    } else {
      break;
    }
  }
  return const [];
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
    print('usage: dart tool/template_smoke.dart <libblooderapp>');
    return;
  }
  final lib = ffi.DynamicLibrary.open(args.first);
  final init = lib.lookupFunction<_InitNative, _InitDart>('InitializeDartAPI');
  final rpc = lib.lookupFunction<_RpcNative, _RpcDart>('RPC');
  final freeContainer = lib.lookupFunction<_FreeNative, _FreeDart>('FreeBytesContainer');
  final hotAdd = lib.lookupFunction<_HotNative, _HotDart>('CalcService_Add');
  final process = ffi.DynamicLibrary.process();
  final malloc = process.lookupFunction<_MallocNative, _MallocDart>('malloc');
  final freeMem = process.lookupFunction<_FreeMemNative, _FreeMemDart>('free');

  Uint8List readContainer(int addr) {
    final ptr = ffi.Pointer<BytesContainer>.fromAddress(addr);
    final size = ptr.ref.size;
    final bytes = size > 0
        ? Uint8List.fromList(ptr.ref.message.cast<ffi.Uint8>().asTypedList(size))
        : Uint8List(0);
    freeContainer(ptr);
    return bytes;
  }

  final queue = <Uint8List>[];
  Completer<Uint8List>? waiter;
  final reqPort = ReceivePort();
  final sub = reqPort.listen((dynamic msg) {
    final bytes = readContainer(msg as int);
    if (waiter != null) {
      final w = waiter!;
      waiter = null;
      w.complete(bytes);
    } else {
      queue.add(bytes);
    }
  });
  Future<Resp> next() async {
    Uint8List bytes;
    if (queue.isNotEmpty) {
      bytes = queue.removeAt(0);
    } else {
      final c = Completer<Uint8List>();
      waiter = c;
      bytes = await c.future.timeout(const Duration(seconds: 10));
    }
    return _parseResponse(bytes);
  }

  void send(int port, Uint8List envelope) {
    final container = malloc(ffi.sizeOf<BytesContainer>()).cast<BytesContainer>();
    final buffer = malloc(envelope.length);
    buffer.cast<ffi.Uint8>().asTypedList(envelope.length).setAll(0, envelope);
    container.ref.message = buffer.cast<ffi.Void>();
    container.ref.size = envelope.length;
    rpc(port, container);
    freeMem(buffer);
    freeMem(container.cast<ffi.Void>());
  }

  Future<Uint8List> unary(String path, List<int> payload, int port) async {
    send(port, _rpcRequest(port, path, payload));
    final resp = await next();
    final done = await next();
    check(resp.kind == 'rpc', '$path rpc_response [${resp.kind} ${resp.errorMessage}]');
    check(done.kind == 'done', '$path Done [${done.kind}]');
    return Uint8List.fromList(resp.payload);
  }

  final rc = init(ffi.NativeApi.initializeApiDLData);
  check(rc == 0, 'InitializeDartAPI returns 0 (got $rc)');
  final nativePort = reqPort.sendPort.nativePort;
  final pushPort = ReceivePort();
  final pushNative = pushPort.sendPort.nativePort;

  print('init handshake (entrypoint returns true)');
  send(nativePort, _initRequest(nativePort, pushNative));
  var resp = await next();
  check(resp.kind == 'done', 'init posts Done only [${resp.kind} ${resp.errorMessage}]');

  print('echo unary');
  final echoPayload = await unary('/pb.EchoService/Echo', _echoRequest('hello-template'), nativePort);
  check(_stringField(echoPayload, 1) == 'hello-template', 'echo response message');

  print('echo server stream');
  send(nativePort, _rpcRequest(nativePort, '/pb.EchoService/ServerStream', _echoRequest('hi')));
  for (var i = 0; i < 5; i++) {
    resp = await next();
    check(
      resp.kind == 'rpc' && _stringField(resp.payload, 1) == 'Stream $i: hi',
      'stream frame $i [${resp.kind} ${_stringField(resp.payload, 1)}]',
    );
  }
  resp = await next();
  check(resp.kind == 'done', 'stream posts Done [${resp.kind}]');

  print('counter increment/get');
  final inc = await unary('/pb.CounterService/Increment', _incrementRequest(3), nativePort);
  check(_intField(inc, 1) == 3, 'increment(3) value=3 [${_intField(inc, 1)}]');
  final inc2 = await unary('/pb.CounterService/Increment', _incrementRequest(0), nativePort);
  check(_intField(inc2, 1) == 4, 'increment(0 -> +1) value=4 [${_intField(inc2, 1)}]');
  final got = await unary('/pb.CounterService/Get', const [], nativePort);
  check(_intField(got, 1) == 4, 'get value=4 [${_intField(got, 1)}]');

  print('unknown path');
  send(nativePort, _rpcRequest(nativePort, '/pb.EchoService/Nope', const []));
  resp = await next();
  check(resp.kind == 'error', 'unknown path posts Error [${resp.kind}]');
  resp = await next();
  check(resp.kind == 'done', 'unknown path posts Done [${resp.kind}]');

  print('hot path CalcService_Add');
  {
    final reqBuf = malloc(8);
    final respBuf = malloc(8);
    final reqBytes = ByteData.sublistView(reqBuf.cast<ffi.Uint8>().asTypedList(8));
    reqBytes.setInt32(0, 20, Endian.host);
    reqBytes.setInt32(4, 22, Endian.host);
    final status = hotAdd(reqBuf, respBuf);
    check(status == 0, 'hot status 0 [status=$status]');
    final sum = ByteData.sublistView(respBuf.cast<ffi.Uint8>().asTypedList(8)).getInt32(0, Endian.host);
    check(sum == 42, 'hot 20+22=42 [sum=$sum]');
    freeMem(reqBuf);
    freeMem(respBuf);
  }

  await sub.cancel();
  reqPort.close();
  pushPort.close();

  if (_failures == 0) {
    print('TEMPLATE SMOKE PASS');
  } else {
    print('TEMPLATE SMOKE FAIL ($_failures failures)');
    throw StateError('template smoke failed');
  }
}
