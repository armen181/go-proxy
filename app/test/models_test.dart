import 'package:flutter_test/flutter_test.dart';
import 'package:goproxy_app/core/models.dart';

void main() {
  group('AppState.fromJson (core /api/state shape)', () {
    test('parses a full snapshot', () {
      final json = {
        'version': 'dev',
        'time': '2026-08-16T12:00:00Z',
        'settings': {
          'proxyPort': 4880,
          'adminPort': 4881,
          'switchThreshold': 0.98,
          'pollIntervalSec': 60,
          'autostart': false,
          'proxyTokenSet': true,
        },
        'routing': {
          'rules': [
            {'model': 'kimi-k3', 'chain': ['acct-1', 'acct-2']},
            {'model': '*', 'chain': ['acct-1']},
          ],
          'order': ['acct-1', 'acct-2'],
          'preferred': 'acct-1',
          'paused': false,
          'threshold': 0.98,
        },
        'accounts': [
          {
            'id': 'acct-1',
            'name': 'Work',
            'keyMasked': 'sk_…abcd',
            'enabled': true,
            'state': 'ok',
            'quota': {
              'rolling': {'status': 'ok', 'percent': 43, 'resetsAt': '2026-08-16T16:47:46Z'},
              'weekly': {'status': 'ok', 'percent': 26, 'resetsAt': '2026-08-17T00:00:00Z'},
              'monthly': {'status': 'ok', 'percent': 92, 'resetsAt': '2026-08-25T12:53:38Z'},
            },
            'cooldownUntil': '0001-01-01T00:00:00Z',
            'cooldownLimit': '',
            'invalid': false,
          },
          {
            'id': 'acct-2',
            'name': 'Personal',
            'keyMasked': 'sk_…wxyz',
            'enabled': true,
            'state': 'rate-limited',
            'quota': {
              'rolling': {'status': 'rate-limited', 'percent': 100, 'resetsAt': '2026-08-25T12:53:38Z'},
              'weekly': {'status': 'rate-limited', 'percent': 100, 'resetsAt': '2026-08-25T12:53:38Z'},
              'monthly': {'status': 'rate-limited', 'percent': 100, 'resetsAt': '2026-08-25T12:53:38Z'},
            },
            'cooldownUntil': '2026-08-25T12:53:38Z',
            'cooldownLimit': 'monthly',
            'invalid': false,
          },
        ],
        'requests': [
          {
            'time': '2026-08-16T11:59:00Z',
            'model': 'kimi-k3',
            'accountId': 'acct-1',
            'status': 200,
            'latencyMs': 2100,
            'tokens': {'input': 100, 'output': 1104, 'total': 1204},
          },
        ],
        'models': ['kimi-k3', 'grok-4.5'],
      };

      final state = AppState.fromJson(json);

      expect(state.version, 'dev');
      expect(state.settings.proxyPort, 4880);
      expect(state.settings.switchThreshold, 0.98);
      expect(state.routing.rules, hasLength(2));
      expect(state.routing.preferred, 'acct-1');
      expect(state.accounts, hasLength(2));

      final work = state.accounts.first;
      expect(work.quota.rolling.percent, 43);
      expect(work.rateLimited, isFalse);
      expect(work.isPreferred('acct-1'), isTrue);

      final personal = state.accounts.last;
      expect(personal.rateLimited, isTrue);
      expect(personal.cooldownLimit, 'monthly');

      expect(state.requests, hasLength(1));
      expect(state.requests.first.tokens?.sum, 1204);
      expect(state.requests.first.ok, isTrue);

      expect(state.models, contains('kimi-k3'));
    });

    test('rateLimited flag on quota', () {
      final w = QuotaWindow.fromJson({'status': 'rate-limited', 'percent': 100, 'resetsAt': '2026-08-25T00:00:00Z'});
      expect(w.rateLimited, isTrue);
      // 99% is merely near-limit; only ≥100% or the status counts as hard.
      final ok = QuotaWindow.fromJson({'status': 'ok', 'percent': 99, 'resetsAt': '2026-08-25T00:00:00Z'});
      expect(ok.rateLimited, isFalse);
      final full = QuotaWindow.fromJson({'status': 'ok', 'percent': 100, 'resetsAt': '2026-08-25T00:00:00Z'});
      expect(full.rateLimited, isTrue);
    });
  });

  group('AdminEvent payload', () {
    test('request.done carries a RequestRecord', () {
      final event = AdminEvent(AdminEvent.requestDone, {
        'type': 'request.done',
        'time': '2026-08-16T12:00:00Z',
        'accountId': 'acct-1',
        'request': {
          'time': '2026-08-16T12:00:00Z',
          'model': 'kimi-k3',
          'accountId': 'acct-1',
          'status': 429,
          'latencyMs': 500,
          'error': 'Monthly usage limit reached.',
        },
      });
      final req = RequestRecord.fromJson(event.map!['request'] as Map<String, dynamic>);
      expect(req.model, 'kimi-k3');
      expect(req.ok, isFalse);
      expect(req.status, 429);
    });
  });

  group('AppState.modelProtocols (M6)', () {
    test('parses the protocol map and defaults unknown models to chat', () {
      final json = {
        'version': 'dev',
        'settings': {
          'proxyPort': 4880,
          'adminPort': 4881,
          'switchThreshold': 0.98,
          'pollIntervalSec': 60,
          'autostart': false,
        },
        'routing': {'rules': [], 'order': [], 'preferred': '', 'paused': false, 'threshold': 0.98},
        'accounts': [],
        'requests': [],
        'models': ['grok-4.5', 'minimax-m3', 'kimi-k3', 'future-model-9'],
        'modelProtocols': {
          'grok-4.5': 'responses',
          'minimax-m3': 'messages',
          'kimi-k3': 'chat',
        },
      };
      final state = AppState.fromJson(json);
      expect(state.modelProtocols['grok-4.5'], 'responses');
      expect(state.protocolFor('minimax-m3'), 'messages');
      expect(state.protocolFor('kimi-k3'), 'chat');
      // Unknown / uncatalogued model falls back to chat.
      expect(state.protocolFor('future-model-9'), 'chat');
      expect(state.protocolFor(''), 'chat');
    });

    test('missing modelProtocols field yields an empty map (defensive)', () {
      final json = {
        'version': 'dev',
        'settings': {
          'proxyPort': 4880,
          'adminPort': 4881,
          'switchThreshold': 0.98,
          'pollIntervalSec': 60,
          'autostart': false,
        },
        'routing': {'rules': [], 'order': [], 'preferred': '', 'paused': false, 'threshold': 0.98},
        'accounts': [],
        'requests': [],
        'models': ['kimi-k3'],
      };
      final state = AppState.fromJson(json);
      expect(state.modelProtocols, isEmpty);
      expect(state.protocolFor('kimi-k3'), 'chat');
    });

    test('non-object modelProtocols (null / list) is parsed as empty map', () {
      final json = {
        'version': 'dev',
        'settings': {
          'proxyPort': 4880,
          'adminPort': 4881,
          'switchThreshold': 0.98,
          'pollIntervalSec': 60,
          'autostart': false,
        },
        'routing': {'rules': [], 'order': [], 'preferred': '', 'paused': false, 'threshold': 0.98},
        'accounts': [],
        'requests': [],
        'models': ['kimi-k3'],
        'modelProtocols': null,
      };
      final state = AppState.fromJson(json);
      expect(state.modelProtocols, isEmpty);
      expect(state.protocolFor('kimi-k3'), 'chat');
    });
  });

  group('AppState.prices (Models tab)', () {
    test('parses the price table with all documented fields', () {
      final json = {
        'version': 'dev',
        'settings': {
          'proxyPort': 4880,
          'adminPort': 4881,
          'switchThreshold': 0.98,
          'pollIntervalSec': 60,
          'autostart': false,
        },
        'routing': {'rules': [], 'order': [], 'preferred': '', 'paused': false, 'threshold': 0.98},
        'accounts': [],
        'requests': [],
        'models': ['grok-4.5', 'qwen3.5-plus'],
        'prices': {
          'grok-4.5': {'in': 2.00, 'out': 6.00, 'cacheRead': 0.30, 'cacheWrite': 0, 'u': 15},
          'qwen3.8-max': {'in': 2.00, 'out': 6.00, 'cacheRead': 0.25, 'cacheWrite': 2.50, 'u': 15},
        },
      };
      final state = AppState.fromJson(json);

      final grok = state.priceFor('grok-4.5');
      expect(grok, isNotNull);
      expect(grok!.model, 'grok-4.5');
      expect(grok.input, 2.00);
      expect(grok.output, 6.00);
      expect(grok.cacheRead, 0.30);
      expect(grok.cacheWrite, 0);
      expect(grok.u, 15);

      // A priced-but-absent catalog model is still in the map.
      final qwen = state.priceFor('qwen3.8-max');
      expect(qwen, isNotNull);
      expect(qwen!.cacheWrite, 2.50);

      // Unpriced catalog model → null → UI renders "—".
      expect(state.priceFor('qwen3.5-plus'), isNull);
    });

    test('missing prices field yields an empty map (wire-compat)', () {
      final json = {
        'version': 'dev',
        'settings': {
          'proxyPort': 4880,
          'adminPort': 4881,
          'switchThreshold': 0.98,
          'pollIntervalSec': 60,
          'autostart': false,
        },
        'routing': {'rules': [], 'order': [], 'preferred': '', 'paused': false, 'threshold': 0.98},
        'accounts': [],
        'requests': [],
        'models': ['grok-4.5'],
      };
      final state = AppState.fromJson(json);
      expect(state.prices, isEmpty);
      expect(state.priceFor('grok-4.5'), isNull);
    });

    test('non-object prices (null) is parsed as empty map', () {
      final json = {
        'version': 'dev',
        'settings': {
          'proxyPort': 4880,
          'adminPort': 4881,
          'switchThreshold': 0.98,
          'pollIntervalSec': 60,
          'autostart': false,
        },
        'routing': {'rules': [], 'order': [], 'preferred': '', 'paused': false, 'threshold': 0.98},
        'accounts': [],
        'requests': [],
        'models': ['grok-4.5'],
        'prices': null,
      };
      final state = AppState.fromJson(json);
      expect(state.prices, isEmpty);
    });

    test('toJson round-trips prices', () {
      final json = {
        'version': 'dev',
        'settings': {
          'proxyPort': 4880,
          'adminPort': 4881,
          'switchThreshold': 0.98,
          'pollIntervalSec': 60,
          'autostart': false,
        },
        'routing': {'rules': [], 'order': [], 'preferred': '', 'paused': false, 'threshold': 0.98},
        'accounts': [],
        'requests': [],
        'models': ['grok-4.5'],
        'prices': {
          'grok-4.5': {'in': 2.00, 'out': 6.00, 'cacheRead': 0.30, 'cacheWrite': 0, 'u': 15},
        },
      };
      final state = AppState.fromJson(json);
      final rt = AppState.fromJson(state.toJson());
      expect(rt.priceFor('grok-4.5')!.u, 15);
    });
  });

  group('AppState.modelCatalog (docs-derived catalog)', () {
    test('parses modelCatalog with displayName, sdk, protocol and tiers', () {
      final json = {
        'version': 'dev',
        'settings': {
          'proxyPort': 4880,
          'adminPort': 4881,
          'switchThreshold': 0.98,
          'pollIntervalSec': 60,
          'autostart': false,
        },
        'routing': {'rules': [], 'order': [], 'preferred': '', 'paused': false, 'threshold': 0.98},
        'accounts': [],
        'requests': [],
        'models': ['deepseek-v4-flash', 'grok-4.5'],
        'modelCatalog': {
          'deepseek-v4-flash': {
            'displayName': 'DeepSeek V4 Flash',
            'endpoint': 'https://opencode.ai/zen/go/v1/chat/completions',
            'sdkPackage': '@ai-sdk/openai-compatible',
            'protocol': 'chat',
            'tiers': [
              {'label': 'Off-Peak', 'in': 0.22, 'out': 0.66, 'cacheRead': 0.007, 'cacheWrite': 0, 'u': 15},
              {'label': 'Peak', 'in': 0.44, 'out': 1.32, 'cacheRead': 0.014, 'cacheWrite': 0, 'u': 15},
            ],
          },
          'grok-4.5': {
            'displayName': 'Grok 4.5',
            'endpoint': 'https://opencode.ai/zen/go/v1/responses',
            'sdkPackage': '@ai-sdk/openai',
            'protocol': 'responses',
            'tiers': [
              {'label': '', 'in': 2.0, 'out': 6.0, 'cacheRead': 0.3, 'cacheWrite': 0, 'u': 15},
            ],
          },
        },
      };
      final state = AppState.fromJson(json);

      final flash = state.catalogFor('deepseek-v4-flash');
      expect(flash, isNotNull);
      expect(flash!.displayName, 'DeepSeek V4 Flash');
      expect(flash.sdkPackage, '@ai-sdk/openai-compatible');
      expect(flash.protocol, 'chat');
      expect(flash.endpoint, contains('/v1/chat/completions'));
      expect(flash.tiers, hasLength(2));
      expect(flash.tiers.first.label, 'Off-Peak');
      expect(flash.tiers.first.input, 0.22);
      expect(flash.tiers.last.label, 'Peak');
      expect(flash.tiers.last.output, 1.32);
      expect(flash.hasTiers, isTrue);

      // priceFor returns the FIRST tier as the flat row.
      final price = state.priceFor('deepseek-v4-flash');
      expect(price, isNotNull);
      expect(price!.input, 0.22);
      expect(price.output, 0.66);
      expect(price.cacheRead, 0.007);
      expect(price.u, 15);

      // protocolFor prefers the docs protocol.
      expect(state.protocolFor('grok-4.5'), 'responses');
      expect(state.sdkPackageFor('grok-4.5'), '@ai-sdk/openai');
      // Unknown model → null catalog, chat protocol.
      expect(state.catalogFor('unknown'), isNull);
      expect(state.protocolFor('unknown'), 'chat');
      expect(state.sdkPackageFor('unknown'), isNull);
    });

    test('flat prices fall back when modelCatalog is absent (wire-compat)', () {
      final json = {
        'version': 'dev',
        'settings': {
          'proxyPort': 4880,
          'adminPort': 4881,
          'switchThreshold': 0.98,
          'pollIntervalSec': 60,
          'autostart': false,
        },
        'routing': {'rules': [], 'order': [], 'preferred': '', 'paused': false, 'threshold': 0.98},
        'accounts': [],
        'requests': [],
        'models': ['grok-4.5'],
        'prices': {'grok-4.5': {'in': 2.0, 'out': 6.0, 'cacheRead': 0.3, 'cacheWrite': 0, 'u': 15}},
        'modelProtocols': {'grok-4.5': 'responses'},
      };
      final state = AppState.fromJson(json);
      expect(state.modelCatalog, isEmpty);
      expect(state.catalogFor('grok-4.5'), isNull);
      // Falls back to the flat table + protocol map.
      expect(state.priceFor('grok-4.5')!.input, 2.0);
      expect(state.protocolFor('grok-4.5'), 'responses');
      expect(state.sdkPackageFor('grok-4.5'), isNull);
    });

    test('non-object modelCatalog (null / list) is parsed as empty map', () {
      final json = {
        'version': 'dev',
        'settings': {
          'proxyPort': 4880,
          'adminPort': 4881,
          'switchThreshold': 0.98,
          'pollIntervalSec': 60,
          'autostart': false,
        },
        'routing': {'rules': [], 'order': [], 'preferred': '', 'paused': false, 'threshold': 0.98},
        'accounts': [],
        'requests': [],
        'models': ['grok-4.5'],
        'modelCatalog': null,
      };
      final state = AppState.fromJson(json);
      expect(state.modelCatalog, isEmpty);
    });

    test('toJson round-trips modelCatalog with tiers', () {
      final json = {
        'version': 'dev',
        'settings': {
          'proxyPort': 4880,
          'adminPort': 4881,
          'switchThreshold': 0.98,
          'pollIntervalSec': 60,
          'autostart': false,
        },
        'routing': {'rules': [], 'order': [], 'preferred': '', 'paused': false, 'threshold': 0.98},
        'accounts': [],
        'requests': [],
        'models': ['deepseek-v4-flash'],
        'modelCatalog': {
          'deepseek-v4-flash': {
            'displayName': 'DeepSeek V4 Flash',
            'endpoint': 'https://opencode.ai/zen/go/v1/chat/completions',
            'sdkPackage': '@ai-sdk/openai-compatible',
            'protocol': 'chat',
            'tiers': [
              {'label': 'Peak', 'in': 0.44, 'out': 1.32, 'cacheRead': 0.014, 'cacheWrite': 0, 'u': 15},
            ],
          },
        },
      };
      final state = AppState.fromJson(json);
      final rt = AppState.fromJson(state.toJson());
      expect(rt.catalogFor('deepseek-v4-flash')!.tiers.single.label, 'Peak');
    });
  });

  group('AppSettings.notifications (M6)', () {
    test('defaults to true when absent (wire-compat)', () {
      final s = AppSettings.fromJson({
        'proxyPort': 4880,
        'adminPort': 4881,
        'switchThreshold': 0.98,
        'pollIntervalSec': 60,
        'autostart': false,
      });
      expect(s.notifications, isTrue);
    });

    test('explicit false is honored', () {
      final s = AppSettings.fromJson({
        'proxyPort': 4880,
        'adminPort': 4881,
        'switchThreshold': 0.98,
        'pollIntervalSec': 60,
        'autostart': false,
        'notifications': false,
      });
      expect(s.notifications, isFalse);
    });

    test('toJson round-trips the toggle', () {
      const s = AppSettings(
        proxyPort: 4880,
        adminPort: 4881,
        switchThreshold: 0.98,
        pollIntervalSec: 60,
        autostart: false,
        notifications: false,
      );
      final json = s.toJson();
      expect(json['notifications'], isFalse);
      expect(AppSettings.fromJson(json).notifications, isFalse);
    });
  });

  group('AccountView.provider (core provider field)', () {
    test('defaults to opencode when absent', () {
      final a = AccountView.fromJson({
        'id': 'a1',
        'name': 'Work',
        'keyMasked': 'sk_…abcd',
        'enabled': true,
        'state': 'ok',
        'quota': {
          'rolling': {'status': 'ok', 'percent': 0, 'resetsAt': '2026-08-16T00:00:00Z'},
          'weekly': {'status': 'ok', 'percent': 0, 'resetsAt': '2026-08-16T00:00:00Z'},
          'monthly': {'status': 'ok', 'percent': 0, 'resetsAt': '2026-08-16T00:00:00Z'},
        },
      });
      expect(a.provider, ProviderKind.opencode);
      expect(a.provider.label, 'OpenCode Go');
    });

    test('parses commandcode', () {
      final a = AccountView.fromJson({
        'id': 'a2',
        'name': 'CC',
        'keyMasked': 'cc_…wxyz',
        'enabled': true,
        'provider': 'commandcode',
        'state': 'ok',
        'quota': {
          'rolling': {'status': 'ok', 'percent': 0, 'resetsAt': '2026-08-16T00:00:00Z'},
          'weekly': {'status': 'ok', 'percent': 0, 'resetsAt': '2026-08-16T00:00:00Z'},
          'monthly': {'status': 'ok', 'percent': 0, 'resetsAt': '2026-08-16T00:00:00Z'},
        },
      });
      expect(a.provider, ProviderKind.commandcode);
      expect(a.provider.label, 'Command Code');
      // Round-trip through toJson.
      expect(a.toJson()['provider'], 'commandcode');
    });
  });

  group('AppState CommandCode price resolution', () {
    test('priceFor prefers the GOAT catalog price for a Command Code slug', () {
      final state = AppState(
        version: 'dev',
        time: DateTime.now(),
        settings: const AppSettings(
          proxyPort: 4880,
          adminPort: 4881,
          switchThreshold: 0.98,
          pollIntervalSec: 60,
          autostart: false,
        ),
        routing: const RoutingState(
          rules: [], order: [], preferred: '', paused: false, threshold: 0.98),
        accounts: const [],
        requests: const [],
        models: const ['deepseek-v4-flash'],
        modelProtocols: const {},
        prices: const {
          'deepseek-v4-flash': ModelPrice(
              model: 'deepseek-v4-flash',
              input: 0.14,
              output: 0.28,
              cacheRead: 0.0028,
              cacheWrite: 0,
              u: 60),
        },
        modelCatalog: const {},
        commandCatalog: const [
          CommandCatalogEntry(
            slug: 'deepseek/deepseek-v4-flash',
            name: 'DeepSeek V4 Flash',
            input: 0.22,
            output: 0.66,
            cacheRead: 0.007,
            monthly: 60,
            peakInput: 0.44,
            peakOutput: 1.32,
          ),
        ],
      );

      // GOAT catalog price wins over the shared flat table.
      final p = state.priceFor('deepseek/deepseek-v4-flash');
      expect(p, isNotNull);
      expect(p!.input, 0.22);
      expect(p.output, 0.66);
      expect(p.u, 60);

      // commandPriceFor returns the same row.
      final cp = state.commandPriceFor('deepseek/deepseek-v4-flash');
      expect(cp!.input, 0.22);
      expect(cp.u, 60);

      // Peak fields surfaced on the entry.
      final e = state.commandEntryFor('deepseek/deepseek-v4-flash')!;
      expect(e.hasPeak, isTrue);
      expect(e.peakInput, 0.44);

      // Unknown slug → null.
      expect(state.priceFor('nope/unknown'), isNull);

      // Catalog name resolution.
      expect(state.commandNameFor('deepseek/deepseek-v4-flash'), 'DeepSeek V4 Flash');
      expect(state.commandNameFor('unknown/slug'), 'unknown/slug');
      expect(state.commandModelSlugs, ['deepseek/deepseek-v4-flash']);
    });

    test('fromJson parses commandCatalog', () {
      final state = AppState.fromJson({
        'version': 'dev',
        'time': '2026-08-16T12:00:00Z',
        'settings': {
          'proxyPort': 4880,
          'adminPort': 4881,
          'switchThreshold': 0.98,
          'pollIntervalSec': 60,
          'autostart': false,
        },
        'routing': {
          'rules': [], 'order': [], 'preferred': '', 'paused': false,
          'threshold': 0.98,
        },
        'accounts': [],
        'requests': [],
        'models': [],
        'commandCatalog': [
          {'slug': 'xai/grok-4.5', 'name': 'Grok 4.5'},
        ],
      });
      expect(state.commandCatalog.length, 1);
      expect(state.commandCatalog.first.slug, 'xai/grok-4.5');
      expect(state.commandCatalog.first.name, 'Grok 4.5');
    });
  });

  group('normalizeModelName (cross-provider matching)', () {
    test('ignores case, dashes, spaces, dots and vendor prefixes', () {
      expect(normalizeModelName('deepseek-v4-flash'), 'deepseekv4flash');
      expect(normalizeModelName('deepseek/deepseek-v4-flash'), 'deepseekv4flash');
      expect(normalizeModelName('DeepSeek V4 Flash'), 'deepseekv4flash');
      expect(normalizeModelName('DeepSeek-V4.Flash'), 'deepseekv4flash');
      expect(normalizeModelName('grok-4.5'), 'grok45');
      expect(normalizeModelName('xai/grok-4.5'), 'grok45');
      expect(normalizeModelName('gpt-5.6-luna'), 'gpt56luna');
      expect(normalizeModelName('GPT 5.6 Luna'), 'gpt56luna');
      expect(normalizeModelName('mimo-v2.5'), 'mimov25');
      expect(normalizeModelName('xiaomi/mimo-v2.5'), 'mimov25');
    });
  });

  group('AppState cross-provider model matching', () {
    test('commandSlugForOpen matches despite naming differences', () {
      final state = AppState(
        version: 'dev',
        time: DateTime.now(),
        settings: const AppSettings(
          proxyPort: 4880,
          adminPort: 4881,
          switchThreshold: 0.98,
          pollIntervalSec: 60,
          autostart: false,
        ),
        routing: const RoutingState(
          rules: [], order: [], preferred: '', paused: false, threshold: 0.98),
        accounts: const [],
        requests: const [],
        models: const ['deepseek-v4-flash', 'grok-4.5', 'hy3'],
        modelProtocols: const {},
        prices: const {},
        modelCatalog: const {},
        commandCatalog: const [
          CommandCatalogEntry(slug: 'deepseek/deepseek-v4-flash', name: 'DeepSeek V4 Flash'),
          CommandCatalogEntry(slug: 'xai/grok-4.5', name: 'Grok 4.5'),
          CommandCatalogEntry(slug: 'tencent/hy3', name: 'Tencent Hy3'),
          CommandCatalogEntry(slug: 'google/gemini-3.7-flash', name: 'Gemini 3.7 Flash'),
        ],
      );

      expect(state.commandSlugForOpen('deepseek-v4-flash'), 'deepseek/deepseek-v4-flash');
      expect(state.commandSlugForOpen('grok-4.5'), 'xai/grok-4.5');
      expect(state.commandSlugForOpen('hy3'), 'tencent/hy3');
      // gemini exists in the CC catalog but not in the opencode test list.
      expect(state.commandSlugForOpen('gemini-3.7-flash'), 'google/gemini-3.7-flash');
      // openModelForCommand only matches when the opencode side has the model.
      expect(state.openModelForCommand('tencent/hy3'), 'hy3');
      expect(state.openModelForCommand('google/gemini-3.7-flash'), isNull);
    });
  });

}
