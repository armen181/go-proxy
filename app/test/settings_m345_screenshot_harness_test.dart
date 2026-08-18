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
import 'package:goproxy_app/features/settings/settings_tab.dart';

/// Loads the real DejaVu Sans + DejaVu Sans Mono fonts so text renders
/// readably (the default Ahem test font draws every glyph as an opaque block).
/// Monospace is registered under the family name `monospace` so
/// `fontFamily: 'monospace'` text in the Settings tab renders too.
/// Mirrors AGENTS.md §7.
Future<void> _loadRealFont() async {
  final bytes = File('/usr/share/fonts/TTF/DejaVuSans.ttf').readAsBytesSync();
  final loader = FontLoader('Roboto')
    ..addFont(Future.value(ByteData.view(bytes.buffer)));
  await loader.load();

  final monoBytes = File('/usr/share/fonts/truetype/dejavu/DejaVuSansMono.ttf')
      .existsSync()
      ? File('/usr/share/fonts/truetype/dejavu/DejaVuSansMono.ttf')
          .readAsBytesSync()
      : File('/usr/share/fonts/TTF/DejaVuSansMono.ttf').readAsBytesSync();
  final monoLoader = FontLoader('monospace')
    ..addFont(Future.value(ByteData.view(monoBytes.buffer)));
  await monoLoader.load();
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

void main() {
  testWidgets('captures Settings M3/M4/M5 sections (settings_m345.png)',
      (tester) async {
    await _loadRealFont();

    // Tall surface so Observability (M3), Redaction (M4) and Webhook alerts
    // (M5) all fit on screen after scrolling to the bottom of the list.
    tester.view.physicalSize = const Size(1200, 4000);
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
            redactEnabled: true,
            redactReplacement: '[REDACTED]',
            redactPatterns: ['sk-[A-Za-z0-9]{20,}'],
            webhookURL: 'https://example.com/hook',
            webhookSecretSet: true,
            webhookEvents: ['all.limited', 'account.state'],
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

    // Scroll to the bottom so Observability (the last section) is visible;
    // with the 4000px surface Webhook alerts and Redaction remain on screen.
    await tester.scrollUntilVisible(
        find.text('Prometheus scrape config:'), 300,
        scrollable: find.byType(Scrollable).first);
    await tester.pumpAndSettle();

    // Sanity: M3 metrics endpoint, M4 redaction and M5 webhook sections.
    expect(find.text('Observability'), findsOneWidget);
    expect(find.text('Metrics endpoint'), findsOneWidget);
    expect(find.text('Prometheus scrape config:'), findsOneWidget);
    expect(find.textContaining('127.0.0.1:4881/api/metrics'), findsOneWidget);
    expect(find.text('Redaction'), findsOneWidget);
    expect(find.text('Redact captured data'), findsOneWidget);
    final redact = tester.widget<SwitchListTile>(
        find.widgetWithText(SwitchListTile, 'Redact captured data'));
    expect(redact.value, isTrue);
    expect(find.text('Webhook alerts'), findsOneWidget);
    final urlField = tester
        .widget<TextField>(find.widgetWithText(TextField, 'Webhook URL'));
    expect(urlField.controller!.text, 'https://example.com/hook');
    final secretField = tester
        .widget<TextField>(find.widgetWithText(TextField, 'Secret'));
    expect(secretField.decoration?.hintText, '•••••••• (set)');
    expect(find.text('All accounts limited'), findsOneWidget);
    expect(find.text('Account state (limited/invalid)'), findsOneWidget);

    await _shot(tester, boundaryKey, 'settings_m345');
  });
}
