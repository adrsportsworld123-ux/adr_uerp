// The API address an installed till uses (installer/install.ps1 writes
// erp_pos.json next to the program): {"api_base_url": "http://host:8080"}.
// No file — and on the web, where there is no program folder — the
// build's API_BASE_URL is used, as before. dart:io isn't available on web,
// hence the conditional import, the same split lib/local/db_platform.dart
// uses.
export 'install_config_stub.dart' if (dart.library.io) 'install_config_io.dart';
