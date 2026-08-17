import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';

import 'package:goproxy_app/core/models.dart';
import 'package:goproxy_app/core/providers.dart';
import 'package:goproxy_app/features/accounts/accounts_tab.dart';

/// Fixed [AppStateNotifier] that never touches the network and allows a
/// local-only account create (no key probe).
class _FakeStateNotifier extends AppStateNotifier {
  _FakeStateNotifier();

  @override
  Future<AppState> build() async => _emptyState();

  AppState _emptyState() {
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
      ),
      routing: const RoutingState(
        rules: [], order: [], preferred: '', paused: false, threshold: 0.98),
      accounts: const [],
      requests: const [],
      models: const [],
      modelProtocols: const {},
    );
  }

  @override
  Future<void> createAccount({
    required String name,
    required String key,
    bool enabled = true,
    ProviderKind provider = ProviderKind.opencode,
  }) async {
    // No-op in tests: we only assert the button appears/enables.
    return;
  }
}

void main() {
  Widget wrap() {
    final container = ProviderContainer(
      overrides: [
        stateProvider.overrideWith(_FakeStateNotifier.new),
        sidecarProvider.overrideWith(
            (ref) => throw UnimplementedError('no sidecar in tests')),
      ],
    );
    addTearDown(container.dispose);
    return UncontrolledProviderScope(
      container: container,
      child: const MaterialApp(home: Scaffold(body: AccountsTab())),
    );
  }

  testWidgets('Add account wizard: Save button appears after provider + name + key',
      (tester) async {
    await tester.pumpWidget(wrap());
    await tester.pumpAndSettle();

    await tester.tap(find.text('Add account'));
    await tester.pumpAndSettle();

    // Step 0: provider picker (default opencode).
    expect(find.text('OpenCode Go'), findsOneWidget);
    expect(find.text('Command Code'), findsOneWidget);
    await tester.tap(find.text('Next'));
    await tester.pumpAndSettle();

    // Step 1: enter name.
    await tester.enterText(find.byType(TextField).first, 'Work');
    await tester.tap(find.text('Next'));
    await tester.pumpAndSettle();

    // Step 2: enter key.
    await tester.enterText(find.byType(TextField).first, 'sk-test123');
    await tester.tap(find.text('Next'));
    await tester.pumpAndSettle();

    // Step 3: Save must be visible without running the network test.
    expect(
      find.widgetWithText(FilledButton, 'Save'),
      findsOneWidget,
      reason: 'Save button must be reachable without a network test',
    );
    expect(find.text('Test connection'), findsOneWidget);
  });

  testWidgets('Add account wizard: selecting Command Code changes the key hint',
      (tester) async {
    await tester.pumpWidget(wrap());
    await tester.pumpAndSettle();

    await tester.tap(find.text('Add account'));
    await tester.pumpAndSettle();

    // Step 0: pick Command Code.
    await tester.tap(find.text('Command Code'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Next'));
    await tester.pumpAndSettle();

    // Step 1: name.
    await tester.enterText(find.byType(TextField).first, 'CC');
    await tester.tap(find.text('Next'));
    await tester.pumpAndSettle();

    // Step 2: the key hint reflects the provider.
    expect(find.text('Command Code API key'), findsOneWidget);
  });

  testWidgets('Add account wizard: Save button works without testing',
      (tester) async {
    await tester.pumpWidget(wrap());
    await tester.pumpAndSettle();

    await tester.tap(find.text('Add account'));
    await tester.pumpAndSettle();

    // Step 0: provider (default opencode).
    await tester.tap(find.text('Next'));
    await tester.pumpAndSettle();

    // Step 1: name.
    await tester.enterText(find.byType(TextField).first, 'Personal');
    await tester.tap(find.text('Next'));
    await tester.pumpAndSettle();

    // Step 2: key.
    await tester.enterText(find.byType(TextField).first, 'sk-test456');
    await tester.tap(find.text('Next'));
    await tester.pumpAndSettle();

    // Tapping Save (no test run) must not throw and should close the dialog
    // (createAccount succeeded in the fake).
    await tester.tap(find.widgetWithText(FilledButton, 'Save'));
    await tester.pumpAndSettle();
    expect(find.widgetWithText(FilledButton, 'Save'), findsNothing,
        reason: 'dialog should close after a successful save');
  });
}
