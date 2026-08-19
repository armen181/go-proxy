import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';

import 'package:goproxy_app/core/models.dart';
import 'package:goproxy_app/core/providers.dart';
import 'package:goproxy_app/features/statistics/statistics_tab.dart';

UsageStats _stats() {
  return const UsageStats(
    since: null,
    totalRequests: 10,
    totalTokens: 5000,
    totalTokensIn: 4000,
    totalTokensOut: 1000,
    errorRequests: 2,
    avgLatencyMs: 350,
    perUser: {
      'u1': UserStats(
        userId: 'u1',
        userName: 'Alice',
        requests: 7,
        tokens: 3200,
        tokensIn: 2600,
        tokensOut: 600,
        errorRequests: 1,
        avgLatencyMs: 300,
        estimatedCost: 2.3,
        monthlyBudget: 10,
        models: {
          'deepseek-v4-flash': ModelStats(
              model: 'deepseek-v4-flash',
              requests: 7,
              tokens: 3200,
              tokensOut: 600,
              tps: 30.0,
              requestsPerSec: 0.35),
        },
      ),
      'u2': UserStats(
        userId: 'u2',
        userName: 'Bob',
        requests: 3,
        tokens: 1800,
        tokensOut: 400,
        errorRequests: 1,
        avgLatencyMs: 460,
        models: {},
      ),
    },
    perModel: {
      'deepseek-v4-flash': ModelStats(
        model: 'deepseek-v4-flash',
        requests: 7,
        tokens: 3200,
        tokensOut: 600,
        tps: 30.0,
      ),
      'glm-5.2': ModelStats(
        model: 'glm-5.2',
        requests: 3,
        tokens: 1800,
        tokensOut: 400,
        tps: 20.0,
      ),
    },
    perUserModel: {
      'u1': {
        'deepseek-v4-flash': ModelStats(
            model: 'deepseek-v4-flash',
            requests: 7,
            tokens: 3200,
            tokensOut: 600,
            tps: 30.0),
      },
    },
  );
}

void main() {
  Widget wrap({UsageStats? stats}) {
    final container = ProviderContainer(overrides: [
      statsProvider.overrideWith((ref, hours) async => stats ?? _stats()),
      sidecarProvider.overrideWith(
          (ref) => throw UnimplementedError('no sidecar in tests')),
    ]);
    addTearDown(container.dispose);
    return UncontrolledProviderScope(
      container: container,
      child: const MaterialApp(home: Scaffold(body: StatisticsTab())),
    );
  }

  testWidgets('Statistics tab shows KPI cards and breakdowns', (tester) async {
    await tester.pumpWidget(wrap());
    await tester.pumpAndSettle();

    // KPIs.
    expect(find.text('Requests'), findsOneWidget);
    expect(find.text('10'), findsOneWidget);
    expect(find.text('Tokens'), findsOneWidget);
    expect(find.text('5.0K'), findsOneWidget); // 5000 formatted
    expect(find.text('Errors'), findsOneWidget);
    expect(find.text('2'), findsOneWidget);
    expect(find.text('Avg latency'), findsOneWidget);
    expect(find.text('350ms'), findsOneWidget);

    // Per-user.
    expect(find.text('Per user'), findsOneWidget);
    expect(find.text('Alice'), findsWidgets);
    expect(find.text('Bob'), findsOneWidget);
    // Alice has a monthly budget → the row shows spend / budget.
    expect(find.textContaining('\$2.3 / \$10'), findsOneWidget);
    // Bob has no budget → no budget segment in his row.
    expect(find.textContaining('\$ / \$'), findsNothing);

    // Per-model with TPS.
    expect(find.text('Per model'), findsOneWidget);
    expect(find.text('deepseek-v4-flash'), findsOneWidget);
    expect(find.text('glm-5.2'), findsOneWidget);
    expect(find.text('30.0 tok/s'), findsOneWidget);
    expect(find.text('20.0 tok/s'), findsOneWidget);

    // Per-user × model (shows the user display name, not the raw id).
    expect(find.text('Per user · per model'), findsOneWidget);
    expect(find.text('Alice'), findsWidgets);
  });

  testWidgets('Statistics tab hides the aging row when counters are zero',
      (tester) async {
    await tester.pumpWidget(wrap());
    await tester.pumpAndSettle();

    expect(find.text('Tool result aging'), findsNothing);
  });

  testWidgets('Statistics tab renders the tool result aging row when nonzero',
      (tester) async {
    const stats = UsageStats(
      since: null,
      totalRequests: 10,
      totalTokens: 5000,
      errorRequests: 0,
      avgLatencyMs: 100,
      toolResultsAged: 3,
      toolResultBytesSaved: 200000,
      perUser: {},
      perModel: {},
      perUserModel: {},
    );
    await tester.pumpWidget(wrap(stats: stats));
    await tester.pumpAndSettle();

    expect(find.text('Tool result aging'), findsOneWidget);
    expect(find.textContaining('3 result(s) compacted to receipts'), findsOneWidget);
    // 200000 bytes → "195.3 KiB".
    expect(find.textContaining('195.3 KiB'), findsOneWidget);
    expect(find.textContaining('input bytes saved'), findsOneWidget);
  });
}
