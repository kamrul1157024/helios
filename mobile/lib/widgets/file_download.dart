import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart' as rp;
import 'package:path_provider/path_provider.dart';
import 'package:share_plus/share_plus.dart';

import '../providers/daemon_providers.dart';
import '../services/daemon_api_service.dart';

/// Hands a downloaded file to the platform: the share sheet, from which it can
/// be saved to Files, Photos or Drive, or sent to another app (spec 67, 3.2).
typedef ShareFile = Future<void> Function(File file, String name);

/// Overridden in tests, which have no share sheet.
final shareFileProvider = rp.Provider<ShareFile>(
  (ref) => (file, name) async {
    await SharePlus.instance.share(
      ShareParams(files: [XFile(file.path)], fileNameOverrides: [name]),
    );
  },
);

/// Where a download lands before it is shared. Overridden in tests, which
/// have no platform directories.
final downloadDirectoryProvider = rp.Provider<Future<Directory> Function()>(
  (ref) => getTemporaryDirectory,
);

/// Downloads [path] from [hostId] with a progress dialog, then shares it.
///
/// The bytes stream straight to a file, so a video larger than the phone's
/// memory downloads like any other. Cancel stops the transfer and deletes the
/// part already written.
Future<void> downloadAndShare(
  BuildContext context,
  rp.WidgetRef ref,
  String hostId,
  String path,
) async {
  final svc = ref.read(serviceProvider(hostId));
  final messenger = ScaffoldMessenger.of(context);
  if (svc == null) {
    messenger.showSnackBar(const SnackBar(content: Text('Host not connected')));
    return;
  }
  final share = ref.read(shareFileProvider);
  final name = path.substring(path.lastIndexOf('/') + 1);
  final dir = await ref.read(downloadDirectoryProvider)();
  final file = File('${dir.path}/$name');
  final progress = ValueNotifier<double?>(null);
  var cancelled = false;
  if (!context.mounted) return;
  final navigator = Navigator.of(context, rootNavigator: true);
  showDialog<void>(
    context: context,
    barrierDismissible: false,
    builder: (_) => _DownloadDialog(
      name: name,
      progress: progress,
      onCancel: () => cancelled = true,
    ),
  );
  try {
    await svc.downloadFile(
      path,
      file,
      onProgress: (received, total) =>
          progress.value = total > 0 ? received / total : null,
      cancelled: () => cancelled,
    );
    navigator.pop();
    await share(file, name);
  } on DownloadCancelled {
    navigator.pop();
  } catch (e) {
    navigator.pop();
    final message = e is FileError ? e.message : '$e';
    messenger.showSnackBar(
      SnackBar(content: Text('Download failed: $message')),
    );
  } finally {
    progress.dispose();
  }
}

class _DownloadDialog extends StatelessWidget {
  final String name;
  final ValueNotifier<double?> progress;
  final VoidCallback onCancel;

  const _DownloadDialog({
    required this.name,
    required this.progress,
    required this.onCancel,
  });

  @override
  Widget build(BuildContext context) {
    return AlertDialog(
      title: Text('Downloading $name', overflow: TextOverflow.ellipsis),
      content: ValueListenableBuilder<double?>(
        valueListenable: progress,
        builder: (context, value, _) => Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            LinearProgressIndicator(value: value),
            const SizedBox(height: 8),
            Text(value == null ? '' : '${(value * 100).floor()}%'),
          ],
        ),
      ),
      actions: [TextButton(onPressed: onCancel, child: const Text('Cancel'))],
    );
  }
}
