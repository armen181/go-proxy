import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:goproxy_app/core/format.dart';
import 'package:goproxy_app/core/models.dart';
import 'package:goproxy_app/widgets/quota_bar.dart';

// A const epoch-ish DateTime for window resetsAt fields in tests.
final _e = DateTime(2026, 8, 17);

void main() {
  group('quotaLevel color semantics (ARCHITECTURE.md §6.2)', () {
    test('<80% is green (low)', () {
      expect(quotaLevel(0, 'ok'), QuotaLevel.low);
      expect(quotaLevel(43, 'ok'), QuotaLevel.low);
      expect(quotaLevel(79.9, 'ok'), QuotaLevel.low);
    });

    test('80–98% is amber (warn)', () {
      expect(quotaLevel(80, 'ok'), QuotaLevel.warn);
      expect(quotaLevel(90.5, 'ok'), QuotaLevel.warn);
      expect(quotaLevel(97.9, 'ok'), QuotaLevel.warn);
    });

    test('≥98% is red (high)', () {
      expect(quotaLevel(98, 'ok'), QuotaLevel.high);
      expect(quotaLevel(99, 'ok'), QuotaLevel.high);
      expect(quotaLevel(100, 'ok'), QuotaLevel.high);
    });

    test('rate-limited status is red regardless of percent', () {
      expect(quotaLevel(20, 'rate-limited'), QuotaLevel.high);
      expect(quotaLevel(0, 'rate-limited'), QuotaLevel.high);
    });
  });

  group('QuotaBar widget', () {
    Future<void> pumpBar(WidgetTester tester, QuotaWindow window) async {
      await tester.pumpWidget(MaterialApp(
        home: Scaffold(
          body: QuotaBar(window: window, name: WindowName.rolling),
        ),
      ));
    }

    testWidgets('renders percent, dollar estimate and countdown', (tester) async {
      final resetsAt = DateTime.now().add(const Duration(hours: 2, minutes: 40));
      final window = QuotaWindow(status: 'ok', percent: 43, resetsAt: resetsAt);
      await pumpBar(tester, window);

      expect(find.text('43%'), findsOneWidget);
      // $5.2/$12 estimate (43% of $12)
      expect(find.textContaining('\$5.2/\$12'), findsOneWidget);
      // countdown label
      expect(find.textContaining('resets in 2h'), findsOneWidget);
    });

    testWidgets('bar color semantics: green below 80%', (tester) async {
      await pumpBar(
        tester,
        QuotaWindow(status: 'ok', percent: 50, resetsAt: DateTime.now().add(const Duration(hours: 1))),
      );
      final progress = tester.widget<LinearProgressIndicator>(
        find.byType(LinearProgressIndicator),
      );
      expect(progress.valueColor!.value, Colors.green);
    });

    testWidgets('bar color semantics: amber at 90%', (tester) async {
      await pumpBar(
        tester,
        QuotaWindow(status: 'ok', percent: 90, resetsAt: DateTime.now().add(const Duration(hours: 1))),
      );
      final progress = tester.widget<LinearProgressIndicator>(
        find.byType(LinearProgressIndicator),
      );
      expect(progress.valueColor!.value, Colors.amber.shade700);
    });

    testWidgets('bar color semantics: red at 100% / rate-limited', (tester) async {
      await pumpBar(
        tester,
        QuotaWindow(status: 'rate-limited', percent: 100, resetsAt: DateTime.now().add(const Duration(hours: 1))),
      );
      final progress = tester.widget<LinearProgressIndicator>(
        find.byType(LinearProgressIndicator),
      );
      expect(progress.valueColor!.value, Colors.red);
    });
  });

  group('formatCountdown', () {
    final now = DateTime(2026, 8, 16, 12, 0);

    test('minutes only under an hour', () {
      final t = now.add(const Duration(minutes: 40));
      expect(formatCountdown(t, now: now), 'resets in 40m');
    });

    test('hours + minutes under a day', () {
      final t = now.add(const Duration(hours: 2, minutes: 40));
      expect(formatCountdown(t, now: now), 'resets in 2h 40m');
    });

    test('whole hours drop the minutes', () {
      final t = now.add(const Duration(hours: 3));
      expect(formatCountdown(t, now: now), 'resets in 3h');
    });

    test('weekday + time between 1 and 7 days', () {
      // 2026-08-16 is a Monday; +2 days 12h = Wednesday 00:00.
      final t = now.add(const Duration(days: 2, hours: 12));
      expect(formatCountdown(t, now: now), contains('resets '));
      expect(formatCountdown(t, now: now), contains('Wed'));
    });

    test('days beyond a week', () {
      final t = now.add(const Duration(days: 9));
      expect(formatCountdown(t, now: now), 'resets in 9d');
    });

    test('zero/past resets now', () {
      expect(formatCountdown(DateTime(2026, 1, 1), now: now), 'resets now');
      expect(
        formatCountdown(DateTime.fromMillisecondsSinceEpoch(0), now: now),
        'resets soon',
      );
    });
  });

  group('dollarEstimate', () {
    test('null when percent unknown', () {
      expect(
        dollarEstimate(QuotaWindow(status: 'ok', percent: 0, resetsAt: DateTime.fromMillisecondsSinceEpoch(0)), WindowName.monthly),
        isNull,
      );
    });

    test(r'rolling 43% → $5.2/$12', () {
      final w = QuotaWindow(status: 'ok', percent: 43, resetsAt: DateTime.fromMillisecondsSinceEpoch(0));
      expect(dollarEstimate(w, WindowName.rolling), r'$5.2/$12');
    });

    test(r'monthly 92% → $55.2/$60', () {
      final w = QuotaWindow(status: 'ok', percent: 92, resetsAt: DateTime.fromMillisecondsSinceEpoch(0));
      expect(dollarEstimate(w, WindowName.monthly), r'$55.2/$60');
    });
  });
  group('QuotaWindow allowance (CommandCode caps)', () {
    test('effectiveAllowance uses upstream allowance when present', () {
      final w = QuotaWindow(
          status: 'ok', percent: 10.6, resetsAt: _e, allowance: 35);
      expect(w.effectiveAllowance(WindowName.weekly), 35);
    });

    test('effectiveAllowance falls back to built-in defaults', () {
      final w = QuotaWindow(status: 'ok', percent: 5, resetsAt: _e);
      expect(w.effectiveAllowance(WindowName.rolling), 12);
      expect(w.effectiveAllowance(WindowName.weekly), 30);
      expect(w.effectiveAllowance(WindowName.monthly), 60);
    });

    test('dollarEstimate uses the upstream allowance', () {
      final w = QuotaWindow(
          status: 'ok', percent: 10.6, resetsAt: _e, allowance: 35);
      expect(dollarEstimate(w, WindowName.weekly), r'$3.7/$35');
    });
  });
}
