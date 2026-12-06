import 'dart:async';
import 'dart:convert';
import 'dart:io' show File;
import 'package:flutter/foundation.dart';
import 'package:http/http.dart' as http;
import 'package:shared_preferences/shared_preferences.dart';
import '../models/host_connection.dart';
import '../models/notification.dart';
import '../models/provider.dart';
import '../models/channel.dart';
import '../models/desktop.dart';
import '../models/schedule.dart';
import '../models/session.dart';
import '../models/session_group.dart';
import '../models/message.dart';
import '../models/file_error.dart';
import '../utils/file_types.dart';
import 'api_client.dart';
import 'media_relay.dart';
import 'notification_service.dart';
import 'pinned_tls.dart';

export '../models/desktop.dart';
export '../models/file_error.dart';

/// Callback fired when an SSE event arrives on this host.
typedef SSEEventCallback = void Function(String hostId, SSEEvent event);

/// How long a connected stream may stay silent before it is presumed dead.
/// The daemon heartbeats every 30s, so this is two missed beats plus slack.
const streamSilenceThreshold = Duration(seconds: 75);

/// Whether a stream that still reports itself connected has gone silent for
/// long enough to be presumed dead.
///
/// A phone that sleeps through a network change is left holding a half-open
/// socket: the read never errors, so nothing else notices the stream is gone.
/// Silence measured against the daemon's heartbeat is the only signal there is.
bool isStreamStale(DateTime? lastBytesAt, DateTime now) {
  if (lastBytesAt == null) return false;
  return now.difference(lastBytesAt) > streamSilenceThreshold;
}

/// Above this a body is decoded on another isolate.
///
/// A big folder listing or a busy `git status` is a few hundred kilobytes of
/// JSON, and parsing that on the UI isolate is a dropped frame or two. Below it
/// the hop to an isolate costs more than the parse does.
const jsonIsolateThreshold = 64 * 1024;

/// `jsonDecode`, off the UI isolate when the body is large enough to matter.
Future<dynamic> decodeJsonBody(String body) {
  if (body.length <= jsonIsolateThreshold) {
    return Future.value(jsonDecode(body));
  }
  return compute(_decodeJson, body);
}

dynamic _decodeJson(String body) => jsonDecode(body);

/// Why a prompt did not reach the session, in words a person acts on.
///
/// The daemon answers only once the agent has confirmed the prompt, and a
/// 504 is the agent not confirming in time — its bare reason, "Gateway
/// Timeout", says nothing about what to do next. The session's own refusals
/// (busy, ended) keep their meaning; anything else falls back to the daemon's
/// sentence, and to a plain one when there is none.
String sendErrorMessage(int status, String body) {
  if (status == 504 || status == 408) {
    return 'The session did not take the prompt in time. Try again.';
  }
  var reason = '';
  try {
    final data = jsonDecode(body);
    if (data is Map) reason = (data['error'] as String?) ?? '';
  } catch (_) {
    // A proxy's page rather than the daemon's JSON.
  }
  if (reason == 'session_busy') return 'The session is busy';
  if (reason == 'session_terminated') return 'The session has ended';
  if (status == 502 || status == 503) {
    return 'The host could not reach the session. Try again.';
  }
  if (reason.isNotEmpty) return reason;
  return 'Failed to send prompt';
}

class DaemonAPIService extends ChangeNotifier {
  final String hostId;
  final String serverUrl;
  final ApiClient _api;

  http.Client? _client;
  Timer? _reconnectTimer;
  Timer? _pollTimer;
  Timer? _sessionDebounce;
  Timer? _notificationDebounce;
  Timer? _watchdogTimer;
  bool _running = false;
  bool _connected = false;
  bool _isActiveHost = false;
  int _consecutiveFailures = 0;
  static const _offlineThreshold = 2;
  static const _watchdogInterval = Duration(seconds: 30);

  /// When the stream last delivered bytes, heartbeats included.
  DateTime? _lastBytesAt;

  /// Bumped per connect attempt so a superseded one cannot clobber the live one.
  int _connectGeneration = 0;

  bool get connected => _connected;
  bool get isOffline => _consecutiveFailures >= _offlineThreshold;

  /// Connected in name only: the socket is open but the daemon has gone quiet
  /// past the heartbeat window.
  bool get stale => _connected && isStreamStale(_lastBytesAt, DateTime.now());

  // Per-provider model cache: provider ID → models
  final Map<String, List<ModelInfo>> _modelCache = {};
  final Map<String, DateTime> _modelCacheFetchedAt = {};
  static const _modelCacheTTL = Duration(hours: 24);

  final _eventController = StreamController<SSEEvent>.broadcast();
  Stream<SSEEvent> get events => _eventController.stream;

  /// External callback for SSE events (used by HostManager for notification routing).
  SSEEventCallback? onSSEEvent;

  /// Tells the cache that a write changed something it holds, by raising the
  /// same event the daemon would have.
  ///
  /// Reusing the event path rather than adding a second one means locally
  /// caused staleness goes through the mapping that is already under test.
  void _markStale(String type) =>
      onSSEEvent?.call(hostId, SSEEvent(type, const {}));

  DaemonAPIService({
    required this.hostId,
    required this.serverUrl,
    required ApiClient api,
  }) : _api = api;

  // ==================== Auth Helpers ====================

  /// Exposed so SSE connections (NarrationService) can get a token via callback.
  Future<String> getToken() => _api.getToken();

  // ==================== Lifecycle ====================

  /// Start as the active host: SSE + fallback polling when SSE is down.
  Future<void> startActive() async {
    if (_running) return;
    _running = true;
    _isActiveHost = true;
    _startWatchdog();
    _connect(); // fire-and-forget — SSE runs in background
  }

  /// Start as a background host: SSE only, no polling.
  Future<void> startBackground() async {
    if (_running) return;
    _running = true;
    _isActiveHost = false;
    _startWatchdog();
    _connect(); // fire-and-forget — SSE runs in background
  }

  /// Re-establish the event stream after the app was suspended.
  ///
  /// [startActive] and [startBackground] cannot do this: both return early
  /// while `_running` is set, and it stays set across a pause because the
  /// stream is deliberately kept alive for background notifications. So resume
  /// used to be a no-op on the connection — exactly when the socket is most
  /// likely to have died unnoticed.
  Future<void> resume({required bool asActiveHost}) async {
    if (!_running) {
      await (asActiveHost ? startActive() : startBackground());
      return;
    }

    _isActiveHost = asActiveHost;

    // Timers do not fire while the process is suspended, so the watchdog and
    // any pending backoff came back late or not at all.
    _startWatchdog();

    // A brief screen-off leaves a healthy stream; rebuilding it would cost a
    // reconnect and a refetch for nothing.
    if (_connected && !stale) return;

    reconnect();
  }

  /// Catches a stream that died without ever erroring.
  void _startWatchdog() {
    _watchdogTimer?.cancel();
    _watchdogTimer = Timer.periodic(_watchdogInterval, (_) {
      if (!_running || !stale) return;
      debugPrint('[$hostId] stream silent past the heartbeat window');
      reconnect();
    });
  }

  /// Promote from background to active (fetch data, start polling if SSE is down).
  void promote() async {
    _isActiveHost = true;
    _markStale('session_updated');
    _markStale('notification_resolved');
    if (!_connected) _startPolling();
  }

  /// Demote from active to background (stop polling).
  void demote() {
    _isActiveHost = false;
    _pollTimer?.cancel();
    _pollTimer = null;
  }

  /// Fallback polling when SSE is disconnected. Stopped when SSE reconnects.
  void _startPolling() {
    _pollTimer?.cancel();
    _pollTimer = Timer.periodic(const Duration(seconds: 3), (_) {
      _markStale('session_updated');
    });
  }

  /// Stop the SSE connection and polling.
  void stop() {
    _running = false;
    _connected = false;
    _isActiveHost = false;
    _consecutiveFailures = 0;
    _lastBytesAt = null;
    _client?.close();
    _client = null;
    _reconnectTimer?.cancel();
    _reconnectTimer = null;
    _pollTimer?.cancel();
    _pollTimer = null;
    _watchdogTimer?.cancel();
    _watchdogTimer = null;
    _sessionDebounce?.cancel();
    _sessionDebounce = null;
    _notificationDebounce?.cancel();
    _notificationDebounce = null;
    notifyListeners();
  }

  // ==================== Session Cache ====================

  String get _sessionCacheKey => 'session_cache_$hostId';

  /// The session list left on disk by the last unfiltered read.
  ///
  /// What the dashboard draws before the first fetch resolves, so the app
  /// opens on data rather than on a spinner over data it already has. Mobile
  /// only: the desktop deliberately does not persist its cache, but the phone
  /// opens on a train.
  Future<List<Session>?> cachedSessions() async {
    try {
      final prefs = await SharedPreferences.getInstance();
      final raw = prefs.getString(_sessionCacheKey);
      if (raw == null) return null;
      final list = (jsonDecode(raw) as List?) ?? [];
      return list
          .map(
            (s) => Session.fromJson(s as Map<String, dynamic>, hostId: hostId),
          )
          .toList();
    } catch (_) {
      // Schema changed, corrupt cache, or no store at all. Either way the
      // fetch behind this is the real answer, so the seed just stands down.
      return null;
    }
  }

  /// Persist the raw session JSON for next launch.
  Future<void> _saveSessionCache(String rawJson) async {
    try {
      final prefs = await SharedPreferences.getInstance();
      await prefs.setString(_sessionCacheKey, rawJson);
    } catch (_) {
      // Best effort
    }
  }

  // ==================== SSE ====================

  Future<void> _connect() async {
    if (!_running) return;

    // Every attempt supersedes the one before it. A superseded attempt unwinds
    // once its client is closed, and without this guard its tail would mark the
    // live connection dead and queue a second, racing reconnect.
    final generation = ++_connectGeneration;
    bool superseded() => !_running || generation != _connectGeneration;

    _client?.close();
    final client = http.Client();
    _client = client;

    try {
      final request = http.Request('GET', Uri.parse('$serverUrl/api/events'));
      request.headers.addAll({
        'Authorization': 'Bearer ${await _api.getToken()}',
        'Accept': 'text/event-stream',
        'Cache-Control': 'no-cache',
      });

      final response = await client.send(request);
      if (superseded()) return;

      if (response.statusCode == 401) {
        debugPrint('[$hostId] SSE auth failed — refreshing token');
        _api.invalidateToken();
        _scheduleReconnect();
        return;
      }
      if (response.statusCode != 200) {
        debugPrint('[$hostId] SSE connect failed: HTTP ${response.statusCode}');
        _consecutiveFailures++;
        notifyListeners();
        _scheduleReconnect();
        return;
      }

      _consecutiveFailures = 0;
      _connected = true;
      _lastBytesAt = DateTime.now();
      // SSE is healthy — stop fallback polling
      _pollTimer?.cancel();
      _pollTimer = null;
      // A dead stream is exactly when notification_resolved events go missing,
      // so re-sync the tray against the daemon before trusting the stream
      // again. Resuming the app already does this; a network flap does not.
      _markStale('notification_resolved');
      // Whatever was broadcast while the socket was down is gone: the daemon
      // keeps no replay buffer. Anything holding data has to re-read, and
      // _markStale cannot say so — it reaches the cache and no screen.
      _handleEvent('stream_reconnected', const {});
      notifyListeners();

      String buffer = '';
      String currentEvent = '';

      await for (final chunk in response.stream.transform(utf8.decoder)) {
        if (superseded()) return;
        // Heartbeats count. The daemon sends ": heartbeat" every 30s, and on a
        // stream carrying no events it is the only proof the socket is alive.
        _lastBytesAt = DateTime.now();

        buffer += chunk;
        final lines = buffer.split('\n');
        buffer = lines.removeLast();

        for (final line in lines) {
          if (line.startsWith('event: ')) {
            currentEvent = line.substring(7).trim();
          } else if (line.startsWith('data: ') && currentEvent.isNotEmpty) {
            try {
              final data = jsonDecode(line.substring(6));
              _handleEvent(currentEvent, data);
            } catch (_) {}
            currentEvent = '';
          }
        }
      }
    } catch (e) {
      if (superseded()) return;
      debugPrint('[$hostId] SSE error: $e');
      _consecutiveFailures++;
    }

    if (superseded()) return;
    _connected = false;
    // SSE dropped — start fallback polling if this is the active host
    if (_isActiveHost && _pollTimer == null) _startPolling();
    notifyListeners();
    _scheduleReconnect();
  }

  void _handleEvent(String type, dynamic data) {
    final event = SSEEvent(type, data);
    _eventController.add(event);
    onSSEEvent?.call(hostId, event);

    // Debounce notification fetches — multiple SSE events within 500ms
    // collapse into a single HTTP call.
    _notificationDebounce?.cancel();
    _notificationDebounce = Timer(const Duration(milliseconds: 500), () {
      _markStale('notification_resolved');
    });

    // Debounce session fetches for active host
    if (_isActiveHost &&
        (type == 'session_status' ||
            type == 'session_updated' ||
            type == 'session_deleted' ||
            type == 'notification' ||
            type == 'notification_resolved' ||
            type == 'subagent_status')) {
      _sessionDebounce?.cancel();
      _sessionDebounce = Timer(const Duration(milliseconds: 500), () {
        _markStale('session_updated');
      });
    }
  }

  void _scheduleReconnect() {
    if (!_running) return;
    _reconnectTimer?.cancel();
    // Exponential backoff: 3s, 6s, 12s, 24s, capped at 30s
    final delay = Duration(
      seconds: (3 * (1 << (_consecutiveFailures - 1).clamp(0, 3))).clamp(3, 30),
    );
    debugPrint(
      '[$hostId] reconnecting in ${delay.inSeconds}s (failures=$_consecutiveFailures)',
    );
    _reconnectTimer = Timer(delay, _connect);
  }

  /// Force an immediate reconnect attempt, resetting failure count.
  void reconnect() {
    _reconnectTimer?.cancel();
    _consecutiveFailures = 0;
    notifyListeners();
    _connect();
  }

  // ==================== Notifications API ====================

  /// Reads the pending notifications and brings the OS tray in line with them.
  ///
  /// The reconciliation rides the read rather than sitting beside it: the tray
  /// is a copy of this answer, and letting the two be refreshed separately is
  /// how the tray ends up holding notifications the daemon has already
  /// resolved.
  Future<List<HeliosNotification>> listNotifications() async {
    final resp = await _api.get('/api/notifications');
    if (resp.statusCode != 200) {
      throw HeliosApiException('notifications', resp.statusCode);
    }
    final data = jsonDecode(resp.body);
    final list = (data['notifications'] as List?) ?? [];
    final parsed = list
        .map((n) => HeliosNotification.fromJson(n, hostId: hostId))
        .toList();
    _reconcilePosted(parsed);
    return parsed;
  }

  /// Bring the tray in line with the daemon, which owns notification status.
  ///
  /// This is the only thing that clears a notification answered while the SSE
  /// stream was dead, which is every approval made while the phone was dozing.
  /// Driven by the pending set rather than by the resolved rows: the daemon
  /// prunes old notifications, so one resolved a while back is absent from the
  /// response entirely and no per-row sweep would ever reach it.
  void _reconcilePosted(List<HeliosNotification> notifications) {
    NotificationService.instance.retainOnly(
      hostId,
      notifications.where((n) => n.isPending).map((n) => n.id).toSet(),
    );
  }

  Future<bool> sendAction(String id, Map<String, dynamic> body) async {
    return await sendActionError(id, body) == null;
  }

  /// [sendAction] that reports why it failed, so a card can tell the user
  /// instead of silently doing nothing — indistinguishable, otherwise, from
  /// the action never having been wired up. Returns null on success.
  Future<String?> sendActionError(String id, Map<String, dynamic> body) async {
    try {
      final resp = await _api.post('/api/notifications/$id/action', body: body);
      if (resp.statusCode == 200) {
        _markStale('notification_resolved');
        return null;
      }
      // 410 means someone else got there first — the terminal, or our own
      // answer racing the hook that retracts the notification. Either way the
      // question is answered, which is not a failure worth reporting.
      if (resp.statusCode == 410) {
        _markStale('notification_resolved');
        return null;
      }
      final message = _actionErrorMessage(resp.body);
      debugPrint('[$hostId] Action failed (${resp.statusCode}): $message');
      return message;
    } catch (e) {
      debugPrint('[$hostId] Failed to send action: $e');
      return 'Could not reach the daemon';
    }
  }

  String _actionErrorMessage(String body) {
    try {
      final decoded = jsonDecode(body);
      // jsonError puts the reason in "message"; "error" holds the status text.
      if (decoded is Map && decoded['message'] is String) {
        return decoded['message'] as String;
      }
    } catch (_) {
      // Fall through to the generic message.
    }
    return 'The daemon rejected the action';
  }

  Future<bool> dismissNotification(String id) async {
    try {
      final resp = await _api.post('/api/notifications/$id/dismiss');
      if (resp.statusCode == 200) {
        _markStale('notification_resolved');
        return true;
      }
    } catch (e) {
      debugPrint('[$hostId] Failed to dismiss: $e');
    }
    return false;
  }

  Future<bool> batchAction(
    List<String> ids,
    Map<String, dynamic> action,
  ) async {
    try {
      final resp = await _api.post(
        '/api/notifications/batch',
        body: {'notification_ids': ids, 'action': action},
      );
      if (resp.statusCode == 200) {
        _markStale('notification_resolved');
        return true;
      }
    } catch (e) {
      debugPrint('[$hostId] Failed to batch action: $e');
    }
    return false;
  }

  // ==================== Session API ====================

  /// Reads the session list under [query], and seeds the disk cache from it
  /// when the query is the unfiltered one.
  ///
  /// The disk write is conditional because only the whole list is worth
  /// showing on a cold launch: seeding from a search result would open the
  /// dashboard on whatever the user last typed.
  // ─── Schedules ─────────────────────────────────────────────────────────

  Future<List<Schedule>> listSchedules() async {
    final resp = await _api.get('/api/schedules');
    if (resp.statusCode != 200) {
      throw HeliosApiException('schedules', resp.statusCode);
    }
    final data = jsonDecode(resp.body);
    final list = (data['schedules'] as List?) ?? [];
    return list
        .map((s) => Schedule.fromJson(s as Map<String, dynamic>))
        .toList();
  }

  Future<Schedule> saveSchedule(String id, Map<String, dynamic> fields) async {
    final resp = id.isEmpty
        ? await _api.post('/api/schedules', body: fields)
        : await _api.patch('/api/schedules/$id', body: fields);
    final data = jsonDecode(resp.body);
    if (resp.statusCode != 200) {
      // The daemon refuses at save what would otherwise be found at 3am — a
      // cron that can never fire, a link that would close a loop — and says
      // which, so its message is worth more than the status.
      throw Exception(
        (data['message'] as String?) ?? 'could not save the schedule',
      );
    }
    return Schedule.fromJson(data['schedule'] as Map<String, dynamic>);
  }

  // ─── Channels ──────────────────────────────────────────────────────────

  /// Every channel on this host, the closed ones included.
  ///
  /// One request rather than two: the list shows the open ones and keeps the
  /// closed behind a disclosure, and a second call would be a second thing to
  /// keep in step.
  Future<List<Channel>> listChannels() async {
    final resp = await _api.get('/api/channels?archived=1');
    if (resp.statusCode != 200) {
      throw HeliosApiException('channels', resp.statusCode);
    }
    final data = jsonDecode(resp.body);
    final list = (data['channels'] as List?) ?? [];
    return list
        .map((c) => Channel.fromJson(c as Map<String, dynamic>))
        .toList();
  }

  /// A channel's spine: what was said to it, without the threads hanging off.
  /// Reading marks it read, which is what the unread count is counted against.
  Future<List<ChannelMessage>> channelMessages(String id) async {
    return _messages('/api/channels/${Uri.encodeComponent(id)}/messages');
  }

  /// One thread: the message it hangs off, then its replies.
  Future<List<ChannelMessage>> channelThread(String id, String root) async {
    return _messages(
      '/api/channels/${Uri.encodeComponent(id)}/threads/${Uri.encodeComponent(root)}',
    );
  }

  Future<List<ChannelMessage>> _messages(String path) async {
    final resp = await _api.get(path);
    if (resp.statusCode != 200) {
      throw HeliosApiException('channels', resp.statusCode);
    }
    final data = jsonDecode(resp.body);
    final list = (data['messages'] as List?) ?? [];
    return list
        .map((m) => ChannelMessage.fromJson(m as Map<String, dynamic>))
        .toList();
  }

  /// Says something. [threadRoot] answers a message rather than the channel,
  /// and the daemon resolves it to a thread root so a reply to a reply joins
  /// the same thread rather than opening a second layer.
  Future<void> postToChannel(
    String id,
    String message, {
    String threadRoot = '',
    bool urgent = false,
  }) async {
    final resp = await _api.post(
      '/api/channels/${Uri.encodeComponent(id)}/messages',
      body: {'message': message, 'urgent': urgent, 'thread_root': threadRoot},
    );
    if (resp.statusCode != 200) {
      throw HeliosApiException('channels', resp.statusCode);
    }
  }

  /// Makes a channel, or opens the one that already holds exactly these
  /// sessions. The reply says which, because being shown an existing
  /// conversation when you asked for a new one is otherwise unexplained.
  Future<(Channel, bool)> createChannel({
    required List<String> members,
    String name = '',
    String message = '',
  }) async {
    final resp = await _api.post(
      '/api/channels',
      body: {'name': name, 'members': members, 'message': message},
    );
    final data = jsonDecode(resp.body);
    if (resp.statusCode != 200) {
      throw Exception(
        (data['message'] as String?) ?? 'could not start the channel',
      );
    }
    return (
      Channel.fromJson(data['channel'] as Map<String, dynamic>),
      data['existing'] as bool? ?? false,
    );
  }

  Future<void> addToChannel(String id, String sessionId) async {
    final resp = await _api.post(
      '/api/channels/${Uri.encodeComponent(id)}/members',
      body: {'session': sessionId},
    );
    if (resp.statusCode != 200) {
      throw HeliosApiException('channels', resp.statusCode);
    }
  }

  Future<void> renameChannel(String id, String name) async {
    await _channelAction(id, 'rename', {'name': name});
  }

  /// Closes a channel, or reopens it. Closing is not hiding: the daemon
  /// refuses every message and every join afterwards.
  Future<void> setChannelArchived(String id, bool archived) async {
    await _channelAction(id, 'archive', {'archived': archived});
  }

  Future<void> _channelAction(
    String id,
    String action,
    Map<String, dynamic> body,
  ) async {
    final resp = await _api.post(
      '/api/channels/${Uri.encodeComponent(id)}/$action',
      body: body,
    );
    if (resp.statusCode != 200) {
      final data = jsonDecode(resp.body);
      // The daemon refuses what it will not do and says why — general cannot
      // be renamed or closed — so its message is worth more than the status.
      throw Exception((data['message'] as String?) ?? 'could not $action it');
    }
  }

  Future<void> deleteChannel(String id) async {
    final resp = await _api.delete('/api/channels/${Uri.encodeComponent(id)}');
    if (resp.statusCode != 200) {
      throw HeliosApiException('channels', resp.statusCode);
    }
  }

  Future<void> deleteSchedule(String id) async {
    final resp = await _api.delete('/api/schedules/$id');
    if (resp.statusCode != 200) {
      throw HeliosApiException('schedules', resp.statusCode);
    }
  }

  Future<void> runSchedule(String id) async {
    final resp = await _api.post('/api/schedules/$id/run');
    if (resp.statusCode != 200) {
      throw HeliosApiException('schedules', resp.statusCode);
    }
  }

  /// Runs a monitor's check once and reports what it saw, without firing.
  Future<CheckResult> checkSchedule(String id) async {
    final resp = await _api.post('/api/schedules/$id/check');
    if (resp.statusCode != 200) {
      throw HeliosApiException('schedules', resp.statusCode);
    }
    return CheckResult.fromJson(jsonDecode(resp.body) as Map<String, dynamic>);
  }

  /// The tail of a schedule's own log. Polled to follow it: there is no
  /// streaming log in the daemon, and a five-minute check does not need one.
  Future<List<String>> scheduleLog(String id, {int tail = 200}) async {
    final resp = await _api.get('/api/schedules/$id/log?tail=$tail');
    if (resp.statusCode != 200) {
      throw HeliosApiException('schedules', resp.statusCode);
    }
    final data = jsonDecode(resp.body);
    return ((data['lines'] as List?) ?? []).cast<String>();
  }

  Future<List<Session>> listSessions(SessionQuery query) async {
    final params = <String, String>{};
    if (query.q != null && query.q!.isNotEmpty) params['q'] = query.q!;
    if (query.status != null && query.status!.isNotEmpty) {
      params['status'] = query.status!;
    }
    if (query.filter != null && query.filter!.isNotEmpty) {
      params['filter'] = query.filter!;
    }
    if (query.cwd != null && query.cwd!.isNotEmpty) params['cwd'] = query.cwd!;
    // One schedule's runs. The ordinary list leaves them out.
    if (query.scheduleId != null && query.scheduleId!.isNotEmpty) {
      params['schedule_id'] = query.scheduleId!;
    }
    // Always, rather than only when the tree is on screen: the query is the
    // cache key, and a second variant of it would leave every optimistic write
    // painting an entry the screen is not reading. A daemon from before
    // grouping ignores the parameter.
    params['grouped'] = '1';

    final queryString = params.entries
        .map((e) => '${e.key}=${Uri.encodeComponent(e.value)}')
        .join('&');
    final path = queryString.isNotEmpty
        ? '/api/sessions?$queryString'
        : '/api/sessions';

    final resp = await _api.get(path);
    if (resp.statusCode != 200) {
      throw HeliosApiException('sessions', resp.statusCode);
    }
    final data = jsonDecode(resp.body);
    final list = (data['sessions'] as List?) ?? [];
    if (query.isUnfiltered) _saveSessionCache(jsonEncode(list));
    return list.map((s) => Session.fromJson(s, hostId: hostId)).toList();
  }

  Future<List<DirectoryInfo>> fetchDirectories() async {
    try {
      final resp = await _api.get('/api/sessions/directories');
      if (resp.statusCode == 200) {
        final data = jsonDecode(resp.body);
        final list = (data['directories'] as List?) ?? [];
        return list.map((d) => DirectoryInfo.fromJson(d)).toList();
      }
    } catch (e) {
      debugPrint('[$hostId] Failed to fetch directories: $e');
    }
    return [];
  }

  /// Reads a page of a transcript, or — given [afterSeq] and [epoch] — only
  /// what has been written since that message. Following a running session
  /// through deltas is what stops an event from costing a whole page.
  Future<TranscriptResult?> fetchTranscript(
    String sessionId, {
    int limit = 50,
    int offset = 0,
    int? afterSeq,
    String? epoch,
  }) async {
    try {
      final query = afterSeq != null
          ? 'limit=$limit&after_seq=$afterSeq&epoch=${Uri.encodeQueryComponent(epoch ?? '')}'
          : 'limit=$limit&offset=$offset';
      final resp = await _api.get('/api/sessions/$sessionId/transcript?$query');
      debugPrint(
        '[$hostId] fetchTranscript[$sessionId] status=${resp.statusCode}',
      );
      if (resp.statusCode == 200) {
        return TranscriptResult.fromJson(jsonDecode(resp.body));
      }
      debugPrint(
        '[$hostId] fetchTranscript[$sessionId] non-200 body=${resp.body}',
      );
    } catch (e) {
      debugPrint('[$hostId] fetchTranscript[$sessionId] exception: $e');
    }
    return null;
  }

  Future<List<Subagent>> fetchSubagents(String sessionId) async {
    try {
      final resp = await _api.get('/api/sessions/$sessionId/subagents');
      if (resp.statusCode == 200) {
        final data = jsonDecode(resp.body);
        final list = (data['subagents'] as List?) ?? [];
        return list.map((s) => Subagent.fromJson(s)).toList();
      }
    } catch (e) {
      debugPrint('[$hostId] Failed to fetch subagents: $e');
    }
    return [];
  }

  /// Uploads attachments and returns the path the daemon stored each under.
  ///
  /// The bytes stop at the daemon: the prompt carries the paths, and the agent
  /// opens them with its own tools. Returns null when the upload failed, which
  /// the caller reports rather than sending a prompt naming files that are not
  /// there.
  ///
  /// No session id. Attachments were once filed under one, which meant they
  /// could not be uploaded until a session existed — and that is what forced
  /// the desktop's new-session composer to launch its agent before it could
  /// upload, and prompt it afterwards. The daemon keeps uploads apart with a
  /// random prefix on the name instead.
  Future<List<String>?> uploadFiles(List<UploadFile> files) async {
    if (files.isEmpty) return const [];
    try {
      final resp = await _api.postFiles('/api/uploads', files);
      if (resp.statusCode != 200) {
        debugPrint('[$hostId] uploadFiles: ${resp.statusCode} ${resp.body}');
        return null;
      }
      final data = jsonDecode(resp.body);
      final list = (data['files'] as List?) ?? [];
      return list.map((f) => f['path'] as String).toList();
    } catch (e) {
      debugPrint('[$hostId] Failed to upload files: $e');
      return null;
    }
  }

  /// Sends a prompt and waits for the agent to accept it.
  ///
  /// Returns null when it did. Anything else is the reason it did not, worth
  /// showing: the daemon only answers once the agent has confirmed, so a
  /// failure here means the message is not in the session.
  Future<String?> sendSessionPrompt(String sessionId, String message) async {
    try {
      final resp = await _api.post(
        '/api/sessions/$sessionId/send',
        body: {'message': message},
      );
      debugPrint(
        '[$hostId] sendSessionPrompt: status=${resp.statusCode} body=${resp.body}',
      );
      if (resp.statusCode == 200) {
        _markStale('session_updated');
        return null;
      }
      return sendErrorMessage(resp.statusCode, resp.body);
    } catch (e) {
      debugPrint('[$hostId] Failed to send prompt: $e');
      if (HostConnection.isTailnetUrl(serverUrl)) {
        return 'Host unreachable — switch Tailscale on';
      }
      return 'Host unreachable';
    }
  }

  Future<bool> stopSession(String sessionId) async {
    try {
      final resp = await _api.post('/api/sessions/$sessionId/stop');
      if (resp.statusCode == 200) {
        _markStale('session_updated');
        return true;
      }
    } catch (e) {
      debugPrint('[$hostId] Failed to stop session: $e');
    }
    return false;
  }

  Future<bool> terminateSession(String sessionId) async {
    try {
      final resp = await _api.post('/api/sessions/$sessionId/terminate');
      if (resp.statusCode == 200) {
        _markStale('session_updated');
        return true;
      }
    } catch (e) {
      debugPrint('[$hostId] Failed to terminate session: $e');
    }
    return false;
  }

  /// Switches a session's permission mode, returning null on success or a
  /// message to show the user.
  ///
  /// Unlike the other session actions this reports why it failed: the daemon
  /// restarts the agent to apply the mode and refuses while it is working, and
  /// a silent no-op would leave the sheet showing the old mode with no
  /// explanation.
  Future<String?> setPermissionMode(String sessionId, String mode) async {
    try {
      final resp = await _api.post(
        '/api/sessions/$sessionId/permission-mode',
        body: {'mode': mode},
      );
      if (resp.statusCode == 200) {
        _markStale('session_updated');
        return null;
      }
      final body = jsonDecode(resp.body) as Map<String, dynamic>;
      if (body['error'] == 'session_busy') {
        return 'Session is busy — stop it first to change the mode';
      }
      if (body['error'] == 'session_ended') {
        return 'Session has ended';
      }
      return body['error'] as String? ?? 'Failed to change permission mode';
    } catch (e) {
      debugPrint('[$hostId] Failed to set permission mode: $e');
      return 'Failed to change permission mode';
    }
  }

  Future<bool> resumeSession(String sessionId) async {
    try {
      final resp = await _api.post('/api/sessions/$sessionId/resume');
      if (resp.statusCode == 200) {
        _markStale('session_updated');
        return true;
      }
    } catch (e) {
      debugPrint('[$hostId] Failed to resume session: $e');
    }
    return false;
  }

  /// Branches a session: a new one holding this one's whole conversation, and
  /// by default a git worktree of its own to work in.
  ///
  /// Returns the fork's id, or an error to show. The daemon's `warnings` are
  /// carried back rather than logged — "the fork shares the parent's folder"
  /// changes what the user should type next.
  Future<ForkResult> forkSession(
    String sessionId, {
    String? workspace,
    String? branch,
    String? prompt,
  }) async {
    try {
      final body = <String, dynamic>{};
      if (workspace != null) body['workspace'] = workspace;
      if (branch != null && branch.isNotEmpty) body['branch'] = branch;
      if (prompt != null && prompt.isNotEmpty) body['prompt'] = prompt;

      final resp = await _api.post('/api/sessions/$sessionId/fork', body: body);
      final decoded = jsonDecode(resp.body) as Map<String, dynamic>;
      if (resp.statusCode == 200) {
        _markStale('session_created');
        return ForkResult(
          sessionId: decoded['session_id'] as String? ?? '',
          warnings: [
            for (final w in (decoded['warnings'] as List? ?? const [])) '$w',
          ],
        );
      }
      return ForkResult(
        error: decoded['message'] as String? ?? 'Failed to fork the session',
      );
    } catch (e) {
      debugPrint('[$hostId] Failed to fork session: $e');
      return const ForkResult(error: 'Failed to fork the session');
    }
  }

  /// Writes a session's pinned flag, title, or group. The painting is the
  /// cache's job.
  ///
  /// An empty [group] unfiles the session, so the field is sent whenever it is
  /// given rather than whenever it is non-empty: the empty string is an answer.
  Future<bool> patchSession(
    String sessionId, {
    bool? pinned,
    String? title,
    String? group,
  }) async {
    try {
      final body = <String, dynamic>{};
      if (pinned != null) body['pinned'] = pinned;
      if (title != null) body['title'] = title;
      if (group != null) body['group'] = group;
      final resp = await _api.patch('/api/sessions/$sessionId', body: body);
      if (resp.statusCode == 200) return true;
    } catch (e) {
      debugPrint('[$hostId] Failed to patch session: $e');
    }
    return false;
  }

  Future<bool> deleteSession(String sessionId) async {
    try {
      final resp = await _api.delete('/api/sessions/$sessionId');
      if (resp.statusCode == 200) return true;
    } catch (e) {
      debugPrint('[$hostId] Failed to delete session: $e');
    }
    return false;
  }

  // ==================== Terminals API ====================

  /// The live terminals beside a session: its agent, then any shells.
  Future<List<TerminalInfo>> fetchTerminals(String sessionId) async {
    try {
      final resp = await _api.get(
        '/api/sessions/${Uri.encodeComponent(sessionId)}/terminals',
      );
      if (resp.statusCode == 200) {
        final data = jsonDecode(resp.body);
        final list = (data['terminals'] as List?) ?? [];
        return list
            .map((t) => TerminalInfo.fromJson(t as Map<String, dynamic>))
            .toList();
      }
    } catch (e) {
      debugPrint('[$hostId] fetchTerminals error: $e');
    }
    return [];
  }

  /// Opens a shell in the session's directory. It runs no agent and keeps no
  /// transcript: it is there for when the agent is busy and you want to run
  /// something yourself.
  Future<TerminalInfo?> openShell(String sessionId) async {
    try {
      final resp = await _api.post(
        '/api/sessions/${Uri.encodeComponent(sessionId)}/terminals',
      );
      if (isSuccess(resp.statusCode)) {
        return TerminalInfo.fromJson(
          jsonDecode(resp.body) as Map<String, dynamic>,
        );
      }
      debugPrint('[$hostId] openShell failed: ${resp.statusCode} ${resp.body}');
    } catch (e) {
      debugPrint('[$hostId] openShell error: $e');
    }
    return null;
  }

  /// Closes a shell. The daemon refuses this for a session's agent, which has
  /// stop and terminate of its own.
  Future<bool> closeTerminal(String terminalId) async {
    try {
      final resp = await _api.delete(
        '/api/terminals/${Uri.encodeComponent(terminalId)}',
      );
      return isSuccess(resp.statusCode);
    } catch (e) {
      debugPrint('[$hostId] closeTerminal error: $e');
    }
    return false;
  }

  // ==================== Settings API ====================

  /// Fetch all settings and personas from the backend.
  Future<Map<String, dynamic>?> getSettings() async {
    try {
      final resp = await _api.get('/api/settings');
      if (resp.statusCode == 200) {
        return jsonDecode(resp.body) as Map<String, dynamic>;
      }
    } catch (e) {
      debugPrint('[$hostId] getSettings error: $e');
    }
    return null;
  }

  /// Update settings on the backend (bulk upsert).
  Future<bool> updateSettings(Map<String, String> settings) async {
    try {
      final resp = await _api.post('/api/settings', body: settings);
      return isSuccess(resp.statusCode);
    } catch (e) {
      debugPrint('[$hostId] updateSettings error: $e');
    }
    return false;
  }

  // ==================== Host settings ====================

  /// Settings the daemon owns rather than this device. They live in this
  /// host's database, so each paired host holds its own and a phone with two
  /// hosts cannot set one and mean the other. Reading them from "whichever
  /// host answered first" is how they came to look like app settings.
  static const settingAutoTitle = 'autotitle.enabled';
  static const settingAutoTitleEmoji = 'autotitle.emoji';
  static const settingEvict = 'memory.evict';
  static const settingBudgetFraction = 'memory.budget_fraction';

  /// The budget slider's travel, as a share of the host's memory. It stops
  /// short of the whole machine at both ends: below a twentieth the budget
  /// cannot hold one agent, and at 100% eviction would only begin once the
  /// host was already swapping.
  static const budgetMin = 0.05;
  static const budgetMax = 0.9;
  static const budgetDefault = 0.25;

  /// Reads every daemon-owned setting in one request. The sort mode arrives in
  /// the same response, so fetching it on its own would ask the host the same
  /// question twice.
  ///
  /// The daemon answers with the map under a `settings` key. Reading the
  /// envelope as though it were the map gives a default for every setting,
  /// which is indistinguishable from a fresh install.
  Future<HostSettings> loadHostSettings() async {
    final body = await getSettings();
    if (body == null) throw const HeliosApiException('settings', 0);
    return HostSettings.fromMap(
      (body['settings'] as Map<String, dynamic>?) ?? const {},
    );
  }

  // ==================== Session order ====================

  /// The daemon owns the mode, so every client of this host agrees on it.
  static const settingSortMode = 'sessions.sort';

  /// Writes the arrangement. The cache paints it before this answers.
  Future<bool> setSessionOrder(List<String> sessionIds) async {
    try {
      final resp = await _api.post(
        '/api/sessions/order',
        body: {'order': sessionIds},
      );
      if (resp.statusCode == 200) return true;
    } catch (e) {
      debugPrint('[$hostId] setSessionOrder error: $e');
    }
    return false;
  }

  // ==================== Groups API ====================

  /// Every group on this host, parents before children.
  ///
  /// Throws rather than swallowing, because the caller has to tell a daemon
  /// that cannot hold groups from one that failed to answer: a 404 is the old
  /// daemon, and the tree falls back to flat without saying anything is wrong.
  Future<List<SessionGroup>> listGroups() async {
    final resp = await _api.get('/api/groups');
    if (resp.statusCode != 200) {
      throw HeliosApiException('groups', resp.statusCode);
    }
    final data = jsonDecode(resp.body);
    final list = (data['groups'] as List?) ?? [];
    return list
        .map((g) => SessionGroup.fromJson(g as Map<String, dynamic>))
        .toList();
  }

  /// Makes a group. An empty [parent] makes it a root.
  Future<SessionGroup?> createGroup(String name, {String parent = ''}) async {
    try {
      final resp = await _api.post(
        '/api/groups',
        body: {'name': name, 'parent': parent},
      );
      if (resp.statusCode == 200) {
        return SessionGroup.fromJson(
          jsonDecode(resp.body) as Map<String, dynamic>,
        );
      }
    } catch (e) {
      debugPrint('[$hostId] createGroup error: $e');
    }
    return null;
  }

  /// Renames a group, moves it under another, or both.
  Future<bool> patchGroup(String key, {String? name, String? parent}) async {
    try {
      final body = <String, dynamic>{};
      if (name != null) body['name'] = name;
      if (parent != null) body['parent'] = parent;
      final resp = await _api.patch(
        '/api/groups/${Uri.encodeComponent(key)}',
        body: body,
      );
      if (resp.statusCode == 200) return true;
    } catch (e) {
      debugPrint('[$hostId] patchGroup error: $e');
    }
    return false;
  }

  /// Deletes a group. Its subgroups and sessions come up a level.
  Future<bool> deleteGroup(String key) async {
    try {
      final resp = await _api.delete('/api/groups/${Uri.encodeComponent(key)}');
      if (resp.statusCode == 200) return true;
    } catch (e) {
      debugPrint('[$hostId] deleteGroup error: $e');
    }
    return false;
  }

  /// Arranges one parent's children. [keys] is that whole sibling list.
  Future<bool> setGroupOrder(String parent, List<String> keys) async {
    try {
      final resp = await _api.post(
        '/api/groups/order',
        body: {'parent': parent, 'order': keys},
      );
      if (resp.statusCode == 200) return true;
    } catch (e) {
      debugPrint('[$hostId] setGroupOrder error: $e');
    }
    return false;
  }

  // ==================== Providers & Models API ====================

  /// Every provider the daemon knows, ready or not.
  Future<List<ProviderInfo>> listProviders() async {
    final resp = await _api.get('/api/providers');
    if (resp.statusCode != 200) {
      throw HeliosApiException('providers', resp.statusCode);
    }
    final data = jsonDecode(resp.body);
    final list = (data['providers'] as List?) ?? [];
    return list.map((p) => ProviderInfo.fromJson(p)).toList();
  }

  List<ModelInfo> getCachedModels(String providerId) {
    return _modelCache[providerId] ?? [];
  }

  bool hasModelCache(String providerId) {
    final fetchedAt = _modelCacheFetchedAt[providerId];
    if (fetchedAt == null) return false;
    return DateTime.now().difference(fetchedAt) < _modelCacheTTL;
  }

  Future<List<ModelInfo>> fetchModels(
    String providerId, {
    bool forceRefresh = false,
  }) async {
    if (!forceRefresh && hasModelCache(providerId)) {
      return _modelCache[providerId]!;
    }

    try {
      final endpoint = forceRefresh
          ? '/api/providers/$providerId/models/refresh'
          : '/api/providers/$providerId/models';
      final resp = forceRefresh
          ? await _api.post(endpoint)
          : await _api.get(endpoint);
      if (resp.statusCode == 200) {
        final data = jsonDecode(resp.body);
        final list = (data['models'] as List?) ?? [];
        final models = list.map((m) => ModelInfo.fromJson(m)).toList();
        _modelCache[providerId] = models;
        _modelCacheFetchedAt[providerId] = DateTime.now();
        notifyListeners();
        return models;
      }
    } catch (e) {
      debugPrint('[$hostId] Failed to fetch models for $providerId: $e');
    }
    return _modelCache[providerId] ?? [];
  }

  // ==================== File Browser API ====================

  /// A folder's entries.
  ///
  /// Throws a [FileError] rather than returning null, so the screen can say
  /// which of not-found, permission and an unreachable host it was.
  Future<FileListing> listFiles(String path) async {
    final http.Response resp;
    try {
      resp = await _api.get('/api/files?path=${Uri.encodeComponent(path)}');
    } catch (e) {
      debugPrint('[$hostId] Failed to list files at $path: $e');
      throw FileError(FileErrorKind.unreachable, path, detail: '$e');
    }
    if (resp.statusCode != 200) {
      throw FileError.fromResponse(resp.statusCode, resp.body, path);
    }
    return FileListing.fromJson(await decodeJsonBody(resp.body));
  }

  /// Set once this daemon has answered `/api/file/raw` with a route-level 404,
  /// so every later read goes straight to the JSON endpoint instead of asking
  /// twice.
  bool _rawUnsupported = false;

  /// A file's contents, as bytes.
  ///
  /// [previous] is what the caller already holds. Its ETag goes out as
  /// `If-None-Match`, and a 304 hands the very same object back — the same
  /// `Uint8List`, so an image already decoded is not decoded again, and the
  /// same text, so a highlight keyed on it is still good.
  ///
  /// A daemon older than spec 65 has no raw endpoint; its 404 carries no
  /// `code`, which is how it is told apart from a file that is not there.
  Future<FileReadResult> readFile(
    String path, {
    FileReadResult? previous,
  }) async {
    if (_rawUnsupported) return _readFileJson(path);
    final http.Response resp;
    try {
      resp = await _api.get(
        '/api/file/raw?path=${Uri.encodeComponent(path)}',
        headers: {if (previous?.etag != null) 'If-None-Match': previous!.etag!},
      );
    } catch (e) {
      debugPrint('[$hostId] Failed to read file $path: $e');
      throw FileError(FileErrorKind.unreachable, path, detail: '$e');
    }
    switch (resp.statusCode) {
      case 304 when previous != null:
        return previous;
      case 200:
        return FileReadResult.fromRaw(path, resp);
      case 404 when !_hasErrorCode(resp.body):
        _rawUnsupported = true;
        return _readFileJson(path);
      case 413:
        return _tooLarge(path, resp.body);
    }
    final error = FileError.fromResponse(resp.statusCode, resp.body, path);
    if (error.kind == FileErrorKind.isDirectory) {
      return FileReadResult.directory(path: path);
    }
    throw error;
  }

  /// Where a player streams [path] from, and the header that lets it in
  /// (spec 67, 3.1). `stream=1` tells the daemon the body is not held in
  /// memory, which lifts its 10 MB limit. The player sends its own Range
  /// requests with the header attached.
  ///
  /// A pinned LAN host goes through [MediaRelay], because the native player
  /// cannot check the pin itself (spec 68).
  Future<MediaSource> mediaSource(String path) async {
    final uri = Uri.parse(
      '$serverUrl/api/file/raw?path=${Uri.encodeComponent(path)}&stream=1',
    );
    final headers = {'Authorization': 'Bearer ${await _api.getToken()}'};
    if (TlsPins.isPinned(uri)) {
      return MediaSource(
        uri: await MediaRelay.instance.open(uri, headers),
        headers: const {},
      );
    }
    return MediaSource(uri: uri, headers: headers);
  }

  /// Streams [path] into [destination], never holding more than one chunk.
  ///
  /// [onProgress] hears the bytes so far and the size the daemon gave, or 0.
  /// [cancelled] is asked between chunks; a cancelled or failed download
  /// deletes what it wrote and throws. Returns the bytes written.
  Future<int> downloadFile(
    String path,
    File destination, {
    void Function(int received, int total)? onProgress,
    bool Function()? cancelled,
  }) async {
    final http.StreamedResponse resp;
    try {
      resp = await _api.getStream(
        '/api/file/raw?path=${Uri.encodeComponent(path)}&download=1',
      );
    } catch (e) {
      throw FileError(FileErrorKind.unreachable, path, detail: '$e');
    }
    if (resp.statusCode != 200) {
      final body = await resp.stream.bytesToString();
      throw FileError.fromResponse(resp.statusCode, body, path);
    }
    final total =
        int.tryParse(resp.headers['x-helios-size'] ?? '') ??
        resp.contentLength ??
        0;
    final sink = destination.openWrite();
    var received = 0;
    try {
      await for (final chunk in resp.stream) {
        if (cancelled?.call() ?? false) throw const DownloadCancelled();
        sink.add(chunk);
        received += chunk.length;
        onProgress?.call(received, total);
      }
      await sink.close();
    } catch (_) {
      await sink.close();
      if (await destination.exists()) await destination.delete();
      rethrow;
    }
    return received;
  }

  static bool _hasErrorCode(String body) {
    try {
      final data = jsonDecode(body);
      return data is Map && data['code'] is String;
    } catch (_) {
      return false;
    }
  }

  FileReadResult _tooLarge(String path, String body) {
    final error = FileError.fromResponse(413, body, path);
    return FileReadResult.tooLarge(path: path, size: error.size ?? 0);
  }

  /// The read as it was before the raw endpoint, for a daemon that lacks it.
  Future<FileReadResult> _readFileJson(String path) async {
    final http.Response resp;
    try {
      // encoding=auto asks the daemon to base64 a file that is not text.
      // Without it a PNG comes back as U+FFFD, because the bytes were put
      // through a JSON string on the way out.
      resp = await _api.get(
        '/api/file?path=${Uri.encodeComponent(path)}&encoding=auto',
      );
    } catch (e) {
      debugPrint('[$hostId] Failed to read file $path: $e');
      throw FileError(FileErrorKind.unreachable, path, detail: '$e');
    }
    if (resp.statusCode == 200) {
      return FileReadResult.fromJson(await decodeJsonBody(resp.body));
    }
    if (resp.statusCode == 413) return _tooLarge(path, resp.body);
    final error = FileError.fromResponse(resp.statusCode, resp.body, path);
    // The daemon before spec 65 said so in words rather than in a code.
    if (error.kind == FileErrorKind.isDirectory ||
        (resp.statusCode == 400 &&
            (error.detail ?? '').contains('directory'))) {
      return FileReadResult.directory(path: path);
    }
    throw error;
  }

  /// The files this session's agent wrote, newest first.
  ///
  /// Empty from a daemon older than spec 65, which has no such route: the
  /// marks are extra information, and their absence is not an error worth
  /// showing.
  Future<List<TouchedFile>> fetchTouched(String sessionId) async {
    try {
      final resp = await _api.get('/api/sessions/$sessionId/touched');
      if (resp.statusCode != 200) return const [];
      final data = await decodeJsonBody(resp.body);
      final files = (data is Map ? data['files'] as List? : null) ?? const [];
      return files
          .whereType<Map<String, dynamic>>()
          .map(TouchedFile.fromJson)
          .toList();
    } catch (e) {
      debugPrint('[$hostId] Failed to read touched files for $sessionId: $e');
      return const [];
    }
  }

  Future<bool> createSession({
    required String provider,
    String? model,
    String? cwd,
    String? prompt,
    bool dangerouslySkipPermissions = false,
  }) async {
    try {
      final body = <String, dynamic>{'provider': provider};
      if (model != null && model.isNotEmpty) body['model'] = model;
      if (cwd != null && cwd.isNotEmpty) body['cwd'] = cwd;
      // A seeded session: the agent is started with something to do. The
      // schedules screen uses this to hand a description to an agent that
      // knows the CLI.
      if (prompt != null && prompt.isNotEmpty) body['prompt'] = prompt;
      if (dangerouslySkipPermissions) {
        body['dangerously_skip_permissions'] = true;
      }

      final resp = await _api.post('/api/sessions', body: body);
      if (resp.statusCode == 200) {
        _markStale('session_updated');
        return true;
      }
    } catch (e) {
      debugPrint('[$hostId] Failed to create session: $e');
    }
    return false;
  }

  Future<GitStatus?> gitStatus(String path) async {
    try {
      final resp = await _api.get(
        '/api/git/status?path=${Uri.encodeComponent(path)}',
      );
      if (resp.statusCode == 200) {
        return GitStatus.fromJson(await decodeJsonBody(resp.body));
      }
    } catch (e) {
      debugPrint('[$hostId] Failed to get git status for $path: $e');
    }
    return null;
  }

  /// The working-tree diff for a file, or its diff at a revision: [to] alone is
  /// that commit against its parent, [from] and [to] together are a range.
  Future<GitDiff?> gitDiff(
    String path,
    String file, {
    bool staged = false,
    String? from,
    String? to,
    bool untracked = false,
    bool mergeBase = false,
  }) async {
    try {
      final query = <String>[
        'path=${Uri.encodeComponent(path)}',
        'file=${Uri.encodeComponent(file)}',
        if (staged) 'staged=true',
        if (untracked) 'untracked=true',
        if (mergeBase) 'merge_base=true',
        if (from != null && from.isNotEmpty)
          'from=${Uri.encodeComponent(from)}',
        if (to != null && to.isNotEmpty) 'to=${Uri.encodeComponent(to)}',
      ];
      final resp = await _api.get('/api/git/diff?${query.join('&')}');
      if (resp.statusCode == 200) {
        return GitDiff.fromJson(jsonDecode(resp.body));
      }
    } catch (e) {
      debugPrint('[$hostId] Failed to get git diff for $file: $e');
    }
    return null;
  }

  /// Commit history. Defaults to what this branch added on top of its base;
  /// pass [all] for the whole history.
  Future<GitLog?> gitLog(
    String path, {
    String? base,
    bool all = false,
    int limit = 50,
    int skip = 0,
  }) async {
    try {
      final query = <String>[
        'path=${Uri.encodeComponent(path)}',
        'limit=$limit',
        if (skip > 0) 'skip=$skip',
        if (all) 'all=true',
        if (base != null && base.isNotEmpty)
          'base=${Uri.encodeComponent(base)}',
      ];
      final resp = await _api.get('/api/git/log?${query.join('&')}');
      if (resp.statusCode == 200) {
        return GitLog.fromJson(jsonDecode(resp.body));
      }
    } catch (e) {
      debugPrint('[$hostId] Failed to get git log for $path: $e');
    }
    return null;
  }

  /// The files one commit touched, or everything between two.
  /// The files a commit or a range changed. [mergeBase] diffs from where
  /// [from] and [to] forked rather than from [from] itself — a review of a
  /// branch against its base, which must not show what the base gained since.
  Future<GitChanges?> gitChanges(
    String path,
    String to, {
    String? from,
    bool mergeBase = false,
  }) async {
    try {
      final query = <String>[
        'path=${Uri.encodeComponent(path)}',
        'to=${Uri.encodeComponent(to)}',
        if (from != null && from.isNotEmpty)
          'from=${Uri.encodeComponent(from)}',
        if (mergeBase) 'merge_base=true',
      ];
      final resp = await _api.get('/api/git/changes?${query.join('&')}');
      if (resp.statusCode == 200) {
        return GitChanges.fromJson(jsonDecode(resp.body));
      }
    } catch (e) {
      debugPrint('[$hostId] Failed to get changes for $to: $e');
    }
    return null;
  }

  Future<List<Worktree>> gitWorktrees(String path) async {
    try {
      final resp = await _api.get(
        '/api/git/worktrees?path=${Uri.encodeComponent(path)}',
      );
      if (resp.statusCode == 200) {
        final data = jsonDecode(resp.body);
        return (data['worktrees'] as List?)
                ?.map((e) => Worktree.fromJson(e))
                .toList() ??
            [];
      }
    } catch (e) {
      debugPrint('[$hostId] Failed to get worktrees for $path: $e');
    }
    return [];
  }

  // ─── Remote desktop (spec 66) ──────────────────────────────────────────

  /// The host's desktop, or null when the daemon predates it.
  ///
  /// A 404 is an answer, not a failure: it is what hides the entry points on a
  /// host that cannot have a desktop yet.
  Future<DesktopStatus?> desktopStatus() async {
    final resp = await _api.get('/api/desktop');
    if (resp.statusCode == 404) return null;
    if (resp.statusCode != 200) {
      throw HeliosApiException('desktop', resp.statusCode);
    }
    return DesktopStatus.fromJson(
      jsonDecode(resp.body) as Map<String, dynamic>,
    );
  }

  /// Turns remote desktop on for this host. Answers the whole new state.
  Future<DesktopStatus> enableDesktop() async {
    final resp = await _api.post(
      '/api/desktop/enable',
      body: {'enabled': true},
    );
    if (resp.statusCode != 200) throw _desktopRefusal(resp);
    return DesktopStatus.fromJson(
      jsonDecode(resp.body) as Map<String, dynamic>,
    );
  }

  /// Starts the install. Progress arrives as `desktop_state` events.
  Future<void> installDesktop() async {
    final resp = await _api.post('/api/desktop/install');
    if (resp.statusCode == 202 || resp.statusCode == 200) return;
    throw _desktopRefusal(resp);
  }

  /// A single-use ticket for the tunnel, valid for 30 seconds.
  Future<DesktopTicket> desktopTicket() async {
    final resp = await _api.post('/api/desktop/ticket');
    if (resp.statusCode != 200) throw _desktopRefusal(resp);
    final data = jsonDecode(resp.body) as Map<String, dynamic>;
    return DesktopTicket(
      data['ticket'] as String? ?? '',
      expiresAt: DateTime.tryParse(data['expires_at'] as String? ?? ''),
    );
  }

  /// Sets the desktop session's DPI, live. Returns what the host applied.
  Future<int> setDesktopDpi(int dpi) async {
    final resp = await _api.put('/api/desktop/display', body: {'dpi': dpi});
    if (resp.statusCode != 200) throw _desktopRefusal(resp);
    final data = jsonDecode(resp.body) as Map<String, dynamic>;
    return (data['dpi'] as num?)?.toInt() ?? dpi;
  }

  /// The page the WebView loads. The ticket rides in the fragment, which a
  /// browser never sends to a server, so it stays out of every log on the way.
  Uri desktopPageUri(
    DesktopTicket ticket, {
    required int width,
    required int height,
    required int dpi,
  }) {
    final base = serverUrl.endsWith('/')
        ? serverUrl.substring(0, serverUrl.length - 1)
        : serverUrl;
    final fragment = Uri(
      queryParameters: {
        'ticket': ticket.ticket,
        'width': '$width',
        'height': '$height',
        'dpi': '$dpi',
      },
    ).query;
    return Uri.parse('$base/desktop/#$fragment');
  }

  DesktopActionException _desktopRefusal(http.Response resp) {
    var code = '';
    var message = '';
    try {
      final data = jsonDecode(resp.body);
      if (data is Map) {
        code = data['code'] as String? ?? '';
        message = data['error'] as String? ?? '';
      }
    } catch (_) {
      // A proxy's page rather than the daemon's JSON.
    }
    return DesktopActionException(resp.statusCode, code, message);
  }

  @override
  void dispose() {
    stop();
    _eventController.close();
    // The client holds connections open between requests, so a host that is
    // gone has to give them back.
    _api.close();
    super.dispose();
  }
}

class SSEEvent {
  final String type;
  final dynamic data;
  SSEEvent(this.type, this.data);
}

/// A daemon read that came back with something other than 200.
///
/// Thrown rather than swallowed so a cache entry can hold the failure and a
/// screen can say what went wrong, instead of showing an empty list that looks
/// like a host with no sessions.
class HeliosApiException implements Exception {
  final String resource;
  final int statusCode;
  const HeliosApiException(this.resource, this.statusCode);

  @override
  String toString() => 'HeliosApiException($resource, $statusCode)';
}

/// The host settings, parsed.
///
/// Typed fields rather than the daemon's string map: the budget has to be
/// clamped at the boundary, and every reader wants a bool. Writes merge by
/// field for the same reason the daemon merges by key — several screens own
/// disjoint parts of this and must not blank each other's.
class HostSettings {
  final bool manualOrder;
  final bool autoTitleEnabled;

  /// Off unless turned on: Flutter ships no Nerd Font, so the glyphs render as
  /// empty boxes on the phone.
  final bool autoTitleEmoji;
  final bool evictEnabled;
  final double budgetFraction;

  const HostSettings({
    this.manualOrder = false,
    this.autoTitleEnabled = false,
    this.autoTitleEmoji = false,
    this.evictEnabled = false,
    this.budgetFraction = DaemonAPIService.budgetDefault,
  });

  factory HostSettings.fromMap(Map<String, dynamic> settings) {
    // Clamped rather than trusted: the setting predates the slider, so a
    // stored value can sit outside its travel.
    final budget = double.tryParse(
      '${settings[DaemonAPIService.settingBudgetFraction] ?? ''}',
    );
    return HostSettings(
      manualOrder: settings[DaemonAPIService.settingSortMode] == 'manual',
      autoTitleEnabled: settings[DaemonAPIService.settingAutoTitle] == 'true',
      autoTitleEmoji:
          settings[DaemonAPIService.settingAutoTitleEmoji] == 'true',
      evictEnabled: settings[DaemonAPIService.settingEvict] == 'true',
      budgetFraction: budget == null
          ? DaemonAPIService.budgetDefault
          : budget.clamp(
              DaemonAPIService.budgetMin,
              DaemonAPIService.budgetMax,
            ),
    );
  }

  HostSettings copyWith({
    bool? manualOrder,
    bool? autoTitleEnabled,
    bool? autoTitleEmoji,
    bool? evictEnabled,
    double? budgetFraction,
  }) => HostSettings(
    manualOrder: manualOrder ?? this.manualOrder,
    autoTitleEnabled: autoTitleEnabled ?? this.autoTitleEnabled,
    autoTitleEmoji: autoTitleEmoji ?? this.autoTitleEmoji,
    evictEnabled: evictEnabled ?? this.evictEnabled,
    budgetFraction: budgetFraction ?? this.budgetFraction,
  );
}

/// The filters a session list is read under, and the key it is cached against.
///
/// Two different filters are two different questions with two different
/// answers, so they must not share an entry.
class SessionQuery {
  final String? q;
  final String? status;
  final String? filter;
  final String? cwd;

  /// Narrows to the runs of one schedule, which is what the runs list is.
  final String? scheduleId;

  const SessionQuery({
    this.q,
    this.status,
    this.filter,
    this.cwd,
    this.scheduleId,
  });

  static const all = SessionQuery();

  /// Whether this is the whole list, which is the only one worth persisting.
  bool get isUnfiltered =>
      (q == null || q!.isEmpty) && (cwd == null || cwd!.isEmpty);

  @override
  bool operator ==(Object other) =>
      other is SessionQuery &&
      other.q == q &&
      other.status == status &&
      other.filter == filter &&
      other.cwd == cwd &&
      other.scheduleId == scheduleId;

  @override
  int get hashCode => Object.hash(q, status, filter, cwd, scheduleId);

  @override
  String toString() =>
      'SessionQuery(q: $q, status: $status, filter: $filter, cwd: $cwd)';
}

class FileEntry {
  final String name;
  final String path;
  final bool isDir;
  final int size;
  final String modTime;

  /// Whether git ignores this entry. Null when the daemon did not say — an
  /// older daemon, a cold index, or a folder outside any repository — and then
  /// nothing is dimmed.
  final bool? ignored;

  FileEntry({
    required this.name,
    required this.path,
    required this.isDir,
    required this.size,
    required this.modTime,
    this.ignored,
  });

  factory FileEntry.fromJson(Map<String, dynamic> json) {
    return FileEntry(
      name: json['name'] as String,
      path: json['path'] as String,
      isDir: json['is_dir'] as bool? ?? false,
      size: (json['size'] as num?)?.toInt() ?? 0,
      modTime: json['mod_time'] as String? ?? '',
      ignored: json['ignored'] as bool?,
    );
  }

  String get formattedSize {
    if (size < 1024) return '$size B';
    if (size < 1024 * 1024) return '${(size / 1024).toStringAsFixed(1)} KB';
    if (size < 1024 * 1024 * 1024) {
      return '${(size / (1024 * 1024)).toStringAsFixed(1)} MB';
    }
    return '${(size / (1024 * 1024 * 1024)).toStringAsFixed(1)} GB';
  }
}

class FileListing {
  final String path;
  final List<FileEntry> entries;

  FileListing({required this.path, required this.entries});

  factory FileListing.fromJson(Map<String, dynamic> json) {
    final list = (json['entries'] as List?) ?? [];
    return FileListing(
      path: json['path'] as String,
      entries: list
          .map((e) => FileEntry.fromJson(e as Map<String, dynamic>))
          .toList(),
    );
  }
}

class FileReadResult {
  final String path;
  final int size;

  /// The file's text. Null for a file that is not text, whose [bytes] are set
  /// instead.
  final String? content;

  /// How the daemon sent it: 'utf8' or 'binary' from the raw endpoint,
  /// 'base64' from the JSON one when the file was not text. Absent from a
  /// daemon older than the encoding parameter, where a file that is not UTF-8
  /// has already lost its bytes and the heuristic below is all there is to go
  /// on.
  final String? encoding;

  /// The bytes of a file that is not text, decoded once.
  ///
  /// A field rather than a getter on purpose: `Image.memory` keys its cache on
  /// the list's identity, so a getter that decoded afresh on every build would
  /// decode the picture again on every frame.
  final Uint8List? bytes;

  /// The daemon's validator for this exact version, `W/"<size>-<mtime>"`.
  /// Null from a daemon older than spec 65.
  final String? etag;

  /// RFC 3339, as the daemon formats `mod_time`.
  final String? modTime;

  final bool isTooLarge;
  final bool isDirectory;

  FileReadResult({
    required this.path,
    required this.size,
    this.content,
    this.encoding,
    this.bytes,
    this.etag,
    this.modTime,
    this.isTooLarge = false,
    this.isDirectory = false,
  });

  factory FileReadResult.fromJson(Map<String, dynamic> json) {
    final encoding = json['encoding'] as String?;
    final content = json['content'] as String?;
    Uint8List? bytes;
    if (encoding == 'base64' && content != null) {
      try {
        bytes = base64Decode(content);
      } catch (_) {
        bytes = null;
      }
    }
    return FileReadResult(
      path: json['path'] as String,
      size: (json['size'] as num?)?.toInt() ?? 0,
      content: encoding == 'base64' ? null : content,
      encoding: encoding,
      bytes: bytes,
      etag: json['etag'] as String?,
      modTime: json['mod_time'] as String?,
    );
  }

  /// The body of `GET /api/file/raw`.
  ///
  /// Text is decoded here, once, with `utf8.decode`; the daemon has already
  /// said whether it is text, so nothing on this side has to guess.
  factory FileReadResult.fromRaw(String path, http.Response resp) {
    final body = resp.bodyBytes;
    final headers = resp.headers;
    var encoding = headers['x-helios-encoding'];
    String? text;
    if (encoding != 'binary') {
      try {
        text = utf8.decode(body);
        encoding = 'utf8';
      } on FormatException {
        encoding = 'binary';
      }
    }
    return FileReadResult(
      path: path,
      size: int.tryParse(headers['x-helios-size'] ?? '') ?? body.length,
      content: text,
      encoding: encoding,
      bytes: text == null ? body : null,
      etag: headers['etag'],
      modTime: headers['x-helios-mod-time'],
    );
  }

  factory FileReadResult.tooLarge({required String path, required int size}) {
    return FileReadResult(path: path, size: size, isTooLarge: true);
  }

  factory FileReadResult.directory({required String path}) {
    return FileReadResult(path: path, size: 0, isDirectory: true);
  }

  /// Whether this is a raster picture this build can draw. SVG is text, and is
  /// drawn by [isSvg]'s own path.
  bool get isImage =>
      bytes != null && isImagePath(path) && extensionOf(path) != 'svg';

  bool get isSvg => extensionOf(path) == 'svg' && content != null;

  bool get isBinary {
    if (bytes != null) return true;
    if (encoding == 'base64' || encoding == 'binary') return true;
    if (encoding == 'utf8') return false;
    final c = content;
    if (c == null || c.isEmpty) return false;
    // Sample first 8KB for binary detection
    final sample = c.length > 8192 ? c.substring(0, 8192) : c;
    int nonPrintable = 0;
    for (final cp in sample.runes) {
      if (cp == 0) return true; // null byte = definitely binary
      if (cp < 9 || (cp > 13 && cp < 32)) nonPrintable++;
    }
    return nonPrintable / sample.runes.length > 0.30;
  }

  String get formattedSize {
    if (size < 1024) return '$size B';
    if (size < 1024 * 1024) return '${(size / 1024).toStringAsFixed(1)} KB';
    return '${(size / (1024 * 1024)).toStringAsFixed(1)} MB';
  }
}

/// A file this session's agent wrote, from `GET /api/sessions/{id}/touched`.
class TouchedFile {
  final String path;

  /// When the agent last wrote it.
  final DateTime? lastAt;

  /// The provider's own tool name — Edit, Write, apply_patch.
  final String tool;

  /// How many tool calls in the session touched it.
  final int count;

  /// The first changed line of the last edit, when the daemon found it.
  final int? line;

  final bool deleted;

  const TouchedFile({
    required this.path,
    this.lastAt,
    this.tool = '',
    this.count = 1,
    this.line,
    this.deleted = false,
  });

  factory TouchedFile.fromJson(Map<String, dynamic> json) => TouchedFile(
    path: json['path'] as String? ?? '',
    lastAt: DateTime.tryParse(json['last_at'] as String? ?? ''),
    tool: json['tool'] as String? ?? '',
    count: (json['count'] as num?)?.toInt() ?? 1,
    line: (json['line'] as num?)?.toInt(),
    deleted: json['deleted'] as bool? ?? false,
  );
}

/// One live terminal: a session's agent, or a shell opened beside it.
class TerminalInfo {
  final String id;
  final String parent;
  final String kind;
  final String cwd;

  TerminalInfo({
    required this.id,
    required this.parent,
    required this.kind,
    required this.cwd,
  });

  factory TerminalInfo.fromJson(Map<String, dynamic> json) => TerminalInfo(
    id: json['id'] as String,
    parent: json['parent'] as String? ?? '',
    kind: json['kind'] as String? ?? 'shell',
    cwd: json['cwd'] as String? ?? '',
  );

  bool get isAgent => kind == 'agent';
}

class DirectoryInfo {
  final String cwd;
  final String project;
  final int sessionCount;
  final int activeCount;

  DirectoryInfo({
    required this.cwd,
    required this.project,
    required this.sessionCount,
    required this.activeCount,
  });

  factory DirectoryInfo.fromJson(Map<String, dynamic> json) {
    return DirectoryInfo(
      cwd: json['cwd'] as String,
      project: json['project'] as String? ?? '',
      sessionCount: json['session_count'] as int? ?? 0,
      activeCount: json['active_count'] as int? ?? 0,
    );
  }

  String get shortCwd {
    final parts = cwd.split('/');
    if (parts.length <= 3) return cwd;
    return '.../${parts.sublist(parts.length - 2).join('/')}';
  }
}

class GitChange {
  final String path;
  final String status;

  const GitChange({required this.path, required this.status});

  factory GitChange.fromJson(Map<String, dynamic> json) {
    return GitChange(
      path: json['path'] as String,
      status: json['status'] as String? ?? '?',
    );
  }

  String get fileName => path.split('/').last;
}

class GitStatus {
  final String root;
  final String branch;
  final bool dirty;
  final int ahead;
  final int behind;
  final List<GitChange> staged;
  final List<GitChange> unstaged;
  final List<GitChange> untracked;

  GitStatus({
    required this.root,
    required this.branch,
    required this.dirty,
    required this.ahead,
    required this.behind,
    required this.staged,
    required this.unstaged,
    required this.untracked,
  });

  factory GitStatus.fromJson(Map<String, dynamic> json) {
    return GitStatus(
      root: json['root'] as String? ?? '',
      branch: json['branch'] as String,
      dirty: json['dirty'] as bool? ?? false,
      ahead: json['ahead'] as int? ?? 0,
      behind: json['behind'] as int? ?? 0,
      staged:
          (json['staged'] as List?)
              ?.map((e) => GitChange.fromJson(e))
              .toList() ??
          [],
      unstaged:
          (json['unstaged'] as List?)
              ?.map((e) => GitChange.fromJson(e))
              .toList() ??
          [],
      untracked:
          (json['untracked'] as List?)
              ?.map((e) => GitChange.fromJson(e))
              .toList() ??
          [],
    );
  }

  int get totalChanges => staged.length + unstaged.length + untracked.length;
}

class GitDiff {
  final String file;
  final String language;
  final String diff;
  final String stat;

  GitDiff({
    required this.file,
    required this.language,
    required this.diff,
    required this.stat,
  });

  factory GitDiff.fromJson(Map<String, dynamic> json) {
    return GitDiff(
      file: json['file'] as String,
      language: json['language'] as String? ?? '',
      diff: json['diff'] as String? ?? '',
      stat: json['stat'] as String? ?? '',
    );
  }
}

class Commit {
  final String sha;
  final String short;
  final String author;
  final String date;
  final String subject;
  final int files;
  final int insertions;
  final int deletions;

  Commit({
    required this.sha,
    required this.short,
    required this.author,
    required this.date,
    required this.subject,
    required this.files,
    required this.insertions,
    required this.deletions,
  });

  factory Commit.fromJson(Map<String, dynamic> json) {
    return Commit(
      sha: json['sha'] as String? ?? '',
      short: json['short'] as String? ?? '',
      author: json['author'] as String? ?? '',
      date: json['date'] as String? ?? '',
      subject: json['subject'] as String? ?? '',
      files: json['files'] as int? ?? 0,
      insertions: json['insertions'] as int? ?? 0,
      deletions: json['deletions'] as int? ?? 0,
    );
  }

  String get timeAgo => _timeAgo(date);
}

/// Formats an ISO-8601 commit date the way the rest of the app formats times.
String _timeAgo(String iso) {
  if (iso.isEmpty) return '';
  try {
    final d = DateTime.parse(iso);
    final diff = DateTime.now().toUtc().difference(d.toUtc());
    if (diff.inSeconds < 60) return 'just now';
    if (diff.inMinutes < 60) return '${diff.inMinutes}m ago';
    if (diff.inHours < 24) return '${diff.inHours}h ago';
    if (diff.inDays < 7) return '${diff.inDays}d ago';
    return '${d.month}/${d.day}';
  } catch (_) {
    return iso;
  }
}

class GitLog {
  final String root;
  final String branch;

  /// What the branch was compared against — empty when there was nothing to
  /// compare against.
  final String base;

  /// 'branch' for base..HEAD, 'all' for the whole history.
  final String scope;
  final List<Commit> commits;
  final bool hasMore;

  GitLog({
    required this.root,
    required this.branch,
    required this.base,
    required this.scope,
    required this.commits,
    required this.hasMore,
  });

  factory GitLog.fromJson(Map<String, dynamic> json) {
    return GitLog(
      root: json['root'] as String? ?? '',
      branch: json['branch'] as String? ?? '',
      base: json['base'] as String? ?? '',
      scope: json['scope'] as String? ?? 'all',
      commits:
          (json['commits'] as List?)?.map((e) => Commit.fromJson(e)).toList() ??
          [],
      hasMore: json['has_more'] as bool? ?? false,
    );
  }
}

class CommitFile {
  final String path;

  /// The old path, on a rename or a copy.
  final String from;
  final String status;
  final int insertions;
  final int deletions;

  CommitFile({
    required this.path,
    required this.from,
    required this.status,
    required this.insertions,
    required this.deletions,
  });

  factory CommitFile.fromJson(Map<String, dynamic> json) {
    return CommitFile(
      path: json['path'] as String? ?? '',
      from: json['from'] as String? ?? '',
      status: json['status'] as String? ?? 'M',
      insertions: json['insertions'] as int? ?? 0,
      deletions: json['deletions'] as int? ?? 0,
    );
  }

  String get fileName => path.split('/').last;
}

class GitChanges {
  final String from;
  final String to;

  /// True when this is one commit rather than a range — only then are the
  /// commit's own subject, author, date and body filled in.
  final bool single;
  final List<CommitFile> files;
  final int insertions;
  final int deletions;
  final bool truncated;
  final String subject;
  final String author;
  final String date;
  final String body;
  final List<String> parents;

  GitChanges({
    required this.from,
    required this.to,
    required this.single,
    required this.files,
    required this.insertions,
    required this.deletions,
    required this.truncated,
    required this.subject,
    required this.author,
    required this.date,
    required this.body,
    required this.parents,
  });

  factory GitChanges.fromJson(Map<String, dynamic> json) {
    return GitChanges(
      from: json['from'] as String? ?? '',
      to: json['to'] as String? ?? '',
      single: json['single'] as bool? ?? false,
      files:
          (json['files'] as List?)
              ?.map((e) => CommitFile.fromJson(e))
              .toList() ??
          [],
      insertions: json['insertions'] as int? ?? 0,
      deletions: json['deletions'] as int? ?? 0,
      truncated: json['truncated'] as bool? ?? false,
      subject: json['subject'] as String? ?? '',
      author: json['author'] as String? ?? '',
      date: json['date'] as String? ?? '',
      body: json['body'] as String? ?? '',
      parents:
          (json['parents'] as List?)?.map((e) => e.toString()).toList() ?? [],
    );
  }

  String get timeAgo => _timeAgo(date);

  String get shortTo => to.length > 7 ? to.substring(0, 7) : to;

  String get shortFrom => from.length > 7 ? from.substring(0, 7) : from;
}

class Worktree {
  final String path;
  final String branch;
  final bool isMain;
  final String head;
  final String subject;

  /// ISO-8601 date of the last commit — what "last touched" is ordered by.
  final String date;
  final bool detached;
  final bool locked;
  final int ahead;
  final int behind;

  /// Number of changed files in that worktree.
  final int dirty;

  /// What ahead/behind were measured against — empty when nothing was found.
  final String base;

  Worktree({
    required this.path,
    required this.branch,
    required this.isMain,
    this.head = '',
    this.subject = '',
    this.date = '',
    this.detached = false,
    this.locked = false,
    this.ahead = 0,
    this.behind = 0,
    this.dirty = 0,
    this.base = '',
  });

  factory Worktree.fromJson(Map<String, dynamic> json) {
    return Worktree(
      path: json['path'] as String,
      branch: json['branch'] as String? ?? '',
      isMain: json['is_main'] as bool? ?? false,
      head: json['head'] as String? ?? '',
      subject: json['subject'] as String? ?? '',
      date: json['date'] as String? ?? '',
      detached: json['detached'] as bool? ?? false,
      locked: json['locked'] as bool? ?? false,
      ahead: json['ahead'] as int? ?? 0,
      behind: json['behind'] as int? ?? 0,
      dirty: json['dirty'] as int? ?? 0,
      base: json['base'] as String? ?? '',
    );
  }

  String get shortPath {
    final parts = path.split('/');
    if (parts.length <= 3) return path;
    return '.../${parts.sublist(parts.length - 2).join('/')}';
  }

  String get timeAgo => _timeAgo(date);
}

/// Whether a response says the request was carried out.
///
/// Not every write answers 200: a write with nothing to report answers 204,
/// which `POST /api/settings` does. Reading that as a failure is what left the
/// sort toggle looking dead — the daemon had stored the mode and the app had
/// decided it hadn't.
bool isSuccess(int statusCode) => statusCode >= 200 && statusCode < 300;

/// Most recently committed first. Worktrees with no date — pruned, or past the
/// detail cap the daemon enforces — keep their listing order at the end.
List<Worktree> sortWorktreesByLastTouched(List<Worktree> worktrees) {
  final order = {
    for (var i = 0; i < worktrees.length; i++) worktrees[i].path: i,
  };
  final sorted = [...worktrees];
  sorted.sort((a, b) {
    final da = DateTime.tryParse(a.date)?.toUtc();
    final db = DateTime.tryParse(b.date)?.toUtc();
    if (da == null || db == null) {
      if (da == db) return order[a.path]!.compareTo(order[b.path]!);
      return da == null ? 1 : -1;
    }
    final byDate = db.compareTo(da);
    return byDate != 0 ? byDate : order[a.path]!.compareTo(order[b.path]!);
  });
  return sorted;
}

/// What a fork attempt came back with: the new session, or why there is none.
class ForkResult {
  final String sessionId;
  final List<String> warnings;
  final String? error;

  const ForkResult({this.sessionId = '', this.warnings = const [], this.error});

  bool get ok => error == null && sessionId.isNotEmpty;
}

/// A stream a player can open: the URL, and the header it must send.
class MediaSource {
  final Uri uri;
  final Map<String, String> headers;

  const MediaSource({required this.uri, required this.headers});
}

/// A download the person stopped before it finished.
class DownloadCancelled implements Exception {
  const DownloadCancelled();

  @override
  String toString() => 'Download cancelled';
}
