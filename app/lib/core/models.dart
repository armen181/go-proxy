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

/// Normalizes a model id/slug for cross-provider comparison: strips any
/// vendor prefix (after the last "/"), lowercases, and removes every
/// non-alphanumeric character (dashes, spaces, dots…). So
/// "deepseek/deepseek-v4-flash" → "deepseekv4flash", "GPT 5.6 Luna" →
/// "gpt56luna", "mimo-v2.5" → "mimov25". Two ids are "the same model" when
/// their normalized forms are equal.
String normalizeModelName(String s) {
  final idx = s.lastIndexOf('/');
  final bare = idx < 0 ? s : s.substring(idx + 1);
  return bare.toLowerCase().replaceAll(RegExp(r'[^a-z0-9]'), '');
}

/// The upstream provider an account belongs to.
enum ProviderKind {
  opencode('opencode', 'OpenCode Go'),
  commandcode('commandcode', 'Command Code');

  const ProviderKind(this.wire, this.label);
  final String wire;
  final String label;

  static ProviderKind fromWire(String? s) {
    switch (s) {
      case 'commandcode':
        return ProviderKind.commandcode;
      case 'opencode':
      default:
        return ProviderKind.opencode;
    }
  }
}

/// Dollar allowance per window (ARCHITECTURE.md §2.2) used only to derive
/// display-only `$X/$Y` estimates from the authoritative percent. These are
/// the OpenCode Go defaults; the core ships a per-window `allowance` when the
/// upstream reports its real USD caps (e.g. Command Code $14/$35/$70) and the
/// UI prefers that.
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

/// One quota window as reported by `GET /v1/usage` (or the Command Code
/// credits response).
class QuotaWindow {
  const QuotaWindow({
    required this.status,
    required this.percent,
    required this.resetsAt,
    this.allowance = 0,
  });

  /// "ok" | "rate-limited"
  final String status;
  final double percent; // 0–100
  final DateTime resetsAt;

  /// USD cap for this window (display-only). 0 = unknown → fall back to
  /// [windowAllowance].
  final double allowance;

  bool get rateLimited => status == 'rate-limited' || percent >= 100;

  /// The effective USD allowance given the window's built-in default:
  /// the upstream-reported cap when present, else the OpenCode default.
  double effectiveAllowance(WindowName name) =>
      allowance > 0 ? allowance : windowAllowance(name);

  factory QuotaWindow.fromJson(Map<String, dynamic> json) => QuotaWindow(
        status: json['status'] as String? ?? 'ok',
        percent: (json['percent'] as num?)?.toDouble() ?? 0,
        resetsAt: DateTime.tryParse(json['resetsAt'] as String? ?? '') ??
            DateTime.fromMillisecondsSinceEpoch(0),
        allowance: (json['allowance'] as num?)?.toDouble() ?? 0,
      );

  Map<String, dynamic> toJson() => {
        'status': status,
        'percent': percent,
        'resetsAt': resetsAt.toIso8601String(),
        if (allowance > 0) 'allowance': allowance,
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

/// Redacted per-account VPN view (enabled + whether an OVPN is stored).
class AccountVpnView {
  const AccountVpnView({this.enabled = false, this.ovpnSet = false, this.authSet = false});

  final bool enabled;
  final bool ovpnSet;
  final bool authSet;

  factory AccountVpnView.fromJson(Map<String, dynamic> json) => AccountVpnView(
        enabled: json['enabled'] as bool? ?? false,
        ovpnSet: (json['ovpnSet'] as bool? ?? false) || (json['hasOvpn'] as bool? ?? false),
        authSet: json['authSet'] as bool? ?? false,
      );

  Map<String, dynamic> toJson() => {
        'enabled': enabled,
        if (ovpnSet) 'ovpnSet': ovpnSet,
        if (authSet) 'authSet': authSet,
      };
}

/// Global VPN master toggle (one Nord service credential pair for all accounts).
class GlobalVpnView {
  const GlobalVpnView(
      {this.enabled = false, this.authUser = '', this.hasAuth = false, this.authPass = ''});
  final bool enabled;
  final String authUser;
  final bool hasAuth;
  /// Transient write-only: sent on PUT when user typed a new password.
  final String authPass;
  factory GlobalVpnView.fromJson(Map<String, dynamic> json) => GlobalVpnView(
        enabled: json['enabled'] as bool? ?? false,
        authUser: json['authUser'] as String? ?? '',
        hasAuth: json['hasAuth'] as bool? ?? false,
      );
  Map<String, dynamic> toJson() => {
        'enabled': enabled,
        if (authUser.isNotEmpty) 'authUser': authUser,
        if (authPass.isNotEmpty) 'authPass': authPass,
      };
  GlobalVpnView copyWith({bool? enabled, String? authUser, bool? hasAuth, String? authPass}) =>
      GlobalVpnView(
        enabled: enabled ?? this.enabled,
        authUser: authUser ?? this.authUser,
        hasAuth: hasAuth ?? this.hasAuth,
        authPass: authPass ?? this.authPass,
      );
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
    this.provider = ProviderKind.opencode,
    this.noApiAccess = false,
    this.vpn,
  });

  final String id;
  final String name;
  final String keyMasked;
  final String? key; // only when ?showKeys=1
  final bool enabled;

  /// The upstream provider (OpenCode Go or Command Code).
  final ProviderKind provider;

  /// Account health: "unknown" | "ok" | "near-limit" | "rate-limited".
  final String state;
  final AccountQuota quota;
  final DateTime cooldownUntil;
  final String cooldownLimit;
  final bool invalid;
  final DateTime? lastChecked;

  /// True when the Command Code gateway remembered this account's plan as
  /// lacking Provider API access ("Your Go plan doesn't include API access").
  /// Informational — the key is genuine, just not entitled; the account is not
  /// marked invalid and can still be probed/re-probed.
  final bool noApiAccess;

  bool get rateLimited => state == 'rate-limited' || quota.rolling.rateLimited ||
      quota.weekly.rateLimited || quota.monthly.rateLimited;

  /// True when the router currently prefers this account for un-pinned models.
  bool isPreferred(String? preferredId) => preferredId != null && preferredId == id;

  /// Redacted VPN view for this account (enabled + ovpn/auth presence).
  final AccountVpnView? vpn;

  factory AccountView.fromJson(Map<String, dynamic> json) => AccountView(
        id: json['id'] as String? ?? '',
        name: json['name'] as String? ?? '',
        keyMasked: json['keyMasked'] as String? ?? '',
        key: json['key'] as String?,
        enabled: json['enabled'] as bool? ?? true,
        provider: ProviderKind.fromWire(json['provider'] as String?),
        state: json['state'] as String? ?? 'unknown',
        quota: AccountQuota.fromJson(json['quota'] as Map<String, dynamic>? ?? {}),
        cooldownUntil: DateTime.tryParse(json['cooldownUntil'] as String? ?? '') ??
            DateTime.fromMillisecondsSinceEpoch(0),
        cooldownLimit: json['cooldownLimit'] as String? ?? '',
        invalid: json['invalid'] as bool? ?? false,
        lastChecked: DateTime.tryParse(json['lastChecked'] as String? ?? ''),
        noApiAccess: json['noApiAccess'] as bool? ?? false,
        vpn: json['vpn'] is Map<String, dynamic>
            ? AccountVpnView.fromJson(json['vpn'] as Map<String, dynamic>)
            : null,
      );

  Map<String, dynamic> toJson() => {
        'id': id,
        'name': name,
        'keyMasked': keyMasked,
        if (key != null) 'key': key,
        'enabled': enabled,
        'provider': provider.wire,
        'state': state,
        'quota': quota.toJson(),
        'cooldownUntil': cooldownUntil.toIso8601String(),
        'cooldownLimit': cooldownLimit,
        'invalid': invalid,
        if (lastChecked != null) 'lastChecked': lastChecked!.toIso8601String(),
        'noApiAccess': noApiAccess,
        if (vpn != null) 'vpn': vpn!.toJson(),
      };

  AccountView copyWith({
    String? id,
    String? name,
    String? keyMasked,
    String? key,
    bool? enabled,
    ProviderKind? provider,
    String? state,
    AccountQuota? quota,
    DateTime? cooldownUntil,
    String? cooldownLimit,
    bool? invalid,
    DateTime? lastChecked,
    bool? noApiAccess,
    AccountVpnView? vpn,
  }) =>
      AccountView(
        id: id ?? this.id,
        name: name ?? this.name,
        keyMasked: keyMasked ?? this.keyMasked,
        key: key ?? this.key,
        enabled: enabled ?? this.enabled,
        provider: provider ?? this.provider,
        state: state ?? this.state,
        quota: quota ?? this.quota,
        cooldownUntil: cooldownUntil ?? this.cooldownUntil,
        cooldownLimit: cooldownLimit ?? this.cooldownLimit,
        invalid: invalid ?? this.invalid,
        lastChecked: lastChecked ?? this.lastChecked,
        noApiAccess: noApiAccess ?? this.noApiAccess,
        vpn: vpn ?? this.vpn,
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

/// Local vision endpoint (Ollama/LM Studio) used by the vision bridge when
/// set. Never auto-selected; when pinned it is the only engine used.
class LocalVision {
  const LocalVision({this.baseUrl = '', this.model = ''});

  /// The local endpoint base URL (http(s) literal with host).
  final String baseUrl;

  /// The local vision model id (e.g. "qwen2.5vl:3b").
  final String model;

  bool get isSet => baseUrl.isNotEmpty;

  factory LocalVision.fromJson(Map<String, dynamic> json) => LocalVision(
        baseUrl: json['baseUrl'] as String? ?? '',
        model: json['model'] as String? ?? '',
      );

  Map<String, dynamic> toJson() => {
        if (baseUrl.isNotEmpty) 'baseUrl': baseUrl,
        if (model.isNotEmpty) 'model': model,
      };
}

/// The vision bridge settings block (reads images for text-only models).
/// Mirrors `VisionBridgeSettings` in `core/internal/config/config.go`; the
/// wire shape is the nested `settings.visionBridge` map.
class VisionBridgeSettings {
  const VisionBridgeSettings({
    this.enabled = false,
    this.engine = '',
    this.effort = '',
    this.local,
    this.provider = '',
    this.visionModel = '',
    this.engines = const [],
    this.pinError = '',
    this.providerVisionModels = const {},
  });

  /// Master switch (default OFF — opt-in; reads spend the operator's quota).
  final bool enabled;

  /// Account id or model id used to read images. Empty = automatic (cheapest
  /// vision-capable enabled model). Kept for backward compat.
  final String engine;

  /// Reasoning effort: "" (auto) | "low" | "medium" | "high".
  final String effort;

  /// Operator-owned local vision endpoint (Ollama/LM Studio), optional.
  final LocalVision? local;

  /// Preferred provider: "opencode" | "commandcode" | "" (auto).
  final String provider;

  /// Model id that supports images in that provider (e.g. "gpt-5.6-luna").
  final String visionModel;

  /// Resolved engine chain from /api/state visionBridge.engines.
  final List<Map<String, dynamic>> engines;

  /// Pin error from /api/state visionBridge.pinError.
  final String pinError;

  /// Per-provider vision-capable model lists for dropdown population.
  final Map<String, List<String>> providerVisionModels;

  static const allowedEfforts = ['', 'low', 'medium', 'high'];

  factory VisionBridgeSettings.fromJson(Map<String, dynamic> json) =>
      VisionBridgeSettings(
        enabled: json['enabled'] == true,
        engine: json['engine'] as String? ?? '',
        effort: json['effort'] as String? ?? '',
        local: json['local'] is Map<String, dynamic>
            ? LocalVision.fromJson(json['local'] as Map<String, dynamic>)
            : null,
        provider: json['provider'] as String? ?? '',
        visionModel: json['visionModel'] as String? ?? '',
        engines: (json['engines'] as List? ?? [])
            .whereType<Map<String, dynamic>>()
            .toList(),
        pinError: json['pinError'] as String? ?? '',
        providerVisionModels: _parsePVM(json['providerVisionModels']),
      );

  static Map<String, List<String>> _parsePVM(dynamic raw) {
    if (raw is! Map) return const {};
    final out = <String, List<String>>{};
    raw.forEach((k, v) {
      if (v is List) out[k.toString()] = v.map((e) => e.toString()).toList();
    });
    return out;
  }

  /// The nested wire block. `local` is emitted only when set, so an absent
  /// block stays absent on the wire (three-case semantics: never configured /
  /// configured off / configured on).
  Map<String, dynamic> toJson() => {
        'enabled': enabled,
        if (engine.isNotEmpty) 'engine': engine,
        if (effort.isNotEmpty) 'effort': effort,
        if (provider.isNotEmpty) 'provider': provider,
        if (visionModel.isNotEmpty) 'visionModel': visionModel,
        if (local != null && local!.isSet) 'local': local!.toJson(),
      };

  VisionBridgeSettings copyWith({
    bool? enabled,
    String? engine,
    String? effort,
    LocalVision? local,
    String? provider,
    String? visionModel,
    List<Map<String, dynamic>>? engines,
    String? pinError,
    Map<String, List<String>>? providerVisionModels,
  }) =>
      VisionBridgeSettings(
        enabled: enabled ?? this.enabled,
        engine: engine ?? this.engine,
        effort: effort ?? this.effort,
        local: local ?? this.local,
        provider: provider ?? this.provider,
        visionModel: visionModel ?? this.visionModel,
        engines: engines ?? this.engines,
        pinError: pinError ?? this.pinError,
        providerVisionModels: providerVisionModels ?? this.providerVisionModels,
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
    this.proxyBind = '127.0.0.1',
    this.proxyTokenSet = false,
    this.notifications = true,
    this.responseCache = false,
    this.responseCacheMaxMB = 64,
    this.captureBodies = false,
    this.replayMaxBodiesMB = 64,
    this.mirrorEnabled = false,
    this.mirrorAccountId = '',
    this.mirrorModelOverride = '',
    this.mirrorEndpoint = '',
    this.redactEnabled = false,
    this.redactPatterns = const [],
    this.redactReplacement = '[REDACTED]',
    this.webhookURL = '',
    this.webhookSecretSet = false,
    this.webhookSecret = '',
    this.webhookEvents = const [],
    this.vpn = const {},
    this.globalVpn,
    this.visionBridge,
    this.toolResultAging,
  });
  final int proxyPort;
  final int adminPort;
  final double switchThreshold;
  final int pollIntervalSec;
  final bool autostart;
  final bool proxyTokenSet;

  /// IP the proxy listener binds to. 127.0.0.1 = loopback (default);
  /// 0.0.0.0/:: binds all interfaces (LAN access). The admin port stays
  /// loopback-only regardless.
  final String proxyBind;

  /// Desktop notifications for account switch / all-limited events
  /// (ARCHITECTURE.md §14 Q4; default ON).
  final bool notifications;

  /// Local response cache: identical non-streaming requests are served from
  /// memory instead of re-billing upstream (default OFF — opt-in).
  final bool responseCache;

  /// Max total in-memory size of the response cache in MB (default 64).
  final int responseCacheMaxMB;

  /// Capture proxied request bodies to the bodies log so they can be
  /// replayed (M2). Default OFF — off keeps requests.log content-free.
  final bool captureBodies;

  /// Cap on the captured-bodies ring in MB (default 64).
  final int replayMaxBodiesMB;

  /// Mirror non-streaming traffic to another account (M2). Default OFF.
  final bool mirrorEnabled;

  /// The account mirrored traffic is forwarded to.
  final String mirrorAccountId;

  /// Optional model override for mirrored requests (empty = same model).
  final String mirrorModelOverride;

  /// Optional full URL override for mirrored requests (empty = the mirror
  /// account's default upstream).
  final String mirrorEndpoint;

  /// PII redaction layer (M4): when on, captured request bodies and stored
  /// error strings are scrubbed with the built-in + [redactPatterns] regexes
  /// before persistence. Default OFF. Sending stays untouched.
  final bool redactEnabled;

  /// Extra RE2 redaction patterns (one per entry), applied on top of the
  /// built-in defaults when [redactEnabled].
  final List<String> redactPatterns;

  /// Substitution text for redaction matches (default "[REDACTED]").
  final String redactReplacement;

  /// External alerting (M5): the webhook endpoint to POST events to. Empty =
  /// webhook alerts disabled.
  final String webhookURL;

  /// True when the core holds a webhook secret. The plaintext secret is never
  /// shipped in state — the app only ever sends a new one on save.
  final bool webhookSecretSet;

  /// A new webhook secret the user typed (transient, writable-only). Sent to
  /// PUT /api/settings only when non-empty; an omitted field keeps the core's
  /// current secret. Never populated from state.
  final String webhookSecret;

  /// Event types that trigger a webhook (empty = defaults: all.limited +
  /// account.state).
  final List<String> webhookEvents;

  /// Per-provider VPN (NetNS isolated). Key is provider wire string.
  final Map<String, dynamic> vpn;

  final GlobalVpnView? globalVpn;

  /// Nested settings blocks the desktop app round-trips without editing
  /// (the web UI owns them). Null = absent (never configured).
  final Map<String, dynamic>? visionBridge;
  final Map<String, dynamic>? toolResultAging;

  factory AppSettings.fromJson(Map<String, dynamic> json) => AppSettings(
        proxyPort: json['proxyPort'] as int? ?? 4880,
        adminPort: json['adminPort'] as int? ?? 4881,
        switchThreshold: (json['switchThreshold'] as num?)?.toDouble() ?? 0.98,
        pollIntervalSec: json['pollIntervalSec'] as int? ?? 60,
        autostart: json['autostart'] as bool? ?? false,
        proxyBind: json['proxyBind'] as String? ?? '127.0.0.1',
        proxyTokenSet: json['proxyTokenSet'] as bool? ?? false,
        notifications: json['notifications'] as bool? ?? true,
        globalVpn: json['globalVpn'] is Map<String, dynamic>
            ? GlobalVpnView.fromJson(json['globalVpn'] as Map<String, dynamic>)
            : null,
        responseCache: json['responseCache'] as bool? ?? false,
        responseCacheMaxMB: json['responseCacheMaxMB'] as int? ?? 64,
        captureBodies: json['captureBodies'] as bool? ?? false,
        replayMaxBodiesMB: json['replayMaxBodiesMB'] as int? ?? 64,
        mirrorEnabled: json['mirrorEnabled'] as bool? ?? false,
        mirrorAccountId: json['mirrorAccountId'] as String? ?? '',
        mirrorModelOverride: json['mirrorModelOverride'] as String? ?? '',
        mirrorEndpoint: json['mirrorEndpoint'] as String? ?? '',
        redactEnabled: json['redactEnabled'] as bool? ?? false,
        redactPatterns: (json['redactPatterns'] as List? ?? [])
            .map((e) => e.toString())
            .toList(),
        redactReplacement: json['redactReplacement'] as String? ?? '[REDACTED]',
        webhookURL: json['webhookURL'] as String? ?? '',
        webhookSecretSet: json['webhookSecretSet'] as bool? ?? false,
        webhookEvents: (json['webhookEvents'] as List? ?? [])
            .map((e) => e.toString())
            .toList(),
        vpn: (json['vpn'] as Map? ?? {})
            .map((k, v) => MapEntry(k.toString(), v)),
        visionBridge: json['visionBridge'] as Map<String, dynamic>?,
        toolResultAging: json['toolResultAging'] as Map<String, dynamic>?,
      );
  Map<String, dynamic> toJson() => {
        'proxyPort': proxyPort,
        'proxyBind': proxyBind,
        'adminPort': adminPort,
        'switchThreshold': switchThreshold,
        'pollIntervalSec': pollIntervalSec,
        'autostart': autostart,
        'notifications': notifications,
        'responseCache': responseCache,
        'responseCacheMaxMB': responseCacheMaxMB,
        'captureBodies': captureBodies,
        'replayMaxBodiesMB': replayMaxBodiesMB,
        'mirrorEnabled': mirrorEnabled,
        'mirrorAccountId': mirrorAccountId,
        'mirrorModelOverride': mirrorModelOverride,
        'mirrorEndpoint': mirrorEndpoint,
        'redactEnabled': redactEnabled,
        'redactPatterns': redactPatterns,
        'redactReplacement': redactReplacement,
        'webhookURL': webhookURL,
        // The secret is only sent when the user typed a new one — an omitted
        // field keeps the core's current secret (empty + URL set otherwise
        // clears it).
        if (webhookSecret.isNotEmpty) 'webhookSecret': webhookSecret,
        'webhookEvents': webhookEvents,
        if (vpn.isNotEmpty) 'vpn': vpn,
        if (globalVpn != null) 'globalVpn': globalVpn!.toJson(),
        if (visionBridge != null) 'visionBridge': visionBridge,
        if (toolResultAging != null) 'toolResultAging': toolResultAging,
      };

  AppSettings copyWith({
    int? proxyPort,
    String? proxyBind,
    int? adminPort,
    double? switchThreshold,
    int? pollIntervalSec,
    bool? autostart,
    bool? proxyTokenSet,
    bool? notifications,
    bool? responseCache,
    int? responseCacheMaxMB,
    bool? captureBodies,
    int? replayMaxBodiesMB,
    bool? mirrorEnabled,
    String? mirrorAccountId,
    String? mirrorModelOverride,
    String? mirrorEndpoint,
    bool? redactEnabled,
    List<String>? redactPatterns,
    String? redactReplacement,
    String? webhookURL,
    bool? webhookSecretSet,
    String? webhookSecret,
    List<String>? webhookEvents,
    Map<String, dynamic>? vpn,
    GlobalVpnView? globalVpn,
    Map<String, dynamic>? visionBridge,
    Map<String, dynamic>? toolResultAging,
  }) =>
      AppSettings(
        proxyPort: proxyPort ?? this.proxyPort,
        proxyBind: proxyBind ?? this.proxyBind,
        adminPort: adminPort ?? this.adminPort,
        switchThreshold: switchThreshold ?? this.switchThreshold,
        pollIntervalSec: pollIntervalSec ?? this.pollIntervalSec,
        autostart: autostart ?? this.autostart,
        proxyTokenSet: proxyTokenSet ?? this.proxyTokenSet,
        notifications: notifications ?? this.notifications,
        responseCache: responseCache ?? this.responseCache,
        responseCacheMaxMB: responseCacheMaxMB ?? this.responseCacheMaxMB,
        captureBodies: captureBodies ?? this.captureBodies,
        replayMaxBodiesMB: replayMaxBodiesMB ?? this.replayMaxBodiesMB,
        mirrorEnabled: mirrorEnabled ?? this.mirrorEnabled,
        mirrorAccountId: mirrorAccountId ?? this.mirrorAccountId,
        mirrorModelOverride: mirrorModelOverride ?? this.mirrorModelOverride,
        mirrorEndpoint: mirrorEndpoint ?? this.mirrorEndpoint,
        redactEnabled: redactEnabled ?? this.redactEnabled,
        redactPatterns: redactPatterns ?? this.redactPatterns,
        redactReplacement: redactReplacement ?? this.redactReplacement,
        webhookURL: webhookURL ?? this.webhookURL,
        webhookSecretSet: webhookSecretSet ?? this.webhookSecretSet,
        webhookSecret: webhookSecret ?? this.webhookSecret,
        webhookEvents: webhookEvents ?? this.webhookEvents,
        vpn: vpn ?? this.vpn,
        globalVpn: globalVpn ?? this.globalVpn,
        visionBridge: visionBridge ?? this.visionBridge,
        toolResultAging: toolResultAging ?? this.toolResultAging,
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

/// One proxied request outcome. Records never contain prompt bodies; captured
/// bodies live in the core's bodies log keyed by [id] (M2).
class RequestRecord {
  const RequestRecord({
    required this.time,
    required this.model,
    this.accountId,
    this.provider,
    this.userId,
    this.userName,
    required this.status,
    required this.latencyMs,
    this.tokens,
    this.estimatedCost,
    this.error,
    this.bestEffort = false,
    this.cacheHit = false,
    this.id = '',
    this.captured = false,
    this.replayId = '',
    this.mirrored = false,
    this.visionReads = 0,
    this.visionEngine = '',
  });

  final DateTime time;
  final String model;
  final String? accountId;
  final String? provider;
  final String? userId;
  final String? userName;
  final int status;
  final int latencyMs;
  final Tokens? tokens;

  /// Estimated USD cost of the request derived from its tokens via the
  /// per-model price table (estimator-only data). Null when the core did not
  /// compute it (older cores / no tokens).
  final double? estimatedCost;
  final String? error;
  final bool bestEffort;

  /// True when the request was served from the local response cache (no
  /// upstream call, no token usage).
  final bool cacheHit;

  /// Unique request id (M2). Non-empty when the body was captured.
  final String id;

  /// True when the request body was captured to the bodies log (replayable).
  final bool captured;

  /// When set, this record is a replay of the request with this original id.
  final String replayId;

  /// True when this request was traffic-mirrored (M2).
  final bool mirrored;

  /// Number of vision-engine reads performed for this request (a bridged
  /// turn on a text-only model). 0 = no bridging (R6.4).
  final int visionReads;

  /// The engine (account id or model id) that served the bridged reads.
  final String visionEngine;

  bool get ok => status >= 200 && status < 400;

  /// True when this turn was bridged: at least one vision read was performed
  /// and replaced the image with a text transcript.
  bool get bridged => visionReads > 0;

  factory RequestRecord.fromJson(Map<String, dynamic> json) => RequestRecord(
        time: DateTime.tryParse(json['time'] as String? ?? '') ??
            DateTime.fromMillisecondsSinceEpoch(0),
        model: json['model'] as String? ?? '',
        accountId: json['accountId'] as String?,
        provider: json['provider'] as String?,
        userId: json['userId'] as String?,
        userName: json['userName'] as String?,
        status: json['status'] as int? ?? 0,
        latencyMs: json['latencyMs'] as int? ?? 0,
        tokens: json['tokens'] is Map<String, dynamic>
            ? Tokens.fromJson(json['tokens'] as Map<String, dynamic>)
            : null,
        estimatedCost: (json['estimatedCost'] as num?)?.toDouble(),
        error: json['error'] as String?,
        bestEffort: json['bestEffort'] as bool? ?? false,
        cacheHit: json['cacheHit'] as bool? ?? false,
        id: json['id'] as String? ?? '',
        captured: json['captured'] as bool? ?? false,
        replayId: json['replayId'] as String? ?? '',
        mirrored: json['mirrored'] as bool? ?? false,
        visionReads: json['visionReads'] as int? ?? 0,
        visionEngine: json['visionEngine'] as String? ?? '',
      );

  Map<String, dynamic> toJson() => {
        'time': time.toIso8601String(),
        'model': model,
        if (accountId != null) 'accountId': accountId,
        'status': status,
        'latencyMs': latencyMs,
        if (tokens != null) 'tokens': tokens!.toJson(),
        if (estimatedCost != null && estimatedCost! > 0) 'estimatedCost': estimatedCost,
        if (error != null) 'error': error,
        if (bestEffort) 'bestEffort': bestEffort,
        if (cacheHit) 'cacheHit': cacheHit,
        if (id.isNotEmpty) 'id': id,
        if (captured) 'captured': captured,
        if (replayId.isNotEmpty) 'replayId': replayId,
        if (mirrored) 'mirrored': mirrored,
        if (visionReads > 0) 'visionReads': visionReads,
        if (visionEngine.isNotEmpty) 'visionEngine': visionEngine,
      };
}

/// One model's built-in price row (ARCHITECTURE.md §12), per-1M-token USD.
/// [u] is the monthly usage allowance (USD) embedded per model. Only models
/// with documented prices appear in the state map; the app renders "—" for
/// unpriced catalog models.
class ModelPrice {
  const ModelPrice({
    required this.model,
    required this.input,
    required this.output,
    required this.cacheRead,
    required this.cacheWrite,
    required this.u,
  });

  final String model;

  /// Input price per 1M tokens (wire key "in").
  final double input;

  /// Output price per 1M tokens (wire key "out").
  final double output;
  final double cacheRead;
  final double cacheWrite;

  /// Monthly usage allowance (USD) embedded per model.
  final double u;

  factory ModelPrice.fromJson(String model, Map<String, dynamic> json) =>
      ModelPrice(
        model: model,
        input: (json['in'] as num?)?.toDouble() ?? 0,
        output: (json['out'] as num?)?.toDouble() ?? 0,
        cacheRead: (json['cacheRead'] as num?)?.toDouble() ?? 0,
        cacheWrite: (json['cacheWrite'] as num?)?.toDouble() ?? 0,
        u: (json['u'] as num?)?.toDouble() ?? 0,
      );

  Map<String, dynamic> toJson() => {
        'model': model,
        'in': input,
        'out': output,
        'cacheRead': cacheRead,
        'cacheWrite': cacheWrite,
        'u': u,
      };
}

/// One pricing tier of a model (per-1M-token USD), from the docs catalog.
/// [label] is the tier qualifier ("≤ 272K tokens", "Peak", "Off-Peak"); models
/// without tiers use a single tier with an empty label.
class PriceTier {
  const PriceTier({
    required this.label,
    required this.input,
    required this.output,
    required this.cacheRead,
    required this.cacheWrite,
    required this.u,
  });

  final String label;
  final double input; // wire "in"
  final double output; // wire "out"
  final double cacheRead;
  final double cacheWrite;
  final double u;

  factory PriceTier.fromJson(Map<String, dynamic> json) => PriceTier(
        label: json['label'] as String? ?? '',
        input: (json['in'] as num?)?.toDouble() ?? 0,
        output: (json['out'] as num?)?.toDouble() ?? 0,
        cacheRead: (json['cacheRead'] as num?)?.toDouble() ?? 0,
        cacheWrite: (json['cacheWrite'] as num?)?.toDouble() ?? 0,
        u: (json['u'] as num?)?.toDouble() ?? 0,
      );

  Map<String, dynamic> toJson() => {
        'label': label,
        'in': input,
        'out': output,
        'cacheRead': cacheRead,
        'cacheWrite': cacheWrite,
        'u': u,
      };
}

/// One entry of the docs-derived model catalog (`modelCatalog` in /api/state):
/// display name, upstream endpoint, AI SDK package, protocol and all price
/// tiers. Parsed defensively so older cores (without the field) yield null
/// entries and the app falls back to the flat `prices` / `modelProtocols`.
class ModelCatalogEntry {
  const ModelCatalogEntry({
    this.displayName = '',
    this.endpoint = '',
    this.sdkPackage = '',
    this.protocol = '',
    this.tiers = const [],
  });

  final String displayName;
  final String endpoint;
  final String sdkPackage;
  final String protocol;
  final List<PriceTier> tiers;

  bool get hasTiers => tiers.isNotEmpty;

  /// The first/default tier, or null when the model has no docs tiers.
  PriceTier? get defaultTier => tiers.isEmpty ? null : tiers.first;

  factory ModelCatalogEntry.fromJson(Map<String, dynamic> json) =>
      ModelCatalogEntry(
        displayName: json['displayName'] as String? ?? '',
        endpoint: json['endpoint'] as String? ?? '',
        sdkPackage: json['sdkPackage'] as String? ?? '',
        protocol: json['protocol'] as String? ?? '',
        tiers: (json['tiers'] as List? ?? [])
            .whereType<Map<String, dynamic>>()
            .map(PriceTier.fromJson)
            .toList(),
      );

  Map<String, dynamic> toJson() => {
        'displayName': displayName,
        'endpoint': endpoint,
        'sdkPackage': sdkPackage,
        'protocol': protocol,
        'tiers': tiers.map((t) => t.toJson()).toList(),
      };
}

/// One entry of the Command Code model catalog: gateway slug + display name.
class CommandCatalogEntry {
  const CommandCatalogEntry({
    required this.slug,
    required this.name,
    this.input = 0,
    this.output = 0,
    this.cacheRead = 0,
    this.cacheWrite = 0,
    this.monthly = 0,
    this.peakInput = 0,
    this.peakOutput = 0,
  });

  final String slug;
  final String name;

  /// Per-1M-token USD prices on the GOAT plan.
  final double input;
  final double output;
  final double cacheRead;
  final double cacheWrite;

  /// USD credit allowance embedded per model on the GOAT plan.
  final double monthly;

  /// DeepSeek peak-hour rates (0 = no peak pricing).
  final double peakInput;
  final double peakOutput;

  bool get hasPeak => peakInput > 0 || peakOutput > 0;

  factory CommandCatalogEntry.fromJson(Map<String, dynamic> json) =>
      CommandCatalogEntry(
        slug: json['slug'] as String? ?? '',
        name: json['name'] as String? ?? '',
        input: (json['input'] as num?)?.toDouble() ?? 0,
        output: (json['output'] as num?)?.toDouble() ?? 0,
        cacheRead: (json['cacheRead'] as num?)?.toDouble() ?? 0,
        cacheWrite: (json['cacheWrite'] as num?)?.toDouble() ?? 0,
        monthly: (json['monthly'] as num?)?.toDouble() ?? 0,
        peakInput: (json['peakInput'] as num?)?.toDouble() ?? 0,
        peakOutput: (json['peakOutput'] as num?)?.toDouble() ?? 0,
      );

  Map<String, dynamic> toJson() => {
        'slug': slug,
        'name': name,
        'input': input,
        'output': output,
        'cacheRead': cacheRead,
        'cacheWrite': cacheWrite,
        'monthly': monthly,
        'peakInput': peakInput,
        'peakOutput': peakOutput,
      };
}

/// One managed API user (from the core /api/users). The plaintext token is
/// only present on create/regenerate responses.
class UserView {
  const UserView({
    required this.id,
    required this.name,
    required this.enabled,
    this.createdAt,
    this.lastSeen,
    this.token,
    this.monthlyBudget = 0,
    this.rpm = 0,
    this.tpm = 0,
    this.allowedModels = const [],
    this.deniedModels = const [],
  });

  final String id;
  final String name;
  final bool enabled;
  final DateTime? createdAt;
  final DateTime? lastSeen;
  final String? token;

  /// The user's monthly spend cap in USD (0 = unlimited).
  final double monthlyBudget;

  /// The user's requests-per-minute cap (0 = unlimited).
  final int rpm;

  /// The user's tokens-per-minute cap (0 = unlimited).
  final int tpm;

  /// Models this user may use (empty = all allowed). Matched normalized
  /// (vendor prefix stripped, lowercase, non-alphanumerics removed), so a
  /// bare "deepseek-v4-flash" covers "commandcode/deepseek/deepseek-v4-flash".
  final List<String> allowedModels;

  /// Models blocked for this user regardless of [allowedModels].
  final List<String> deniedModels;

  factory UserView.fromJson(Map<String, dynamic> json) => UserView(
        id: json['id'] as String? ?? '',
        name: json['name'] as String? ?? '',
        enabled: json['enabled'] as bool? ?? true,
        createdAt: DateTime.tryParse(json['createdAt'] as String? ?? ''),
        lastSeen: DateTime.tryParse(json['lastSeen'] as String? ?? ''),
        token: json['token'] as String?,
        monthlyBudget: (json['monthlyBudget'] as num?)?.toDouble() ?? 0,
        rpm: (json['rpm'] as num?)?.toInt() ?? 0,
        tpm: (json['tpm'] as num?)?.toInt() ?? 0,
        allowedModels: (json['allowedModels'] as List?)
                ?.map((e) => e as String)
                .toList() ??
            const [],
        deniedModels: (json['deniedModels'] as List?)
                ?.map((e) => e as String)
                .toList() ??
            const [],
      );

  Map<String, dynamic> toJson() => {
        'id': id,
        'name': name,
        'enabled': enabled,
        if (createdAt != null) 'createdAt': createdAt!.toIso8601String(),
        if (lastSeen != null) 'lastSeen': lastSeen!.toIso8601String(),
        if (token != null) 'token': token,
        if (monthlyBudget > 0) 'monthlyBudget': monthlyBudget,
        if (rpm > 0) 'rpm': rpm,
        if (tpm > 0) 'tpm': tpm,
        if (allowedModels.isNotEmpty) 'allowedModels': allowedModels,
        if (deniedModels.isNotEmpty) 'deniedModels': deniedModels,
      };

  UserView copyWith({
    String? name,
    bool? enabled,
    String? token,
    double? monthlyBudget,
    int? rpm,
    int? tpm,
    List<String>? allowedModels,
    List<String>? deniedModels,
  }) =>
      UserView(
        id: id,
        name: name ?? this.name,
        enabled: enabled ?? this.enabled,
        createdAt: createdAt,
        lastSeen: lastSeen,
        token: token ?? this.token,
        monthlyBudget: monthlyBudget ?? this.monthlyBudget,
        rpm: rpm ?? this.rpm,
        tpm: tpm ?? this.tpm,
        allowedModels: allowedModels ?? this.allowedModels,
        deniedModels: deniedModels ?? this.deniedModels,
      );
}

/// Per-model usage stats (content-free).
class ModelStats {
  const ModelStats({
    this.model = '',
    this.provider = '',
    this.requests = 0,
    this.tokens = 0,
    this.tokensIn = 0,
    this.tokensOut = 0,
    this.errorRequests = 0,
    this.avgLatencyMs = 0,
    this.tps = 0,
    this.requestsPerSec = 0,
  });

  final String model;
  final String provider;
  final int requests;
  final int tokens;
  final int tokensIn;
  final int tokensOut;
  final int errorRequests;
  final double avgLatencyMs;
  final double tps;
  final double requestsPerSec;

  factory ModelStats.fromJson(Map<String, dynamic> json) => ModelStats(
        model: json['model'] as String? ?? '',
        provider: json['provider'] as String? ?? '',
        requests: json['requests'] as int? ?? 0,
        tokens: json['tokens'] as int? ?? 0,
        tokensIn: json['tokensIn'] as int? ?? 0,
        tokensOut: json['tokensOut'] as int? ?? 0,
        errorRequests: json['errorRequests'] as int? ?? 0,
        avgLatencyMs: (json['avgLatencyMs'] as num?)?.toDouble() ?? 0,
        tps: (json['tps'] as num?)?.toDouble() ?? 0,
        requestsPerSec: (json['requestsPerSec'] as num?)?.toDouble() ?? 0,
      );
}

/// Per-user usage stats (content-free).
class UserStats {
  const UserStats({
    this.userId = '',
    this.userName = '',
    this.requests = 0,
    this.tokens = 0,
    this.tokensIn = 0,
    this.tokensOut = 0,
    this.errorRequests = 0,
    this.avgLatencyMs = 0,
    this.estimatedCost = 0,
    this.monthlyBudget = 0,
    this.models = const {},
  });

  final String userId;
  final String userName;
  final int requests;
  final int tokens;
  final int tokensIn;
  final int tokensOut;
  final int errorRequests;
  final double avgLatencyMs;

  /// Summed estimated USD cost of the user's requests in the window.
  final double estimatedCost;

  /// The user's monthly spend cap in USD (0 = unlimited). Overlaid from the
  /// users registry by the core's /api/stats handler.
  final double monthlyBudget;
  final Map<String, ModelStats> models;

  factory UserStats.fromJson(Map<String, dynamic> json) => UserStats(
        userId: json['userId'] as String? ?? '',
        userName: json['userName'] as String? ?? '',
        requests: json['requests'] as int? ?? 0,
        tokens: json['tokens'] as int? ?? 0,
        tokensIn: json['tokensIn'] as int? ?? 0,
        tokensOut: json['tokensOut'] as int? ?? 0,
        errorRequests: json['errorRequests'] as int? ?? 0,
        avgLatencyMs: (json['avgLatencyMs'] as num?)?.toDouble() ?? 0,
        estimatedCost: (json['estimatedCost'] as num?)?.toDouble() ?? 0,
        monthlyBudget: (json['monthlyBudget'] as num?)?.toDouble() ?? 0,
        models: _parseModelStats(json['models']),
      );

  static Map<String, ModelStats> _parseModelStats(dynamic raw) {
    if (raw is! Map<String, dynamic>) return const {};
    return raw.map((k, v) => MapEntry(
        k, ModelStats.fromJson((v as Map<String, dynamic>?) ?? {})));
  }
}

/// Aggregated content-free usage statistics (from /api/stats).
class UsageStats {
  const UsageStats({
    this.since,
    this.totalRequests = 0,
    this.totalTokens = 0,
    this.totalTokensIn = 0,
    this.totalTokensOut = 0,
    this.errorRequests = 0,
    this.avgLatencyMs = 0,
    this.toolResultsAged = 0,
    this.toolResultBytesSaved = 0,
    this.perUser = const {},
    this.perModel = const {},
    this.perUserModel = const {},
  });

  final DateTime? since;
  final int totalRequests;
  final int totalTokens;
  final int totalTokensIn;
  final int totalTokensOut;
  final int errorRequests;
  final double avgLatencyMs;

  /// Total tool results compacted to receipts across the window (tool-result
  /// aging; 0 when disabled or nothing qualified).
  final int toolResultsAged;

  /// Estimated input bytes removed from forwarded bodies by aging.
  final int toolResultBytesSaved;

  final Map<String, UserStats> perUser;
  final Map<String, ModelStats> perModel;
  final Map<String, Map<String, ModelStats>> perUserModel;

  factory UsageStats.fromJson(Map<String, dynamic> json) => UsageStats(
        since: DateTime.tryParse(json['since'] as String? ?? ''),
        totalRequests: json['totalRequests'] as int? ?? 0,
        totalTokens: json['totalTokens'] as int? ?? 0,
        totalTokensIn: json['totalTokensIn'] as int? ?? 0,
        totalTokensOut: json['totalTokensOut'] as int? ?? 0,
        errorRequests: json['errorRequests'] as int? ?? 0,
        avgLatencyMs: (json['avgLatencyMs'] as num?)?.toDouble() ?? 0,
        toolResultsAged: json['toolResultsAged'] as int? ?? 0,
        toolResultBytesSaved: json['toolResultBytesSaved'] as int? ?? 0,
        perUser: _parseUserStats(json['perUser']),
        perModel: UserStats._parseModelStats(json['perModel']),
        perUserModel: _parsePerUserModel(json['perUserModel']),
      );

  static Map<String, UserStats> _parseUserStats(dynamic raw) {
    if (raw is! Map<String, dynamic>) return const {};
    return raw.map((k, v) => MapEntry(
        k, UserStats.fromJson((v as Map<String, dynamic>?) ?? {})));
  }

  static Map<String, Map<String, ModelStats>> _parsePerUserModel(dynamic raw) {
    if (raw is! Map<String, dynamic>) return const {};
    final out = <String, Map<String, ModelStats>>{};
    raw.forEach((uid, v) {
      if (v is Map<String, dynamic>) {
        out[uid] = v.map((k, m) => MapEntry(
            k, ModelStats.fromJson((m as Map<String, dynamic>?) ?? {})));
      }
    });
    return out;
  }
}

/// Estimates the USD cost of [tokens] for [model] from the app's price data
/// ([AppState.priceFor]), mirroring the core's per-model estimator:
/// input/1M·In + output/1M·Out + cached/1M·CacheRead. Unknown models fall
/// back to a conservative flat estimate ((input+output)/1M · $0.5). Returns 0
/// when there is nothing to charge.
double estimateCost(String model, Tokens tokens, AppState state) {
  final price = state.priceFor(model);
  final perM = 1000000.0;
  if (price == null) {
    return (tokens.input + tokens.output) / perM * 0.5;
  }
  return tokens.input / perM * price.input +
      tokens.output / perM * price.output +
      tokens.cached / perM * price.cacheRead;
}

/// Formats a money amount compactly ("$2.3", "$0.01", "$1.2K" for large
/// amounts). Used for estimated-cost and budget displays.
String formatMoney(double value) {
  if (value >= 1_000_000) return '\$${(value / 1_000_000).toStringAsFixed(2)}M';
  if (value >= 1_000) return '\$${(value / 1_000).toStringAsFixed(2)}K';
  if (value >= 100) return '\$${value.toStringAsFixed(0)}';
  if (value >= 10) return '\$${value.toStringAsFixed(1)}';
  return '\$${value.toStringAsFixed(2)}';
}

/// One time bucket of token usage for a user+model filter.
class TimeSeriesBucket {
  const TimeSeriesBucket({
    required this.time,
    this.input = 0,
    this.output = 0,
    this.cache = 0,
    this.requests = 0,
  });

  final DateTime time;
  final int input;
  final int output;
  final int cache;
  final int requests;

  factory TimeSeriesBucket.fromJson(Map<String, dynamic> json) =>
      TimeSeriesBucket(
        time: DateTime.tryParse(json['time'] as String? ?? '') ??
            DateTime.fromMillisecondsSinceEpoch(0),
        input: json['input'] as int? ?? 0,
        output: json['output'] as int? ?? 0,
        cache: json['cache'] as int? ?? 0,
        requests: json['requests'] as int? ?? 0,
      );
}

/// Per-user token usage over time (from /api/stats/timeseries).
class UserTimeSeries {
  const UserTimeSeries({
    this.userId = '',
    this.userName = '',
    this.models = const [],
    this.buckets = const [],
  });

  final String userId;
  final String userName;
  final List<String> models;
  final List<TimeSeriesBucket> buckets;

  factory UserTimeSeries.fromJson(Map<String, dynamic> json) => UserTimeSeries(
        userId: json['userId'] as String? ?? '',
        userName: json['userName'] as String? ?? '',
        models:
            (json['models'] as List? ?? []).map((e) => e.toString()).toList(),
        buckets: (json['buckets'] as List? ?? [])
            .whereType<Map<String, dynamic>>()
            .map(TimeSeriesBucket.fromJson)
            .toList(),
      );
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
    required this.models,    this.modelProtocols = const {},
    this.prices = const {},
    this.modelCatalog = const {},
    this.commandCatalog = const [],
    this.users = const [],
    this.metricsPath = '/api/metrics',
    this.visionModels = const {},
    this.visionBridge = const VisionBridgeSettings(),
    this.vpn = const {},
  });

  final String version;
  final DateTime time;
  final AppSettings settings;
  final RoutingState routing;
  final List<AccountView> accounts;
  final List<RequestRecord> requests;
  final List<String> models;

  /// Managed API users (from the core /api/users). Empty list when user
  /// management is disabled or absent from the state snapshot.
  final List<UserView> users;

  /// Model id → upstream protocol ("responses" | "chat" | "messages"),
  /// shipped by the core's /api/state. Parsed defensively: missing field or
  /// non-object values yield an empty map (fall back to "chat").
  final Map<String, String> modelProtocols;

  /// Model id → built-in price row (Section 12 of ARCHITECTURE.md), shipped
  /// by the core's /api/state. Only models with documented prices appear;
  /// unpriced catalog models render "—". Missing field → empty map
  /// (wire-compat with older cores).
  final Map<String, ModelPrice> prices;

  /// Model id → docs-derived catalog entry (opencode.ai/docs/go): display
  /// name, endpoint, SDK package, protocol and all price tiers. Missing field
  /// → empty map (wire-compat with older cores); the app falls back to
  /// `prices` / `modelProtocols`.
  final Map<String, ModelCatalogEntry> modelCatalog;

  /// Full Command Code model catalog (slug → display name), shipped by the
  /// core's /api/state. Missing field → empty list (wire-compat with older
  /// cores).
  final List<CommandCatalogEntry> commandCatalog;

  /// Prometheus metrics endpoint path on the admin port (M3). The full URL is
  /// built by the UI as `http://127.0.0.1:<adminPort><metricsPath>?token=…`.
  /// The core never ships the admin token in the state snapshot.
  final String metricsPath;

  /// Normalized bare model id → vision-capable ("can this model see images"),
  /// merged from both providers by the core's /api/state (R6.2). A model
  /// missing from the map is treated as text-only. Missing field → empty map
  /// (wire-compat with older cores).
  final Map<String, bool> visionModels;

  /// The resolved vision bridge snapshot from /api/state: enabled + engine +
  /// effort + local. The per-model capability lives in [visionModels].
  final VisionBridgeSettings visionBridge;

  /// True when the vision bridge is enabled and [model] (matched by
  /// normalized bare name) is NOT vision-capable — i.e. images sent to it get
  /// read by a vision engine and replaced with a text transcript.
  bool bridgedModel(String model) {
    if (!visionBridge.enabled) return false;
    return visionModels[normalizeModelName(model)] != true;
  }

  /// The price row for [model], or null when the model has no documented
  /// price. For Command Code slugs ("deepseek/deepseek-v4-flash") the GOAT
  /// catalog price wins; otherwise the docs catalog's first/default tier
  /// wins, then the shipped flat table.
  ModelPrice? priceFor(String model) {
    // Command Code slug → GOAT plan price.
    if (model.contains('/') && model.startsWith('commandcode/') == false) {
      final cc = commandPriceFor(model);
      if (cc != null) return cc;
    }
    final entry = modelCatalog[model];
    if (entry != null && entry.tiers.isNotEmpty) {
      final t = entry.tiers.first;
      return ModelPrice(
        model: model,
        input: t.input,
        output: t.output,
        cacheRead: t.cacheRead,
        cacheWrite: t.cacheWrite,
        u: t.u,
      );
    }
    final direct = prices[model];
    if (direct != null) return direct;
    // Command Code slugs carry a vendor prefix: strip it and look up the
    // shared price table (the OpenCode catalog uses the bare id).
    if (model.contains('/')) {
      final bare = model.substring(model.indexOf('/') + 1);
      final viaBare = prices[bare];
      if (viaBare != null) {
        return ModelPrice(
          model: model,
          input: viaBare.input,
          output: viaBare.output,
          cacheRead: viaBare.cacheRead,
          cacheWrite: viaBare.cacheWrite,
          u: viaBare.u,
        );
      }
    }
    return null;
  }

  /// Display name for a Command Code slug from the provider catalog, or the
  /// slug itself when unknown.
  String commandNameFor(String slug) {
    for (final e in commandCatalog) {
      if (e.slug == slug) return e.name;
    }
    return slug;
  }

  /// The Command Code catalog entry for a slug, or null when unknown.
  CommandCatalogEntry? commandEntryFor(String slug) {
    for (final e in commandCatalog) {
      if (e.slug == slug) return e;
    }
    return null;
  }

  /// The Command Code model slugs in catalog order.
  List<String> get commandModelSlugs =>
      [for (final e in commandCatalog) e.slug];

  /// The Command Code GOAT price for a slug as a [ModelPrice] (with the
  /// embedded monthly allowance), or null when the slug is unknown.
  ModelPrice? commandPriceFor(String slug) {
    final e = commandEntryFor(slug);
    if (e == null || (e.input <= 0 && e.output <= 0)) return null;
    return ModelPrice(
      model: slug,
      input: e.input,
      output: e.output,
      cacheRead: e.cacheRead,
      cacheWrite: e.cacheWrite,
      u: e.monthly,
    );
  }

  /// The bare model id for a Command Code slug ("deepseek/deepseek-v4-flash"
  /// → "deepseek-v4-flash") used to match the OpenCode catalog.
  String bareModelFor(String slug) {
    final idx = slug.indexOf('/');
    return idx < 0 ? slug : slug.substring(idx + 1);
  }

  /// Maps an OpenCode model id to its matching Command Code slug by
  /// normalized name, or null when no Command Code model corresponds.
  ///
  /// Normalization ignores case, dashes, spaces, dots, vendor prefixes and
  /// any non-alphanumeric character, so "deepseek-v4-flash" matches
  /// "deepseek/deepseek-v4-flash", "GPT 5.6 Luna" matches "gpt-5.6-luna", and
  /// "mimo-v2.5" matches "xiaomi/mimo-v2.5". Returns the first Command Code
  /// catalog entry whose normalized name equals the OpenCode model's.
  String? commandSlugForOpen(String openModel) {
    final target = normalizeModelName(openModel);
    for (final e in commandCatalog) {
      if (normalizeModelName(e.slug) == target) return e.slug;
    }
    return null;
  }

  /// Maps a Command Code slug to its matching OpenCode model id by
  /// normalized name, or null when no OpenCode model corresponds.
  String? openModelForCommand(String slug) {
    final target = normalizeModelName(slug);
    for (final m in models) {
      if (normalizeModelName(m) == target) return m;
    }
    return null;
  }

  /// Resolves the upstream protocol for [model], defaulting to "chat" for
  /// unknown / uncatalogued models (ARCHITECTURE.md §2.1). The docs catalog
  /// wins when present.
  String protocolFor(String model) =>
      modelCatalog[model]?.protocol.isNotEmpty == true
          ? modelCatalog[model]!.protocol
          : (modelProtocols[model] ?? 'chat');

  /// The docs-derived catalog entry for [model], or null when absent.
  ModelCatalogEntry? catalogFor(String model) => modelCatalog[model];

  /// The AI SDK package for [model] (e.g. "@ai-sdk/openai-compatible"), or
  /// null when the docs catalog has none.
  String? sdkPackageFor(String model) =>
      modelCatalog[model]?.sdkPackage.isNotEmpty == true
          ? modelCatalog[model]!.sdkPackage
          : null;

  /// Per-account (T7) + legacy per-provider VPN egress status map, keyed by
  /// account ID (e.g. "acct-xxx" → {egressIp, connected, enabled, error}) with
  /// fallback provider-wire keys for old cores. Mirrors /api/state top-level
  /// "vpn" from admin vpnStatus().
  final Map<String, dynamic> vpn;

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
        prices: _parsePrices(json['prices']),
        modelCatalog: _parseCatalog(json['modelCatalog']),
        commandCatalog: (json['commandCatalog'] as List? ?? [])
            .whereType<Map<String, dynamic>>()
            .map(CommandCatalogEntry.fromJson)
            .toList(),
        users: (json['users'] as List? ?? [])
            .whereType<Map<String, dynamic>>()
            .map(UserView.fromJson)
            .toList(),
        metricsPath: json['metricsPath'] as String? ?? '/api/metrics',
        visionModels: _parseVisionModels(json['visionModels']),
        visionBridge: json['visionBridge'] is Map<String, dynamic>
            ? VisionBridgeSettings.fromJson(
                json['visionBridge'] as Map<String, dynamic>)
            : const VisionBridgeSettings(),
        vpn: (json['vpn'] as Map? ?? {}).map((k, v) => MapEntry(k.toString(), v)),
      );

  static Map<String, String> _parseProtocols(dynamic raw) {
    if (raw is! Map<String, dynamic>) return const {};
    return raw.map((k, v) => MapEntry(k, v.toString()));
  }

  static Map<String, bool> _parseVisionModels(dynamic raw) {
    if (raw is! Map<String, dynamic>) return const {};
    return raw.map((k, v) => MapEntry(k, v == true));
  }

  static Map<String, ModelPrice> _parsePrices(dynamic raw) {
    if (raw is! Map<String, dynamic>) return const {};
    final out = <String, ModelPrice>{};
    raw.forEach((model, v) {
      if (v is Map<String, dynamic>) {
        out[model] = ModelPrice.fromJson(model, v);
      }
    });
    return out;
  }

  static Map<String, ModelCatalogEntry> _parseCatalog(dynamic raw) {
    if (raw is! Map<String, dynamic>) return const {};
    final out = <String, ModelCatalogEntry>{};
    raw.forEach((model, v) {
      if (v is Map<String, dynamic>) {
        out[model] = ModelCatalogEntry.fromJson(v);
      }
    });
    return out;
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
        'prices': prices.map((k, v) => MapEntry(k, v.toJson())),
        'modelCatalog': modelCatalog.map((k, v) => MapEntry(k, v.toJson())),
        'commandCatalog': commandCatalog.map((e) => e.toJson()).toList(),
        'users': users.map((e) => e.toJson()).toList(),
        'metricsPath': metricsPath,
        if (visionModels.isNotEmpty)
          'visionModels': visionModels,
        if (visionBridge.enabled || visionBridge.engine.isNotEmpty ||
            visionBridge.effort.isNotEmpty || visionBridge.local?.isSet == true)
          'visionBridge': visionBridge.toJson(),
        if (vpn.isNotEmpty) 'vpn': vpn,
      };

  AccountView? accountById(String id) {
    for (final a in accounts) {
      if (a.id == id) return a;
    }
    return null;
  }

  UserView? userById(String id) {
    for (final u in users) {
      if (u.id == id) return u;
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
    Map<String, ModelPrice>? prices,
    Map<String, ModelCatalogEntry>? modelCatalog,
    List<CommandCatalogEntry>? commandCatalog,
    List<UserView>? users,
    String? metricsPath,
    Map<String, bool>? visionModels,
    VisionBridgeSettings? visionBridge,
    Map<String, dynamic>? vpn,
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
        prices: prices ?? this.prices,
        modelCatalog: modelCatalog ?? this.modelCatalog,
        commandCatalog: commandCatalog ?? this.commandCatalog,
        users: users ?? this.users,
        metricsPath: metricsPath ?? this.metricsPath,
        visionModels: visionModels ?? this.visionModels,
        visionBridge: visionBridge ?? this.visionBridge,
        vpn: vpn ?? this.vpn,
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
