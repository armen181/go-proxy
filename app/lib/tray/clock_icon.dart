import 'dart:io';
import 'dart:math' as math;
import 'dart:typed_data';
import 'dart:ui' as ui;

import 'package:flutter/material.dart';

/// Generates the tray clock-glyph icons at runtime with dart:ui (no binary
/// assets needed, works on all three desktop platforms).
///
/// Icons are written into the app bundle's `flutter_assets/icon/` directory so
/// tray_manager can resolve them by relative path on Linux/Windows, and so
/// macOS's base64 `rootBundle.load` path also finds them (flutter_assets is a
/// real directory on desktop).
class ClockIcon {
  static const int size = 64;

  /// Returns the relative asset path (`icon/clock_green.png`, …) after
  /// (re)generating the PNG for [color].
  static Future<String> generate(Color color) async {
    final name = _nameFor(color);
    final relPath = 'icon/clock_$name.png';
    final assetDir = _assetDir();
    final file = File('$assetDir/$relPath');
    if (file.existsSync()) return relPath;
    final bytes = await renderPng(color);
    try {
      await Directory('$assetDir/icon').create(recursive: true);
      await file.writeAsBytes(bytes, flush: true);
    } catch (e) {
      debugPrint('ClockIcon: failed to write icon asset: $e');
    }
    return relPath;
  }

  static Future<Uint8List> renderPng(Color color) async {
    final recorder = ui.PictureRecorder();
    final canvas = Canvas(recorder);
    _paintClock(canvas, Size.square(size.toDouble()), color);
    final picture = recorder.endRecording();
    final image = await picture.toImage(size, size);
    final data = await image.toByteData(format: ui.ImageByteFormat.png);
    picture.dispose();
    image.dispose();
    return data!.buffer.asUint8List();
  }

  /// Maps a tray state to a name used for caching.
  static String _nameFor(Color color) {
    if (color == Colors.green) return 'green';
    if (color == Colors.amber) return 'amber';
    return 'red';
  }

  static String _assetDir() {
    final exe = Platform.resolvedExecutable;
    final dir = File(exe).parent.path;
    return '$dir/data/flutter_assets';
  }

  static void _paintClock(Canvas canvas, Size size, Color color) {
    final center = size.center(Offset.zero);
    final radius = size.shortestSide / 2 - 2;
    final paint = Paint()
      ..isAntiAlias = true
      ..style = PaintingStyle.fill;

    // Face.
    paint.color = Colors.white;
    canvas.drawCircle(center, radius, paint);

    // Rim.
    paint.style = PaintingStyle.stroke;
    paint.strokeWidth = 2.5;
    paint.color = color;
    canvas.drawCircle(center, radius - 1, paint);

    // Hour ticks (12).
    final tickPaint = Paint()
      ..color = color
      ..strokeWidth = 2
      ..strokeCap = StrokeCap.round;
    for (var i = 0; i < 12; i++) {
      final angle = i * math.pi / 6;
      final outer = Offset(center.dx + (radius - 4) * math.cos(angle),
          center.dy + (radius - 4) * math.sin(angle));
      final innerLen = i % 3 == 0 ? 8.0 : 4.0;
      final inner = Offset(center.dx + (radius - 4 - innerLen) * math.cos(angle),
          center.dy + (radius - 4 - innerLen) * math.sin(angle));
      canvas.drawLine(inner, outer, tickPaint);
    }

    // Hands: 10:10-ish layout reads as a clock.
    final handPaint = Paint()
      ..color = color
      ..strokeWidth = 3
      ..strokeCap = StrokeCap.round;
    final hourLen = radius * 0.45;
    final minLen = radius * 0.68;
    final hourAngle = -math.pi / 2 + (10 / 12) * 2 * math.pi;
    final minAngle = -math.pi / 2 + (10 / 60) * 2 * math.pi;
    canvas.drawLine(
      center,
      Offset(center.dx + hourLen * math.cos(hourAngle),
          center.dy + hourLen * math.sin(hourAngle)),
      handPaint,
    );
    handPaint.strokeWidth = 2;
    canvas.drawLine(
      center,
      Offset(center.dx + minLen * math.cos(minAngle),
          center.dy + minLen * math.sin(minAngle)),
      handPaint,
    );

    // Center dot.
    paint.style = PaintingStyle.fill;
    paint.color = color;
    canvas.drawCircle(center, 2.5, paint);
  }
}
