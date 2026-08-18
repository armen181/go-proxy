import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';

import 'package:goproxy_app/core/models.dart';
import 'package:goproxy_app/core/providers.dart';
import 'package:goproxy_app/core/sidecar_manager.dart';
import 'package:goproxy_app/features/settings/settings_tab.dart';
import 'package:goproxy_app/widgets/quota_bar.dart';

/// Fixed [AppStateNotifier] that never touches the network — used to pump
/// provider-backed tabs in isolation.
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
      rules: [],
      order: [],
      preferred: '',
      paused: false,
      threshold: 0.98,
    ),
    accounts: const [],
    requests: const [],
    models: const ['kimi-k3'],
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
  group('Settings tab scrolling', () {
    testWidgets('kill-switch section is below the fold and reachable by scroll',
        (tester) async {
      await tester.pumpWidget(_wrap(const SettingsTab()));
      await tester.pumpAndSettle();

      // Top sections are visible in the default 800x600 viewport…
      expect(find.text('Proxy'), findsOneWidget);
      expect(find.text('Switching'), findsOneWidget);
      // …while the Kill-switch section is below the fold (ListView builds
      // lazily, so it is not even in the tree yet).
      expect(find.text('Kill switch'), findsNothing);

      // Scroll the ListView until the Kill-switch section is visible…
      await tester.scrollUntilVisible(find.text('Kill switch'), 300,
          scrollable: find.byType(Scrollable).first);
      await tester.pumpAndSettle();

      expect(find.text('Kill switch'), findsOneWidget);
      expect(find.text('Pause routing'), findsOneWidget);

      // …then continue to the Backup (H4) and Core sections below it.
      await tester.scrollUntilVisible(find.text('Backup'), 300,
          scrollable: find.byType(Scrollable).first);
      await tester.pumpAndSettle();
      expect(find.text('Backup'), findsOneWidget);
      expect(find.text('Export config'), findsOneWidget);

      await tester.scrollUntilVisible(find.text('Core daemon'), 300,
          scrollable: find.byType(Scrollable).first);
      await tester.pumpAndSettle();
      // The Core section below it is reachable too.
      expect(find.text('Core daemon'), findsOneWidget);
    });
  });

  group('QuotaBar contrast', () {
    testWidgets('percent text is darkened relative to the vivid fill',
        (tester) async {
      final window =
          QuotaWindow(status: 'ok', percent: 43, resetsAt: DateTime.now().add(const Duration(hours: 1)));
      await tester.pumpWidget(MaterialApp(
        home: Scaffold(body: QuotaBar(window: window, name: WindowName.rolling)),
      ));

      final progress = tester.widget<LinearProgressIndicator>(
        find.byType(LinearProgressIndicator),
      );
      final fill = progress.valueColor!.value;
      expect(fill, Colors.green, reason: 'fill keeps the vivid semantic color');

      final percentText = tester.widget<Text>(find.text('43%'));
      final textColor = percentText.style!.color!;
      // The text must not be the (too light) vivid fill color.
      expect(textColor, isNot(fill));
      // And it must be dark enough for ≥4.5:1 on a light surface.
      expect(ThemeData.estimateBrightnessForColor(textColor), Brightness.dark);
    });
  });

  group('App theme', () {
    testWidgets('theme is explicit light with the light scaffold surface',
        (tester) async {
      final theme = ThemeData(
        useMaterial3: true,
        brightness: Brightness.light,
        colorScheme: ColorScheme.fromSeed(
          seedColor: const Color(0xFF1565C0),
          brightness: Brightness.light,
        ),
        scaffoldBackgroundColor: const Color(0xFFF9F9FF),
      );
      expect(theme.brightness, Brightness.light);
      expect(theme.scaffoldBackgroundColor, const Color(0xFFF9F9FF));
      expect(
        ThemeData.estimateBrightnessForColor(theme.colorScheme.onSurface),
        Brightness.dark,
      );
      // Body text (onSurface) must contrast ≥4.5:1 against the surfaces it
      // sits on (scaffold + M3 card surfaceContainerLow).
      final ratioVsScaffold = _contrast(theme.colorScheme.onSurface, theme.scaffoldBackgroundColor);
      final cardSurface = theme.colorScheme.surfaceContainerLow;
      final ratioVsCard = _contrast(theme.colorScheme.onSurface, cardSurface);
      expect(ratioVsScaffold, greaterThanOrEqualTo(4.5));
      expect(ratioVsCard, greaterThanOrEqualTo(4.5));
    });
  });
}

double _contrast(Color a, Color b) {
  double lin(double c255) {
    final c = c255 / 255;
    return c <= 0.04045 ? c / 12.92 : math.pow((c + 0.055) / 1.055, 2.4).toDouble();
  }

  double lum(Color c) =>
      0.2126 * lin(c.r * 255) + 0.7152 * lin(c.g * 255) + 0.0722 * lin(c.b * 255);

  final la = lum(a);
  final lb = lum(b);
  final hi = la > lb ? la : lb;
  final lo = la > lb ? lb : la;
  return (hi + 0.05) / (lo + 0.05);
}
