import 'dart:io';
import 'dart:ui' as ui;

import 'package:flutter/material.dart';
import 'package:flutter/rendering.dart';
import 'package:flutter/services.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';

import 'package:goproxy_app/core/api_client.dart';
import 'package:goproxy_app/core/models.dart';
import 'package:goproxy_app/core/providers.dart';
import 'package:goproxy_app/core/sidecar_manager.dart';
import 'package:goproxy_app/features/dashboard/dashboard_tab.dart';
import 'package:goproxy_app/features/settings/settings_tab.dart';

/// Loads the real DejaVu Sans font so text renders readably (the default Ahem
/// test font draws every glyph as an opaque block). Mirrors AGENTS.md §7.
Future<void> _loadRealFont() async {
  final bytes = File('/usr/share/fonts/TTF/DejaVuSans.ttf').readAsBytesSync();
  final loader = FontLoader('Roboto')
    ..addFont(Future.value(ByteData.view(bytes.buffer)));
  await loader.load();
}

/// Captures the widget subtree under [boundaryKey] to
/// `$screenshotDir/<name>.png` inside `tester.runAsync`.
Future<void> _shot(
    WidgetTester tester, GlobalKey boundaryKey, String name) async {
  final screenshotDir = Platform.environment['OPENCODE_SCREENSHOT_DIR'] ??
      '/tmp/opencode-screenshots/go-proxy-10sjhwc/';
  await tester.runAsync(() async {
    final boundary =
        boundaryKey.currentContext!.findRenderObject() as RenderRepaintBoundary;
    final image = await boundary.toImage(pixelRatio: 1.5);
    final bytes = await image.toByteData(format: ui.ImageByteFormat.png);
    image.dispose();
    final file = File('$screenshotDir/$name.png');
    await file.parent.create(recursive: true);
    await file.writeAsBytes(bytes!.buffer.asUint8List(), flush: true);
  });
}

/// Fixed [AppStateNotifier] that never touches the network.
class _FixedStateNotifier extends AppStateNotifier {
  _FixedStateNotifier(this.settings, this.accounts, {this.requests = const []});

  final AppSettings settings;
  final List<AccountView> accounts;
  final List<RequestRecord> requests;

  @override
  Future<AppState> build() async {
    final now = DateTime.now();
    return AppState(
      version: 'dev',
      time: now,
      settings: settings,
      routing: const RoutingState(
        rules: [], order: [], preferred: '', paused: false, threshold: 0.98),
      accounts: accounts,
      requests: requests,
      models: const ['deepseek-v4-flash', 'kimi-k3'],
    );
  }

  @override
  Future<void> retry() async {}
}

/// No-op [AdminApiClient] stub (state is fully fixed; nothing is fetched).
class _NoopApi implements AdminApiClient {
  @override
  Future<AppState> getState({bool showKeys = false}) async =>
      throw UnimplementedError('not used');

  @override
  dynamic noSuchMethod(Invocation invocation) =>
      throw UnimplementedError('${invocation.memberName} not stubbed');
}

AccountView _acct(String id, String name) {
  final epoch = DateTime.fromMillisecondsSinceEpoch(0);
  return AccountView(
    id: id,
    name: name,
    keyMasked: 'sk_…abcd',
    enabled: true,
    provider: ProviderKind.opencode,
    state: 'ok',
    quota: AccountQuota(
      rolling: QuotaWindow(status: 'ok', percent: 0, resetsAt: epoch),
      weekly: QuotaWindow(status: 'ok', percent: 0, resetsAt: epoch),
      monthly: QuotaWindow(status: 'ok', percent: 0, resetsAt: epoch),
    ),
    cooldownUntil: epoch,
    cooldownLimit: '',
    invalid: false,
  );
}

RequestRecord _rec({
  required String model,
  bool mirrored = false,
  bool captured = false,
  bool cacheHit = false,
  String replayId = '',
  String id = '',
}) {
  return RequestRecord(
    time: DateTime.fromMillisecondsSinceEpoch(0),
    model: model,
    accountId: 'a1',
    status: 200,
    latencyMs: 100,
    mirrored: mirrored,
    captured: captured,
    cacheHit: cacheHit,
    replayId: replayId,
    id: id,
  );
}

void main() {
  testWidgets('captures the Request capture & mirroring section (m2_settings.png)',
      (tester) async {
    await _loadRealFont();

    // Tall surface so the whole section is on screen after scrolling.
    tester.view.physicalSize = const Size(1200, 2400);
    tester.view.devicePixelRatio = 1.0;
    addTearDown(tester.view.reset);

    final container = ProviderContainer(overrides: [
      stateProvider.overrideWith(() => _FixedStateNotifier(
          const AppSettings(
            proxyPort: 4880,
            adminPort: 4881,
            switchThreshold: 0.98,
            pollIntervalSec: 60,
            autostart: false,
            captureBodies: true,
            replayMaxBodiesMB: 128,
            mirrorEnabled: true,
            mirrorAccountId: 'a1',
            mirrorModelOverride: 'deepseek-v4-flash',
            mirrorEndpoint: '',
          ),
          [_acct('a1', 'Work'), _acct('a2', 'Backup')])),
      sidecarProvider.overrideWith((ref) => SidecarManager()),
      adminClientProvider.overrideWith((ref) => _NoopApi()),
    ]);
    addTearDown(container.dispose);

    final boundaryKey = GlobalKey();
    await tester.pumpWidget(RepaintBoundary(
      key: boundaryKey,
      child: UncontrolledProviderScope(
        container: container,
        child: const MaterialApp(home: Scaffold(body: SettingsTab())),
      ),
    ));
    await tester.pumpAndSettle();

    // Scroll until the last field of the section is visible so the whole
    // section (header through Mirror endpoint) is on screen.
    await tester.scrollUntilVisible(find.text('Mirror endpoint'), 300,
        scrollable: find.byType(Scrollable).first);
    await tester.pumpAndSettle();

    // Sanity: all six fields of the section are present, and the toggles show
    // the requested fixed values (capture ON, mirror ON, 128 MB, override set).
    expect(find.text('Request capture & mirroring'), findsOneWidget);
    expect(find.text('Capture request bodies'), findsOneWidget);
    expect(find.text('Max bodies (MB)'), findsOneWidget);
    expect(find.text('Mirror requests'), findsOneWidget);
    expect(find.text('Mirror account'), findsOneWidget);
    expect(find.text('Mirror model override'), findsOneWidget);
    expect(find.text('Mirror endpoint'), findsOneWidget);
    final capture = tester.widget<SwitchListTile>(
        find.widgetWithText(SwitchListTile, 'Capture request bodies'));
    expect(capture.value, isTrue);
    final mirror = tester.widget<SwitchListTile>(
        find.widgetWithText(SwitchListTile, 'Mirror requests'));
    expect(mirror.value, isTrue);

    await _shot(tester, boundaryKey, 'm2_settings');
  });

  testWidgets('captures the request log rows with badges (m2_dashboard.png)',
      (tester) async {
    await _loadRealFont();

    tester.view.physicalSize = const Size(1200, 2400);
    tester.view.devicePixelRatio = 1.0;
    addTearDown(tester.view.reset);

    final requests = [
      // Mirrored + captured: mirror badge and a Replay button.
      _rec(model: 'deepseek-v4-flash', mirrored: true, captured: true, id: 'req-1'),
      // Captured only: Replay button, no mirror badge.
      _rec(model: 'grok-4.5', captured: true, id: 'req-2'),
      // Cache hit: cache badge.
      _rec(model: 'glm-5.2', cacheHit: true),
      // Replay of an earlier request: replay badge, no Replay button.
      _rec(model: 'kimi-k3', replayId: 'orig-9'),
      // Plain row: no badges, no button.
      _rec(model: 'mimo-v2.5'),
    ];

    final container = ProviderContainer(overrides: [
      stateProvider.overrideWith(
          () => _FixedStateNotifier(
              const AppSettings(
                proxyPort: 4880,
                adminPort: 4881,
                switchThreshold: 0.98,
                pollIntervalSec: 60,
                autostart: false,
              ),
              const [],
              requests: requests)),
      adminClientProvider.overrideWith((ref) => _NoopApi()),
    ]);
    addTearDown(container.dispose);

    final boundaryKey = GlobalKey();
    await tester.pumpWidget(RepaintBoundary(
      key: boundaryKey,
      child: UncontrolledProviderScope(
        container: container,
        child: MaterialApp(
          home: Scaffold(
              body: DashboardTab(onOpenSettings: () {})),
        ),
      ),
    ));
    await tester.pumpAndSettle();

    // Open the request log dialog via the live line (newest request).
    await tester.tap(find.textContaining('deepseek-v4-flash'));
    await tester.pumpAndSettle();

    // Sanity: dialog is open and all badge rows are present.
    expect(find.text('Request log'), findsOneWidget);
    expect(find.text('mirror'), findsOneWidget);
    expect(find.text('replay'), findsOneWidget);
    expect(find.text('cache'), findsOneWidget);
    expect(find.text('Replay'), findsNWidgets(2));

    await _shot(tester, boundaryKey, 'm2_dashboard');
  });

  testWidgets('captures the Webhook alerts section (m5_webhook.png)',
      (tester) async {
    await _loadRealFont();

    tester.view.physicalSize = const Size(1200, 2400);
    tester.view.devicePixelRatio = 1.0;
    addTearDown(tester.view.reset);

    final container = ProviderContainer(overrides: [
      stateProvider.overrideWith(() => _FixedStateNotifier(
          const AppSettings(
            proxyPort: 4880,
            adminPort: 4881,
            switchThreshold: 0.98,
            pollIntervalSec: 60,
            autostart: false,
            webhookURL: 'https://hooks.example.com/goproxy',
            webhookSecretSet: true,
            webhookEvents: ['all.limited', 'account.state', 'quota.updated'],
          ),
          const [])),
      sidecarProvider.overrideWith((ref) => SidecarManager()),
      adminClientProvider.overrideWith((ref) => _NoopApi()),
    ]);
    addTearDown(container.dispose);

    final boundaryKey = GlobalKey();
    await tester.pumpWidget(RepaintBoundary(
      key: boundaryKey,
      child: UncontrolledProviderScope(
        container: container,
        child: const MaterialApp(home: Scaffold(body: SettingsTab())),
      ),
    ));
    await tester.pumpAndSettle();

    // Scroll until the last chip of the section is visible so the whole
    // section (header through the event chips) is on screen.
    await tester.scrollUntilVisible(find.text('Config changed'), 300,
        scrollable: find.byType(Scrollable).first);
    await tester.pumpAndSettle();

    // Sanity: URL, secret placeholder and the four event chips are present.
    expect(find.text('Webhook alerts'), findsOneWidget);
    expect(find.text('Webhook URL'), findsOneWidget);
    final urlField = tester
        .widget<TextField>(find.widgetWithText(TextField, 'Webhook URL'));
    expect(urlField.controller!.text, 'https://hooks.example.com/goproxy');
    final secretField = tester
        .widget<TextField>(find.widgetWithText(TextField, 'Secret'));
    expect(secretField.decoration?.hintText, '•••••••• (set)');
    expect(find.text('All accounts limited'), findsOneWidget);
    expect(find.text('Account state (limited/invalid)'), findsOneWidget);
    expect(find.text('Quota updated (state change)'), findsOneWidget);
    expect(find.text('Config changed'), findsOneWidget);

    await _shot(tester, boundaryKey, 'm5_webhook');
  });
}
