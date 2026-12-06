import 'dart:convert';
import 'dart:io';

/// The api_base_url in erp_pos.json beside the program, or null when there
/// is no such file or it can't be read (the build's address is then used).
String? installedApiBaseUrl() {
  try {
    final file = File('${File(Platform.resolvedExecutable).parent.path}${Platform.pathSeparator}erp_pos.json');
    if (!file.existsSync()) return null;
    final url = (jsonDecode(file.readAsStringSync()) as Map<String, dynamic>)['api_base_url'] as String?;
    final uri = url == null ? null : Uri.tryParse(url.trim());
    if (uri == null || !uri.hasScheme || uri.host.isEmpty) return null;
    return url!.trim().replaceFirst(RegExp(r'/$'), '');
  } catch (_) {
    return null;
  }
}
