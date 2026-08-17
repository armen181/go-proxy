import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';

import '../../core/models.dart';
import '../../core/providers.dart';
/// Tab 3 — Routing: table of model → ordered account chain, with a wildcard
/// `*` row for the default. Editing opens an ordered multi-select of accounts.
class RoutingTab extends ConsumerWidget {
  const RoutingTab({super.key});

  @override
  Widget build(BuildContext context, WidgetRef ref) {
    final stateAsync = ref.watch(stateProvider);

    return stateAsync.when(
      loading: () => const Center(child: CircularProgressIndicator()),
      error: (e, _) => Center(child: Text('$e')),
      data: (state) {
        final rules = state.routing.rules;
        final models = state.models;
        final wildcardRules = rules.where((r) => r.model == '*').toList();
        final wildcard = wildcardRules.isNotEmpty ? wildcardRules.first : null;
        final specific = rules.where((r) => r.model != '*').toList();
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
                          child: Text('Model routing',
                              overflow: TextOverflow.ellipsis,
                              style: TextStyle(fontWeight: FontWeight.w600)),
                        ),
                        const SizedBox(width: 8),
                        Flexible(
                          child: Text('(pin models to account chains)',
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
                  TextButton.icon(
                    onPressed: () => _addRule(context, ref, models, rules),
                    icon: const Icon(Icons.add, size: 18),
                    label: const Text('Add rule'),
                  ),
                ],
              ),
            ),
            Expanded(
              child: rules.isEmpty
                  ? const Center(child: Text('No routing rules — all models use the global account order.'))
                  : ListView(
                      padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 4),
                      children: [
                        _RuleRow(
                          rule: wildcard ?? const RouteRule(model: '*', chain: []),
                          isWildcard: true,
                          onEdit: () => _editRule(
                              context, ref, wildcard ?? const RouteRule(model: '*', chain: []),
                              isWildcard: true),
                          onDelete: wildcard == null
                              ? null
                              : () => _deleteRule(context, ref, wildcard),
                        ),
                        for (final rule in specific)
                          _RuleRow(
                            rule: rule,
                            isWildcard: false,
                            onEdit: () => _editRule(context, ref, rule),
                            onDelete: () => _deleteRule(context, ref, rule),
                          ),
                      ],
                    ),
            ),
          ],
        );
      },
    );
  }

  void _addRule(BuildContext context, WidgetRef ref, List<String> models, List<RouteRule> rules) {
    _editRule(context, ref, null, availableModels: models, existingRules: rules);
  }

  Future<void> _editRule(
    BuildContext context,
    WidgetRef ref,
    RouteRule? rule, {
    List<String>? availableModels,
    List<RouteRule>? existingRules,
    bool isWildcard = false,
  }) async {
    final state = ref.read(stateProvider).value;
    if (state == null) return;
    final accountNames = {for (final a in state.accounts) a.id: a.name};
    final models = availableModels ?? state.models;
    final rules = existingRules ?? state.routing.rules;

    final result = await showDialog<_RuleDraft>(
      context: context,
      builder: (_) => _RuleDialog(
        initial: rule,
        models: models,
        isWildcard: isWildcard,
        accountNames: accountNames,
        accountIds: state.accounts.map((a) => a.id).toList(),
      ),
    );
    if (result == null) return;

    var next = List<RouteRule>.from(rules.where((r) => !isWildcard || r.model != '*'));
    if (rule != null) {
      // Editing an existing rule: replace it.
      next = next.where((r) => r.model != rule.model).toList();
    }
    final wildcard = next.where((r) => r.model == '*').toList();
    final specific = next.where((r) => r.model != '*').toList();
    specific.add(RouteRule(model: result.model, chain: result.chain));
    specific.sort((a, b) => a.model.compareTo(b.model));
    next = [...specific, ...wildcard];

    try {
      await ref
          .read(stateProvider.notifier)
          .putRouting(rules: next, preferred: state.routing.preferred);
    } catch (e) {
      if (context.mounted) {
        ScaffoldMessenger.of(context).showSnackBar(SnackBar(content: Text('Save failed: $e')));
      }
    }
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

  Future<void> _deleteRule(BuildContext context, WidgetRef ref, RouteRule rule) async {
    final state = ref.read(stateProvider).value;
    if (state == null) return;
    final next = state.routing.rules.where((r) => r.model != rule.model).toList();
    try {
      await ref
          .read(stateProvider.notifier)
          .putRouting(rules: next, preferred: state.routing.preferred);
    } catch (e) {
      if (context.mounted) {
        ScaffoldMessenger.of(context).showSnackBar(SnackBar(content: Text('Delete failed: $e')));
      }
    }
  }
}

class _RuleRow extends ConsumerWidget {
  const _RuleRow({
    required this.rule,
    required this.isWildcard,
    required this.onEdit,
    required this.onDelete,
  });

  final RouteRule rule;
  final bool isWildcard;
  final VoidCallback onEdit;
  final VoidCallback? onDelete;

  @override
  Widget build(BuildContext context, WidgetRef ref) {
    final state = ref.watch(stateProvider).value;
    final names = {for (final a in state?.accounts ?? <AccountView>[]) a.id: a.name};
    final chain = rule.chain;
    final protocol = isWildcard ? null : (state?.protocolFor(rule.model) ?? 'chat');
    return Card(
      margin: const EdgeInsets.symmetric(vertical: 3),
      child: ListTile(
        dense: true,
        leading: Icon(isWildcard ? Icons.all_inclusive : Icons.route, size: 20),
        title: Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            Flexible(
              child: Text(isWildcard ? '* (default)' : rule.model,
                  overflow: TextOverflow.ellipsis,
                  style: const TextStyle(fontWeight: FontWeight.w600)),
            ),
            if (protocol != null) ...[
              const SizedBox(width: 8),
              _ProtocolChip(protocol: protocol),
            ],
          ],
        ),
        subtitle: Text(
          isWildcard
              ? 'Default chain: ${_chainLabel(chain, names)}'
              : 'Chain: ${_chainLabel(chain, names)}',
          maxLines: 2,
          overflow: TextOverflow.ellipsis,
        ),
        trailing: Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            IconButton(
              tooltip: 'Edit',
              icon: const Icon(Icons.edit_outlined, size: 18),
              onPressed: onEdit,
            ),
            if (onDelete != null)
              IconButton(
                tooltip: 'Delete',
                icon: const Icon(Icons.delete_outline, size: 18),
                onPressed: onDelete,
              ),
          ],
        ),
      ),
    );
  }

  String _chainLabel(List<String> chain, Map<String, String> names) {
    if (chain.isEmpty) return 'global account order';
    return chain.map((id) => names[id] ?? id).join(' → ');
  }
}

class _RuleDraft {
  const _RuleDraft({required this.model, required this.chain});
  final String model;
  final List<String> chain;
}

/// Small chip showing a model's upstream protocol
/// ("responses" | "chat" | "messages", ARCHITECTURE.md §2.1). The color gives
/// an at-a-glance cue; the label is the ground truth.
class _ProtocolChip extends StatelessWidget {
  const _ProtocolChip({required this.protocol});

  final String protocol;

  Color get _color {
    switch (protocol) {
      case 'responses':
        return Colors.indigo.shade100;
      case 'messages':
        return Colors.amber.shade100;
      default:
        return Colors.blueGrey.shade100;
    }
  }

  Color get _fg {
    switch (protocol) {
      case 'responses':
        return Colors.indigo.shade900;
      case 'messages':
        return Colors.brown.shade900;
      default:
        return Colors.blueGrey.shade900;
    }
  }

  @override
  Widget build(BuildContext context) {
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 2),
      decoration: BoxDecoration(
        color: _color,
        borderRadius: BorderRadius.circular(8),
      ),
      child: Text(
        protocol,
        style: TextStyle(
          fontSize: 11,
          fontWeight: FontWeight.w600,
          color: _fg,
          fontFamily: 'monospace',
        ),
      ),
    );
  }
}

class _RuleDialog extends StatefulWidget {
  const _RuleDialog({
    required this.initial,
    required this.models,
    required this.isWildcard,
    required this.accountNames,
    required this.accountIds,
  });

  final RouteRule? initial;
  final List<String> models;
  final bool isWildcard;
  final Map<String, String> accountNames;
  final List<String> accountIds;

  @override
  State<_RuleDialog> createState() => _RuleDialogState();
}

class _RuleDialogState extends State<_RuleDialog> {
  late final List<String> _chain;
  late String _model;
  final Set<String> _included = {};

  @override
  void initState() {
    super.initState();
    _model = widget.initial?.model ?? '';
    _chain = List.of(widget.initial?.chain ?? []);
    _included.addAll(_chain);
  }

  @override
  Widget build(BuildContext context) {
    final accountNames = widget.accountNames;
    return AlertDialog(
      title: Text(widget.isWildcard ? 'Default chain (*)' : 'Edit rule: $_model'),
      content: SizedBox(
        width: 420,
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            if (!widget.isWildcard)
              DropdownButtonFormField<String>(
                initialValue: _model.isEmpty ? null : _model,
                decoration: const InputDecoration(
                  labelText: 'Model',
                  border: OutlineInputBorder(),
                ),
                items: [
                  for (final m in widget.models)
                    DropdownMenuItem(value: m, child: Text(m)),
                ],
                onChanged: (v) => setState(() => _model = v ?? ''),
              ),
            const SizedBox(height: 12),
            const Text('Ordered chain (checked, top = preferred):',
                style: TextStyle(fontSize: 12, fontWeight: FontWeight.w600)),
            const SizedBox(height: 4),
            Flexible(
              child: widget.accountIds.isEmpty
                  ? const Text('Add accounts first.')
                  : ReorderableListView.builder(
                      shrinkWrap: true,
                      buildDefaultDragHandles: false,
                      itemCount: widget.accountIds.length,
                      onReorderItem: (oldIndex, newIndex) {
                        setState(() {
                          final list = List<String>.from(widget.accountIds);
                          final moved = list.removeAt(oldIndex);
                          list.insert(newIndex, moved);
                          _chain = list.where(_included.contains).toList();
                        });
                      },
                      itemBuilder: (context, i) {
                        final id = widget.accountIds[i];
                        return ListTile(
                          key: ValueKey(id),
                          dense: true,
                          leading: ReorderableDragStartListener(
                            index: i,
                            child: const Icon(Icons.drag_handle, size: 18),
                          ),
                          title: Text(accountNames[id] ?? id),
                          trailing: Checkbox(
                            value: _included.contains(id),
                            onChanged: (v) => setState(() {
                              if (v == true) {
                                _included.add(id);
                                if (!_chain.contains(id)) _chain.add(id);
                              } else {
                                _included.remove(id);
                                _chain.remove(id);
                              }
                            }),
                          ),
                        );
                      },
                    ),
            ),
          ],
        ),
      ),
      actions: [
        TextButton(onPressed: () => Navigator.pop(context), child: const Text('Cancel')),
        FilledButton(
          onPressed: _chain.isEmpty ? null : () {
            Navigator.pop(
                context, _RuleDraft(model: widget.isWildcard ? '*' : _model, chain: _chain));
          },
          child: const Text('Save'),
        ),
      ],
    );
  }
}
