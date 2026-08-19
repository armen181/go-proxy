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
        ),
    routing: const RoutingState(
      rules: [], order: [], preferred: '', paused: false, threshold: 0.98),
    accounts: const [],
    requests: const [],
    models: const ['kimi-k3'],
  );
}

/// Records settings PUTs and returns them. The getState stub reflects the
/// last saved settings so the notifier's post-save refresh does not revert
/// the toggle (the real core does the same).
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

Widget _wrap(_FakeApi api, {AppSettings? settings}) {
  final container = ProviderContainer(overrides: [
    stateProvider.overrideWith(() => _FixedStateNotifierWithSettings(settings)),
    sidecarProvider.overrideWith((ref) => SidecarManager()),
    adminClientProvider.overrideWith((ref) => api),
  ]);
  addTearDown(container.dispose);
  return UncontrolledProviderScope(
    container: container,
    child: MaterialApp(home: Scaffold(body: const SettingsTab())),
  );
}

/// A fixed notifier that seeds the given settings (the base _FixedStateNotifier
/// hard-codes defaults, so the aging block needs its own seeding path).
class _FixedStateNotifierWithSettings extends _FixedStateNotifier {
  _FixedStateNotifierWithSettings(this.settings);
  final AppSettings? settings;

  @override
  Future<AppState> build() async => _fixedState(settings: settings);
}

/// Scrolls the Settings ListView until [finder] is visible.
Future<void> _scrollTo(WidgetTester tester, Finder finder) async {
  await tester.scrollUntilVisible(finder, 300,
      scrollable: find.byType(Scrollable).first);
  await tester.pumpAndSettle();
}

void main() {
  testWidgets('Tool result aging section renders toggle + fields',
      (tester) async {
    await tester.pumpWidget(_wrap(_FakeApi()));
    await tester.pumpAndSettle();

    await _scrollTo(tester, find.text('Tool result aging'));

    expect(find.text('Tool result aging'), findsOneWidget);
    expect(find.text('Compact old tool results'), findsOneWidget);
    expect(find.text('Min bytes'), findsOneWidget);
    expect(find.text('Frontier'), findsOneWidget);
    expect(find.text('Retention TTL (days)'), findsOneWidget);
    // Default: aging OFF, fields show the package defaults (32 KiB / 4 / 0).
    final toggle = tester.widget<SwitchListTile>(
        find.widgetWithText(SwitchListTile, 'Compact old tool results'));
    expect(toggle.value, isFalse);
    final minBytesField = tester.widget<TextField>(
        find.widgetWithText(TextField, 'Min bytes'));
    expect(minBytesField.controller?.text, '32768');
    final frontierField = tester.widget<TextField>(
        find.widgetWithText(TextField, 'Frontier'));
    expect(frontierField.controller?.text, '4');
    final ttlField = tester.widget<TextField>(
        find.widgetWithText(TextField, 'Retention TTL (days)'));
    expect(ttlField.controller?.text, '0');
  });

  testWidgets('Aging toggle persists via PUT with the nested toolResultAging',
      (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(_wrap(api));
    await tester.pumpAndSettle();
    await _scrollTo(tester, find.text('Compact old tool results'));

    await tester.tap(find.text('Compact old tool results'));
    await tester.pumpAndSettle();

    expect(api.lastSaved, isNotNull);
    final aging = api.lastSaved!.toolResultAging;
    expect(aging, isNotNull);
    expect(aging!['enabled'], isTrue);
  });

  testWidgets('Aging fields save the entered values into the nested block',
      (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(_wrap(api));
    await tester.pumpAndSettle();
    await _scrollTo(tester, find.text('Compact old tool results'));

    // Enable first (fields are disabled until then).
    await tester.tap(find.text('Compact old tool results'));
    await tester.pumpAndSettle();
    expect(api.lastSaved!.toolResultAging!['enabled'], isTrue);

    await _scrollTo(tester, find.text('Min bytes'));
    await tester.enterText(
        find.widgetWithText(TextField, 'Min bytes'), '65536');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();
    expect(api.lastSaved!.toolResultAging!['minBytes'], 65536);

    await _scrollTo(tester, find.text('Frontier'));
    await tester.enterText(find.widgetWithText(TextField, 'Frontier'), '8');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();
    expect(api.lastSaved!.toolResultAging!['frontier'], 8);

    await _scrollTo(tester, find.text('Retention TTL (days)'));
    await tester.enterText(
        find.widgetWithText(TextField, 'Retention TTL (days)'), '30');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();
    expect(api.lastSaved!.toolResultAging!['retentionTtlDays'], 30);
    // The enabled flag survived the merges.
    expect(api.lastSaved!.toolResultAging!['enabled'], isTrue);
  });

  testWidgets('Invalid aging values show a SnackBar and do not save',
      (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(_wrap(api));
    await tester.pumpAndSettle();
    await _scrollTo(tester, find.text('Compact old tool results'));

    await tester.tap(find.text('Compact old tool results'));
    await tester.pumpAndSettle();

    await _scrollTo(tester, find.text('Min bytes'));
    await tester.enterText(find.widgetWithText(TextField, 'Min bytes'), '100');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();

    expect(find.byType(SnackBar), findsOneWidget);
    expect(find.textContaining('Min bytes must be >= 1024'), findsOneWidget);
    // The toggle save happened first; the invalid value was rejected.
    expect(api.lastSaved!.toolResultAging!['enabled'], isTrue);
    expect(api.lastSaved!.toolResultAging!['minBytes'], isNot(100));
  });

  testWidgets('Existing aging settings are reflected in the fields',
      (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(_wrap(
      api,
      settings: const AppSettings(
        proxyPort: 4880,
        adminPort: 4881,
        switchThreshold: 0.98,
        pollIntervalSec: 60,
        autostart: false,
        toolResultAging: {
          'enabled': true,
          'minBytes': 8192,
          'frontier': 2,
          'retentionTtlDays': 14,
        },
      ),
    ));
    await tester.pumpAndSettle();
    await _scrollTo(tester, find.text('Compact old tool results'));

    final toggle = tester.widget<SwitchListTile>(
        find.widgetWithText(SwitchListTile, 'Compact old tool results'));
    expect(toggle.value, isTrue);
    final minBytesField = tester.widget<TextField>(
        find.widgetWithText(TextField, 'Min bytes'));
    expect(minBytesField.controller?.text, '8192');
    final ttlField = tester.widget<TextField>(
        find.widgetWithText(TextField, 'Retention TTL (days)'));
    expect(ttlField.controller?.text, '14');
  });
}
