import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';

import '../../core/models.dart';
import '../../core/providers.dart';

/// Tab 2 — Accounts: priority-ordered list (drag-reorder), add wizard
/// (Name → API key → Test connection → Save), edit/delete, masked keys with
/// reveal toggle.
class AccountsTab extends ConsumerWidget {
  const AccountsTab({super.key});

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
          ],
        ),
        trailing: Row(
          mainAxisSize: MainAxisSize.min,
          children: [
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
}

/// Add/edit wizard: Name → API key → Test connection → Save.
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
