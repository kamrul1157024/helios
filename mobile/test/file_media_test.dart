import 'dart:async';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:helios/screens/file_browser_screen.dart';
import 'package:helios/widgets/file_download.dart';
import 'package:shared_preferences/shared_preferences.dart';
import 'package:video_player/video_player.dart';
import 'package:video_player_platform_interface/video_player_platform_interface.dart';

import 'support/fake_files_daemon.dart';

// See docs/specs/67-file-media-and-download.md, phase 3.

/// A player with no platform view behind it. It records what it was asked to
/// open and where it was asked to seek, and reports a ten-second clip.
class FakeVideoPlatform extends VideoPlayerPlatform {
  final List<DataSource> opened = [];
  final List<Duration> seeks = [];
  final Map<int, StreamController<VideoEvent>> _events = {};
  Duration _position = Duration.zero;
  int _next = 0;

  /// When set, the player says it cannot open the file.
  bool fail = false;

  @override
  Future<void> init() async {}

  @override
  Future<int?> create(DataSource dataSource) => createWithOptions(
    VideoCreationOptions(
      dataSource: dataSource,
      viewType: VideoViewType.textureView,
    ),
  );

  @override
  Future<int?> createWithOptions(VideoCreationOptions options) async {
    opened.add(options.dataSource);
    final id = _next++;
    final events = StreamController<VideoEvent>();
    _events[id] = events;
    if (fail) {
      events.addError(PlatformException(code: 'source', message: 'no codec'));
    } else {
      events.add(
        VideoEvent(
          eventType: VideoEventType.initialized,
          duration: const Duration(seconds: 10),
          size: const Size(320, 180),
        ),
      );
    }
    return id;
  }

  @override
  Stream<VideoEvent> videoEventsFor(int playerId) => _events[playerId]!.stream;

  @override
  Future<void> dispose(int playerId) async => _events.remove(playerId)?.close();

  @override
  Future<void> setLooping(int playerId, bool looping) async {}

  @override
  Future<void> play(int playerId) async {}

  @override
  Future<void> pause(int playerId) async {}

  @override
  Future<void> setVolume(int playerId, double volume) async {}

  @override
  Future<void> setPlaybackSpeed(int playerId, double speed) async {}

  @override
  Future<void> setMixWithOthers(bool mixWithOthers) async {}

  @override
  Future<void> seekTo(int playerId, Duration position) async {
    seeks.add(position);
    _position = position;
  }

  @override
  Future<Duration> getPosition(int playerId) async => _position;

  @override
  Widget buildViewWithOptions(VideoViewOptions options) =>
      const ColoredBox(color: Colors.black);
}

/// What the share sheet was handed, read while the file still exists.
class SharedFile {
  final String name;
  final Uint8List bytes;

  SharedFile(this.name, this.bytes);
}

void main() {
  late FakeVideoPlatform player;
  late Directory downloads;
  late List<SharedFile> shared;

  setUp(() {
    SharedPreferences.setMockInitialValues({});
    player = FakeVideoPlatform();
    VideoPlayerPlatform.instance = player;
    downloads = Directory.systemTemp.createTempSync('helios-download-');
    shared = [];
  });

  tearDown(() => downloads.deleteSync(recursive: true));

  Widget app(FakeFilesDaemon daemon, Widget home) => filesApp(
    daemon,
    home: home,
    overrides: [
      downloadDirectoryProvider.overrideWithValue(() async => downloads),
      shareFileProvider.overrideWithValue(
        (file, name) async =>
            shared.add(SharedFile(name, await file.readAsBytes())),
      ),
    ],
  );

  /// Taps [target] and lets the download finish. A download writes to disk,
  /// which the test clock does not drive, so real time is let pass between
  /// frames until the share sheet has the file.
  Future<void> tapAndDownload(WidgetTester tester, Finder target) async {
    await tester.tap(target);
    for (var i = 0; i < 100 && shared.isEmpty; i++) {
      await tester.runAsync(
        () => Future<void>.delayed(const Duration(milliseconds: 5)),
      );
      await tester.pump();
    }
    await tester.pump(const Duration(milliseconds: 500));
  }

  final clip = Uint8List.fromList(List.generate(4096, (i) => i % 256));

  group('media', () {
    testWidgets('a video streams with the bearer header, and never reads '
        'the whole file', (tester) async {
      final daemon = FakeFilesDaemon(binaries: {'/repo/clip.mp4': clip});
      await tester.pumpWidget(
        app(
          daemon,
          const FileViewerScreen(hostId: fakeHost, path: '/repo/clip.mp4'),
        ),
      );
      await tester.pump();
      await tester.pump();

      expect(find.byType(VideoPlayer), findsOneWidget);
      final source = player.opened.single;
      final uri = Uri.parse(source.uri!);
      expect(uri.path, '/api/file/raw');
      expect(uri.queryParameters['path'], '/repo/clip.mp4');
      expect(uri.queryParameters['stream'], '1');
      expect(source.httpHeaders['Authorization'], startsWith('Bearer '));
      expect(daemon.reads, isEmpty);
      expect(find.text('0:00 / 0:10'), findsOneWidget);
    });

    testWidgets('the scrubber seeks, and play turns into pause', (
      tester,
    ) async {
      final daemon = FakeFilesDaemon(binaries: {'/repo/clip.webm': clip});
      await tester.pumpWidget(
        app(
          daemon,
          const FileViewerScreen(hostId: fakeHost, path: '/repo/clip.webm'),
        ),
      );
      await tester.pump();
      await tester.pump();

      await tester.tap(find.byType(VideoProgressIndicator));
      await tester.pump();
      expect(player.seeks, isNotEmpty);
      expect(player.seeks.last.inSeconds, inInclusiveRange(4, 6));

      await tester.tap(find.byTooltip('Play'));
      await tester.pump();
      expect(find.byTooltip('Pause'), findsOneWidget);
      await tester.tap(find.byTooltip('Pause'));
      await tester.pump();
    });

    testWidgets('a sound plays with no picture', (tester) async {
      final daemon = FakeFilesDaemon(binaries: {'/repo/song.mp3': clip});
      await tester.pumpWidget(
        app(
          daemon,
          const FileViewerScreen(hostId: fakeHost, path: '/repo/song.mp3'),
        ),
      );
      await tester.pump();
      await tester.pump();
      expect(find.byIcon(Icons.audiotrack), findsOneWidget);
      expect(find.byType(VideoPlayer), findsNothing);
      expect(find.byType(VideoProgressIndicator), findsOneWidget);
    });

    testWidgets('a file the player cannot open offers Retry and Download', (
      tester,
    ) async {
      player.fail = true;
      final daemon = FakeFilesDaemon(binaries: {'/repo/odd.mkv': clip});
      await tester.pumpWidget(
        app(
          daemon,
          const FileViewerScreen(hostId: fakeHost, path: '/repo/odd.mkv'),
        ),
      );
      await tester.pump();
      await tester.pump();
      expect(find.text('This file cannot be played here.'), findsOneWidget);
      expect(find.text('Retry'), findsOneWidget);

      await tapAndDownload(tester, find.text('Download'));
      expect(shared.single.name, 'odd.mkv');
      expect(shared.single.bytes, clip);
    });
  });

  group('download', () {
    testWidgets('the viewer menu downloads the bytes and shares them', (
      tester,
    ) async {
      final daemon = FakeFilesDaemon(binaries: {'/repo/data.bin': clip});
      await tester.pumpWidget(
        app(
          daemon,
          const FileViewerScreen(hostId: fakeHost, path: '/repo/data.bin'),
        ),
      );
      await tester.pumpAndSettle();

      await tester.tap(find.byTooltip('More'));
      await tester.pumpAndSettle();
      await tapAndDownload(tester, find.text('Download').last);

      expect(shared.single.name, 'data.bin');
      expect(shared.single.bytes, clip);
      final asked = daemon.requests.where(
        (r) => r.url.queryParameters['download'] == '1',
      );
      expect(asked.single.url.queryParameters['path'], '/repo/data.bin');
      expect(find.byType(AlertDialog), findsNothing);
    });

    testWidgets('a long press on a file in the folder downloads it', (
      tester,
    ) async {
      final daemon = FakeFilesDaemon(
        files: {'/repo/': '', '/repo/notes.txt': 'hello'},
      );
      await tester.pumpWidget(
        app(
          daemon,
          const FileBrowserScreen(hostId: fakeHost, rootPath: '/repo'),
        ),
      );
      await tester.pumpAndSettle();

      await tester.longPress(find.text('notes.txt'));
      await tester.pumpAndSettle();
      await tapAndDownload(tester, find.text('Download'));

      expect(shared.single.name, 'notes.txt');
      expect(String.fromCharCodes(shared.single.bytes), 'hello');
    });

    testWidgets('a failed download says why and shares nothing', (
      tester,
    ) async {
      final daemon = FakeFilesDaemon(binaries: {'/repo/clip.mp4': clip});
      await tester.pumpWidget(
        app(
          daemon,
          const FileViewerScreen(hostId: fakeHost, path: '/repo/clip.mp4'),
        ),
      );
      await tester.pump();
      await tester.pump();
      daemon.binaries.remove('/repo/clip.mp4');

      await tester.tap(find.byTooltip('More'));
      await tester.pumpAndSettle();
      await tapAndDownload(tester, find.text('Download').last);

      expect(shared, isEmpty);
      expect(find.textContaining('Download failed'), findsOneWidget);
      expect(downloads.listSync(), isEmpty);
    });
  });
}
