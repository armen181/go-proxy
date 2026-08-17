import 'dart:async';
import 'dart:convert';
import 'dart:io';
import 'dart:math';

import 'package:flutter/foundation.dart';

/// Injectable ports for the core daemon. Defaults match the core
/// (config.DefaultProxyPort / DefaultAdminPort); tests and widgets can inject
/// their own values instead of hardcoding 4880/4881.
class Ports {
  const Ports({this.proxyPort = 4880, this.adminPort = 4881});

  final int proxyPort;
  final int adminPort;

  Ports copyWith({int? proxyPort, int? adminPort}) =>
      Ports(proxyPort: proxyPort ?? this.proxyPort, adminPort: adminPort ?? this.adminPort);

  String get adminBase => 'http://127.0.0.1:$adminPort';
  String get proxyBase => 'http://127.0.0.1:$proxyPort';

  @override
  bool operator ==(Object other) =>
      other is Ports && other.proxyPort == proxyPort && other.adminPort == adminPort;

  @override
  int get hashCode => Object.hash(proxyPort, adminPort);
}

/// Lifecycle status of the sidecar, surfaced to the UI.
enum SidecarStatus {
  starting,
  healthy,
  crashed,
  stopped,
}

/// Notification emitted by [SidecarManager].
class SidecarEvent {
  const SidecarEvent(this.status, [this.message = '']);

  final SidecarStatus status;
  final String message;

  @override
  String toString() => 'SidecarEvent($status, $message)';
}

/// Resolves and manages the GoProxy core daemon (`goproxyd`) as a sidecar:
/// spawn → token handoff via stdin → health-check loop → crash-restart with
/// exponential backoff → graceful stop on app quit.
///
/// The core binary is never modified here — we only consume its admin API.
class SidecarManager {
  SidecarManager({
    this.dataDir,
    String? coreBinary,
    this.onEvent,
  }) : _coreBinaryOverride = coreBinary;

  /// Per-platform data dir (ARCHITECTURE.md §5.7):
  /// Linux `~/.config/goproxy`, macOS `~/Library/Application Support/GoProxy`,
  /// Windows `%APPDATA%\GoProxy`.
  final String? dataDir;

  final String? _coreBinaryOverride;
  final void Function(SidecarEvent event)? onEvent;

  final StreamController<SidecarEvent> _eventController =
      StreamController<SidecarEvent>.broadcast();

  Process? _process;
  bool _stopping = false;
  bool _started = false;
  String? _token;
  Ports _ports = const Ports();
  Timer? _healthTimer;
  int _restartDelaySec = 1;
  String? _lastCrashError;

  /// Admin API session token handed to the core via stdin. Generated once per
  /// spawn; the core's `--admin-token` flag/`readTokenFromStdin` accepts it.
  String? get token => _token;

  /// Ports the core was spawned with (read from the local config when one
  /// exists, otherwise defaults).
  Ports get ports => _ports;

  bool get isRunning => _process != null && _process!.pid > 0;

  String? get lastCrashError => _lastCrashError;

  /// Broadcast of lifecycle events (starting/healthy/crashed/stopped).
  Stream<SidecarEvent> get events => _eventController.stream;

  /// The data directory actually used.
  String get effectiveDataDir => dataDir ?? _defaultDataDir();

  /// The core config file path inside the data dir.
  String get configPath => '$effectiveDataDir/config.json';

  // --- platform helpers ---

  static String _defaultDataDir() {
    if (Platform.isLinux) {
      final home = Platform.environment['HOME'] ?? '.';
      return '$home/.config/goproxy';
    }
    if (Platform.isMacOS) {
      final home = Platform.environment['HOME'] ?? '.';
      return '$home/Library/Application Support/GoProxy';
    }
    // Windows
    final appData = Platform.environment['APPDATA'] ?? '.';
    return '$appData\\GoProxy';
  }

  /// Generates a fresh random session token (no external uuid dependency).
  static String _generateToken() {
    final rng = Random.secure();
    final bytes = List<int>.generate(24, (_) => rng.nextInt(256));
    return bytes.map((b) => b.toRadixString(16).padLeft(2, '0')).join();
  }

  /// Locates the `goproxyd` binary. Resolution order:
  ///  1. `GOPROXY_CORE_BIN` env override
  ///  2. next to the app executable (`goproxyd` / `goproxyd.exe`)
  ///  3. `<repo>/core/goproxyd` — dev layout: the Flutter project is
  ///     `app/` and the core binary lives in `../core/`.
  ///  4. `../core/goproxyd` relative to the current working directory
  ///     (covers `flutter run` from the project root).
  @visibleForTesting
  String? resolveCoreBinary() {
    final override = _coreBinaryOverride;
    if (override != null && override.isNotEmpty) {
      if (File(override).existsSync()) return override;
    }
    final envBin = Platform.environment['GOPROXY_CORE_BIN'];
    if (envBin != null && envBin.isNotEmpty && File(envBin).existsSync()) {
      return envBin;
    }
    final exeName = Platform.isWindows ? 'goproxyd.exe' : 'goproxyd';
    final candidates = <String>[
      // 1. Next to the app executable (release bundles).
      '${_dirOfExecutable()}/$exeName',
      // 2. Dev layout: app project root is <repo>/app → ../core/goproxyd.
      '${_devProjectRoot()}/../core/$exeName',
      // 3. Relative to cwd (flutter run sets cwd to the project root).
      '../core/$exeName',
      'core/$exeName',
    ];
    for (final c in candidates) {
      if (File(c).existsSync()) return c;
    }
    return null;
  }

  static String _dirOfExecutable() {
    final exe = Platform.resolvedExecutable;
    return File(exe).parent.path;
  }

  /// Walks up from the executable looking for the Flutter project root
  /// (marker: a `pubspec.yaml` whose `name: goproxy_app`).
  static String _devProjectRoot() {
    var dir = File(Platform.resolvedExecutable).parent;
    for (var i = 0; i < 8; i++) {
      final pubspec = File('${dir.path}/pubspec.yaml');
      if (pubspec.existsSync()) {
        final text = pubspec.readAsStringSync();
        if (text.contains('name: goproxy_app')) return dir.path;
      }
      final parent = dir.parent;
      if (parent.path == dir.path) break;
      dir = parent;
    }
    return Directory.current.path;
  }

  // --- lifecycle ---

  /// Spawns the core and starts the health-check loop. Safe to call multiple
  /// times (idempotent until [stop] is called).
  Future<void> start() async {
    if (_started || _stopping) return;
    _started = true;
    _token = _generateToken();
    _ports = _readPortsFromConfig(effectiveDataDir);
    _emit(SidecarStatus.starting);
    await _spawnAndMonitor();
  }

  /// Waits until the core reports healthy (or gives up after [timeout]).
  /// Fails fast when the core is in a crash loop with a fatal startup error
  /// (e.g. the proxy port is already bound) so the UI never spins for the
  /// full timeout.
  Future<bool> waitUntilReady({Duration timeout = const Duration(seconds: 30)}) async {
    await start();
    final deadline = DateTime.now().add(timeout);
    while (DateTime.now().isBefore(deadline)) {
      final err = lastCrashError;
      if (err != null && err.contains('already in use')) return false;
      if (await _isHealthy()) return true;
      await Future<void>.delayed(const Duration(milliseconds: 300));
    }
    return await _isHealthy();
  }

  Future<void> _spawnAndMonitor() async {
    if (_stopping) return;
    final bin = resolveCoreBinary();
    if (bin == null) {
      _lastCrashError =
          'goproxyd core binary not found. Set GOPROXY_CORE_BIN or place it next to the app executable.';
      debugPrint('SidecarManager: $_lastCrashError');
      _emit(SidecarStatus.crashed, _lastCrashError!);
      _scheduleRestart();
      return;
    }
    try {
      final dir = Directory(effectiveDataDir);
      if (!dir.existsSync()) dir.createSync(recursive: true);

      final process = await Process.start(
        bin,
        [
          '--data-dir', effectiveDataDir,
          '--config', configPath,
        ],
        mode: ProcessStartMode.normal,
      );
      _process = process;
      _lastCrashError = null;
      _restartDelaySec = 1;
      debugPrint('SidecarManager: spawned $bin pid=${process.pid}');

      // Admin-token handoff: the core reads the first line of stdin.
      process.stdin.writeln(_token);
      process.stdin.flush();

      // Drain output so the child never blocks on a full pipe.
      process.stdout.transform(utf8.decoder).listen((_) {});
      process.stderr.transform(utf8.decoder).listen((line) {
        debugPrint('goproxyd: $line');
        // Surface fatal startup errors (e.g. proxy port already bound by
        // another instance) so the UI can explain instead of showing a
        // spinner. The core exits right after logging these.
        if (line.contains('bind: address already in use') ||
            line.contains('listen tcp')) {
          final port = _ports.proxyPort;
          _lastCrashError =
              'Port $port is already in use — another GoProxy instance (or '
              'another program) may be running. Close it or change the proxy '
              'port in Settings.';
          _emit(SidecarStatus.crashed, _lastCrashError!);
        }
      });

      _startHealthLoop();

      unawaited(process.exitCode.then((code) {
        if (_stopping) return;
        debugPrint('SidecarManager: core exited with code $code');
        _process = null;
        _healthTimer?.cancel();
        _lastCrashError = 'core exited with code $code';
        _emit(SidecarStatus.crashed, 'core exited with code $code');
        _scheduleRestart();
      }));
    } on ProcessException catch (e) {
      _lastCrashError = 'failed to start core: ${e.message}';
      debugPrint('SidecarManager: $_lastCrashError');
      _emit(SidecarStatus.crashed, _lastCrashError!);
      _scheduleRestart();
    }
  }

  void _scheduleRestart() {
    if (_stopping) return;
    final delay = Duration(seconds: _restartDelaySec);
    _restartDelaySec = min(_restartDelaySec * 2, 30); // backoff 1s → 30s
    debugPrint('SidecarManager: restarting in ${delay.inSeconds}s');
    Timer(delay, () {
      if (_stopping) return;
      _emit(SidecarStatus.starting, 'restarting');
      _spawnAndMonitor();
    });
  }

  void _startHealthLoop() {
    _healthTimer?.cancel();
    _healthTimer = Timer.periodic(const Duration(seconds: 2), (_) async {
      if (_stopping || _process == null) return;
      final healthy = await _isHealthy();
      if (!healthy && _process != null) {
        // Core is unresponsive — kill it; the exit handler will restart it.
        debugPrint('SidecarManager: health check failed, killing core');
        _restartDelaySec = 1;
        _process?.kill(ProcessSignal.sigkill);
        _process = null;
      }
    });
  }

  /// Health probe: prefers the token-free `/healthz` on the proxy port (the
  /// core daemon's liveness endpoint), falling back to the authenticated
  /// `GET /api/state` on the admin port.
  Future<bool> _isHealthy() async {
    final token = _token;
    // 1. /healthz on the proxy port (no auth).
    try {
      final client = HttpClient()..connectionTimeout = const Duration(seconds: 2);
      try {
        final req = await client.getUrl(Uri.parse('${_ports.proxyBase}/healthz'));
        final res = await req.close().timeout(const Duration(seconds: 2));
        if (res.statusCode == 200) {
          res.drain<void>();
          return true;
        }
        res.drain<void>();
      } finally {
        client.close(force: true);
      }
    } catch (_) {
      // fall through to admin API probe
    }
    // 2. GET /api/state with the session token.
    if (token == null) return false;
    try {
      final client = HttpClient()..connectionTimeout = const Duration(seconds: 2);
      try {
        final req = await client.getUrl(Uri.parse('${_ports.adminBase}/api/state'));
        req.headers.set(HttpHeaders.authorizationHeader, 'Bearer $token');
        final res = await req.close().timeout(const Duration(seconds: 2));
        await res.drain<void>();
        return res.statusCode == 200;
      } finally {
        client.close(force: true);
      }
    } catch (_) {
      return false;
    }
  }

  /// Reads initial ports from the local config file (created by the core on
  /// first run). Falls back to defaults when absent.
  Ports _readPortsFromConfig(String dir) {
    try {
      final f = File('$dir/config.json');
      if (f.existsSync()) {
        final data = jsonDecode(f.readAsStringSync()) as Map<String, dynamic>;
        final settings = data['settings'] as Map<String, dynamic>? ?? {};
        return Ports(
          proxyPort: settings['proxyPort'] as int? ?? 4880,
          adminPort: settings['adminPort'] as int? ?? 4881,
        );
      }
    } catch (e) {
      debugPrint('SidecarManager: reading config ports failed: $e');
    }
    return const Ports();
  }

  void _emit(SidecarStatus status, [String message = '']) {
    final e = SidecarEvent(status, message);
    if (!_eventController.isClosed) _eventController.add(e);
    onEvent?.call(e);
  }

  /// Graceful stop: SIGTERM, escalate to SIGKILL after 5s. Called on app quit.
  Future<void> stop() async {
    _stopping = true;
    _healthTimer?.cancel();
    final p = _process;
    _process = null;
    if (p == null) return;
    debugPrint('SidecarManager: stopping core pid=${p.pid}');
    try {
      p.kill(ProcessSignal.sigterm);
    } catch (_) {
      p.kill();
    }
    try {
      await p.exitCode.timeout(const Duration(seconds: 5));
    } on TimeoutException {
      debugPrint('SidecarManager: core did not exit in 5s, killing');
      try {
        p.kill(ProcessSignal.sigkill);
      } catch (_) {
        p.kill();
      }
    }
    _emit(SidecarStatus.stopped);
  }

  /// Closes the event stream (call once at app teardown).
  Future<void> close() async {
    await _eventController.close();
  }
}
