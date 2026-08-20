import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:dio/dio.dart';
import 'package:flutter/foundation.dart';

import 'models.dart';

/// Raised for non-2xx admin API responses with the server-provided message.
class ApiException implements Exception {
  ApiException(this.statusCode, this.message);

  final int statusCode;
  final String message;

  @override
  String toString() => 'ApiException($statusCode): $message';
}

/// Dio-based REST client for the core admin API (base
/// `http://127.0.0.1:<adminPort>`), Bearer-token authenticated.
class AdminApiClient {
  AdminApiClient({
    required String baseUrl,
    required String Function() token,
    Dio? dio,
  })  : _token = token, // ignore: prefer_initializing_formals
        _dio = dio ??
            Dio(BaseOptions(
              baseUrl: baseUrl,
              connectTimeout: const Duration(seconds: 5),
              receiveTimeout: const Duration(seconds: 15),
            )) {
    _dio.interceptors.add(InterceptorsWrapper(
      onRequest: (options, handler) {
        options.headers['Authorization'] = 'Bearer ${_token()}';
        handler.next(options);
      },
    ));
  }

  final String Function() _token;
  final Dio _dio;

  /// Throws [ApiException] for non-2xx; returns decoded JSON otherwise.
  Future<dynamic> _request(Future<Response> Function() run) async {
    try {
      final res = await run();
      return res.data;
    } on DioException catch (e) {
      final status = e.response?.statusCode ?? 0;
      String message = e.message ?? 'network error';
      final body = e.response?.data;
      if (body is Map) {
        final err = body['error'];
        if (err is Map && err['message'] != null) {
          message = err['message'].toString();
        } else if (err is String && err.isNotEmpty) {
          message = err;
        }
      }
      throw ApiException(status, message);
    }
  }

  // --- state ---

  /// Full snapshot: accounts(±keys), quotas, routing, settings, requests.
  Future<AppState> getState({bool showKeys = false}) async {
    final data = await _request(
      () => _dio.get('/api/state', queryParameters: {'showKeys': showKeys ? '1' : null}),
    );
    return AppState.fromJson(data as Map<String, dynamic>);
  }

  // --- accounts ---

  Future<List<AccountView>> listAccounts({bool showKeys = false}) async {
    final data = await _request(
      () => _dio.get('/api/accounts', queryParameters: {'showKeys': showKeys ? '1' : null}),
    );
    return (data as List)
        .map((e) => AccountView.fromJson(e as Map<String, dynamic>))
        .toList();
  }

  /// Creates an account; the core validates the key via the provider's
  /// upstream usage probe before persisting. Returns the created account view.
  Future<AccountView> createAccount({
    required String name,
    required String key,
    bool enabled = true,
    ProviderKind provider = ProviderKind.opencode,
  }) async {
    final data = await _request(() => _dio.post('/api/accounts', data: {
          'name': name,
          'key': key,
          'enabled': enabled,
          'provider': provider.wire,
        }));
    return AccountView.fromJson(data as Map<String, dynamic>);
  }

  /// Patches an account. A non-null [key] is validated upstream first.
  /// [vpn] is the per-account VPN config (enabled/ovpn/authUser/authPass).
  Future<AccountView> updateAccount(
    String id, {
    String? name,
    String? key,
    bool? enabled,
    ProviderKind? provider,
    Map<String, dynamic>? vpn,
  }) async {
    final data = await _request(() => _dio.put('/api/accounts', data: {
          'id': id,
          'name': ?name,
          if (key != null && key.isNotEmpty) 'key': key,
          'enabled': ?enabled,
          if (provider != null) 'provider': provider.wire,
          'vpn': ?vpn,
        }));
    return AccountView.fromJson(data as Map<String, dynamic>);
  }

  Future<void> deleteAccount(String id) async {
    await _request(() => _dio.delete('/api/accounts/$id'));
  }

  /// Live probe: usage + tiny catalog fetch. Returns the probe usage.
  Future<Map<String, dynamic>> testAccount(String id) async {
    final data = await _request(() => _dio.post('/api/accounts/$id/test'));
    return (data as Map<String, dynamic>?) ?? {};
  }

  /// Pre-save connection test for an arbitrary (not-yet-saved) key.
  ///
  /// The core has no "probe arbitrary key" endpoint, so this mirrors the
  /// core's own create-time validation: for opencode it is `GET /v1/usage`
  /// with the key (the authoritative quota source, ARCHITECTURE.md §2.3); for
  /// commandcode it is `GET /alpha/billing/credits`. Display-only — the key is
  /// never persisted by the app and the core re-validates on save.
  Future<Map<String, dynamic>> testKey(String key, {ProviderKind provider = ProviderKind.opencode}) async {
    final dio = Dio(BaseOptions(
      baseUrl: provider == ProviderKind.commandcode
          ? 'https://api.commandcode.ai'
          : 'https://opencode.ai/zen/go',
      connectTimeout: const Duration(seconds: 10),
      receiveTimeout: const Duration(seconds: 10),
    ));
    try {
      final path = provider == ProviderKind.commandcode
          ? '/alpha/billing/credits'
          : '/v1/usage';
      final res = await dio.get(path,
          options: Options(headers: {'Authorization': 'Bearer $key'}));
      final data = (res.data as Map<String, dynamic>?) ?? {};
      if (provider == ProviderKind.commandcode) {
        // Map the CommandCode credits shape onto the usage view the wizard
        // displays (fiveHour→rolling, weekly, monthly). Monthly percent is
        // spent/(spent+remaining) from the usage summary (best-effort).
        final wl = (data['windowLimits'] as Map<String, dynamic>?) ?? {};
        final fiveHour = (wl['fiveHour'] as Map<String, dynamic>?) ?? {};
        final weekly = (wl['weekly'] as Map<String, dynamic>?) ?? {};
        final credits = (data['credits'] as Map<String, dynamic>?) ?? {};
        double pct(double used, double cap) =>
            cap > 0 ? (used / cap * 100).clamp(0, 100).toDouble() : 0.0;
        final remaining = ((credits['monthlyCredits'] as num?) ?? 0) +
            ((credits['purchasedCredits'] as num?) ?? 0) +
            ((credits['freeCredits'] as num?) ?? 0);

        // Monthly spend from /alpha/usage/summary (best-effort; ignore errors).
        double spent = 0;
        try {
          final sum = await dio.get('/alpha/usage/summary',
              options: Options(headers: {'Authorization': 'Bearer $key'}));
          final s = (sum.data as Map<String, dynamic>?) ?? {};
          spent = (s['totalCost'] as num?)?.toDouble() ?? 0;
        } catch (_) {
          // fall back to credits-only (monthly percent 0 while credits remain)
        }

        var monthlyPct = 0.0;
        var monthlyAllowance = remaining;
        if (remaining <= 0) {
          monthlyPct = 100;
        } else if (spent > 0) {
          final total = spent + remaining;
          if (total > 0) {
            monthlyPct = (spent / total * 100).clamp(0, 100).toDouble();
            monthlyAllowance = total;
          }
        }
        return {
          'ok': true,
          'usage': {
            'rolling': {
              'status': (fiveHour['exceeded'] == true) ? 'rate-limited' : 'ok',
              'percent': pct((fiveHour['used'] as num?)?.toDouble() ?? 0,
                  (fiveHour['cap'] as num?)?.toDouble() ?? 0),
              'resetsAt':
                  DateTime.fromMillisecondsSinceEpoch((fiveHour['resetAt'] as num?)?.toInt() ?? 0)
                      .toIso8601String(),
              'allowance': (fiveHour['cap'] as num?)?.toDouble() ?? 0,
            },
            'weekly': {
              'status': (weekly['exceeded'] == true) ? 'rate-limited' : 'ok',
              'percent': pct((weekly['used'] as num?)?.toDouble() ?? 0,
                  (weekly['cap'] as num?)?.toDouble() ?? 0),
              'resetsAt':
                  DateTime.fromMillisecondsSinceEpoch((weekly['resetAt'] as num?)?.toInt() ?? 0)
                      .toIso8601String(),
              'allowance': (weekly['cap'] as num?)?.toDouble() ?? 0,
            },
            'monthly': {
              'status': remaining <= 0 ? 'rate-limited' : 'ok',
              'percent': monthlyPct,
              'resetsAt': DateTime.fromMillisecondsSinceEpoch(0).toIso8601String(),
              'allowance': monthlyAllowance,
            },
          },
        };
      }
      return {'ok': true, 'usage': data['usage'] ?? data};
    } on DioException catch (e) {
      final status = e.response?.statusCode ?? 0;
      final body = e.response?.data;
      String message = e.message ?? 'probe failed';
      if (body is Map) {
        final err = body['error'];
        if (err is Map && err['message'] != null) {
          message = err['message'].toString();
        } else if (err is String && err.isNotEmpty) {
          message = err;
        }
      }
      throw ApiException(status, message);
    }
  }

  /// Reorder account priority (global order).
  Future<void> putAccountOrder(List<String> order) async {
    await _request(() => _dio.put('/api/accounts/order', data: {'order': order}));
  }

  // --- routing ---

  Future<RoutingState> getRouting() async {
    final data = await _request(() => _dio.get('/api/routing'));
    return RoutingState.fromJson(data as Map<String, dynamic>);
  }

  Future<void> putRouting({
    required List<RouteRule> rules,
    String preferred = '',
  }) async {
    await _request(() => _dio.put('/api/routing', data: {
          'rules': rules.map((r) => r.toJson()).toList(),
          'preferred': preferred,
        }));
  }

  // --- settings ---

  Future<AppSettings> getSettings() async {
    final data = await _request(() => _dio.get('/api/settings'));
    return AppSettings.fromJson(data as Map<String, dynamic>);
  }

  Future<AppSettings> putSettings(AppSettings settings) async {
    final data = await _request(() => _dio.put('/api/settings', data: settings.toJson()));
    return AppSettings.fromJson(data as Map<String, dynamic>);
  }

  // --- requests ---

  Future<List<RequestRecord>> getRequests({int n = 50}) async {
    final data = await _request(() => _dio.get('/api/requests', queryParameters: {'n': n}));
    return ((data as Map<String, dynamic>)['requests'] as List? ?? [])
        .map((e) => RequestRecord.fromJson(e as Map<String, dynamic>))
        .toList();
  }

  /// Fetches the captured request body JSON for a request id (M2). Returns
  /// the raw JSON text (the core serves the request body as-is).
  Future<String> getRequestBody(String id) async {
    final res = await _dio.get('/api/requests/$id/body',
        options: Options(responseType: ResponseType.plain));
    return res.data?.toString() ?? '';
  }

  /// Replays a captured request (M2). Returns the replay summary map:
  /// {ok, id, replayId, status, model, latencyMs, accountId}.
  Future<Map<String, dynamic>> replayRequest(String id) async {
    final data = await _request(() => _dio.post('/api/requests/$id/replay'));
    return (data as Map<String, dynamic>?) ?? const {};
  }

  // --- export / import (backup & restore) ---

  /// Downloads the current config as JSON. [keys] reveals account keys (a
  /// full backup/restore round-trip needs them — the core rejects empty-key
  /// accounts on import). Returns the raw response body string.
  Future<String> exportConfig({bool keys = false}) async {
    final res = await _dio.get(
      '/api/export/config',
      queryParameters: {'keys': keys ? '1' : null},
      options: Options(responseType: ResponseType.plain),
    );
    return res.data?.toString() ?? '';
  }

  /// Imports a config JSON document (as exported by [exportConfig] with
  /// `keys: true`). The core validates it, swaps it into the live config,
  /// persists it and rebuilds the router/registries.
  Future<void> importConfig(Map<String, dynamic> config) async {
    await _request(() => _dio.post('/api/import/config', data: config));
  }

  /// Downloads the request log as JSONL. [n] caps the count (0 = all,
  /// core caps at 10000). Returns the raw JSONL text.
  Future<String> exportRequests({int n = 0}) async {
    final res = await _dio.get(
      '/api/export/requests',
      queryParameters: {'n': n},
      options: Options(responseType: ResponseType.plain),
    );
    return res.data?.toString() ?? '';
  }

  /// Downloads the captured request bodies log as JSONL (M2). [n] caps the
  /// count (0 = all, core caps at 10000). Returns the raw JSONL text.
  Future<String> exportBodies({int n = 0}) async {
    final res = await _dio.get(
      '/api/export/bodies',
      queryParameters: {'n': n},
      options: Options(responseType: ResponseType.plain),
    );
    return res.data?.toString() ?? '';
  }

  /// Downloads the full content-free stats snapshot as JSON text.
  Future<String> exportStats() async {
    final res = await _dio.get(
      '/api/export/stats.json',
      options: Options(responseType: ResponseType.plain),
    );
    return res.data?.toString() ?? '';
  }

  /// Fetches the Prometheus text exposition (M3) from GET /api/metrics as raw
  /// text. The Bearer token is added by the interceptor.
  Future<String> getMetrics() async {
    final res = await _dio.get(
      '/api/metrics',
      options: Options(responseType: ResponseType.plain),
    );
    return res.data?.toString() ?? '';
  }

  // --- actions ---

  /// Force a quota poll of all accounts now.
  Future<void> recheck() async {
    await _request(() => _dio.post('/api/actions/recheck'));
  }

  /// Force the upstream model catalog to re-fetch immediately. Returns the
  /// refreshed catalog: `{ok, count, models, modelProtocols}`.
  Future<Map<String, dynamic>> refreshModels() async {
    final data = await _request(() => _dio.post('/api/actions/refresh-models'));
    return (data as Map<String, dynamic>?) ?? const {};
  }

  /// Force the docs catalog (opencode.ai/docs/go) to re-fetch immediately.
  /// Returns `{ok, count}`.
  Future<Map<String, dynamic>> refreshCatalog() async {
    final data = await _request(() => _dio.post('/api/actions/refresh-catalog'));
    return (data as Map<String, dynamic>?) ?? const {};
  }

  /// Routing kill-switch.
  Future<void> pauseRouting() async {
    await _request(() => _dio.post('/api/actions/pause'));
  }

  Future<void> resumeRouting() async {
    await _request(() => _dio.post('/api/actions/resume'));
  }

  // --- users ---

  /// Lists managed API users (no tokens).
  Future<List<UserView>> listUsers() async {
    final data = await _request(() => _dio.get('/api/users'));
    return ((data as Map<String, dynamic>)['users'] as List? ?? [])
        .map((e) => UserView.fromJson(e as Map<String, dynamic>))
        .toList();
  }

  /// Creates a user; the plaintext [token] is returned exactly once.
  /// [monthlyBudget] is the user's monthly spend cap in USD (0 = unlimited);
  /// [rpm]/[tpm] are the requests-per-minute and tokens-per-minute caps
  /// (0 = unlimited). [allowedModels] restricts the user to those models
  /// (empty = all allowed); [deniedModels] blocks them regardless.
  Future<UserView> createUser({
    required String name,
    bool enabled = true,
    double monthlyBudget = 0,
    int rpm = 0,
    int tpm = 0,
    List<String> allowedModels = const [],
    List<String> deniedModels = const [],
  }) async {
    final data = await _request(() => _dio.post('/api/users', data: {
          'name': name,
          'enabled': enabled,
          if (monthlyBudget > 0) 'monthlyBudget': monthlyBudget,
          if (rpm > 0) 'rpm': rpm,
          if (tpm > 0) 'tpm': tpm,
          if (allowedModels.isNotEmpty) 'allowedModels': allowedModels,
          if (deniedModels.isNotEmpty) 'deniedModels': deniedModels,
        }));
    return UserView.fromJson(data as Map<String, dynamic>);
  }

  /// Updates a user (name / enabled / monthlyBudget / rpm / tpm / model
  /// access lists). A non-null value is sent so the core can clear it to 0
  /// (unlimited) or to empty (all models allowed).
  Future<UserView> updateUser(String id,
      {String? name,
      bool? enabled,
      double? monthlyBudget,
      int? rpm,
      int? tpm,
      List<String>? allowedModels,
      List<String>? deniedModels}) async {
    final data = await _request(() => _dio.patch('/api/users/$id', data: {
          'name': ?name,
          'enabled': ?enabled,
          'monthlyBudget': ?monthlyBudget,
          'rpm': ?rpm,
          'tpm': ?tpm,
          'allowedModels': ?allowedModels,
          'deniedModels': ?deniedModels,
        }));
    return UserView.fromJson(data as Map<String, dynamic>);
  }

  /// Regenerates a user's token; the new plaintext token is returned once.
  Future<UserView> regenerateUserToken(String id) async {
    final data =
        await _request(() => _dio.post('/api/users/$id/regenerate-token'));
    return UserView.fromJson(data as Map<String, dynamic>);
  }

  Future<void> deleteUser(String id) async {
    await _request(() => _dio.delete('/api/users/$id'));
  }

  // --- stats ---

  /// Fetches aggregated content-free usage statistics. [hours] is the window
  /// (0 = all history).
  Future<UsageStats> getStats({int hours = 24}) async {
    final data = await _request(() => _dio.get('/api/stats',
        queryParameters: {'hours': hours}));
    return UsageStats.fromJson(
        (data as Map<String, dynamic>)['stats'] as Map<String, dynamic>? ?? {});
  }

  /// Fetches per-user token usage over time for the chart popup. [userId] and
  /// [model] filter the series (empty model = all models). [hours] is the
  /// window (0 = all); [bucket] is the resolution (e.g. "5m", "1h").
  Future<UserTimeSeries> getStatsTimeseries({
    required String userId,
    String model = '',
    int hours = 24,
    String bucket = '5m',
  }) async {
    final data = await _request(() => _dio.get('/api/stats/timeseries',
        queryParameters: {
          'userId': userId,
          if (model.isNotEmpty) 'model': model,
          'hours': hours,
          'bucket': bucket,
        }));
    return UserTimeSeries.fromJson(
        (data as Map<String, dynamic>)['timeseries'] as Map<String, dynamic>? ??
            {});
  }
}

/// A hand-rolled SSE client over `dart:io HttpClient` (zero deps, robust).
///
/// Consumes `GET /api/events`, emitting [AdminEvent]s. Automatically
/// reconnects with exponential backoff (1s → 30s, jittered); after each
/// successful reconnect it emits a synthetic `resync` event so the consumer
/// can fetch a fresh full state snapshot.
class SseClient {
  SseClient({
    required this.baseUrl,
    required this.token,
    this.onReconnect,
  });

  final String baseUrl;
  final String token;
  final void Function()? onReconnect;

  bool _closed = false;
  StreamController<AdminEvent>? _controller;

  /// Starts the event stream. The returned broadcast stream stays open across
  /// reconnects until [close] is called.
  Stream<AdminEvent> events() {
    if (_controller != null) return _controller!.stream;
    final controller = StreamController<AdminEvent>.broadcast(onListen: _connect);
    _controller = controller;
    return controller.stream;
  }

  Future<void> _connect() async {
    var delay = 1;
    while (!_closed) {
      try {
        final client = HttpClient()..connectionTimeout = const Duration(seconds: 5);
        try {
          final req = await client.getUrl(Uri.parse('$baseUrl/api/events'));
          req.headers.set(HttpHeaders.authorizationHeader, 'Bearer $token');
          req.headers.set(HttpHeaders.acceptHeader, 'text/event-stream');
          final res = await req.close();
          if (res.statusCode != 200) {
            await res.drain<void>();
            throw HttpException('SSE status ${res.statusCode}');
          }
          delay = 1; // connected → reset backoff
          onReconnect?.call();
          await _consume(res);
        } finally {
          client.close(force: true);
        }
      } catch (e) {
        if (_closed) break;
        debugPrint('SseClient: connection error: $e (retry in ${delay}s)');
      }
      if (_closed) break;
      await Future<void>.delayed(Duration(seconds: delay));
      delay = (delay * 2).clamp(1, 30);
      if (delay > 2) delay = delay + (delay ~/ 3); // small jitter
    }
  }

  Future<void> _consume(HttpClientResponse res) async {
    var event = '';
    final dataBuffer = StringBuffer();
    await for (final chunk in res.transform(utf8.decoder)) {
      // Split into lines, handling both LF and CRLF.
      final lines = chunk.split('\n');
      for (final raw in lines) {
        final line = raw.replaceAll('\r', '');
        if (line.isEmpty) {
          if (dataBuffer.isNotEmpty) {
            _emit(event.isEmpty ? 'message' : event, dataBuffer.toString());
            event = '';
            dataBuffer.clear();
          }
          continue;
        }
        if (line.startsWith(':')) continue; // keepalive comment
        if (line.startsWith('event:')) {
          event = line.substring('event:'.length).trim();
        } else if (line.startsWith('data:')) {
          dataBuffer.write(line.substring('data:'.length).trimLeft());
        }
      }
    }
    // Stream ended (server closed or network drop) → loop reconnects.
  }

  void _emit(String event, String data) {
    dynamic decoded;
    try {
      decoded = jsonDecode(data);
    } catch (_) {
      decoded = data;
    }
    _controller?.add(AdminEvent(event, decoded));
  }

  Future<void> close() async {
    _closed = true;
    await _controller?.close();
    _controller = null;
  }
}
