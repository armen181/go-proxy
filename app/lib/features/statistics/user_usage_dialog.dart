import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';

import '../../core/api_client.dart';
import '../../core/models.dart';
import '../../core/providers.dart';
import '../../widgets/token_chart.dart';

/// Opens the per-user usage popup: an animated, interactive chart of
/// input/output/cache tokens over time with a model filter.
Future<void> showUserUsageDialog(
  BuildContext context,
  WidgetRef ref,
  String userId,
  String userName,
) async {
  final api = ref.read(adminClientProvider);
  await showDialog<void>(
    context: context,
    builder: (ctx) => _UserUsageDialog(
      userId: userId,
      userName: userName,
      api: api,
    ),
  );
}

class _UserUsageDialog extends ConsumerStatefulWidget {
  const _UserUsageDialog({
    required this.userId,
    required this.userName,
    required this.api,
  });

  final String userId;
  final String userName;
  final AdminApiClient api;

  @override
  ConsumerState<_UserUsageDialog> createState() => _UserUsageDialogState();
}

class _UserUsageDialogState extends ConsumerState<_UserUsageDialog> {
  String? _selectedModel; // null = all models
  int _hours = 24;
  late Future<UserTimeSeries> _series;

  @override
  void initState() {
    super.initState();
    _series = _fetch();
  }

  Future<UserTimeSeries> _fetch() {
    return widget.api.getStatsTimeseries(
      userId: widget.userId,
      model: _selectedModel ?? '',
      hours: _hours,
      bucket: '5m',
    );
  }

  void _reload() {
    final f = _fetch();
    setState(() {
      _series = f;
    });
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return AlertDialog(
      title: Row(
        children: [
          CircleAvatar(
            radius: 14,
            child: Text(widget.userName.isNotEmpty
                ? widget.userName[0].toUpperCase()
                : '?'),
          ),
          const SizedBox(width: 10),
          Text('${widget.userName.isEmpty ? widget.userId : widget.userName} — usage'),
        ],
      ),
      content: SizedBox(
        width: 720,
        child: SingleChildScrollView(
          child: Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
            // Legend.
            Row(
              children: const [
                _LegendDot(color: Color(0xFF1E88E5), label: 'Input'),
                SizedBox(width: 12),
                _LegendDot(color: Color(0xFF43A047), label: 'Output'),
                SizedBox(width: 12),
                _LegendDot(color: Color(0xFFFB8C00), label: 'Cache read'),
              ],
            ),
            const SizedBox(height: 8),
            // Model filter chips + window.
            FutureBuilder<UserTimeSeries>(
              future: _series,
              builder: (context, snap) {
                final models = snap.data?.models ?? const <String>[];
                return Wrap(
                  spacing: 6,
                  runSpacing: 4,
                  crossAxisAlignment: WrapCrossAlignment.center,
                  children: [
                    ChoiceChip(
                      label: const Text('All models'),
                      selected: _selectedModel == null,
                      onSelected: (_) {
                        _selectedModel = null;
                        _reload();
                      },
                      visualDensity: VisualDensity.compact,
                    ),
                    for (final m in models)
                      ChoiceChip(
                        label: Text(m),
                        selected: _selectedModel == m,
                        onSelected: (_) {
                          _selectedModel = m;
                          _reload();
                        },
                        visualDensity: VisualDensity.compact,
                      ),
                    const SizedBox(width: 8),
                    SegmentedButton<int>(
                      segments: const [
                        ButtonSegment(value: 1, label: Text('1h')),
                        ButtonSegment(value: 24, label: Text('24h')),
                        ButtonSegment(value: 168, label: Text('7d')),
                      ],
                      selected: {_hours},
                      onSelectionChanged: (s) {
                        _hours = s.first;
                        _reload();
                      },
                      style: const ButtonStyle(
                          visualDensity: VisualDensity.compact),
                    ),
                  ],
                );
              },
            ),
            const SizedBox(height: 10),
            // Chart.
            SizedBox(
              height: 260,
              width: 720,
              child: FutureBuilder<UserTimeSeries>(
                future: _series,
                builder: (context, snap) {
                  if (snap.hasError) {
                    return Center(child: Text('Failed: ${snap.error}'));
                  }
                  if (!snap.hasData) {
                    return const Center(child: CircularProgressIndicator());
                  }
                  return TokenChart(buckets: snap.data!.buckets);
                },
              ),
            ),
            const SizedBox(height: 6),
            Text(
              'Hover the chart to inspect each time bucket. '
              'Stacked: cache read (bottom), output (middle), input (top).',
              style: theme.textTheme.bodySmall
                  ?.copyWith(color: Colors.grey.shade600),
            ),
          ],
          ),
        ),
      ),
      actions: [
        TextButton(
          onPressed: () => Navigator.pop(context),
          child: const Text('Close'),
        ),
      ],
    );
  }
}

class _LegendDot extends StatelessWidget {
  const _LegendDot({required this.color, required this.label});

  final Color color;
  final String label;

  @override
  Widget build(BuildContext context) {
    return Row(
      mainAxisSize: MainAxisSize.min,
      children: [
        Container(
          width: 10,
          height: 10,
          decoration: BoxDecoration(color: color, shape: BoxShape.circle),
        ),
        const SizedBox(width: 4),
        Text(label, style: Theme.of(context).textTheme.bodySmall),
      ],
    );
  }
}
