/// Data models mirroring the GoProxy core admin API (Section 5.6 of
/// ARCHITECTURE.md). JSON shapes match the Go structs in
/// `core/internal/admin/admin.go`, `core/internal/quota/quota.go`,
/// `core/internal/store/store.go` and `core/internal/config/config.go`.
library;

/// The three quota windows: 5-hour rolling, weekly, monthly.
enum WindowName {
  rolling('rolling'),
  weekly('weekly'),
  monthly('monthly');

  const WindowName(this.wire);
  final String wire;

  static WindowName fromWire(String? s) {
    switch (s) {
      case 'rolling':
        return WindowName.rolling;
      case 'weekly':
        return WindowName.weekly;
      case 'monthly':
        return WindowName.monthly;
      default:
        return WindowName.monthly;
    }
  }
}

/// Dollar allowance per window (ARCHITECTURE.md §2.2) used only to derive
/// display-only `$X/$Y` estimates from the authoritative percent.
double windowAllowance(WindowName w) {
  switch (w) {
    case WindowName.rolling:
      return 12.0; // $12 per 5-hour rolling window
    case WindowName.weekly:
      return 30.0; // $30 per week
    case WindowName.monthly:
      return 60.0; // $60 per month
  }
}

/// One quota window as reported by `GET /v1/usage`.
class QuotaWindow {
  const QuotaWindow({
    required this.status,
    required this.percent,
    required this.resetsAt,
  });

  /// "ok" | "rate-limited"
  final String status;
  final double percent; // 0–100
  final DateTime resetsAt;

  bool get rateLimited => status == 'rate-limited' || percent >= 100;

  factory QuotaWindow.fromJson(Map<String, dynamic> json) => QuotaWindow(
        status: json['status'] as String? ?? 'ok',
        percent: (json['percent'] as num?)?.toDouble() ?? 0,
        resetsAt: DateTime.tryParse(json['resetsAt'] as String? ?? '') ??
            DateTime.fromMillisecondsSinceEpoch(0),
      );

  Map<String, dynamic> toJson() => {
        'status': status,
        'percent': percent,
        'resetsAt': resetsAt.toIso8601String(),
      };
}

/// The full quota snapshot for one account (rolling/weekly/monthly).
class AccountQuota {
  const AccountQuota({required this.rolling, required this.weekly, required this.monthly});

  final QuotaWindow rolling;
  final QuotaWindow weekly;
  final QuotaWindow monthly;

  QuotaWindow window(WindowName name) {
    switch (name) {
      case WindowName.rolling:
        return rolling;
      case WindowName.weekly:
        return weekly;
      case WindowName.monthly:
        return monthly;
    }
  }

  factory AccountQuota.fromJson(Map<String, dynamic> json) => AccountQuota(
        rolling: QuotaWindow.fromJson(json['rolling'] as Map<String, dynamic>? ?? {}),
        weekly: QuotaWindow.fromJson(json['weekly'] as Map<String, dynamic>? ?? {}),
        monthly: QuotaWindow.fromJson(json['monthly'] as Map<String, dynamic>? ?? {}),
      );

  Map<String, dynamic> toJson() => {
        'rolling': rolling.toJson(),
        'weekly': weekly.toJson(),
        'monthly': monthly.toJson(),
      };
}

/// One account as returned by the admin API. The raw key is only present when
/// the request passed `?showKeys=1`.
class AccountView {
  const AccountView({
    required this.id,
    required this.name,
    required this.keyMasked,
    this.key,
    required this.enabled,
    required this.state,
    required this.quota,
    required this.cooldownUntil,
    required this.cooldownLimit,
    required this.invalid,
    this.lastChecked,
  });

  final String id;
  final String name;
  final String keyMasked;
  final String? key; // only when ?showKeys=1
  final bool enabled;

  /// Account health: "unknown" | "ok" | "near-limit" | "rate-limited".
  final String state;
  final AccountQuota quota;
  final DateTime cooldownUntil;
  final String cooldownLimit;
  final bool invalid;
  final DateTime? lastChecked;

  bool get rateLimited => state == 'rate-limited' || quota.rolling.rateLimited ||
      quota.weekly.rateLimited || quota.monthly.rateLimited;

  /// True when the router currently prefers this account for un-pinned models.
  bool isPreferred(String? preferredId) => preferredId != null && preferredId == id;

  factory AccountView.fromJson(Map<String, dynamic> json) => AccountView(
        id: json['id'] as String? ?? '',
        name: json['name'] as String? ?? '',
        keyMasked: json['keyMasked'] as String? ?? '',
        key: json['key'] as String?,
        enabled: json['enabled'] as bool? ?? true,
        state: json['state'] as String? ?? 'unknown',
        quota: AccountQuota.fromJson(json['quota'] as Map<String, dynamic>? ?? {}),
        cooldownUntil: DateTime.tryParse(json['cooldownUntil'] as String? ?? '') ??
            DateTime.fromMillisecondsSinceEpoch(0),
        cooldownLimit: json['cooldownLimit'] as String? ?? '',
        invalid: json['invalid'] as bool? ?? false,
        lastChecked: DateTime.tryParse(json['lastChecked'] as String? ?? ''),
      );

  Map<String, dynamic> toJson() => {
        'id': id,
        'name': name,
        'keyMasked': keyMasked,
        if (key != null) 'key': key,
        'enabled': enabled,
        'state': state,
        'quota': quota.toJson(),
        'cooldownUntil': cooldownUntil.toIso8601String(),
        'cooldownLimit': cooldownLimit,
        'invalid': invalid,
        if (lastChecked != null) 'lastChecked': lastChecked!.toIso8601String(),
      };

  AccountView copyWith({
    String? id,
    String? name,
    String? keyMasked,
    String? key,
    bool? enabled,
    String? state,
    AccountQuota? quota,
    DateTime? cooldownUntil,
    String? cooldownLimit,
    bool? invalid,
    DateTime? lastChecked,
  }) =>
      AccountView(
        id: id ?? this.id,
        name: name ?? this.name,
        keyMasked: keyMasked ?? this.keyMasked,
        key: key ?? this.key,
        enabled: enabled ?? this.enabled,
        state: state ?? this.state,
        quota: quota ?? this.quota,
        cooldownUntil: cooldownUntil ?? this.cooldownUntil,
        cooldownLimit: cooldownLimit ?? this.cooldownLimit,
        invalid: invalid ?? this.invalid,
        lastChecked: lastChecked ?? this.lastChecked,
      );
}

/// A routing rule pinning a model (or `*` wildcard) to an ordered fallback
/// chain of account IDs.
class RouteRule {
  const RouteRule({required this.model, required this.chain});

  final String model;
  final List<String> chain;

  factory RouteRule.fromJson(Map<String, dynamic> json) => RouteRule(
        model: json['model'] as String? ?? '',
        chain: (json['chain'] as List?)?.map((e) => e.toString()).toList() ?? [],
      );

  Map<String, dynamic> toJson() => {'model': model, 'chain': chain};

  RouteRule copyWith({String? model, List<String>? chain}) =>
      RouteRule(model: model ?? this.model, chain: chain ?? this.chain);
}

/// Admin-facing routing snapshot.
class RoutingState {
  const RoutingState({
    required this.rules,
    required this.order,
    required this.preferred,
    required this.paused,
    required this.threshold,
  });

  final List<RouteRule> rules;
  final List<String> order;
  final String preferred;
  final bool paused;
  final double threshold;

  factory RoutingState.fromJson(Map<String, dynamic> json) => RoutingState(
        rules: (json['rules'] as List? ?? [])
            .map((e) => RouteRule.fromJson(e as Map<String, dynamic>))
            .toList(),
        order: (json['order'] as List? ?? []).map((e) => e.toString()).toList(),
        preferred: json['preferred'] as String? ?? '',
        paused: json['paused'] as bool? ?? false,
        threshold: (json['threshold'] as num?)?.toDouble() ?? 0.98,
      );

  Map<String, dynamic> toJson() => {
        'rules': rules.map((r) => r.toJson()).toList(),
        'order': order,
        'preferred': preferred,
        'paused': paused,
        'threshold': threshold,
      };

  RoutingState copyWith({
    List<RouteRule>? rules,
    List<String>? order,
    String? preferred,
    bool? paused,
    double? threshold,
  }) =>
      RoutingState(
        rules: rules ?? this.rules,
        order: order ?? this.order,
        preferred: preferred ?? this.preferred,
        paused: paused ?? this.paused,
        threshold: threshold ?? this.threshold,
      );
}

/// Tunable runtime settings (PUT /api/settings).
class AppSettings {
  const AppSettings({
    required this.proxyPort,
    required this.adminPort,
    required this.switchThreshold,
    required this.pollIntervalSec,
    required this.autostart,
    this.proxyTokenSet = false,
    this.notifications = true,
  });

  final int proxyPort;
  final int adminPort;
  final double switchThreshold;
  final int pollIntervalSec;
  final bool autostart;
  final bool proxyTokenSet;

  /// Desktop notifications for account switch / all-limited events
  /// (ARCHITECTURE.md §14 Q4; default ON).
  final bool notifications;

  factory AppSettings.fromJson(Map<String, dynamic> json) => AppSettings(
        proxyPort: json['proxyPort'] as int? ?? 4880,
        adminPort: json['adminPort'] as int? ?? 4881,
        switchThreshold: (json['switchThreshold'] as num?)?.toDouble() ?? 0.98,
        pollIntervalSec: json['pollIntervalSec'] as int? ?? 60,
        autostart: json['autostart'] as bool? ?? false,
        proxyTokenSet: json['proxyTokenSet'] as bool? ?? false,
        notifications: json['notifications'] as bool? ?? true,
      );

  Map<String, dynamic> toJson() => {
        'proxyPort': proxyPort,
        'adminPort': adminPort,
        'switchThreshold': switchThreshold,
        'pollIntervalSec': pollIntervalSec,
        'autostart': autostart,
        'notifications': notifications,
      };

  AppSettings copyWith({
    int? proxyPort,
    int? adminPort,
    double? switchThreshold,
    int? pollIntervalSec,
    bool? autostart,
    bool? proxyTokenSet,
    bool? notifications,
  }) =>
      AppSettings(
        proxyPort: proxyPort ?? this.proxyPort,
        adminPort: adminPort ?? this.adminPort,
        switchThreshold: switchThreshold ?? this.switchThreshold,
        pollIntervalSec: pollIntervalSec ?? this.pollIntervalSec,
        autostart: autostart ?? this.autostart,
        proxyTokenSet: proxyTokenSet ?? this.proxyTokenSet,
        notifications: notifications ?? this.notifications,
      );
}

/// Token usage breakdown parsed from responses (estimator-only display data).
class Tokens {
  const Tokens({this.input = 0, this.output = 0, this.cached = 0, this.total = 0});

  final int input;
  final int output;
  final int cached;
  final int total;

  int get sum => total > 0 ? total : input + output + cached;

  factory Tokens.fromJson(Map<String, dynamic> json) => Tokens(
        input: json['input'] as int? ?? 0,
        output: json['output'] as int? ?? 0,
        cached: json['cached'] as int? ?? 0,
        total: json['total'] as int? ?? 0,
      );

  Map<String, dynamic> toJson() =>
      {'input': input, 'output': output, 'cached': cached, 'total': total};
}

/// One proxied request outcome (never contains prompt bodies or keys).
class RequestRecord {
  const RequestRecord({
    required this.time,
    required this.model,
    this.accountId,
    required this.status,
    required this.latencyMs,
    this.tokens,
    this.error,
    this.bestEffort = false,
  });

  final DateTime time;
  final String model;
  final String? accountId;
  final int status;
  final int latencyMs;
  final Tokens? tokens;
  final String? error;
  final bool bestEffort;

  bool get ok => status >= 200 && status < 400;

  factory RequestRecord.fromJson(Map<String, dynamic> json) => RequestRecord(
        time: DateTime.tryParse(json['time'] as String? ?? '') ??
            DateTime.fromMillisecondsSinceEpoch(0),
        model: json['model'] as String? ?? '',
        accountId: json['accountId'] as String?,
        status: json['status'] as int? ?? 0,
        latencyMs: json['latencyMs'] as int? ?? 0,
        tokens: json['tokens'] is Map<String, dynamic>
            ? Tokens.fromJson(json['tokens'] as Map<String, dynamic>)
            : null,
        error: json['error'] as String?,
        bestEffort: json['bestEffort'] as bool? ?? false,
      );

  Map<String, dynamic> toJson() => {
        'time': time.toIso8601String(),
        'model': model,
        if (accountId != null) 'accountId': accountId,
        'status': status,
        'latencyMs': latencyMs,
        if (tokens != null) 'tokens': tokens!.toJson(),
        if (error != null) 'error': error,
        if (bestEffort) 'bestEffort': bestEffort,
      };
}

/// Full snapshot from `GET /api/state` and the initial SSE `state` event.
class AppState {
  const AppState({
    required this.version,
    required this.time,
    required this.settings,
    required this.routing,
    required this.accounts,
    required this.requests,
    required this.models,
    this.modelProtocols = const {},
  });

  final String version;
  final DateTime time;
  final AppSettings settings;
  final RoutingState routing;
  final List<AccountView> accounts;
  final List<RequestRecord> requests;
  final List<String> models;

  /// Model id → upstream protocol ("responses" | "chat" | "messages"),
  /// shipped by the core's /api/state. Parsed defensively: missing field or
  /// non-object values yield an empty map (fall back to "chat").
  final Map<String, String> modelProtocols;

  /// Resolves the upstream protocol for [model], defaulting to "chat" for
  /// unknown / uncatalogued models (ARCHITECTURE.md §2.1).
  String protocolFor(String model) => modelProtocols[model] ?? 'chat';

  factory AppState.fromJson(Map<String, dynamic> json) => AppState(
        version: json['version'] as String? ?? 'dev',
        time: DateTime.tryParse(json['time'] as String? ?? '') ?? DateTime.now(),
        settings: AppSettings.fromJson(json['settings'] as Map<String, dynamic>? ?? {}),
        routing: RoutingState.fromJson(json['routing'] as Map<String, dynamic>? ?? {}),
        accounts: (json['accounts'] as List? ?? [])
            .map((e) => AccountView.fromJson(e as Map<String, dynamic>))
            .toList(),
        requests: (json['requests'] as List? ?? [])
            .map((e) => RequestRecord.fromJson(e as Map<String, dynamic>))
            .toList(),
        models: (json['models'] as List? ?? []).map((e) => e.toString()).toList(),
        modelProtocols: _parseProtocols(json['modelProtocols']),
      );

  static Map<String, String> _parseProtocols(dynamic raw) {
    if (raw is! Map<String, dynamic>) return const {};
    return raw.map((k, v) => MapEntry(k, v.toString()));
  }

  Map<String, dynamic> toJson() => {
        'version': version,
        'time': time.toIso8601String(),
        'settings': settings.toJson(),
        'routing': routing.toJson(),
        'accounts': accounts.map((a) => a.toJson()).toList(),
        'requests': requests.map((r) => r.toJson()).toList(),
        'models': models,
        'modelProtocols': modelProtocols,
      };

  AccountView? accountById(String id) {
    for (final a in accounts) {
      if (a.id == id) return a;
    }
    return null;
  }

  AppState copyWith({
    String? version,
    DateTime? time,
    AppSettings? settings,
    RoutingState? routing,
    List<AccountView>? accounts,
    List<RequestRecord>? requests,
    List<String>? models,
    Map<String, String>? modelProtocols,
  }) =>
      AppState(
        version: version ?? this.version,
        time: time ?? this.time,
        settings: settings ?? this.settings,
        routing: routing ?? this.routing,
        accounts: accounts ?? this.accounts,
        requests: requests ?? this.requests,
        models: models ?? this.models,
        modelProtocols: modelProtocols ?? this.modelProtocols,
      );
}

/// A parsed SSE event from `GET /api/events`.
///
/// [name] is the SSE `event:` field ("quota.updated", "account.state",
/// "request.done", "route.changed", "config.changed", "state"). [data] is the
/// decoded JSON payload. A synthetic `resync` event is emitted by the SSE
/// client after a successful reconnect to trigger a full `GET /api/state`.
class AdminEvent {
  const AdminEvent(this.name, this.data);

  final String name;
  final dynamic data;

  static const resyncName = 'resync';
  static const stateName = 'state';
  static const quotaUpdated = 'quota.updated';
  static const accountState = 'account.state';
  static const requestDone = 'request.done';
  static const routeChanged = 'route.changed';
  static const configChanged = 'config.changed';
  static const modelsRefreshed = 'models.refreshed';
  static const allLimited = 'all.limited';

  Map<String, dynamic>? get map => data is Map<String, dynamic> ? data as Map<String, dynamic> : null;
}
