// Latency benchmark for blooder's native bridge (Phase 2 gate),
// mirroring ../godash/benchmark/native/bench.dart:
//
//   --mode hot       packed CalcService_Add(i32,i32)->i32 hot export
//   --mode envelope  async unary Ping through RPC + ReceivePort
//                    (64-byte payload, fresh port per call)
//
// Run (macOS):
//   blood build blooder.initialize_dart_api --emit cdylib -o /tmp/libblooder.dylib
//   dart tool/hot_bench.dart /tmp/libblooder.dylib --mode hot --n 20000
//   dart tool/hot_bench.dart /tmp/libblooder.dylib --mode envelope --n 5000
//
// Results are recorded in benchmark/RESULTS.md (godash reference:
// hot ~0.5us mean, envelope ~40-48us p50 on macOS arm64).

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

int _intArg(List<String> args, String name, int fallback) {
  final i = args.indexOf('--$name');
  if (i < 0 || i + 1 >= args.length) return fallback;
  return int.parse(args[i + 1]);
}

String _strArg(List<String> args, String name, String fallback) {
  final i = args.indexOf('--$name');
  if (i < 0 || i + 1 >= args.length) return fallback;
  return args[i + 1];
}

void _writeVarint(BytesBuilder out, int value) {
  var v = value.toUnsigned(64);
  while (v > 0x7f) {
    out.addByte((v & 0x7f) | 0x80);
    v >>= 7;
  }
  out.addByte(v);
}

Uint8List _rpcRequest(int port, String path, List<int> payload) {
  final rpc = BytesBuilder(copy: false);
  // RpcRequest { path=1, payload=2 }
  rpc.addByte(0x0a);
  _writeVarint(rpc, utf8.encode(path).length);
  rpc.add(utf8.encode(path));
  if (payload.isNotEmpty) {
    rpc.addByte(0x12);
    _writeVarint(rpc, payload.length);
    rpc.add(payload);
  }
  final req = BytesBuilder(copy: false);
  // Request { port=5, rpc_request=10 }
  req.addByte(0x28);
  _writeVarint(req, port);
  req.addByte(0x52);
  _writeVarint(req, rpc.length);
  req.add(rpc.takeBytes());
  return req.takeBytes();
}

void _printStats(String mode, List<double> latencies, Map<String, Object> extra) {
  latencies.sort();
  final mean = latencies.reduce((a, b) => a + b) / latencies.length;
  double pct(double p) => latencies[(latencies.length * p).floor().clamp(0, latencies.length - 1)];
  print('');
  print('=== blooder native latency (mode=$mode) ===');
  print('min  : ${latencies.first.toStringAsFixed(1)} us');
  print('p50  : ${pct(0.50).toStringAsFixed(1)} us');
  print('p90  : ${pct(0.90).toStringAsFixed(1)} us');
  print('p99  : ${pct(0.99).toStringAsFixed(1)} us');
  print('max  : ${latencies.last.toStringAsFixed(1)} us');
  print('mean : ${mean.toStringAsFixed(1)} us');
  print('json : ${jsonEncode(<String, Object>{
        'transport': 'native-blooder',
        'mode': mode,
        'min': latencies.first,
        'p50': pct(0.50),
        'p90': pct(0.90),
        'p99': pct(0.99),
        'max': latencies.last,
        'mean': mean,
        ...extra,
      })}');
}

Future<void> main(List<String> args) async {
  if (args.isEmpty) {
    print('usage: dart tool/hot_bench.dart <libblooder> [--mode hot|envelope] [--n N] [--warmup N]');
    return;
  }
  final libPath = args.first;
  final mode = _strArg(args, 'mode', 'hot');
  final n = _intArg(args, 'n', mode == 'hot' ? 20000 : 5000);
  final warmup = _intArg(args, 'warmup', 200);

  final lib = ffi.DynamicLibrary.open(libPath);
  final init = lib.lookupFunction<_InitNative, _InitDart>('InitializeDartAPI');
  final rpc = lib.lookupFunction<_RpcNative, _RpcDart>('RPC');
  final freeContainer = lib.lookupFunction<_FreeNative, _FreeDart>('FreeBytesContainer');
  final hotAdd = lib.lookupFunction<_HotNative, _HotDart>('CalcService_Add');

  final process = ffi.DynamicLibrary.process();
  final malloc = process.lookupFunction<_MallocNative, _MallocDart>('malloc');
  final freeMem = process.lookupFunction<_FreeMemNative, _FreeMemDart>('free');

  final rc = init(ffi.NativeApi.initializeApiDLData);
  if (rc != 0) throw StateError('InitializeDartAPI failed: $rc');

  if (mode == 'hot') {
    int roundTrip(int value) {
      final req = malloc(8);
      final resp = malloc(8);
      try {
        final reqBytes = ByteData.sublistView(req.cast<ffi.Uint8>().asTypedList(8));
        reqBytes.setInt32(0, value, Endian.host);
        reqBytes.setInt32(4, 1, Endian.host);
        final status = hotAdd(req, resp);
        if (status != 0) throw StateError('hot status=$status');
        return ByteData.sublistView(resp.cast<ffi.Uint8>().asTypedList(8)).getInt32(0, Endian.host);
      } finally {
        freeMem(req);
        freeMem(resp);
      }
    }

    for (var i = 0; i < warmup; i++) {
      if (roundTrip(i) != i + 1) throw StateError('hot warmup mismatch at $i');
    }
    final latencies = List<double>.filled(n, 0);
    for (var i = 0; i < n; i++) {
      final sw = Stopwatch()..start();
      final got = roundTrip(i);
      sw.stop();
      if (got != i + 1) throw StateError('hot mismatch at $i: got $got');
      latencies[i] = sw.elapsedMicroseconds.toDouble();
    }
    _printStats('hot', latencies, {'iterations': n, 'warmup': warmup, 'payload_bytes': 8});
    return;
  }

  // Envelope mode: fresh ReceivePort per call, 64-byte Ping payload,
  // request container freed immediately after RPC returns.
  final payload = Uint8List.fromList(List<int>.generate(64, (i) => i & 0xff));

  Future<void> roundTrip() async {
    final completer = Completer<void>();
    final port = ReceivePort();
    final nativePort = port.sendPort.nativePort;
    var frames = 0;
    final sub = port.listen((dynamic msg) {
      final ptr = ffi.Pointer<BytesContainer>.fromAddress(msg as int);
      final size = ptr.ref.size;
      final bytes = size > 0
          ? Uint8List.fromList(ptr.ref.message.cast<ffi.Uint8>().asTypedList(size))
          : Uint8List(0);
      freeContainer(ptr);
      // Count RpcResponse (field 10, tag 0x52) frames; Done ends the call.
      final isDone = bytes.length >= 2 && bytes[0] == 0x32;
      if (!isDone) frames++;
      if (isDone && !completer.isCompleted) completer.complete();
    });
    try {
      final envelope = _rpcRequest(nativePort, '/echo.Echo/Ping', payload);
      final container = malloc(ffi.sizeOf<BytesContainer>()).cast<BytesContainer>();
      final buffer = malloc(envelope.length);
      buffer.cast<ffi.Uint8>().asTypedList(envelope.length).setAll(0, envelope);
      container.ref.message = buffer.cast<ffi.Void>();
      container.ref.size = envelope.length;
      rpc(nativePort, container);
      freeMem(buffer);
      freeMem(container.cast<ffi.Void>());
      await completer.future.timeout(const Duration(seconds: 10));
      if (frames != 1) throw StateError('envelope frames=$frames want 1');
    } finally {
      await sub.cancel();
      port.close();
    }
  }

  for (var i = 0; i < warmup; i++) {
    await roundTrip();
  }
  final latencies = List<double>.filled(n, 0);
  for (var i = 0; i < n; i++) {
    final sw = Stopwatch()..start();
    await roundTrip();
    sw.stop();
    latencies[i] = sw.elapsedMicroseconds.toDouble();
  }
  _printStats('envelope', latencies, {
    'iterations': n,
    'warmup': warmup,
    'payload_bytes': payload.length,
  });
}
