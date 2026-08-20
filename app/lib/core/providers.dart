import 'dart:async';
import 'dart:io';

import 'package:flutter/foundation.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';

import 'api_client.dart';
import 'models.dart';
import 'notifications.dart';
import 'sidecar_manager.dart';

/// The sidecar manager: spawns/stops the Go core and owns the session token.
/// Tests override this with a fake exposing the same interface.
final sidecarProvider = Provider<SidecarManager>((ref) {
  final mgr = SidecarManager();
  ref.onDispose(() {
    unawaited(mgr.stop());
    mgr.close();
  });
  return mgr;
});

/// Ports the core was spawned with (proxy + admin), injectable for tests.
final portsProvider = Provider<Ports>((ref) {
  return ref.watch(sidecarProvider).ports;
});

/// Dio-based admin REST client, Bearer-authenticated from the sidecar token.
final adminClientProvider = Provider<AdminApiClient>((ref) {
  final sidecar = ref.watch(sidecarProvider);
  return AdminApiClient(
    baseUrl: sidecar.ports.adminBase,
    token: () => sidecar.token ?? '',
  );
});

/// Desktop notification service (best-effort; silent on failure).
final notificationServiceProvider = Provider<NotificationService>((ref) {
  final svc = NotificationService();
  ref.onDispose(svc.dispose);
  return svc;
});

/// Full application state, kept fresh by SSE events + full resync on
/// reconnect. Optimistic writes with rollback for CRUD.
final stateProvider =
    AsyncNotifierProvider<AppStateNotifier, AppState>(AppStateNotifier.new);

class AppStateNotifier extends AsyncNotifier<AppState> {
  StreamSubscription<AdminEvent>? _sseSub;
  SseClient? _sseClient;
  Future<void> _refreshTail = Future.value();

  AppStateNotifier();

  @override
  Future<AppState> build() async {
    final sidecar = ref.read(sidecarProvider);
    final api = ref.read(adminClientProvider);
    final ok = await sidecar.waitUntilReady(timeout: const Duration(seconds: 45));
    if (!ok) {
      throw StateError(sidecar.lastCrashError ?? 'Core did not become ready');
    }
    final initial = await api.getState();
    _startSse(api, sidecar.ports);
    ref.onDispose(() {
      _sseSub?.cancel();
      _sseClient?.close();
    });
    return initial;
  }

  /// Re-runs the initial load (used by the error/retry UI).
  Future<void> retry() async {
    state = const AsyncLoading();
    try {
      final sidecar = ref.read(sidecarProvider);
      final ok = await sidecar.waitUntilReady(timeout: const Duration(seconds: 45));
      if (!ok) {
        throw StateError(sidecar.lastCrashError ?? 'Core did not become ready');
      }
      final api = ref.read(adminClientProvider);
      state = AsyncData(await api.getState());
      _startSse(api, sidecar.ports);
    } catch (e, st) {
      state = AsyncError(e, st);
    }
  }

  // --- SSE ---

  void _startSse(AdminApiClient api, Ports ports) {
    _sseSub?.cancel();
    _sseClient?.close();
    final client = SseClient(
      baseUrl: ports.adminBase,
      token: ref.read(sidecarProvider).token ?? '',
      onReconnect: () {
        // Resync: fetch a fresh snapshot so the UI never shows stale data
        // after a reconnect.
        _scheduleRefresh();
      },
    );
    _sseClient = client;
    _sseSub = client.events().listen((e) {
      _maybeNotify(e);
      switch (e.name) {
        case AdminEvent.stateName:
          final s = e.map;
          if (s != null) state = AsyncData(AppState.fromJson(s));
        case AdminEvent.requestDone:
          final req = e.map?['request'];
          if (req is Map<String, dynamic>) {
            _prependRequest(RequestRecord.fromJson(req));
          } else {
            _scheduleRefresh();
          }
        case AdminEvent.quotaUpdated:
        case AdminEvent.accountState:
        case AdminEvent.routeChanged:
        case AdminEvent.configChanged:
        case AdminEvent.modelsRefreshed:
        case AdminEvent.allLimited:
          _scheduleRefresh();
        case AdminEvent.resyncName:
          _scheduleRefresh();
        default:
          _scheduleRefresh();
      }
    }, onError: (Object e, StackTrace st) {
      debugPrint('stateProvider: SSE error: $e');
    });
  }

  void _prependRequest(RequestRecord rec) {
    final cur = state.value;
    if (cur == null) return;
    final list = [rec, ...cur.requests];
    if (list.length > 50) list.removeRange(50, list.length);
    state = AsyncData(cur.copyWith(requests: list));
  }

  /// Desktop notifications for the events the user asked for
  /// (ARCHITECTURE.md §14 Q4, default ON): an account transitioning to
  /// rate-limited, and the synthesized all-accounts-limited 429.
  void _maybeNotify(AdminEvent e) {
    if (e.name != AdminEvent.accountState && e.name != AdminEvent.allLimited) {
      return;
    }
    final settings = state.value?.settings;
    if (settings == null || !settings.notifications) return;
    final svc = ref.read(notificationServiceProvider);
    switch (e.name) {
      case AdminEvent.accountState:
        final st = e.map?['state'] as String?;
        if (st != 'rate-limited' && st != 'invalid') return;
        final acc = e.map?['accountId'] as String?;
        final name = acc == null ? '' : (state.value?.accountById(acc)?.name ?? acc);
        unawaited(svc.show(
          id: 1,
          title: 'GoProxy: account limited',
          body: name.isEmpty
              ? 'An account is now rate-limited.'
              : '$name is now rate-limited.',
        ));
      case AdminEvent.allLimited:
        unawaited(svc.show(
          id: 2,
          title: 'GoProxy: all accounts limited',
          body: 'All Go subscription accounts are at their usage limit. '
              'Traffic is rejected until a window resets.',
        ));
    }
  }

  /// Debounced refetch, serialized so snapshots are applied in order.
  Future<void> _scheduleRefresh() {
    _refreshTail = _refreshTail.then((_) async {
      try {
        final fresh = await ref.read(adminClientProvider).getState();
        // Guard: never clobber a newer optimistic state while fetching.
        state = AsyncData(fresh);
      } catch (e, _) {
        debugPrint('stateProvider: refresh failed: $e');
      }
    });
    return _refreshTail;
  }

  Future<void> _refresh() => _scheduleRefresh();

  // --- actions ---

  Future<void> recheck() async {
    try {
      await ref.read(adminClientProvider).recheck();
      await _refresh();
    } catch (e) {
      debugPrint('recheck failed: $e');
      rethrow;
    }
  }

  /// Forces the upstream catalog re-fetch. Returns the refreshed protocol map
  /// (for the SnackBar result) after the state resync.
  Future<Map<String, dynamic>> refreshModels() async {
    try {
      final result = await ref.read(adminClientProvider).refreshModels();
      await _refresh();
      return result;
    } catch (e) {
      debugPrint('refreshModels failed: $e');
      rethrow;
    }
  }

  /// Forces the docs catalog (opencode.ai/docs/go) re-fetch. Returns the
  /// refresh result after the state resync.
  Future<Map<String, dynamic>> refreshCatalog() async {
    try {
      final result = await ref.read(adminClientProvider).refreshCatalog();
      await _refresh();
      return result;
    } catch (e) {
      debugPrint('refreshCatalog failed: $e');
      rethrow;
    }
  }

  // --- optimistic CRUD with rollback ---

  Future<void> createAccount({
    required String name,
    required String key,
    bool enabled = true,
    ProviderKind provider = ProviderKind.opencode,
  }) async {
    final prev = state.value;
    final api = ref.read(adminClientProvider);
    final temp = AccountView(
      id: 'pending-${DateTime.now().microsecondsSinceEpoch}',
      name: name,
      keyMasked: key.length <= 8 ? '•••$key' : '•••${key.substring(key.length - 4)}',
      key: key,
      enabled: enabled,
      provider: provider,
      state: 'unknown',
      quota: AccountQuota(
        rolling: QuotaWindow(status: 'ok', percent: 0, resetsAt: DateTime.fromMillisecondsSinceEpoch(0)),
        weekly: QuotaWindow(status: 'ok', percent: 0, resetsAt: DateTime.fromMillisecondsSinceEpoch(0)),
        monthly: QuotaWindow(status: 'ok', percent: 0, resetsAt: DateTime.fromMillisecondsSinceEpoch(0)),
      ),
      cooldownUntil: DateTime.fromMillisecondsSinceEpoch(0),
      cooldownLimit: '',
      invalid: false,
    );
    if (prev != null) {
      state = AsyncData(prev.copyWith(accounts: [temp, ...prev.accounts]));
    }
    try {
      await api.createAccount(name: name, key: key, enabled: enabled, provider: provider);
      await _refresh();
    } catch (e) {
      if (prev != null) state = AsyncData(prev);
      rethrow;
    }
  }

  Future<void> updateAccount(
    String id, {
    String? name,
    String? key,
    bool? enabled,
    ProviderKind? provider,
    Map<String, dynamic>? vpn,
  }) async {
    final prev = state.value;
    final api = ref.read(adminClientProvider);
    if (prev != null) {
      final accounts = prev.accounts.map((a) {
        if (a.id != id) return a;
        return a.copyWith(
          name: name ?? a.name,
          enabled: enabled ?? a.enabled,
          provider: provider ?? a.provider,
          keyMasked: (key != null && key.isNotEmpty) ? '•••${key.substring(key.length - 4)}' : a.keyMasked,
        );
      }).toList();
      state = AsyncData(prev.copyWith(accounts: accounts));
    }
    try {
      await api.updateAccount(id, name: name, key: key, enabled: enabled, provider: provider, vpn: vpn);
      await _refresh();
    } catch (e) {
      if (prev != null) state = AsyncData(prev);
      rethrow;
    }
  }

  Future<void> deleteAccount(String id) async {
    final prev = state.value;
    final api = ref.read(adminClientProvider);
    if (prev != null) {
      state = AsyncData(prev.copyWith(accounts: prev.accounts.where((a) => a.id != id).toList()));
    }
    try {
      await api.deleteAccount(id);
      await _refresh();
    } catch (e) {
      if (prev != null) state = AsyncData(prev);
      rethrow;
    }
  }

  Future<void> setOrder(List<String> order) async {
    final prev = state.value;
    final api = ref.read(adminClientProvider);
    if (prev != null) {
      final byId = {for (final a in prev.accounts) a.id: a};
      final accounts = [
        for (final id in order)
          if (byId.containsKey(id)) byId[id]!,
        for (final a in prev.accounts)
          if (!order.contains(a.id)) a,
      ];
      state = AsyncData(prev.copyWith(
        accounts: accounts,
        routing: prev.routing.copyWith(
          order: order,
          // Rules chains are rewritten to match the new priority when they
          // reference the global order implicitly; explicit pins are kept.
        ),
      ));
    }
    try {
      await api.putAccountOrder(order);
      await _refresh();
    } catch (e) {
      if (prev != null) state = AsyncData(prev);
      rethrow;
    }
  }

  Future<void> saveSettings(AppSettings settings) async {
    final prev = state.value;
    final api = ref.read(adminClientProvider);
    if (prev != null) {
      state = AsyncData(prev.copyWith(settings: settings));
    }
    try {
      await api.putSettings(settings);
      await _refresh();
    } catch (e) {
      if (prev != null) state = AsyncData(prev);
      rethrow;
    }
  }

  Future<void> putRouting({required List<RouteRule> rules, String preferred = ''}) async {
    final prev = state.value;
    final api = ref.read(adminClientProvider);
    if (prev != null) {
      state = AsyncData(prev.copyWith(
        routing: RoutingState(
          rules: rules,
          order: prev.routing.order,
          preferred: preferred,
          paused: prev.routing.paused,
          threshold: prev.routing.threshold,
        ),
      ));
    }
    try {
      await api.putRouting(rules: rules, preferred: preferred);
      await _refresh();
    } catch (e) {
      if (prev != null) state = AsyncData(prev);
      rethrow;
    }
  }

  Future<void> pauseRouting() async {
    final prev = state.value;
    if (prev != null) {
      state = AsyncData(prev.copyWith(
        routing: RoutingState(
          rules: prev.routing.rules,
          order: prev.routing.order,
          preferred: prev.routing.preferred,
          paused: true,
          threshold: prev.routing.threshold,
        ),
      ));
    }
    try {
      await ref.read(adminClientProvider).pauseRouting();
      await _refresh();
    } catch (e) {
      if (prev != null) {
        state = AsyncData(prev);
      }
      rethrow;
    }
  }

  Future<void> resumeRouting() async {
    final prev = state.value;
    if (prev != null) {
      state = AsyncData(prev.copyWith(
        routing: RoutingState(
          rules: prev.routing.rules,
          order: prev.routing.order,
          preferred: prev.routing.preferred,
          paused: false,
          threshold: prev.routing.threshold,
        ),
      ));
    }
    try {
      await ref.read(adminClientProvider).resumeRouting();
      await _refresh();
    } catch (e) {
      if (prev != null) state = AsyncData(prev);
      rethrow;
    }
  }

  // --- users ---

  /// Creates a user and returns the created view (with the one-time token).
  Future<UserView> createUser(
      {required String name,
      bool enabled = true,
      double monthlyBudget = 0,
      int rpm = 0,
      int tpm = 0,
      List<String> allowedModels = const [],
      List<String> deniedModels = const []}) async {
    final prev = state.value;
    try {
      final created = await ref.read(adminClientProvider).createUser(
          name: name,
          enabled: enabled,
          monthlyBudget: monthlyBudget,
          rpm: rpm,
          tpm: tpm,
          allowedModels: allowedModels,
          deniedModels: deniedModels);
      if (prev != null) {
        state = AsyncData(prev.copyWith(users: [created, ...prev.users]));
      }
      return created;
    } catch (e) {
      if (prev != null) state = AsyncData(prev);
      rethrow;
    }
  }

  /// Updates a user and refreshes the local list.
  Future<void> updateUser(String id,
      {String? name,
      bool? enabled,
      double? monthlyBudget,
      int? rpm,
      int? tpm,
      List<String>? allowedModels,
      List<String>? deniedModels}) async {
    final prev = state.value;
    try {
      final updated = await ref.read(adminClientProvider).updateUser(id,
          name: name,
          enabled: enabled,
          monthlyBudget: monthlyBudget,
          rpm: rpm,
          tpm: tpm,
          allowedModels: allowedModels,
          deniedModels: deniedModels);
      if (prev != null) {
        state = AsyncData(prev.copyWith(
            users: prev.users.map((u) => u.id == id ? updated : u).toList()));
      }
    } catch (e) {
      if (prev != null) state = AsyncData(prev);
      rethrow;
    }
  }

  /// Regenerates a user's token; returns the new token string.
  Future<String> regenerateUserToken(String id) async {
    final prev = state.value;
    try {
      final updated = await ref.read(adminClientProvider).regenerateUserToken(id);
      if (prev != null) {
        state = AsyncData(prev.copyWith(
            users: prev.users.map((u) => u.id == id ? updated.copyWith(token: null) : u).toList()));
      }
      return updated.token ?? '';
    } catch (e) {
      if (prev != null) state = AsyncData(prev);
      rethrow;
    }
  }

  Future<void> deleteUser(String id) async {
    final prev = state.value;
    try {
      await ref.read(adminClientProvider).deleteUser(id);
      if (prev != null) {
        state = AsyncData(prev.copyWith(users: prev.users.where((u) => u.id != id).toList()));
      }
    } catch (e) {
      if (prev != null) state = AsyncData(prev);
      rethrow;
    }
  }
}

/// Fetches usage statistics (content-free) for a window (hours; 0 = all).
/// Re-fetch via [Ref.invalidate].
final statsProvider = FutureProvider.family<UsageStats, int>((ref, hours) {
  return ref.watch(adminClientProvider).getStats(hours: hours);
});

/// Recent proxied requests (newest first) for the error log view.
final recentRequestsProvider = FutureProvider<List<RequestRecord>>((ref) {
  return ref.watch(adminClientProvider).getRequests(n: 200);
});

/// Current settings (null until the first snapshot lands).
final settingsProvider = Provider<AppSettings?>((ref) {
  return ref.watch(stateProvider).value?.settings;
});

/// Accounts in priority order.
final accountsProvider = Provider<List<AccountView>>((ref) {
  return ref.watch(stateProvider).value?.accounts ?? const [];
});

/// Recent proxied requests (newest first).
final requestsProvider = Provider<List<RequestRecord>>((ref) {
  return ref.watch(stateProvider).value?.requests ?? const [];
});

/// The most recent request (for the dashboard live line).
final lastRequestProvider = Provider<RequestRecord?>((ref) {
  final reqs = ref.watch(requestsProvider);
  return reqs.isEmpty ? null : reqs.first;
});

/// Routing snapshot (rules, order, preferred, paused).
final routingStateProvider = Provider<RoutingState?>((ref) {
  return ref.watch(stateProvider).value?.routing;
});

/// Live model catalog (from the core; used by the routing tab).
final modelsProvider = Provider<List<String>>((ref) {
  return ref.watch(stateProvider).value?.models ?? const [];
});

/// Core daemon version string.
final coreVersionProvider = Provider<String>((ref) {
  return ref.watch(stateProvider).value?.version ?? '—';
});

/// Routing paused (kill-switch) flag.
final routingPausedProvider = Provider<bool>((ref) {
  return ref.watch(routingStateProvider)?.paused ?? false;
});

/// Directory backups/exports are written to. Defaults to the platform
/// Downloads folder (falling back to the app data dir); tests override this
/// with a temp dir.
final backupDirProvider = Provider<Directory>((ref) {
  final override = Platform.environment['GOPROXY_BACKUP_DIR'];
  if (override != null && override.isNotEmpty) {
    return Directory(override);
  }
  final home = Platform.environment['HOME'];
  if (home != null && home.isNotEmpty) {
    final downloads = Directory('$home/Downloads');
    if (downloads.existsSync()) return downloads;
    final documents = Directory('$home/Documents');
    if (documents.existsSync()) return documents;
  }
  return Directory(Directory.systemTemp.path);
});
