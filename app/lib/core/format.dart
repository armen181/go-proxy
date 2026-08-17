import 'package:flutter/material.dart';
import 'package:intl/intl.dart';

import 'models.dart';

/// Semantic level for a quota bar, used for color semantics:
///   <80% green · 80–98% amber · ≥98% or rate-limited red
enum QuotaLevel { low, warn, high }

/// Maps a quota window to its semantic level using the ARCHITECTURE.md §6.2
/// color semantics. Pure function — unit-testable without Flutter bindings.
QuotaLevel quotaLevel(double percent, String status) {
  if (status == 'rate-limited' || percent >= 98) return QuotaLevel.high;
  if (percent >= 80) return QuotaLevel.warn;
  return QuotaLevel.low;
}

/// Resolves the semantic level for a window with sensible defaults.
QuotaLevel windowLevel(QuotaWindow w) => quotaLevel(w.percent, w.status);

Color levelColor(BuildContext context, QuotaLevel level) {
  switch (level) {
    case QuotaLevel.low:
      return Colors.green;
    case QuotaLevel.warn:
      return Colors.amber.shade700;
    case QuotaLevel.high:
      return Colors.red;
  }
}

/// Formats a quota percent as an integer percentage string.
String formatPercent(double percent) => '${percent.toStringAsFixed(0)}%';

/// Formats a dollar estimate (e.g. 5.16 → "$5.2").
String formatDollar(double value) => '\$${NumberFormat('#.#').format(value)}';

/// Formats the derived dollar estimate for a window: `$X/$Y`, or null when the
/// percent is zero/unknown (no estimate possible). Derivation: percent/100 ×
/// the window's effective allowance (upstream-reported USD cap when present,
/// else the built-in $12/$30/$60 OpenCode defaults). Display-only; the
/// upstream percent remains authoritative.
String? dollarEstimate(QuotaWindow w, WindowName name) {
  if (w.percent <= 0) return null;
  final allowance = w.effectiveAllowance(name);
  final used = w.percent / 100 * allowance;
  return '${formatDollar(used)}/${formatDollar(allowance)}';
}

/// Formats a reset countdown from [resetsAt] relative to [now].
///
/// Rules (ARCHITECTURE.md §6.2):
///  * < 1 hour           → "resets in 40m"
///  * < 24 hours         → "resets in 2h 40m"
///  * < 7 days           → "resets Mon 00:00"   (weekday + time)
///  * ≥ 7 days           → "resets in 9d"
///  * zero/past          → "resets now"
String formatCountdown(DateTime resetsAt, {DateTime? now}) {
  if (resetsAt.millisecondsSinceEpoch <= 0) return 'resets soon';
  final n = now ?? DateTime.now();
  final diff = resetsAt.difference(n);
  if (diff.inSeconds <= 0) return 'resets now';
  if (diff.inMinutes < 1) return 'resets in <1m';
  if (diff.inHours < 1) return 'resets in ${diff.inMinutes}m';
  if (diff.inHours < 24) {
    final h = diff.inHours;
    final m = diff.inMinutes - h * 60;
    return m == 0 ? 'resets in ${h}h' : 'resets in ${h}h ${m}m';
  }
  if (diff.inDays < 7) {
    final local = resetsAt.toLocal();
    return 'resets ${DateFormat('EEE HH:mm').format(local)}';
  }
  return 'resets in ${diff.inDays}d';
}

/// Short label for a window name ("5-hour", "Weekly", "Monthly").
String windowLabel(WindowName name) {
  switch (name) {
    case WindowName.rolling:
      return '5-hour';
    case WindowName.weekly:
      return 'Weekly';
    case WindowName.monthly:
      return 'Monthly';
  }
}

/// Formats a latency in milliseconds as "123ms" or "2.1s".
String formatLatency(int latencyMs) {
  if (latencyMs < 1000) return '${latencyMs}ms';
  return '${(latencyMs / 1000).toStringAsFixed(1)}s';
}

/// Formats a token count compactly ("1,204 tk").
String formatTokens(int tokens) => '${NumberFormat('#,##0').format(tokens)} tk';
