import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';

import 'package:goproxy_app/core/api_client.dart';
import 'package:goproxy_app/core/models.dart';
import 'package:goproxy_app/core/providers.dart';
import 'package:goproxy_app/features/statistics/statistics_tab.dart';
import 'package:goproxy_app/widgets/token_chart.dart';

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

UserTimeSeries _series() => UserTimeSeries(
      userId: 'u1',
      userName: 'Alice',
      models: const ['deepseek-v4-flash', 'glm-5.2'],
      buckets: [
        TimeSeriesBucket(
            time: DateTime.now().subtract(const Duration(minutes: 20)),
            input: 1000,
            output: 200,
            cache: 5000),
        TimeSeriesBucket(
            time: DateTime.now().subtract(const Duration(minutes: 10)),
            input: 800,
            output: 150,
            cache: 4000),
        TimeSeriesBucket(
            time: DateTime.now(), input: 500, output: 100, cache: 3000),
      ],
    );

void main() {
  Widget wrap() {
    final container = ProviderContainer(overrides: [
      statsProvider.overrideWith((ref, hours) async => _stats()),
      sidecarProvider.overrideWith(
          (ref) => throw UnimplementedError('no sidecar in tests')),
      adminClientProvider.overrideWith((ref) => _FakeApi()),
    ]);
    addTearDown(container.dispose);
    return UncontrolledProviderScope(
      container: container,
      child: const MaterialApp(home: Scaffold(body: StatisticsTab())),
    );
  }

  testWidgets('Statistics: tapping a user opens the usage chart popup',
      (tester) async {
    await tester.pumpWidget(wrap());
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 50));

    // Tap the Alice row.
    await tester.tap(find.text('Alice'));
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 100));
    await tester.pump(const Duration(milliseconds: 100));

    // Popup with the chart + model filter.
    expect(find.text('Alice — usage'), findsOneWidget);
    expect(find.byType(TokenChart), findsOneWidget);
    expect(find.text('All models'), findsOneWidget);
    expect(find.text('deepseek-v4-flash'), findsOneWidget);
    expect(find.text('glm-5.2'), findsOneWidget);
    // Legend.
    expect(find.text('Input'), findsOneWidget);
    expect(find.text('Output'), findsOneWidget);
    expect(find.text('Cache read'), findsOneWidget);

    // Filter to a single model and confirm the popup stays.
    await tester.tap(find.text('glm-5.2'));
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 100));
    expect(find.byType(TokenChart), findsOneWidget);
  });
}

class _FakeApi implements AdminApiClient {
  // The popup only needs getStatsTimeseries; the rest can throw.
  @override
  Future<UserTimeSeries> getStatsTimeseries({
    required String userId,
    String model = '',
    int hours = 24,
    String bucket = '5m',
  }) async {
    return _series();
  }

  @override
  dynamic noSuchMethod(Invocation invocation) =>
      throw UnimplementedError('${invocation.memberName} not stubbed');
}
