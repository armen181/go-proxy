import 'dart:convert';
import 'dart:io';

import 'package:file_picker/file_picker.dart';
import 'package:flutter/material.dart';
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
        return ListView(
          padding: const EdgeInsets.all(16),
          children: [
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
          ],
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
