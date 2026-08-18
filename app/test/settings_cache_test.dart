import 'package:flutter/material.dart';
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

AppState _fixedState({AppSettings? settings}) {
  final now = DateTime.now();
  return AppState(
    version: 'dev',
    time: now,
    settings: settings ??
        const AppSettings(
          proxyPort: 4880,
          adminPort: 4881,
          switchThreshold: 0.98,
          pollIntervalSec: 60,
          autostart: false,
          responseCache: false,
          responseCacheMaxMB: 64,
        ),
    routing: const RoutingState(
      rules: [], order: [], preferred: '', paused: false, threshold: 0.98),
    accounts: const [],
    requests: const [],
    models: const ['kimi-k3'],
  );
}

/// Records settings PUTs and returns them (mirrors the core's echo). The
/// getState stub reflects the last saved settings so the notifier's post-save
/// refresh does not revert the toggle (the real core does the same).
class _FakeApi implements AdminApiClient {
  AppSettings? lastSaved;

  @override
  Future<AppState> getState({bool showKeys = false}) async =>
      _fixedState(settings: lastSaved);

  @override
  Future<AppSettings> putSettings(AppSettings settings) async {
    lastSaved = settings;
    return settings;
  }

  @override
  dynamic noSuchMethod(Invocation invocation) =>
      throw UnimplementedError('${invocation.memberName} not stubbed');
}

Widget _wrap(_FakeApi api) {
  final container = ProviderContainer(overrides: [
    stateProvider.overrideWith(_FixedStateNotifier.new),
    sidecarProvider.overrideWith((ref) => SidecarManager()),
    adminClientProvider.overrideWith((ref) => api),
  ]);
  addTearDown(container.dispose);
  return UncontrolledProviderScope(
    container: container,
    child: MaterialApp(home: Scaffold(body: const SettingsTab())),
  );
}

/// Scrolls the Settings ListView until [finder] is visible.
Future<void> _scrollTo(WidgetTester tester, Finder finder) async {
  await tester.scrollUntilVisible(finder, 300,
      scrollable: find.byType(Scrollable).first);
  await tester.pumpAndSettle();
}

void main() {
  testWidgets('Response cache section renders toggle + size field',
      (tester) async {
    await tester.pumpWidget(_wrap(_FakeApi()));
    await tester.pumpAndSettle();

    await _scrollTo(tester, find.text('Response cache'));

    expect(find.text('Response cache'), findsOneWidget);
    expect(find.text('Cache responses locally'), findsOneWidget);
    expect(find.text('Max cache size (MB)'), findsOneWidget);
    // Default: cache OFF, size 64.
    final toggle = tester.widget<SwitchListTile>(
        find.widgetWithText(SwitchListTile, 'Cache responses locally'));
    expect(toggle.value, isFalse);
    // The cache size field defaults to 64 (the M2 bodies field also defaults
    // to 64, so scope the finder to the cache field).
    final cacheSizeField = tester.widget<TextField>(
        find.widgetWithText(TextField, 'Max cache size (MB)'));
    expect(cacheSizeField.controller?.text, '64');
  });

  testWidgets('Cache toggle saves via the settings PUT', (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(_wrap(api));
    await tester.pumpAndSettle();
    await _scrollTo(tester, find.text('Cache responses locally'));

    await tester.tap(find.text('Cache responses locally'));
    await tester.pumpAndSettle();

    expect(api.lastSaved, isNotNull);
    expect(api.lastSaved!.responseCache, isTrue);
    expect(api.lastSaved!.responseCacheMaxMB, 64);
  });

  testWidgets('Cache size field saves the entered size', (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(_wrap(api));
    await tester.pumpAndSettle();
    await _scrollTo(tester, find.text('Cache responses locally'));

    // Enable the cache first (the size field is disabled until then).
    await tester.tap(find.text('Cache responses locally'));
    await tester.pumpAndSettle();
    expect(api.lastSaved!.responseCache, isTrue);

    await _scrollTo(tester, find.text('Max cache size (MB)'));
    var field = tester.widget<TextField>(
        find.widgetWithText(TextField, 'Max cache size (MB)'));
    expect(field.enabled, isTrue);

    await tester.enterText(
        find.widgetWithText(TextField, 'Max cache size (MB)'), '128');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();

    expect(api.lastSaved, isNotNull);
    expect(api.lastSaved!.responseCacheMaxMB, 128);
  });

  testWidgets('Invalid cache size shows a SnackBar and does not save',
      (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(_wrap(api));
    await tester.pumpAndSettle();
    await _scrollTo(tester, find.text('Cache responses locally'));

    await tester.tap(find.text('Cache responses locally'));
    await tester.pumpAndSettle();
    await _scrollTo(tester, find.text('Max cache size (MB)'));

    await tester.enterText(
        find.widgetWithText(TextField, 'Max cache size (MB)'), '0');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();

    expect(find.byType(SnackBar), findsOneWidget);
    expect(find.textContaining('at least 1 MB'), findsOneWidget);
    // The toggle save happened first; the invalid size was rejected.
    expect(api.lastSaved!.responseCache, isTrue);
    expect(api.lastSaved!.responseCacheMaxMB, 64);
  });
}
