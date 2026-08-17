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
}
