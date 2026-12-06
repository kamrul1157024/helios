import 'dart:ui';

class HostConnection {
  final String id;
  String label;

  /// Mutable: most tunnel providers hand out a fresh URL on every restart, and
  /// following one must not cost the device its pairing.
  String serverUrl;
  final String deviceId;
  int colorIndex;
  String? hostname;
  final DateTime addedAt;

  /// `sha256/<base64>` of the host's TLS key, from the pairing link. Set only
  /// for a LAN host serving its own certificate; it replaces CA trust
  /// (spec 68).
  final String? tlsPin;

  HostConnection({
    required this.id,
    required this.label,
    required this.serverUrl,
    required this.deviceId,
    required this.colorIndex,
    this.hostname,
    required this.addedAt,
    this.tlsPin,
  });

  Color get color => hostColors[colorIndex % hostColors.length];

  /// Whether a URL is a MagicDNS name, which is reachable only from the
  /// tailnet. Matched on the host component so a path or query cannot spoof it.
  static bool isTailnetUrl(String serverUrl) {
    final host = Uri.tryParse(serverUrl)?.host.toLowerCase();
    return host != null && (host == 'ts.net' || host.endsWith('.ts.net'));
  }

  Map<String, dynamic> toJson() => {
    'id': id,
    'label': label,
    'serverUrl': serverUrl,
    'deviceId': deviceId,
    'colorIndex': colorIndex,
    'hostname': hostname,
    'addedAt': addedAt.toIso8601String(),
    if (tlsPin != null) 'tlsPin': tlsPin,
  };

  factory HostConnection.fromJson(Map<String, dynamic> json) {
    return HostConnection(
      id: json['id'] as String,
      label: json['label'] as String,
      serverUrl: json['serverUrl'] as String,
      deviceId: json['deviceId'] as String,
      colorIndex: json['colorIndex'] as int? ?? 0,
      hostname: json['hostname'] as String?,
      addedAt: DateTime.parse(json['addedAt'] as String),
      tlsPin: json['tlsPin'] as String?,
    );
  }

  static const hostColors = [
    Color(0xFF4285F4), // Blue
    Color(0xFF34A853), // Green
    Color(0xFFFBBC04), // Amber
    Color(0xFFEA4335), // Red
    Color(0xFF9C27B0), // Purple
    Color(0xFF00ACC1), // Cyan
    Color(0xFFFF7043), // Deep Orange
    Color(0xFF5C6BC0), // Indigo
  ];
}
