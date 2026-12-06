import 'dart:async';
import 'dart:io';
import 'package:app_links/app_links.dart';
import 'package:flutter/material.dart';
// Both packages export `Provider`, `ChangeNotifierProvider` and `Consumer`, so
// every file that imports the two has to disambiguate.
import 'package:flutter_riverpod/flutter_riverpod.dart' as rp;
import 'package:provider/provider.dart';
import 'providers/cache_invalidator.dart';
import 'providers/daemon_providers.dart';
import 'providers/theme_provider.dart';
import 'services/host_manager.dart';
import 'services/notification_service.dart';
import 'services/pinned_tls.dart';
import 'screens/setup_screen.dart';
import 'screens/home_screen.dart';
import 'widgets/skeleton.dart';

void main() async {
  WidgetsFlutterBinding.ensureInitialized();
  HttpOverrides.global = PinnedHttpOverrides();
  await NotificationService.instance.init();

  // One instance, handed to both trees: `provider` for the widgets that already
  // watch it, Riverpod for the keyed reads that need `serviceFor`.
  final hostManager = HostManager();

  runApp(
    rp.ProviderScope(
      overrides: [hostManagerProvider.overrideWithValue(hostManager)],
      child: MultiProvider(
        providers: [
          ChangeNotifierProvider.value(value: hostManager),
          ChangeNotifierProvider(create: (_) => ThemeProvider()),
        ],
        child: const HeliosApp(),
      ),
    ),
  );
}

class HeliosApp extends rp.ConsumerWidget {
  const HeliosApp({super.key});

  @override
  Widget build(BuildContext context, rp.WidgetRef ref) {
    // Nothing reads its value; watching it is what keeps the cache subscribed
    // to the daemon's events for as long as the app is up.
    ref.watch(cacheInvalidatorProvider);
    final themeMode = context.watch<ThemeProvider>().mode;
    return MaterialApp(
      title: 'Helios',
      debugShowCheckedModeBanner: false,
      theme: ThemeData(
        colorSchemeSeed: Colors.blue,
        useMaterial3: true,
        brightness: Brightness.light,
      ),
      darkTheme: ThemeData(
        colorSchemeSeed: Colors.blue,
        useMaterial3: true,
        brightness: Brightness.dark,
      ),
      themeMode: themeMode,
      home: const AuthGate(),
    );
  }
}

class AuthGate extends StatefulWidget {
  const AuthGate({super.key});

  @override
  State<AuthGate> createState() => _AuthGateState();
}

class _AuthGateState extends State<AuthGate> {
  late AppLinks _appLinks;
  String? _deepLinkToken;
  String? _deepLinkServer;
  String? _deepLinkPin;
  StreamSubscription<Uri>? _linkSub;

  @override
  void initState() {
    super.initState();
    _appLinks = AppLinks();
    _checkAuth();
    _handleDeepLinks();
  }

  @override
  void dispose() {
    _linkSub?.cancel();
    super.dispose();
  }

  Future<void> _checkAuth() async {
    final hm = context.read<HostManager>();
    await hm.loadStoredHosts();
  }

  Future<void> _handleDeepLinks() async {
    // Handle link that launched the app
    final initialUri = await _appLinks.getInitialLink();
    if (initialUri != null) _processUri(initialUri);

    // Handle links while app is running
    _linkSub = _appLinks.uriLinkStream.listen(_processUri);
  }

  void _processUri(Uri uri) {
    if (uri.scheme == 'helios' && uri.host == 'pair') {
      final link = PairingLink.fromUri(uri);
      if (link != null) {
        setState(() {
          _deepLinkToken = link.token;
          _deepLinkServer = link.serverUrl;
          _deepLinkPin = link.pin;
        });
      }
    }
  }

  @override
  Widget build(BuildContext context) {
    return Consumer<HostManager>(
      builder: (context, hm, _) {
        if (hm.isLoading) {
          return Scaffold(
            body: Padding(
              padding: const EdgeInsets.all(16),
              child: Column(
                children: [
                  const SizedBox(height: 60),
                  for (int i = 0; i < 4; i++) ...[const SessionCardSkeleton()],
                ],
              ),
            ),
          );
        }
        if (hm.isAuthenticated) {
          return const HomeScreen();
        }
        if (hm.isPendingApproval) {
          return const _PendingApprovalScreen();
        }
        return SetupScreen(
          deepLinkToken: _deepLinkToken,
          deepLinkServer: _deepLinkServer,
          deepLinkPin: _deepLinkPin,
        );
      },
    );
  }
}

/// Shown when the app restores a device that is still pending approval.
class _PendingApprovalScreen extends StatelessWidget {
  const _PendingApprovalScreen();

  @override
  Widget build(BuildContext context) {
    final hm = context.watch<HostManager>();
    final deviceId = hm.pendingDeviceId ?? '';
    final shortId = deviceId.length > 8 ? deviceId.substring(0, 8) : deviceId;

    return Scaffold(
      body: Center(
        child: Padding(
          padding: const EdgeInsets.all(32),
          child: Card(
            child: Padding(
              padding: const EdgeInsets.all(24),
              child: Column(
                mainAxisSize: MainAxisSize.min,
                children: [
                  Text(
                    'helios',
                    style: Theme.of(context).textTheme.headlineSmall?.copyWith(
                      fontWeight: FontWeight.bold,
                    ),
                  ),
                  const SizedBox(height: 4),
                  Text(
                    'Waiting for approval...',
                    style: Theme.of(context).textTheme.bodySmall?.copyWith(
                      color: Theme.of(context).colorScheme.onSurfaceVariant,
                    ),
                  ),
                  const SizedBox(height: 24),
                  const CircularProgressIndicator(),
                  if (shortId.isNotEmpty) ...[
                    const SizedBox(height: 16),
                    Container(
                      padding: const EdgeInsets.all(10),
                      decoration: BoxDecoration(
                        color: Theme.of(
                          context,
                        ).colorScheme.surfaceContainerHighest,
                        borderRadius: BorderRadius.circular(8),
                      ),
                      child: Row(
                        mainAxisSize: MainAxisSize.min,
                        children: [
                          Icon(
                            Icons.key,
                            size: 16,
                            color: Theme.of(
                              context,
                            ).colorScheme.onSurfaceVariant,
                          ),
                          const SizedBox(width: 8),
                          Text(
                            'Device ID: $shortId...',
                            style: TextStyle(
                              fontFamily: 'monospace',
                              fontSize: 12,
                              color: Theme.of(
                                context,
                              ).colorScheme.onSurfaceVariant,
                            ),
                          ),
                        ],
                      ),
                    ),
                  ],
                  const SizedBox(height: 16),
                  Container(
                    padding: const EdgeInsets.all(12),
                    decoration: BoxDecoration(
                      color: Theme.of(context).colorScheme.primaryContainer,
                      borderRadius: BorderRadius.circular(8),
                    ),
                    child: Row(
                      children: [
                        Icon(
                          Icons.terminal,
                          color: Theme.of(
                            context,
                          ).colorScheme.onPrimaryContainer,
                          size: 20,
                        ),
                        const SizedBox(width: 8),
                        Expanded(
                          child: Text(
                            'Press "y" in the terminal to approve this device.',
                            style: TextStyle(
                              color: Theme.of(
                                context,
                              ).colorScheme.onPrimaryContainer,
                              fontSize: 13,
                            ),
                          ),
                        ),
                      ],
                    ),
                  ),
                  const SizedBox(height: 16),
                  TextButton(
                    onPressed: () {
                      // Cancel not applicable in multi-host — just wait
                    },
                    child: const Text('Cancel'),
                  ),
                ],
              ),
            ),
          ),
        ),
      ),
    );
  }
}
