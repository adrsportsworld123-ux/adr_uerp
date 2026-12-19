import 'package:flutter/material.dart';

import '../api/api_client.dart';
import '../l10n/l10n.dart';
import 'format.dart';
import 'theme.dart';

/// The expired / expiring-soon popup after an item is scanned or added
/// (erp-core-go §3.94). `addProductToCart` shows it when
/// `AppSession.expiryAlertFor` returns an alert. OK has focus, so Enter
/// (or Esc) closes it and a keyboard-only cashier is never stuck; the scan
/// field gets focus back as after any other dialog.
Future<void> showExpiryAlert(BuildContext context, ExpiryAlert alert) {
  return showDialog<void>(context: context, builder: (_) => ExpiryAlertDialog(alert: alert));
}

String _daysLeft(int d) => d == 1 ? tr('1 day left') : tr('{0} days left', [d]);

/// "Expired on 2026-12-15", "Expires today", "Expires on 2027-01-02 · 6 days left".
String expiryLine(ExpiryAlertBatch b) {
  final d = b.daysUntilExpiry;
  final date = b.expiryDate;
  if (date == null || d == null) return '';
  if (d < 0) return tr('Expired on {0}', [date]);
  if (d == 0) return tr('Expires today');
  return '${tr('Expires on {0}', [date])} · ${_daysLeft(d)}';
}

class ExpiryAlertDialog extends StatelessWidget {
  final ExpiryAlert alert;
  const ExpiryAlertDialog({super.key, required this.alert});

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final pos = theme.pos;
    final bad = alert.expired;
    final tone = bad ? theme.colorScheme.error : pos.warn;
    final soft = bad ? theme.colorScheme.errorContainer : pos.warnSoft;

    final title = switch (alert.status) {
      'expired' => tr('Expired — can\'t be sold'),
      'expired_on_shelf' => tr('Expired stock on the shelf'),
      _ => tr('Expiring soon'),
    };
    final message = switch (alert.status) {
      'expired' => tr('Every batch of this item here is past its expiry date or too close to it, so it wasn\'t added. Take it off the shelf.'),
      'expired_on_shelf' => tr('The sale uses good stock, but expired units of this item are still here. Take them off the shelf.'),
      _ => alert.alertDays == 1
          ? tr('This item expires within 1 day. Check the date on the pack.')
          : tr('This item expires within {0} days. Check the date on the pack.', [alert.alertDays]),
    };
    final soon = alert.status == 'expiring_soon' ? alert.soonBatches : const <ExpiryAlertBatch>[];

    Widget batchTile(ExpiryAlertBatch b, {required bool expired}) => Padding(
          padding: const EdgeInsets.symmetric(vertical: 3),
          child: Row(crossAxisAlignment: CrossAxisAlignment.start, children: [
            Expanded(
              child: Column(crossAxisAlignment: CrossAxisAlignment.start, children: [
                Text(tr('Batch {0}', [b.batchNo]), style: const TextStyle(fontWeight: FontWeight.w600)),
                Text(
                  expired && b.reason == 'short_shelf_life'
                      ? '${expiryLine(b)} · ${tr('Too close to its expiry date to sell')}'
                      : expiryLine(b),
                  style: theme.textTheme.bodySmall?.copyWith(color: expired ? theme.colorScheme.error : pos.warn),
                ),
              ]),
            ),
            const SizedBox(width: 12),
            Text(tr('{0} left', [formatQty(b.quantity)]), style: theme.textTheme.bodySmall),
          ]),
        );

    return AlertDialog(
        key: const Key('expiry-alert'),
        icon: Icon(bad ? Icons.block : Icons.event_busy, color: tone, size: 32),
        title: Text(title),
        content: SizedBox(
          width: 440,
          child: SingleChildScrollView(
            child: Column(mainAxisSize: MainAxisSize.min, crossAxisAlignment: CrossAxisAlignment.start, children: [
              Text('${alert.productName} · ${alert.sku}', style: theme.textTheme.titleSmall),
              const SizedBox(height: 8),
              Container(
                width: double.infinity,
                padding: const EdgeInsets.all(10),
                decoration: BoxDecoration(color: soft, borderRadius: BorderRadius.circular(8)),
                child: Text(message, key: const Key('expiry-alert-message')),
              ),
              if (soon.isNotEmpty) ...[
                const SizedBox(height: 10),
                for (final b in soon) batchTile(b, expired: false),
              ],
              if (alert.expiredBatches.isNotEmpty) ...[
                const SizedBox(height: 10),
                Text(tr('Can\'t be sold'), style: theme.textTheme.labelLarge),
                for (final b in alert.expiredBatches) batchTile(b, expired: true),
              ],
            ]),
          ),
        ),
        actions: [
          FilledButton(
            key: const Key('expiry-alert-ok'),
            autofocus: true,
            onPressed: () => Navigator.of(context).pop(),
            child: Text(tr('OK')),
          ),
        ],
    );
  }
}
