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
import 'package:goproxy_app/features/models/models_tab.dart';
import 'package:goproxy_app/features/settings/settings_tab.dart';

/// Visual-validation harness for the R6.5 vision bridge surface: captures the
/// Settings "Vision bridge" section and the Models tab badge to
/// $OPENCODE_SCREENSHOT_DIR. Mirrors the harness pattern in
/// settings_cache_shot_test.dart (AGENTS.md §7).

/// Loads the real DejaVu Sans + DejaVu Sans Mono fonts so text renders
/// readably (the default Ahem test font draws every glyph as an opaque block).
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

/// Fixed [AppStateNotifier] seeding the vision bridge enabled + one
/// vision-capable model.
class _VisionStateNotifier extends AppStateNotifier {
  @override
  Future<AppState> build() async => _fixedState();

  @override
  Future<void> retry() async {}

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
        visionBridge: {
          'enabled': true,
          'engine': 'gpt-5.6-luna',
          'effort': 'low',
          'local': {
            'baseUrl': 'http://127.0.0.1:11434/v1',
            'model': 'qwen2.5vl:3b',
          },
        },
      ),
      routing: const RoutingState(
        rules: [], order: [], preferred: '', paused: false, threshold: 0.98),
      accounts: const [],
      requests: const [],
      models: const ['gpt-5.6-luna', 'deepseek-v4-flash'],
      visionModels: const {'gpt56luna': true},
      visionBridge: const VisionBridgeSettings(
        enabled: true,
        engine: 'gpt-5.6-luna',
        effort: 'low',
      ),
    );
  }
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

ProviderContainer _container() {
  final container = ProviderContainer(overrides: [
    stateProvider.overrideWith(_VisionStateNotifier.new),
    sidecarProvider.overrideWith((ref) => SidecarManager()),
    adminClientProvider.overrideWith((ref) => _NoopApi()),
  ]);
  addTearDown(container.dispose);
  return container;
}

void main() {
  testWidgets('captures the Vision bridge settings section (vision_settings.png)',
      (tester) async {
    await _loadRealFont();
    tester.view.physicalSize = const Size(1200, 3000);
    tester.view.devicePixelRatio = 1.0;
    addTearDown(tester.view.reset);

    final boundaryKey = GlobalKey();
    await tester.pumpWidget(RepaintBoundary(
      key: boundaryKey,
      child: UncontrolledProviderScope(
        container: _container(),
        child: const MaterialApp(home: Scaffold(body: SettingsTab())),
      ),
    ));
    await tester.pumpAndSettle();

    await tester.scrollUntilVisible(
        find.text('Local model'), 300,
        scrollable: find.byType(Scrollable).first);
    await tester.pumpAndSettle();

    // Sanity: the whole Vision bridge section is present and reflects state.
    expect(find.text('Vision bridge'), findsOneWidget);
    expect(find.text('Read images for text-only models'), findsOneWidget);
    final toggle = tester.widget<SwitchListTile>(
        find.widgetWithText(SwitchListTile, 'Read images for text-only models'));
    expect(toggle.value, isTrue);
    final engineField = tester
        .widget<TextField>(find.widgetWithText(TextField, 'Engine'));
    expect(engineField.controller!.text, 'gpt-5.6-luna');

    await _shot(tester, boundaryKey, 'vision_settings');
  });

  testWidgets('captures the Models tab vision bridge badge (vision_models.png)',
      (tester) async {
    await _loadRealFont();
    tester.view.physicalSize = const Size(1400, 900);
    tester.view.devicePixelRatio = 1.0;
    addTearDown(tester.view.reset);

    final boundaryKey = GlobalKey();
    await tester.pumpWidget(RepaintBoundary(
      key: boundaryKey,
      child: UncontrolledProviderScope(
        container: _container(),
        child: const MaterialApp(home: Scaffold(body: ModelsTab())),
      ),
    ));
    await tester.pumpAndSettle();
    await tester.tap(find.text('OpenCode Go'));
    await tester.pumpAndSettle();

    // Sanity: the badge is on the text-only deepseek row.
    expect(find.text('vision bridge'), findsWidgets);

    await _shot(tester, boundaryKey, 'vision_models');
  });
}
