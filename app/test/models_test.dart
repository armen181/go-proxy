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

  group('RequestRecord M2 fields (capture/replay/mirror)', () {
    test('parses id, captured, replayId, mirrored from JSON', () {
      final r = RequestRecord.fromJson({
        'time': '2026-08-16T12:00:00Z',
        'model': 'kimi-k3',
        'accountId': 'acct-1',
        'status': 200,
        'latencyMs': 10,
        'id': 'req-1',
        'captured': true,
        'replayId': 'orig-0',
        'mirrored': true,
      });
      expect(r.id, 'req-1');
      expect(r.captured, isTrue);
      expect(r.replayId, 'orig-0');
      expect(r.mirrored, isTrue);
    });

    test('defaults are false/empty when absent (wire-compat)', () {
      final r = RequestRecord.fromJson({
        'time': '2026-08-16T12:00:00Z',
        'model': 'm',
        'status': 200,
        'latencyMs': 10,
      });
      expect(r.id, isEmpty);
      expect(r.captured, isFalse);
      expect(r.replayId, isEmpty);
      expect(r.mirrored, isFalse);
    });

    test('toJson round-trips the M2 fields', () {
      final r = RequestRecord(
        time: DateTime.fromMillisecondsSinceEpoch(0),
        model: 'm',
        status: 200,
        latencyMs: 10,
        id: 'req-1',
        captured: true,
        replayId: 'orig-0',
        mirrored: true,
      );
      final json = r.toJson();
      expect(json['id'], 'req-1');
      expect(json['captured'], isTrue);
      expect(json['replayId'], 'orig-0');
      expect(json['mirrored'], isTrue);
    });
  });

  group('AppSettings M2 fields (capture/mirror)', () {
    test('defaults: capture off, mirror off, bodies 64', () {
      final s = AppSettings.fromJson({
        'proxyPort': 4880,
        'adminPort': 4881,
        'switchThreshold': 0.98,
        'pollIntervalSec': 60,
        'autostart': false,
      });
      expect(s.captureBodies, isFalse);
      expect(s.replayMaxBodiesMB, 64);
      expect(s.mirrorEnabled, isFalse);
      expect(s.mirrorAccountId, isEmpty);
      expect(s.mirrorModelOverride, isEmpty);
      expect(s.mirrorEndpoint, isEmpty);
    });

    test('parses all six M2 fields', () {
      final s = AppSettings.fromJson({
        'proxyPort': 4880,
        'adminPort': 4881,
        'switchThreshold': 0.98,
        'pollIntervalSec': 60,
        'autostart': false,
        'captureBodies': true,
        'replayMaxBodiesMB': 128,
        'mirrorEnabled': true,
        'mirrorAccountId': 'acct-m',
        'mirrorModelOverride': 'grok-4.5',
        'mirrorEndpoint': 'https://mirror.example',
      });
      expect(s.captureBodies, isTrue);
      expect(s.replayMaxBodiesMB, 128);
      expect(s.mirrorEnabled, isTrue);
      expect(s.mirrorAccountId, 'acct-m');
      expect(s.mirrorModelOverride, 'grok-4.5');
      expect(s.mirrorEndpoint, 'https://mirror.example');
    });

    test('toJson round-trips all six M2 fields', () {
      const s = AppSettings(
        proxyPort: 4880,
        adminPort: 4881,
        switchThreshold: 0.98,
        pollIntervalSec: 60,
        autostart: false,
        captureBodies: true,
        replayMaxBodiesMB: 128,
        mirrorEnabled: true,
        mirrorAccountId: 'acct-m',
        mirrorModelOverride: 'grok-4.5',
        mirrorEndpoint: 'https://mirror.example',
      );
      final json = s.toJson();
      expect(json['captureBodies'], isTrue);
      expect(json['replayMaxBodiesMB'], 128);
      expect(json['mirrorEnabled'], isTrue);
      expect(json['mirrorAccountId'], 'acct-m');
      expect(json['mirrorModelOverride'], 'grok-4.5');
      expect(json['mirrorEndpoint'], 'https://mirror.example');
      expect(AppSettings.fromJson(json).mirrorEndpoint, 'https://mirror.example');
    });
  });

  group('AppSettings M4 fields (redaction)', () {
    test('defaults: off, empty patterns, [REDACTED] replacement', () {
      final s = AppSettings.fromJson({
        'proxyPort': 4880,
        'adminPort': 4881,
        'switchThreshold': 0.98,
        'pollIntervalSec': 60,
        'autostart': false,
      });
      expect(s.redactEnabled, isFalse);
      expect(s.redactPatterns, isEmpty);
      expect(s.redactReplacement, '[REDACTED]');
    });

    test('parses all three redaction fields', () {
      final s = AppSettings.fromJson({
        'proxyPort': 4880,
        'adminPort': 4881,
        'switchThreshold': 0.98,
        'pollIntervalSec': 60,
        'autostart': false,
        'redactEnabled': true,
        'redactPatterns': ['sk-.*', 'secret-\\d+'],
        'redactReplacement': '***',
      });
      expect(s.redactEnabled, isTrue);
      expect(s.redactPatterns, ['sk-.*', 'secret-\\d+']);
      expect(s.redactReplacement, '***');
    });

    test('toJson round-trips all three redaction fields', () {
      const s = AppSettings(
        proxyPort: 4880,
        adminPort: 4881,
        switchThreshold: 0.98,
        pollIntervalSec: 60,
        autostart: false,
        redactEnabled: true,
        redactPatterns: ['sk-.*'],
        redactReplacement: '***',
      );
      final json = s.toJson();
      expect(json['redactEnabled'], isTrue);
      expect(json['redactPatterns'], ['sk-.*']);
      expect(json['redactReplacement'], '***');
      final back = AppSettings.fromJson(json);
      expect(back.redactEnabled, isTrue);
      expect(back.redactPatterns, ['sk-.*']);
      expect(back.redactReplacement, '***');
    });
  });

  group('AppSettings M5 fields (webhook)', () {
    test('defaults: no URL, no secret, empty events', () {
      final s = AppSettings.fromJson({
        'proxyPort': 4880,
        'adminPort': 4881,
        'switchThreshold': 0.98,
        'pollIntervalSec': 60,
        'autostart': false,
      });
      expect(s.webhookURL, isEmpty);
      expect(s.webhookSecretSet, isFalse);
      expect(s.webhookEvents, isEmpty);
    });

    test('parses webhookURL, webhookSecretSet and webhookEvents', () {
      final s = AppSettings.fromJson({
        'proxyPort': 4880,
        'adminPort': 4881,
        'switchThreshold': 0.98,
        'pollIntervalSec': 60,
        'autostart': false,
        'webhookURL': 'https://hooks.example.com/goproxy',
        'webhookSecretSet': true,
        'webhookEvents': ['all.limited', 'account.state', 'quota.updated'],
      });
      expect(s.webhookURL, 'https://hooks.example.com/goproxy');
      expect(s.webhookSecretSet, isTrue);
      expect(s.webhookEvents, ['all.limited', 'account.state', 'quota.updated']);
      // The plaintext secret is never shipped in state.
      expect(s.webhookSecret, isEmpty);
    });

    test('toJson round-trips webhook fields and omits empty secret', () {
      const s = AppSettings(
        proxyPort: 4880,
        adminPort: 4881,
        switchThreshold: 0.98,
        pollIntervalSec: 60,
        autostart: false,
        webhookURL: 'https://hooks.example.com/goproxy',
        webhookEvents: ['all.limited', 'config.changed'],
      );
      final json = s.toJson();
      expect(json['webhookURL'], 'https://hooks.example.com/goproxy');
      expect(json['webhookEvents'], ['all.limited', 'config.changed']);
      // No secret → the PUT payload must omit the field (the core keeps the
      // existing secret on an omitted field).
      expect(json.containsKey('webhookSecret'), isFalse);
      final back = AppSettings.fromJson(json);
      expect(back.webhookURL, 'https://hooks.example.com/goproxy');
      expect(back.webhookEvents, ['all.limited', 'config.changed']);
    });

    test('toJson sends a typed secret when present', () {
      const s = AppSettings(
        proxyPort: 4880,
        adminPort: 4881,
        switchThreshold: 0.98,
        pollIntervalSec: 60,
        autostart: false,
        webhookURL: 'https://hooks.example.com/goproxy',
        webhookSecret: 'whsec-123',
      );
      final json = s.toJson();
      expect(json['webhookSecret'], 'whsec-123');
    });

    test('copyWith updates webhook fields', () {
      const s = AppSettings(
        proxyPort: 4880,
        adminPort: 4881,
        switchThreshold: 0.98,
        pollIntervalSec: 60,
        autostart: false,
      );
      final updated = s.copyWith(
        webhookURL: 'https://hooks.example.com/goproxy',
        webhookSecret: 'whsec-123',
        webhookEvents: ['all.limited'],
      );
      expect(updated.webhookURL, 'https://hooks.example.com/goproxy');
      expect(updated.webhookSecret, 'whsec-123');
      expect(updated.webhookEvents, ['all.limited']);
      // Untouched fields are preserved.
      expect(updated.proxyPort, 4880);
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

    test('parses noApiAccess (plan-gated Command Code account)', () {
      final a = AccountView.fromJson({
        'id': 'a3',
        'name': 'GoPlan',
        'keyMasked': 'cc_…go',
        'enabled': true,
        'provider': 'commandcode',
        'state': 'ok',
        'noApiAccess': true,
        'quota': {
          'rolling': {'status': 'ok', 'percent': 0, 'resetsAt': '2026-08-16T00:00:00Z'},
          'weekly': {'status': 'ok', 'percent': 0, 'resetsAt': '2026-08-16T00:00:00Z'},
          'monthly': {'status': 'ok', 'percent': 0, 'resetsAt': '2026-08-16T00:00:00Z'},
        },
      });
      expect(a.noApiAccess, isTrue);
      // Absent field defaults to false.
      final b = AccountView.fromJson({
        'id': 'a4',
        'name': 'Ok',
        'keyMasked': 'cc_…ok',
        'enabled': true,
        'provider': 'commandcode',
        'state': 'ok',
      });
      expect(b.noApiAccess, isFalse);
      // Round-trips.
      expect(a.toJson()['noApiAccess'], isTrue);
      final c = a.copyWith(noApiAccess: false);
      expect(c.noApiAccess, isFalse);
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

  group('AppState vision snapshot (R6.2 / R6.5)', () {
    Map<String, dynamic> base() => {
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
          'models': ['gpt-5.6-luna', 'deepseek-v4-flash'],
        };

    test('parses visionModels + visionBridge from the state snapshot', () {
      final json = base()
        ..['visionModels'] = {'gpt56luna': true}
        ..['visionBridge'] = {
          'enabled': true,
          'engine': 'gpt-5.6-luna',
          'effort': 'low',
          'local': {'baseUrl': 'http://127.0.0.1:11434/v1', 'model': 'qwen2.5vl:3b'},
        };
      final state = AppState.fromJson(json);

      expect(state.visionModels['gpt56luna'], isTrue);
      expect(state.visionBridge.enabled, isTrue);
      expect(state.visionBridge.engine, 'gpt-5.6-luna');
      expect(state.visionBridge.effort, 'low');
      expect(state.visionBridge.local!.baseUrl, 'http://127.0.0.1:11434/v1');
      expect(state.visionBridge.local!.model, 'qwen2.5vl:3b');
    });

    test('bridgedModel: enabled bridge + text-only model → bridged; '
        'vision-capable model → never bridged', () {
      final state = AppState.fromJson(base()
        ..['visionModels'] = {'gpt56luna': true}
        ..['visionBridge'] = {'enabled': true, 'engine': 'gpt-5.6-luna'});

      // gpt-5.6-luna can see images → not bridged.
      expect(state.bridgedModel('gpt-5.6-luna'), isFalse);
      // deepseek-v4-flash is text-only (absent from the map) → bridged.
      expect(state.bridgedModel('deepseek-v4-flash'), isTrue);
      // Matching is normalized (vendor prefix stripped).
      expect(state.bridgedModel('commandcode/deepseek/deepseek-v4-flash'), isTrue);
    });

    test('bridge disabled → nothing is bridged regardless of capability', () {
      final state = AppState.fromJson(base()
        ..['visionModels'] = {'gpt56luna': true}
        ..['visionBridge'] = {'enabled': false});
      expect(state.bridgedModel('deepseek-v4-flash'), isFalse);
      expect(state.bridgedModel('gpt-5.6-luna'), isFalse);
    });

    test('missing vision fields yield defaults (wire-compat)', () {
      final state = AppState.fromJson(base());
      expect(state.visionModels, isEmpty);
      expect(state.visionBridge.enabled, isFalse);
      expect(state.visionBridge.engine, isEmpty);
      expect(state.visionBridge.local, isNull);
      // Unknown capability → treated as text-only.
      expect(state.bridgedModel('grok-4.5'), isFalse); // bridge off
    });

    test('non-object visionModels / visionBridge parse defensively', () {
      final json = base()..['visionModels'] = null;
      json['visionBridge'] = null;
      final state = AppState.fromJson(json);
      expect(state.visionModels, isEmpty);
      expect(state.visionBridge.enabled, isFalse);
    });

    test('toJson round-trips the vision snapshot', () {
      final json = base()
        ..['visionModels'] = {'gpt56luna': true}
        ..['visionBridge'] = {
          'enabled': true,
          'engine': 'gpt-5.6-luna',
          'effort': 'medium',
        };
      final state = AppState.fromJson(json);
      final rt = AppState.fromJson(state.toJson());
      expect(rt.visionModels['gpt56luna'], isTrue);
      expect(rt.visionBridge.enabled, isTrue);
      expect(rt.visionBridge.engine, 'gpt-5.6-luna');
      expect(rt.visionBridge.effort, 'medium');
    });
  });

  group('RequestRecord vision fields (R6.4)', () {
    test('parses visionReads + visionEngine from JSON', () {
      final r = RequestRecord.fromJson({
        'time': '2026-08-16T12:00:00Z',
        'model': 'deepseek-v4-flash',
        'accountId': 'acct-1',
        'status': 200,
        'latencyMs': 10,
        'visionReads': 2,
        'visionEngine': 'acct-luna',
      });
      expect(r.visionReads, 2);
      expect(r.visionEngine, 'acct-luna');
      expect(r.bridged, isTrue);
    });

    test('defaults to 0/empty when absent (wire-compat)', () {
      final r = RequestRecord.fromJson({
        'time': '2026-08-16T12:00:00Z',
        'model': 'm',
        'status': 200,
        'latencyMs': 10,
      });
      expect(r.visionReads, 0);
      expect(r.visionEngine, isEmpty);
      expect(r.bridged, isFalse);
    });

    test('toJson round-trips the vision fields only when reads happened', () {
      final r = RequestRecord(
        time: DateTime.fromMillisecondsSinceEpoch(0),
        model: 'm',
        status: 200,
        latencyMs: 10,
        visionReads: 1,
        visionEngine: 'acct-luna',
      );
      final json = r.toJson();
      expect(json['visionReads'], 1);
      expect(json['visionEngine'], 'acct-luna');
      // A non-bridged record omits both fields.
      final plain = RequestRecord(
        time: DateTime.fromMillisecondsSinceEpoch(0),
        model: 'm',
        status: 200,
        latencyMs: 10,
      );
      final plainJson = plain.toJson();
      expect(plainJson.containsKey('visionReads'), isFalse);
      expect(plainJson.containsKey('visionEngine'), isFalse);
    });
  });

}
