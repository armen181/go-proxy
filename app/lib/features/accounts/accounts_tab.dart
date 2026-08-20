import 'dart:io';

import 'package:file_picker/file_picker.dart';
import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';

import '../../core/models.dart';
import '../../core/providers.dart';

/// Tab 2 — Accounts: two sub-tabs.
///
/// **Providers** — priority-ordered list (drag-reorder), add wizard
/// (Provider → Name → API key → Test connection → Save), edit/delete, masked
/// keys with reveal toggle.
///
/// **Users** — API users (name, enabled, token regenerate), used to attribute
/// proxied requests for the Statistics tab. Tokens are shown once at creation.
class AccountsTab extends ConsumerStatefulWidget {
  const AccountsTab({super.key});

  @override
  ConsumerState<AccountsTab> createState() => _AccountsTabState();
}

class _AccountsTabState extends ConsumerState<AccountsTab> {
  bool _users = false;

  @override
  Widget build(BuildContext context) {
    return Column(
      children: [
        Padding(
          padding: const EdgeInsets.fromLTRB(12, 10, 12, 0),
          child: SegmentedButton<bool>(
            segments: const [
              ButtonSegment(
                value: false,
                label: Text('Providers'),
                icon: Icon(Icons.cloud_outlined, size: 16),
              ),
              ButtonSegment(
                value: true,
                label: Text('Users'),
                icon: Icon(Icons.person_outline, size: 16),
              ),
            ],
            selected: {_users},
            onSelectionChanged: (s) => setState(() => _users = s.first),
            style: const ButtonStyle(visualDensity: VisualDensity.compact),
          ),
        ),
        const SizedBox(height: 4),
        Expanded(
          child: _users ? const _UsersPane() : const _ProvidersPane(),
        ),
      ],
    );
  }
}

/// Providers sub-tab: the provider account manager (OpenCode Go / Command
/// Code subscriptions).
class _ProvidersPane extends ConsumerWidget {
  const _ProvidersPane();

  @override
  Widget build(BuildContext context, WidgetRef ref) {
    final accountsAsync = ref.watch(stateProvider);

    return accountsAsync.when(
      loading: () => const Center(child: CircularProgressIndicator()),
      error: (e, _) => Center(child: Text('$e')),
      data: (state) {
        final accounts = state.accounts;
        return Column(
          children: [
            Padding(
              padding: const EdgeInsets.fromLTRB(12, 10, 12, 4),
              child: Row(
                children: [
                  const Text('Priority order',
                      style: TextStyle(fontWeight: FontWeight.w600)),
                  const SizedBox(width: 8),
                  Text('(drag to reorder)',
                      style: Theme.of(context).textTheme.bodySmall),
                  const Spacer(),
                  FilledButton.icon(
                    onPressed: () => _showWizard(context, ref),
                    icon: const Icon(Icons.add, size: 18),
                    label: const Text('Add account'),
                  ),
                ],
              ),
            ),
            Expanded(
              child: accounts.isEmpty
                  ? const Center(child: Text('No accounts yet. Click “Add account”.'))
                  : ReorderableListView.builder(
                      padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 4),
                      itemCount: accounts.length,
                      onReorderItem: (oldIndex, newIndex) {
                        final list = List<AccountView>.from(accounts);
                        final moved = list.removeAt(oldIndex);
                        list.insert(newIndex, moved);
                        final order = list.map((a) => a.id).toList();
                        ref.read(stateProvider.notifier).setOrder(order);
                      },
                      proxyDecorator: (child, index, animation) => Material(
                        elevation: 4,
                        borderRadius: BorderRadius.circular(8),
                        child: child,
                      ),
                      itemBuilder: (context, index) {
                        final account = accounts[index];
                        return _AccountTile(
                          key: ValueKey(account.id),
                          account: account,
                          index: index,
                          onEdit: () => _showWizard(context, ref, account: account),
                        );
                      },
                    ),
            ),
          ],
        );
      },
    );
  }

  Future<void> _showWizard(
    BuildContext context,
    WidgetRef ref, {
    AccountView? account,
  }) async {
    await showDialog<void>(
      context: context,
      builder: (_) => _AccountWizardDialog(ref: ref, account: account),
    );
  }
}

class _AccountTile extends ConsumerWidget {
  const _AccountTile({
    super.key,
    required this.account,
    required this.index,
    required this.onEdit,
  });

  final AccountView account;
  final int index;
  final VoidCallback onEdit;

  @override
  Widget build(BuildContext context, WidgetRef ref) {
    final theme = Theme.of(context);
    return Card(
      margin: const EdgeInsets.symmetric(vertical: 3),
      child: ListTile(
        leading: ReorderableDragStartListener(
          index: index,
          child: const Icon(Icons.drag_handle),
        ),
        title: Row(
          children: [
            Flexible(
              child: Text(account.name,
                  overflow: TextOverflow.ellipsis,
                  style: const TextStyle(fontWeight: FontWeight.w600)),
            ),
            const SizedBox(width: 6),
            if (account.provider == ProviderKind.commandcode)
              Container(
                padding: const EdgeInsets.symmetric(horizontal: 5, vertical: 1),
                decoration: BoxDecoration(
                  color: Colors.indigo.withValues(alpha: 0.12),
                  borderRadius: BorderRadius.circular(4),
                ),
                child: Text('command',
                    style: TextStyle(fontSize: 10, color: Colors.indigo.shade800)),
              ),
            if (account.isPreferred(ref.watch(stateProvider).value?.routing.preferred))
              Container(
                padding: const EdgeInsets.symmetric(horizontal: 5, vertical: 1),
                decoration: BoxDecoration(
                  color: Colors.green.withValues(alpha: 0.12),
                  borderRadius: BorderRadius.circular(4),
                ),
                child: Text('preferred',
                    style: TextStyle(fontSize: 10, color: Colors.green.shade800)),
              ),
            if (account.rateLimited)
              Container(
                padding: const EdgeInsets.symmetric(horizontal: 5, vertical: 1),
                margin: const EdgeInsets.only(left: 4),
                decoration: BoxDecoration(
                  color: Colors.red.withValues(alpha: 0.12),
                  borderRadius: BorderRadius.circular(4),
                ),
                child: Text('rate-limited',
                    style: TextStyle(fontSize: 10, color: Colors.red.shade800)),
              ),
            if (account.noApiAccess)
              Container(
                padding: const EdgeInsets.symmetric(horizontal: 5, vertical: 1),
                margin: const EdgeInsets.only(left: 4),
                decoration: BoxDecoration(
                  color: Colors.orange.withValues(alpha: 0.15),
                  borderRadius: BorderRadius.circular(4),
                ),
                child: Text('no API access',
                    style: TextStyle(fontSize: 10, color: Colors.orange.shade900)),
              ),
          ],
        ),
        subtitle: Row(
          children: [
            Flexible(child: Text(account.keyMasked, overflow: TextOverflow.ellipsis)),
            const SizedBox(width: 6),
            if (!account.enabled)
              Text('paused', style: theme.textTheme.labelSmall?.copyWith(color: Colors.grey.shade700)),
            if (account.invalid)
              Text('invalid key',
                  style: theme.textTheme.labelSmall?.copyWith(color: Colors.red)),
            if (account.noApiAccess)
              Text('no API access (Go plan)',
                  style: theme.textTheme.labelSmall?.copyWith(color: Colors.orange.shade900)),
          ],
        ),
        trailing: Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            IconButton(
              tooltip: account.vpn?.enabled == true ? 'VPN: enabled' : 'VPN: configure per-account VPN',
              icon: Icon(
                Icons.shield_outlined,
                size: 18,
                color: account.vpn?.enabled == true ? Colors.teal : null,
              ),
              onPressed: () => _openAccountVpnDialog(context, ref, account),
            ),
            IconButton(
              tooltip: 'Reveal key',
              icon: const Icon(Icons.visibility_outlined, size: 18),
              onPressed: () => _showKey(context),
            ),
            PopupMenuButton<String>(
              icon: const Icon(Icons.more_vert, size: 18),
              onSelected: (v) async {
                final notifier = ref.read(stateProvider.notifier);
                switch (v) {
                  case 'edit':
                    onEdit();
                  case 'pause':
                    await notifier.updateAccount(account.id, enabled: !account.enabled);
                  case 'delete':
                    final ok = await showDialog<bool>(
                      context: context,
                      builder: (_) => AlertDialog(
                        title: const Text('Delete account?'),
                        content: Text('Remove “${account.name}”? This cannot be undone.'),
                        actions: [
                          TextButton(
                              onPressed: () => Navigator.pop(context, false),
                              child: const Text('Cancel')),
                          FilledButton(
                              onPressed: () => Navigator.pop(context, true),
                              child: const Text('Delete')),
                        ],
                      ),
                    );
                    if (ok == true) await notifier.deleteAccount(account.id);
                }
              },
              itemBuilder: (_) => [
                const PopupMenuItem(value: 'edit', child: Text('Edit')),
                PopupMenuItem(
                    value: 'pause',
                    child: Text(account.enabled ? 'Pause' : 'Resume')),
                const PopupMenuItem(value: 'delete', child: Text('Delete')),
              ],
            ),
          ],
        ),
      ),
    );
  }

  void _showKey(BuildContext context) {
    final key = account.key ?? account.keyMasked;
    showDialog<void>(
      context: context,
      builder: (_) => AlertDialog(
        title: const Text('API key'),
        content: SelectableText(key),
        actions: [
          TextButton(onPressed: () => Navigator.pop(context), child: const Text('Close')),
        ],
      ),
    );
  }

  void _openAccountVpnDialog(BuildContext context, WidgetRef ref, AccountView account) {
    // When Global VPN is enabled, per-account VPN is managed centrally — show
    // a read-only note instead of the file picker.
    final state = ref.read(stateProvider).value;
    if (state != null && (state.settings.globalVpn?.enabled ?? false)) {
      showDialog<void>(
        context: context,
        builder: (_) => AlertDialog(
          title: Text('VPN — ${account.name}'),
          content: Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              const Text('VPN is managed globally. Disable Global VPN in Settings to configure per-account VPN.'),
              const SizedBox(height: 8),
              Text('Global: ${state.settings.globalVpn?.authUser ?? ''} · ${(state.settings.globalVpn?.hasAuth ?? false) ? 'credentials saved' : 'no credentials'}', style: Theme.of(context).textTheme.bodySmall),
              const SizedBox(height: 8),
              Builder(builder: (_) {
                final entry = state.vpn[account.id] as Map?;
                final eip = entry?['egressIp'] ?? entry?['egressIP'] ?? '';
                final err = entry?['error'] ?? '';
                if (err is String && err.isNotEmpty) return Text('Error: $err', style: const TextStyle(color: Colors.red, fontSize: 12));
                if (eip is String && eip.isNotEmpty) return Chip(label: Text(eip), backgroundColor: Colors.teal.shade50);
                final connected = entry?['connected'] == true;
                if (connected) return const Chip(label: Text('connected'), backgroundColor: Color(0xFFE8F5E9));
                return const SizedBox.shrink();
              }),
            ],
          ),
          actions: [TextButton(onPressed: () => Navigator.pop(context), child: const Text('OK'))],
        ),
      );
      return;
    }
    showDialog<void>(
      context: context,
      builder: (_) => _AccountVpnDialog(account: account),
    );
  }
}

Future<void> openAccountVpnDialog(BuildContext context, AccountView account) async {
  await showDialog<void>(
    context: context,
    builder: (_) => _AccountVpnDialog(account: account),
  );
}

class _AccountVpnDialog extends ConsumerStatefulWidget {
  const _AccountVpnDialog({required this.account});

  final AccountView account;

  @override
  ConsumerState<_AccountVpnDialog> createState() => _AccountVpnDialogState();
}

class _AccountVpnDialogState extends ConsumerState<_AccountVpnDialog> {
  late bool _enabled;
  String? _ovpn;
  String? _ovpnName;
  late final TextEditingController _user;
  late final TextEditingController _pass;
  bool _saving = false;
  String? _error;
  final bool _loaded = false;

  @override
  void initState() {
    super.initState();
    _enabled = widget.account.vpn?.enabled ?? false;
    _user = TextEditingController();
    _pass = TextEditingController();
  }

  @override
  void dispose() {
    _user.dispose();
    _pass.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final vpn = widget.account.vpn;
    return AlertDialog(
      title: Text('VPN — ${widget.account.name}'),
      content: SizedBox(
        width: 440,
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            SwitchListTile(
              value: _enabled,
              onChanged: (v) => setState(() => _enabled = v),
              title: const Text('Enabled'),
              subtitle: Text(vpn?.ovpnSet == true ? 'OVPN stored' : 'No OVPN stored'),
              contentPadding: EdgeInsets.zero,
            ),
            const SizedBox(height: 8),
            Row(
              children: [
                FilledButton.tonalIcon(
                  onPressed: _pickOvpn,
                  icon: const Icon(Icons.file_open, size: 18),
                  label: Text(_ovpnName ?? 'Pick .ovpn file'),
                ),
                const SizedBox(width: 8),
                if (_ovpn != null)
                  Expanded(
                    child: Text(
                      '${_ovpn!.length} bytes',
                      style: Theme.of(context).textTheme.bodySmall,
                      overflow: TextOverflow.ellipsis,
                    ),
                  )
                else if (vpn?.ovpnSet == true)
                  Expanded(
                    child: Text(
                      'Existing OVPN kept (pick to replace)',
                      style: Theme.of(context).textTheme.bodySmall,
                    ),
                  ),
              ],
            ),
            const SizedBox(height: 12),
            TextField(
              controller: _user,
              decoration: const InputDecoration(
                labelText: 'Auth user (optional)',
                border: OutlineInputBorder(),
                isDense: true,
              ),
            ),
            const SizedBox(height: 8),
            TextField(
              controller: _pass,
              obscureText: true,
              decoration: const InputDecoration(
                labelText: 'Auth pass (optional)',
                border: OutlineInputBorder(),
                isDense: true,
              ),
            ),
            if (!_loaded)
              Padding(
                padding: const EdgeInsets.only(top: 8),
                child: Text(
                  'Leave OVPN empty to keep the stored file. At most 3 account VPNs may be enabled.',
                  style: Theme.of(context).textTheme.bodySmall,
                ),
              ),
            if (_error != null) ...[
              const SizedBox(height: 8),
              Text(_error!, style: const TextStyle(color: Colors.red, fontSize: 12)),
            ],
          ],
        ),
      ),
      actions: [
        TextButton(onPressed: _saving ? null : () => Navigator.pop(context), child: const Text('Cancel')),
        FilledButton(
          onPressed: _saving ? null : _save,
          child: _saving
              ? const SizedBox(width: 16, height: 16, child: CircularProgressIndicator(strokeWidth: 2))
              : const Text('Save'),
        ),
      ],
    );
  }

  Future<void> _pickOvpn() async {
    try {
      final result = await FilePicker.platform.pickFiles(
        type: FileType.custom,
        allowedExtensions: ['ovpn', 'conf'],
        dialogTitle: 'Select OVPN file',
        withData: true,
      );
      if (result == null || result.files.isEmpty) return;
      final f = result.files.single;
      String? content;
      if (f.bytes != null) {
        content = String.fromCharCodes(f.bytes!);
      } else if (f.path != null) {
        content = await File(f.path!).readAsString();
      }
      if (content == null || content.isEmpty) {
        setState(() => _error = 'Could not read file');
        return;
      }
      if (content.length > 64 * 1024) {
        setState(() => _error = 'OVPN too large (>64KB)');
        return;
      }
      setState(() {
        _ovpn = content;
        _ovpnName = f.name;
        _error = null;
      });
    } catch (e) {
      setState(() => _error = 'Pick failed: $e');
    }
  }

  Future<void> _save() async {
    setState(() {
      _saving = true;
      _error = null;
    });
    try {
      final vpn = <String, dynamic>{
        'enabled': _enabled,
        if (_ovpn != null) 'ovpn': _ovpn,
        if (_user.text.isNotEmpty) 'authUser': _user.text.trim(),
        if (_pass.text.isNotEmpty) 'authPass': _pass.text,
      };
      // When replacing, include stored OVPN semantics: empty means keep.
      // For a new enable without an OVPN, the backend will validate.
      await ref.read(stateProvider.notifier).updateAccount(widget.account.id, vpn: vpn);
      if (mounted) Navigator.pop(context);
    } catch (e) {
      setState(() {
        _saving = false;
        _error = 'Save failed: $e';
      });
      return;
    }
    setState(() => _saving = false);
  }
}

/// Users sub-tab: manage API users (create with one-time token, enable/disable,
/// set monthly budget, regenerate token, delete).
class _UsersPane extends ConsumerWidget {
  const _UsersPane();

  Future<void> _showCreateDialog(BuildContext context, WidgetRef ref) async {
    final nameController = TextEditingController();
    final budgetController = TextEditingController();
    final name = await showDialog<String>(
      context: context,
      builder: (ctx) => AlertDialog(
        title: const Text('Create user'),
        content: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            TextField(
              controller: nameController,
              autofocus: true,
              decoration: const InputDecoration(
                labelText: 'User name',
                hintText: 'e.g. Team member, CI bot',
                border: OutlineInputBorder(),
              ),
              onSubmitted: (v) => Navigator.pop(ctx, v.trim()),
            ),
            const SizedBox(height: 12),
            TextField(
              controller: budgetController,
              keyboardType: const TextInputType.numberWithOptions(decimal: true),
              decoration: const InputDecoration(
                labelText: 'Monthly budget (\$)',
                hintText: '0 = unlimited',
                border: OutlineInputBorder(),
              ),
            ),
          ],
        ),
        actions: [
          TextButton(onPressed: () => Navigator.pop(ctx), child: const Text('Cancel')),
          FilledButton(
            onPressed: () => Navigator.pop(ctx, nameController.text.trim()),
            child: const Text('Create'),
          ),
        ],
      ),
    );
    if (name == null || name.isEmpty) return;
    final budget = double.tryParse(budgetController.text.trim()) ?? 0;
    try {
      final created = await ref
          .read(stateProvider.notifier)
          .createUser(name: name, monthlyBudget: budget < 0 ? 0 : budget);
      if (!context.mounted) return;
      await _showTokenDialog(context, created);
    } catch (e) {
      if (context.mounted) {
        ScaffoldMessenger.of(context)
            .showSnackBar(SnackBar(content: Text('Create failed: $e')));
      }
    }
  }

  /// Shows the one-time token (with copy affordance).
  Future<void> _showTokenDialog(BuildContext context, UserView user) async {
    await showDialog<void>(
      context: context,
      builder: (ctx) => AlertDialog(
        title: const Text('User created — save the token'),
        content: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Text('User: ${user.name}'),
            const SizedBox(height: 8),
            SelectableText(user.token ?? ''),
            const SizedBox(height: 8),
            const Text(
              'This token is shown only once. The client presents it as '
              'Authorization: Bearer <token> on the proxy port so requests '
              'are attributed to this user.',
              style: TextStyle(fontSize: 12, color: Colors.black54),
            ),
          ],
        ),
        actions: [
          TextButton(onPressed: () => Navigator.pop(ctx), child: const Text('Close')),
        ],
      ),
    );
  }

  /// Edits the user's monthly budget (0 = unlimited).
  Future<void> _editBudget(BuildContext context, WidgetRef ref, UserView user) async {
    // Pre-fill a clean number ("40" not "40.0").
    final prefilled = user.monthlyBudget > 0
        ? user.monthlyBudget.toStringAsFixed(1).replaceAll(RegExp(r'\.0$'), '')
        : '';
    final controller = TextEditingController(text: prefilled);
    final value = await showDialog<String>(
      context: context,
      builder: (ctx) => AlertDialog(
        title: Text('Monthly budget — ${user.name}'),
        content: TextField(
          controller: controller,
          autofocus: true,
          keyboardType: const TextInputType.numberWithOptions(decimal: true),
          decoration: const InputDecoration(
            labelText: 'Monthly budget (\$)',
            hintText: '0 = unlimited',
            border: OutlineInputBorder(),
          ),
        ),
        actions: [
          TextButton(onPressed: () => Navigator.pop(ctx), child: const Text('Cancel')),
          FilledButton(
            onPressed: () => Navigator.pop(ctx, controller.text.trim()),
            child: const Text('Save'),
          ),
        ],
      ),
    );
    if (value == null) return;
    final budget = double.tryParse(value) ?? 0;
    try {
      await ref
          .read(stateProvider.notifier)
          .updateUser(user.id, monthlyBudget: budget < 0 ? 0 : budget);
    } catch (e) {
      if (context.mounted) {
        ScaffoldMessenger.of(context)
            .showSnackBar(SnackBar(content: Text('Save failed: $e')));
      }
    }
  }

  /// Edits the user's rate limits (RPM / TPM; 0 = unlimited).
  Future<void> _editLimits(BuildContext context, WidgetRef ref, UserView user) async {
    final rpmController =
        TextEditingController(text: user.rpm > 0 ? '${user.rpm}' : '');
    final tpmController =
        TextEditingController(text: user.tpm > 0 ? '${user.tpm}' : '');
    final ok = await showDialog<bool>(
      context: context,
      builder: (ctx) => AlertDialog(
        title: Text('Rate limits — ${user.name}'),
        content: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            TextField(
              controller: rpmController,
              autofocus: true,
              keyboardType: TextInputType.number,
              decoration: const InputDecoration(
                labelText: 'Requests per minute (RPM)',
                hintText: '0 = unlimited',
                border: OutlineInputBorder(),
              ),
            ),
            const SizedBox(height: 12),
            TextField(
              controller: tpmController,
              keyboardType: TextInputType.number,
              decoration: const InputDecoration(
                labelText: 'Tokens per minute (TPM)',
                hintText: '0 = unlimited',
                border: OutlineInputBorder(),
              ),
            ),
          ],
        ),
        actions: [
          TextButton(onPressed: () => Navigator.pop(ctx, false), child: const Text('Cancel')),
          FilledButton(
            onPressed: () => Navigator.pop(ctx, true),
            child: const Text('Save'),
          ),
        ],
      ),
    );
    if (ok != true) return;
    final rpm = int.tryParse(rpmController.text.trim()) ?? 0;
    final tpm = int.tryParse(tpmController.text.trim()) ?? 0;
    try {
      await ref
          .read(stateProvider.notifier)
          .updateUser(user.id, rpm: rpm < 0 ? 0 : rpm, tpm: tpm < 0 ? 0 : tpm);
    } catch (e) {
      if (context.mounted) {
        ScaffoldMessenger.of(context)
            .showSnackBar(SnackBar(content: Text('Save failed: $e')));
      }
    }
  }

  /// Edits the user's model access lists (empty allowed = all models; denied
  /// wins over allowed). Models may be comma or space separated.
  Future<void> _editModels(BuildContext context, WidgetRef ref, UserView user) async {
    final allowedController = TextEditingController(text: user.allowedModels.join(', '));
    final deniedController = TextEditingController(text: user.deniedModels.join(', '));
    final ok = await showDialog<bool>(
      context: context,
      builder: (ctx) => AlertDialog(
        title: Text('Model access — ${user.name}'),
        content: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            TextField(
              controller: allowedController,
              autofocus: true,
              maxLines: 3,
              decoration: const InputDecoration(
                labelText: 'Allowed models',
                hintText: 'Comma/space separated. Empty = all models.',
                border: OutlineInputBorder(),
              ),
            ),
            const SizedBox(height: 12),
            TextField(
              controller: deniedController,
              maxLines: 3,
              decoration: const InputDecoration(
                labelText: 'Denied models',
                hintText: 'Comma/space separated. Denied wins over allowed.',
                border: OutlineInputBorder(),
              ),
            ),
          ],
        ),
        actions: [
          TextButton(onPressed: () => Navigator.pop(ctx, false), child: const Text('Cancel')),
          FilledButton(
            onPressed: () => Navigator.pop(ctx, true),
            child: const Text('Save'),
          ),
        ],
      ),
    );
    if (ok != true) return;
    final allowed = _splitModels(allowedController.text);
    final denied = _splitModels(deniedController.text);
    try {
      await ref
          .read(stateProvider.notifier)
          .updateUser(user.id, allowedModels: allowed, deniedModels: denied);
    } catch (e) {
      if (context.mounted) {
        ScaffoldMessenger.of(context)
            .showSnackBar(SnackBar(content: Text('Save failed: $e')));
      }
    }
  }

  /// Splits a comma/space separated model list, trimming empties.
  List<String> _splitModels(String text) {
    return text
        .split(RegExp(r'[,\s]+'))
        .map((s) => s.trim())
        .where((s) => s.isNotEmpty)
        .toList();
  }

  Future<void> _regenerate(BuildContext context, WidgetRef ref, UserView user) async {
    final ok = await showDialog<bool>(
      context: context,
      builder: (ctx) => AlertDialog(
        title: const Text('Regenerate token?'),
        content: Text('The current token for "${user.name}" will stop working.'),
        actions: [
          TextButton(onPressed: () => Navigator.pop(ctx, false), child: const Text('Cancel')),
          FilledButton(
              onPressed: () => Navigator.pop(ctx, true), child: const Text('Regenerate')),
        ],
      ),
    );
    if (ok != true) return;
    try {
      final token = await ref.read(stateProvider.notifier).regenerateUserToken(user.id);
      if (!context.mounted) return;
      await showDialog<void>(
        context: context,
        builder: (ctx) => AlertDialog(
          title: const Text('New token — shown once'),
          content: SelectableText(token),
          actions: [
            TextButton(onPressed: () => Navigator.pop(ctx), child: const Text('Close')),
          ],
        ),
      );
    } catch (e) {
      if (context.mounted) {
        ScaffoldMessenger.of(context)
            .showSnackBar(SnackBar(content: Text('Regenerate failed: $e')));
      }
    }
  }

  @override
  Widget build(BuildContext context, WidgetRef ref) {
    final stateAsync = ref.watch(stateProvider);
    return stateAsync.when(
      loading: () => const Center(child: CircularProgressIndicator()),
      error: (e, _) => Center(child: Text('$e')),
      data: (state) {
        final users = state.users;
        return Column(
          children: [
            Padding(
              padding: const EdgeInsets.fromLTRB(12, 10, 12, 4),
              child: Row(
                children: [
                  const Text('API users',
                      style: TextStyle(fontWeight: FontWeight.w600)),
                  const SizedBox(width: 8),
                  Text('${users.length} users',
                      style: Theme.of(context).textTheme.bodySmall),
                  const Spacer(),
                  FilledButton.icon(
                    onPressed: () => _showCreateDialog(context, ref),
                    icon: const Icon(Icons.person_add, size: 18),
                    label: const Text('Add user'),
                  ),
                ],
              ),
            ),
            Expanded(
              child: users.isEmpty
                  ? const Center(
                      child: Text(
                          'No users yet. Create a user to get a token, then point a '
                          'client at the proxy with it to track usage per user.'))
                  : ListView.builder(
                      padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 4),
                      itemCount: users.length,
                      itemBuilder: (context, i) {
                        final u = users[i];
                        return Card(
                          margin: const EdgeInsets.symmetric(vertical: 3),
                          child: ListTile(
                            leading: CircleAvatar(
                              radius: 16,
                              child: Text(u.name.isNotEmpty
                                  ? u.name[0].toUpperCase()
                                  : '?'),
                            ),
                            title: Row(
                              children: [
                                Flexible(
                                  child: Text(u.name,
                                      overflow: TextOverflow.ellipsis,
                                      style: const TextStyle(
                                          fontWeight: FontWeight.w600)),
                                ),
                                const SizedBox(width: 6),
                                if (!u.enabled)
                                  Container(
                                    padding: const EdgeInsets.symmetric(
                                        horizontal: 5, vertical: 1),
                                    decoration: BoxDecoration(
                                      color: Colors.grey.withValues(alpha: 0.15),
                                      borderRadius: BorderRadius.circular(4),
                                    ),
                                    child: Text('disabled',
                                        style: TextStyle(
                                            fontSize: 10,
                                            color: Colors.grey.shade700)),
                                  ),
                              ],
                            ),
                            subtitle: Text(
                              '${u.lastSeen == null ? 'never used' : 'last seen ${u.lastSeen!.toLocal()}'
                                  } · created ${u.createdAt?.toLocal().toIso8601String() ?? '—'}'
                              '${u.monthlyBudget > 0 ? ' · budget \$${u.monthlyBudget.toStringAsFixed(0)}/mo' : ''}'
                              '${u.rpm > 0 || u.tpm > 0 ? ' · rpm ${u.rpm} · tpm ${u.tpm}' : ''}'
                              '${u.allowedModels.isNotEmpty ? ' · only: ${u.allowedModels.join(', ')}' : ''}'
                              '${u.deniedModels.isNotEmpty ? ' · deny: ${u.deniedModels.join(', ')}' : ''}',
                              style: Theme.of(context).textTheme.bodySmall,
                            ),
                            trailing: PopupMenuButton<String>(
                              onSelected: (v) async {
                                final notifier = ref.read(stateProvider.notifier);
                                switch (v) {
                                  case 'toggle':
                                    await notifier.updateUser(u.id,
                                        enabled: !u.enabled);
                                  case 'budget':
                                    await _editBudget(context, ref, u);
                                  case 'limits':
                                    await _editLimits(context, ref, u);
                                  case 'models':
                                    await _editModels(context, ref, u);
                                  case 'regenerate':
                                    await _regenerate(context, ref, u);
                                  case 'delete':
                                    final ok = await showDialog<bool>(
                                      context: context,
                                      builder: (ctx) => AlertDialog(
                                        title: const Text('Delete user?'),
                                        content: Text(
                                            'Remove "${u.name}"? Their token stops '
                                            'working and statistics stay in the log.'),
                                        actions: [
                                          TextButton(
                                              onPressed: () =>
                                                  Navigator.pop(ctx, false),
                                              child: const Text('Cancel')),
                                          FilledButton(
                                              onPressed: () =>
                                                  Navigator.pop(ctx, true),
                                              child: const Text('Delete')),
                                        ],
                                      ),
                                    );
                                    if (ok == true) await notifier.deleteUser(u.id);
                                }
                              },
                              itemBuilder: (_) => [
                                PopupMenuItem(
                                    value: 'toggle',
                                    child: Text(u.enabled ? 'Disable' : 'Enable')),
                                PopupMenuItem(
                                    value: 'budget',
                                    child: Text(u.monthlyBudget > 0
                                        ? 'Edit budget (\$${u.monthlyBudget.toStringAsFixed(0)})'
                                        : 'Set monthly budget')),
                                PopupMenuItem(
                                    value: 'limits',
                                    child: Text(u.rpm > 0 || u.tpm > 0
                                        ? 'Edit limits (rpm ${u.rpm} · tpm ${u.tpm})'
                                        : 'Set rate limits')),
                                PopupMenuItem(
                                    value: 'models',
                                    child: Text(
                                        u.allowedModels.isNotEmpty || u.deniedModels.isNotEmpty
                                            ? 'Edit model access'
                                            : 'Set model access')),
                                const PopupMenuItem(
                                    value: 'regenerate',
                                    child: Text('Regenerate token')),
                                const PopupMenuItem(
                                    value: 'delete', child: Text('Delete')),
                              ],
                            ),
                          ),
                        );
                      },
                    ),
            ),
          ],
        );
      },
    );
  }
}

/// Add/edit wizard: Provider → Name → API key → Test connection → Save.
class _AccountWizardDialog extends ConsumerStatefulWidget {
  const _AccountWizardDialog({required this.ref, this.account});

  final WidgetRef ref;
  final AccountView? account;

  @override
  ConsumerState<_AccountWizardDialog> createState() => _AccountWizardDialogState();
}

class _AccountWizardDialogState extends ConsumerState<_AccountWizardDialog> {
  late final TextEditingController _name;
  late final TextEditingController _key;
  late ProviderKind _provider;
  int _step = 0;
  bool _testing = false;
  String? _testResult;
  String? _error;

  bool get _isEdit => widget.account != null;

  @override
  void initState() {
    super.initState();
    _name = TextEditingController(text: widget.account?.name ?? '');
    _key = TextEditingController(text: '');
    _provider = widget.account?.provider ?? ProviderKind.opencode;
  }

  @override
  void dispose() {
    _name.dispose();
    _key.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final steps = _isEdit ? ['Name', 'Provider', 'API key', 'Test', 'Save'] : ['Provider', 'Name', 'API key', 'Test', 'Save'];
    return AlertDialog(
      title: Text(_isEdit ? 'Edit account' : 'Add account'),
      content: SizedBox(
        width: 420,
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            SingleChildScrollView(
              scrollDirection: Axis.horizontal,
              child: Row(
                children: [
                  for (var i = 0; i < steps.length; i++) ...[
                    _StepDot(index: i, current: _step, label: steps[i]),
                    if (i < steps.length - 1) const SizedBox(width: 4),
                  ],
                ],
              ),
            ),
            const SizedBox(height: 16),
            AnimatedSwitcher(
              duration: const Duration(milliseconds: 150),
              child: _stepBody(),
            ),
            if (_error != null) ...[
              const SizedBox(height: 8),
              Text('$_error',
                  style: const TextStyle(color: Colors.red, fontSize: 12)),
            ],
          ],
        ),
      ),
      actions: [
        TextButton(
          onPressed: _step == 0 ? null : () => setState(() => _step -= 1),
          child: const Text('Back'),
        ),
        if (_step == 0 || _step == 1 || _step == 2)
          FilledButton(onPressed: _next, child: const Text('Next'))
        else if (_step == 3)
          Row(
            mainAxisSize: MainAxisSize.min,
            children: [
              if (_testResult == null)
                FilledButton(
                  onPressed: _testing ? null : _test,
                  child: _testing
                      ? const SizedBox(
                          width: 16,
                          height: 16,
                          child: CircularProgressIndicator(strokeWidth: 2))
                      : const Text('Test connection'),
                ),
              const SizedBox(width: 8),
              FilledButton(onPressed: _save, child: const Text('Save')),
            ],
          )
        else if (_step == 4)
          Row(
            mainAxisSize: MainAxisSize.min,
            children: [
              FilledButton(onPressed: _save, child: const Text('Save')),
            ],
          )
        else
          FilledButton(onPressed: _save, child: const Text('Save')),
      ],
    );
  }

  Widget _stepBody() {
    switch (_step) {
      case 0:
        if (_isEdit) {
          return TextField(
            controller: _name,
            autofocus: true,
            decoration: const InputDecoration(
              labelText: 'Account name',
              hintText: 'e.g. Work, Personal',
              border: OutlineInputBorder(),
            ),
          );
        }
        return _ProviderPicker(
          value: _provider,
          onChanged: (p) => setState(() => _provider = p),
        );
      case 1:
        if (_isEdit) {
          return _ProviderPicker(
            value: _provider,
            onChanged: (p) => setState(() => _provider = p),
          );
        }
        return TextField(
          controller: _name,
          autofocus: true,
          decoration: const InputDecoration(
            labelText: 'Account name',
            hintText: 'e.g. Work, Personal',
            border: OutlineInputBorder(),
          ),
        );
      case 2:
        return TextField(
          controller: _key,
          autofocus: true,
          obscureText: true,
          decoration: InputDecoration(
            labelText: 'API key',
            hintText: _provider == ProviderKind.commandcode
                ? 'Command Code API key'
                : 'sk-… (OpenCode Go subscription key)',
            border: const OutlineInputBorder(),
          ),
        );
      case 3:
        if (_testResult == null) {
          return const Text('Test the key against the provider usage API to verify it '
              'works and see current usage before saving.');
        }
        return Text(_testResult!);
      case 4:
        return Text('Save “${_name.text}”? The key is stored encrypted by the core.');
      default:
        return const SizedBox.shrink();
    }
  }

  void _next() {
    setState(() {
      _error = null;
      // Step 0 for a new account is the provider picker — always valid.
      if (_step == 0 && !_isEdit) {
        _step += 1;
        return;
      }
      // Step 1 for edit is the provider picker — always valid.
      if (_step == 1 && _isEdit) {
        _step += 1;
        return;
      }
      // Step 0 (edit) / step 1 (new) is the name field.
      if ((_step == 0 && _isEdit) || (_step == 1 && !_isEdit)) {
        if (_name.text.trim().isEmpty) {
          _error = 'Name is required';
          return;
        }
        _step += 1;
        return;
      }
      // Step 1 (edit) / step 2 (new) is the API key.
      if ((_step == 1 && _isEdit) || (_step == 2 && !_isEdit)) {
        if (_key.text.trim().isEmpty && !_isEdit) {
          _error = 'API key is required';
          return;
        }
        _step += 1;
      }
    });
  }

  Future<void> _test() async {
    setState(() {
      _testing = true;
      _error = null;
    });
    try {
      final api = ref.read(adminClientProvider);
      // For edit mode without a new key we cannot test a new key; test the
      // account on the server instead.
      final id = widget.account?.id;
      if (id != null && _key.text.trim().isEmpty) {
        final result = await api.testAccount(id);
        final usage = result['usage'];
        final u = usage is Map<String, dynamic> ? usage : const {};
        final rolling = u['rolling'] is Map ? (u['rolling'] as Map)['percent'] : null;
        final weekly = u['weekly'] is Map ? (u['weekly'] as Map)['percent'] : null;
        final monthly = u['monthly'] is Map ? (u['monthly'] as Map)['percent'] : null;
        setState(() {
          _testing = false;
          _testResult =
              'Account probe OK. Usage — 5h: ${rolling ?? '?'}% · weekly: ${weekly ?? '?'}% · monthly: ${monthly ?? '?'}%';
          // Test passed → advance to the Save step so the Save button appears.
          _step = _isEdit ? 4 : 3;
        });
      } else {
        final result = await api.testKey(_key.text.trim(), provider: _provider);
        final usage = result['usage'];
        final u = usage is Map<String, dynamic> ? usage : const {};
        final rolling = u['rolling'] is Map ? (u['rolling'] as Map)['percent'] : null;
        final weekly = u['weekly'] is Map ? (u['weekly'] as Map)['percent'] : null;
        final monthly = u['monthly'] is Map ? (u['monthly'] as Map)['percent'] : null;
        setState(() {
          _testing = false;
          _testResult =
              'Key valid. Usage — 5h: ${rolling ?? '?'}% · weekly: ${weekly ?? '?'}% · monthly: ${monthly ?? '?'}%';
          // Test passed → advance to the Save step so the Save button appears.
          _step = _isEdit ? 4 : 3;
        });
      }
    } catch (e) {
      setState(() {
        _testing = false;
        _error = 'Test failed: $e';
      });
    }
  }

  Future<void> _save() async {
    setState(() {
      _error = null;
      _testing = true;
    });
    try {
      final notifier = ref.read(stateProvider.notifier);
      if (_isEdit) {
        await notifier.updateAccount(
          widget.account!.id,
          name: _name.text.trim(),
          key: _key.text.trim().isEmpty ? null : _key.text.trim(),
          provider: _provider,
        );
      } else {
        await notifier.createAccount(
          name: _name.text.trim(),
          key: _key.text.trim(),
          provider: _provider,
        );
      }
      if (mounted) Navigator.pop(context);
    } catch (e) {
      setState(() {
        _testing = false;
        _error = 'Save failed: $e';
      });
    }
  }
}

/// Provider selector step: OpenCode Go vs Command Code.
class _ProviderPicker extends StatelessWidget {
  const _ProviderPicker({required this.value, required this.onChanged});

  final ProviderKind value;
  final ValueChanged<ProviderKind> onChanged;

  @override
  Widget build(BuildContext context) {
    return Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.start,
      children: [
        const Text('Provider',
            style: TextStyle(fontWeight: FontWeight.w600, fontSize: 13)),
        const SizedBox(height: 8),
        for (final p in ProviderKind.values) ...[
          RadioGroup<ProviderKind>(
            groupValue: value,
            onChanged: (v) {
              if (v != null) onChanged(v);
            },
            child: RadioListTile<ProviderKind>(
              value: p,
              title: Text(p.label),
              subtitle: Text(
                p == ProviderKind.commandcode
                    ? 'Command Code gateway (api.commandcode.ai)'
                    : 'OpenCode Go subscription (opencode.ai/zen/go)',
                style: Theme.of(context).textTheme.bodySmall,
              ),
              contentPadding: EdgeInsets.zero,
              dense: true,
            ),
          ),
        ],
      ],
    );
  }
}

class _StepDot extends StatelessWidget {
  const _StepDot({required this.index, required this.current, required this.label});

  final int index;
  final int current;
  final String label;

  @override
  Widget build(BuildContext context) {
    final active = index <= current;
    final dotColor = active ? Theme.of(context).colorScheme.primary : Colors.grey.shade600;
    final textColor = active ? Theme.of(context).colorScheme.primary : Colors.grey.shade700;
    return Row(
      mainAxisSize: MainAxisSize.min,
      children: [
        Container(
          width: 14,
          height: 14,
          decoration: BoxDecoration(color: dotColor, shape: BoxShape.circle),
          child: active
              ? const Icon(Icons.check, size: 10, color: Colors.white)
              : null,
        ),
        const SizedBox(width: 3),
        Text(label, style: TextStyle(fontSize: 11, color: textColor)),
        const SizedBox(width: 6),
      ],
    );
  }
}
