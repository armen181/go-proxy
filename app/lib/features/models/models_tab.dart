import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';

import '../../core/models.dart';
import '../../core/providers.dart';
import 'model_detail_dialog.dart';

/// Which price table is shown in the Models tab.
enum _PriceView {
  bestPrice,
  opencode,
  commandCode,
}

/// Tab 5 — Models: a three-way toggle at the top (Best Price | OpenCode Go |
/// Command Code). Best Price (default) compares the shared models across both
/// providers and flags the cheaper one (weighted by the embedded monthly
/// allowance); OpenCode Go and Command Code show that provider's full price
/// table. All views share the same columns (protocol + AI SDK package live in
/// the model detail dialog, not the table).
class ModelsTab extends ConsumerStatefulWidget {
  const ModelsTab({super.key, this.initialView});

  /// Dev-only override for the initial provider view (best|opencode|
  /// commandcode); when null the env var GOPROXY_MODELS_VIEW is honored, and
  /// when that is unset the Best Price view is the default.
  final String? initialView;

  @override
  ConsumerState<ModelsTab> createState() => _ModelsTabState();
}

class _ModelsTabState extends ConsumerState<ModelsTab> {
  late _PriceView _view;

  @override
  void initState() {
    super.initState();
    _view = _resolveInitialView();
  }

  _PriceView _resolveInitialView() {
    final fromEnv = Platform.environment['GOPROXY_MODELS_VIEW'];
    final sel = widget.initialView ?? fromEnv;
    switch (sel) {
      case 'opencode':
        return _PriceView.opencode;
      case 'commandcode':
        return _PriceView.commandCode;
      default:
        return _PriceView.bestPrice;
    }
  }

  @override
  Widget build(BuildContext context) {
    final stateAsync = ref.watch(stateProvider);

    return stateAsync.when(
      loading: () => const Center(child: CircularProgressIndicator()),
      error: (e, _) => Center(child: Text('$e')),
      data: (state) {
        final rows = _buildRows(state);
        return Column(
          children: [
            Padding(
              padding: const EdgeInsets.fromLTRB(12, 10, 12, 4),
              child: Row(
                children: [
                  Flexible(
                    child: Row(
                      mainAxisSize: MainAxisSize.min,
                      children: [
                        const Flexible(
                          child: Text('Models & pricing',
                              overflow: TextOverflow.ellipsis,
                              style: TextStyle(fontWeight: FontWeight.w600)),
                        ),
                        const SizedBox(width: 8),
                        Flexible(
                          child: Text('${rows.length} models',
                              overflow: TextOverflow.ellipsis,
                              style: Theme.of(context).textTheme.bodySmall),
                        ),
                      ],
                    ),
                  ),
                  const Spacer(),
                  TextButton.icon(
                    onPressed: () => _refreshCatalog(context, ref),
                    icon: const Icon(Icons.refresh, size: 18),
                    label: const Text('Refresh catalog'),
                  ),
                ],
              ),
            ),
            // View toggle: Best Price / OpenCode Go / Command Code.
            Padding(
              padding: const EdgeInsets.symmetric(horizontal: 12),
              child: Row(
                children: [
                  Flexible(
                    child: SegmentedButton<_PriceView>(
                      segments: const [
                        ButtonSegment(
                          value: _PriceView.bestPrice,
                          label: Text('Best Price'),
                          icon: Icon(Icons.star_outline, size: 16),
                        ),
                        ButtonSegment(
                          value: _PriceView.opencode,
                          label: Text('OpenCode Go'),
                          icon: Icon(Icons.cloud_outlined, size: 16),
                        ),
                        ButtonSegment(
                          value: _PriceView.commandCode,
                          label: Text('Command Code'),
                          icon: Icon(Icons.hub_outlined, size: 16),
                        ),
                      ],
                      selected: {_view},
                      onSelectionChanged: (s) => setState(() => _view = s.first),
                      style: const ButtonStyle(visualDensity: VisualDensity.compact),
                    ),
                  ),
                  const SizedBox(width: 8),
                  Flexible(
                    child: Text(
                      _view == _PriceView.bestPrice
                          ? 'cheapest per model (incl. monthly allowance)'
                          : _view == _PriceView.commandCode
                              ? 'api.commandcode.ai GOAT pricing'
                              : 'opencode.ai/zen/go pricing',
                      overflow: TextOverflow.ellipsis,
                      style: Theme.of(context).textTheme.bodySmall,
                    ),
                  ),
                ],
              ),
            ),
            const SizedBox(height: 4),
            Expanded(
              child: rows.isEmpty
                  ? const Center(child: Text('No models in the catalog yet.'))
                  : SingleChildScrollView(
                      padding: const EdgeInsets.fromLTRB(12, 4, 12, 12),
                      child: SingleChildScrollView(
                        scrollDirection: Axis.horizontal,
                        child: _ModelsTable(
                          rows: rows,
                          proxyPort: state.settings.proxyPort,
                        ),
                      ),
                    ),
            ),
          ],
        );
      },
    );
  }

  /// Builds the sorted table rows for the selected view. The OpenCode Go and
  /// Command Code tabs both list the SHARED models first (in the same
  /// normalized order, so they line up row-for-row across tabs) and then the
  /// models only that provider offers at the end.
  List<_ModelRow> _buildRows(AppState state) {
    final names = {for (final a in state.accounts) a.id: a.name};
    final ruleByModel = <String, RouteRule>{
      for (final r in state.routing.rules)
        if (r.model != '*') r.model: r,
    };
    final hasWildcard = state.routing.rules.any((r) => r.model == '*');

    switch (_view) {
      case _PriceView.opencode:
        return _buildOpenCodeRows(state, names, ruleByModel, hasWildcard);
      case _PriceView.commandCode:
        return _buildCommandRows(state, names, ruleByModel, hasWildcard);
      case _PriceView.bestPrice:
        return _buildBestPriceRows(state, names, ruleByModel, hasWildcard);
    }
  }

  /// The OpenCode ids that also exist on the Command Code side (normalized
  /// match), sorted by normalized name. Used to align the provider tabs.
  List<String> _sharedOpenModels(AppState state) {
    final shared = <String>[
      for (final m in state.models)
        if (state.commandSlugForOpen(m) != null) m,
    ];
    shared.sort((a, b) => normalizeModelName(a).compareTo(normalizeModelName(b)));
    return shared;
  }

  List<_ModelRow> _buildOpenCodeRows(
    AppState state,
    Map<String, String> names,
    Map<String, RouteRule> ruleByModel,
    bool hasWildcard,
  ) {
    final shared = _sharedOpenModels(state);
    final openOnly = <String>[
      for (final m in state.models)
        if (!shared.contains(m)) m,
    ]..sort((a, b) => normalizeModelName(a).compareTo(normalizeModelName(b)));

    final order = [...shared, ...openOnly];
    final rows = <_ModelRow>[
      for (final model in order)
        _ModelRow(
          model: model,
          price: state.priceFor(model),
          protocol: state.protocolFor(model),
          sdkPackage: state.sdkPackageFor(model),
          endpoint: state.catalogFor(model)?.endpoint ?? '',
          tierCount: state.catalogFor(model)?.tiers.length ?? 0,
          tiers: state.catalogFor(model)?.tiers ?? const [],
          hint: _configHint(model, ruleByModel[model],
              hasWildcard: hasWildcard, names: names),
          routingLabel: _routingLabel(model, ruleByModel[model],
              hasWildcard: hasWildcard, names: names),
          servingAccount: _servingAccount(model, state, ruleByModel[model],
              hasWildcard: hasWildcard),
          bridged: state.bridgedModel(model),
          visionEngine: state.visionBridge.engine,
        ),
    ];
    return rows;
  }

  /// The Command Code slugs that also exist on the OpenCode side (normalized
  /// match), sorted by normalized name. Used to align the provider tabs.
  List<String> _sharedCommandSlugs(AppState state) {
    final shared = <String>[
      for (final cc in state.commandCatalog)
        if (state.openModelForCommand(cc.slug) != null) cc.slug,
    ];
    shared.sort((a, b) => normalizeModelName(a).compareTo(normalizeModelName(b)));
    return shared;
  }

  List<_ModelRow> _buildCommandRows(
    AppState state,
    Map<String, String> names,
    Map<String, RouteRule> ruleByModel,
    bool hasWildcard,
  ) {
    final shared = _sharedCommandSlugs(state);
    final ccOnly = <String>[
      for (final cc in state.commandCatalog)
        if (!shared.contains(cc.slug)) cc.slug,
    ]..sort((a, b) => normalizeModelName(a).compareTo(normalizeModelName(b)));

    final order = [...shared, ...ccOnly];
    final rows = <_ModelRow>[
      for (final slug in order)
        _ModelRow(
          model: slug,
          displayName: state.commandNameFor(slug),
          price: state.commandPriceFor(slug),
          monthly: state.commandEntryFor(slug)?.monthly ?? 0,
          peakInput: state.commandEntryFor(slug)?.peakInput ?? 0,
          peakOutput: state.commandEntryFor(slug)?.peakOutput ?? 0,
          protocol: state.protocolFor(state.bareModelFor(slug)),
          sdkPackage: null, // Command Code has no AI SDK package
          endpoint: '',
          tierCount: 0,
          tiers: const [],
          hint: _configHint(slug, ruleByModel[slug],
              hasWildcard: hasWildcard, names: names),
          routingLabel: _routingLabel(slug, ruleByModel[slug],
              hasWildcard: hasWildcard, names: names),
          servingAccount: _servingAccount(slug, state, ruleByModel[slug],
              hasWildcard: hasWildcard),
          bridged: state.bridgedModel(slug),
          visionEngine: state.visionBridge.engine,
        ),
    ];
    return rows;
  }

  /// Best Price: the full merged model list. Shared models (present on both
  /// providers, matched by normalized name — ignoring case, dashes, spaces,
  /// dots and vendor prefixes) come first — one row with both providers'
  /// prices side by side and a CC/OC winner badge — followed by models
  /// available on only one provider. Within each group, models are sorted by
  /// display name so the shared block lines up between the provider tabs.
  List<_ModelRow> _buildBestPriceRows(
    AppState state,
    Map<String, String> names,
    Map<String, RouteRule> ruleByModel,
    bool hasWildcard,
  ) {
    final rows = <_ModelRow>[];
    final openModels = {for (final m in state.models) m};

    // Shared models first: an OpenCode model whose normalized name also
    // exists in the Command Code catalog. Sorted by normalized name so the
    // order matches the provider tabs. A shared row is created even when one
    // provider lacks a documented price (that side renders "—").
    final shared = <String>[]; // bare opencode ids
    final ccSlugForOpen = <String, String>{}; // bare opencode id → CC slug
    for (final m in openModels) {
      final ccSlug = state.commandSlugForOpen(m);
      if (ccSlug != null) {
        shared.add(m);
        ccSlugForOpen[m] = ccSlug;
      }
    }
    shared.sort((a, b) => normalizeModelName(a).compareTo(normalizeModelName(b)));

    for (final bare in shared) {
      final ccSlug = ccSlugForOpen[bare]!;
      final cc = state.commandEntryFor(ccSlug);
      final openPrice = state.priceFor(bare);
      final ccPrice = state.commandPriceFor(ccSlug);
      if (openPrice == null && ccPrice == null) continue;

      final winner = _cheaperFor(openPrice, ccPrice);
      rows.add(_ModelRow(
        model: bare,
        displayName: cc?.name ?? state.commandNameFor(ccSlug),
        price: winner == _PriceView.opencode ? openPrice : ccPrice,
        bestPrice: winner,
        openPrice: openPrice,
        ccPrice: ccPrice,
        openMonthly: openPrice?.u ?? 0,
        ccMonthly: ccPrice?.u ?? 0,
        peakInput: cc?.peakInput ?? 0,
        peakOutput: cc?.peakOutput ?? 0,
        protocol: state.protocolFor(bare),
        sdkPackage: state.sdkPackageFor(bare),
        endpoint: state.catalogFor(bare)?.endpoint ?? '',
        tierCount: state.catalogFor(bare)?.tiers.length ?? 0,
        tiers: state.catalogFor(bare)?.tiers ?? const [],
        hint: _configHint(bare, ruleByModel[bare],
            hasWildcard: hasWildcard, names: names),
        routingLabel: _routingLabel(bare, ruleByModel[bare],
            hasWildcard: hasWildcard, names: names),
        servingAccount: _servingAccount(bare, state, ruleByModel[bare],
            hasWildcard: hasWildcard),
        bridged: state.bridgedModel(bare),
        visionEngine: state.visionBridge.engine,
      ));
    }

    // OpenCode-only models (no normalized match in the Command Code catalog).
    final openOnly = <String>[
      for (final m in openModels)
        if (state.commandSlugForOpen(m) == null) m,
    ]..sort((a, b) => normalizeModelName(a).compareTo(normalizeModelName(b)));
    for (final m in openOnly) {
      final p = state.priceFor(m);
      rows.add(_ModelRow(
        model: m,
        price: p,
        openPrice: p,
        openMonthly: p?.u ?? 0,
        protocol: state.protocolFor(m),
        sdkPackage: state.sdkPackageFor(m),
        endpoint: state.catalogFor(m)?.endpoint ?? '',
        tierCount: state.catalogFor(m)?.tiers.length ?? 0,
        tiers: state.catalogFor(m)?.tiers ?? const [],
        hint: _configHint(m, ruleByModel[m],
            hasWildcard: hasWildcard, names: names),
        routingLabel: _routingLabel(m, ruleByModel[m],
            hasWildcard: hasWildcard, names: names),
        servingAccount: _servingAccount(m, state, ruleByModel[m],
            hasWildcard: hasWildcard),
        bridged: state.bridgedModel(m),
        visionEngine: state.visionBridge.engine,
      ));
    }

    // CommandCode-only models (no normalized match in the OpenCode catalog).
    final ccOnly = <String>[
      for (final cc in state.commandCatalog)
        if (state.openModelForCommand(cc.slug) == null) cc.slug,
    ]..sort((a, b) => normalizeModelName(a).compareTo(normalizeModelName(b)));
    for (final slug in ccOnly) {
      final cc = state.commandEntryFor(slug)!;
      final cp = state.commandPriceFor(slug);
      rows.add(_ModelRow(
        model: slug,
        displayName: cc.name,
        price: cp,
        ccPrice: cp,
        ccMonthly: cc.monthly,
        monthly: cc.monthly,
        peakInput: cc.peakInput,
        peakOutput: cc.peakOutput,
        protocol: state.protocolFor(state.bareModelFor(slug)),
        sdkPackage: null,
        endpoint: '',
        tierCount: 0,
        tiers: const [],
        hint: _configHint(slug, ruleByModel[slug],
            hasWildcard: hasWildcard, names: names),
        routingLabel: _routingLabel(slug, ruleByModel[slug],
            hasWildcard: hasWildcard, names: names),
        servingAccount: _servingAccount(slug, state, ruleByModel[slug],
            hasWildcard: hasWildcard),
        bridged: state.bridgedModel(slug),
        visionEngine: state.visionBridge.engine,
      ));
    }

    return rows;
  }

  /// Compares two prices and returns the provider with the better offer,
  /// weighted by per-token price then monthly allowance. A provider with no
  /// documented price never wins; if only one has a price, it wins.
  _PriceView _cheaperFor(ModelPrice? a, ModelPrice? b) {
    if (a == null && b == null) return _PriceView.opencode;
    if (a == null) return _PriceView.commandCode;
    if (b == null) return _PriceView.opencode;
    final aPrice = a.input + a.output;
    final bPrice = b.input + b.output;
    if ((aPrice - bPrice).abs() > 0.001) return aPrice < bPrice ? _PriceView.opencode : _PriceView.commandCode;
    // Tie on per-token: the higher monthly allowance is the better deal.
    return a.u >= b.u ? _PriceView.opencode : _PriceView.commandCode;
  }

  /// Human routing label for the detail dialog: "Pinned to: X, Y" /
  /// "Global order (*)" / "Global order" (ARCHITECTURE.md §5.3).
  String _routingLabel(
    String model,
    RouteRule? pinned, {
    required bool hasWildcard,
    required Map<String, String> names,
  }) {
    if (pinned != null && pinned.chain.isNotEmpty) {
      final accts = pinned.chain.map((id) => names[id] ?? id).join(', ');
      return 'Pinned to: $accts';
    }
    if (hasWildcard) return 'Global order (*)';
    return 'Global order';
  }

  /// Which account currently serves [model] (the router's preferred account
  /// for un-pinned models; the first healthy candidate of a pinned chain).
  String? _servingAccount(
    String model,
    AppState state,
    RouteRule? pinned,
    {required bool hasWildcard}) {
    if (pinned != null && pinned.chain.isNotEmpty) {
      for (final id in pinned.chain) {
        final acct = state.accountById(id);
        if (acct != null && acct.enabled && !acct.rateLimited) {
          return acct.name.isEmpty ? id : acct.name;
        }
      }
      // All pinned candidates unhealthy — still show the first for context.
      final first = state.accountById(pinned.chain.first);
      return first == null ? null : (first.name.isEmpty ? first.id : first.name);
    }
    // Un-pinned: the router's preferred override wins, else the first
    // account in the global order.
    if (state.routing.preferred.isNotEmpty) {
      final pref = state.accountById(state.routing.preferred);
      if (pref != null) return pref.name.isEmpty ? pref.id : pref.name;
    }
    for (final id in state.routing.order) {
      final acct = state.accountById(id);
      if (acct != null) return acct.name.isEmpty ? id : acct.name;
    }
    return null;
  }

  /// Short "how to configure" hint per row (mirrors the router resolution in
  /// ARCHITECTURE.md §5.3: exact pin → wildcard → global order).
  String _configHint(
    String model,
    RouteRule? pinned, {
    required bool hasWildcard,
    required Map<String, String> names,
  }) {
    if (pinned != null && pinned.chain.isNotEmpty) {
      final accts = pinned.chain.map((id) => names[id] ?? id).join(', ');
      return 'pinned → $accts';
    }
    if (hasWildcard) return 'global order (*)';
    return 'global order';
  }

  Future<void> _refreshCatalog(BuildContext context, WidgetRef ref) async {
    try {
      final result = await ref.read(stateProvider.notifier).refreshModels();
      final count = result['count'] as int? ?? 0;
      if (context.mounted) {
        ScaffoldMessenger.of(context).showSnackBar(SnackBar(
          content: Text('Catalog refreshed: $count models'),
        ));
      }
    } catch (e) {
      if (context.mounted) {
        ScaffoldMessenger.of(context).showSnackBar(SnackBar(
          content: Text('Catalog refresh failed: $e'),
        ));
      }
    }
  }
}

class _ModelRow {
  const _ModelRow({
    required this.model,
    this.displayName,
    required this.price,
    required this.protocol,
    required this.sdkPackage,
    required this.endpoint,
    required this.tierCount,
    required this.tiers,
    required this.hint,
    required this.routingLabel,
    required this.servingAccount,
    this.monthly = 0,
    this.peakInput = 0,
    this.peakOutput = 0,
    this.bestPrice,
    this.openPrice,
    this.ccPrice,
    this.openMonthly = 0,
    this.ccMonthly = 0,
    this.bridged = false,
    this.visionEngine = '',
  });

  final String model;
  final String? displayName; // Command Code catalog display name (null for OpenCode)
  final ModelPrice? price;
  final String protocol;
  final String? sdkPackage;
  final String endpoint;
  final int tierCount;
  final List<PriceTier> tiers;
  final String hint;
  final String routingLabel;
  final String? servingAccount;
  // Command Code GOAT extras.
  final double monthly;
  final double peakInput;
  final double peakOutput;
  // Best Price: the provider that won the comparison for this model.
  final _PriceView? bestPrice;
  // Best Price dual view: both providers' prices on the same row.
  final ModelPrice? openPrice;
  final ModelPrice? ccPrice;
  final double openMonthly;
  final double ccMonthly;

  /// True when the bridge is enabled and this model cannot see images
  /// (images are read by a vision engine and replaced with a transcript).
  final bool bridged;

  /// The configured vision engine (account or model id; empty = auto).
  final String visionEngine;

  /// True when this row is part of the Best Price merged view (dual layout
  /// with both providers' columns, dashes for the missing provider).
  bool get isBestPriceView => bestPrice != null || openPrice != null || ccPrice != null;

  /// True when this row carries both providers' prices (shared model).
  bool get isDual => openPrice != null && ccPrice != null;
}

/// Renders money as `$2.00` / `$15`; a zero tier renders as `—`.
String _money(double v) {
  if (v <= 0) return '—';
  if (v == v.roundToDouble() && v < 100) return '\$${v.round()}';
  if (v < 0.01) return '\$${v.toStringAsFixed(4)}'; // e.g. $0.0028 cache
  return '\$${v.toStringAsFixed(2)}';
}

class _ModelsTable extends StatelessWidget {
  const _ModelsTable({
    required this.rows,
    required this.proxyPort,
  });

  final List<_ModelRow> rows;
  final int proxyPort;

  void _showDetail(BuildContext context, _ModelRow row) {
    ModelDetailDialog.show(
      context,
      modelId: row.model,
      displayName: row.displayName,
      protocol: row.protocol,
      proxyPort: proxyPort,
      price: row.price,
      routingLabel: row.routingLabel,
      servingAccount: row.servingAccount,
      sdkPackage: row.sdkPackage,
      endpoint: row.endpoint,
      tiers: row.tiers,
    );
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final muted = theme.textTheme.bodySmall?.copyWith(color: Colors.grey.shade600);
    return DataTable(
      headingRowHeight: 34,
      dataRowMinHeight: 36,
      dataRowMaxHeight: 48,
      columnSpacing: 14,
      columns: const [
        DataColumn(label: Text('Model', style: TextStyle(fontWeight: FontWeight.w700))),
        DataColumn(
          label: Text('Input \$/1M', style: TextStyle(fontWeight: FontWeight.w700)),
          numeric: true,
          tooltip: 'OC = OpenCode Go · CC = Command Code',
        ),
        DataColumn(
          label: Text('Output \$/1M', style: TextStyle(fontWeight: FontWeight.w700)),
          numeric: true,
        ),
        DataColumn(
          label: Text('Cache \$/1M', style: TextStyle(fontWeight: FontWeight.w700)),
          numeric: true,
          tooltip: 'Cache read \$/1M (cache write in a tooltip on hover)',
        ),
        DataColumn(
          label: Text('Monthly', style: TextStyle(fontWeight: FontWeight.w700)),
          numeric: true,
        ),
        DataColumn(
          label: Text('How to configure', style: TextStyle(fontWeight: FontWeight.w700)),
        ),
      ],
      rows: [
        for (final row in rows)
          DataRow(
            onSelectChanged: (_) => _showDetail(context, row),
            cells: [
              DataCell(
                Row(
                  mainAxisSize: MainAxisSize.min,
                  children: [
                    Flexible(
                      child: Tooltip(
                        message: row.model,
                        child: Text(
                          row.displayName ?? row.model,
                          overflow: TextOverflow.ellipsis,
                          style: const TextStyle(fontWeight: FontWeight.w600),
                        ),
                      ),
                    ),
                    if (row.bestPrice != null) ...[
                      const SizedBox(width: 6),
                      _BestPriceBadge(view: row.bestPrice!),
                    ],
                    if (row.tierCount > 1) ...[
                      const SizedBox(width: 6),
                      _TiersChip(count: row.tierCount),
                    ],
                    if (row.bridged) ...[
                      const SizedBox(width: 6),
                      _VisionBridgeBadge(engine: row.visionEngine),
                    ],
                  ],
                ),
              ),
              // Input (dual: OC + CC; "—" when a provider lacks the model).
              if (row.isBestPriceView)
                DataCell(_DualPriceCell(
                  open: row.openPrice == null ? '—' : _money(row.openPrice!.input),
                  cc: row.ccPrice == null ? '—' : _money(row.ccPrice!.input),
                  openWins: row.bestPrice == _PriceView.opencode,
                  ccWins: row.bestPrice == _PriceView.commandCode,
                ))
              else
                DataCell(
                  Column(
                    mainAxisSize: MainAxisSize.min,
                    crossAxisAlignment: CrossAxisAlignment.end,
                    children: [
                      Text(_money(row.price?.input ?? 0)),
                      if (row.peakInput > 0)
                        Text('peak ${_money(row.peakInput)}',
                            style: theme.textTheme.bodySmall
                                ?.copyWith(color: Colors.grey.shade600, fontSize: 10)),
                    ],
                  ),
                ),
              // Output (dual: OC + CC).
              if (row.isBestPriceView)
                DataCell(_DualPriceCell(
                  open: row.openPrice == null ? '—' : _money(row.openPrice!.output),
                  cc: row.ccPrice == null ? '—' : _money(row.ccPrice!.output),
                  openWins: row.bestPrice == _PriceView.opencode,
                  ccWins: row.bestPrice == _PriceView.commandCode,
                ))
              else
                DataCell(
                  Column(
                    mainAxisSize: MainAxisSize.min,
                    crossAxisAlignment: CrossAxisAlignment.end,
                    children: [
                      Text(_money(row.price?.output ?? 0)),
                      if (row.peakOutput > 0)
                        Text('peak ${_money(row.peakOutput)}',
                            style: theme.textTheme.bodySmall
                                ?.copyWith(color: Colors.grey.shade600, fontSize: 10)),
                    ],
                  ),
                ),
              // Cache read (dual: OC + CC).
              if (row.isBestPriceView)
                DataCell(_DualPriceCell(
                  open: row.openPrice == null ? '—' : _money(row.openPrice!.cacheRead),
                  cc: row.ccPrice == null ? '—' : _money(row.ccPrice!.cacheRead),
                  openWins: row.bestPrice == _PriceView.opencode,
                  ccWins: row.bestPrice == _PriceView.commandCode,
                ))
              else
                DataCell(
                  Tooltip(
                    message: row.price == null || row.price!.cacheWrite <= 0
                        ? 'No cache-write tier'
                        : 'Cache write: ${_money(row.price!.cacheWrite)} / 1M',
                    child: Text(_money(row.price?.cacheRead ?? 0)),
                  ),
                ),
              // Monthly (dual: OC + CC).
              if (row.isBestPriceView)
                DataCell(_DualPriceCell(
                  open: row.openPrice == null ? '—' : _money(row.openMonthly),
                  cc: row.ccPrice == null ? '—' : _money(row.ccMonthly),
                  openWins: row.bestPrice == _PriceView.opencode,
                  ccWins: row.bestPrice == _PriceView.commandCode,
                ))
              else
                DataCell(
                  Tooltip(
                    message: row.price == null
                        ? 'No documented monthly allowance'
                        : 'Monthly usage allowance: ${_money(row.monthly > 0 ? row.monthly : row.price!.u)}',
                    child: Text(_money(row.monthly > 0 ? row.monthly : row.price?.u ?? 0)),
                  ),
                ),
              DataCell(
                row.price == null
                    ? Text(
                        '${row.hint} · (no public pricing)',
                        overflow: TextOverflow.ellipsis,
                        style: muted,
                      )
                    : Text(row.hint),
              ),
            ],
          ),
      ],
    );
  }
}

/// Two provider prices stacked in one cell (OC on top, CC below), with the
/// winning provider's value bolded.
class _DualPriceCell extends StatelessWidget {
  const _DualPriceCell({
    required this.open,
    required this.cc,
    required this.openWins,
    required this.ccWins,
  });

  final String open;
  final String cc;
  final bool openWins;
  final bool ccWins;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final winStyle = TextStyle(
      fontSize: 13,
      fontWeight: FontWeight.w800,
      color: theme.colorScheme.onSurface,
    );
    final loseStyle = TextStyle(
      fontSize: 12,
      color: Colors.grey.shade600,
      decoration: TextDecoration.lineThrough,
    );
    final dashStyle = TextStyle(
      fontSize: 12,
      color: Colors.grey.shade500,
    );
    return Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.end,
      children: [
        Text(open, style: open == '—' ? dashStyle : (openWins ? winStyle : loseStyle)),
        Text(cc, style: cc == '—' ? dashStyle : (ccWins ? winStyle : loseStyle)),
      ],
    );
  }
}

/// "Cheapest on X" chip shown in the Best Price view.
class _BestPriceBadge extends StatelessWidget {
  const _BestPriceBadge({required this.view});

  final _PriceView view;

  @override
  Widget build(BuildContext context) {
    final isCc = view == _PriceView.commandCode;
    final color = isCc ? Colors.indigo : Colors.teal;
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 1),
      decoration: BoxDecoration(
        color: color.withValues(alpha: 0.12),
        borderRadius: BorderRadius.circular(4),
      ),
      child: Text(
        isCc ? 'CC' : 'OC',
        style: TextStyle(
          fontSize: 10,
          fontWeight: FontWeight.w800,
          color: color.shade800,
        ),
      ),
    );
  }
}

/// Small "· N tiers" chip shown in the model cell when a model has multiple
/// price tiers (e.g. DeepSeek Peak/Off-Peak) — a signal to click for details.
class _TiersChip extends StatelessWidget {
  const _TiersChip({required this.count});

  final int count;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 1),
      decoration: BoxDecoration(
        color: theme.colorScheme.secondaryContainer,
        borderRadius: BorderRadius.circular(9),
      ),
      child: Text(
        '$count tiers',
        style: TextStyle(
          fontSize: 11,
          fontWeight: FontWeight.w600,
          color: theme.colorScheme.onSecondaryContainer,
        ),
      ),
    );
  }
}

/// "vision bridge" badge shown on text-only model rows when the bridge is
/// enabled: images sent to this model are read by a vision engine and
/// replaced with a text transcript.
class _VisionBridgeBadge extends StatelessWidget {
  const _VisionBridgeBadge({required this.engine});

  final String engine;

  @override
  Widget build(BuildContext context) {
    final color = Colors.orange.shade800;
    return Tooltip(
      message: engine.isEmpty
          ? 'Images are read by an automatic vision engine and replaced '
              'with a text transcript'
          : 'Images are read by $engine and replaced with a text transcript',
      child: Container(
        padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 1),
        decoration: BoxDecoration(
          color: Colors.orange.withValues(alpha: 0.12),
          borderRadius: BorderRadius.circular(4),
        ),
        child: Text(
          'vision bridge',
          style: TextStyle(
            fontSize: 10,
            fontWeight: FontWeight.w700,
            color: color,
          ),
        ),
      ),
    );
  }
}
