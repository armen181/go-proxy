import 'dart:io';

import 'package:flutter/foundation.dart';

/// Single-instance lock for the desktop app.
///
/// Acquires a lockfile (default `goproxy.lock`) in the data dir containing
/// the owning pid. If another live instance holds it, [acquire] returns false
/// and the caller should focus the existing window and exit. Stale locks
/// (pid not alive) are taken over.
///
/// Release on quit via [release]. All file IO is best-effort — a lock that
/// cannot be created must not brick the app (it just runs unlocked).
class InstanceLock {
  InstanceLock({required this.file});

  /// Path to the lockfile (usually `<dataDir>/goproxy.lock`).
  final File file;

  bool _held = false;

  /// True when this instance owns the lock.
  bool get held => _held;

  /// Acquires the lock. Returns false when another live instance holds it.
  bool acquire() {
    try {
      if (file.existsSync()) {
        final owner = int.tryParse(file.readAsStringSync().trim());
        if (owner != null && owner > 0 && _pidAlive(owner)) {
          // Another live instance owns the lock.
          return false;
        }
        // Stale lock: remove and take over.
        file.deleteSync();
      }
      file.parent.createSync(recursive: true);
      file.writeAsStringSync('$pid\n', flush: true);
      _held = true;
      return true;
    } catch (e) {
      // Locking is best-effort; never block app startup on a filesystem hiccup.
      debugPrint('InstanceLock: acquire failed (running unlocked): $e');
      return true;
    }
  }

  /// Releases the lock (removes the file). Best-effort.
  void release() {
    if (!_held) return;
    try {
      if (file.existsSync()) file.deleteSync();
    } catch (e) {
      debugPrint('InstanceLock: release failed: $e');
    }
    _held = false;
  }

  /// Liveness probe without killing anything: `/proc/<pid>` on Linux,
  /// `kill -0` on macOS/other POSIX, `tasklist` on Windows.
  static bool _pidAlive(int pid) {
    try {
      if (Platform.isLinux) {
        return Directory('/proc/$pid').existsSync();
      }
      if (Platform.isWindows) {
        final res = Process.runSync('tasklist', ['/FI', 'PID eq $pid']);
        return res.stdout.toString().contains('$pid');
      }
      // macOS / other POSIX: signal 0 (existence probe).
      final res = Process.runSync('kill', ['-0', '$pid']);
      return res.exitCode == 0;
    } catch (_) {
      return false;
    }
  }
}
