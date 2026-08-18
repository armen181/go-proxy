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
  _FixedStateNotifier(this.settings, this.accounts);

  final AppSettings settings;
  final List<AccountView> accounts;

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
      accounts: accounts,
      requests: const [],
      models: const ['kimi-k3'],
    );
  }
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

/// Records settings PUTs and returns them (mirrors the core's echo).
class _FakeApi implements AdminApiClient {
  _FakeApi({this.accounts = const []});

  final List<AccountView> accounts;
  AppSettings? lastSaved;
  final List<String> replayed = [];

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
      accounts: accounts,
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
  Future<Map<String, dynamic>> replayRequest(String id) async {
    replayed.add(id);
    return {'ok': true, 'id': id, 'replayId': id, 'status': 200, 'model': 'm', 'latencyMs': 12};
  }

  @override
  dynamic noSuchMethod(Invocation invocation) =>
      throw UnimplementedError('${invocation.memberName} not stubbed');
}

Widget _wrapSettings(_FakeApi api, {AppSettings? settings, List<AccountView> accounts = const []}) {
  final container = ProviderContainer(overrides: [
    stateProvider.overrideWith(
        () => _FixedStateNotifier(
            settings ??
                const AppSettings(
                  proxyPort: 4880,
                  adminPort: 4881,
                  switchThreshold: 0.98,
                  pollIntervalSec: 60,
                  autostart: false,
                ),
            accounts)),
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
  testWidgets('Capture & mirroring section renders all 6 fields',
      (tester) async {
    await tester.pumpWidget(_wrapSettings(_FakeApi()));
    await tester.pumpAndSettle();

    await _scrollTo(tester, find.text('Request capture & mirroring'));

    expect(find.text('Request capture & mirroring'), findsOneWidget);
    expect(find.text('Capture request bodies'), findsOneWidget);
    expect(find.text('Max bodies (MB)'), findsOneWidget);
    expect(find.text('Mirror requests'), findsOneWidget);
    expect(find.text('Mirror account'), findsOneWidget);
    expect(find.text('Mirror model override'), findsOneWidget);
    expect(find.text('Mirror endpoint'), findsOneWidget);

    // Defaults: capture OFF, mirror OFF.
    final capture = tester.widget<SwitchListTile>(
        find.widgetWithText(SwitchListTile, 'Capture request bodies'));
    expect(capture.value, isFalse);
    final mirror = tester.widget<SwitchListTile>(
        find.widgetWithText(SwitchListTile, 'Mirror requests'));
    expect(mirror.value, isFalse);
  });

  testWidgets('Capture + mirror toggles save via the settings PUT',
      (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(_wrapSettings(api));
    await tester.pumpAndSettle();
    await _scrollTo(tester, find.text('Capture request bodies'));

    await tester.tap(find.text('Capture request bodies'));
    await tester.pumpAndSettle();
    expect(api.lastSaved, isNotNull);
    expect(api.lastSaved!.captureBodies, isTrue);
    expect(api.lastSaved!.replayMaxBodiesMB, 64);

    await _scrollTo(tester, find.text('Mirror requests'));
    await tester.tap(find.text('Mirror requests'));
    await tester.pumpAndSettle();
    expect(api.lastSaved!.mirrorEnabled, isTrue);
  });

  testWidgets('Max bodies field saves the entered size', (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(_wrapSettings(api));
    await tester.pumpAndSettle();
    await _scrollTo(tester, find.text('Capture request bodies'));

    // Enable capture so the size field is editable.
    await tester.tap(find.text('Capture request bodies'));
    await tester.pumpAndSettle();

    await _scrollTo(tester, find.text('Max bodies (MB)'));
    var field = tester.widget<TextField>(
        find.widgetWithText(TextField, 'Max bodies (MB)'));
    expect(field.enabled, isTrue);

    await tester.enterText(
        find.widgetWithText(TextField, 'Max bodies (MB)'), '128');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();

    expect(api.lastSaved, isNotNull);
    expect(api.lastSaved!.replayMaxBodiesMB, 128);
  });

  testWidgets('Mirror account dropdown + override + endpoint save',
      (tester) async {
    final api = _FakeApi(accounts: [_acct('a1', 'Work'), _acct('a2', 'Backup')]);
    await tester.pumpWidget(_wrapSettings(api,
        accounts: [_acct('a1', 'Work'), _acct('a2', 'Backup')]));
    await tester.pumpAndSettle();

    // The dropdown field renders with the label.
    await _scrollTo(tester, find.text('Mirror account'));
    expect(find.byType(DropdownButtonFormField<String>), findsOneWidget);

    // Tap the dropdown field to open the menu and pick "Backup".
    await tester.tap(find.byType(DropdownButtonFormField<String>).first,
        warnIfMissed: false);
    await tester.pumpAndSettle();
    final menuItem = find.widgetWithText(
        DropdownMenuItem<String>, 'Backup (OpenCode Go)').last;
    expect(menuItem, findsOneWidget);
    await tester.tap(menuItem);
    await tester.pumpAndSettle();
    expect(api.lastSaved, isNotNull);
    expect(api.lastSaved!.mirrorAccountId, 'a2');

    await _scrollTo(tester, find.text('Mirror model override'));
    await tester.enterText(
        find.widgetWithText(TextField, 'Mirror model override'), 'grok-4.5');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();
    expect(api.lastSaved!.mirrorModelOverride, 'grok-4.5');

    await _scrollTo(tester, find.text('Mirror endpoint'));
    await tester.enterText(
        find.widgetWithText(TextField, 'Mirror endpoint'), 'https://mirror.example');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();
    expect(api.lastSaved!.mirrorEndpoint, 'https://mirror.example');
  });
}
