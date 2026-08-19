import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';

import '../../core/models.dart';
import '../../core/providers.dart';
import 'user_usage_dialog.dart';

/// Tab 2 — Statistics: a modern dashboard of content-free usage data
/// aggregated from the request log. Auto-refreshes every 2 seconds while the
/// tab is visible. Shows totals (requests, tokens, errors, latency) plus
/// per-user and per-model breakdowns with tokens-per-second and the provider
/// that served each model. Clicking the Errors card opens the error log.
class StatisticsTab extends ConsumerStatefulWidget {
  const StatisticsTab({super.key});

  @override
  ConsumerState<StatisticsTab> createState() => _StatisticsTabState();
}

class _StatisticsTabState extends ConsumerState<StatisticsTab> {
  int _hours = 24;
  Timer? _timer;

  @override
  void initState() {
    super.initState();
    // Refresh every 2 seconds while this tab is built (the IndexedStack keeps
    // it alive once visited, so it only refreshes while mounted — i.e. while
    // the Statistics tab is selected).
    _timer = Timer.periodic(const Duration(seconds: 2), (_) {
      if (mounted) {
        ref.invalidate(statsProvider(_hours));
        ref.invalidate(recentRequestsProvider);
      }
    });
  }

  @override
  void dispose() {
    _timer?.cancel();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final statsAsync = ref.watch(statsProvider(_hours));
    final users = ref.watch(stateProvider).value?.users ?? const <UserView>[];
    return Column(
      children: [
        Padding(
          padding: const EdgeInsets.fromLTRB(12, 10, 12, 4),
          child: Row(
            children: [
              const Text('Statistics',
                  style: TextStyle(fontWeight: FontWeight.w600, fontSize: 15)),
              const SizedBox(width: 8),
              Flexible(
                child: Text('(content-free · auto-refresh 2s)',
                    overflow: TextOverflow.ellipsis,
                    style: Theme.of(context).textTheme.bodySmall),
              ),
              const Spacer(),
              SegmentedButton<int>(
                segments: const [
                  ButtonSegment(value: 1, label: Text('1h')),
                  ButtonSegment(value: 24, label: Text('24h')),
                  ButtonSegment(value: 168, label: Text('7d')),
                  ButtonSegment(value: 0, label: Text('All')),
                ],
                selected: {_hours},
                onSelectionChanged: (s) {
                  setState(() => _hours = s.first);
                  ref.invalidate(statsProvider(_hours));
                },
                style: const ButtonStyle(
                    visualDensity: VisualDensity.compact),
              ),
            ],
          ),
        ),
        Expanded(
          child: statsAsync.when(
            loading: () => const Center(child: CircularProgressIndicator()),
            error: (e, _) => Center(child: Text('Stats unavailable: $e')),
            data: (stats) => _StatsBody(
              stats: stats,
              users: users,
              onErrorsTap: () => _showErrorLog(context),
            ),
          ),
        ),
      ],
    );
  }

  /// Error log popup: lists non-2xx requests (model, user, provider, status,
  /// latency, error message).
  Future<void> _showErrorLog(BuildContext context) async {
    final reqsFuture = ref.read(recentRequestsProvider.future);
    await showDialog<void>(
      context: context,
      builder: (ctx) => AlertDialog(
        title: const Text('Error log'),
        content: SizedBox(
          width: 640,
          height: 420,
          child: FutureBuilder<List<RequestRecord>>(
            future: reqsFuture,
            builder: (ctx, snap) {
              if (snap.hasError) {
                return Center(child: Text('Failed to load: ${snap.error}'));
              }
              if (!snap.hasData) {
                return const Center(child: CircularProgressIndicator());
              }
              final errors = snap.data!.where((r) => !r.ok).toList();
              if (errors.isEmpty) {
                return const Center(child: Text('No errors in the recent log.'));
              }
              return ListView.separated(
                itemCount: errors.length,
                separatorBuilder: (_, _) => const Divider(height: 1),
                itemBuilder: (_, i) {
                  final r = errors[i];
                  return ListTile(
                    dense: true,
                    leading: Icon(Icons.error_outline,
                        color: Colors.red.shade600, size: 18),
                    title: Text('${r.model} · ${_providerLabel(r.provider)}'),
                    subtitle: Text(
                      '${r.time.toLocal().toIso8601String()} · '
                      'status ${r.status} · ${r.userName ?? r.userId ?? 'no user'} · '
                      '${r.latencyMs}ms'
                      '${r.error != null && r.error!.isNotEmpty ? '\n${r.error}' : ''}',
                      maxLines: 3,
                      overflow: TextOverflow.ellipsis,
                    ),
                  );
                },
              );
            },
          ),
        ),
        actions: [
          TextButton(onPressed: () => Navigator.pop(ctx), child: const Text('Close')),
        ],
      ),
    );
  }
}

String _providerLabel(String? p) =>
    p == 'commandcode' ? 'Command Code' : (p == 'opencode' ? 'OpenCode Go' : '—');

class _StatsBody extends ConsumerWidget {
  const _StatsBody({
    required this.stats,
    required this.users,
    required this.onErrorsTap,
  });

  final UsageStats stats;
  final List<UserView> users;
  final VoidCallback onErrorsTap;

  String _userName(String id) {
    for (final u in users) {
      if (u.id == id) return u.name;
    }
    return stats.perUser[id]?.userName.isNotEmpty == true
        ? stats.perUser[id]!.userName
        : id;
  }

  @override
  Widget build(BuildContext context, WidgetRef ref) {
    final theme = Theme.of(context);
    final usersList = stats.perUser.values.toList()
      ..sort((a, b) => b.requests.compareTo(a.requests));
    final models = stats.perModel.values.toList()
      ..sort((a, b) => b.tokens.compareTo(a.tokens));

    return ListView(
      padding: const EdgeInsets.fromLTRB(12, 4, 12, 12),
      children: [
        // --- KPI cards (Errors card opens the error log) ---
        Row(
          children: [
            _KpiCard(
              label: 'Requests',
              value: '${stats.totalRequests}',
              icon: Icons.http,
              color: Colors.blue,
            ),
            const SizedBox(width: 8),
            _KpiCard(
              label: 'Tokens',
              value: _fmtInt(stats.totalTokens),
              icon: Icons.data_object,
              color: Colors.teal,
            ),
            const SizedBox(width: 8),
            _KpiCard(
              label: 'Errors',
              value: '${stats.errorRequests}',
              icon: Icons.error_outline,
              color: Colors.red,
              onTap: onErrorsTap,
            ),
            const SizedBox(width: 8),
            _KpiCard(
              label: 'Avg latency',
              value: _fmtMs(stats.avgLatencyMs),
              icon: Icons.timer_outlined,
              color: Colors.amber.shade800,
            ),
          ],
        ),
        const SizedBox(height: 12),

        // --- Tool result aging (R5.3 / R7.2): shown when any aging counters
        // are nonzero in the window. ---
        if (stats.toolResultsAged > 0 || stats.toolResultBytesSaved > 0) ...[
          _SectionTitle('Tool result aging'),
          Card(
            child: Padding(
              padding: const EdgeInsets.symmetric(vertical: 12, horizontal: 12),
              child: Row(
                children: [
                  Icon(Icons.compress, size: 18, color: Colors.green.shade700),
                  const SizedBox(width: 8),
                  Expanded(
                    child: Text(
                      '${stats.toolResultsAged} result(s) compacted to receipts · '
                      '${_fmtBytes(stats.toolResultBytesSaved)} of input bytes saved',
                      style: theme.textTheme.bodyMedium,
                    ),
                  ),
                ],
              ),
            ),
          ),
          const SizedBox(height: 12),
        ],

        // --- Per-user ---
        _SectionTitle('Per user'),
        if (usersList.isEmpty)
          const _Empty('No attributed requests in this window. '
              'Create users and present their tokens on the proxy port.')
        else
          Card(
            child: Column(
              children: [
                for (final u in usersList)
                  ListTile(
                    dense: true,
                    onTap: () => showUserUsageDialog(
                      context,
                      ref,
                      u.userId,
                      u.userName,
                    ),
                    leading: CircleAvatar(
                      radius: 14,
                      child: Text(u.userName.isNotEmpty
                          ? u.userName[0].toUpperCase()
                          : '?'),
                    ),
                    title: Text(u.userName.isEmpty ? u.userId : u.userName),
                    subtitle: Text(
                      '${u.requests} req · ${_fmtInt(u.tokens)} tok · '
                      '${_fmtMs(u.avgLatencyMs)} avg · '
                      '${u.errorRequests} errors'
                      '${u.monthlyBudget > 0 ? ' · ${_fmtMoney(u.estimatedCost)} / ${_fmtMoney(u.monthlyBudget)}' : ''}',
                      style: theme.textTheme.bodySmall,
                    ),
                    trailing: Row(
                      mainAxisSize: MainAxisSize.min,
                      children: [
                        Text('${u.models.length} models',
                            style: theme.textTheme.bodySmall),
                        const SizedBox(width: 4),
                        const Icon(Icons.chevron_right, size: 16),
                      ],
                    ),
                  ),
              ],
            ),
          ),
        const SizedBox(height: 12),

        // --- Per-model (with provider) ---
        _SectionTitle('Per model'),
        if (models.isEmpty)
          const _Empty('No model usage in this window.')
        else
          Card(
            child: Column(
              children: [
                for (final m in models)
                  ListTile(
                    dense: true,
                    leading: Icon(Icons.model_training,
                        size: 18, color: Colors.indigo.shade400),
                    title: Text(_modelLabel(m.model)),
                    subtitle: Text(
                      '${m.requests} req · ${_fmtInt(m.tokens)} tok '
                      '(in ${_fmtInt(m.tokensIn)} / out ${_fmtInt(m.tokensOut)}) · '
                      '${_fmtMs(m.avgLatencyMs)} avg · ${m.errorRequests} errors',
                      style: theme.textTheme.bodySmall,
                    ),
                    trailing: Column(
                      crossAxisAlignment: CrossAxisAlignment.end,
                      mainAxisSize: MainAxisSize.min,
                      children: [
                        Text(_providerLabel(m.provider),
                            style: theme.textTheme.bodySmall?.copyWith(
                                fontWeight: FontWeight.w700,
                                color: theme.colorScheme.primary)),
                        Text('${m.tps.toStringAsFixed(1)} tok/s',
                            style: theme.textTheme.bodySmall),
                      ],
                    ),
                  ),
              ],
            ),
          ),
        const SizedBox(height: 12),

        // --- Per-user × model (with correct user names + provider) ---
        _SectionTitle('Per user · per model'),
        if (stats.perUserModel.isEmpty)
          const _Empty('No per-user model usage yet.')
        else
          Card(
            child: Column(
              children: [
                for (final entry in stats.perUserModel.entries)
                  _UserModelRow(
                    uid: entry.key,
                    displayName: _userName(entry.key),
                    models: entry.value,
                  ),
              ],
            ),
          ),
      ],
    );
  }

  String _modelLabel(String model) {
    final idx = model.lastIndexOf('/');
    return idx < 0 ? model : model.substring(idx + 1);
  }
}

class _UserModelRow extends StatelessWidget {
  const _UserModelRow({
    required this.uid,
    required this.displayName,
    required this.models,
  });

  final String uid;
  final String displayName;
  final Map<String, ModelStats> models;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final list = models.values.toList()
      ..sort((a, b) => b.tokens.compareTo(a.tokens));
    return ExpansionTile(
      dense: true,
      title: Text(displayName),
      subtitle: Text('${list.length} models · ${_sumReq(list)} requests',
          style: theme.textTheme.bodySmall),
      children: [
        for (final m in list)
          Padding(
            padding: const EdgeInsets.only(left: 20, right: 12, bottom: 4),
            child: Row(
              children: [
                Expanded(
                  child: Text(
                    '${_bare(m.model)} · ${_providerLabel(m.provider)}',
                    style: theme.textTheme.bodyMedium,
                  ),
                ),
                Text(
                  '${m.requests} req · ${_fmtInt(m.tokens)} tok · '
                  '${m.tps.toStringAsFixed(1)} tok/s',
                  style: theme.textTheme.bodySmall,
                ),
              ],
            ),
          ),
      ],
    );
  }

  int _sumReq(List<ModelStats> ms) =>
      ms.fold(0, (acc, m) => acc + m.requests);

  String _bare(String model) {
    final idx = model.lastIndexOf('/');
    return idx < 0 ? model : model.substring(idx + 1);
  }
}

class _KpiCard extends StatelessWidget {
  const _KpiCard({
    required this.label,
    required this.value,
    required this.icon,
    required this.color,
    this.onTap,
  });

  final String label;
  final String value;
  final IconData icon;
  final Color color;
  final VoidCallback? onTap;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Expanded(
      child: InkWell(
        onTap: onTap,
        borderRadius: BorderRadius.circular(8),
        child: Card(
          color: color.withValues(alpha: 0.07),
          child: Padding(
            padding: const EdgeInsets.symmetric(vertical: 12, horizontal: 8),
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                Icon(icon, size: 18, color: color),
                const SizedBox(height: 6),
                Text(value,
                    style: theme.textTheme.titleLarge?.copyWith(
                        fontWeight: FontWeight.w800, color: color)),
                Text(label, style: theme.textTheme.bodySmall),
              ],
            ),
          ),
        ),
      ),
    );
  }
}

class _SectionTitle extends StatelessWidget {
  const _SectionTitle(this.text);

  final String text;

  @override
  Widget build(BuildContext context) {
    return Padding(
      padding: const EdgeInsets.only(bottom: 6, top: 2),
      child: Text(text,
          style: const TextStyle(fontWeight: FontWeight.w700, fontSize: 14)),
    );
  }
}

class _Empty extends StatelessWidget {
  const _Empty(this.text);

  final String text;

  @override
  Widget build(BuildContext context) {
    return Padding(
      padding: const EdgeInsets.all(16),
      child: Center(
        child: Text(text,
            textAlign: TextAlign.center,
            style: Theme.of(context).textTheme.bodySmall),
      ),
    );
  }
}

String _fmtInt(int v) {
  if (v >= 1_000_000) return '${(v / 1_000_000).toStringAsFixed(1)}M';
  if (v >= 1_000) return '${(v / 1_000).toStringAsFixed(1)}K';
  return '$v';
}

String _fmtBytes(int v) {
  if (v >= 1 << 20) return '${(v / (1 << 20)).toStringAsFixed(1)} MiB';
  if (v >= 1 << 10) return '${(v / (1 << 10)).toStringAsFixed(1)} KiB';
  return '$v B';
}

String _fmtMs(double ms) {
  if (ms <= 0) return '—';
  if (ms < 1000) return '${ms.toStringAsFixed(0)}ms';
  return '${(ms / 1000).toStringAsFixed(1)}s';
}

String _fmtMoney(double v) {
  if (v <= 0) return '\$0';
  if (v >= 1000) return '\$${(v / 1000).toStringAsFixed(1)}K';
  var s = v >= 10 ? v.toStringAsFixed(1) : v.toStringAsFixed(2);
  // Trim trailing zeros ("$2.30" → "$2.3", "$10.0" → "$10").
  s = s.replaceAll(RegExp(r'\.?0+$'), '');
  return '\$$s';
}
