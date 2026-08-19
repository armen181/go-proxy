import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';

import 'package:goproxy_app/core/models.dart';
import 'package:goproxy_app/core/providers.dart';
import 'package:goproxy_app/core/sidecar_manager.dart';
import 'package:goproxy_app/features/models/model_detail_dialog.dart';
import 'package:goproxy_app/features/models/models_tab.dart';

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
        RouteRule(model: 'grok-4.5', chain: ['acct-1']),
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
    models: const ['kimi-k3', 'grok-4.5', 'minimax-m3', 'deepseek-v4-flash', 'glm-5'],
    modelProtocols: const {
      'kimi-k3': 'chat',
      'grok-4.5': 'responses',
      'minimax-m3': 'messages',
      'deepseek-v4-flash': 'chat',
      'glm-5': 'chat',
    },
    prices: const {
      'kimi-k3': ModelPrice(model: 'kimi-k3', input: 3.00, output: 15.00, cacheRead: 0.30, cacheWrite: 0, u: 15),
      'grok-4.5': ModelPrice(model: 'grok-4.5', input: 2.00, output: 6.00, cacheRead: 0.30, cacheWrite: 0, u: 15),
      'minimax-m3': ModelPrice(model: 'minimax-m3', input: 0.30, output: 1.20, cacheRead: 0.06, cacheWrite: 0, u: 60),
      'deepseek-v4-flash': ModelPrice(model: 'deepseek-v4-flash', input: 0.22, output: 0.66, cacheRead: 0.007, cacheWrite: 0, u: 15),
    },
    modelCatalog: const {
      'kimi-k3': ModelCatalogEntry(
        displayName: 'Kimi K3',
        endpoint: 'https://opencode.ai/zen/go/v1/chat/completions',
        sdkPackage: '@ai-sdk/openai-compatible',
        protocol: 'chat',
        tiers: [
          PriceTier(label: '', input: 3.00, output: 15.00, cacheRead: 0.30, cacheWrite: 0, u: 15),
        ],
      ),
      'grok-4.5': ModelCatalogEntry(
        displayName: 'Grok 4.5',
        endpoint: 'https://opencode.ai/zen/go/v1/responses',
        sdkPackage: '@ai-sdk/openai',
        protocol: 'responses',
        tiers: [
          PriceTier(label: '', input: 2.00, output: 6.00, cacheRead: 0.30, cacheWrite: 0, u: 15),
        ],
      ),
      'minimax-m3': ModelCatalogEntry(
        displayName: 'MiniMax M3',
        endpoint: 'https://opencode.ai/zen/go/v1/messages',
        sdkPackage: '@ai-sdk/anthropic',
        protocol: 'messages',
        tiers: [
          PriceTier(label: '', input: 0.30, output: 1.20, cacheRead: 0.06, cacheWrite: 0, u: 60),
        ],
      ),
      'deepseek-v4-flash': ModelCatalogEntry(
        displayName: 'DeepSeek V4 Flash',
        endpoint: 'https://opencode.ai/zen/go/v1/chat/completions',
        sdkPackage: '@ai-sdk/openai-compatible',
        protocol: 'chat',
        tiers: [
          PriceTier(label: 'Off-Peak', input: 0.22, output: 0.66, cacheRead: 0.007, cacheWrite: 0, u: 15),
          PriceTier(label: 'Peak', input: 0.44, output: 1.32, cacheRead: 0.014, cacheWrite: 0, u: 15),
        ],
      ),
      'glm-5': ModelCatalogEntry(
        displayName: 'GLM-5',
        endpoint: 'https://opencode.ai/zen/go/v1/chat/completions',
        sdkPackage: '@ai-sdk/openai-compatible',
        protocol: 'chat',
      ),
    },
    commandCatalog: const [
      CommandCatalogEntry(
          slug: 'deepseek/deepseek-v4-flash',
          name: 'DeepSeek V4 Flash',
          input: 0.22,
          output: 0.66,
          cacheRead: 0.007,
          monthly: 60,
          peakInput: 0.44,
          peakOutput: 1.32),
      CommandCatalogEntry(
          slug: 'deepseek/deepseek-v4-pro',
          name: 'DeepSeek V4 Pro',
          input: 0.66,
          output: 1.98,
          cacheRead: 0.022,
          monthly: 20,
          peakInput: 1.32,
          peakOutput: 3.96),
      CommandCatalogEntry(
          slug: 'xai/grok-4.5',
          name: 'Grok 4.5',
          input: 2.00,
          output: 6.00,
          cacheRead: 0.50,
          monthly: 20),
      CommandCatalogEntry(
          slug: 'gpt-5.6-luna',
          name: 'GPT 5.6 Luna',
          input: 0.20,
          output: 1.20,
          cacheRead: 0.02,
          cacheWrite: 0.25,
          monthly: 20),
    ],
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
  group('Models tab', () {
    testWidgets('defaults to Best Price and shows the shared comparison',
        (tester) async {
      await tester.pumpWidget(_wrap(const ModelsTab()));
      await tester.pumpAndSettle();

      // Best Price is the default view.
      expect(find.text('cheapest per model (incl. monthly allowance)'), findsOneWidget);
      expect(find.text('Best Price'), findsOneWidget);
    });

    testWidgets('OpenCode Go view renders all rows with price columns',
        (tester) async {
      await tester.pumpWidget(_wrap(const ModelsTab()));
      await tester.pumpAndSettle();

      await tester.tap(find.text('OpenCode Go'));
      await tester.pumpAndSettle();

      // Known models present.
      expect(find.text('grok-4.5'), findsOneWidget);
      expect(find.text('kimi-k3'), findsOneWidget);
      expect(find.text('minimax-m3'), findsOneWidget);

      // No Protocol column and no AI SDK column in the table.
      expect(find.text('Protocol'), findsNothing);
      expect(find.text('AI SDK Pkg'), findsNothing);
      // Price columns present.
      expect(find.text('Input \$/1M'), findsOneWidget);
      expect(find.text('Output \$/1M'), findsOneWidget);
    });

    testWidgets('multi-tier model shows the "N tiers" chip', (tester) async {
      await tester.pumpWidget(_wrap(const ModelsTab()));
      await tester.pumpAndSettle();

      // deepseek-v4-flash has 2 docs tiers → chip in its model cell.
      await tester.tap(find.text('OpenCode Go'));
      await tester.pumpAndSettle();
      expect(find.text('2 tiers'), findsOneWidget);
      expect(find.text('1 tiers'), findsNothing);
    });

    testWidgets('unpriced model renders "—" and muted hint', (tester) async {
      await tester.pumpWidget(_wrap(const ModelsTab()));
      await tester.pumpAndSettle();
      await tester.tap(find.text('OpenCode Go'));
      await tester.pumpAndSettle();

      // glm-5 has no price row → "—" for every price cell and the muted note.
      // The SDK package still shows from the docs catalog.
      final dashCells = tester.widgetList<Text>(find.text('—'));
      expect(dashCells.length, 4, reason: 'in/out/cache/monthly all "—" for glm-5');
      expect(find.textContaining('no public pricing'), findsOneWidget);
      expect(find.textContaining('global order (*)'), findsWidgets);
    });

    testWidgets('pinned model shows the "pinned →" configuration hint',
        (tester) async {
      await tester.pumpWidget(_wrap(const ModelsTab()));
      await tester.pumpAndSettle();
      await tester.tap(find.text('OpenCode Go'));
      await tester.pumpAndSettle();

      expect(find.text('pinned → Work'), findsOneWidget);
    });

    testWidgets('Refresh catalog button is present', (tester) async {
      await tester.pumpWidget(_wrap(const ModelsTab()));
      await tester.pumpAndSettle();
      expect(find.text('Refresh catalog'), findsOneWidget);
    });

    testWidgets('models sort by normalized name regardless of pricing',
        (tester) async {
      await tester.pumpWidget(_wrap(const ModelsTab()));
      await tester.pumpAndSettle();
      await tester.tap(find.text('OpenCode Go'));
      await tester.pumpAndSettle();

      final table = tester.widget<DataTable>(find.byType(DataTable));
      final rowModels = table.rows
          .map((r) {
            final cell = r.cells.first.child as Row;
            final flexible = cell.children.first as Flexible;
            return ((flexible.child as Tooltip).child as Text).data;
          })
          .toList();
      // Shared models come first (deepseek-v4-flash, grok-4.5 — both are in
      // the Command Code catalog), then the OpenCode-only models
      // (glm-5, kimi-k3, minimax-m3) at the end.
      expect(rowModels, ['deepseek-v4-flash', 'grok-4.5', 'glm-5', 'kimi-k3', 'minimax-m3']);
      // glm-5 (unpriced, OpenCode-only) is in the trailing block, not last.
      expect(rowModels.last, isNot('glm-5'));
    });

    testWidgets('tapping a model row opens the detail dialog with id, local '
        'endpoint and opencode id', (tester) async {
      await tester.pumpWidget(_wrap(const ModelsTab()));
      await tester.pumpAndSettle();
      await tester.tap(find.text('OpenCode Go'));
      await tester.pumpAndSettle();

      await tester.tap(find.text('kimi-k3'));
      await tester.pumpAndSettle();

      // Dialog shows display name + raw id.
      expect(find.byType(AlertDialog), findsOneWidget);
      expect(find.text('Kimi K3'), findsOneWidget);
      final dialog = find.byType(AlertDialog);
      expect(
        find.descendant(of: dialog, matching: find.text('kimi-k3')),
        findsOneWidget,
      );

      // Local endpoint uses the settings port (4880 here).
      expect(
        find.text('http://127.0.0.1:4880/v1/chat/completions'),
        findsOneWidget,
      );
      // Upstream endpoint.
      expect(
        find.text('https://opencode.ai/zen/go/v1/chat/completions'),
        findsOneWidget,
      );

      // opencode-go/<model-id> hint.
      expect(find.textContaining('opencode-go/kimi-k3'), findsOneWidget);

      // Pricing block (scoped to the dialog). kimi-k3 has a single docs tier
      // shown as "Default: in $3 / out $15".
      expect(
        find.descendant(of: dialog, matching: find.text('Default')),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: dialog,
          matching: find.textContaining('in \$3 / out \$15'),
        ),
        findsOneWidget,
      );
      final monthlyDialog = find.descendant(
        of: dialog,
        matching: find.text('\$15'),
      );
      expect(monthlyDialog, findsWidgets);

      // Routing info.
      expect(find.textContaining('Global order (*)'), findsWidgets);
      expect(find.textContaining('Currently served by: Work'), findsOneWidget);
    });

    testWidgets('local endpoint uses the settings proxyPort', (tester) async {
      // A state with proxyPort 4890.
      final state = _fixedState();
      final custom = state.copyWith(
        settings: state.settings.copyWith(proxyPort: 4890),
      );
      final container = ProviderContainer(overrides: [
        stateProvider.overrideWith(() => _FixedStateWith(custom)),
        sidecarProvider.overrideWith((ref) => SidecarManager()),
      ]);
      addTearDown(container.dispose);
      await tester.pumpWidget(UncontrolledProviderScope(
        container: container,
        child: const MaterialApp(
          home: Scaffold(body: ModelsTab()),
        ),
      ));
      await tester.pumpAndSettle();

      await tester.tap(find.text('OpenCode Go'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('kimi-k3'));
      await tester.pumpAndSettle();

      expect(
        find.text('http://127.0.0.1:4890/v1/chat/completions'),
        findsOneWidget,
      );
      expect(
        find.text('http://127.0.0.1:4880/v1/chat/completions'),
        findsNothing,
      );

      // Config snippet uses the same port.
      expect(
        find.textContaining('"baseURL": "http://127.0.0.1:4890"'),
        findsOneWidget,
      );
    });

    testWidgets('detail dialog for a messages-protocol model shows the '
        'messages endpoint', (tester) async {
      await tester.pumpWidget(_wrap(const ModelsTab()));
      await tester.pumpAndSettle();
      await tester.tap(find.text('OpenCode Go'));
      await tester.pumpAndSettle();

      await tester.tap(find.text('minimax-m3'));
      await tester.pumpAndSettle();

      expect(find.byType(AlertDialog), findsOneWidget);
      expect(
        find.text('http://127.0.0.1:4880/v1/messages'),
        findsOneWidget,
      );
      expect(
        find.text('https://opencode.ai/zen/go/v1/messages'),
        findsOneWidget,
      );
    });

    testWidgets('detail dialog shows all price tiers + SDK package for a '
        'multi-tier model', (tester) async {
      await tester.pumpWidget(_wrap(const ModelsTab()));
      await tester.pumpAndSettle();
      await tester.tap(find.text('OpenCode Go'));
      await tester.pumpAndSettle();

      await tester.tap(find.text('deepseek-v4-flash'));
      await tester.pumpAndSettle();

      expect(find.byType(AlertDialog), findsOneWidget);
      final dialog = find.byType(AlertDialog);

      // SDK package chip.
      expect(
        find.descendant(of: dialog, matching: find.text('@ai-sdk/openai-compatible')),
        findsOneWidget,
      );

      // Both tiers listed with their prices.
      expect(find.text('Off-Peak'), findsOneWidget);
      expect(find.text('Peak'), findsOneWidget);
      expect(
        find.textContaining('in \$0.22 / out \$0.66'),
        findsOneWidget,
      );
      expect(
        find.textContaining('in \$0.44 / out \$1.32'),
        findsOneWidget,
      );
      // Cache line for the Off-Peak tier.
      expect(
        find.textContaining('cache read \$0.007'),
        findsOneWidget,
      );
      // Peak-hours note (tier label contains "peak").
      expect(find.textContaining('01:00'), findsOneWidget);
      // No "Default" label (all tiers have real labels).
      expect(find.text('Default'), findsNothing);
    });

    testWidgets('detail dialog endpoint builders are correct', (tester) async {
      expect(
        ModelDetailDialog.localEndpoint('responses', 4880),
        'http://127.0.0.1:4880/v1/responses',
      );
      expect(
        ModelDetailDialog.localEndpoint('chat', 4880),
        'http://127.0.0.1:4880/v1/chat/completions',
      );
      expect(
        ModelDetailDialog.localEndpoint('messages', 4890),
        'http://127.0.0.1:4890/v1/messages',
      );
      expect(
        ModelDetailDialog.upstreamEndpoint('responses'),
        'https://opencode.ai/zen/go/v1/responses',
      );
      expect(
        ModelDetailDialog.upstreamEndpoint('chat'),
        'https://opencode.ai/zen/go/v1/chat/completions',
      );
      expect(
        ModelDetailDialog.upstreamEndpoint('messages'),
        'https://opencode.ai/zen/go/v1/messages',
      );
    });

    testWidgets('provider toggle: Best Price is default, OpenCode Go selectable',
        (tester) async {
      await tester.pumpWidget(_wrap(const ModelsTab()));
      await tester.pumpAndSettle();

      // All three segments exist; Best Price is the default view.
      expect(find.text('Best Price'), findsOneWidget);
      expect(find.text('OpenCode Go'), findsOneWidget);
      expect(find.text('Command Code'), findsOneWidget);
      expect(find.text('cheapest per model (incl. monthly allowance)'), findsOneWidget);

      // Switching to OpenCode Go shows its price table.
      await tester.tap(find.text('OpenCode Go'));
      await tester.pumpAndSettle();
      expect(find.text('opencode.ai/zen/go pricing'), findsOneWidget);
      expect(find.text('kimi-k3'), findsOneWidget);
    });

    testWidgets('switching to Command Code shows the provider price table',
        (tester) async {
      await tester.pumpWidget(_wrap(const ModelsTab()));
      await tester.pumpAndSettle();

      await tester.tap(find.text('Command Code'));
      await tester.pumpAndSettle();

      expect(find.text('api.commandcode.ai GOAT pricing'), findsOneWidget);
      // Command Code catalog names render; the OpenCode-only model is gone.
      expect(find.text('DeepSeek V4 Flash'), findsWidgets);
      expect(find.text('GPT 5.6 Luna'), findsOneWidget);
      expect(find.text('Grok 4.5'), findsOneWidget);
      expect(find.text('kimi-k3'), findsNothing);
      // deepseek-v4-flash resolves a price through the shared table (vendor
      // prefix stripped) — its row is priced, not "—".
      expect(
        find.text('\$0.22'),
        findsWidgets,
        reason: 'commandcode deepseek-v4-flash should resolve its flat price',
      );
    });

    testWidgets('Command Code detail dialog shows the catalog display name',
        (tester) async {
      await tester.pumpWidget(_wrap(const ModelsTab()));
      await tester.pumpAndSettle();

      await tester.tap(find.text('Command Code'));
      await tester.pumpAndSettle();

      await tester.tap(find.text('GPT 5.6 Luna'));
      await tester.pumpAndSettle();

      // The dialog title uses the Command Code catalog name.
      expect(find.text('GPT 5.6 Luna'), findsWidgets);
      // And the slug is shown as the model id.
      expect(find.text('gpt-5.6-luna'), findsOneWidget);
    });

    testWidgets('Best Price view shows both providers on the same row',
        (tester) async {
      await tester.pumpWidget(_wrap(const ModelsTab()));
      await tester.pumpAndSettle();

      await tester.tap(find.text('Best Price'));
      await tester.pumpAndSettle();

      // The view header reflects the comparison mode.
      expect(find.text('cheapest per model (incl. monthly allowance)'), findsOneWidget);
      // Shared models present (deepseek-v4-flash, grok-4.5).
      expect(find.text('DeepSeek V4 Flash'), findsOneWidget);
      expect(find.text('Grok 4.5'), findsOneWidget);
      // One row per shared model — the model name appears exactly once.
      expect(find.text('DeepSeek V4 Flash'), findsOneWidget);
      // The winner badge appears (CC wins ties via the higher monthly cap).
      expect(find.text('CC'), findsWidgets);
      expect(find.text('OC'), findsNothing);
      // Dual cells: both providers' input prices shown (deepseek OC + CC are
      // both $0.22 → two occurrences).
      expect(find.text('\$0.22'), findsNWidgets(2));
      // Monthly: CC $60 (winning) and OC $15 values visible.
      expect(find.text('\$60'), findsWidgets);
      expect(find.text('\$15'), findsWidgets);
    });

    test('OpenCode Go and Command Code catalogs agree on shared model order',
        () {
      final state = _fixedState();
      // For every OpenCode model, the normalized CommandCode match must map
      // back to the same model, and both catalogs' shared subset sorts
      // identically by normalized name.
      final openShared = <String>[
        for (final m in state.models)
          if (state.commandSlugForOpen(m) != null) m,
      ];
      final ccShared = <String>[
        for (final cc in state.commandCatalog)
          if (state.openModelForCommand(cc.slug) != null) cc.name,
      ];
      // DeepSeek appears in both — the normalized match bridges the naming
      // difference ("deepseek-v4-flash" vs "DeepSeek V4 Flash").
      expect(openShared, contains('deepseek-v4-flash'));
      expect(ccShared, contains('DeepSeek V4 Flash'));
      // The shared subset is non-trivial (more than just deepseek).
      expect(openShared.length, greaterThan(1));
      // Normalized-name ordering is consistent regardless of source.
      final byOpen = openShared.map(normalizeModelName).toList()..sort();
      final byCc = ccShared.map(normalizeModelName).toList()..sort();
      expect(byOpen, byCc);
    });



    testWidgets('Best Price shows shared models first, then provider-only ones',
        (tester) async {
      await tester.pumpWidget(_wrap(const ModelsTab()));
      await tester.pumpAndSettle();

      await tester.tap(find.text('Best Price'));
      await tester.pumpAndSettle();

      // Row order: shared (deepseek-v4-flash, grok-4.5) first, then
      // OpenCode-only (glm-5, kimi-k3, minimax-m3), then CC-only
      // (deepseek-v4-pro, gpt-5.6-luna).
      final table = tester.widget<DataTable>(find.byType(DataTable));
      final rowModels = table.rows
          .map((r) {
            final cell = r.cells.first.child as Row;
            final flexible = cell.children.first as Flexible;
            return ((flexible.child as Tooltip).child as Text).data;
          })
          .toList();
      expect(rowModels.take(2), ['DeepSeek V4 Flash', 'Grok 4.5']);
      expect(rowModels, contains('glm-5'));
      expect(rowModels, contains('kimi-k3'));
      expect(rowModels, contains('minimax-m3'));
      expect(rowModels, contains('GPT 5.6 Luna'));
      expect(rowModels, contains('DeepSeek V4 Pro'));
      // Provider-only rows render a dash for the missing provider's monthly.
      expect(find.text('—'), findsWidgets);
    });

    testWidgets('vision bridge badge renders for text-only models when the '
        'bridge is enabled', (tester) async {
      // The fixed harness state with the bridge enabled + gpt-5.6-luna
      // vision-capable: deepseek-v4-flash (text-only) shows the badge.
      final base = _fixedState();
      final bridged = base.copyWith(
        visionBridge: const VisionBridgeSettings(
          enabled: true,
          engine: 'gpt-5.6-luna',
        ),
        visionModels: const {'gpt56luna': true},
      );
      final container = ProviderContainer(overrides: [
        stateProvider.overrideWith(() => _FixedStateWith(bridged)),
        sidecarProvider.overrideWith((ref) => SidecarManager()),
      ]);
      addTearDown(container.dispose);
      await tester.pumpWidget(UncontrolledProviderScope(
        container: container,
        child: const MaterialApp(home: Scaffold(body: ModelsTab())),
      ));
      await tester.pumpAndSettle();
      await tester.tap(find.text('OpenCode Go'));
      await tester.pumpAndSettle();

      // deepseek-v4-flash is text-only → the badge shows.
      expect(find.text('vision bridge'), findsWidgets);
      // The badge tooltip names the engine.
      expect(
        find.byTooltip('Images are read by gpt-5.6-luna and replaced with a '
            'text transcript'),
        findsWidgets,
      );
    });

    testWidgets('no vision bridge badge when the bridge is disabled',
        (tester) async {
      // The default harness state has the bridge off.
      await tester.pumpWidget(_wrap(const ModelsTab()));
      await tester.pumpAndSettle();
      await tester.tap(find.text('OpenCode Go'));
      await tester.pumpAndSettle();

      expect(find.text('vision bridge'), findsNothing);
    });
  });
}

/// [AppStateNotifier] returning a fixed state (mirrors `_fixedState`).
class _FixedStateWith extends AppStateNotifier {
  _FixedStateWith(this.initial);

  final AppState initial;

  @override
  Future<AppState> build() async => initial;
}
