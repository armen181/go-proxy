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
      models: const ['gpt-5.6-luna', 'deepseek-v4-flash'],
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
  testWidgets('Vision bridge section renders toggle, engine, effort, local '
      'fields', (tester) async {
    await tester.pumpWidget(_wrapSettings(_FakeApi()));
    await tester.pumpAndSettle();

    await _scrollTo(tester, find.text('Vision bridge'));

    expect(find.text('Vision bridge'), findsOneWidget);
    expect(find.text('Read images for text-only models'), findsOneWidget);
    expect(find.text('Engine'), findsOneWidget);
    expect(find.text('Effort'), findsOneWidget);
    expect(find.text('Local engine base URL'), findsOneWidget);
    expect(find.text('Local model'), findsOneWidget);
    expect(find.text('Test engine'), findsOneWidget);
    expect(
      find.textContaining('replaced with a text transcript'),
      findsWidgets,
    );

    // Defaults: off, empty engine, Auto effort, empty local fields.
    final toggle = tester.widget<SwitchListTile>(
        find.widgetWithText(SwitchListTile, 'Read images for text-only models'));
    expect(toggle.value, isFalse);
    final engineField = tester
        .widget<TextField>(find.widgetWithText(TextField, 'Engine'));
    expect(engineField.controller!.text, isEmpty);
    final effort = tester.widget<DropdownButtonFormField<String>>(
        find.byType(DropdownButtonFormField<String>));
    expect(effort.initialValue, '');
  });

  testWidgets('Toggling enabled PUTs visionBridge.enabled true and preserves '
      'other sub-fields', (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(_wrapSettings(api));
    await tester.pumpAndSettle();

    await _scrollTo(tester, find.text('Read images for text-only models'));
    await tester.tap(find.text('Read images for text-only models'));
    await tester.pumpAndSettle();

    expect(api.lastSaved, isNotNull);
    final vb = api.lastSaved!.visionBridge;
    expect(vb, isNotNull);
    expect(vb!['enabled'], isTrue);
  });

  testWidgets('Engine, effort and local fields save into the nested block '
      'and survive the merges', (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(_wrapSettings(api));
    await tester.pumpAndSettle();
    await _scrollTo(tester, find.text('Vision bridge'));

    // Enable first.
    await tester.tap(find.text('Read images for text-only models'));
    await tester.pumpAndSettle();
    expect(api.lastSaved!.visionBridge!['enabled'], isTrue);

    // Engine.
    await _scrollTo(tester, find.text('Engine'));
    await tester.enterText(find.widgetWithText(TextField, 'Engine'), 'acct-luna');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();
    expect(api.lastSaved!.visionBridge!['engine'], 'acct-luna');

    // Effort.
    await _scrollTo(tester, find.text('Effort'));
    await tester.tap(find.text('Auto'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Low').last);
    await tester.pumpAndSettle();
    expect(api.lastSaved!.visionBridge!['effort'], 'low');

    // Local URL + model.
    await _scrollTo(tester, find.text('Local engine base URL'));
    await tester.enterText(
        find.widgetWithText(TextField, 'Local engine base URL'),
        'http://127.0.0.1:11434/v1');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();
    await _scrollTo(tester, find.text('Local model'));
    await tester.enterText(
        find.widgetWithText(TextField, 'Local model'), 'qwen2.5vl:3b');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();

    final vb = api.lastSaved!.visionBridge!;
    expect(vb['enabled'], isTrue);
    expect(vb['engine'], 'acct-luna');
    expect(vb['effort'], 'low');
    expect(vb['local'], {
      'baseUrl': 'http://127.0.0.1:11434/v1',
      'model': 'qwen2.5vl:3b',
    });
  });

  testWidgets('Existing visionBridge settings are reflected in the fields',
      (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(_wrapSettings(api, settings: _defaultSettings.copyWith(
      visionBridge: {
        'enabled': true,
        'engine': 'gpt-5.6-luna',
        'effort': 'medium',
        'local': {'baseUrl': 'http://127.0.0.1:11434/v1', 'model': 'qwen2.5vl:3b'},
      },
    )));
    await tester.pumpAndSettle();
    await _scrollTo(tester, find.text('Vision bridge'));

    final toggle = tester.widget<SwitchListTile>(
        find.widgetWithText(SwitchListTile, 'Read images for text-only models'));
    expect(toggle.value, isTrue);
    final engineField = tester
        .widget<TextField>(find.widgetWithText(TextField, 'Engine'));
    expect(engineField.controller!.text, 'gpt-5.6-luna');
    final urlField = tester.widget<TextField>(
        find.widgetWithText(TextField, 'Local engine base URL'));
    expect(urlField.controller!.text, 'http://127.0.0.1:11434/v1');
    final modelField = tester
        .widget<TextField>(find.widgetWithText(TextField, 'Local model'));
    expect(modelField.controller!.text, 'qwen2.5vl:3b');

    // Editing one field preserves the others (merge, never clobber).
    await _scrollTo(tester, find.text('Engine'));
    await tester.enterText(find.widgetWithText(TextField, 'Engine'), 'acct-2');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pumpAndSettle();
    final vb = api.lastSaved!.visionBridge!;
    expect(vb['enabled'], isTrue);
    expect(vb['engine'], 'acct-2');
    expect(vb['effort'], 'medium');
    expect(vb['local'], {
      'baseUrl': 'http://127.0.0.1:11434/v1',
      'model': 'qwen2.5vl:3b',
    });
  });

  testWidgets('Test engine without an engine shows the hint snackbar',
      (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(_wrapSettings(api));
    await tester.pumpAndSettle();
    await _scrollTo(tester, find.text('Test engine'));

    await tester.tap(find.text('Test engine'));
    await tester.pumpAndSettle();

    expect(find.text('Set an engine first'), findsOneWidget);
    expect(api.lastSaved, isNull);
  });
}
