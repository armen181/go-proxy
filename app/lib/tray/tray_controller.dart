import 'dart:async';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:tray_manager/tray_manager.dart';
import 'package:window_manager/window_manager.dart';

import '../core/models.dart';
import '../core/providers.dart';
import 'clock_icon.dart';

/// System-tray integration: the clock-glyph icon with state tinting
/// (green = ≥1 healthy, amber = all healthy but near threshold, red = all
/// rate-limited), a native right-click menu, and left-click popup-window
/// toggling.
///
/// Linux needs `libayatana-appindicator` at runtime; when it is missing (or on
/// any other tray failure) [available] is false and the app must degrade to a
/// plain window — tray code still compiles and works on machines that have it.
class TrayController extends WindowListener with TrayListener {
  TrayController({
    required ProviderContainer container,
    required this.onQuit,
  }) : _container = container; // ignore: prefer_initializing_formals

  final ProviderContainer _container;
  final Future<void> Function() onQuit;

  bool _available = false;
  bool _popupMode = false;
  ProviderSubscription<AsyncValue<AppState>>? _stateSub;
  Timer? _hideTimer;
  bool _quitting = false;

  /// Whether the tray initialized successfully (false on Linux without
  /// libayatana-appindicator, etc.).
  bool get available => _available;

  /// Whether the window runs in popup mode (frameless, always-on-top,
  /// hide-on-focus-loss). Only when the tray is available.
  bool get popupMode => _popupMode;

  /// Initialize the tray icon + menu and the popup-window behavior.
  /// Never throws: on failure the app continues with a plain window.
  Future<void> init({bool visibleInitially = true}) async {
    // Escape hatch for headless/CI verification (and machines without a
    // working tray): run as a plain window, no tray, no popup behavior.
    if (Platform.environment['GOPROXY_NO_TRAY'] == '1') {
      _available = false;
      debugPrint('TrayController: GOPROXY_NO_TRAY=1 — running as plain window');
    } else {
      try {
        await trayManager.setIcon(await ClockIcon.generate(Colors.green));
        trayManager.addListener(this);
        windowManager.addListener(this);
        _buildMenu();
        _available = true;
      } catch (e) {
        _available = false;
        debugPrint('TrayController: tray unavailable, degrading to plain window: $e');
      }
    }

    // Frameless popup windows rely on client-side positioning + drag moves,
    // which Wayland/XWayland compositors largely ignore. Keep the frameless
    // popup only on platforms that support it (macOS/Windows); on Linux use a
    // normal titled window so the native title bar always allows moving it.
    _popupMode = _available && !Platform.isLinux;

    if (_popupMode) {
      // Frameless, always-on-top popup that hides on focus loss.
      try {
        await windowManager.setAsFrameless();
        await windowManager.setAlwaysOnTop(true);
        await windowManager.setPreventClose(true);
        await windowManager.setResizable(true);
        await windowManager.setMinimumSize(const Size(700, 480));
        await windowManager.setTitle('GoProxy');
        if (!visibleInitially) {
          await windowManager.hide();
        }
      } catch (e) {
        debugPrint('TrayController: popup window config failed: $e');
        _popupMode = false;
      }
    } else {
      // Plain window (Linux with tray, or no tray): default title bar so the
      // window is always movable. The close button hides the window instead of
      // quitting (tray-app behavior) — reopening via the tray/dock icon.
      try {
        await windowManager.setTitle('GoProxy');
        await windowManager.setMinimumSize(const Size(700, 480));
        await windowManager.setPreventClose(true);
        if (!visibleInitially) {
          await windowManager.hide();
        }
      } catch (e) {
        debugPrint('TrayController: window config failed: $e');
      }
    }

    // React to state changes: tint the icon + rebuild menu + tooltip.
    _stateSub = _container.listen<AsyncValue<AppState>>(stateProvider, (_, next) {
      final s = next.value;
      if (s != null) _onState(s);
    });
  }

  // --- state → tray ---

  void _onState(AppState state) {
    if (!_available) return;
    final tint = _tintFor(state);
    unawaited(_updateIcon(tint));
    unawaited(_updateTooltip(state));
    _buildMenu();
  }

  /// State tinting: green = ≥1 healthy; amber = all healthy but ≥ threshold;
  /// red = all rate-limited.
  Color _tintFor(AppState state) {
    final accounts = state.accounts.where((a) => a.enabled && !a.invalid).toList();
    if (accounts.isEmpty) return Colors.red;
    final rateLimited = accounts.where((a) => a.rateLimited).length;
    if (rateLimited == accounts.length) return Colors.red;
    final healthy = accounts.where((a) => !a.rateLimited).toList();
    if (healthy.isEmpty) return Colors.red;
    final allNear = healthy.every((a) {
      final m = [a.quota.rolling, a.quota.weekly, a.quota.monthly]
          .map((w) => w.percent)
          .fold(0.0, (p, c) => c > p ? c : p);
      return m >= state.settings.switchThreshold * 100;
    });
    return allNear ? Colors.amber : Colors.green;
  }

  Future<void> _updateIcon(Color color) async {
    try {
      final path = await ClockIcon.generate(color);
      await trayManager.setIcon(path);
    } catch (e) {
      debugPrint('TrayController: setIcon failed: $e');
    }
  }

  Future<void> _updateTooltip(AppState state) async {
    final healthy = state.accounts.where((a) => !a.rateLimited && a.enabled).length;
    final total = state.accounts.length;
    final next = state.accounts
        .expand((a) => [a.quota.rolling, a.quota.weekly, a.quota.monthly])
        .where((w) => w.resetsAt.millisecondsSinceEpoch > 0)
        .map((w) => w.resetsAt)
        .fold<DateTime?>(null, (earliest, t) {
      if (earliest == null || t.isBefore(earliest)) return t;
      return earliest;
    });
    var tip = 'GoProxy — $healthy/$total accounts healthy';
    if (next != null) {
      final diff = next.difference(DateTime.now());
      if (diff.inHours > 0) tip += ' · next reset in ${diff.inHours}h ${diff.inMinutes % 60}m';
    }
    try {
      await trayManager.setToolTip(tip);
    } catch (e) {
      debugPrint('TrayController: setToolTip failed: $e');
    }
  }

  // --- menu ---

  void _buildMenu() {
    if (!_available) return;
    final state = _container.read(stateProvider).value;
    final accounts = state?.accounts ?? const <AccountView>[];
    final preferred = state?.routing.preferred ?? '';
    final paused = state?.routing.paused ?? false;

    final accountItems = <MenuItem>[
      if (accounts.isEmpty) MenuItem(label: 'No accounts'),
      for (final a in accounts)
        MenuItem.checkbox(
          key: 'acct-${a.id}',
          label: a.name,
          checked: preferred == a.id,
          disabled: !a.enabled,
          onClick: (_) => _makePreferred(a.id),
        ),
    ];

    final menu = Menu(items: [
      MenuItem(key: 'show', label: 'Show dashboard', onClick: _onShowDashboard),
      MenuItem.separator(),
      MenuItem.submenu(
        key: 'active',
        label: 'Active account',
        submenu: Menu(items: accountItems),
      ),
      MenuItem(key: 'recheck', label: 'Re-check quotas', onClick: _onRecheck),
      MenuItem.checkbox(
        key: 'pause',
        label: 'Pause routing',
        checked: paused,
        onClick: _onTogglePause,
      ),
      MenuItem.separator(),
      MenuItem(key: 'quit', label: 'Quit', onClick: _onQuit),
    ]);
    unawaited(trayManager.setContextMenu(menu));
  }

  void _onShowDashboard(MenuItem item) => togglePopup();

  void _onRecheck(MenuItem item) {
    unawaited(_container.read(stateProvider.notifier).recheck().catchError((Object e) {
      debugPrint('TrayController: recheck failed: $e');
    }));
  }

  void _onTogglePause(MenuItem item) {
    final paused = _container.read(routingPausedProvider);
    final notifier = _container.read(stateProvider.notifier);
    unawaited((paused ? notifier.resumeRouting() : notifier.pauseRouting()).catchError((Object e) {
      debugPrint('TrayController: pause toggle failed: $e');
    }));
  }

  void _onQuit(MenuItem item) {
    _quitting = true;
    unawaited(onQuit());
  }

  Future<void> _makePreferred(String id) async {
    final state = _container.read(stateProvider).value;
    if (state == null) return;
    try {
      await _container
          .read(stateProvider.notifier)
          .putRouting(rules: state.routing.rules, preferred: id);
    } catch (e) {
      debugPrint('TrayController: make preferred failed: $e');
    }
  }

  // --- popup window ---

  /// Toggles the popup window, anchoring it near the tray corner.
  Future<void> togglePopup() async {
    if (!_popupMode) {
      // Plain window: just bring to front.
      try {
        await windowManager.show();
        await windowManager.focus();
      } catch (_) {}
      return;
    }
    final visible = await windowManager.isVisible();
    if (visible) {
      await _hidePopup();
    } else {
      await _showPopup();
    }
  }

  Future<void> _showPopup() async {
    try {
      await windowManager.setAlwaysOnTop(true);
      final size = await windowManager.getSize();
      final pos = _trayCornerPosition(size);
      await windowManager.setPosition(pos);
      await windowManager.show();
      await windowManager.focus();
    } catch (e) {
      debugPrint('TrayController: show popup failed: $e');
    }
  }

  Future<void> _hidePopup() async {
    try {
      await windowManager.hide();
    } catch (e) {
      debugPrint('TrayController: hide popup failed: $e');
    }
  }

  /// Anchors the popup near the tray corner. Linux/Windows trays sit at the
  /// bottom-right (a panel with a clock); macOS menu bar is top-right. Falls
  /// back to a sane default and always clamps inside the work area.
  Offset _trayCornerPosition(Size windowSize) {
    final views = WidgetsBinding.instance.platformDispatcher.views;
    if (views.isEmpty) return const Offset(100, 100);
    final view = views.first;
    final physical = view.physicalSize;
    final ratio = view.devicePixelRatio;
    final screenW = physical.width / ratio;
    final screenH = physical.height / ratio;
    const margin = 24.0;
    final isMac = Platform.isMacOS;
    final dy = isMac ? margin : (screenH - windowSize.height - margin);
    var dx = screenW - windowSize.width - margin;
    if (dx < margin) dx = margin;
    final y = dy < margin ? margin : dy;
    return Offset(dx, y);
  }

  // --- WindowListener ---

  @override
  void onWindowClose() {
    // The close button hides the window in every mode (tray-app behavior);
    // the app keeps running so the tray/dock icon can reopen it. Quitting
    // happens only via the explicit Quit action.
    unawaited(_hidePopup());
  }

  @override
  void onWindowBlur() {
    if (!_popupMode || _quitting) return;
    // Small delay so transient focus flicker doesn't hide the window.
    _hideTimer?.cancel();
    _hideTimer = Timer(const Duration(milliseconds: 250), () {
      unawaited(_hidePopup());
    });
  }

  @override
  void onWindowFocus() {
    _hideTimer?.cancel();
  }

  // --- TrayListener ---

  @override
  void onTrayIconMouseDown() {
    // Left-click → toggle popup (Linux appindicator may route left-click to
    // the menu instead; that's platform-specific and acceptable).
    unawaited(togglePopup());
  }

  @override
  void onTrayIconRightMouseDown() {
    // Native menu appears automatically (context menu).
  }

  @override
  void onTrayMenuItemClick(MenuItem menuItem) {}

  // --- teardown ---

  Future<void> dispose() async {
    _hideTimer?.cancel();
    _stateSub?.close();
    if (_available) {
      trayManager.removeListener(this);
      windowManager.removeListener(this);
      try {
        await trayManager.destroy();
      } catch (_) {}
    }
  }
}
