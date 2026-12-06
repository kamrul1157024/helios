// Which TLS key exchange the app's dart:io stack can complete.
//
// See docs/specs/68-post-quantum-tls.md for the other clients.
//
// The REST client is package:http over dart:io's HttpClient and the terminal is
// dart:io's WebSocket, so both handshakes are BoringSSL as Dart configures it.
// The servers are test/pq-tls from the Go module: one accepts only the
// post-quantum hybrid X25519MLKEM768, the other only X25519. Their self-signed
// certificate is trusted through a SecurityContext, which changes trust and
// nothing else about the handshake.
@TestOn('vm')
library;

import 'dart:convert';
import 'dart:io';

import 'package:flutter_test/flutter_test.dart';

class _Server {
  _Server(this.url, this.ca, this.process);

  final String url;
  final String ca;
  final Process process;
}

bool _hasGo() {
  try {
    return Process.runSync('go', ['version']).exitCode == 0;
  } on ProcessException {
    return false;
  }
}

Future<_Server> _serve(String binary, List<String> args) async {
  final process = await Process.start(binary, args);
  process.stderr.listen(stderr.add);
  final line = await process.stdout
      .transform(utf8.decoder)
      .transform(const LineSplitter())
      .first;
  final ready = jsonDecode(line) as Map<String, dynamic>;
  return _Server(ready['url'] as String, ready['ca'] as String, process);
}

HttpClient _client(_Server server) {
  final context = SecurityContext(withTrustedRoots: true)
    ..setTrustedCertificatesBytes(utf8.encode(server.ca));
  return HttpClient(context: context);
}

/// The group the server saw, or the error the handshake ended in.
Future<String> _get(_Server server) async {
  final client = _client(server);
  try {
    final request = await client.getUrl(Uri.parse('${server.url}/'));
    final response = await request.close();
    final body = await response.transform(utf8.decoder).join();
    return (jsonDecode(body) as Map<String, dynamic>)['curve'] as String;
  } on Exception catch (err) {
    return 'error: $err';
  } finally {
    client.close(force: true);
  }
}

/// The same over a WebSocket, the way the terminal connects.
Future<String> _socket(_Server server) async {
  final url = server.url.replaceFirst('https', 'wss');
  try {
    final socket = await WebSocket.connect(
      '$url/ws',
      customClient: _client(server),
    );
    final message = await socket.first as String;
    await socket.close(WebSocketStatus.normalClosure);
    return message;
  } on Exception catch (err) {
    return 'error: $err';
  }
}

void main() {
  final hasGo = _hasGo();
  late Directory dir;
  late _Server pq;
  late _Server classical;

  setUpAll(() async {
    if (!hasGo) return;
    dir = await Directory.systemTemp.createTemp('helios-pq-');
    final binary = '${dir.path}/pq-tls';
    final build = await Process.run('go', [
      'build',
      '-o',
      binary,
      './test/pq-tls',
    ], workingDirectory: '..');
    if (build.exitCode != 0) {
      fail('go build ./test/pq-tls: ${build.stderr}');
    }
    pq = await _serve(binary, []);
    classical = await _serve(binary, ['-classical']);
  });

  tearDownAll(() async {
    if (!hasGo) return;
    pq.process.kill();
    classical.process.kill();
    await dir.delete(recursive: true);
  });

  final skip = hasGo ? false : 'needs the Go toolchain to build test/pq-tls';

  test('a server without ML-KEM is reached over X25519', () async {
    expect(await _get(classical), 'X25519');
    expect(await _socket(classical), 'X25519');
  }, skip: skip);

  // A known gap, pinned so that it is noticed when it closes. dart:io offers
  // only classical groups and has no API to ask for more: SecurityContext sets
  // trust, certificates and ALPN, never the key exchange. When a Dart release
  // starts offering X25519MLKEM768 this fails, and the expectation should flip
  // to the group name.
  test(
    'a server that accepts only X25519MLKEM768 is not reached yet',
    () async {
      expect(await _get(pq), startsWith('error: HandshakeException'));
      expect(await _socket(pq), startsWith('error: HandshakeException'));
    },
    skip: skip,
  );
}
