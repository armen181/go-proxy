import 'package:flutter_test/flutter_test.dart';
import 'package:goproxy_app/core/models.dart';

/// Wire-shape checks for the two regression-sensitive JSON surfaces:
/// `UsageStats.fromJson` (the /api/stats payload with per-user / per-model /
/// per-user×model breakdowns and TPS) and `AppState.fromJson` (the `users`
/// array — the disappearing-user regression field).
void main() {
  group('UsageStats.fromJson (core /api/stats shape)', () {
    test('parses totals, per-user, per-model and per-user×model with tps', () {
      final json = {
        'since': '2026-08-16T11:00:00Z',
        'totalRequests': 10,
        'totalTokens': 5000,
        'totalTokensIn': 4000,
        'totalTokensOut': 1000,
        'errorRequests': 2,
        'avgLatencyMs': 350.0,
        'perUser': {
          'u1': {
            'userId': 'u1',
            'userName': 'Alice',
            'requests': 7,
            'tokens': 3200,
            'tokensIn': 2600,
            'tokensOut': 600,
            'errorRequests': 1,
            'avgLatencyMs': 300.0,
            'estimatedCost': 2.3,
            'monthlyBudget': 10.0,
            'models': {
              'deepseek-v4-flash': {
                'model': 'deepseek-v4-flash',
                'requests': 7,
                'tokens': 3200,
                'tokensIn': 2600,
                'tokensOut': 600,
                'errorRequests': 1,
                'avgLatencyMs': 300.0,
                'tps': 30.0,
                'requestsPerSec': 0.35,
              },
            },
          },
          'u2': {
            'userId': 'u2',
            'userName': 'Bob',
            'requests': 3,
            'tokens': 1800,
            'tokensIn': 1400,
            'tokensOut': 400,
            'errorRequests': 1,
            'avgLatencyMs': 460.0,
            'models': {},
          },
        },
        'perModel': {
          'deepseek-v4-flash': {
            'model': 'deepseek-v4-flash',
            'requests': 7,
            'tokens': 3200,
            'tokensIn': 2600,
            'tokensOut': 600,
            'errorRequests': 1,
            'avgLatencyMs': 300.0,
            'tps': 30.0,
            'requestsPerSec': 0.35,
          },
          'glm-5.2': {
            'model': 'glm-5.2',
            'requests': 3,
            'tokens': 1800,
            'tokensIn': 1400,
            'tokensOut': 400,
            'errorRequests': 1,
            'avgLatencyMs': 460.0,
            'tps': 20.0,
            'requestsPerSec': 0.15,
          },
        },
        'perUserModel': {
          'u1': {
            'deepseek-v4-flash': {
              'model': 'deepseek-v4-flash',
              'requests': 7,
              'tokens': 3200,
              'tokensIn': 2600,
              'tokensOut': 600,
              'errorRequests': 1,
              'avgLatencyMs': 300.0,
              'tps': 30.0,
              'requestsPerSec': 0.35,
            },
          },
        },
      };

      final stats = UsageStats.fromJson(json);

      expect(stats.since, DateTime.parse('2026-08-16T11:00:00Z'));
      expect(stats.totalRequests, 10);
      expect(stats.totalTokens, 5000);
      expect(stats.totalTokensIn, 4000);
      expect(stats.totalTokensOut, 1000);
      expect(stats.errorRequests, 2);
      expect(stats.avgLatencyMs, 350.0);

      // Per-user (with the userName the UI shows).
      expect(stats.perUser, hasLength(2));
      final alice = stats.perUser['u1']!;
      expect(alice.userName, 'Alice');
      expect(alice.requests, 7);
      expect(alice.tokens, 3200);
      expect(alice.errorRequests, 1);
      expect(alice.estimatedCost, 2.3);
      expect(alice.monthlyBudget, 10.0);
      // The user-level per-model map parses too.
      expect(alice.models['deepseek-v4-flash']!.tps, 30.0);

      // Per-model with TPS (rendered as "30.0 tok/s").
      expect(stats.perModel['deepseek-v4-flash']!.tps, 30.0);
      expect(stats.perModel['glm-5.2']!.tps, 20.0);
      expect(stats.perModel['glm-5.2']!.requests, 3);
      expect(stats.perModel['glm-5.2']!.requestsPerSec, 0.15);

      // Per-user × model drives the expandable breakdown.
      expect(stats.perUserModel['u1']!['deepseek-v4-flash']!.tokens, 3200);
      expect(stats.perUserModel['u2'], isNull);
    });

    test('empty / missing aggregates parse defensively', () {
      final stats = UsageStats.fromJson(const {});
      expect(stats.totalRequests, 0);
      expect(stats.perUser, isEmpty);
      expect(stats.perModel, isEmpty);
      expect(stats.perUserModel, isEmpty);
      expect(stats.since, isNull);
    });
  });

  group('AppState.fromJson parses the users array (regression field)', () {
    test('users parse with id/name/enabled/createdAt/lastSeen and no token', () {
      final json = {
        'version': 'dev',
        'time': '2026-08-16T12:00:00Z',
        'settings': {
          'proxyPort': 4880,
          'adminPort': 4881,
          'switchThreshold': 0.98,
          'pollIntervalSec': 60,
          'autostart': false,
          'notifications': true,
        },
        'routing': {
          'rules': [], 'order': [], 'preferred': '', 'paused': false,
          'threshold': 0.98,
        },
        'accounts': [],
        'requests': [],
        'models': [],
        'users': [
          {
            'id': 'u1',
            'name': 'Alice',
            'enabled': true,
            'createdAt': '2026-08-10T09:00:00Z',
            'lastSeen': '2026-08-16T11:59:00Z',
            'monthlyBudget': 25.0,
          },
          {
            'id': 'u2',
            'name': 'Bob',
            'enabled': false,
            'createdAt': '2026-08-11T10:00:00Z',
          },
        ],
      };

      final state = AppState.fromJson(json);
      expect(state.users, hasLength(2));
      final alice = state.users[0];
      expect(alice.id, 'u1');
      expect(alice.name, 'Alice');
      expect(alice.enabled, isTrue);
      expect(alice.createdAt, DateTime.parse('2026-08-10T09:00:00Z'));
      expect(alice.lastSeen, DateTime.parse('2026-08-16T11:59:00Z'));
      expect(alice.monthlyBudget, 25.0);
      // The admin API never serializes the plaintext token in the state list.
      expect(alice.token, isNull);

      final bob = state.users[1];
      expect(bob.name, 'Bob');
      expect(bob.enabled, isFalse);
      expect(bob.lastSeen, isNull);

      expect(state.userById('u1')?.name, 'Alice');
      expect(state.userById('missing'), isNull);
    });

    test('missing users field yields an empty list (wire-compat)', () {
      final json = {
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
      };
      expect(AppState.fromJson(json).users, isEmpty);
    });

    test('users round-trip through toJson', () {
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
        'users': [
          {'id': 'u1', 'name': 'Alice', 'enabled': true, 'createdAt': '2026-08-10T09:00:00Z'},
        ],
      });
      final rt = AppState.fromJson(state.toJson());
      expect(rt.users.single.id, 'u1');
      expect(rt.users.single.enabled, isTrue);
    });
  });
}
