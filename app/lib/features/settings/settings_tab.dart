import 'dart:convert';
import 'dart:io';

import 'package:file_picker/file_picker.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';

import '../../core/models.dart';
import '../../core/providers.dart';

/// Tab 4 — Settings: proxy port, switch threshold slider, poll interval,
/// autostart toggle (best-effort on Linux), pause-routing kill switch, core
/// version + data dir link.
class SettingsTab extends ConsumerWidget {
  const SettingsTab({super.key});

  @override
  Widget build(BuildContext context, WidgetRef ref) {
    final stateAsync = ref.watch(stateProvider);
    final sidecar = ref.watch(sidecarProvider);
    final coreVersion = ref.watch(coreVersionProvider);

    return stateAsync.when(
      loading: () => const Center(child: CircularProgressIndicator()),
      error: (e, _) => Center(child: Text('$e')),
      data: (state) {
        final settings = state.settings;
        final paused = state.routing.paused;
        // Masonry sections — keep all 15 cards with same children/behavior,
        // just reflowed into column-packed layout to eliminate row-height gaps.
        final sections = <Widget>[
            _Section(
              title: 'Proxy',
              children: [
                _PortField(
                  proxyPort: settings.proxyPort,
                  onSave: (port) => _savePort(context, ref, settings, port),
                ),
                const SizedBox(height: 8),
                Text(
                  'opencode config: "baseURL": "http://127.0.0.1:${settings.proxyPort}"',
                  style: Theme.of(context).textTheme.bodySmall?.copyWith(
                        color: Colors.grey.shade700,
                        fontFamily: 'monospace',
                      ),
                ),
              ],
            ),
            _Section(
              title: 'Switching',
              children: [
                Row(
                  children: [
                    Text(
                        'Switch threshold: ${(settings.switchThreshold * 100).round()}%'),
                    const Spacer(),
                    TextButton(
                      onPressed: () => ref.read(stateProvider.notifier).recheck(),
                      child: const Text('Re-check quotas'),
                    ),
                  ],
                ),
                Slider(
                  value: settings.switchThreshold.clamp(0.50, 1.00),
                  min: 0.50,
                  max: 1.00,
                  divisions: 50,
                  label: '${(settings.switchThreshold * 100).round()}%',
                  onChanged: (v) {
                    ref
                        .read(stateProvider.notifier)
                        .saveSettings(settings.copyWith(switchThreshold: v));
                  },
                ),
                Text(
                  'An account is skipped once any window reaches this percentage '
                  '(ARCHITECTURE.md §5.3).',
                  style: Theme.of(context).textTheme.bodySmall,
                ),
                const SizedBox(height: 12),
                DropdownButtonFormField<int>(
                  initialValue: settings.pollIntervalSec,
                  decoration: const InputDecoration(
                    labelText: 'Quota poll interval',
                    border: OutlineInputBorder(),
                  ),
                  items: const [
                    DropdownMenuItem(value: 15, child: Text('15 s')),
                    DropdownMenuItem(value: 30, child: Text('30 s')),
                    DropdownMenuItem(value: 60, child: Text('60 s')),
                    DropdownMenuItem(value: 120, child: Text('2 min')),
                    DropdownMenuItem(value: 300, child: Text('5 min')),
                  ],
                  onChanged: (v) {
                    if (v != null) {
                      ref
                          .read(stateProvider.notifier)
                          .saveSettings(settings.copyWith(pollIntervalSec: v));
                    }
                  },
                ),
              ],
            ),
            _Section(
              title: 'Startup',
              children: [
                SwitchListTile(
                  contentPadding: EdgeInsets.zero,
                  title: const Text('Launch at login'),
                  subtitle: const Text('Best-effort: writes ~/.config/autostart/goproxy.desktop '
                      '(Linux). Packaging milestone adds Windows/macOS support.'),
                  value: settings.autostart,
                  onChanged: (v) async {
                    try {
                      if (Platform.isLinux) {
                        await _writeLinuxAutostart(v);
                      }
                      await ref
                          .read(stateProvider.notifier)
                          .saveSettings(settings.copyWith(autostart: v));
                    } catch (e) {
                      if (context.mounted) {
                        ScaffoldMessenger.of(context).showSnackBar(
                            SnackBar(content: Text('Autostart failed: $e')));
                      }
                    }
                  },
                ),
              ],
            ),
            _Section(
              title: 'Notifications',
              children: [
                SwitchListTile(
                  contentPadding: EdgeInsets.zero,
                  title: const Text('Desktop notifications'),
                  subtitle: const Text('Notify on account switch / all accounts '
                      'limited (ARCHITECTURE.md §14 Q4). Requires a notification '
                      'daemon (DBus).'),
                  value: settings.notifications,
                  onChanged: (v) async {
                    try {
                      await ref
                          .read(stateProvider.notifier)
                          .saveSettings(settings.copyWith(notifications: v));
                    } catch (e) {
                      if (context.mounted) {
                        ScaffoldMessenger.of(context).showSnackBar(
                            SnackBar(content: Text('Save failed: $e')));
                      }
                    }
                  },
                ),
              ],
            ),
            _GlobalVpnSection(settings: settings),
            _Section(
              title: 'Response cache',
              children: [
                SwitchListTile(
                  contentPadding: EdgeInsets.zero,
                  title: const Text('Cache responses locally'),
                  subtitle: const Text('Serve identical non-streaming requests '
                      'from memory instead of re-billing upstream (no token '
                      'usage). Streaming requests are never cached.'),
                  value: settings.responseCache,
                  onChanged: (v) async {
                    try {
                      await ref
                          .read(stateProvider.notifier)
                          .saveSettings(settings.copyWith(responseCache: v));
                    } catch (e) {
                      if (context.mounted) {
                        ScaffoldMessenger.of(context).showSnackBar(
                            SnackBar(content: Text('Save failed: $e')));
                      }
                    }
                  },
                ),
                const SizedBox(height: 8),
                _CacheSizeField(
                  maxMB: settings.responseCacheMaxMB,
                  enabled: settings.responseCache,
                  onSave: (mb) async {
                    if (mb == null || mb < 1) {
                      if (context.mounted) {
                        ScaffoldMessenger.of(context).showSnackBar(
                            const SnackBar(content: Text('Cache size must be at least 1 MB')));
                      }
                      return;
                    }
                    try {
                      await ref
                          .read(stateProvider.notifier)
                          .saveSettings(settings.copyWith(responseCacheMaxMB: mb));
                    } catch (e) {
                      if (context.mounted) {
                        ScaffoldMessenger.of(context).showSnackBar(
                            SnackBar(content: Text('Save failed: $e')));
                      }
                    }
                  },
                ),
              ],
            ),
            _Section(
              title: 'Request capture & mirroring',
              children: [
                SwitchListTile(
                  contentPadding: EdgeInsets.zero,
                  title: const Text('Capture request bodies'),
                  subtitle: const Text('Store request bodies locally so they '
                      'can be replayed later. Off keeps the request log '
                      'content-free (privacy).'),
                  value: settings.captureBodies,
                  onChanged: (v) async {
                    try {
                      await ref
                          .read(stateProvider.notifier)
                          .saveSettings(settings.copyWith(captureBodies: v));
                    } catch (e) {
                      if (context.mounted) {
                        ScaffoldMessenger.of(context).showSnackBar(
                            SnackBar(content: Text('Save failed: $e')));
                      }
                    }
                  },
                ),
                const SizedBox(height: 8),
                _BodiesSizeField(
                  maxMB: settings.replayMaxBodiesMB,
                  enabled: settings.captureBodies,
                  onSave: (mb) async {
                    if (mb == null || mb < 1) {
                      if (context.mounted) {
                        ScaffoldMessenger.of(context).showSnackBar(
                            const SnackBar(content: Text('Max bodies must be at least 1 MB')));
                      }
                      return;
                    }
                    try {
                      await ref
                          .read(stateProvider.notifier)
                          .saveSettings(settings.copyWith(replayMaxBodiesMB: mb));
                    } catch (e) {
                      if (context.mounted) {
                        ScaffoldMessenger.of(context).showSnackBar(
                            SnackBar(content: Text('Save failed: $e')));
                      }
                    }
                  },
                ),
                const Divider(height: 24),
                SwitchListTile(
                  contentPadding: EdgeInsets.zero,
                  title: const Text('Mirror requests'),
                  subtitle: const Text('Forward a copy of every non-streaming '
                      'request to another account (best-effort; failures never '
                      'affect the primary response).'),
                  value: settings.mirrorEnabled,
                  onChanged: (v) async {
                    try {
                      await ref
                          .read(stateProvider.notifier)
                          .saveSettings(settings.copyWith(mirrorEnabled: v));
                    } catch (e) {
                      if (context.mounted) {
                        ScaffoldMessenger.of(context).showSnackBar(
                            SnackBar(content: Text('Save failed: $e')));
                      }
                    }
                  },
                ),
                const SizedBox(height: 8),
                DropdownButtonFormField<String>(
                  initialValue: settings.mirrorAccountId.isEmpty
                      ? null
                      : settings.mirrorAccountId,
                  decoration: const InputDecoration(
                    labelText: 'Mirror account',
                    border: OutlineInputBorder(),
                  ),
                  items: [
                    if (state.accounts.isEmpty)
                      const DropdownMenuItem(
                          value: null, child: Text('No accounts yet')),
                    for (final a in state.accounts)
                      DropdownMenuItem(
                          value: a.id,
                          child: Text(
                              '${a.name} (${a.provider.label})')),
                  ],
                  onChanged: (v) async {
                    if (v == null) return;
                    try {
                      await ref
                          .read(stateProvider.notifier)
                          .saveSettings(settings.copyWith(mirrorAccountId: v));
                    } catch (e) {
                      if (context.mounted) {
                        ScaffoldMessenger.of(context).showSnackBar(
                            SnackBar(content: Text('Save failed: $e')));
                      }
                    }
                  },
                ),
                const SizedBox(height: 8),
                _MirrorTextField(
                  label: 'Mirror model override',
                  hint: 'Empty = same model',
                  value: settings.mirrorModelOverride,
                  onSave: (v) async {
                    try {
                      await ref
                          .read(stateProvider.notifier)
                          .saveSettings(
                              settings.copyWith(mirrorModelOverride: v));
                    } catch (e) {
                      if (context.mounted) {
                        ScaffoldMessenger.of(context).showSnackBar(
                            SnackBar(content: Text('Save failed: $e')));
                      }
                    }
                  },
                ),
                const SizedBox(height: 8),
                _MirrorTextField(
                  label: 'Mirror endpoint',
                  hint: 'Empty = mirror account upstream',
                  value: settings.mirrorEndpoint,
                  onSave: (v) async {
                    try {
                      await ref
                          .read(stateProvider.notifier)
                          .saveSettings(settings.copyWith(mirrorEndpoint: v));
                    } catch (e) {
                      if (context.mounted) {
                        ScaffoldMessenger.of(context).showSnackBar(
                            SnackBar(content: Text('Save failed: $e')));
                      }
                    }
                  },
                ),
              ],
            ),
            _Section(
              title: 'Webhook alerts',
              children: [
                _WebhookUrlField(
                  url: settings.webhookURL,
                  onSave: (v) async {
                    try {
                      await ref
                          .read(stateProvider.notifier)
                          .saveSettings(settings.copyWith(webhookURL: v));
                    } catch (e) {
                      if (context.mounted) {
                        ScaffoldMessenger.of(context).showSnackBar(
                            SnackBar(content: Text('Save failed: $e')));
                      }
                    }
                  },
                ),
                const SizedBox(height: 8),
                _WebhookSecretField(
                  secretSet: settings.webhookSecretSet,
                  onSave: (v) async {
                    try {
                      await ref
                          .read(stateProvider.notifier)
                          .saveSettings(settings.copyWith(webhookSecret: v));
                    } catch (e) {
                      if (context.mounted) {
                        ScaffoldMessenger.of(context).showSnackBar(
                            SnackBar(content: Text('Save failed: $e')));
                      }
                    }
                  },
                ),
                const SizedBox(height: 12),
                const Text('Events',
                    style: TextStyle(fontSize: 13, fontWeight: FontWeight.w600)),
                const SizedBox(height: 4),
                Text(
                  'POST a webhook when these events fire. account.state only '
                  'fires for rate-limited/invalid transitions; quota.updated '
                  'only when an account state changes.',
                  style: Theme.of(context).textTheme.bodySmall,
                ),
                const SizedBox(height: 4),
                Wrap(
                  spacing: 8,
                  runSpacing: 4,
                  children: [
                    for (final name in _webhookEventNames)
                      FilterChip(
                        label: Text(_webhookEventLabel(name)),
                        selected: settings.webhookEvents.isEmpty
                            ? _defaultWebhookEvents.contains(name)
                            : settings.webhookEvents.contains(name),
                        onSelected: (sel) {
                          final base = settings.webhookEvents.isEmpty
                              ? List<String>.from(_defaultWebhookEvents)
                              : List<String>.from(settings.webhookEvents);
                          final next = Set<String>.from(base);
                          if (sel) {
                            next.add(name);
                          } else {
                            next.remove(name);
                          }
                          ref
                              .read(stateProvider.notifier)
                              .saveSettings(
                                  settings.copyWith(webhookEvents: next.toList()));
                        },
                      ),
                  ],
                ),
              ],
            ),
            _VisionBridgeSection(state: state, settings: settings),
            _Section(
              title: 'Tool result aging',
              children: [
                SwitchListTile(
                  contentPadding: EdgeInsets.zero,
                  title: const Text('Compact old tool results'),
                  subtitle: const Text('After the model has acted on a large '
                      'tool result, replace it in the forwarded body with a '
                      'compact receipt (size, sha256, preview) to cut '
                      're-billed input tokens. Opt-in — receipts only by '
                      'default; retentionTTLDays > 0 parks the originals '
                      'privately (tool output content).'),
                  value: _agingOf(settings)['enabled'],
                  onChanged: (v) async {
                    await _saveAging(context, ref, settings, {'enabled': v});
                  },
                ),
                const SizedBox(height: 8),
                _AgingField(
                  label: 'Min bytes',
                  hint: '32768',
                  value: '${_agingOf(settings)['minBytes'] == 0 ? 32768 : _agingOf(settings)['minBytes']}',
                  enabled: _agingOf(settings)['enabled'],
                  validate: (v) {
                    final n = int.tryParse(v);
                    if (n == null || n < 1024) {
                      return 'Min bytes must be >= 1024';
                    }
                    return null;
                  },
                  onSave: (v) => _saveAging(
                      context, ref, settings, {'minBytes': int.parse(v)}),
                ),
                const SizedBox(height: 8),
                _AgingField(
                  label: 'Frontier',
                  hint: '4',
                  value: '${_agingOf(settings)['frontier'] == 0 ? 4 : _agingOf(settings)['frontier']}',
                  enabled: _agingOf(settings)['enabled'],
                  validate: (v) {
                    final n = int.tryParse(v);
                    if (n == null || n < 1) {
                      return 'Frontier must be >= 1';
                    }
                    return null;
                  },
                  onSave: (v) => _saveAging(
                      context, ref, settings, {'frontier': int.parse(v)}),
                ),
                const SizedBox(height: 8),
                _AgingField(
                  label: 'Retention TTL (days)',
                  hint: '0 = receipts only',
                  value:
                      '${_agingOf(settings)['retentionTtlDays']}',
                  enabled: _agingOf(settings)['enabled'],
                  validate: (v) {
                    final n = int.tryParse(v);
                    if (n == null || n < 0 || n > 365) {
                      return 'Retention must be 0..365 days';
                    }
                    return null;
                  },
                  onSave: (v) => _saveAging(context, ref, settings,
                      {'retentionTtlDays': int.parse(v)}),
                ),
                const SizedBox(height: 8),
                Text(
                  'Retention originals are command/tool output — stored '
                  'owner-private (0700), TTL\'d, and excluded from exports. '
                  'The receipt itself carries the first/last 1 KiB of the '
                  'original by design.',
                  style: Theme.of(context).textTheme.bodySmall,
                ),
              ],
            ),
            _Section(
              title: 'Redaction',
              children: [
                SwitchListTile(
                  contentPadding: EdgeInsets.zero,
                  title: const Text('Redact captured data'),
                  subtitle: const Text('Scrub API keys, emails, IPs and '
                      'matching patterns from captured request bodies and '
                      'error messages. Sending stays untouched.'),
                  value: settings.redactEnabled,
                  onChanged: (v) async {
                    try {
                      await ref
                          .read(stateProvider.notifier)
                          .saveSettings(settings.copyWith(redactEnabled: v));
                    } catch (e) {
                      if (context.mounted) {
                        ScaffoldMessenger.of(context).showSnackBar(
                            SnackBar(content: Text('Save failed: $e')));
                      }
                    }
                  },
                ),
                const SizedBox(height: 8),
                _RedactionTextField(
                  label: 'Replacement',
                  hint: '[REDACTED]',
                  value: settings.redactReplacement,
                  enabled: settings.redactEnabled,
                  onSave: (v) async {
                    try {
                      await ref
                          .read(stateProvider.notifier)
                          .saveSettings(settings.copyWith(redactReplacement: v));
                    } catch (e) {
                      if (context.mounted) {
                        ScaffoldMessenger.of(context).showSnackBar(
                            SnackBar(content: Text('Save failed: $e')));
                      }
                    }
                  },
                ),
                const SizedBox(height: 8),
                _RedactionPatternsField(
                  patterns: settings.redactPatterns,
                  enabled: settings.redactEnabled,
                  onSave: (patterns) async {
                    try {
                      await ref
                          .read(stateProvider.notifier)
                          .saveSettings(settings.copyWith(redactPatterns: patterns));
                    } catch (e) {
                      if (context.mounted) {
                        ScaffoldMessenger.of(context).showSnackBar(
                            SnackBar(content: Text('Save failed: $e')));
                      }
                    }
                  },
                ),
                const SizedBox(height: 8),
                Text(
                  'Applied to captured request bodies and error messages. '
                  'Sending stays untouched.',
                  style: Theme.of(context).textTheme.bodySmall,
                ),
              ],
            ),
            _Section(
              title: 'Kill switch',
              children: [
                SwitchListTile(
                  contentPadding: EdgeInsets.zero,
                  title: const Text('Pause routing'),
                  subtitle: Text(paused
                      ? 'Routing is paused — the proxy rejects all requests.'
                      : 'Stop proxying immediately (emergency stop).'),
                  value: paused,
                  activeTrackColor: Colors.red.shade300,
                  onChanged: (v) {
                    final notifier = ref.read(stateProvider.notifier);
                    if (v) {
                      notifier.pauseRouting();
                    } else {
                      notifier.resumeRouting();
                    }
                  },
                ),
              ],
            ),
            _Section(
              title: 'Backup',
              children: [
                ListTile(
                  contentPadding: EdgeInsets.zero,
                  leading: const Icon(Icons.save_alt),
                  title: const Text('Export config'),
                  subtitle: const Text('Accounts, routing, settings and prices '
                      '(keys are omitted — use “Export with keys” for a full '
                      'restore).'),
                  onTap: () => _exportConfig(context, ref, keys: false),
                ),
                ListTile(
                  contentPadding: EdgeInsets.zero,
                  leading: const Icon(Icons.key),
                  title: const Text('Export config with keys'),
                  subtitle: const Text('Same as above but includes account keys — '
                      'required to restore on another machine. Handle the file '
                      'securely.'),
                  onTap: () => _exportConfig(context, ref, keys: true),
                ),
                ListTile(
                  contentPadding: EdgeInsets.zero,
                  leading: const Icon(Icons.restore),
                  title: const Text('Import config'),
                  subtitle: const Text('Pick a goproxy-config.json and replace the '
                      'current config (accounts, routing, settings, prices).'),
                  onTap: () => _importConfig(context, ref),
                ),
                ListTile(
                  contentPadding: EdgeInsets.zero,
                  leading: const Icon(Icons.receipt_long),
                  title: const Text('Export request log'),
                  subtitle: const Text('Download the request history as JSONL.'),
                  onTap: () => _exportRequests(context, ref),
                ),
                ListTile(
                  contentPadding: EdgeInsets.zero,
                  leading: const Icon(Icons.query_stats),
                  title: const Text('Export stats'),
                  subtitle: const Text('Download the full usage stats snapshot as JSON.'),
                  onTap: () => _exportStats(context, ref),
                ),
              ],
            ),
            _Section(
              title: 'Observability',
              children: [
                _MetricsEndpointTile(
                  adminPort: settings.adminPort,
                  metricsPath: state.metricsPath,
                  adminToken: sidecar.token,
                ),
                const SizedBox(height: 4),
                Text(
                  'Prometheus scrape config:',
                  style: Theme.of(context).textTheme.bodySmall,
                ),
                const SizedBox(height: 4),
                Container(
                  width: double.infinity,
                  padding: const EdgeInsets.all(8),
                  decoration: BoxDecoration(
                    color: Colors.grey.shade100,
                    borderRadius: BorderRadius.circular(4),
                  ),
                  child: Text(
                    'scrape_configs:\n'
                    '  - job_name: goproxy\n'
                    '    metrics_path: ${state.metricsPath}\n'
                    '    scheme: http\n'
                    '    static_configs:\n'
                    '      - targets: ["127.0.0.1:${settings.adminPort}"]\n'
                    '    params:\n'
                    '      token: ["<admin-token>"]',
                    style: TextStyle(
                      fontSize: 11,
                      fontFamily: 'monospace',
                      color: Colors.grey.shade800,
                    ),
                  ),
                ),
              ],
            ),
            _Section(
              title: 'Core',
              children: [
                ListTile(
                  contentPadding: EdgeInsets.zero,
                  leading: const Icon(Icons.memory),
                  title: const Text('Core daemon'),
                  subtitle: Text('goproxyd v$coreVersion · admin ${sidecar.ports.adminBase}'),
                ),
                ListTile(
                  contentPadding: EdgeInsets.zero,
                  leading: const Icon(Icons.folder_outlined),
                  title: const Text('Data directory'),
                  subtitle: Text(sidecar.effectiveDataDir),
                  onTap: () async {
                    try {
                      await Process.start(
                        'xdg-open',
                        [sidecar.effectiveDataDir],
                        mode: ProcessStartMode.detached,
                      );
                    } catch (e) {
                      if (context.mounted) {
                        ScaffoldMessenger.of(context).showSnackBar(
                            SnackBar(content: Text('Cannot open directory: $e')));
                      }
                    }
                  },
                ),
              ],
            ),
          ];
        // Column-balanced masonry: order by estimated height so tall cards
        // (Vision bridge, Tool result aging, Request capture, Webhook) don't
        // force empty space beside short cards (Startup, Notifications, Kill
        // switch). No new dep — pure Flutter Row + Expanded columns.
        return LayoutBuilder(
          builder: (context, constraints) {
            final w = constraints.maxWidth;
            final cols = w < 700 ? 1 : w < 1100 ? 2 : 3;
            if (cols == 1) {
              return ListView(
                padding: const EdgeInsets.all(16),
                children: sections,
              );
            }
            // Greedy shortest-column packing by estimated height.
            const est = <int>[2, 3, 1, 1, 3, 2, 6, 4, 5, 5, 3, 1, 4, 3, 2];
            final colHeights = List<int>.filled(cols, 0);
            final colChildren = List<List<Widget>>.generate(cols, (_) => []);
            for (var i = 0; i < sections.length; i++) {
              final h = i < est.length ? est[i] : 2;
              var min = 0;
              for (var c = 1; c < cols; c++) {
                if (colHeights[c] < colHeights[min]) min = c;
              }
              colChildren[min].add(sections[i]);
              colHeights[min] += h;
            }
            return SingleChildScrollView(
              padding: const EdgeInsets.all(16),
              child: Row(
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  for (var c = 0; c < cols; c++)
                    Expanded(
                      child: Padding(
                        padding: EdgeInsets.only(
                          left: c == 0 ? 0 : 6,
                          right: c == cols - 1 ? 0 : 6,
                        ),
                        child: Column(
                          crossAxisAlignment: CrossAxisAlignment.stretch,
                          children: colChildren[c],
                        ),
                      ),
                    ),
                ],
              ),
            );
          },
        );
      },
    );
  }

  Future<void> _savePort(BuildContext context, WidgetRef ref, AppSettings settings, int? port) async {
    if (port == null || port < 1 || port > 65535) {
      if (context.mounted) {
        ScaffoldMessenger.of(context).showSnackBar(
            const SnackBar(content: Text('Invalid port')));
      }
      return;
    }
    try {
      await ref
          .read(stateProvider.notifier)
          .saveSettings(settings.copyWith(proxyPort: port));
    } catch (e) {
      if (context.mounted) {
        ScaffoldMessenger.of(context)
            .showSnackBar(SnackBar(content: Text('Save failed: $e')));
      }
    }
  }

  /// The resolved tool-result aging settings map (mirrors the core's
  /// toolResultAgingSnapshot defaults; the web UI owns the same merge).
  static Map<String, dynamic> _agingOf(AppSettings settings) {
    final cur = settings.toolResultAging ?? const <String, dynamic>{};
    return {
      'enabled': cur['enabled'] == true,
      'minBytes': cur['minBytes'] is int ? cur['minBytes'] as int : 0,
      'frontier': cur['frontier'] is int ? cur['frontier'] as int : 0,
      'retentionTtlDays': cur['retentionTtlDays'] is int
          ? cur['retentionTtlDays'] as int
          : 0,
    };
  }

  /// Saves a patch to the nested toolResultAging block — merge, never
  /// replace (mirrors the web UI's saveTa). The block is sent explicitly so
  /// the core persists the operator's answer (three-case semantics).
  Future<void> _saveAging(BuildContext context, WidgetRef ref,
      AppSettings settings, Map<String, dynamic> patch) async {
    final next = _agingOf(settings)..addAll(patch);
    try {
      await ref
          .read(stateProvider.notifier)
          .saveSettings(settings.copyWith(toolResultAging: next));
    } catch (e) {
      if (context.mounted) {
        ScaffoldMessenger.of(context).showSnackBar(
            SnackBar(content: Text('Save failed: $e')));
      }
    }
  }

  /// The resolved vision bridge settings from the nested map (mirrors the
  /// web UI's vbBase() — defaults for absent sub-fields, wire-shape safe).
  static VisionBridgeSettings _visionOf(AppSettings settings) {
    final cur = settings.visionBridge;
    if (cur == null) return const VisionBridgeSettings();
    return VisionBridgeSettings.fromJson(cur);
  }

  /// Saves a patch to the nested visionBridge block — merge, never replace
  /// (mirrors the web UI's saveVb and the desktop's own _saveAging). The full
  /// nested map is sent explicitly so the core persists the operator's answer
  /// (three-case semantics: never configured / configured off / on).
  Future<void> _saveVision(BuildContext context, WidgetRef ref,
      AppSettings settings, Map<String, dynamic> patch) async {
    final base = _visionOf(settings);
    LocalVision? local = base.local;
    if (patch.containsKey('local')) {
      final raw = patch['local'];
      local = (raw is Map<String, dynamic> && raw.isNotEmpty)
          ? LocalVision.fromJson(raw)
          : null;
    }
    final next = VisionBridgeSettings(
      enabled: patch['enabled'] as bool? ?? base.enabled,
      engine: patch['engine'] as String? ?? base.engine,
      effort: patch['effort'] as String? ?? base.effort,
      provider: patch['provider'] as String? ?? base.provider,
      visionModel: patch['visionModel'] as String? ?? base.visionModel,
      local: local,
    );
    try {
      await ref
          .read(stateProvider.notifier)
          .saveSettings(settings.copyWith(visionBridge: next.toJson()));
    } catch (e) {
      if (context.mounted) {
        ScaffoldMessenger.of(context).showSnackBar(
            SnackBar(content: Text('Save failed: $e')));
      }
    }
  }

  static Future<void> _saveVisionStatic(BuildContext context, WidgetRef ref,
      AppSettings settings, Map<String, dynamic> patch) async {
    final base = _visionOf(settings);
    LocalVision? local = base.local;
    if (patch.containsKey('local')) {
      final raw = patch['local'];
      local = (raw is Map<String, dynamic> && raw.isNotEmpty) ? LocalVision.fromJson(raw) : null;
    }
    final next = VisionBridgeSettings(enabled: patch['enabled'] as bool? ?? base.enabled, engine: patch['engine'] as String? ?? base.engine, effort: patch['effort'] as String? ?? base.effort, provider: patch['provider'] as String? ?? base.provider, visionModel: patch['visionModel'] as String? ?? base.visionModel, local: local);
    try { await ref.read(stateProvider.notifier).saveSettings(settings.copyWith(visionBridge: next.toJson())); } catch (e) { if (context.mounted) ScaffoldMessenger.of(context).showSnackBar(SnackBar(content: Text('Save failed: $e'))); }
  }
  static Future<void> _saveVisionLocalStatic(BuildContext context, WidgetRef ref,
      AppSettings settings, {String? url, String? model}) async {
    final base = _visionOf(settings);
    final cur = base.local ?? const LocalVision();
    final nextUrl = url ?? cur.baseUrl;
    final nextModel = model ?? cur.model;
    final local = nextUrl.trim().isEmpty ? null : LocalVision(baseUrl: nextUrl.trim(), model: nextModel.trim());
    await _saveVisionStatic(context, ref, settings, {'local': local?.toJson() ?? const {}});
  }

  /// Saves one local-endpoint field. The local block is replaced as a whole
  /// from the two fields (like the web UI's saveLocal): an empty URL clears
  /// the local engine.
  Future<void> _saveVisionLocal(BuildContext context, WidgetRef ref,
      AppSettings settings, {String? url, String? model}) async {
    final base = _visionOf(settings);
    final cur = base.local ?? const LocalVision();
    final nextUrl = url ?? cur.baseUrl;
    final nextModel = model ?? cur.model;
    final local = nextUrl.trim().isEmpty
        ? null
        : LocalVision(baseUrl: nextUrl.trim(), model: nextModel.trim());
    await _saveVision(context, ref, settings,
        {'local': local?.toJson() ?? const {}});
  }

  /// Tests the configured vision engine. There is no dedicated test endpoint,
  /// so this reuses the account probe (POST /api/accounts/{id}/test) when the
  /// engine is an account id; a model-id engine (or empty) shows a hint.
  Future<void> _testEngine(
      BuildContext context, WidgetRef ref, AppSettings settings) async {
    final engine = _visionOf(settings).engine.trim();
    if (engine.isEmpty) {
      if (context.mounted) {
        ScaffoldMessenger.of(context).showSnackBar(
            const SnackBar(content: Text('Set an engine first')));
      }
      return;
    }
    final state = ref.read(stateProvider).value;
    final account = state?.accountById(engine);
    try {
      if (account != null) {
        await ref.read(adminClientProvider).testAccount(engine);
        if (context.mounted) {
          ScaffoldMessenger.of(context).showSnackBar(SnackBar(
              content: Text('Engine "$engine" probed OK (account test).')));
        }
      } else {
        if (context.mounted) {
          ScaffoldMessenger.of(context).showSnackBar(SnackBar(
              content: Text(
                  'Engine "$engine" is not a known account — the bridge '
                  'resolves it as a model id on the next bridged request.')));
        }
      }
    } catch (e) {
      if (context.mounted) {
        ScaffoldMessenger.of(context).showSnackBar(
            SnackBar(content: Text('Engine test failed: $e')));
      }
    }
  }

  void _snack(BuildContext context, String message) {
    if (!context.mounted) return;
    ScaffoldMessenger.of(context)
        .showSnackBar(SnackBar(content: Text(message)));
  }

  Future<String> _writeBackup(WidgetRef ref, String filename, String content) async {
    // Sync IO: backup files are small and writing synchronously keeps the
    // flow deterministic (and testable without a real async IO zone).
    final dir = ref.read(backupDirProvider);
    dir.createSync(recursive: true);
    final file = File('${dir.path}/$filename');
    file.writeAsStringSync(content);
    return file.path;
  }

  Future<void> _exportConfig(BuildContext context, WidgetRef ref,
      {required bool keys}) async {
    try {
      final json = await ref.read(adminClientProvider).exportConfig(keys: keys);
      final path = await _writeBackup(ref, 
          'goproxy-config-${DateTime.now().millisecondsSinceEpoch}.json', json);
      if (context.mounted) {
        _snack(context, keys
            ? 'Config exported (with keys): $path'
            : 'Config exported: $path');
      }
    } catch (e) {
      if (context.mounted) {
        _snack(context, 'Export failed: $e');
      }
    }
  }

  Future<void> _importConfig(BuildContext context, WidgetRef ref) async {
    try {
      final result = await FilePicker.platform.pickFiles(
        type: FileType.custom,
        allowedExtensions: ['json'],
        dialogTitle: 'Select a GoProxy config backup',
      );
      if (result == null || result.files.isEmpty) return; // cancelled
      final path = result.files.single.path;
      if (path == null) {
        if (context.mounted) {
          _snack(context, 'Import failed: no file path');
        }
        return;
      }
      final raw = File(path).readAsStringSync();
      final Map<String, dynamic> config;
      try {
        config = (jsonDecode(raw) as Map<String, dynamic>);
      } catch (e) {
        if (context.mounted) {
          _snack(context, 'Import failed: not a valid JSON config');
        }
        return;
      }
      await ref.read(adminClientProvider).importConfig(config);
      // Resync the whole snapshot so the UI reflects the imported config.
      await ref.read(stateProvider.notifier).retry();
      if (context.mounted) {
        _snack(context, 'Config imported — settings, routing and accounts replaced.');
      }
    } catch (e) {
      if (context.mounted) {
        _snack(context, 'Import failed: $e');
      }
    }
  }

  Future<void> _exportRequests(BuildContext context, WidgetRef ref) async {
    try {
      final jsonl = await ref.read(adminClientProvider).exportRequests();
      final path = await _writeBackup(ref, 
          'goproxy-requests-${DateTime.now().millisecondsSinceEpoch}.jsonl', jsonl);
      if (context.mounted) {
        _snack(context, 'Request log exported: $path');
      }
    } catch (e) {
      if (context.mounted) {
        _snack(context, 'Export failed: $e');
      }
    }
  }

  Future<void> _exportStats(BuildContext context, WidgetRef ref) async {
    try {
      final json = await ref.read(adminClientProvider).exportStats();
      final path = await _writeBackup(ref, 
          'goproxy-stats-${DateTime.now().millisecondsSinceEpoch}.json', json);
      if (context.mounted) {
        _snack(context, 'Stats exported: $path');
      }
    } catch (e) {
      if (context.mounted) {
        _snack(context, 'Export failed: $e');
      }
    }
  }

  /// Writes (or removes) the Linux autostart desktop entry. Best-effort —
  /// never fails the UI.
  Future<void> _writeLinuxAutostart(bool enabled) async {
    final home = Platform.environment['HOME'];
    if (home == null) return;
    final dir = Directory('$home/.config/autostart');
    final file = File('${dir.path}/goproxy.desktop');
    if (!enabled) {
      if (file.existsSync()) file.deleteSync();
      return;
    }
    await dir.create(recursive: true);
    final exe = Platform.resolvedExecutable;
    final content = [
      '[Desktop Entry]',
      'Type=Application',
      'Name=GoProxy',
      'Comment=OpenCode Go subscription proxy',
      'Exec=$exe',
      'Terminal=false',
      'X-GNOME-Autostart-enabled=true',
    ].join('\n');
    await file.writeAsString(content);
  }
}

class _Section extends StatelessWidget {
  const _Section({required this.title, required this.children});

  final String title;
  final List<Widget> children;

  @override
  Widget build(BuildContext context) {
    return Card(
      margin: const EdgeInsets.only(bottom: 12),
      child: Padding(
        padding: const EdgeInsets.fromLTRB(16, 12, 16, 12),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Text(title,
                style: const TextStyle(fontSize: 13, fontWeight: FontWeight.w700)),
            const SizedBox(height: 8),
            ...children,
          ],
        ),
      ),
    );
  }
}

/// Port field with a controller kept in sync with external settings changes.
class _PortField extends StatefulWidget {
  const _PortField({required this.proxyPort, required this.onSave});

  final int proxyPort;
  final void Function(int port) onSave;

  @override
  State<_PortField> createState() => _PortFieldState();
}

class _PortFieldState extends State<_PortField> {
  late final TextEditingController _controller;

  @override
  void initState() {
    super.initState();
    _controller = TextEditingController(text: '${widget.proxyPort}');
  }

  @override
  void didUpdateWidget(covariant _PortField oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.proxyPort != widget.proxyPort &&
        _controller.text != '${widget.proxyPort}') {
      _controller.text = '${widget.proxyPort}';
    }
  }

  @override
  void dispose() {
    _controller.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return TextField(
      controller: _controller,
      keyboardType: TextInputType.number,
      decoration: const InputDecoration(
        labelText: 'Proxy port (opencode baseURL)',
        helperText: 'Requires a core restart to take effect.',
        border: OutlineInputBorder(),
      ),
      onSubmitted: (v) {
        final port = int.tryParse(v);
        if (port != null) widget.onSave(port);
      },
    );
  }
}

/// Max cache size field with a controller kept in sync with external settings
/// changes (mirrors _PortField).
class _CacheSizeField extends StatefulWidget {
  const _CacheSizeField({required this.maxMB, required this.enabled, required this.onSave});

  final int maxMB;
  final bool enabled;
  final Future<void> Function(int? mb) onSave;

  @override
  State<_CacheSizeField> createState() => _CacheSizeFieldState();
}

class _CacheSizeFieldState extends State<_CacheSizeField> {
  late final TextEditingController _controller;

  @override
  void initState() {
    super.initState();
    _controller = TextEditingController(text: '${widget.maxMB}');
  }

  @override
  void didUpdateWidget(covariant _CacheSizeField oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.maxMB != widget.maxMB &&
        _controller.text != '${widget.maxMB}') {
      _controller.text = '${widget.maxMB}';
    }
  }

  @override
  void dispose() {
    _controller.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return TextField(
      controller: _controller,
      enabled: widget.enabled,
      keyboardType: TextInputType.number,
      decoration: const InputDecoration(
        labelText: 'Max cache size (MB)',
        helperText: 'Cap on total in-memory cached response bytes. Takes effect immediately.',
        border: OutlineInputBorder(),
      ),
      onSubmitted: (v) => widget.onSave(int.tryParse(v)),
    );
  }
}

/// Max bodies ring size field (M2), mirroring _CacheSizeField.
class _BodiesSizeField extends StatefulWidget {
  const _BodiesSizeField({required this.maxMB, required this.enabled, required this.onSave});

  final int maxMB;
  final bool enabled;
  final Future<void> Function(int? mb) onSave;

  @override
  State<_BodiesSizeField> createState() => _BodiesSizeFieldState();
}

class _BodiesSizeFieldState extends State<_BodiesSizeField> {
  late final TextEditingController _controller;

  @override
  void initState() {
    super.initState();
    _controller = TextEditingController(text: '${widget.maxMB}');
  }

  @override
  void didUpdateWidget(covariant _BodiesSizeField oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.maxMB != widget.maxMB &&
        _controller.text != '${widget.maxMB}') {
      _controller.text = '${widget.maxMB}';
    }
  }

  @override
  void dispose() {
    _controller.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return TextField(
      controller: _controller,
      enabled: widget.enabled,
      keyboardType: TextInputType.number,
      decoration: const InputDecoration(
        labelText: 'Max bodies (MB)',
        helperText: 'Cap on the captured request-bodies ring.',
        border: OutlineInputBorder(),
      ),
      onSubmitted: (v) => widget.onSave(int.tryParse(v)),
    );
  }
}

/// A numeric field for tool-result aging settings (min bytes / frontier /
/// retention TTL). Validates on submit; on validation failure a SnackBar is
/// shown and nothing is saved (mirrors the web UI's toast behavior).
class _AgingField extends StatefulWidget {
  const _AgingField({
    required this.label,
    required this.hint,
    required this.value,
    required this.enabled,
    required this.validate,
    required this.onSave,
  });

  final String label;
  final String hint;
  final String value;
  final bool enabled;
  final String? Function(String v) validate;
  final Future<void> Function(String v) onSave;

  @override
  State<_AgingField> createState() => _AgingFieldState();
}

class _AgingFieldState extends State<_AgingField> {
  late final TextEditingController _controller;

  @override
  void initState() {
    super.initState();
    _controller = TextEditingController(text: widget.value);
  }

  @override
  void didUpdateWidget(covariant _AgingField oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.value != widget.value && _controller.text != widget.value) {
      _controller.text = widget.value;
    }
  }

  @override
  void dispose() {
    _controller.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return TextField(
      controller: _controller,
      enabled: widget.enabled,
      keyboardType: TextInputType.number,
      decoration: InputDecoration(
        labelText: widget.label,
        hintText: widget.hint,
        border: const OutlineInputBorder(),
      ),
      onSubmitted: (v) async {
        final err = widget.validate(v);
        if (err != null) {
          if (context.mounted) {
            ScaffoldMessenger.of(context)
                .showSnackBar(SnackBar(content: Text(err)));
          }
          return;
        }
        await widget.onSave(v.trim());
      },
    );
  }
}

/// A simple labelled text field that saves on submit (M2 mirror settings).
class _MirrorTextField extends StatefulWidget {
  const _MirrorTextField({
    required this.label,
    required this.hint,
    required this.value,
    required this.onSave,
  });

  final String label;
  final String hint;
  final String value;
  final Future<void> Function(String v) onSave;

  @override
  State<_MirrorTextField> createState() => _MirrorTextFieldState();
}

class _MirrorTextFieldState extends State<_MirrorTextField> {
  late final TextEditingController _controller;

  @override
  void initState() {
    super.initState();
    _controller = TextEditingController(text: widget.value);
  }

  @override
  void didUpdateWidget(covariant _MirrorTextField oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.value != widget.value && _controller.text != widget.value) {
      _controller.text = widget.value;
    }
  }

  @override
  void dispose() {
    _controller.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return TextField(
      controller: _controller,
      decoration: InputDecoration(
        labelText: widget.label,
        hintText: widget.hint,
        border: const OutlineInputBorder(),
      ),
      onSubmitted: widget.onSave,
    );
  }
}

/// Redaction replacement field (M4): a single-line text field that saves on
/// submit. Kept in sync with external settings changes.
class _RedactionTextField extends StatefulWidget {
  const _RedactionTextField({
    required this.label,
    required this.hint,
    required this.value,
    required this.enabled,
    required this.onSave,
  });

  final String label;
  final String hint;
  final String value;
  final bool enabled;
  final Future<void> Function(String v) onSave;

  @override
  State<_RedactionTextField> createState() => _RedactionTextFieldState();
}

class _RedactionTextFieldState extends State<_RedactionTextField> {
  late final TextEditingController _controller;

  @override
  void initState() {
    super.initState();
    _controller = TextEditingController(text: widget.value);
  }

  @override
  void didUpdateWidget(covariant _RedactionTextField oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.value != widget.value && _controller.text != widget.value) {
      _controller.text = widget.value;
    }
  }

  @override
  void dispose() {
    _controller.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return TextField(
      controller: _controller,
      enabled: widget.enabled,
      decoration: InputDecoration(
        labelText: widget.label,
        hintText: widget.hint,
        border: const OutlineInputBorder(),
      ),
      onSubmitted: widget.onSave,
    );
  }
}

/// Redaction patterns field (M4): a multiline field, one regex per line,
/// that saves on submit. The list is joined/split on newlines.
class _RedactionPatternsField extends StatefulWidget {
  const _RedactionPatternsField({
    required this.patterns,
    required this.enabled,
    required this.onSave,
  });

  final List<String> patterns;
  final bool enabled;
  final Future<void> Function(List<String> patterns) onSave;

  @override
  State<_RedactionPatternsField> createState() => _RedactionPatternsFieldState();
}

class _RedactionPatternsFieldState extends State<_RedactionPatternsField> {
  late final TextEditingController _controller;

  @override
  void initState() {
    super.initState();
    _controller = TextEditingController(text: widget.patterns.join('\n'));
  }

  @override
  void didUpdateWidget(covariant _RedactionPatternsField oldWidget) {
    super.didUpdateWidget(oldWidget);
    final text = widget.patterns.join('\n');
    if (_controller.text != text) {
      _controller.text = text;
    }
  }

  @override
  void dispose() {
    _controller.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return TextField(
      controller: _controller,
      enabled: widget.enabled,
      maxLines: 4,
      keyboardType: TextInputType.multiline,
      decoration: const InputDecoration(
        labelText: 'Patterns (one regex per line)',
        helperText: 'Extra RE2 patterns; built-ins (keys, emails, IPs) always apply.',
        border: OutlineInputBorder(),
      ),
      onSubmitted: (_) => _save(),
    );
  }

  void _save() {
    final patterns = _controller.text
        .split('\n')
        .map((l) => l.trim())
        .where((l) => l.isNotEmpty)
        .toList();
    widget.onSave(patterns);
  }
}

/// Metrics endpoint row (M3): a read-only URL field plus a Copy button. When
/// the sidecar admin token is known to the app it is appended to the URL so a
/// scraper can authenticate immediately; otherwise the plain path is shown
/// with a hint to add ?token=…
class _MetricsEndpointTile extends StatefulWidget {
  const _MetricsEndpointTile({
    required this.adminPort,
    required this.metricsPath,
    required this.adminToken,
  });

  final int adminPort;
  final String metricsPath;
  final String? adminToken;

  @override
  State<_MetricsEndpointTile> createState() => _MetricsEndpointTileState();
}

class _MetricsEndpointTileState extends State<_MetricsEndpointTile> {
  late final TextEditingController _controller;

  String get _url {
    final base = 'http://127.0.0.1:${widget.adminPort}${widget.metricsPath}';
    final token = widget.adminToken;
    if (token == null || token.isEmpty) return base;
    return '$base?token=$token';
  }

  @override
  void initState() {
    super.initState();
    _controller = TextEditingController(text: _url);
  }

  @override
  void didUpdateWidget(covariant _MetricsEndpointTile oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.adminPort != widget.adminPort ||
        oldWidget.metricsPath != widget.metricsPath ||
        oldWidget.adminToken != widget.adminToken) {
      _controller.text = _url;
    }
  }

  @override
  void dispose() {
    _controller.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final hasToken = widget.adminToken != null && widget.adminToken!.isNotEmpty;
    return Row(
      crossAxisAlignment: CrossAxisAlignment.center,
      children: [
        Expanded(
          child: TextField(
            readOnly: true,
            controller: _controller,
            style: const TextStyle(fontSize: 12, fontFamily: 'monospace'),
            decoration: const InputDecoration(
              labelText: 'Metrics endpoint',
              isDense: true,
              border: OutlineInputBorder(),
            ),
          ),
        ),
        const SizedBox(width: 8),
        IconButton(
          tooltip: 'Copy metrics URL',
          icon: const Icon(Icons.copy),
          onPressed: () async {
            await Clipboard.setData(ClipboardData(text: _url));
            if (context.mounted) {
              ScaffoldMessenger.of(context).showSnackBar(SnackBar(
                  content: Text(hasToken
                      ? 'Metrics URL copied (with admin token).'
                      : 'Metrics URL copied — add ?token=<admin-token> to authenticate.')));
            }
          },
        ),
      ],
    );
  }
}

/// Event names the webhook can fire for (M5), in display order.
const _webhookEventNames = [
  'all.limited',
  'account.state',
  'quota.updated',
  'config.changed',
];

/// The core's default webhook event list when none is configured.
const _defaultWebhookEvents = ['all.limited', 'account.state'];

/// Human labels for the webhook event names.
const _webhookEventLabels = {
  'all.limited': 'All accounts limited',
  'account.state': 'Account state (limited/invalid)',
  'quota.updated': 'Quota updated (state change)',
  'config.changed': 'Config changed',
};

String _webhookEventLabel(String name) => _webhookEventLabels[name] ?? name;

/// Webhook URL field (M5): saves on submit, kept in sync with external
/// settings changes.
class _WebhookUrlField extends StatefulWidget {
  const _WebhookUrlField({required this.url, required this.onSave});

  final String url;
  final Future<void> Function(String v) onSave;

  @override
  State<_WebhookUrlField> createState() => _WebhookUrlFieldState();
}

class _WebhookUrlFieldState extends State<_WebhookUrlField> {
  late final TextEditingController _controller;

  @override
  void initState() {
    super.initState();
    _controller = TextEditingController(text: widget.url);
  }

  @override
  void didUpdateWidget(covariant _WebhookUrlField oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.url != widget.url && _controller.text != widget.url) {
      _controller.text = widget.url;
    }
  }

  @override
  void dispose() {
    _controller.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return TextField(
      controller: _controller,
      keyboardType: TextInputType.url,
      decoration: const InputDecoration(
        labelText: 'Webhook URL',
        hintText: 'https://hooks.example.com/goproxy',
        helperText: 'Empty = webhook alerts disabled.',
        border: OutlineInputBorder(),
      ),
      onSubmitted: (v) => widget.onSave(v.trim()),
    );
  }
}

/// Webhook secret field (M5): saves on submit. The state only ever reports
/// whether a secret is set — the field starts blank with a placeholder, and
/// submitting an empty value keeps the current secret (the core preserves it
/// when the field is omitted from the PUT).
class _WebhookSecretField extends StatefulWidget {
  const _WebhookSecretField({
    required this.secretSet,
    required this.onSave,
  });

  final bool secretSet;
  final Future<void> Function(String v) onSave;

  @override
  State<_WebhookSecretField> createState() => _WebhookSecretFieldState();
}

class _WebhookSecretFieldState extends State<_WebhookSecretField> {
  late final TextEditingController _controller;

  @override
  void initState() {
    super.initState();
    _controller = TextEditingController();
  }

  @override
  void dispose() {
    _controller.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return TextField(
      controller: _controller,
      obscureText: true,
      decoration: InputDecoration(
        labelText: 'Secret',
        hintText: widget.secretSet ? '•••••••• (set)' : null,
        helperText: widget.secretSet
            ? 'Leave blank to keep the current secret.'
            : 'Optional shared secret sent as X-Webhook-Secret.',
        border: const OutlineInputBorder(),
      ),
      onSubmitted: (v) => widget.onSave(v.trim()),
    );
  }
}

class _VisionBridgeSection extends ConsumerWidget {
  const _VisionBridgeSection({required this.state, required this.settings});
  final AppState state;
  final AppSettings settings;
  @override
  Widget build(BuildContext context, WidgetRef ref) {
    final vb = SettingsTab._visionOf(settings);
    // Per-provider vision models from admin snapshot; fallback to gpt-5.6-luna.
    final pvm = state.visionBridge.providerVisionModels.isNotEmpty
        ? state.visionBridge.providerVisionModels
        : {
            'opencode': ['gpt-5.6-luna', 'gemini-3.7-flash', 'qwen3.7-flash', 'qwen3.8-max', 'glm-5.3', 'mimo-v2.5', 'mimo-v2.5-pro'],
            'commandcode': ['gpt-5.6-luna', 'google/gemini-3.7-flash', 'alibaba/qwen3.7-flash', 'alibaba/qwen3.8-max', 'zai/glm-5.3', 'xiaomi/mimo-v2.5', 'xiaomi/mimo-v2.5-pro'],
          };
    List<String> modelListFor(String prov) {
      if (prov.isNotEmpty) return pvm[prov] ?? ['gpt-5.6-luna'];
      final all = <String>{...?pvm['opencode'], ...?pvm['commandcode']};
      return all.isEmpty ? ['gpt-5.6-luna'] : all.toList();
    }
    var modelOptions = modelListFor(vb.provider);
    if (vb.visionModel.isNotEmpty && !modelOptions.contains(vb.visionModel)) {
      modelOptions = [...modelOptions, vb.visionModel];
    }
    final snapVb = state.visionBridge;
    return _Section(
      title: 'Vision bridge',
      children: [
        SwitchListTile(
          contentPadding: EdgeInsets.zero,
          title: const Text('Read images for text-only models'),
          subtitle: const Text('Images sent to text-only models are read by a vision engine and replaced with a text transcript (opt-in — reads spend quota).'),
          value: vb.enabled,
          onChanged: (v) async => SettingsTab._saveVisionStatic(context, ref, settings, {'enabled': v}),
        ),
        const SizedBox(height: 8),
        DropdownButtonFormField<String>(
          initialValue: vb.provider,
          decoration: const InputDecoration(labelText: 'Provider', helperText: 'Provider limit reached → next same-provider account, then cross-provider', border: OutlineInputBorder()),
          items: const [
            DropdownMenuItem(value: '', child: Text('Auto')),
            DropdownMenuItem(value: 'opencode', child: Text('Opencode')),
            DropdownMenuItem(value: 'commandcode', child: Text('CommandCode')),
          ],
          onChanged: (v) async {
            if (v == null) return;
            await SettingsTab._saveVisionStatic(context, ref, settings, {'provider': v});
          },
        ),
        const SizedBox(height: 8),
        DropdownButtonFormField<String>(
          initialValue: modelOptions.contains(vb.visionModel) ? vb.visionModel : '',
          decoration: const InputDecoration(labelText: 'Vision model', helperText: 'Model that supports images in that provider', border: OutlineInputBorder()),
          items: [
            const DropdownMenuItem(value: '', child: Text('Auto (cheapest)')),
            for (final m in modelOptions) DropdownMenuItem(value: m, child: Text(m)),
          ],
          onChanged: (v) async {
            if (v == null) return;
            await SettingsTab._saveVisionStatic(context, ref, settings, {'visionModel': v});
          },
        ),
        if (snapVb.pinError.isNotEmpty) Padding(padding: const EdgeInsets.only(top: 8), child: Text(snapVb.pinError, style: TextStyle(color: Colors.red.shade700, fontSize: 12))),
        const SizedBox(height: 8),
        DropdownButtonFormField<String>(
          initialValue: vb.effort,
          decoration: const InputDecoration(labelText: 'Effort', border: OutlineInputBorder()),
          items: const [
            DropdownMenuItem(value: '', child: Text('Auto')),
            DropdownMenuItem(value: 'low', child: Text('Low')),
            DropdownMenuItem(value: 'medium', child: Text('Medium')),
            DropdownMenuItem(value: 'high', child: Text('High')),
          ],
          onChanged: (v) async {
            if (v == null) return;
            await SettingsTab._saveVisionStatic(context, ref, settings, {'effort': v});
          },
        ),
        const SizedBox(height: 8),
        _VisionTextField(label: 'Local engine base URL', hint: 'http://127.0.0.1:11434/v1', helperText: 'Optional Ollama/LM Studio endpoint.', value: vb.local?.baseUrl ?? '', onSave: (v) => SettingsTab._saveVisionLocalStatic(context, ref, settings, url: v)),
        const SizedBox(height: 8),
        _VisionTextField(label: 'Local model', hint: 'qwen2.5vl:3b', helperText: 'Optional local vision model id.', value: vb.local?.model ?? '', onSave: (v) => SettingsTab._saveVisionLocalStatic(context, ref, settings, model: v)),
        const SizedBox(height: 4),
        Align(alignment: Alignment.centerLeft, child: TextButton.icon(onPressed: () async {
          final engine = vb.engine.trim().isNotEmpty ? vb.engine.trim() : vb.visionModel;
          if (engine.isEmpty) { ScaffoldMessenger.of(context).showSnackBar(const SnackBar(content: Text('Set a provider+model first'))); return; }
          final acct = state.accountById(engine);
          try {
            if (acct != null) { await ref.read(adminClientProvider).testAccount(engine); if (context.mounted) ScaffoldMessenger.of(context).showSnackBar(SnackBar(content: Text('Engine "$engine" probed OK.'))); }
            else if (context.mounted) ScaffoldMessenger.of(context).showSnackBar(SnackBar(content: Text('Engine "$engine" resolves as model id on next bridged request.')));
          } catch (e) { if (context.mounted) ScaffoldMessenger.of(context).showSnackBar(SnackBar(content: Text('Engine test failed: $e'))); }
        }, icon: const Icon(Icons.visibility_outlined, size: 16), label: const Text('Test engine'))),
        if (vb.engines.isNotEmpty) Padding(padding: const EdgeInsets.only(top: 8), child: Text('Engines: ${vb.engines.map((e) => "${e['accountId']}:${e['model']}").join(", ")}', style: Theme.of(context).textTheme.bodySmall)),
      ],
    );
  }
}

/// A labelled text field for the vision bridge section (engine / local URL /
/// local model). Saves on submit, kept in sync with external settings
/// changes (mirrors _MirrorTextField).
class _VisionTextField extends StatefulWidget {
  const _VisionTextField({
    required this.label,
    required this.hint,
    required this.helperText,
    required this.value,
    required this.onSave,
  });

  final String label;
  final String hint;
  final String helperText;
  final String value;
  final Future<void> Function(String v) onSave;

  @override
  State<_VisionTextField> createState() => _VisionTextFieldState();
}

class _VisionTextFieldState extends State<_VisionTextField> {
  late final TextEditingController _controller;

  @override
  void initState() {
    super.initState();
    _controller = TextEditingController(text: widget.value);
  }

  @override
  void didUpdateWidget(covariant _VisionTextField oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.value != widget.value && _controller.text != widget.value) {
      _controller.text = widget.value;
    }
  }

  @override
  void dispose() {
    _controller.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return TextField(
      controller: _controller,
      decoration: InputDecoration(
        labelText: widget.label,
        hintText: widget.hint,
        helperText: widget.helperText,
        border: const OutlineInputBorder(),
      ),
      onSubmitted: (v) => widget.onSave(v.trim()),
    );
  }
}

class _GlobalVpnSection extends ConsumerStatefulWidget {
  const _GlobalVpnSection({required this.settings});
  final AppSettings settings;
  @override
  ConsumerState<_GlobalVpnSection> createState() => _GlobalVpnSectionState();
}

class _GlobalVpnSectionState extends ConsumerState<_GlobalVpnSection> {
  late final TextEditingController _userCtrl;
  late final TextEditingController _passCtrl;
  @override
  void initState() {
    super.initState();
    _userCtrl = TextEditingController(text: widget.settings.globalVpn?.authUser ?? '');
    _passCtrl = TextEditingController();
  }
  @override
  void didUpdateWidget(covariant _GlobalVpnSection oldWidget) {
    super.didUpdateWidget(oldWidget);
    final newUser = widget.settings.globalVpn?.authUser ?? '';
    final oldUser = oldWidget.settings.globalVpn?.authUser ?? '';
    if (newUser != oldUser && _userCtrl.text != newUser) {
      // Preserve user typing when focused: only overwrite if the controller
      // still holds the old server value or the enabled toggle changed.
      final isFocused = FocusScope.of(context).hasFocus && _userCtrl.text == oldUser;
      final enabledChanged = widget.settings.globalVpn?.enabled != oldWidget.settings.globalVpn?.enabled;
      if (!FocusScope.of(context).hasFocus || isFocused || enabledChanged) {
        _userCtrl.text = newUser;
      }
    } else if (widget.settings.globalVpn?.enabled != oldWidget.settings.globalVpn?.enabled) {
      // Enabled toggled externally (e.g., web) — resync user field to server truth.
      if (_userCtrl.text != newUser) _userCtrl.text = newUser;
    }
  }
  @override
  void dispose() {
    _userCtrl.dispose();
    _passCtrl.dispose();
    super.dispose();
  }
  bool get _enabled => widget.settings.globalVpn?.enabled ?? false;
  bool get _hasAuth => widget.settings.globalVpn?.hasAuth ?? false;

  Future<void> _save({bool? enabled, String? user, String? pass}) async {
    final cur = widget.settings.globalVpn ?? const GlobalVpnView();
    final hasAuth = _hasAuth;
    // Toggling OFF must not require typing credentials again. Derive the
    // desired enabled separately and only enforce cred checks when turning ON
    // or when already ON and keeping it on.
    final nextEnabled = enabled ?? cur.enabled;
    final nextUser = (user ?? _userCtrl.text.trim());
    // Only treat the pass field as "new password" when the user actually
    // typed one; a blank field means "preserve saved pass".
    final rawNextPass = pass ?? _passCtrl.text;
    final hasTypedPass = rawNextPass.isNotEmpty;
    final nextPass = hasTypedPass ? rawNextPass : '';
    final willBeEnabled = nextEnabled;
    // Validation: enabling requires a username and either a freshly-typed
    // password or an already-saved one (hasAuth).
    if (willBeEnabled) {
      final effectiveUser = nextUser.isNotEmpty ? nextUser : cur.authUser;
      if (effectiveUser.isEmpty) {
        if (mounted) ScaffoldMessenger.of(context).showSnackBar(const SnackBar(content: Text('Nord service username is required')));
        return;
      }
      if (!hasTypedPass && !hasAuth) {
        if (mounted) ScaffoldMessenger.of(context).showSnackBar(const SnackBar(content: Text('Nord service password is required')));
        return;
      }
    }
    // When disabling we must preserve the saved username. Never clear it to
    // "" — the server's preserve logic only keeps non-blank. Explicitly carry
    // the existing authUser through.
    final authUserToSend = nextUser.isNotEmpty ? nextUser : cur.authUser;
    // For the pass: only send it when the user typed a new one; otherwise
    // omit (empty) so the admin preserve keeps the stored secret. GlobalVpnView
    // omits authPass from JSON when empty, which is the preserve signal.
    final gv = GlobalVpnView(enabled: nextEnabled, authUser: authUserToSend, authPass: nextPass);
    try {
      await ref.read(stateProvider.notifier).saveSettings(widget.settings.copyWith(globalVpn: gv));
      if (hasTypedPass) _passCtrl.clear();
    } catch (e) {
      if (mounted) ScaffoldMessenger.of(context).showSnackBar(SnackBar(content: Text('Save failed: $e')));
    }
  }

  @override
  Widget build(BuildContext context) {
    return _Section(
      title: 'Global VPN',
      children: [
        SwitchListTile(
          contentPadding: EdgeInsets.zero,
          title: const Text('Enable VPN for all accounts'),
          subtitle: const Text('One Nord service credential pair — each enabled account gets a distinct Nord exit (auto-downloaded ovpn, Docker factory). Max 3 active.'),
          value: _enabled,
          onChanged: (v) => _save(enabled: v),
        ),
        const SizedBox(height: 8),
        TextField(
          controller: _userCtrl,
          decoration: const InputDecoration(labelText: 'Nord service username', hintText: 'service username', helperText: 'Service credentials (not email)', border: OutlineInputBorder()),
          onSubmitted: (_) => _save(),
        ),
        const SizedBox(height: 8),
        TextField(
          controller: _passCtrl,
          obscureText: true,
          decoration: InputDecoration(labelText: 'Nord service password', hintText: _hasAuth ? '•••••••• (saved)' : null, helperText: _hasAuth ? 'Leave blank to keep saved password' : 'Service password', border: const OutlineInputBorder()),
          onSubmitted: (_) => _save(),
        ),
        const SizedBox(height: 8),
        Align(alignment: Alignment.centerLeft, child: FilledButton.icon(onPressed: () => _save(), icon: const Icon(Icons.save, size: 16), label: const Text('Save VPN'))),
      ],
    );
  }
}
