import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart' as rp;
import 'package:video_player/video_player.dart';

import '../providers/daemon_providers.dart';
import '../services/media_relay.dart';

/// A video or a sound from the host, streamed rather than read (spec 67, 3.1).
///
/// The player sends its own Range requests with the bearer header attached,
/// so it starts before the file has arrived and seeks without fetching what it
/// skips. Audio uses the same player with no picture.
class MediaPlayerView extends rp.ConsumerStatefulWidget {
  final String hostId;
  final String path;
  final bool audio;

  /// Offered when the file cannot be played here.
  final VoidCallback onDownload;

  const MediaPlayerView({
    super.key,
    required this.hostId,
    required this.path,
    required this.audio,
    required this.onDownload,
  });

  @override
  rp.ConsumerState<MediaPlayerView> createState() => _MediaPlayerViewState();
}

class _MediaPlayerViewState extends rp.ConsumerState<MediaPlayerView> {
  VideoPlayerController? _controller;
  Object? _error;

  /// Where the current controller streams from, released with it.
  Uri? _source;

  @override
  void initState() {
    super.initState();
    _load();
  }

  /// A fresh token rides on a fresh controller, which is what a playback
  /// past the token's hour needs.
  Future<void> _retry() async {
    final previous = _controller;
    previous?.removeListener(_onTick);
    setState(() {
      _controller = null;
      _error = null;
    });
    await previous?.dispose();
    MediaRelay.instance.release(_source);
    await _load();
  }

  Future<void> _load() async {
    final svc = ref.read(serviceProvider(widget.hostId));
    if (svc == null) {
      _fail('Host not connected');
      return;
    }
    final source = await svc.mediaSource(widget.path);
    _source = source.uri;
    final controller = VideoPlayerController.networkUrl(
      source.uri,
      httpHeaders: source.headers,
    );
    try {
      await controller.initialize();
    } catch (e) {
      _fail(e);
      await controller.dispose();
      return;
    }
    if (!mounted) {
      await controller.dispose();
      return;
    }
    controller.addListener(_onTick);
    setState(() => _controller = controller);
  }

  void _fail(Object error) {
    if (mounted) setState(() => _error = error);
  }

  void _onTick() {
    final failed = _controller?.value.hasError ?? false;
    if (failed && _error == null) setState(() => _error = 'Playback stopped');
  }

  @override
  void dispose() {
    _controller?.removeListener(_onTick);
    _controller?.dispose();
    MediaRelay.instance.release(_source);
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final controller = _controller;
    if (_error != null) return _failed(context);
    if (controller == null) {
      return const Center(child: CircularProgressIndicator());
    }
    return Column(
      children: [
        Expanded(
          child: Center(
            child: widget.audio
                ? Icon(
                    Icons.audiotrack,
                    size: 96,
                    color: Theme.of(context).colorScheme.onSurfaceVariant,
                  )
                : AspectRatio(
                    aspectRatio: controller.value.aspectRatio,
                    child: VideoPlayer(controller),
                  ),
          ),
        ),
        _MediaControls(controller: controller),
      ],
    );
  }

  Widget _failed(BuildContext context) {
    final theme = Theme.of(context);
    return Center(
      child: Padding(
        padding: const EdgeInsets.all(32),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(
              Icons.videocam_off_outlined,
              size: 48,
              color: theme.colorScheme.error,
            ),
            const SizedBox(height: 16),
            const Text(
              'This file cannot be played here.',
              style: TextStyle(fontSize: 16, fontWeight: FontWeight.w600),
              textAlign: TextAlign.center,
            ),
            const SizedBox(height: 16),
            Wrap(
              spacing: 12,
              children: [
                OutlinedButton(onPressed: _retry, child: const Text('Retry')),
                FilledButton.icon(
                  onPressed: widget.onDownload,
                  icon: const Icon(Icons.download),
                  label: const Text('Download'),
                ),
              ],
            ),
          ],
        ),
      ),
    );
  }
}

/// Play, a scrubber that seeks, and the time.
class _MediaControls extends StatelessWidget {
  final VideoPlayerController controller;

  const _MediaControls({required this.controller});

  @override
  Widget build(BuildContext context) {
    return SafeArea(
      top: false,
      child: ValueListenableBuilder<VideoPlayerValue>(
        valueListenable: controller,
        builder: (context, value, _) => Padding(
          padding: const EdgeInsets.fromLTRB(4, 4, 16, 8),
          child: Row(
            children: [
              IconButton(
                icon: Icon(value.isPlaying ? Icons.pause : Icons.play_arrow),
                tooltip: value.isPlaying ? 'Pause' : 'Play',
                onPressed: value.isPlaying ? controller.pause : controller.play,
              ),
              Expanded(
                child: VideoProgressIndicator(
                  controller,
                  allowScrubbing: true,
                  padding: const EdgeInsets.symmetric(vertical: 12),
                ),
              ),
              const SizedBox(width: 12),
              Text(
                '${_clock(value.position)} / ${_clock(value.duration)}',
                style: const TextStyle(
                  fontSize: 12,
                  fontFeatures: [FontFeature.tabularFigures()],
                ),
              ),
            ],
          ),
        ),
      ),
    );
  }
}

String _clock(Duration d) {
  final minutes = d.inMinutes;
  final seconds = (d.inSeconds % 60).toString().padLeft(2, '0');
  return '$minutes:$seconds';
}
