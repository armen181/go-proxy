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

/// Fixed [AppStateNotifier] that never touches the network.
class _FixedStateNotifier extends AppStateNotifier {
  _FixedStateNotifier();

  @override
  Future<AppState> build() async => _fixedState();

  @override
  Future<void> retry() async {}
}

AppState _fixedState() {
  final now = DateTime.now();
  return AppState(
    version: 'dev',
    time: now,
    settings: const AppSettings(
      proxyPort: 4880,
      adminPort: 4881,
      switchThreshold: 0.98,
      pollIntervalSec: 60,
      autostart: false,
      responseCache: true,
      responseCacheMaxMB: 128,
    ),
    routing: const RoutingState(
      rules: [], order: [], preferred: '', paused: false, threshold: 0.98),
    accounts: const [],
    requests: const [],
    models: const ['kimi-k3'],
  );
}

/// No-op [AdminApiClient] stub (state is fully fixed; nothing is fetched).
class _NoopApi implements AdminApiClient {
  @override
  Future<AppState> getState({bool showKeys = false}) async => _fixedState();

  @override
  dynamic noSuchMethod(Invocation invocation) =>
      throw UnimplementedError('${invocation.memberName} not stubbed');
}

Widget _wrap() {
  final container = ProviderContainer(overrides: [
    stateProvider.overrideWith(_FixedStateNotifier.new),
    sidecarProvider.overrideWith((ref) => SidecarManager()),
    adminClientProvider.overrideWith((ref) => _NoopApi()),
  ]);
  addTearDown(container.dispose);
  return UncontrolledProviderScope(
    container: container,
    child: const MaterialApp(home: Scaffold(body: SettingsTab())),
  );
}

/// Loads the real DejaVu Sans font so text renders readably (the default Ahem
/// test font draws every glyph as an opaque block).
Future<void> _loadRealFont() async {
  final bytes = File('/usr/share/fonts/TTF/DejaVuSans.ttf').readAsBytesSync();
  final loader = FontLoader('Roboto')
    ..addFont(Future.value(ByteData.view(bytes.buffer)));
  await loader.load();
}

/// Captures the widget subtree under the given [boundary] to
/// `$screenshotDir/settings_cache.png` (mirrors the harness pattern described
/// in AGENTS.md §7).
Future<void> _shot(WidgetTester tester, GlobalKey boundaryKey) async {
  final screenshotDir = Platform.environment['OPENCODE_SCREENSHOT_DIR'] ??
      '/tmp/opencode-screenshots/go-proxy-10sjhwc/';
  await tester.runAsync(() async {
    final boundary =
        boundaryKey.currentContext!.findRenderObject() as RenderRepaintBoundary;
    final image = await boundary.toImage(pixelRatio: 1.5);
    final bytes = await image.toByteData(format: ui.ImageByteFormat.png);
    image.dispose();
    final file = File('$screenshotDir/settings_cache.png');
    await file.parent.create(recursive: true);
    await file.writeAsBytes(bytes!.buffer.asUint8List(), flush: true);
  });
}

void main() {
  testWidgets('captures the Response cache section to settings_cache.png',
      (tester) async {
    await _loadRealFont();

    // Tall surface so the Response cache section is fully visible after the
    // ListView is scrolled to it.
    tester.view.physicalSize = const Size(1200, 2400);
    tester.view.devicePixelRatio = 1.0;
    addTearDown(tester.view.reset);

    final boundaryKey = GlobalKey();
    await tester.pumpWidget(RepaintBoundary(
      key: boundaryKey,
      child: _wrap(),
    ));
    await tester.pumpAndSettle();

    // Scroll the ListView until the Response cache section is on screen.
    await tester.scrollUntilVisible(find.text('Max cache size (MB)'), 300,
        scrollable: find.byType(Scrollable).first);
    await tester.pumpAndSettle();

    // Sanity: the section (toggle + size field) is present and the cache is ON.
    expect(find.text('Response cache'), findsOneWidget);
    expect(find.text('Cache responses locally'), findsOneWidget);
    expect(find.text('Max cache size (MB)'), findsOneWidget);
    final toggle = tester.widget<SwitchListTile>(
        find.widgetWithText(SwitchListTile, 'Cache responses locally'));
    expect(toggle.value, isTrue);

    await _shot(tester, boundaryKey);
  });
}
