import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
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

AppState _fixedState({String metricsPath = '/api/metrics'}) {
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
    models: const ['kimi-k3'],
    metricsPath: metricsPath,
  );
}

class _FakeApi implements AdminApiClient {
  @override
  dynamic noSuchMethod(Invocation invocation) =>
      throw UnimplementedError('${invocation.memberName} not stubbed');
}

/// A SidecarManager whose token is a fixed value (simulates the real
/// handoff) — the Settings tab reads `sidecar.token` to build the URL.
class _FakeSidecar extends SidecarManager {
  _FakeSidecar(this.fixedToken);

  final String fixedToken;

  @override
  String? get token => fixedToken;
}

Widget _wrap({String? adminToken}) {
  final container = ProviderContainer(overrides: [
    stateProvider.overrideWith(_FixedStateNotifier.new),
    sidecarProvider.overrideWith((ref) => _FakeSidecar(adminToken ?? '')),
    adminClientProvider.overrideWith((ref) => _FakeApi()),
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
  testWidgets('Observability section renders endpoint + scrape example',
      (tester) async {
    await tester.pumpWidget(_wrap(adminToken: null));
    await tester.pumpAndSettle();

    await _scrollTo(tester, find.text('Observability'));

    expect(find.text('Observability'), findsOneWidget);
    expect(find.text('Metrics endpoint'), findsOneWidget);
    // Without a token the URL is the plain path.
    expect(find.text('http://127.0.0.1:4881/api/metrics'), findsOneWidget);
    // Scrape example block renders.
    expect(find.textContaining('scrape_configs:'), findsOneWidget);
    expect(find.textContaining('job_name: goproxy'), findsOneWidget);
    expect(find.textContaining('127.0.0.1:4881'), findsWidgets);
  });

  testWidgets('Metrics URL includes the admin token when known',
      (tester) async {
    await tester.pumpWidget(_wrap(adminToken: 'secret-token-abc'));
    await tester.pumpAndSettle();

    await _scrollTo(tester, find.text('Metrics endpoint'));

    expect(find.text('http://127.0.0.1:4881/api/metrics?token=secret-token-abc'),
        findsOneWidget);
  });

  testWidgets('Copy button copies the URL to the clipboard and confirms',
      (tester) async {
    String? copied;
    TestWidgetsFlutterBinding.ensureInitialized();
    // Route Clipboard.setData into a local capture instead of the platform.
    tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
        SystemChannels.platform, (call) async {
      if (call.method == 'Clipboard.setData') {
        copied = (call.arguments as Map)['text'] as String?;
      }
      return null;
    });

    await tester.pumpWidget(_wrap(adminToken: 'token-xyz'));
    await tester.pumpAndSettle();
    await _scrollTo(tester, find.text('Metrics endpoint'));

    await tester.tap(find.byIcon(Icons.copy));
    await tester.pumpAndSettle();

    expect(copied, 'http://127.0.0.1:4881/api/metrics?token=token-xyz');
    expect(find.textContaining('Metrics URL copied'), findsOneWidget);

    tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
        SystemChannels.platform, null);
  });
}
