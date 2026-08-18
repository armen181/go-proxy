import 'dart:convert';
import 'dart:io';

import 'package:file_picker/file_picker.dart';
import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';

import 'package:goproxy_app/core/api_client.dart';
import 'package:goproxy_app/core/models.dart';
import 'package:goproxy_app/core/providers.dart';
import 'package:goproxy_app/core/sidecar_manager.dart';
import 'package:goproxy_app/features/settings/settings_tab.dart';

/// Fixed [AppStateNotifier] that never touches the network.
class _FixedStateNotifier extends AppStateNotifier {
  _FixedStateNotifier();

  @override
  Future<AppState> build() async => _fixedState();

  /// The import flow calls retry() to resync after a successful import; the
  /// fake never spawns a sidecar, so this is a no-op.
  @override
  Future<void> retry() async {}
}

AppState _fixedState() {
  final now = DateTime.now();
  return AppState(
    version: 'dev',
    time: now,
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
    models: const ['kimi-k3'],
  );
}

/// Records what the tab asked for and returns canned payloads.
class _FakeApi implements AdminApiClient {
  bool exportConfigKeys = false;
  int exportRequestsCalls = 0;
  Map<String, dynamic>? importedConfig;

  @override
  Future<String> exportConfig({bool keys = false}) async {
    exportConfigKeys = keys;
    return jsonEncode({'version': 1, 'accounts': const []});
  }

  @override
  Future<void> importConfig(Map<String, dynamic> config) async {
    importedConfig = config;
  }

  @override
  Future<String> exportRequests({int n = 0}) async {
    exportRequestsCalls++;
    return '{"time":"2026-08-18T00:00:00Z","model":"kimi-k3","status":200}\n';
  }

  @override
  Future<String> exportStats() async => jsonEncode({'stats': const {}});

  @override
  dynamic noSuchMethod(Invocation invocation) =>
      throw UnimplementedError('${invocation.memberName} not stubbed');
}

Widget _wrap(_FakeApi api, {Directory? backupDir}) {
  final container = ProviderContainer(overrides: [
    stateProvider.overrideWith(_FixedStateNotifier.new),
    sidecarProvider.overrideWith((ref) => SidecarManager()),
    adminClientProvider.overrideWith((ref) => api),
    if (backupDir != null)
      backupDirProvider.overrideWithValue(backupDir),
  ]);
  addTearDown(container.dispose);
  return UncontrolledProviderScope(
    container: container,
    child: MaterialApp(home: Scaffold(body: const SettingsTab())),
  );
}

/// Scrolls the Settings ListView until [finder] is visible.
Future<void> _scrollTo(WidgetTester tester, Finder finder) async {
  await tester.scrollUntilVisible(finder, 300,
      scrollable: find.byType(Scrollable).first);
  await tester.pumpAndSettle();
}

void main() {
  testWidgets('Settings Backup section renders all five actions',
      (tester) async {
    await tester.pumpWidget(_wrap(_FakeApi()));
    await tester.pumpAndSettle();

    await _scrollTo(tester, find.text('Backup'));

    expect(find.text('Backup'), findsOneWidget);
    expect(find.text('Export config'), findsOneWidget);
    expect(find.text('Export config with keys'), findsOneWidget);
    expect(find.text('Import config'), findsOneWidget);
    expect(find.text('Export request log'), findsOneWidget);
    expect(find.text('Export stats'), findsOneWidget);
  });

  testWidgets('Export config writes a file and shows a SnackBar with the path',
      (tester) async {
    final tmp = Directory.systemTemp.createTempSync('goproxy-backup-test');
    addTearDown(() => tmp.deleteSync(recursive: true));

    final api = _FakeApi();
    await tester.pumpWidget(_wrap(api, backupDir: tmp));
    await tester.pumpAndSettle();
    await _scrollTo(tester, find.text('Export config'));

    await tester.tap(find.text('Export config'));
    await tester.pumpAndSettle();

    expect(api.exportConfigKeys, isFalse);
    final snack = tester.widget<SnackBar>(find.byType(SnackBar));
    expect((snack.content as Text).data, contains('Config exported'));
    expect((snack.content as Text).data, contains(tmp.path));

    final files = tmp.listSync().whereType<File>().toList();
    expect(files, hasLength(1));
    expect(files.single.path, contains('goproxy-config-'));
    expect(jsonDecode(files.single.readAsStringSync()), isA<Map<String, dynamic>>());
  });

  testWidgets('Export config with keys passes keys=true to the client',
      (tester) async {
    final tmp = Directory.systemTemp.createTempSync('goproxy-backup-test');
    addTearDown(() => tmp.deleteSync(recursive: true));

    final api = _FakeApi();
    await tester.pumpWidget(_wrap(api, backupDir: tmp));
    await tester.pumpAndSettle();
    await _scrollTo(tester, find.text('Export config with keys'));

    await tester.tap(find.text('Export config with keys'));
    await tester.pumpAndSettle();

    expect(api.exportConfigKeys, isTrue);
    expect(find.byType(SnackBar), findsOneWidget);
  });

  testWidgets('Export request log calls the client and writes a file',
      (tester) async {
    final tmp = Directory.systemTemp.createTempSync('goproxy-backup-test');
    addTearDown(() => tmp.deleteSync(recursive: true));

    final api = _FakeApi();
    await tester.pumpWidget(_wrap(api, backupDir: tmp));
    await tester.pumpAndSettle();
    await _scrollTo(tester, find.text('Export request log'));

    await tester.tap(find.text('Export request log'));
    await tester.pumpAndSettle();

    expect(api.exportRequestsCalls, 1);
    final snack = tester.widget<SnackBar>(find.byType(SnackBar));
    expect((snack.content as Text).data, contains('Request log exported'));
    final files = tmp.listSync().whereType<File>().toList();
    expect(files, hasLength(1));
    expect(files.single.path, contains('goproxy-requests-'));
  });

  testWidgets('Import config flow posts the picked file to the client',
      (tester) async {
    final tmp = Directory.systemTemp.createTempSync('goproxy-backup-test');
    addTearDown(() => tmp.deleteSync(recursive: true));
    final backupPath = '${tmp.path}/goproxy-config.json';
    File(backupPath)
        .writeAsStringSync(jsonEncode({'version': 1, 'accounts': const []}));

    // Stub the platform picker to return our file without a native dialog.
    FilePicker.platform = FakeFilePicker(backupPath);

    final api = _FakeApi();
    await tester.pumpWidget(_wrap(api, backupDir: tmp));
    await tester.pumpAndSettle();
    await _scrollTo(tester, find.text('Import config'));

    await tester.tap(find.text('Import config'));
    await tester.pumpAndSettle();

    expect(api.importedConfig, isNotNull);
    expect(api.importedConfig!['version'], 1);
    expect(find.byType(SnackBar), findsOneWidget);
    expect(find.textContaining('Config imported'), findsOneWidget);
  });
}

/// Minimal in-memory [FilePicker] that returns a single canned file — keeps
/// the import flow testable without a native dialog.
class FakeFilePicker extends FilePicker {
  FakeFilePicker(this._path);

  final String _path;

  @override
  Future<FilePickerResult?> pickFiles({
    String? dialogTitle,
    String? initialDirectory,
    FileType type = FileType.any,
    List<String>? allowedExtensions,
    Function(FilePickerStatus)? onFileLoading,
    bool allowCompression = true,
    int compressionQuality = 30,
    bool allowMultiple = false,
    bool withData = false,
    bool withReadStream = false,
    bool lockParentWindow = false,
    bool readSequential = false,
  }) async {
    return FilePickerResult([
      PlatformFile(name: 'goproxy-config.json', path: _path, size: 0),
    ]);
  }

  @override
  dynamic noSuchMethod(Invocation invocation) =>
      throw UnimplementedError('${invocation.memberName} not stubbed');
}
