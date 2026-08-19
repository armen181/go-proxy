import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';

import 'package:goproxy_app/core/api_client.dart';
import 'package:goproxy_app/core/models.dart';
import 'package:goproxy_app/core/providers.dart';
import 'package:goproxy_app/features/dashboard/dashboard_tab.dart';

class _FakeStateNotifier extends AppStateNotifier {
  _FakeStateNotifier(this.requests);

  final List<RequestRecord> requests;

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
      requests: requests,
      models: const [],
    );
  }
}

RequestRecord _rec({
  String model = 'deepseek-v4-flash',
  String accountId = 'a1',
  int status = 200,
  bool mirrored = false,
  bool captured = false,
  String replayId = '',
  String id = '',
  int visionReads = 0,
  String visionEngine = '',
}) {
  return RequestRecord(
    time: DateTime.fromMillisecondsSinceEpoch(0),
    model: model,
    accountId: accountId,
    status: status,
    latencyMs: 100,
    mirrored: mirrored,
    captured: captured,
    replayId: replayId,
    id: id,
    visionReads: visionReads,
    visionEngine: visionEngine,
  );
}

/// Records replay calls and returns a canned summary.
class _FakeApi implements AdminApiClient {
  final List<String> replayed = [];

  @override
  Future<Map<String, dynamic>> replayRequest(String id) async {
    replayed.add(id);
    return {'ok': true, 'id': id, 'replayId': id, 'status': 200, 'model': 'm', 'latencyMs': 12};
  }

  @override
  Future<List<RequestRecord>> getRequests({int n = 50}) async => [];

  @override
  dynamic noSuchMethod(Invocation invocation) =>
      throw UnimplementedError('${invocation.memberName} not stubbed');
}

void main() {
  Widget wrap(List<RequestRecord> requests, _FakeApi api) {
    final container = ProviderContainer(
      overrides: [
        stateProvider.overrideWith(() => _FakeStateNotifier(requests)),
        adminClientProvider.overrideWith((ref) => api),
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

  testWidgets('Request log shows the mirror badge and replay button',
      (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(wrap([
      _rec(mirrored: true, captured: true, id: 'req-1'),
    ], api));
    await tester.pumpAndSettle();

    // Open the request log dialog via the live line.
    await tester.tap(find.textContaining('deepseek-v4-flash'));
    await tester.pumpAndSettle();

    expect(find.text('Request log'), findsOneWidget);
    expect(find.text('mirror'), findsOneWidget);
    // The captured request offers a Replay button.
    expect(find.text('Replay'), findsOneWidget);

    // Tapping Replay calls the admin API and shows a snackbar.
    await tester.tap(find.text('Replay'));
    await tester.pumpAndSettle();
    expect(api.replayed, hasLength(1));
    expect(find.textContaining('Replayed deepseek-v4-flash'), findsOneWidget);
  });

  testWidgets('Request log shows replay badge for replayed records',
      (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(wrap([
      _rec(replayId: 'orig-1'),
    ], api));
    await tester.pumpAndSettle();

    await tester.tap(find.textContaining('deepseek-v4-flash'));
    await tester.pumpAndSettle();

    expect(find.text('replay'), findsOneWidget);
    // A replay is not itself captured, so no Replay button.
    expect(find.text('Replay'), findsNothing);
  });

  testWidgets('Request log without captured bodies has no Replay button',
      (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(wrap([
      _rec(),
    ], api));
    await tester.pumpAndSettle();

    await tester.tap(find.textContaining('deepseek-v4-flash'));
    await tester.pumpAndSettle();

    expect(find.text('Replay'), findsNothing);
    expect(find.text('mirror'), findsNothing);
    expect(find.text('replay'), findsNothing);
  });

  testWidgets('Request log shows the vision badge with the engine tooltip '
      'for bridged turns', (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(wrap([
      _rec(visionReads: 2, visionEngine: 'acct-luna'),
    ], api));
    await tester.pumpAndSettle();

    await tester.tap(find.textContaining('deepseek-v4-flash'));
    await tester.pumpAndSettle();

    expect(find.text('vision'), findsOneWidget);
    expect(
      find.byTooltip('Image read by acct-luna'),
      findsOneWidget,
    );
  });

  testWidgets('Request log shows no vision badge for non-bridged turns',
      (tester) async {
    final api = _FakeApi();
    await tester.pumpWidget(wrap([
      _rec(),
    ], api));
    await tester.pumpAndSettle();

    await tester.tap(find.textContaining('deepseek-v4-flash'));
    await tester.pumpAndSettle();

    expect(find.text('vision'), findsNothing);
  });
}

void _noop() {}
