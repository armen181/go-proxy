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
      models: const [],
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

const _defaultSettings = AppSettings(
  proxyPort: 4880,
  adminPort: 4881,
  switchThreshold: 0.98,
  pollIntervalSec: 60,
  autostart: false,
);

void main() {
  testWidgets('Webhook section renders URL, secret and event chips',
      (tester) async {
    await tester.pumpWidget(_wrapSettings(_FakeApi()));
    await tester.pumpAndSettle();

    await _scrollTo(tester, find.text('Webhook alerts'));

    expect(find.text('Webhook alerts'), findsOneWidget);
    expect(find.text('Webhook URL'), findsOneWidget);
    expect(find.text('Secret'), findsOneWidget);
    expect(find.text('Events'), findsOneWidget);
    // Defaults: no URL, no secret set, default events selected.
    expect(find.text('All accounts limited'), findsOneWidget);
    expect(find.text('Account state (limited/invalid)'), findsOneWidget);
    expect(find.text('Quota updated (state change)'), findsOneWidget);
    expect(find.text('Config changed'), findsOneWidget);

    final urlField = tester.widget<TextField>(
        find.widgetWithText(TextField, 'Webhook URL'));
    expect(urlField.controller!.text, isEmpty);

    final secretField = tester
        .widget<TextField>(find.widgetWithText(TextField, 'Secret'));
    expect(secretField.controller!.text, isEmpty);
    expect(secretField.decoration?.hintText, isNull); // no secret set yet
  });

  testWidgets('Webhook URL + secret + events save via settings PUT',
      (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(_wrapSettings(api));
    await tester.pumpAndSettle();

    await _scrollTo(tester, find.text('Webhook URL'));
    await tester.enterText(
        find.widgetWithText(TextField, 'Webhook URL'),
        'https://hooks.example.com/goproxy');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();
    expect(api.lastSaved, isNotNull);
    expect(api.lastSaved!.webhookURL, 'https://hooks.example.com/goproxy');

    await _scrollTo(tester, find.text('Secret'));
    await tester.enterText(
        find.widgetWithText(TextField, 'Secret'), 'whsec-123');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();
    expect(api.lastSaved!.webhookSecret, 'whsec-123');

    // Toggle the quota.updated chip on (default list has all.limited +
    // account.state).
    await tester.tap(find.text('Quota updated (state change)'));
    await tester.pumpAndSettle();
    final saved = api.lastSaved!;
    expect(saved.webhookEvents, contains('all.limited'));
    expect(saved.webhookEvents, contains('account.state'));
    expect(saved.webhookEvents, contains('quota.updated'));
  });

  testWidgets('Secret omitted from PUT when left blank', (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(_wrapSettings(api));
    await tester.pumpAndSettle();

    await _scrollTo(tester, find.text('Webhook URL'));
    await tester.enterText(
        find.widgetWithText(TextField, 'Webhook URL'),
        'https://hooks.example.com/goproxy');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();

    // Secret field untouched → the PUT must not carry webhookSecret.
    expect(api.lastSaved!.webhookSecret, isEmpty);
    final json = api.lastSaved!.toJson();
    expect(json.containsKey('webhookSecret'), isFalse);
  });

  testWidgets('Secret placeholder shown when a secret is set', (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(_wrapSettings(api, settings: _defaultSettings.copyWith(
      webhookURL: 'https://hooks.example.com/goproxy',
      webhookSecretSet: true,
    )));
    await tester.pumpAndSettle();

    await _scrollTo(tester, find.text('Secret'));
    final secretField = tester
        .widget<TextField>(find.widgetWithText(TextField, 'Secret'));
    expect(secretField.decoration?.hintText, '•••••••• (set)');
    expect(secretField.controller!.text, isEmpty);
    // Helper text explains the keep-current behavior.
    expect(find.text('Leave blank to keep the current secret.'), findsOneWidget);

    // Submitting an empty value keeps the secret empty in the PUT payload
    // (the core preserves the existing one on an omitted field).
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();
    expect(api.lastSaved, isNull); // empty submit → no save triggered
  });

  testWidgets('Webhook section renders existing URL + selection',
      (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(_wrapSettings(api, settings: _defaultSettings.copyWith(
      webhookURL: 'https://hooks.example.com/goproxy',
      webhookEvents: const ['quota.updated', 'config.changed'],
    )));
    await tester.pumpAndSettle();

    await _scrollTo(tester, find.text('Webhook URL'));
    final urlField = tester.widget<TextField>(
        find.widgetWithText(TextField, 'Webhook URL'));
    expect(urlField.controller!.text, 'https://hooks.example.com/goproxy');

    // Only the selected events show as selected chips.
    final chips = tester.widgetList<FilterChip>(find.byType(FilterChip));
    bool selected(String label) => chips
        .firstWhere((c) => (c.label as Text).data == label)
        .selected;
    expect(selected('All accounts limited'), isFalse);
    expect(selected('Account state (limited/invalid)'), isFalse);
    expect(selected('Quota updated (state change)'), isTrue);
    expect(selected('Config changed'), isTrue);
  });
}
