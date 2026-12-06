import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

import 'package:flutter_test/flutter_test.dart';

import 'package:helios/models/host_connection.dart';
import 'package:helios/services/media_relay.dart';
import 'package:helios/services/pinned_tls.dart';

// Two throwaway self-signed P-256 certificates, and the pins openssl gives
// for them:
//   openssl x509 -pubkey -noout | openssl pkey -pubin -outform der |
//   openssl dgst -sha256 -binary | base64
const _certA = """
-----BEGIN CERTIFICATE-----
MIIBiTCCATCgAwIBAgIUTKnIskofixJxIaAnJSfvi7ZqGOwwCgYIKoZIzj0EAwIw
ETEPMA0GA1UEAwwGaGVsaW9zMCAXDTI2MTIwNjEwNTY0MloYDzIxMjYxMTEyMTA1
NjQyWjARMQ8wDQYDVQQDDAZoZWxpb3MwWTATBgcqhkjOPQIBBggqhkjOPQMBBwNC
AARa1CQd2KxPgA1Quzjk7vt8RyOIXLxXuwJlVd4HDduSf33UWdXzAiPNROhjGsEg
+c2mQujv94f+Z4tlZ2RY9Icdo2QwYjAdBgNVHQ4EFgQU6R0dN1fc3BsgReqzsVRJ
yTEET5QwHwYDVR0jBBgwFoAU6R0dN1fc3BsgReqzsVRJyTEET5QwDwYDVR0TAQH/
BAUwAwEB/zAPBgNVHREECDAGhwR/AAABMAoGCCqGSM49BAMCA0cAMEQCIF2Gwjnh
6RA1pRXW7zIkeDlnvVGPWzyP7Sj6mD5kSkXDAiA7vKVLYUQ/XqGNhY1OTJZjF1Q1
OeBybOvAg74XRX9j0w==
-----END CERTIFICATE-----
""";
const _keyA = """
-----BEGIN PRIVATE KEY-----
MIGHAgEAMBMGByqGSM49AgEGCCqGSM49AwEHBG0wawIBAQQgCfXciv9hZdrWiWBt
/JRiX7m8odDnmsJSMRRsz0P52qqhRANCAARa1CQd2KxPgA1Quzjk7vt8RyOIXLxX
uwJlVd4HDduSf33UWdXzAiPNROhjGsEg+c2mQujv94f+Z4tlZ2RY9Icd
-----END PRIVATE KEY-----
""";
const _pinA = 'sha256/cncNpdfvTk0onfuZfG+kld/AFU+4q+czrfcYi/uqz8U=';

const _certB = """
-----BEGIN CERTIFICATE-----
MIIBPTCB5aADAgECAhRf4mBIspwAPvopaA49c33KQ73NxjAKBggqhkjOPQQDAjAN
MQswCQYDVQQDDAJ2MTAgFw0yNjEyMDYxMDU2NDJaGA8yMTI2MTExMjEwNTY0Mlow
DTELMAkGA1UEAwwCdjEwWTATBgcqhkjOPQIBBggqhkjOPQMBBwNCAAQLJen+EL0t
PdTr4lTc+F4b4aSJAGSCUST8SVNnwzIbm1oKLtdhHHW0YEufKoYwBMDn2Ldlg7Bq
ayn8/B3mNX3SoyEwHzAdBgNVHQ4EFgQUc/dslouvPtPR0ylnt9SgTbLnldEwCgYI
KoZIzj0EAwIDRwAwRAIgceoHZeW47BuL0oiJLDjc7F1otdXZJiDEWgJuIMyww4oC
IAnOKsTuUp1YpzAK9aWMdLZwWIjr/6O2fzOa6shwvAmj
-----END CERTIFICATE-----
""";
const _pinB = 'sha256/DyWUFqYcyJtyp7pXMFymR6Cd+XRaJ64HFyy9OX+UNns=';

Uint8List _der(String pem) => base64.decode(
  pem.split('\n').where((l) => l.isNotEmpty && !l.startsWith('-----')).join(),
);

void main() {
  tearDown(TlsPins.clear);

  group('spkiPin', () {
    test('matches what openssl computes', () {
      expect(spkiPin(_der(_certA)), _pinA);
      expect(spkiPin(_der(_certB)), _pinB);
    });

    // A version-1 certificate has no [0] field; the walk must not skip the
    // serial in its place.
    test('reads a certificate with no version field', () {
      final der = Uint8List.fromList([
        0x30, 0x13, // Certificate
        0x30, 0x11, // TBSCertificate
        0x02, 0x01, 0x01, // serial
        0x30, 0x00, // signature
        0x30, 0x00, // issuer
        0x30, 0x00, // validity
        0x30, 0x00, // subject
        0x30, 0x04, 0x05, 0x00, 0x05, 0x00, // SubjectPublicKeyInfo
      ]);
      expect(spkiOf(der), [0x30, 0x04, 0x05, 0x00, 0x05, 0x00]);
    });

    test('refuses what is not a certificate', () {
      expect(
        () => spkiOf(Uint8List.fromList([1, 2, 3])),
        throwsFormatException,
      );
      final truncated = _der(_certA).sublist(0, 100);
      expect(() => spkiOf(truncated), throwsFormatException);
    });
  });

  group('TlsPins', () {
    test('accepts only the pinned key for the pinned host and port', () {
      TlsPins.register('https://192.168.1.20:7655', _pinA);
      final a = _der(_certA);
      expect(TlsPins.acceptsDer(a, '192.168.1.20', 7655), isTrue);
      expect(TlsPins.acceptsDer(_der(_certB), '192.168.1.20', 7655), isFalse);
      expect(TlsPins.acceptsDer(a, '192.168.1.20', 7656), isFalse);
      expect(TlsPins.acceptsDer(a, '192.168.1.21', 7655), isFalse);
      expect(TlsPins.acceptsDer(Uint8List(4), '192.168.1.20', 7655), isFalse);
    });

    test('a host registered with no pin is left to the CA check', () {
      TlsPins.register('https://192.168.1.20:7655', _pinA);
      TlsPins.register('https://192.168.1.20:7655', null);
      expect(TlsPins.acceptsDer(_der(_certA), '192.168.1.20', 7655), isFalse);
      expect(
        TlsPins.isPinned(Uri.parse('https://192.168.1.20:7655/x')),
        isFalse,
      );
    });
  });

  group('PairingLink', () {
    test('reads the pin the daemon query-escaped', () {
      final link = PairingLink.parse(
        'helios://pair?url=https://192.168.1.20:7655&token=tok'
        '&pin=${Uri.encodeQueryComponent(_pinA)}',
      );
      expect(link?.serverUrl, 'https://192.168.1.20:7655');
      expect(link?.token, 'tok');
      expect(link?.pin, _pinA);
    });

    test('a link without a pin still pairs, as before', () {
      final link = PairingLink.parse(
        'helios://pair?url=https://x.trycloudflare.com&token=tok',
      );
      expect(link?.serverUrl, 'https://x.trycloudflare.com');
      expect(link?.pin, isNull);
    });

    test('refuses a malformed pin, or a pin on plain HTTP', () {
      expect(
        PairingLink.parse(
          'helios://pair?url=https://10.0.0.2:7655&token=t&pin=sha256%2Fshort',
        ),
        isNull,
      );
      expect(
        PairingLink.parse(
          'helios://pair?url=http://10.0.0.2:7655&token=t'
          '&pin=${Uri.encodeQueryComponent(_pinA)}',
        ),
        isNull,
      );
      expect(PairingLink.parse('https://example.com'), isNull);
    });
  });

  test('HostConnection keeps the pin, and reads hosts saved without one', () {
    final host = HostConnection(
      id: 'h',
      label: 'LAN',
      serverUrl: 'https://192.168.1.20:7655',
      deviceId: 'd',
      colorIndex: 0,
      addedAt: DateTime.utc(2026),
      tlsPin: _pinA,
    );
    expect(HostConnection.fromJson(host.toJson()).tlsPin, _pinA);
    final old = host.toJson()..remove('tlsPin');
    expect(HostConnection.fromJson(old).tlsPin, isNull);
  });

  group('over real TLS', () {
    late HttpServer server;
    late Uri base;

    setUp(() async {
      final context = SecurityContext()
        ..useCertificateChainBytes(utf8.encode(_certA))
        ..usePrivateKeyBytes(utf8.encode(_keyA));
      server = await HttpServer.bindSecure(
        InternetAddress.loopbackIPv4,
        0,
        context,
      );
      server.listen((req) async {
        final body = utf8.encode('0123456789');
        final range = req.headers.value('range');
        if (range == 'bytes=2-4') {
          req.response
            ..statusCode = HttpStatus.partialContent
            ..headers.set('content-range', 'bytes 2-4/10')
            ..add(body.sublist(2, 5));
        } else {
          req.response.add(body);
        }
        await req.response.close();
      });
      base = Uri.parse('https://127.0.0.1:${server.port}');
    });

    tearDown(() => server.close(force: true));

    Future<String> fetch(Uri uri) =>
        HttpOverrides.runWithHttpOverrides(() async {
          final client = HttpClient();
          try {
            final res = await (await client.getUrl(uri)).close();
            return await utf8.decodeStream(res);
          } finally {
            client.close(force: true);
          }
        }, PinnedHttpOverrides());

    test('a pinned client reaches the host whose key matches', () async {
      TlsPins.register(base.toString(), _pinA);
      expect(await fetch(base), '0123456789');
    });

    test('a pinned client refuses a different key', () async {
      TlsPins.register(base.toString(), _pinB);
      await expectLater(fetch(base), throwsA(isA<HandshakeException>()));
    });

    test('an unpinned host still gets the CA check', () async {
      await expectLater(fetch(base), throwsA(isA<HandshakeException>()));
    });

    test('the media relay streams a pinned host with Range intact', () async {
      TlsPins.register(base.toString(), _pinA);
      await HttpOverrides.runWithHttpOverrides(() async {
        final local = await MediaRelay.instance.open(base, {'X-Test': '1'});
        expect(local.host, '127.0.0.1');
        final client = HttpClient();
        try {
          final req = await client.getUrl(local);
          req.headers.set('range', 'bytes=2-4');
          final res = await req.close();
          expect(res.statusCode, HttpStatus.partialContent);
          expect(res.headers.value('content-range'), 'bytes 2-4/10');
          expect(await utf8.decodeStream(res), '234');

          MediaRelay.instance.release(local);
          final gone = await (await client.getUrl(local)).close();
          expect(gone.statusCode, HttpStatus.notFound);
          await gone.drain<void>();
        } finally {
          client.close(force: true);
        }
      }, PinnedHttpOverrides());
    });
  });
}
