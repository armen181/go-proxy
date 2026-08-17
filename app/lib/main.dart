import 'dart:async';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:window_manager/window_manager.dart';

import 'core/dev_screenshots.dart';
import 'core/instance_lock.dart';
import 'core/models.dart';
import 'core/providers.dart';
import 'core/sidecar_manager.dart';
import 'features/accounts/accounts_tab.dart';
import 'features/dashboard/dashboard_tab.dart';
import 'features/models/model_detail_dialog.dart';
import 'features/models/models_tab.dart';
import 'features/routing/routing_tab.dart';
import 'features/settings/settings_tab.dart';
import 'features/statistics/statistics_tab.dart';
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
    UncontrolledProviderScope(container: container, child: GoproxyApp()),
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
  GoproxyApp({super.key}) : _shotKey = GlobalKey();

  /// Dev-capture boundary. Wraps the whole [MaterialApp] (not just the home
  /// scaffold) so `DevScreenshotter.capture` can also snapshot overlay
  /// surfaces like dialogs.
  final GlobalKey _shotKey;

  @override
  Widget build(BuildContext context) {
    return RepaintBoundary(
      key: _shotKey,
      child: MaterialApp(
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
        home: _HomeShell(shotKey: _shotKey),
      ),
    );
  }
}

class _HomeShell extends ConsumerStatefulWidget {
  const _HomeShell({required this.shotKey});

  final GlobalKey shotKey;

  @override
  ConsumerState<_HomeShell> createState() => _HomeShellState();
}

class _HomeShellState extends ConsumerState<_HomeShell> {
  int _tab = 0;
  // Dev-only: provider view forced into ModelsTab for the screenshot harness
  // (null = env/GOPROXY default). Changing the key recreates the tab.
  String? _modelsView;
  Key? _modelsViewKey;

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
    const tabs = ['app_dashboard', 'app_accounts', 'app_routing', 'app_settings', 'app_models'];
    for (var i = 0; i < tabs.length; i++) {
      if (!mounted) return;
      setState(() => _tab = i);
      // Generous delay so the last tab (Models) reliably paints before the
      // capture; the Models table is the widest and renders last.
      await Future<void>.delayed(const Duration(milliseconds: 1200));
      if (!mounted) return;
      await DevScreenshotter.capture(widget.shotKey, tabs[i]);
    }
    // Dev-only: when requested, capture each Models provider view
    // (GOPROXY_MODELS_VIEW selects the default; this loop snapshots all three
    // with live data so the screenshots match what the app really shows).
    if (Platform.environment['GOPROXY_CAPTURE_MODELS_VIEWS'] == '1' && mounted) {
      setState(() => _tab = tabs.length - 1); // Models tab
      for (final v in ['best', 'opencode', 'commandcode']) {
        if (!mounted) return;
        await _setModelsView(v);
        await Future<void>.delayed(const Duration(milliseconds: 900));
        if (!mounted) return;
        await DevScreenshotter.capture(widget.shotKey, 'models_$v');
      }
    }
    // Dev-only: when requested, also capture the model detail dialog open on
    // the first catalog model (visual validation of the dialog).
    if (Platform.environment['GOPROXY_CAPTURE_MODEL_DIALOG'] == '1' && mounted) {
      setState(() => _tab = tabs.length - 1);
      await Future<void>.delayed(const Duration(milliseconds: 400));
      if (!mounted) return;
      await _captureModelDialog();
    }
  }

  /// Rebuilds the Models tab with a given provider view by re-keying it.
  Future<void> _setModelsView(String v) async {
    setState(() {
      _modelsView = v;
      _modelsViewKey = UniqueKey();
    });
  }

  /// Opens the model detail dialog for the first catalog model and captures
  /// it (dev-only; used by the screenshot harness). Prefers a model with
  /// multiple price tiers (e.g. deepseek-v4-flash Peak/Off-Peak) so the
  /// captured dialog demonstrates the tiers feature; falls back to the first
  /// catalog model.
  Future<void> _captureModelDialog() async {
    final state = ref.read(stateProvider).value;
    final models = state?.models ?? const <String>[];
    if (models.isEmpty || !mounted) return;
    String modelId = models.first;
    for (final id in models) {
      if ((state?.catalogFor(id)?.tiers.length ?? 0) > 1) {
        modelId = id;
        break;
      }
    }
    final protocol = state!.protocolFor(modelId);
    final price = state.priceFor(modelId);
    final proxyPort = state.settings.proxyPort;
    // Compute the routing label + serving account like the Models tab does.
    final names = {for (final a in state.accounts) a.id: a.name};
    final ruleByModel = <String, RouteRule>{
      for (final r in state.routing.rules)
        if (r.model != '*') r.model: r,
    };
    final hasWildcard = state.routing.rules.any((r) => r.model == '*');
    final pinned = ruleByModel[modelId];
    final String routingLabel;
    if (pinned != null && pinned.chain.isNotEmpty) {
      final accts = pinned.chain.map((id) => names[id] ?? id).join(', ');
      routingLabel = 'Pinned to: $accts';
    } else if (hasWildcard) {
      routingLabel = 'Global order (*)';
    } else {
      routingLabel = 'Global order';
    }
    String? serving;
    if (pinned != null && pinned.chain.isNotEmpty) {
      final acct = state.accountById(pinned.chain.first);
      if (acct != null) serving = acct.name.isEmpty ? acct.id : acct.name;
    } else if (state.routing.preferred.isNotEmpty) {
      final pref = state.accountById(state.routing.preferred);
      if (pref != null) serving = pref.name.isEmpty ? pref.id : pref.name;
    }
    if (!mounted) return;
    // Fire the dialog without awaiting: showDialog's future completes on
    // *dismissal*, so awaiting it here would skip the capture.
    final dialogFuture = ModelDetailDialog.show(
      context,
      modelId: modelId,
      protocol: protocol,
      proxyPort: proxyPort,
      price: price,
      routingLabel: routingLabel,
      servingAccount: serving,
      sdkPackage: state.sdkPackageFor(modelId),
      endpoint: state.catalogFor(modelId)?.endpoint ?? '',
      tiers: state.catalogFor(modelId)?.tiers ?? const [],
    );
    await Future<void>.delayed(const Duration(milliseconds: 400));
    if (!mounted) return;
    await DevScreenshotter.capture(widget.shotKey, 'app_model_detail');
    // Close the dialog and let the harness shut down cleanly.
    if (mounted) Navigator.of(context).pop();
    await dialogFuture;
  }

  @override
  Widget build(BuildContext context) {
    // The RepaintBoundary wraps the whole app (in GoproxyApp) so dev
    // screenshots composite over the explicit light scaffold background and
    // overlay surfaces (dialogs) are captured too.
    return Scaffold(
      body: Column(
        children: [
          _TabBar(selected: _tab, onSelect: (i) => setState(() => _tab = i)),
          const Divider(height: 1),
          Expanded(
            child: IndexedStack(
              index: _tab,
              children: [
                DashboardTab(onOpenSettings: () => setState(() => _tab = 4)),
                const StatisticsTab(),
                const AccountsTab(),
                const RoutingTab(),
                const SettingsTab(),
                // Dev screenshot capture re-keys ModelsTab to force a
                // provider view (see _captureAllTabs / _modelsViewKey).
                ModelsTab(key: _modelsViewKey, initialView: _modelsView),
              ],
            ),
          ),
        ],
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
    ('Statistics', Icons.insights_outlined),
    ('Accounts', Icons.people_outline),
    ('Routing', Icons.route_outlined),
    ('Settings', Icons.settings_outlined),
    ('Models', Icons.table_chart_outlined),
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
