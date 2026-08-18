import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';

import 'package:goproxy_app/core/models.dart';
import 'package:goproxy_app/core/providers.dart';
import 'package:goproxy_app/features/accounts/accounts_tab.dart';

class _FakeNotifier extends AppStateNotifier {
  _FakeNotifier(this.users);
  final List<UserView> users;

  @override
  Future<AppState> build() async {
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
      users: users,
    );
  }

  @override
  Future<UserView> createUser(
      {required String name,
      bool enabled = true,
      double monthlyBudget = 0,
      int rpm = 0,
      int tpm = 0,
      List<String> allowedModels = const [],
      List<String> deniedModels = const []}) async {
    final created = UserView(
        id: 'u-new',
        name: name,
        enabled: enabled,
        monthlyBudget: monthlyBudget,
        rpm: rpm,
        tpm: tpm,
        allowedModels: allowedModels,
        deniedModels: deniedModels,
        token: 'tok-new');
    final prev = state.value;
    if (prev != null) {
      state = AsyncData(prev.copyWith(users: [created, ...prev.users]));
    }
    return created;
  }

  @override
  Future<void> updateUser(String id,
      {String? name,
      bool? enabled,
      double? monthlyBudget,
      int? rpm,
      int? tpm,
      List<String>? allowedModels,
      List<String>? deniedModels}) async {
    final prev = state.value;
    if (prev != null) {
      state = AsyncData(prev.copyWith(
          users: prev.users
              .map((u) => u.id == id
                  ? u.copyWith(
                      name: name,
                      enabled: enabled,
                      monthlyBudget: monthlyBudget,
                      rpm: rpm,
                      tpm: tpm,
                      allowedModels: allowedModels,
                      deniedModels: deniedModels)
                  : u)
              .toList()));
    }
  }

  @override
  Future<String> regenerateUserToken(String id) async => 'tok-new-2';
}

Widget _wrap(List<UserView> users) {
  final container = ProviderContainer(overrides: [
    stateProvider.overrideWith(() => _FakeNotifier(users)),
    sidecarProvider.overrideWith(
        (ref) => throw UnimplementedError('no sidecar in tests')),
  ]);
  addTearDown(container.dispose);
  return UncontrolledProviderScope(
    container: container,
    child: const MaterialApp(home: Scaffold(body: AccountsTab())),
  );
}

void main() {
  testWidgets('Accounts tab has Providers | Users sub-tabs', (tester) async {
    await tester.pumpWidget(_wrap(const []));
    await tester.pumpAndSettle();

    expect(find.text('Providers'), findsOneWidget);
    expect(find.text('Users'), findsOneWidget);
    // Providers pane default.
    expect(find.text('Add account'), findsOneWidget);

    // Switch to Users.
    await tester.tap(find.text('Users'));
    await tester.pumpAndSettle();
    expect(find.text('Add user'), findsOneWidget);
    expect(find.text('No users yet. Create a user to get a token, then point a '
        'client at the proxy with it to track usage per user.'), findsOneWidget);
  });

  testWidgets('Users pane lists users and shows token on create',
      (tester) async {
    await tester.pumpWidget(_wrap(const []));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Users'));
    await tester.pumpAndSettle();

    await tester.tap(find.text('Add user'));
    await tester.pumpAndSettle();
    await tester.enterText(find.byType(TextField).first, 'Alice');
    await tester.tap(find.text('Create'));
    await tester.pumpAndSettle();

    // The one-time token dialog shows the token.
    expect(find.text('User created — save the token'), findsOneWidget);
    expect(find.text('tok-new'), findsOneWidget);
    await tester.tap(find.text('Close'));
    await tester.pumpAndSettle();
    // The new user appears in the list (after the fake's optimistic update).
    await tester.pumpAndSettle();
    expect(find.text('Alice'), findsOneWidget);
  });

  testWidgets('Users pane lists existing users with their state',
      (tester) async {
    final now = DateTime.now();
    final users = [
      UserView(id: 'u1', name: 'Alice', enabled: true,
          createdAt: now, lastSeen: now),
      UserView(id: 'u2', name: 'Bob', enabled: false, createdAt: now),
    ];
    await tester.pumpWidget(_wrap(users));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Users'));
    await tester.pumpAndSettle();

    expect(find.text('Alice'), findsOneWidget);
    expect(find.text('Bob'), findsOneWidget);
    expect(find.text('disabled'), findsOneWidget);
  });

  testWidgets('Create-user dialog has an optional monthly budget field',
      (tester) async {
    await tester.pumpWidget(_wrap(const []));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Users'));
    await tester.pumpAndSettle();

    await tester.tap(find.text('Add user'));
    await tester.pumpAndSettle();

    // The dialog shows both the name field and the budget field.
    expect(find.text('Create user'), findsOneWidget);
    expect(find.text('Monthly budget (\$)'), findsOneWidget);

    await tester.enterText(find.byType(TextField).first, 'Alice');
    // Second text field is the budget input.
    await tester.enterText(find.byType(TextField).at(1), '25');
    await tester.tap(find.text('Create'));
    await tester.pumpAndSettle();

    // Token dialog shown, then the user list shows the budget in the subtitle.
    expect(find.text('User created — save the token'), findsOneWidget);
    await tester.tap(find.text('Close'));
    await tester.pumpAndSettle();
    await tester.pumpAndSettle();
    expect(find.textContaining('budget \$25/mo'), findsOneWidget);
  });

  testWidgets('User row menu edits the monthly budget', (tester) async {
    final now = DateTime.now();
    final users = [
      UserView(id: 'u1', name: 'Alice', enabled: true,
          createdAt: now, lastSeen: now, monthlyBudget: 40),
    ];
    await tester.pumpWidget(_wrap(users));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Users'));
    await tester.pumpAndSettle();

    // Subtitle shows the saved budget.
    expect(find.textContaining('budget \$40/mo'), findsOneWidget);

    // Open the row menu → "Edit budget ($40)".
    await tester.tap(find.byIcon(Icons.more_vert));
    await tester.pumpAndSettle();
    expect(find.text('Edit budget (\$40)'), findsOneWidget);
    await tester.tap(find.text('Edit budget (\$40)'));
    await tester.pumpAndSettle();

    // The dialog pre-fills the saved value.
    expect(find.text('Monthly budget — Alice'), findsOneWidget);
    expect(find.widgetWithText(TextField, '40'), findsOneWidget);

    await tester.enterText(find.byType(TextField), '60');
    await tester.tap(find.text('Save'));
    await tester.pumpAndSettle();

    // The subtitle now shows the new budget.
    expect(find.textContaining('budget \$60/mo'), findsOneWidget);
  });

  testWidgets('User row menu edits the rate limits', (tester) async {
    final now = DateTime.now();
    final users = [
      UserView(id: 'u1', name: 'Alice', enabled: true, createdAt: now,
          lastSeen: now, rpm: 10, tpm: 10000),
    ];
    await tester.pumpWidget(_wrap(users));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Users'));
    await tester.pumpAndSettle();

    // Subtitle shows the saved limits.
    expect(find.textContaining('rpm 10 · tpm 10000'), findsOneWidget);

    // Open the row menu → "Edit limits (rpm 10 · tpm 10000)".
    await tester.tap(find.byIcon(Icons.more_vert));
    await tester.pumpAndSettle();
    expect(find.text('Edit limits (rpm 10 · tpm 10000)'), findsOneWidget);
    await tester.tap(find.text('Edit limits (rpm 10 · tpm 10000)'));
    await tester.pumpAndSettle();

    // The dialog pre-fills the saved values.
    expect(find.text('Rate limits — Alice'), findsOneWidget);
    expect(find.widgetWithText(TextField, '10'), findsOneWidget);
    expect(find.widgetWithText(TextField, '10000'), findsOneWidget);

    await tester.enterText(find.byType(TextField).first, '20');
    await tester.enterText(find.byType(TextField).at(1), '20000');
    await tester.tap(find.text('Save'));
    await tester.pumpAndSettle();

    // The subtitle now shows the new limits.
    expect(find.textContaining('rpm 20 · tpm 20000'), findsOneWidget);
  });

  testWidgets('User row menu sets rate limits from unlimited', (tester) async {
    final now = DateTime.now();
    final users = [
      UserView(id: 'u1', name: 'Alice', enabled: true, createdAt: now),
    ];
    await tester.pumpWidget(_wrap(users));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Users'));
    await tester.pumpAndSettle();

    // No limits in the subtitle.
    expect(find.textContaining('rpm'), findsNothing);

    await tester.tap(find.byIcon(Icons.more_vert));
    await tester.pumpAndSettle();
    expect(find.text('Set rate limits'), findsOneWidget);
    await tester.tap(find.text('Set rate limits'));
    await tester.pumpAndSettle();

    // Empty fields default to 0 (unlimited).
    expect(find.text('Rate limits — Alice'), findsOneWidget);
    await tester.tap(find.text('Save'));
    await tester.pumpAndSettle();
    expect(find.textContaining('rpm'), findsNothing);
  });

  testWidgets('User row menu edits model access', (tester) async {
    final now = DateTime.now();
    final users = [
      UserView(id: 'u1', name: 'Alice', enabled: true, createdAt: now,
          lastSeen: now, allowedModels: ['deepseek-v4-flash'],
          deniedModels: ['gpt-5.6-luna']),
    ];
    await tester.pumpWidget(_wrap(users));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Users'));
    await tester.pumpAndSettle();

    // Subtitle shows the saved model lists.
    expect(find.textContaining('only: deepseek-v4-flash'), findsOneWidget);
    expect(find.textContaining('deny: gpt-5.6-luna'), findsOneWidget);

    // Open the row menu → "Edit model access".
    await tester.tap(find.byIcon(Icons.more_vert));
    await tester.pumpAndSettle();
    expect(find.text('Edit model access'), findsOneWidget);
    await tester.tap(find.text('Edit model access'));
    await tester.pumpAndSettle();

    // The dialog pre-fills the saved values.
    expect(find.text('Model access — Alice'), findsOneWidget);
    expect(find.widgetWithText(TextField, 'deepseek-v4-flash'), findsOneWidget);
    expect(find.widgetWithText(TextField, 'gpt-5.6-luna'), findsOneWidget);

    // Change the lists (comma/space separated parsing) and save.
    await tester.enterText(find.byType(TextField).first, 'deepseek-v4-flash, kimi-k3');
    await tester.enterText(find.byType(TextField).at(1), 'gpt-5.6-luna');
    await tester.tap(find.text('Save'));
    await tester.pumpAndSettle();

    // The subtitle now shows the new lists.
    expect(find.textContaining('only: deepseek-v4-flash, kimi-k3'), findsOneWidget);
    expect(find.textContaining('deny: gpt-5.6-luna'), findsOneWidget);
  });

  testWidgets('User row menu sets model access from unrestricted',
      (tester) async {
    final now = DateTime.now();
    final users = [
      UserView(id: 'u1', name: 'Alice', enabled: true, createdAt: now),
    ];
    await tester.pumpWidget(_wrap(users));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Users'));
    await tester.pumpAndSettle();

    // No model lists in the subtitle.
    expect(find.textContaining('only:'), findsNothing);
    expect(find.textContaining('deny:'), findsNothing);

    await tester.tap(find.byIcon(Icons.more_vert));
    await tester.pumpAndSettle();
    expect(find.text('Set model access'), findsOneWidget);
    await tester.tap(find.text('Set model access'));
    await tester.pumpAndSettle();

    // Enter an allowed list and save.
    await tester.enterText(find.byType(TextField).first, 'deepseek-v4-flash');
    await tester.tap(find.text('Save'));
    await tester.pumpAndSettle();
    expect(find.textContaining('only: deepseek-v4-flash'), findsOneWidget);
    expect(find.textContaining('deny:'), findsNothing);
  });

  testWidgets('User row menu clears model access lists', (tester) async {
    final now = DateTime.now();
    final users = [
      UserView(id: 'u1', name: 'Alice', enabled: true, createdAt: now,
          allowedModels: ['deepseek-v4-flash'], deniedModels: ['gpt-5.6-luna']),
    ];
    await tester.pumpWidget(_wrap(users));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Users'));
    await tester.pumpAndSettle();

    expect(find.textContaining('only: deepseek-v4-flash'), findsOneWidget);

    await tester.tap(find.byIcon(Icons.more_vert));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Edit model access'));
    await tester.pumpAndSettle();

    // Empty both fields → all models allowed again.
    await tester.enterText(find.byType(TextField).first, '');
    await tester.enterText(find.byType(TextField).at(1), '');
    await tester.tap(find.text('Save'));
    await tester.pumpAndSettle();

    expect(find.textContaining('only:'), findsNothing);
    expect(find.textContaining('deny:'), findsNothing);
  });
}
