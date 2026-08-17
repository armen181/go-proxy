import 'package:flutter/foundation.dart';
import 'package:flutter_local_notifications/flutter_local_notifications.dart';

/// Desktop notifications via flutter_local_notifications (pure-Dart DBus on
/// Linux — no native toolchain needed). Every call is wrapped so failures
/// (no DBus / notification daemon) are silent: notifications are best-effort.
class NotificationService {
  NotificationService();

  final FlutterLocalNotificationsPlugin _plugin =
      FlutterLocalNotificationsPlugin();
  bool _initialized = false;

  /// Initializes the plugin. Never throws — on failure notifications are
  /// simply unavailable for the rest of the session.
  Future<void> init() async {
    if (_initialized) return;
    try {
      const settings = InitializationSettings(
        linux: LinuxInitializationSettings(defaultActionName: 'Open'),
      );
      await _plugin.initialize(settings: settings);
      _initialized = true;
    } catch (e) {
      _initialized = false;
      debugPrint('NotificationService: init failed (notifications off): $e');
    }
  }

  /// Shows a notification if the platform backend is available. Failures are
  /// swallowed silently.
  Future<void> show({
    required String title,
    required String body,
    int id = 0,
  }) async {
    if (!_initialized) return;
    try {
      const details = NotificationDetails(
        linux: LinuxNotificationDetails(
          urgency: LinuxNotificationUrgency.normal,
        ),
      );
      await _plugin.show(
        id: id,
        title: title,
        body: body,
        notificationDetails: details,
      );
    } catch (e) {
      debugPrint('NotificationService: show failed (ignored): $e');
    }
  }

  /// No-op teardown (the plugin has no dispose); kept for provider symmetry.
  Future<void> dispose() async {}
}
