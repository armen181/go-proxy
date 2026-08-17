import 'dart:io';
import 'dart:ui' as ui;

import 'package:flutter/material.dart';
import 'package:flutter/rendering.dart';

/// Dev-only screenshot capture for headless/CI verification.
///
/// When the `GOPROXY_SCREENSHOT_DIR` environment variable is set, the app
/// captures its own widget tree (via a [RepaintBoundary]) to PNG files after
/// startup. This works even on displays where the GL compositor is broken or
/// invisible to X11 grab tools. Production runs ignore it entirely.
class DevScreenshotter {
  DevScreenshotter._();

  /// The output directory, or null when disabled.
  static String? dir() {
    final d = Platform.environment['GOPROXY_SCREENSHOT_DIR'];
    return (d == null || d.isEmpty) ? null : d;
  }

  static bool get enabled => dir() != null;

  /// Captures the widget tree rooted at [boundary] to `$dir/$name.png`.
  static Future<void> capture(GlobalKey boundaryKey, String name) async {
    final outDir = dir();
    if (outDir == null) return;
    final ctx = boundaryKey.currentContext;
    if (ctx == null) return;
    final boundary = ctx.findRenderObject() as RenderRepaintBoundary?;
    if (boundary == null) return;
    final image = await boundary.toImage(pixelRatio: 2);
    final data = await image.toByteData(format: ui.ImageByteFormat.png);
    image.dispose();
    if (data == null) return;
    final file = File('$outDir/$name.png');
    await file.parent.create(recursive: true);
    await file.writeAsBytes(data.buffer.asUint8List(), flush: true);
  }
}
