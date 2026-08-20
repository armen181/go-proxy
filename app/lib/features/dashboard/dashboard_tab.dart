import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:window_manager/window_manager.dart';

import '../../core/format.dart';
import '../../core/models.dart';
import '../../core/providers.dart';
import '../../widgets/quota_bar.dart';

/// Tab 1 — Dashboard: header row, one quota card per account, live request
/// line at the bottom (ARCHITECTURE.md §6.2).
class DashboardTab extends ConsumerWidget {
  const DashboardTab({super.key, required this.onOpenSettings});

  final VoidCallback onOpenSettings;

  @override
  Widget build(BuildContext context, WidgetRef ref) {
    final stateAsync = ref.watch(stateProvider);
    final lastReq = ref.watch(lastRequestProvider);

    return stateAsync.when(
      loading: () => const Center(child: CircularProgressIndicator()),
      error: (e, _) => _ErrorPanel(error: e, onRetry: () => ref.read(stateProvider.notifier).retry()),
      data: (state) {
        final paused = state.routing.paused;
        return Column(
          children: [
            _Header(
              proxyPort: state.settings.proxyPort,
              paused: paused,
              onRecheck: () => ref.read(stateProvider.notifier).recheck(),
              onOpenSettings: onOpenSettings,
            ),
            Expanded(
              child: state.accounts.isEmpty
                  ? const _EmptyAccounts()
                  : ListView.builder(
                      padding: const EdgeInsets.fromLTRB(12, 4, 12, 8),
                      itemCount: state.accounts.length,
                      itemBuilder: (_, i) =>
                          _AccountCard(account: state.accounts[i], state: state),
                    ),
            ),
            _LiveLine(request: lastReq, paused: paused),
          ],
        );
      },
    );
  }
}

class _Header extends ConsumerWidget {
  const _Header({
    required this.proxyPort,
    required this.paused,
    required this.onRecheck,
    required this.onOpenSettings,
  });

  final int proxyPort;
  final bool paused;
  final VoidCallback onRecheck;
  final VoidCallback onOpenSettings;

  @override
  Widget build(BuildContext context, WidgetRef ref) {
    return Padding(
      padding: const EdgeInsets.fromLTRB(16, 12, 12, 8),
      child: Row(
        children: [
          DragToMoveArea(
            // The title region is the drag handle for the frameless popup.
            child: Row(
              mainAxisSize: MainAxisSize.min,
              children: [
                Icon(Icons.schedule,
                    color: Theme.of(context).colorScheme.primary, size: 22),
                const SizedBox(width: 8),
                const Text('GoProxy',
                    style: TextStyle(fontSize: 18, fontWeight: FontWeight.w700)),
                const SizedBox(width: 12),
                _StatusDot(running: !paused, paused: paused),
                const SizedBox(width: 6),
                Text(
                  paused ? 'routing paused' : 'Proxy running :$proxyPort',
                  style: Theme.of(context).textTheme.bodySmall,
                ),
              ],
            ),
          ),
          const Spacer(),
          FilledButton.tonalIcon(
            onPressed: onRecheck,
            icon: const Icon(Icons.refresh, size: 16),
            label: const Text('Re-check'),
            style: FilledButton.styleFrom(
              visualDensity: VisualDensity.compact,
              padding: const EdgeInsets.symmetric(horizontal: 12),
            ),
          ),
          const SizedBox(width: 6),
          IconButton(
            tooltip: 'Settings',
            onPressed: onOpenSettings,
            icon: const Icon(Icons.settings_outlined, size: 20),
          ),
        ],
      ),
    );
  }
}

class _StatusDot extends StatelessWidget {
  const _StatusDot({required this.running, required this.paused});

  final bool running;
  final bool paused;

  @override
  Widget build(BuildContext context) {
    final color = paused ? Colors.orange : (running ? Colors.green : Colors.red);
    return Container(
      width: 10,
      height: 10,
      decoration: BoxDecoration(color: color, shape: BoxShape.circle),
    );
  }
}

class _AccountCard extends ConsumerWidget {
  const _AccountCard({required this.account, required this.state});

  final AccountView account;
  final AppState state;

  @override
  Widget build(BuildContext context, WidgetRef ref) {
    final theme = Theme.of(context);
    final preferred = account.isPreferred(state.routing.preferred);
    final cardColor = account.rateLimited
        ? Colors.red.withValues(alpha: 0.08)
        : (preferred ? Colors.green.withValues(alpha: 0.08) : null);

    final pinnedToThis = state.routing.rules
        .where((r) => r.chain.isNotEmpty && r.chain.first == account.id)
        .map((r) => r.model)
        .toList();
    final hasWildcard = state.routing.rules.any((r) => r.model == '*');
    final routeCount = pinnedToThis.length + (hasWildcard ? 1 : 0);

    return Card(
      color: cardColor,
      margin: const EdgeInsets.symmetric(vertical: 4),
      child: Padding(
        padding: const EdgeInsets.fromLTRB(14, 10, 6, 10),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Row(
              children: [
                if (preferred) ...[
                  Icon(Icons.radio_button_checked,
                      color: Colors.green.shade700, size: 18),
                  const SizedBox(width: 6),
                ],
                Expanded(
                  child: Text(account.name,
                      style: const TextStyle(fontSize: 15, fontWeight: FontWeight.w700)),
                ),
                if (account.provider == ProviderKind.commandcode)
                  Padding(
                    padding: const EdgeInsets.only(right: 6),
                    child: _Badge(label: 'Command Code', color: Colors.indigo),
                  ),
                // Egress IP per-account VPN NetNS — distinct IP per account.
                // Reads from top-level state.vpn[account.id] (account-keyed,
                // T7), falls back to provider-keyed for legacy cores.
                Builder(builder: (context) {
                  Map? entry = state.vpn[account.id] as Map?;
                  entry ??= state.vpn[account.provider.wire] as Map?;
                  entry ??= state.settings.vpn[account.provider.wire] as Map?;
                  final ip = entry?['egressIp'] as String? ?? '';
                  final connected = entry?['connected'] == true;
                  final enabled = entry?['enabled'] == true;
                  final err = entry?['error'] as String? ?? '';
                  if (ip.isNotEmpty) {
                    // Distinct IP per account — highlight duplicates.
                    final allIps = <String>[
                      for (final m in state.vpn.values)
                        if (m is Map && (m['egressIp'] as String?)?.isNotEmpty == true) m['egressIp'] as String,
                      for (final m in state.settings.vpn.values)
                        if (m is Map && (m['egressIp'] as String?)?.isNotEmpty == true) m['egressIp'] as String,
                    ];
                    final dup = allIps.where((x) => x == ip).length > 1;
                    return Padding(
                      padding: const EdgeInsets.only(right: 6),
                      child: Tooltip(
                        message: dup ? 'Duplicate IP — VPNs should differ' : 'Egress IP for ${account.name}',
                        child: _Badge(
                          label: ip,
                          color: dup ? Colors.red : Colors.teal,
                          filled: dup,
                        ),
                      ),
                    );
                  }
                  if (connected && ip.isEmpty) {
                    return Padding(
                      padding: const EdgeInsets.only(right: 6),
                      child: _Badge(label: 'connecting…', color: Colors.orange),
                    );
                  }
                  if (err.isNotEmpty) {
                    return Padding(
                      padding: const EdgeInsets.only(right: 6),
                      child: Tooltip(
                        message: err,
                        child: _Badge(label: 'VPN error', color: Colors.red),
                      ),
                    );
                  }
                  if (enabled) {
                    return Padding(
                      padding: const EdgeInsets.only(right: 6),
                      child: _Badge(label: 'VPN off', color: Colors.grey),
                    );
                  }
                  return const SizedBox.shrink();
                }),
                Text(account.keyMasked,
                    style: theme.textTheme.bodySmall?.copyWith(color: Colors.grey.shade700)),
                const SizedBox(width: 8),
                if (preferred)
                  _Badge(label: 'active', color: Colors.green, filled: true)
                else if (account.rateLimited)
                  const _Badge(label: 'rate-limited', color: Colors.red)
                else if (account.invalid)
                  const _Badge(label: 'invalid key', color: Colors.red)
                else if (!account.enabled)
                  const _Badge(label: 'paused', color: Colors.grey)
                else
                  _Badge(label: account.state == 'near-limit' ? 'near limit' : 'ok',
                      color: Colors.blueGrey),
                _AccountMenu(account: account),
              ],
            ),
            const SizedBox(height: 6),
            QuotaBar(window: account.quota.rolling, name: WindowName.rolling),
            QuotaBar(window: account.quota.weekly, name: WindowName.weekly),
            QuotaBar(window: account.quota.monthly, name: WindowName.monthly),
            if (pinnedToThis.isNotEmpty || preferred) ...[
              const SizedBox(height: 4),
              Text(
                preferred
                    ? (pinnedToThis.isEmpty
                        ? 'Routes all un-pinned models (global order)'
                        : 'Routes: ${pinnedToThis.join(', ')}'
                            '${hasWildcard ? ' · + all other models' : ''}')
                    : 'Pinned: ${pinnedToThis.join(', ')}${hasWildcard ? ' · default: global order' : ''}',
                style: theme.textTheme.bodySmall?.copyWith(color: Colors.grey.shade700),
              ),
            ],
            if (preferred && routeCount == 0 && state.accounts.length > 1) ...[
              const SizedBox(height: 2),
              Text(
                'No routing rules — all models use the global order (this account first).',
                style: theme.textTheme.bodySmall?.copyWith(color: Colors.grey.shade700),
              ),
            ],
          ],
        ),
      ),
    );
  }
}

class _Badge extends StatelessWidget {
  const _Badge({required this.label, required this.color, this.filled = false});

  final String label;
  final Color color;
  final bool filled;

  @override
  Widget build(BuildContext context) {
    // Filled badges (e.g. the ACTIVE chip) use the vivid color for the pill
    // with white text; tinted badges darken the text ~40% toward black so it
    // stays ≥4.5:1 against the light tint.
    if (filled) {
      return Container(
        padding: const EdgeInsets.symmetric(horizontal: 8, vertical: 2),
        decoration: BoxDecoration(
          color: color,
          borderRadius: BorderRadius.circular(4),
        ),
        child: Text(label.toUpperCase(),
            style: Theme.of(context)
                .textTheme
                .labelSmall
                ?.copyWith(color: Colors.white, fontWeight: FontWeight.w800)),
      );
    }
    final textColor = Color.lerp(color, Colors.black, 0.4)!;
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 2),
      decoration: BoxDecoration(
        color: color.withValues(alpha: 0.12),
        borderRadius: BorderRadius.circular(4),
      ),
      child: Text(label,
          style: Theme.of(context)
              .textTheme
              .labelSmall
              ?.copyWith(color: textColor, fontWeight: FontWeight.w700)),
    );
  }
}

class _AccountMenu extends ConsumerWidget {
  const _AccountMenu({required this.account});

  final AccountView account;

  @override
  Widget build(BuildContext context, WidgetRef ref) {
    final paused = ref.watch(routingPausedProvider);
    return PopupMenuButton<String>(
      icon: const Icon(Icons.more_vert, size: 18),
      tooltip: 'Account actions',
      onSelected: (value) async {
        final notifier = ref.read(stateProvider.notifier);
        final state = ref.read(stateProvider).value;
        final messenger = ScaffoldMessenger.of(context);
        switch (value) {
          case 'preferred':
            if (state != null) {
              try {
                await notifier.putRouting(rules: state.routing.rules, preferred: account.id);
              } catch (e) {
                messenger.showSnackBar(SnackBar(content: Text('Failed: $e')));
              }
            }
            break;
          case 'pause':
            try {
              await notifier.updateAccount(account.id, enabled: !account.enabled);
            } catch (e) {
              messenger.showSnackBar(SnackBar(content: Text('Failed: $e')));
            }
            break;
          case 'recheck':
            try {
              await notifier.recheck();
            } catch (e) {
              messenger.showSnackBar(SnackBar(content: Text('Failed: $e')));
            }
            break;
        }
      },
      itemBuilder: (_) => [
        const PopupMenuItem(value: 'preferred', child: Text('Make preferred')),
        PopupMenuItem(
            value: 'pause',
            child: Text(account.enabled ? 'Pause' : 'Resume')),
        const PopupMenuItem(value: 'recheck', child: Text('Re-check')),
        if (!paused)
          const PopupMenuItem(value: 'x', enabled: false, child: Text('—')),
      ],
    );
  }
}

class _LiveLine extends ConsumerWidget {
  const _LiveLine({required this.request, required this.paused});

  final RequestRecord? request;
  final bool paused;

  @override
  Widget build(BuildContext context, WidgetRef ref) {
    final accounts = ref.watch(accountsProvider);
    String accountName(String? id) {
      if (id == null) return '';
      for (final a in accounts) {
        if (a.id == id) return a.name;
      }
      return id;
    }

    return Material(
      color: Theme.of(context).colorScheme.surfaceContainerHighest.withValues(alpha: 0.6),
      child: InkWell(
        onTap: () => _showRequestLog(context, ref),
        child: Padding(
          padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 8),
          child: Row(
            children: [
              Icon(paused ? Icons.pause_circle : Icons.bolt,
                  size: 16, color: paused ? Colors.orange : Colors.green),
              const SizedBox(width: 8),
              Expanded(
                child: request == null
                    ? Text('Live: no requests yet',
                        style: Theme.of(context).textTheme.bodySmall)
                    : Text(
                        '${formatLatency(request!.latencyMs)} · '
                        '${request!.model} → ${accountName(request!.accountId)} '
                        '${request!.ok ? '✓' : '✗'} (${request!.status})'
                        '${request!.tokens != null ? ' · ${formatTokens(request!.tokens!.sum)}' : ''}'
                        '${request!.estimatedCost != null && request!.estimatedCost! > 0 ? ' · ${formatMoney(request!.estimatedCost!)}' : ''}'
                        '${request!.bridged ? ' · vision:${request!.visionEngine.isEmpty ? 'auto' : request!.visionEngine}' : ''}'
                        '${request!.error != null ? ' · ${request!.error}' : ''}',
                        style: Theme.of(context).textTheme.bodySmall,
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                      ),
              ),
              const Icon(Icons.chevron_right, size: 16),
            ],
          ),
        ),
      ),
    );
  }

  void _showRequestLog(BuildContext context, WidgetRef ref) {
    final reqs = ref.read(requestsProvider);
    final accounts = ref.read(accountsProvider);
    String accountName(String? id) {
      if (id == null) return '';
      for (final a in accounts) {
        if (a.id == id) return a.name;
      }
      return id;
    }

    showDialog<void>(
      context: context,
      builder: (context) => AlertDialog(
        title: const Text('Request log'),
        content: SizedBox(
          width: 560,
          height: 420,
          child: reqs.isEmpty
              ? const Center(child: Text('No requests yet'))
              : ListView.separated(
                  itemCount: reqs.length,
                  separatorBuilder: (_, _) => const Divider(height: 1),
                  itemBuilder: (_, i) {
                    final r = reqs[i];
                    return ListTile(
                      dense: true,
                      leading: Icon(r.ok ? Icons.check_circle : Icons.error,
                          color: r.ok ? Colors.green : Colors.red, size: 18),
                      title: Row(
                        children: [
                          Flexible(
                            child: Text(
                                '${r.model} → ${accountName(r.accountId)}'),
                          ),
                          if (r.mirrored) ...[
                            const SizedBox(width: 6),
                            const _Badge(label: 'mirror', color: Colors.deepPurple),
                          ],
                          if (r.replayId.isNotEmpty) ...[
                            const SizedBox(width: 6),
                            const _Badge(label: 'replay', color: Colors.teal),
                          ],
                          if (r.cacheHit) ...[
                            const SizedBox(width: 6),
                            const _Badge(label: 'cache', color: Colors.blueGrey),
                          ],
                          if (r.bridged) ...[
                            const SizedBox(width: 6),
                            Tooltip(
                              message: r.visionEngine.isEmpty
                                  ? 'Image read by an automatic vision engine'
                                  : 'Image read by ${r.visionEngine}',
                              child: _Badge(
                                label: 'vision',
                                color: Colors.orange.shade800,
                              ),
                            ),
                          ],
                        ],
                      ),
                      subtitle: Text(
                        '${r.time.toLocal().toIso8601String()} · ${r.status} · '
                        '${formatLatency(r.latencyMs)}'
                        '${r.tokens != null ? ' · ${formatTokens(r.tokens!.sum)}' : ''}'
                        '${r.estimatedCost != null && r.estimatedCost! > 0 ? ' · ${formatMoney(r.estimatedCost!)}' : ''}'
                        '${r.error != null ? ' · ${r.error}' : ''}',
                        maxLines: 2,
                        overflow: TextOverflow.ellipsis,
                      ),
                      trailing: (r.captured && r.id.isNotEmpty)
                          ? TextButton(
                              onPressed: () => _replay(context, ref, r),
                              child: const Text('Replay'),
                            )
                          : null,
                    );
                  },
                ),
        ),
        actions: [
          TextButton(onPressed: () => Navigator.pop(context), child: const Text('Close')),
        ],
      ),
    );
  }

  Future<void> _replay(
      BuildContext context, WidgetRef ref, RequestRecord record) async {
    final messenger = ScaffoldMessenger.of(context);
    try {
      final result = await ref.read(adminClientProvider).replayRequest(record.id);
      final status = result['status'];
      messenger.showSnackBar(SnackBar(
          content: Text('Replayed ${record.model}: '
              'HTTP ${status ?? '?'} (${result['latencyMs'] ?? '?'} ms)')));
      // Refresh the request log so the replay record appears.
      ref.invalidate(recentRequestsProvider);
    } catch (e) {
      messenger.showSnackBar(SnackBar(content: Text('Replay failed: $e')));
    }
  }
}

class _EmptyAccounts extends StatelessWidget {
  const _EmptyAccounts();

  @override
  Widget build(BuildContext context) {
    return Center(
      child: Column(
        mainAxisAlignment: MainAxisAlignment.center,
        children: [
          Icon(Icons.account_circle_outlined, size: 48, color: Colors.grey.shade500),
          const SizedBox(height: 12),
          const Text('No accounts yet — add your first OpenCode Go key in the Accounts tab.'),
        ],
      ),
    );
  }
}

class _ErrorPanel extends StatelessWidget {
  const _ErrorPanel({required this.error, required this.onRetry});

  final Object error;
  final VoidCallback onRetry;

  @override
  Widget build(BuildContext context) {
    return Center(
      child: Padding(
        padding: const EdgeInsets.all(24),
        child: Column(
          mainAxisAlignment: MainAxisAlignment.center,
          children: [
            const Icon(Icons.error_outline, size: 40, color: Colors.red),
            const SizedBox(height: 12),
            const Text('Core not reachable'),
            const SizedBox(height: 8),
            Text('$error', textAlign: TextAlign.center),
            const SizedBox(height: 16),
            FilledButton(onPressed: onRetry, child: const Text('Retry')),
          ],
        ),
      ),
    );
  }
}
