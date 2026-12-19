// Expiry popup at the till (erp-core-go §3.94): after an item is added (or
// refused as STOCK_EXPIRED), addProductToCart asks GET /inventory/expiry-alert
// and shows ExpiryAlertDialog. The backend is scripted with MockClient.
import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:http/http.dart' as http;
import 'package:http/testing.dart';

import 'package:erp_pos_app/api/api_client.dart';
import 'package:erp_pos_app/state/session.dart';
import 'package:erp_pos_app/ui/expiry_alert_dialog.dart';
import 'package:erp_pos_app/ui/open_price_dialog.dart';
import 'package:erp_pos_app/ui/theme.dart';

http.Response _json(int code, Object body) =>
    http.Response(jsonEncode(body), code, headers: {'content-type': 'application/json; charset=utf-8'});

Map<String, dynamic> _order(List<Map<String, dynamic>> lines) => {
      'order_id': 'order-1',
      'order_number': 'MGR-1',
      'status': 'cart',
      'channel': 'pos',
      'subtotal': '50.00',
      'discount_total': '0.00',
      'tax_total': '0.00',
      'grand_total': '50.00',
      'lines': lines,
    };

Map<String, dynamic> _line(String variantId) => {
      'line_id': 'l-$variantId',
      'variant_id': variantId,
      'sku': 'SKU-$variantId',
      'product_name': 'Milk 1L',
      'quantity': '1.000',
      'unit_price': '50.00',
      'discount_amount': '0.00',
      'tax_amount': '0.00',
      'line_total': '50.00',
      'taxable_value': '50.00',
      'price_includes_tax': true,
    };

Map<String, dynamic> _batch(String no, String date, int days, {String? reason}) =>
    {'batch_no': no, 'expiry_date': date, 'days_until_expiry': days, 'quantity': '4.000', if (reason != null) 'reason': reason};

Map<String, dynamic> _alert(String variantId, String status,
        {bool tracked = true, List<Map<String, dynamic>> cart = const [], List<Map<String, dynamic>> expired = const []}) =>
    {
      'variant_id': variantId,
      'branch_id': 'branch-test',
      'product_name': 'Milk 1L',
      'sku': 'MILK-1L',
      'track_batch': tracked,
      'enabled': true,
      'alert_days': 7,
      'min_shelf_life_days': 0,
      'status': status,
      'show_popup': status == 'expired' || status == 'expiring_soon' || status == 'expired_on_shelf',
      'next_batch': null,
      'cart_batches': cart,
      'expiring_batches': cart,
      'expired_batches': expired,
    };

class _Backend {
  final alertCalls = <Uri>[];
  late final MockClient client = MockClient((r) async {
    final p = r.url.path;
    if (r.method == 'POST' && p == '/api/v1/sales/orders') return _json(201, _order([]));
    if (r.method == 'POST' && p == '/api/v1/sales/orders/order-1/lines') {
      final v = (jsonDecode(r.body) as Map<String, dynamic>)['variant_id'] as String;
      if (v == 'var-expired') {
        return _json(409, {
          'error': {'code': 'STOCK_EXPIRED', 'message': 'no unexpired, batch-tracked stock is available to fulfill this quantity'}
        });
      }
      return _json(200, _order([_line(v)]));
    }
    if (r.method == 'GET' && p == '/api/v1/inventory/expiry-alert') {
      alertCalls.add(r.url);
      final v = r.url.queryParameters['variant_id']!;
      return switch (v) {
        'var-soon' => _json(200, _alert(v, 'expiring_soon', cart: [_batch('B-12', '2026-12-21', 3)])),
        'var-expired' => _json(200, _alert(v, 'expired', expired: [_batch('B-07', '2026-12-15', -3, reason: 'expired')])),
        'var-plain' => _json(200, _alert(v, 'not_tracked', tracked: false)),
        'var-broken' => _json(500, {
            'error': {'code': 'INTERNAL_ERROR', 'message': 'boom'}
          }),
        _ => _json(200, _alert(v, 'ok')),
      };
    }
    return _json(404, {
      'error': {'code': 'NOT_FOUND', 'message': 'unscripted ${r.method} $p'}
    });
  });
}

AppSession _session(http.Client client) {
  final s = AppSession(api: ApiClient(baseUrl: 'http://pos-test.invalid', httpClient: client), branchId: 'branch-test', posTerminalId: 'terminal-test');
  s.userId = 'cashier-test';
  s.roles = ['POS User'];
  return s;
}

ProductLookup _product(String variantId) =>
    ProductLookup(productId: 'p-$variantId', productName: 'Milk 1L', variantId: variantId, sku: 'MILK-1L', sellingPrice: '50.00', mrp: '55.00');

Future<void> _settle(WidgetTester tester, {int rounds = 8}) async {
  for (var i = 0; i < rounds; i++) {
    await tester.runAsync(() => Future<void>.delayed(const Duration(milliseconds: 25)));
    await tester.pump(const Duration(milliseconds: 16));
  }
}

/// A button that adds [variantId] through addProductToCart, the path the
/// scan field, grid and search all use.
Future<void> _pumpAdder(WidgetTester tester, AppSession session, void Function(bool) onResult) async {
  tester.view.physicalSize = const Size(1280, 1000);
  tester.view.devicePixelRatio = 1;
  addTearDown(tester.view.reset);
  await tester.pumpWidget(MaterialApp(
    theme: posTheme(Brightness.light),
    home: Scaffold(
      body: Builder(
        builder: (context) => Column(children: [
          for (final v in ['var-soon', 'var-expired', 'var-plain', 'var-broken'])
            FilledButton(
              key: Key('add-$v'),
              onPressed: () async => onResult(await addProductToCart(context, session, _product(v), 1)),
              child: Text(v),
            ),
        ]),
      ),
    ),
  ));
}

void main() {
  test('ExpiryAlert parses and picks the batches to name', () {
    final a = ExpiryAlert.fromJson(_alert('v', 'expiring_soon', cart: [_batch('B-12', '2026-12-21', 3)]));
    expect(a.showPopup, isTrue);
    expect(a.expired, isFalse);
    expect(a.soonInCart, isTrue);
    expect(a.soonBatches.single.batchNo, 'B-12');
    expect(expiryLine(a.soonBatches.single), 'Expires on 2026-12-21 · 3 days left');
    expect(expiryLine(ExpiryAlertBatch.fromJson(_batch('X', '2026-12-15', -3))), 'Expired on 2026-12-15');
    expect(expiryLine(ExpiryAlertBatch.fromJson(_batch('X', '2026-12-18', 0))), 'Expires today');
    expect(expiryLine(ExpiryAlertBatch.fromJson(_batch('X', '2026-12-19', 1))), 'Expires on 2026-12-19 · 1 day left');
  });

  testWidgets('expiring soon: the line is added and the popup names the batch and date, once per cart', (tester) async {
    final backend = _Backend();
    final session = _session(backend.client);
    bool? result;
    await _pumpAdder(tester, session, (r) => result = r);

    await tester.tap(find.byKey(const Key('add-var-soon')));
    await _settle(tester);
    // The line is already in the cart while the popup is up; the add
    // returns (and the scan field refocuses) once it's closed.
    expect(session.currentOrder?.lines.length, 1);
    expect(result, isNull);
    expect(find.byKey(const Key('expiry-alert')), findsOneWidget);
    expect(find.text('Expiring soon'), findsOneWidget);
    expect(find.text('Batch B-12'), findsOneWidget);
    expect(find.textContaining('2026-12-21'), findsOneWidget);
    expect(backend.alertCalls.single.queryParameters['order_id'], 'order-1', reason: 'judged on the batch this cart drew');

    await tester.tap(find.byKey(const Key('expiry-alert-ok')));
    await _settle(tester);
    await tester.pumpAndSettle(); // the dialog's closing animation
    expect(find.byKey(const Key('expiry-alert')), findsNothing);
    expect(result, isTrue);

    // Scanning the same item again in the same cart doesn't pop up again.
    await tester.tap(find.byKey(const Key('add-var-soon')));
    await _settle(tester);
    expect(find.byKey(const Key('expiry-alert')), findsNothing);
    session.dispose();
  });

  testWidgets('expired: the refusal shows the popup with the batch, instead of a bare error', (tester) async {
    final backend = _Backend();
    final session = _session(backend.client);
    bool? result;
    await _pumpAdder(tester, session, (r) => result = r);

    await tester.tap(find.byKey(const Key('add-var-expired')));
    await _settle(tester);
    expect(find.text('Expired — can\'t be sold'), findsOneWidget);
    expect(find.text('Batch B-07'), findsOneWidget);
    expect(find.textContaining('Expired on 2026-12-15'), findsOneWidget);
    expect(backend.alertCalls.single.queryParameters.containsKey('order_id'), isFalse);
    await tester.tap(find.byKey(const Key('expiry-alert-ok')));
    await _settle(tester);
    await tester.pumpAndSettle(); // the dialog's closing animation
    expect(result, isFalse);
    expect(session.lastError, isNull, reason: 'the popup said it; no second message');
    session.dispose();
  });

  testWidgets('not tracked: no popup, and no second check for the same item; errors never stop the sale', (tester) async {
    final backend = _Backend();
    final session = _session(backend.client);
    final results = <bool>[];
    await _pumpAdder(tester, session, results.add);

    await tester.tap(find.byKey(const Key('add-var-plain')));
    await _settle(tester);
    await tester.tap(find.byKey(const Key('add-var-plain')));
    await _settle(tester);
    expect(find.byKey(const Key('expiry-alert')), findsNothing);
    expect(backend.alertCalls.where((u) => u.queryParameters['variant_id'] == 'var-plain').length, 1);

    await tester.tap(find.byKey(const Key('add-var-broken')));
    await _settle(tester);
    expect(find.byKey(const Key('expiry-alert')), findsNothing);
    expect(results, [true, true, true], reason: 'a failed expiry check changes nothing about the add');
    session.dispose();
  });

  testWidgets('offline: no expiry check at all', (tester) async {
    final backend = _Backend();
    final session = _session(backend.client)..offlineMode = true;
    expect(await session.expiryAlertFor('var-soon'), isNull);
    expect(backend.alertCalls, isEmpty);
    session.dispose();
  });
}
