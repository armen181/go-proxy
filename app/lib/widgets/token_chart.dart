import 'dart:math' as math;

import 'package:flutter/material.dart';

import '../core/models.dart';

/// An interactive, animated stacked-area chart of token usage over time
/// (input / output / cache read). Hovering shows a vertical cursor with the
/// bucket values at that point.
class TokenChart extends StatefulWidget {
  const TokenChart({
    super.key,
    required this.buckets,
    this.height = 220,
  });

  final List<TimeSeriesBucket> buckets;
  final double height;

  @override
  State<TokenChart> createState() => _TokenChartState();
}

class _TokenChartState extends State<TokenChart>
    with SingleTickerProviderStateMixin {
  late AnimationController _anim;
  int? _hoverIndex;

  static const _inputColor = Color(0xFF1E88E5); // blue
  static const _outputColor = Color(0xFF43A047); // green
  static const _cacheColor = Color(0xFFFB8C00); // amber

  @override
  void initState() {
    super.initState();
    _anim = AnimationController(
      vsync: this,
      duration: const Duration(milliseconds: 700),
    );
    // Re-animate when data changes.
    WidgetsBinding.instance.addPostFrameCallback((_) => _anim.forward(from: 0));
  }

  @override
  void didUpdateWidget(covariant TokenChart oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.buckets != widget.buckets) {
      _anim.forward(from: 0);
    }
  }

  @override
  void dispose() {
    _anim.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final buckets = widget.buckets;
    return SizedBox(
      height: widget.height,
      width: double.infinity,
      child: buckets.isEmpty
          ? const Center(child: Text('No usage in this window.'))
          : MouseRegion(
              onHover: (e) {
                final w = context.size?.width ?? 1;
                final idx =
                    ((e.localPosition.dx / w) * buckets.length).floor().clamp(0, buckets.length - 1);
                if (idx != _hoverIndex) {
                  setState(() => _hoverIndex = idx);
                }
              },
              onExit: (_) => setState(() => _hoverIndex = null),
              child: AnimatedBuilder(
                animation: _anim,
                builder: (context, _) {
                  return CustomPaint(
                    size: Size.infinite,
                    painter: _ChartPainter(
                      buckets: buckets,
                      progress: Curves.easeOutCubic.transform(_anim.value),
                      hoverIndex: _hoverIndex,
                    ),
                  );
                },
              ),
            ),
    );
  }
}

class _ChartPainter extends CustomPainter {
  _ChartPainter({
    required this.buckets,
    required this.progress,
    required this.hoverIndex,
  });

  final List<TimeSeriesBucket> buckets;
  final double progress; // 0..1 animation
  final int? hoverIndex;

  @override
  void paint(Canvas canvas, Size size) {
    if (buckets.isEmpty) return;
    const padL = 8.0, padR = 8.0, padT = 12.0, padB = 22.0;
    final chartW = size.width - padL - padR;
    final chartH = size.height - padT - padB;

    // Max value across the three series for scaling (with a little headroom).
    double maxV = 1;
    for (final b in buckets) {
      final total = (b.input + b.output + b.cache).toDouble();
      if (total > maxV) maxV = total;
    }
    maxV *= 1.1;

    double xAt(int i) => padL + (i / math.max(1, buckets.length - 1)) * chartW;
    double yAt(double v) => padT + chartH - (v / maxV) * chartH;

    // Visible slice: reveal buckets progressively with the animation.
    final visibleCount = math.max(1, (buckets.length * progress).ceil());

    Path area(double Function(TimeSeriesBucket) pick, Color color) {
      final path = Path();
      var started = false;
      for (var i = 0; i < visibleCount; i++) {
        final v = pick(buckets[i]);
        final x = xAt(i), y = yAt(v);
        if (!started) {
          path.moveTo(x, y);
          started = true;
        } else {
          path.lineTo(x, y);
        }
      }
      if (visibleCount > 0) {
        final lastX = xAt(visibleCount - 1);
        path.lineTo(lastX, padT + chartH);
        path.lineTo(xAt(0), padT + chartH);
      }
      path.close();
      return path;
    }

    // Stacked areas: cache on top (cumulative), then output, then input.
    final cachePath = area((b) => b.cache.toDouble(), _TokenChartState._cacheColor);
    final outPath = area((b) => (b.cache + b.output).toDouble(), _TokenChartState._outputColor);
    final inPath = area((b) => (b.cache + b.output + b.input).toDouble(), _TokenChartState._inputColor);

    canvas.drawPath(cachePath, Paint()..color = _TokenChartState._cacheColor.withValues(alpha: 0.85));
    canvas.drawPath(outPath, Paint()..color = _TokenChartState._outputColor.withValues(alpha: 0.85));
    canvas.drawPath(inPath, Paint()..color = _TokenChartState._inputColor.withValues(alpha: 0.85));

    // Grid lines + labels.
    final gridPaint = Paint()
      ..color = Colors.grey.withValues(alpha: 0.25)
      ..strokeWidth = 1;
    final labelStyle = TextStyle(fontSize: 10, color: Colors.grey.shade600);
    for (var g = 0; g <= 4; g++) {
      final y = padT + chartH - (g / 4) * chartH;
      canvas.drawLine(Offset(padL, y), Offset(size.width - padR, y), gridPaint);
      final label = _fmt((maxV * g / 4).round());
      final tp = TextPainter(
        text: TextSpan(text: label, style: labelStyle),
        textDirection: TextDirection.ltr,
      )..layout();
      tp.paint(canvas, Offset(padL + 2, y - tp.height / 2));
    }

    // Hover cursor + tooltip.
    if (hoverIndex != null && hoverIndex! < buckets.length) {
      final b = buckets[hoverIndex!];
      final x = xAt(hoverIndex!);
      canvas.drawLine(
        Offset(x, padT),
        Offset(x, padT + chartH),
        Paint()
          ..color = Colors.black.withValues(alpha: 0.4)
          ..strokeWidth = 1.5,
      );
      _paintTooltip(
        canvas,
        Offset(x, padT + 4),
        _TokenChartState._inputColor,
        _TokenChartState._outputColor,
        _TokenChartState._cacheColor,
        b,
        chartW,
      );
    }

    // X-axis time labels (first, middle, last).
    void xLabel(int i, String text) {
      final tp = TextPainter(
        text: TextSpan(text: text, style: labelStyle),
        textDirection: TextDirection.ltr,
      )..layout();
      var x = xAt(i) - tp.width / 2;
      x = x.clamp(padL, size.width - padR - tp.width);
      tp.paint(canvas, Offset(x, size.height - padB + 4));
    }

    final first = buckets.first.time;
    final last = buckets.last.time;
    xLabel(0, '${first.hour.toString().padLeft(2, '0')}:${first.minute.toString().padLeft(2, '0')}');
    final mid = buckets.length ~/ 2;
    if (mid > 0 && mid < buckets.length - 1) {
      final m = buckets[mid].time;
      xLabel(mid, '${m.hour.toString().padLeft(2, '0')}:${m.minute.toString().padLeft(2, '0')}');
    }
    xLabel(buckets.length - 1, '${last.hour.toString().padLeft(2, '0')}:${last.minute.toString().padLeft(2, '0')}');
  }

  void _paintTooltip(
    Canvas canvas,
    Offset at,
    Color inColor,
    Color outColor,
    Color cacheColor,
    TimeSeriesBucket b,
    double chartW,
  ) {
    final lines = [
      '${b.time.hour.toString().padLeft(2, '0')}:${b.time.minute.toString().padLeft(2, '0')}',
      'input  ${_fmt(b.input)}',
      'output ${_fmt(b.output)}',
      'cache  ${_fmt(b.cache)}',
    ];
    final tp = TextPainter(
      text: TextSpan(
        style: TextStyle(fontSize: 11, color: Colors.white),
        children: [
          TextSpan(text: '${lines[0]}\n', style: const TextStyle(fontWeight: FontWeight.w700)),
          TextSpan(text: '${lines[1]}\n', style: TextStyle(color: inColor)),
          TextSpan(text: '${lines[2]}\n', style: TextStyle(color: outColor)),
          TextSpan(text: lines[3], style: TextStyle(color: cacheColor)),
        ],
      ),
      textDirection: TextDirection.ltr,
    )..layout();
    final w = tp.width + 16, h = tp.height + 10;
    var x = at.dx + 8, y = at.dy;
    if (x + w > at.dx + chartW) x = at.dx - w - 8;
    final rect = RRect.fromRectAndRadius(
      Rect.fromLTWH(x, y, w, h),
      const Radius.circular(6),
    );
    canvas.drawRRect(rect, Paint()..color = Colors.black.withValues(alpha: 0.85));
    tp.paint(canvas, Offset(x + 8, y + 5));
  }

  static String _fmt(int v) {
    if (v >= 1_000_000) return '${(v / 1_000_000).toStringAsFixed(1)}M';
    if (v >= 1_000) return '${(v / 1_000).toStringAsFixed(1)}K';
    return '$v';
  }

  @override
  bool shouldRepaint(covariant _ChartPainter old) =>
      old.buckets != buckets ||
      old.progress != progress ||
      old.hoverIndex != hoverIndex;
}
