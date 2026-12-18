// Customer enquiries at the till (erp-core-go §3.93): the backend is
// scripted with MockClient, so these run without a server.
import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:http/http.dart' as http;
import 'package:http/testing.dart';
import 'package:provider/provider.dart';

import 'package:erp_pos_app/api/api_client.dart';
import 'package:erp_pos_app/screens/enquiries_screen.dart';
import 'package:erp_pos_app/state/session.dart';
import 'package:erp_pos_app/ui/theme.dart';

Map<String, dynamic> _enquiry(String status, {String? resolution}) => {
      'enquiry_id': 'eq-1',
      'enquiry_number': 'ENQ-2026-00001',
      'customer_name': 'Kumar',
      'phone': '9840000001',
      'email': null,
      'enquiry_type': 'availability',
      'subject': 'Yonex Astrox 99 in stock?',
      'details': null,
      'item_text': 'Yonex Astrox 99',
      'quantity': '2',
      'preferred_contact': 'whatsapp',
      'priority': 'high',
      'follow_up_on': null,
      'status': status,
      'resolution': resolution,
      'assigned_name': null,
      'created_by_name': 'Ravi',
      'created_at': '2026-12-06T10:00:00+05:30',
      'events': [
        {'event': 'created', 'note': null, 'performed_by_name': 'Ravi', 'created_at': '2026-12-06T10:00:00+05:30'},
        if (status == 'addressed') {'event': 'addressed', 'note': resolution, 'performed_by_name': 'Meera', 'created_at': '2026-12-06T11:00:00+05:30'},
      ],
    };

(AppSession, List<http.Request>) _setup({bool canManage = false}) {
  final requests = <http.Request>[];
  final client = MockClient((r) async {
    requests.add(r);
    http.Response ok(Object body, [int status = 200]) => http.Response(jsonEncode(body), status, headers: {'content-type': 'application/json'});
    switch ('${r.method} ${r.url.path}') {
      case 'GET /api/v1/customer-enquiries':
        return ok({
          'enquiries': [_enquiry('new')],
          'counts': {'new': 1, 'reviewed': 0, 'acknowledged': 0, 'addressed': 0},
          'total': 1,
          'can_manage': canManage,
        });
      case 'POST /api/v1/customer-enquiries':
        return ok(_enquiry('new'), 201);
      case 'GET /api/v1/customers':
        return ok({'customers': []});
      case 'GET /api/v1/customer-enquiries/eq-1':
        return ok(_enquiry('new'));
      case 'POST /api/v1/customer-enquiries/eq-1/status':
        final b = jsonDecode(r.body) as Map<String, dynamic>;
        return ok(_enquiry(b['status'] as String, resolution: b['resolution'] as String?));
    }
    return http.Response('{}', 404);
  });
  final s = AppSession(api: ApiClient(baseUrl: 'http://pos-test.invalid', httpClient: client), branchId: 'branch-test', posTerminalId: 'terminal-test');
  s.userId = 'u-1';
  return (s, requests);
}

Future<void> _pump(WidgetTester tester, AppSession s) async {
  tester.view.physicalSize = const Size(1280, 1600);
  tester.view.devicePixelRatio = 1;
  addTearDown(tester.view.reset);
  await tester.pumpWidget(ChangeNotifierProvider.value(
    value: s,
    child: MaterialApp(theme: posTheme(Brightness.light), home: const EnquiriesScreen()),
  ));
  await tester.pumpAndSettle();
}

void main() {
  testWidgets('lists my open enquiries and takes a new one from the till', (tester) async {
    final (session, requests) = _setup();
    await _pump(tester, session);

    expect(find.byKey(const Key('enquiry-ENQ-2026-00001')), findsOneWidget);
    final list = requests.firstWhere((r) => r.method == 'GET' && r.url.path == '/api/v1/customer-enquiries');
    expect(list.url.queryParameters['status'], 'open');
    expect(list.url.queryParameters['mine'], '1');
    expect(find.text('Only mine'), findsNothing, reason: 'a cashier without enquiries.manage sees only their own');

    await tester.tap(find.text('New enquiry'));
    await tester.pumpAndSettle();
    await tester.tap(find.byKey(const Key('enq-save')));
    await tester.pumpAndSettle();
    expect(find.text('Enter the name'), findsOneWidget);
    expect(find.text('Say what the customer asked'), findsOneWidget);
    expect(requests.where((r) => r.method == 'POST'), isEmpty, reason: 'nothing is sent until the form is valid');

    await tester.enterText(find.byKey(const Key('enq-name')), 'Kumar');
    await tester.enterText(find.byKey(const Key('enq-phone')), '9840000001');
    await tester.enterText(find.byKey(const Key('enq-subject')), 'Yonex Astrox 99 in stock?');
    await tester.tap(find.byKey(const Key('enq-save')));
    await tester.pumpAndSettle();

    final post = requests.singleWhere((r) => r.method == 'POST' && r.url.path == '/api/v1/customer-enquiries');
    final body = jsonDecode(post.body) as Map<String, dynamic>;
    expect(body['customer_name'], 'Kumar');
    expect(body['phone'], '9840000001');
    expect(body['subject'], 'Yonex Astrox 99 in stock?');
    expect(body['source'], 'pos');
    expect(body['pos_terminal_id'], 'terminal-test');
    expect((body['idempotency_key'] as String).isNotEmpty, isTrue);
    expect(find.text('Enquiry ENQ-2026-00001 saved'), findsOneWidget);
  });

  testWidgets('a manager addresses an enquiry with a resolution', (tester) async {
    final (session, requests) = _setup(canManage: true);
    await _pump(tester, session);
    expect(find.text('Only mine'), findsOneWidget);

    await tester.tap(find.byKey(const Key('enquiry-ENQ-2026-00001')));
    await tester.pumpAndSettle();
    expect(find.text('Yonex Astrox 99 in stock?'), findsWidgets);
    await tester.tap(find.byKey(const Key('enq-addressed')));
    await tester.pumpAndSettle();
    await tester.enterText(find.byType(TextField).last, 'One kept aside; collects Saturday');
    await tester.tap(find.widgetWithText(FilledButton, 'Mark addressed'));
    await tester.pumpAndSettle();

    final post = requests.singleWhere((r) => r.method == 'POST' && r.url.path == '/api/v1/customer-enquiries/eq-1/status');
    final body = jsonDecode(post.body) as Map<String, dynamic>;
    expect(body['status'], 'addressed');
    expect(body['resolution'], 'One kept aside; collects Saturday');
    expect(find.text('Resolution: One kept aside; collects Saturday'), findsOneWidget);
    expect(find.byKey(const Key('enq-addressed')), findsNothing, reason: 'nothing further to do once addressed');
  });
}
