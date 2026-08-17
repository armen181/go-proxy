import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';

import 'package:goproxy_app/core/models.dart';
import 'package:goproxy_app/core/providers.dart';
import 'package:goproxy_app/features/statistics/statistics_tab.dart';

UsageStats _stats() => UsageStats(
      totalRequests: 10,
      totalTokens: 5000,
      errorRequests: 2,
      avgLatencyMs: 350,
      perUser: const {
        'u1': UserStats(
            userId: 'u1', userName: 'Alice', requests: 7, tokens: 3200),
        'u2': UserStats(
            userId: 'u2', userName: 'Bob', requests: 3, tokens: 1800),
      },
      perModel: const {},
      perUserModel: const {},
    );

List<RequestRecord> _errorRequests() => [
      RequestRecord(
        time: DateTime.now().subtract(const Duration(minutes: 1)),
        model: 'glm-5.2',
        provider: 'opencode',
        userId: 'u2',
        userName: 'Bob',
        status: 429,
        latencyMs: 120,
        error: 'GoUsageLimitError: monthly limit reached',
      ),
      RequestRecord(
        time: DateTime.now().subtract(const Duration(seconds: 30)),
        model: 'deepseek/deepseek-v4-flash',
        provider: 'commandcode',
        userId: 'u1',
        userName: 'Alice',
        status: 403,
        latencyMs: 90,
        error: 'insufficient credits',
      ),
    ];

void main() {
  Widget wrap() {
    final container = ProviderContainer(overrides: [
      statsProvider.overrideWith((ref, hours) async => _stats()),
      recentRequestsProvider.overrideWith((ref) async => _errorRequests()),
      sidecarProvider.overrideWith(
          (ref) => throw UnimplementedError('no sidecar in tests')),
    ]);
    addTearDown(container.dispose);
    return UncontrolledProviderScope(
      container: container,
      child: const MaterialApp(home: Scaffold(body: StatisticsTab())),
    );
  }

  testWidgets('Statistics: tapping Errors card opens the error log popup',
      (tester) async {
    await tester.pumpWidget(wrap());
    await tester.pumpAndSettle();

    // Tap the Errors KPI card.
    await tester.tap(find.text('Errors'));
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 50));
    await tester.pump(const Duration(milliseconds: 50));
    await tester.pump(const Duration(milliseconds: 50));

    // Error log dialog with both errors, including provider + user + message.
    expect(find.text('Error log'), findsOneWidget);
    expect(find.text('glm-5.2 · OpenCode Go'), findsOneWidget);
    expect(find.textContaining('GoUsageLimitError: monthly limit reached'),
        findsOneWidget);
    expect(find.textContaining('Bob'), findsWidgets);
    expect(find.text('deepseek/deepseek-v4-flash · Command Code'), findsOneWidget);
    expect(find.textContaining('insufficient credits'), findsOneWidget);

    await tester.tap(find.text('Close'));
    await tester.pumpAndSettle();
    expect(find.text('Error log'), findsNothing);
  });
}
