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

  /// Creates an account; the core validates the key via an upstream usage
  /// probe before persisting. Returns the created account view.
  Future<AccountView> createAccount({
    required String name,
    required String key,
    bool enabled = true,
  }) async {
    final data = await _request(() => _dio.post('/api/accounts', data: {
          'name': name,
          'key': key,
          'enabled': enabled,
        }));
    return AccountView.fromJson(data as Map<String, dynamic>);
  }

  /// Patches an account. A non-null [key] is validated upstream first.
  Future<AccountView> updateAccount(
    String id, {
    String? name,
    String? key,
    bool? enabled,
  }) async {
    final data = await _request(() => _dio.put('/api/accounts', data: {
          'id': id,
          'name': ?name,
          if (key != null && key.isNotEmpty) 'key': key,
          'enabled': ?enabled,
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
  /// core's own create-time validation: `GET /v1/usage` with the key (the
  /// authoritative quota source, ARCHITECTURE.md §2.3). Display-only — the key
  /// is never persisted by the app and the core re-validates on save.
  Future<Map<String, dynamic>> testKey(String key) async {
    final dio = Dio(BaseOptions(
      baseUrl: 'https://opencode.ai/zen/go',
      connectTimeout: const Duration(seconds: 10),
      receiveTimeout: const Duration(seconds: 10),
    ));
    try {
      final res = await dio.get('/v1/usage',
          options: Options(headers: {'Authorization': 'Bearer $key'}));
      final data = (res.data as Map<String, dynamic>?) ?? {};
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

  /// Routing kill-switch.
  Future<void> pauseRouting() async {
    await _request(() => _dio.post('/api/actions/pause'));
  }

  Future<void> resumeRouting() async {
    await _request(() => _dio.post('/api/actions/resume'));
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
