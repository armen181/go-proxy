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
  _FixedStateNotifier(this.settings);

  final AppSettings settings;

  @override
  Future<AppState> build() async => _fixedState();

  @override
  Future<void> retry() async {}

  AppState _fixedState() {
    final now = DateTime.now();
    return AppState(
      version: 'dev',
      time: now,
      settings: settings,
      routing: const RoutingState(
        rules: [], order: [], preferred: '', paused: false, threshold: 0.98),
      accounts: const [],
      requests: const [],
      models: const ['kimi-k3'],
    );
  }
}

/// Records settings PUTs and returns them (mirrors the core's echo).
class _FakeApi implements AdminApiClient {
  AppSettings? lastSaved;

  @override
  Future<AppState> getState({bool showKeys = false}) async {
    final now = DateTime.now();
    return AppState(
      version: 'dev',
      time: now,
      settings: lastSaved ??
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
      models: const [],
    );
  }

  @override
  Future<AppSettings> putSettings(AppSettings settings) async {
    lastSaved = settings;
    return settings;
  }

  @override
  dynamic noSuchMethod(Invocation invocation) =>
      throw UnimplementedError('${invocation.memberName} not stubbed');
}

Widget _wrapSettings(_FakeApi api, {AppSettings? settings}) {
  final container = ProviderContainer(overrides: [
    stateProvider.overrideWith(() => _FixedStateNotifier(settings ??
        const AppSettings(
          proxyPort: 4880,
          adminPort: 4881,
          switchThreshold: 0.98,
          pollIntervalSec: 60,
          autostart: false,
        ))),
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
  testWidgets('Redaction section renders toggle, replacement and patterns',
      (tester) async {
    await tester.pumpWidget(_wrapSettings(_FakeApi()));
    await tester.pumpAndSettle();

    await _scrollTo(tester, find.text('Redaction'));

    expect(find.text('Redaction'), findsOneWidget);
    expect(find.text('Redact captured data'), findsOneWidget);
    expect(find.text('Replacement'), findsOneWidget);
    expect(find.text('Patterns (one regex per line)'), findsOneWidget);
    expect(
        find.text(
            'Applied to captured request bodies and error messages. Sending stays untouched.'),
        findsOneWidget);

    // Defaults: redaction OFF.
    final toggle = tester.widget<SwitchListTile>(
        find.widgetWithText(SwitchListTile, 'Redact captured data'));
    expect(toggle.value, isFalse);
  });

  testWidgets('Redaction toggle + replacement + patterns save via settings PUT',
      (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(_wrapSettings(api));
    await tester.pumpAndSettle();

    await _scrollTo(tester, find.text('Redact captured data'));
    await tester.tap(find.text('Redact captured data'));
    await tester.pumpAndSettle();
    expect(api.lastSaved, isNotNull);
    expect(api.lastSaved!.redactEnabled, isTrue);

    // Replacement field.
    await tester.enterText(
        find.widgetWithText(TextField, 'Replacement'), '***');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();
    expect(api.lastSaved!.redactReplacement, '***');

    // Patterns multiline field.
    await tester.enterText(
        find.widgetWithText(TextField, 'Patterns (one regex per line)'),
        'sk-.*\nsecret-\\d+');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();
    expect(api.lastSaved!.redactPatterns, ['sk-.*', 'secret-\\d+']);
  });

  testWidgets('Redaction fields render existing values', (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(_wrapSettings(api, settings: const AppSettings(
      proxyPort: 4880,
      adminPort: 4881,
      switchThreshold: 0.98,
      pollIntervalSec: 60,
      autostart: false,
      redactEnabled: true,
      redactPatterns: ['sk-.*'],
      redactReplacement: '***',
    )));
    await tester.pumpAndSettle();

    await _scrollTo(tester, find.text('Redact captured data'));

    final toggle = tester.widget<SwitchListTile>(
        find.widgetWithText(SwitchListTile, 'Redact captured data'));
    expect(toggle.value, isTrue);

    final replacement = tester.widget<TextField>(
        find.widgetWithText(TextField, 'Replacement'));
    expect(replacement.controller!.text, '***');

    final patterns = tester.widget<TextField>(
        find.widgetWithText(TextField, 'Patterns (one regex per line)'));
    expect(patterns.controller!.text, 'sk-.*');
  });
}
