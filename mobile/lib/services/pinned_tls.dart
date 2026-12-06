import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

import 'package:cryptography/dart.dart';

/// Trust for a host on the LAN, which serves a certificate it made itself
/// (spec 68).
///
/// No CA vouches for that certificate, so the pairing QR carries the hash of
/// its public key instead. Every `HttpClient` in the isolate asks [TlsPins]
/// when a certificate fails the system check, and a pinned host's
/// certificate is accepted only when its key hashes to the pin.

/// The pin's shape: `sha256/` and the base64 of 32 bytes.
final _pinPattern = RegExp(r'^sha256/[A-Za-z0-9+/]{43}=$');

bool isValidPin(String pin) => _pinPattern.hasMatch(pin);

/// `sha256/<base64>` of the certificate's SubjectPublicKeyInfo, the way the
/// daemon writes it.
String spkiPin(Uint8List certificateDer) {
  final digest = const DartSha256().hashSync(spkiOf(certificateDer));
  return 'sha256/${base64.encode(digest.bytes)}';
}

/// The DER SubjectPublicKeyInfo inside an X.509 certificate.
///
/// Certificate ::= SEQUENCE { tbsCertificate, ... } and the TBSCertificate's
/// fields are an optional [0] version, then serial, signature, issuer,
/// validity, subject and the SubjectPublicKeyInfo. Throws [FormatException]
/// on anything else.
Uint8List spkiOf(Uint8List der) {
  final cert = _Tlv.read(der, 0)..expectSequence('certificate');
  final tbs = _Tlv.read(der, cert.contentStart)..expectSequence('tbs');
  var field = _Tlv.read(der, tbs.contentStart);
  if (field.tag == 0xA0) field = _Tlv.read(der, field.end);
  for (var i = 0; i < 5; i++) {
    field = _Tlv.read(der, field.end);
  }
  field.expectSequence('subjectPublicKeyInfo');
  if (field.end > tbs.end) throw const FormatException('SPKI outside TBS');
  return Uint8List.sublistView(der, field.start, field.end);
}

/// One DER tag-length-value, located in its buffer.
class _Tlv {
  final int tag;
  final int start;
  final int contentStart;
  final int end;

  const _Tlv(this.tag, this.start, this.contentStart, this.end);

  static _Tlv read(Uint8List der, int offset) {
    if (offset + 2 > der.length) throw const FormatException('truncated DER');
    final tag = der[offset];
    var length = der[offset + 1];
    var pos = offset + 2;
    if (length & 0x80 != 0) {
      final count = length & 0x7f;
      if (count == 0 || count > 4 || pos + count > der.length) {
        throw const FormatException('bad DER length');
      }
      length = 0;
      for (var i = 0; i < count; i++) {
        length = (length << 8) | der[pos++];
      }
    }
    if (pos + length > der.length) {
      throw const FormatException('truncated DER');
    }
    return _Tlv(tag, offset, pos, pos + length);
  }

  void expectSequence(String what) {
    if (tag != 0x30) throw FormatException('$what is not a SEQUENCE');
  }
}

/// The pins of the hosts this isolate talks to, by host and port.
class TlsPins {
  TlsPins._();

  static final _pins = <String, String>{};

  static String? _keyOf(String serverUrl) {
    final uri = Uri.tryParse(serverUrl);
    if (uri == null || uri.host.isEmpty) return null;
    return '${uri.host}:${uri.port}';
  }

  /// Holds [serverUrl] to [pin]. A null or empty pin forgets the host, which
  /// leaves it to the normal CA check.
  static void register(String serverUrl, String? pin) {
    final key = _keyOf(serverUrl);
    if (key == null) return;
    if (pin == null || pin.isEmpty) {
      _pins.remove(key);
    } else {
      _pins[key] = pin;
    }
  }

  static bool isPinned(Uri uri) => _pins.containsKey('${uri.host}:${uri.port}');

  /// Whether a certificate the system did not trust belongs to a pinned host.
  static bool acceptsDer(Uint8List der, String host, int port) {
    final pin = _pins['$host:$port'];
    if (pin == null) return false;
    try {
      return spkiPin(der) == pin;
    } on FormatException {
      return false;
    }
  }

  /// The shape `HttpClient.badCertificateCallback` takes.
  static bool accepts(X509Certificate cert, String host, int port) =>
      acceptsDer(cert.der, host, port);

  /// For tests.
  static void clear() => _pins.clear();
}

/// Puts [TlsPins] behind every `HttpClient` the isolate makes: package:http,
/// the event stream, WebSockets and the media relay all build theirs through
/// `HttpClient()`, which consults this.
class PinnedHttpOverrides extends HttpOverrides {
  @override
  HttpClient createHttpClient(SecurityContext? context) =>
      super.createHttpClient(context)..badCertificateCallback = TlsPins.accepts;
}

/// The `helios://pair?url=…&token=…[&pin=…]` link the setup QR encodes.
class PairingLink {
  final String token;
  final String serverUrl;
  final String? pin;

  const PairingLink(this.token, this.serverUrl, [this.pin]);

  static PairingLink? parse(String input) {
    if (!input.startsWith('helios://')) return null;
    final uri = Uri.tryParse(input.replaceFirst('helios://', 'https://'));
    return uri == null ? null : fromUri(uri);
  }

  /// A link whose pin is malformed, or that pins a plain-HTTP URL, is
  /// refused: either would leave the app trusting something it should not.
  static PairingLink? fromUri(Uri uri) {
    final token = uri.queryParameters['token'];
    final url = uri.queryParameters['url'];
    if (token == null || url == null) return null;
    final pin = uri.queryParameters['pin'];
    if (pin == null) return PairingLink(token, url);
    if (!isValidPin(pin) || !url.startsWith('https://')) return null;
    return PairingLink(token, url, pin);
  }
}
