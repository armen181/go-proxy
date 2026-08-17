import 'package:flutter/material.dart';

import '../core/format.dart';
import '../core/models.dart';

/// A single quota bar row: window label, bar, percent, dollar estimate,
/// reset countdown. Color semantics (<80% green, 80–98% amber, ≥98% or
/// rate-limited red) live in [quotaLevel].
class QuotaBar extends StatelessWidget {
  const QuotaBar({
    super.key,
    required this.window,
    required this.name,
    this.compact = false,
  });

  final QuotaWindow window;
  final WindowName name;
  final bool compact;

  @override
  Widget build(BuildContext context) {
    final level = windowLevel(window);
    final color = levelColor(context, level);
    final dollars = dollarEstimate(window, name);
    final percent = window.percent.clamp(0, 100);
    final countdown = formatCountdown(window.resetsAt);
    final textTheme = Theme.of(context).textTheme;
    // The vivid fill color is too light for bodySmall text on a light surface;
    // darken it (~35% toward black) so the % figure stays ≥4.5:1.
    final percentTextColor = Color.lerp(color, Colors.black, 0.35)!;

    return Padding(
      padding: EdgeInsets.symmetric(vertical: compact ? 2 : 4),
      child: Row(
        children: [
          SizedBox(
            width: 58,
            child: Text(
              windowLabel(name),
              style: textTheme.bodySmall?.copyWith(fontWeight: FontWeight.w600),
            ),
          ),
          Expanded(
            child: ClipRRect(
              borderRadius: BorderRadius.circular(3),
              child: LinearProgressIndicator(
                value: percent / 100,
                minHeight: 8,
                backgroundColor: color.withValues(alpha: 0.15),
                valueColor: AlwaysStoppedAnimation<Color>(color),
              ),
            ),
          ),
          const SizedBox(width: 8),
          SizedBox(
            width: 40,
            child: Text(
              formatPercent(window.percent),
              textAlign: TextAlign.right,
              style: textTheme.bodySmall?.copyWith(
                fontWeight: FontWeight.w700,
                color: percentTextColor,
              ),
            ),
          ),
          if (!compact) ...[
            const SizedBox(width: 6),
            SizedBox(
              width: 86,
              child: Text(
                dollars ?? '—',
                textAlign: TextAlign.right,
                style: textTheme.bodySmall?.copyWith(color: Colors.grey.shade700),
              ),
            ),
            const SizedBox(width: 6),
            SizedBox(
              width: 116,
              child: Text(
                countdown,
                textAlign: TextAlign.right,
                style: textTheme.bodySmall?.copyWith(color: Colors.grey.shade700),
              ),
            ),
          ],
        ],
      ),
    );
  }
}

/// The semantic color for a quota level (same rules as [QuotaBar]).
Color quotaBarColor(BuildContext context, QuotaWindow window) =>
    levelColor(context, windowLevel(window));
