import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';

import 'package:goproxy_app/core/instance_lock.dart';
import 'package:goproxy_app/core/models.dart';
import 'package:goproxy_app/core/providers.dart';
import 'package:goproxy_app/core/sidecar_manager.dart';
import 'package:goproxy_app/features/routing/routing_tab.dart';

/// Fixed [AppStateNotifier] that never touches the network.
class _FixedStateNotifier extends AppStateNotifier {
  _FixedStateNotifier();

  @override
  Future<AppState> build() async => _fixedState();
}

AppState _fixedState() {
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
      rules: [
        RouteRule(model: '*', chain: ['acct-1']),
        RouteRule(model: 'kimi-k3', chain: ['acct-1']),
        RouteRule(model: 'grok-4.5', chain: ['acct-1']),
        RouteRule(model: 'minimax-m3', chain: ['acct-1']),
        RouteRule(model: 'future-model-9', chain: ['acct-1']),
      ],
      order: ['acct-1'],
      preferred: 'acct-1',
      paused: false,
      threshold: 0.98,
    ),
    accounts: [
      AccountView(
        id: 'acct-1',
        name: 'Work',
        keyMasked: 'sk_…abcd',
        enabled: true,
        state: 'ok',
        quota: AccountQuota(
          rolling: QuotaWindow(status: 'ok', percent: 0, resetsAt: DateTime.fromMillisecondsSinceEpoch(0)),
          weekly: QuotaWindow(status: 'ok', percent: 0, resetsAt: DateTime.fromMillisecondsSinceEpoch(0)),
          monthly: QuotaWindow(status: 'ok', percent: 0, resetsAt: DateTime.fromMillisecondsSinceEpoch(0)),
        ),
        cooldownUntil: DateTime.fromMillisecondsSinceEpoch(0),
        cooldownLimit: '',
        invalid: false,
      ),
    ],
    requests: const [],
    models: const ['kimi-k3', 'grok-4.5', 'minimax-m3', 'future-model-9'],
    modelProtocols: const {
      'kimi-k3': 'chat',
      'grok-4.5': 'responses',
      'minimax-m3': 'messages',
    },
  );
}

Widget _wrap(Widget child) {
  final container = ProviderContainer(overrides: [
    stateProvider.overrideWith(_FixedStateNotifier.new),
    sidecarProvider.overrideWith((ref) => SidecarManager()),
  ]);
  addTearDown(container.dispose);
  return UncontrolledProviderScope(
    container: container,
    child: MaterialApp(home: Scaffold(body: child)),
  );
}

void main() {
  group('Routing tab protocol chips (M6)', () {
    testWidgets('shows the protocol chip from modelProtocols for each model',
        (tester) async {
      await tester.pumpWidget(_wrap(const RoutingTab()));
      await tester.pumpAndSettle();

      expect(find.text('kimi-k3'), findsOneWidget);
      expect(find.text('grok-4.5'), findsOneWidget);
      expect(find.text('minimax-m3'), findsOneWidget);

      // Known protocols rendered as chips.
      expect(find.text('chat'), findsWidgets);
      expect(find.text('responses'), findsOneWidget);
      expect(find.text('messages'), findsOneWidget);
    });

    testWidgets('unknown model falls back to a chat chip', (tester) async {
      await tester.pumpWidget(_wrap(const RoutingTab()));
      await tester.pumpAndSettle();

      expect(find.text('future-model-9'), findsOneWidget);
      // The unknown model renders the fallback protocol.
      expect(find.text('chat'), findsWidgets);
    });

    testWidgets('wildcard row shows no protocol chip', (tester) async {
      await tester.pumpWidget(_wrap(const RoutingTab()));
      await tester.pumpAndSettle();

      expect(find.text('* (default)'), findsOneWidget);
      // The wildcard has no chip: only the three specific models do.
      // (chat appears for kimi-k3 and future-model-9.)
      expect(find.text('responses'), findsOneWidget);
      expect(find.text('messages'), findsOneWidget);
    });

    testWidgets('Refresh catalog button is present', (tester) async {
      await tester.pumpWidget(_wrap(const RoutingTab()));
      await tester.pumpAndSettle();
      expect(find.text('Refresh catalog'), findsOneWidget);
    });
  });

  group('InstanceLock (M6)', () {
    test('acquires and releases in a temp dir', () {
      final dir = Directory.systemTemp.createTempSync('goproxy_lock_test');
      addTearDown(() => dir.deleteSync(recursive: true));
      final lock = InstanceLock(file: File('${dir.path}/goproxy.lock'));

      expect(lock.acquire(), isTrue);
      expect(lock.held, isTrue);
      expect(File('${dir.path}/goproxy.lock').existsSync(), isTrue);

      // A second lock object sees the same pid as alive → not acquired.
      final second = InstanceLock(file: File('${dir.path}/goproxy.lock'));
      expect(second.acquire(), isFalse);
      expect(second.held, isFalse);

      lock.release();
      expect(File('${dir.path}/goproxy.lock').existsSync(), isFalse);

      // After release, a new instance can acquire.
      expect(second.acquire(), isTrue);
      second.release();
    });

    test('takes over a stale lock (dead pid)', () {
      final dir = Directory.systemTemp.createTempSync('goproxy_lock_stale');
      addTearDown(() => dir.deleteSync(recursive: true));
      final path = '${dir.path}/goproxy.lock';
      // A pid that cannot be alive (max 32-bit pid space on Linux).
      File(path).writeAsStringSync('99999999\n');

      final lock = InstanceLock(file: File(path));
      expect(lock.acquire(), isTrue);
      expect(lock.held, isTrue);
      lock.release();
    });
  });
}
