import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';

import 'package:goproxy_app/core/models.dart';
import 'package:goproxy_app/core/sidecar_manager.dart';
import 'package:goproxy_app/core/providers.dart';
import 'package:goproxy_app/features/accounts/accounts_tab.dart';
import 'package:goproxy_app/features/dashboard/dashboard_tab.dart';
import 'package:goproxy_app/features/models/models_tab.dart';
import 'package:goproxy_app/features/routing/routing_tab.dart';
import 'package:goproxy_app/features/settings/settings_tab.dart';
import 'package:goproxy_app/features/statistics/statistics_tab.dart';

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------
final _epoch = DateTime.fromMillisecondsSinceEpoch(0);
final _now = DateTime.now();

QuotaWindow _win(double pct, [String status = 'ok']) =>
    QuotaWindow(status: status, percent: pct, resetsAt: _epoch);

AccountView _acct(String id, String name, ProviderKind provider,
        {bool enabled = true}) =>
    AccountView(
      id: id,
      name: name,
      keyMasked: 'sk_…abcd',
      enabled: enabled,
      provider: provider,
      state: 'ok',
      quota: AccountQuota(
        rolling: _win(20),
        weekly: _win(10),
        monthly: _win(40),
      ),
      cooldownUntil: _epoch,
      cooldownLimit: '',
      invalid: false,
    );

CommandCatalogEntry _cc(
        String slug, String name, double i, double o, double c, double m) =>
    CommandCatalogEntry(
        slug: slug, name: name, input: i, output: o, cacheRead: c, monthly: m);

AppState _seedState() {
  final users = [
    UserView(id: 'u1', name: 'Alice', enabled: true, createdAt: _now, lastSeen: _now, monthlyBudget: 50),
    UserView(id: 'u2', name: 'Bob', enabled: true, createdAt: _now),
  ];
  final requests = [
    RequestRecord(
      time: _now.subtract(const Duration(minutes: 2)),
      model: 'deepseek-v4-flash',
      accountId: 'acct-cc',
      userId: 'u1',
      userName: 'Alice',
      status: 200,
      latencyMs: 450,
      tokens: const Tokens(input: 800, output: 200, cached: 5000, total: 6000),
      estimatedCost: 0.014,
    ),
    RequestRecord(
      time: _now.subtract(const Duration(minutes: 1)),
      model: 'glm-5.2',
      accountId: 'acct-open',
      userId: 'u2',
      userName: 'Bob',
      status: 429,
      latencyMs: 120,
      tokens: const Tokens(input: 100, output: 40, cached: 0, total: 140),
      estimatedCost: 0.01,
    ),
  ];
  final models = [
    'deepseek-v4-flash',
    'deepseek-v4-pro',
    'glm-5.2',
    'gpt-5.6-luna',
    'grok-4.5',
    'hy3',
    'kimi-k3',
    'mimo-v2.5',
    'minimax-m3',
    'qwen3.7-plus',
    'hy3-preview',
  ];
  final prices = <String, ModelPrice>{
    for (final m in models)
      m: ModelPrice(model: m, input: 1.0, output: 2.0, cacheRead: 0.1, cacheWrite: 0, u: 20),
    'deepseek-v4-flash': const ModelPrice(
        model: 'deepseek-v4-flash',
        input: 0.14,
        output: 0.28,
        cacheRead: 0.0028,
        cacheWrite: 0,
        u: 60),
  };
  return AppState(
    version: 'dev',
    time: _now,
    settings: const AppSettings(
      proxyPort: 4880,
      adminPort: 4881,
      switchThreshold: 0.98,
      pollIntervalSec: 60,
      autostart: false,
      notifications: true,
    ),
    routing: RoutingState(
      rules: [
        RouteRule(model: '*', chain: ['acct-open']),
        RouteRule(model: 'deepseek-v4-flash', chain: ['acct-cc']),
      ],
      order: ['acct-open', 'acct-cc'],
      preferred: '',
      paused: false,
      threshold: 0.98,
    ),
    accounts: [
      _acct('acct-open', 'OpenCode Work', ProviderKind.opencode),
      _acct('acct-cc', 'CC Work', ProviderKind.commandcode),
    ],
    users: users,
    requests: requests,
    models: models,
    modelProtocols: const {},
    prices: prices,
    modelCatalog: const {},
    commandCatalog: [
      _cc('deepseek/deepseek-v4-flash', 'DeepSeek V4 Flash', 0.22, 0.66, 0.007, 60),
      _cc('deepseek/deepseek-v4-pro', 'DeepSeek V4 Pro', 0.66, 1.98, 0.022, 20),
      _cc('zai/glm-5.2', 'GLM-5.2', 1.40, 4.40, 0.26, 70),
      _cc('gpt-5.6-luna', 'GPT-5.6 Luna', 0.20, 1.20, 0.02, 20),
      _cc('xai/grok-4.5', 'Grok 4.5', 2.00, 6.00, 0.50, 20),
      _cc('tencent/hy3', 'Tencent Hy3', 0.14, 0.58, 0.035, 70),
      _cc('google/gemini-3.7-flash', 'Gemini 3.7 Flash', 0.75, 3.75, 0.075, 40),
      _cc('thinkingmachines/inkling', 'Inkling', 1.00, 4.05, 0.17, 20),
    ],
  );
}

UsageStats _seedStats() => UsageStats(
      since: _now.subtract(const Duration(hours: 1)),
      totalRequests: 2,
      totalTokens: 6140,
      totalTokensIn: 900,
      totalTokensOut: 240,
      errorRequests: 1,
      avgLatencyMs: 285,
      perUser: {
        'u1': UserStats(
          userId: 'u1',
          userName: 'Alice',
          requests: 1,
          tokens: 6000,
          tokensIn: 800,
          tokensOut: 200,
          errorRequests: 0,
          avgLatencyMs: 450,
          estimatedCost: 0.014,
          monthlyBudget: 50,
          models: {
            'deepseek-v4-flash': const ModelStats(
                model: 'deepseek-v4-flash',
                requests: 1,
                tokens: 6000,
                tokensOut: 200,
                tps: 30.0),
          },
        ),
        'u2': UserStats(
          userId: 'u2',
          userName: 'Bob',
          requests: 1,
          tokens: 140,
          tokensIn: 100,
          tokensOut: 40,
          errorRequests: 1,
          avgLatencyMs: 120,
          models: {},
        ),
      },
      perModel: {
        'deepseek-v4-flash': const ModelStats(
            model: 'deepseek-v4-flash',
            requests: 1,
            tokens: 6000,
            tokensOut: 200,
            tps: 30.0),
        'glm-5.2': const ModelStats(
            model: 'glm-5.2',
            requests: 1,
            tokens: 140,
            tokensOut: 40,
            tps: 5.0),
      },
      perUserModel: {
        'u1': {
          'deepseek-v4-flash': const ModelStats(
              model: 'deepseek-v4-flash',
              requests: 1,
              tokens: 6000,
              tokensOut: 200,
              tps: 30.0),
        },
      },
    );

// ---------------------------------------------------------------------------
// Fake backend: an AppStateNotifier mutating its in-memory state (mirrors the
// real optimistic behavior) so the UI reflects every action.
// ---------------------------------------------------------------------------
class _FakeNotifier extends AppStateNotifier {
  _FakeNotifier(this._state);

  AppState _state;

  @override
  Future<AppState> build() async => _state;

  void _set(AppState s) {
    _state = s;
    state = AsyncData(s);
  }

  AppState get cur => _state;

  @override
  Future<AccountView> createAccount({
    required String name,
    required String key,
    bool enabled = true,
    ProviderKind provider = ProviderKind.opencode,
  }) async {
    final created = AccountView(
      id: 'acct-new',
      name: name,
      keyMasked: 'sk_…wxyz',
      key: key,
      enabled: enabled,
      provider: provider,
      state: 'ok',
      quota: AccountQuota(
        rolling: _win(0),
        weekly: _win(0),
        monthly: _win(0),
      ),
      cooldownUntil: _epoch,
      cooldownLimit: '',
      invalid: false,
    );
    _set(cur.copyWith(accounts: [created, ...cur.accounts]));
    return created;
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
        token: 'tok-new-xyz');
    _set(cur.copyWith(users: [created, ...cur.users]));
    return created;
  }

  @override
  Future<String> regenerateUserToken(String id) async => 'tok-new-2';

  @override
  Future<void> deleteUser(String id) async {
    _set(cur.copyWith(users: cur.users.where((u) => u.id != id).toList()));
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
    _set(cur.copyWith(
        users: cur.users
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

// ---------------------------------------------------------------------------
// Harness: real tab shell (ChoiceChip bar + IndexedStack of real tabs).
// ---------------------------------------------------------------------------
class _Shell extends StatefulWidget {
  const _Shell({required this.tabs, required this.children});

  final List<(String, IconData)> tabs;
  final List<Widget> children;

  @override
  State<_Shell> createState() => _ShellState();
}

class _ShellState extends State<_Shell> {
  int _index = 0;

  @override
  Widget build(BuildContext context) {
    return Column(
      children: [
        Padding(
          padding: const EdgeInsets.fromLTRB(12, 8, 12, 0),
          child: SingleChildScrollView(
            scrollDirection: Axis.horizontal,
            child: Row(
              children: [
                for (var i = 0; i < widget.tabs.length; i++)
                  Padding(
                    padding: const EdgeInsets.only(right: 6),
                    child: ChoiceChip(
                      label: Row(
                        mainAxisSize: MainAxisSize.min,
                        children: [
                          Icon(widget.tabs[i].$2, size: 15),
                          const SizedBox(width: 4),
                          Text(widget.tabs[i].$1),
                        ],
                      ),
                      selected: _index == i,
                      onSelected: (_) => setState(() => _index = i),
                      showCheckmark: false,
                    ),
                  ),
              ],
            ),
          ),
        ),
        const Divider(height: 1),
        Expanded(
          child: IndexedStack(index: _index, children: widget.children),
        ),
      ],
    );
  }
}

const _tabs = [
  ('Dashboard', Icons.speed_outlined),
  ('Statistics', Icons.insights_outlined),
  ('Accounts', Icons.people_outline),
  ('Routing', Icons.route_outlined),
  ('Settings', Icons.settings_outlined),
  ('Models', Icons.table_chart_outlined),
];

Widget _harness() {
  final container = ProviderContainer(overrides: [
    stateProvider.overrideWith(() => _FakeNotifier(_seedState())),
    statsProvider.overrideWith((ref, hours) async => _seedStats()),
    sidecarProvider.overrideWith((ref) => SidecarManager()),
  ]);
  addTearDown(container.dispose);
  return UncontrolledProviderScope(
    container: container,
    child: MaterialApp(
      theme: ThemeData(useMaterial3: true, brightness: Brightness.light),
      home: Scaffold(
        body: _Shell(
          tabs: _tabs,
          children: const [
            DashboardTab(onOpenSettings: _noop),
            StatisticsTab(),
            AccountsTab(),
            RoutingTab(),
            SettingsTab(),
            ModelsTab(),
          ],
        ),
      ),
    ),
  );
}

Future<void> _goto(WidgetTester tester, String tab) async {
  await tester.tap(find.text(tab));
  await tester.pumpAndSettle();
}

void _noop() {}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------
void main() {
  testWidgets('E2E: navigation — all six tabs render', (tester) async {
    await tester.binding.setSurfaceSize(const Size(1200, 900));
    await tester.binding.setSurfaceSize(const Size(1200, 900));
    await tester.pumpWidget(_harness());
    await tester.pumpAndSettle();

    for (final t in ['Dashboard', 'Statistics', 'Accounts', 'Routing', 'Settings', 'Models']) {
      expect(find.text(t), findsWidgets, reason: '$t tab should be visible');
    }
  });

  testWidgets('E2E: dashboard — quota cards + provider badge', (tester) async {
    await tester.binding.setSurfaceSize(const Size(1200, 900));
    await tester.pumpWidget(_harness());
    await tester.pumpAndSettle();

    expect(find.text('OpenCode Work'), findsOneWidget);
    expect(find.text('CC Work'), findsOneWidget);
    expect(find.text('Command Code'), findsOneWidget);
    expect(find.byType(LinearProgressIndicator), findsNWidgets(6));
    // Live line shows the most recent request (model → account).
    expect(find.textContaining('deepseek-v4-flash'), findsWidgets);
    expect(find.textContaining('CC Work'), findsWidgets);
  });

  testWidgets('E2E: accounts providers — list + add wizard', (tester) async {
    await tester.binding.setSurfaceSize(const Size(1200, 900));
    await tester.pumpWidget(_harness());
    await tester.pumpAndSettle();
    await _goto(tester, 'Accounts');

    expect(find.text('OpenCode Work'), findsOneWidget);
    expect(find.text('CC Work'), findsOneWidget);

    await tester.tap(find.text('Add account'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Command Code'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Next'));
    await tester.pumpAndSettle();
    await tester.enterText(find.byType(TextField).first, 'New CC');
    await tester.tap(find.text('Next'));
    await tester.pumpAndSettle();
    await tester.enterText(find.byType(TextField).first, 'sk-new');
    await tester.tap(find.text('Next'));
    await tester.pumpAndSettle();
    await tester.tap(find.widgetWithText(FilledButton, 'Save'));
    await tester.pumpAndSettle();

    expect(find.text('New CC'), findsOneWidget);
  });

  testWidgets('E2E: accounts users — create persists, disable, delete',
      (tester) async {
    await tester.binding.setSurfaceSize(const Size(1200, 900));
    await tester.pumpWidget(_harness());
    await tester.pumpAndSettle();
    await _goto(tester, 'Accounts');

    await tester.tap(find.text('Users'));
    await tester.pumpAndSettle();
    expect(find.text('Alice'), findsOneWidget);
    expect(find.text('Bob'), findsOneWidget);

    await tester.tap(find.text('Add user'));
    await tester.pumpAndSettle();
    await tester.enterText(find.byType(TextField).first, 'Carol');
    await tester.tap(find.text('Create'));
    await tester.pumpAndSettle();

    expect(find.text('User created — save the token'), findsOneWidget);
    expect(find.text('tok-new-xyz'), findsOneWidget);
    await tester.tap(find.text('Close'));
    await tester.pumpAndSettle();

    // REGRESSION: the user must persist after the list refresh.
    expect(find.text('Carol'), findsOneWidget,
        reason: 'created user must stay visible after refresh (disappearing-user bug)');

    // Disable Carol via her row menu (newest user is first).
    await tester.tap(find.byIcon(Icons.more_vert).first);
    await tester.pumpAndSettle();
    await tester.tap(find.text('Disable'));
    await tester.pumpAndSettle();
    expect(find.text('disabled'), findsOneWidget,
        reason: 'disabled chip should appear after disabling Carol');

    // Delete Carol via the row menu.
    await tester.tap(find.byIcon(Icons.more_vert).first);
    await tester.pumpAndSettle();
    await tester.tap(find.text('Delete'));
    await tester.pumpAndSettle();
    await tester.tap(find.widgetWithText(FilledButton, 'Delete'));
    await tester.pumpAndSettle();
    expect(find.text('Carol'), findsNothing);
  });

  testWidgets('E2E: statistics — KPIs, per-user, per-model TPS', (tester) async {
    await tester.binding.setSurfaceSize(const Size(1200, 900));
    await tester.pumpWidget(_harness());
    await tester.pumpAndSettle();
    await _goto(tester, 'Statistics');

    expect(find.text('Requests'), findsOneWidget);
    expect(find.text('Tokens'), findsOneWidget);
    expect(find.text('Errors'), findsOneWidget);
    expect(find.text('Avg latency'), findsOneWidget);
    expect(find.text('Per user'), findsOneWidget);
    expect(find.text('Alice'), findsWidgets);
    expect(find.text('Bob'), findsOneWidget);
    expect(find.text('Per model'), findsOneWidget);
    expect(find.text('30.0 tok/s'), findsOneWidget);
    expect(find.text('5.0 tok/s'), findsOneWidget);
    expect(find.text('Per user · per model'), findsOneWidget);
  });

  testWidgets('E2E: routing — rules table renders', (tester) async {
    await tester.binding.setSurfaceSize(const Size(1200, 900));
    await tester.pumpWidget(_harness());
    await tester.pumpAndSettle();
    await _goto(tester, 'Routing');

    expect(find.text('Model routing'), findsOneWidget);
    expect(find.text('Add rule'), findsOneWidget);
    expect(find.text('deepseek-v4-flash'), findsWidgets);
  });

  testWidgets('E2E: settings — fields render', (tester) async {
    await tester.binding.setSurfaceSize(const Size(1200, 900));
    await tester.pumpWidget(_harness());
    await tester.pumpAndSettle();
    await _goto(tester, 'Settings');

    expect(find.text('Quota poll interval'), findsOneWidget);
    expect(find.text('Launch at login'), findsOneWidget);
    expect(find.text('Notifications'), findsOneWidget);
  });

  testWidgets('E2E: models — best price, opencode, commandcode views',
      (tester) async {
    await tester.binding.setSurfaceSize(const Size(1200, 900));
    await tester.pumpWidget(_harness());
    await tester.pumpAndSettle();
    await _goto(tester, 'Models');

    // Default Best Price: shared models with dual OC/CC stacked prices.
    expect(find.text('DeepSeek V4 Flash'), findsOneWidget);
    expect(find.text('CC'), findsWidgets);

    // OpenCode Go view.
    await tester.tap(find.text('OpenCode Go'));
    await tester.pumpAndSettle();
    expect(find.text('deepseek-v4-flash'), findsOneWidget);
    expect(find.text('glm-5.2'), findsOneWidget);

    // Command Code view.
    await tester.tap(find.text('Command Code'));
    await tester.pumpAndSettle();
    expect(find.text('DeepSeek V4 Flash'), findsOneWidget);
    expect(find.text('GPT-5.6 Luna'), findsOneWidget);

    // Back to Best Price.
    await tester.tap(find.text('Best Price'));
    await tester.pumpAndSettle();
    expect(find.text('DeepSeek V4 Flash'), findsOneWidget);
  });
}
