import 'dart:io';

import 'package:path/path.dart' as p;
import 'package:path_provider/path_provider.dart';
import 'package:sqflite_common_ffi/sqflite_ffi.dart';

/// Windows and Linux: SQLite through FFI. Android, iOS and macOS keep
/// sqflite's own plugin.
///
/// FFI's default databases folder is relative to the working directory
/// (.dart_tool\sqflite_common_ffi\databases). An installed till starts in
/// its program folder (installer/install.ps1: Program Files\ADR ERP\pos),
/// which a cashier's account can't write to, so offline sales couldn't be
/// saved. The store lives in the user's application-support folder
/// instead; a store already in the old place is moved there once, so no
/// unsynced sale is left behind.
Future<void> initLocalDbPlatform() async {
  if (!(Platform.isWindows || Platform.isLinux)) return;
  sqfliteFfiInit();
  databaseFactory = databaseFactoryFfi;
  try {
    final oldDir = await databaseFactory.getDatabasesPath();
    final newDir = p.join((await getApplicationSupportDirectory()).path, 'databases');
    await Directory(newDir).create(recursive: true);
    if (!p.equals(oldDir, newDir)) {
      for (final name in const ['erp_pos_offline.db', 'erp_pos_offline.db-wal', 'erp_pos_offline.db-shm', 'erp_pos_offline.db-journal']) {
        final from = File(p.join(oldDir, name));
        final to = File(p.join(newDir, name));
        if (from.existsSync() && !to.existsSync()) from.copySync(to.path);
      }
    }
    await databaseFactory.setDatabasesPath(newDir);
  } catch (_) {
    // No application-support folder: keep FFI's default, as before.
  }
}
