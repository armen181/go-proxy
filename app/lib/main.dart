import 'dart:async';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:window_manager/window_manager.dart';

import 'core/dev_screenshots.dart';
import 'core/instance_lock.dart';
import 'core/providers.dart';
import 'core/sidecar_manager.dart';
import 'features/accounts/accounts_tab.dart';
import 'features/dashboard/dashboard_tab.dart';
import 'features/routing/routing_tab.dart';
import 'features/settings/settings_tab.dart';
import 'tray/tray_controller.dart';

Future<void> main() async {
  WidgetsFlutterBinding.ensureInitialized();
  await windowManager.ensureInitialized();

  // Single-instance lock: if another live instance holds it, focus that
  // window and exit this instance cleanly (ARCHITECTURE.md §6.3).
  final sidecar = SidecarManager();
  final lock = InstanceLock(file: File('${sidecar.effectiveDataDir}/goproxy.lock'));
  if (!lock.acquire()) {
    debugPrint('GoProxy: another instance is running — focusing it and exiting.');
    try {
      await windowManager.show();
      await windowManager.focus();
    } catch (e) {
      debugPrint('GoProxy: could not focus existing window: $e');
    }
    // Short delay so the focus lands before we exit.
    await Future<void>.delayed(const Duration(milliseconds: 300));
    return;
  }

  final container = ProviderContainer();
  late final TrayController tray;
  tray = TrayController(
    container: container,
    onQuit: () => _quit(container, tray, lock),
  );
  await tray.init(visibleInitially: true);

  // Best-effort desktop notifications (silent on machines without a
  // notification daemon / DBus).
  await container.read(notificationServiceProvider).init();

  await windowManager.setTitle('GoProxy');
  await windowManager.setSize(const Size(900, 640));
  await windowManager.setMinimumSize(const Size(700, 480));

  runApp(
    UncontrolledProviderScope(container: container, child: const GoproxyApp()),
  );
}

/// Graceful quit: stop the sidecar core, tear down the tray, release the
/// single-instance lock, destroy the window.
Future<void> _quit(ProviderContainer container, TrayController tray, InstanceLock lock) async {
  try {
    await container.read(sidecarProvider).stop();
  } catch (_) {}
  try {
    await tray.dispose();
  } catch (_) {}
  lock.release();
  try {
    await windowManager.destroy();
  } catch (_) {}
  // Fallback if the platform doesn't quit on window destroy.
  Future<void>.delayed(const Duration(milliseconds: 300), () {
    // ignore: avoid_print
    print('GoProxy: bye');
  });
}

class GoproxyApp extends StatelessWidget {
  const GoproxyApp({super.key});

  @override
  Widget build(BuildContext context) {
    return MaterialApp(
      title: 'GoProxy',
      debugShowCheckedModeBanner: false,
      themeMode: ThemeMode.light,
      theme: ThemeData(
        useMaterial3: true,
        // Explicit light scheme so every surface stays light and all default
        // text (onSurface #191C20) keeps ≥4.5:1 contrast against it.
        brightness: Brightness.light,
        colorScheme: ColorScheme.fromSeed(
          seedColor: const Color(0xFF1565C0),
          brightness: Brightness.light,
        ),
        scaffoldBackgroundColor: const Color(0xFFF9F9FF),
      ),
      home: const _HomeShell(),
    );
  }
}

class _HomeShell extends ConsumerStatefulWidget {
  const _HomeShell();

  @override
  ConsumerState<_HomeShell> createState() => _HomeShellState();
}

class _HomeShellState extends ConsumerState<_HomeShell> {
  int _tab = 0;
  final GlobalKey _shotKey = GlobalKey();

  @override
  void initState() {
    super.initState();
    if (DevScreenshotter.enabled) {
      unawaited(_captureAllTabs());
    }
  }

  /// Dev-only: capture each tab to GOPROXY_SCREENSHOT_DIR (headless CI).
  Future<void> _captureAllTabs() async {
    // Give the sidecar + first snapshot time to land.
    await Future<void>.delayed(const Duration(seconds: 8));
    const tabs = ['app_dashboard', 'app_accounts', 'app_routing', 'app_settings'];
    for (var i = 0; i < tabs.length; i++) {
      if (!mounted) return;
      setState(() => _tab = i);
      await Future<void>.delayed(const Duration(milliseconds: 800));
      if (!mounted) return;
      await DevScreenshotter.capture(_shotKey, tabs[i]);
    }
  }

  @override
  Widget build(BuildContext context) {
    // RepaintBoundary wraps the *whole* Scaffold (not just the body) so dev
    // screenshots (and any transparent area) composite over the explicit light
    // scaffold background instead of rendering as black.
    return RepaintBoundary(
      key: _shotKey,
      child: Scaffold(
        body: Column(
          children: [
            _TabBar(selected: _tab, onSelect: (i) => setState(() => _tab = i)),
            const Divider(height: 1),
            Expanded(
              child: IndexedStack(
                index: _tab,
                children: [
                  DashboardTab(onOpenSettings: () => setState(() => _tab = 3)),
                  const AccountsTab(),
                  const RoutingTab(),
                  const SettingsTab(),
                ],
              ),
            ),
          ],
        ),
      ),
    );
  }
}

class _TabBar extends StatelessWidget {
  const _TabBar({required this.selected, required this.onSelect});

  final int selected;
  final ValueChanged<int> onSelect;

  static const _tabs = [
    ('Dashboard', Icons.speed_outlined),
    ('Accounts', Icons.people_outline),
    ('Routing', Icons.route_outlined),
    ('Settings', Icons.settings_outlined),
  ];

  @override
  Widget build(BuildContext context) {
    return Padding(
      padding: const EdgeInsets.fromLTRB(12, 8, 12, 0),
      child: Row(
        children: [
          for (var i = 0; i < _tabs.length; i++)
            Padding(
              padding: const EdgeInsets.only(right: 6),
              child: ChoiceChip(
                label: Row(
                  mainAxisSize: MainAxisSize.min,
                  children: [
                    Icon(_tabs[i].$2, size: 15),
                    const SizedBox(width: 4),
                    Text(_tabs[i].$1),
                  ],
                ),
                selected: selected == i,
                onSelected: (_) => onSelect(i),
                showCheckmark: false,
              ),
            ),
          const Spacer(),
          Icon(Icons.schedule, size: 16, color: Colors.blueGrey.shade700),
          const SizedBox(width: 4),
          Text('GoProxy', style: TextStyle(fontSize: 12, color: Colors.blueGrey.shade700)),
        ],
      ),
    );
  }
}
