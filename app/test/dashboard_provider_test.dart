import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';

import 'package:goproxy_app/core/models.dart';
import 'package:goproxy_app/core/providers.dart';
import 'package:goproxy_app/features/dashboard/dashboard_tab.dart';

class _FakeStateNotifier extends AppStateNotifier {
  _FakeStateNotifier(this.accounts);

  final List<AccountView> accounts;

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
      accounts: accounts,
      requests: [
        RequestRecord(
          time: DateTime.fromMillisecondsSinceEpoch(0),
          model: 'deepseek-v4-flash',
          accountId: 'a1',
          status: 200,
          latencyMs: 100,
          tokens: const Tokens(input: 100, output: 50, total: 150),
          estimatedCost: 0.03,
        ),
      ],
      models: const [],
      modelProtocols: const {},
    );
  }
}

final _epoch = DateTime.fromMillisecondsSinceEpoch(0);

QuotaWindow _win(double pct) =>
    QuotaWindow(status: 'ok', percent: pct, resetsAt: _epoch);

AccountView _acct(String id, String name, ProviderKind provider) {
  return AccountView(
    id: id,
    name: name,
    keyMasked: 'sk_…abcd',
    enabled: true,
    provider: provider,
    state: 'ok',
    quota: AccountQuota(
      rolling: _win(25),
      weekly: _win(10),
      monthly: _win(40),
    ),
    cooldownUntil: _epoch,
    cooldownLimit: '',
    invalid: false,
  );
}

void main() {
  Widget wrap(List<AccountView> accounts) {
    final container = ProviderContainer(
      overrides: [
        stateProvider.overrideWith(() => _FakeStateNotifier(accounts)),
        sidecarProvider.overrideWith(
            (ref) => throw UnimplementedError('no sidecar in tests')),
      ],
    );
    addTearDown(container.dispose);
    return UncontrolledProviderScope(
      container: container,
      child: const MaterialApp(
        home: Scaffold(body: DashboardTab(onOpenSettings: _noop)),
      ),
    );
  }

  testWidgets('Command Code account shows the provider badge',
      (tester) async {
    await tester.pumpWidget(wrap([
      _acct('a1', 'OpenCode', ProviderKind.opencode),
      _acct('a2', 'CC Work', ProviderKind.commandcode),
    ]));
    await tester.pumpAndSettle();

    expect(find.text('OpenCode'), findsOneWidget);
    expect(find.text('CC Work'), findsOneWidget);
    // The commandcode account carries the badge; the opencode one does not.
    expect(find.text('Command Code'), findsOneWidget);
    // Quota bars render (three per account → six total).
    expect(find.byType(LinearProgressIndicator), findsNWidgets(6));
  });

  testWidgets('Empty dashboard still renders', (tester) async {
    await tester.pumpWidget(wrap([]));
    await tester.pumpAndSettle();
    expect(
      find.textContaining('add your first OpenCode Go key'),
      findsOneWidget,
    );
  });

  testWidgets('Live line shows the estimated cost of the latest request',
      (tester) async {
    await tester.pumpWidget(wrap([
      _acct('a1', 'OpenCode', ProviderKind.opencode),
    ]));
    await tester.pumpAndSettle();

    // The fixture request carries estimatedCost 0.03 → the live line appends
    // "· $0.03".
    expect(find.textContaining('\$0.03'), findsOneWidget);
    expect(find.textContaining('deepseek-v4-flash'), findsOneWidget);
  });
}

void _noop() {}
