import 'dart:io';
import 'dart:math';

/// Lets the native video player stream from a pinned LAN host (spec 68).
///
/// ExoPlayer and AVPlayer do their own TLS and know nothing of the pin, so a
/// host with a self-signed certificate is unplayable to them. The relay
/// listens on loopback and forwards each request, Range and all, through a
/// dart:io client, which [PinnedHttpOverrides] holds to the pin. The player
/// gets a URL with a random path; the bearer header stays in the relay.
class MediaRelay {
  MediaRelay._();

  static final instance = MediaRelay._();

  /// What the player may ask for and what it needs back to seek.
  static const _forwarded = ['range', 'if-range'];
  static const _returned = [
    'content-type',
    'content-range',
    'accept-ranges',
    'etag',
    'last-modified',
  ];

  final _routes = <String, ({Uri upstream, Map<String, String> headers})>{};
  final _random = Random.secure();
  Future<HttpServer>? _server;
  HttpClient? _client;

  /// A loopback URL that streams [upstream] with [headers] attached.
  Future<Uri> open(Uri upstream, Map<String, String> headers) async {
    final server = await (_server ??= _bind());
    final id = List.generate(
      16,
      (_) => _random.nextInt(256).toRadixString(16).padLeft(2, '0'),
    ).join();
    _routes[id] = (upstream: upstream, headers: headers);
    return Uri(scheme: 'http', host: '127.0.0.1', port: server.port, path: id);
  }

  /// Forgets a URL [open] returned. Any other URL is ignored.
  void release(Uri? local) {
    if (local == null || local.pathSegments.isEmpty) return;
    _routes.remove(local.pathSegments.first);
  }

  Future<HttpServer> _bind() async {
    final server = await HttpServer.bind(InternetAddress.loopbackIPv4, 0);
    server.listen(_serve);
    return server;
  }

  Future<void> _serve(HttpRequest req) async {
    final id = req.uri.pathSegments.isEmpty ? '' : req.uri.pathSegments.first;
    final route = _routes[id];
    final res = req.response;
    if (route == null || (req.method != 'GET' && req.method != 'HEAD')) {
      res.statusCode = HttpStatus.notFound;
      await res.close();
      return;
    }
    try {
      final client = _client ??= HttpClient()..autoUncompress = false;
      final out = await client.openUrl(req.method, route.upstream);
      route.headers.forEach(out.headers.set);
      out.headers.set(HttpHeaders.acceptEncodingHeader, 'identity');
      for (final name in _forwarded) {
        final value = req.headers.value(name);
        if (value != null) out.headers.set(name, value);
      }
      final upstream = await out.close();
      res.statusCode = upstream.statusCode;
      for (final name in _returned) {
        final value = upstream.headers.value(name);
        if (value != null) res.headers.set(name, value);
      }
      if (upstream.contentLength >= 0) {
        res.contentLength = upstream.contentLength;
      }
      await res.addStream(upstream);
      await res.close();
    } on Object {
      // The player hung up mid-stream (a seek does that), or the host did.
      // Either way there is nobody left to tell.
      await _abandon(res);
    }
  }

  Future<void> _abandon(HttpResponse res) async {
    try {
      res.statusCode = HttpStatus.badGateway;
    } on StateError {
      // Headers already went out; closing is all that is left.
    }
    try {
      await res.close();
    } on Object {
      // The socket is already gone.
    }
  }
}
