import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:goproxy_app/core/models.dart';
import 'package:goproxy_app/core/providers.dart';
import 'package:goproxy_app/core/sidecar_manager.dart';
import 'package:goproxy_app/features/models/models_tab.dart';

class _N extends AppStateNotifier {
  _N(this.s);
  final AppState s;
  @override
  Future<AppState> build() async => s;
}

AppState _realState() {
  final models = [
    'deepseek-v4-flash','deepseek-v4-pro','glm-5','glm-5.1','glm-5.2','glm-5.3',
    'gpt-5.6-luna','grok-4.5','hy3','hy3-preview','kimi-k2.5','kimi-k2.6',
    'kimi-k2.7-code','kimi-k3','mimo-v2-omni','mimo-v2-pro','mimo-v2.5',
    'mimo-v2.5-pro','minimax-m2.5','minimax-m2.7','minimax-m3','qwen3.5-plus',
    'qwen3.6-plus','qwen3.7-max','qwen3.7-plus','qwen3.8-max',
  ];
  final prices = <String, ModelPrice>{};
  final flat = {
    'deepseek-v4-flash': [0.22, 0.66, 0.007, 15.0],
    'deepseek-v4-pro': [0.435, 0.87, 0.0036, 15.0],
    'glm-5.1': [1.4, 4.4, 0.26, 60.0],
    'glm-5.2': [1.4, 4.4, 0.26, 60.0],
    'glm-5.3': [1.4, 4.4, 0.26, 15.0],
    'gpt-5.6-luna': [0.2, 1.2, 0.02, 15.0],
    'grok-4.5': [2.0, 6.0, 0.30, 15.0],
    'hy3': [0.14, 0.58, 0.035, 60.0],
    'kimi-k2.5': [0.95, 4.0, 0.16, 60.0],
    'kimi-k2.6': [0.95, 4.0, 0.16, 60.0],
    'kimi-k2.7-code': [0.95, 4.0, 0.19, 60.0],
    'kimi-k3': [3.0, 15.0, 0.30, 15.0],
    'mimo-v2.5': [0.14, 0.28, 0.0028, 60.0],
    'mimo-v2.5-pro': [0.435, 0.87, 0.0036, 15.0],
    'minimax-m2.5': [0.3, 1.2, 0.06, 60.0],
    'minimax-m2.7': [0.3, 1.2, 0.06, 60.0],
    'minimax-m3': [0.3, 1.2, 0.06, 60.0],
    'qwen3.6-plus': [0.5, 3.0, 0.05, 60.0],
    'qwen3.7-max': [2.5, 7.5, 0.5, 60.0],
    'qwen3.7-plus': [0.4, 1.6, 0.04, 60.0],
    'qwen3.8-max': [2.0, 6.0, 0.25, 15.0],
  };
  flat.forEach((m, v) {
    prices[m] = ModelPrice(model: m, input: v[0], output: v[1], cacheRead: v[2], cacheWrite: 0, u: v[3]);
  });
  // Real GOAT catalog entries (subset needed for the check).
  CommandCatalogEntry cc(String slug, String name, double i, double o, double c, double m) =>
      CommandCatalogEntry(slug: slug, name: name, input: i, output: o, cacheRead: c, monthly: m);
  final commandCatalog = [
    cc('zai/glm-5.3', 'GLM-5.3', 1.4, 4.4, 0.26, 20),
    cc('alibaba/qwen3.8-max', 'Qwen 3.8 Max', 2.0, 6.0, 0.25, 20),
    cc('deepseek/deepseek-v4-flash', 'DeepSeek V4 Flash', 0.22, 0.66, 0.007, 60),
    cc('alibaba/qwen3.7-flash', 'Qwen 3.7 Flash', 0.03, 0.13, 0.006, 20),
    cc('moonshotai/kimi-k3', 'Kimi K3', 3.0, 15.0, 0.30, 20),
    cc('gpt-5.6-luna', 'GPT-5.6 Luna', 0.2, 1.2, 0.02, 20),
    cc('xai/grok-4.5', 'Grok 4.5', 2.0, 6.0, 0.50, 20),
    cc('tencent/hy3', 'Tencent Hy3', 0.14, 0.58, 0.035, 70),
    cc('zai/glm-5.2', 'GLM-5.2', 1.4, 4.4, 0.26, 70),
    cc('moonshotai/kimi-k2.7-code', 'Kimi K2.7 Code', 0.95, 4.0, 0.19, 60),
    cc('minimax/minimax-m3', 'MiniMax M3', 0.30, 1.20, 0.06, 47),
    cc('alibaba/qwen3.7-plus', 'Qwen 3.7 Plus', 0.40, 1.60, 0.08, 33),
    cc('xiaomi/mimo-v2.5', 'MiMo V2.5', 0.14, 0.28, 0.0028, 30),
    cc('xiaomi/mimo-v2.5-pro', 'MiMo V2.5 Pro', 0.435, 0.87, 0.0036, 20),
    cc('alibaba/qwen3.7-max', 'Qwen 3.7 Max', 2.5, 7.5, 0.5, 33),
    cc('zai/glm-5.1', 'GLM-5.1', 1.4, 4.4, 0.26, 20),
    cc('minimax/minimax-m2.7', 'MiniMax M2.7', 0.3, 1.2, 0.06, 20),
    cc('alibaba/qwen3.6-plus', 'Qwen 3.6 Plus', 0.5, 3.0, 0.1, 33),
    cc('deepseek/deepseek-v4-pro', 'DeepSeek V4 Pro', 0.66, 1.98, 0.022, 20),
    cc('moonshotai/kimi-k2.6', 'Kimi K2.6', 0.95, 4.0, 0.16, 20),
    cc('zai/glm-5', 'GLM-5', 1.0, 3.2, 0.2, 20),
    cc('moonshotai/kimi-k2.5', 'Kimi K2.5', 0.6, 3.0, 0.1, 20),
    cc('minimax/minimax-m2.5', 'MiniMax M2.5', 0.3, 1.2, 0.03, 20),
  ];
  return AppState(
    version: 'dev', time: DateTime.now(),
    settings: const AppSettings(proxyPort: 4880, adminPort: 4881, switchThreshold: 0.98, pollIntervalSec: 60, autostart: false),
    routing: const RoutingState(rules: [], order: [], preferred: '', paused: false, threshold: 0.98),
    accounts: const [], requests: const [], models: models,
    modelProtocols: const {}, prices: prices, modelCatalog: const {},
    commandCatalog: commandCatalog,
  );
}

void main() {
  testWidgets('Best Price real data: GLM and Luna shared on one line', (tester) async {
    final s = _realState();
    final c = ProviderContainer(overrides: [
      stateProvider.overrideWith(() => _N(s)),
      sidecarProvider.overrideWith((ref) => SidecarManager()),
    ]);
    addTearDown(c.dispose);
    await tester.pumpWidget(UncontrolledProviderScope(
      container: c,
      child: const MaterialApp(home: Scaffold(body: ModelsTab())),
    ));
    await tester.pumpAndSettle();

    // Best Price is default.
    final table = tester.widget<DataTable>(find.byType(DataTable));
    final rows = table.rows;
    final modelNames = rows.map((r) {
      final cell = r.cells.first.child as Row;
      final flex = cell.children.first as Flexible;
      return ((flex.child as Tooltip).child as Text).data;
    }).toList();

    debugPrint('ROWS: $modelNames');

    // GLM-5, GLM-5.1, GLM-5.2, GLM-5.3 each appear exactly ONCE (shared).
    for (final n in ['GLM-5', 'GLM-5.1', 'GLM-5.2', 'GLM-5.3', 'GPT-5.6 Luna', 'DeepSeek V4 Flash']) {
      expect(modelNames.where((x) => x == n).length, 1, reason: '$n should be exactly one shared row');
    }
    // They appear in the shared block (first section) — all within the first
    // 22 shared rows.
    expect(modelNames.take(22), containsAll(['GLM-5', 'GLM-5.1', 'GLM-5.2', 'GLM-5.3', 'GPT-5.6 Luna', 'DeepSeek V4 Flash']));
    // GLM-5 appears right after GLM-5.3's group start: the normalized order
    // places GLM-5 before GLM-5.1 (glm5 < glm51).
    expect(modelNames.indexOf('GLM-5'), lessThan(modelNames.indexOf('GLM-5.1')));
    expect(modelNames.indexOf('GLM-5.1'), lessThan(modelNames.indexOf('GLM-5.2')));
  });
}
