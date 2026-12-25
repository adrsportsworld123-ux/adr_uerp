import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:provider/provider.dart';

import '../api/api_client.dart';
import '../l10n/l10n.dart';
import '../state/session.dart';
import '../ui/approval_pin_pad.dart';
import '../ui/format.dart';
import '../ui/open_price_dialog.dart';
import '../ui/theme.dart';
import 'attendance_screen.dart';
import 'enquiries_screen.dart';
import 'held_orders_screen.dart';
import 'orders_screen.dart';
import 'printer_settings_screen.dart';
import 'product_search_screen.dart';
import 'receipt_screen.dart';
import 'shift_screen.dart';
import 'sync_queue_screen.dart';
import 'till_reports_screen.dart';

part 'pos/cart_panel.dart';
part 'pos/dialogs.dart';
part 'pos/payment_sheet.dart';
part 'pos/product_grid.dart';
part 'pos/status_bar.dart';

/// The billing screen (Phase 12 redesign, design system §06): what a
/// cashier stares at all day, so it's one continuous scan → cart → pay flow.
///
/// - The scan field always has focus. Most counter scanners are
///   keyboard-wedge devices (they type the barcode + Enter into whatever has
///   focus), so a plain text field is the right input for real hardware;
///   typed letters also search the product grid.
/// - Every common action has a function key (F2 scan, F4 customer,
///   F7 discount, F8 hold, F9 recall, F12 pay, + − Del on the selected
///   line), so a normal sale needs no pointer at all.
/// - Layout follows the width: two panes from 1000 px (tablet landscape,
///   POS terminals, desktop), stacked panes from 640 px (tablet portrait),
///   and a single column with a cart bar below that (phones).
///
/// A camera-based scanner for phones without a scanner gun is still open.
class PosScreen extends StatefulWidget {
  const PosScreen({super.key});

  @override
  State<PosScreen> createState() => _PosScreenState();
}

class _PosScreenState extends State<PosScreen> {
  final _scanController = TextEditingController();
  final _scanFocus = FocusNode(debugLabel: 'scan');
  final _searchFocus = FocusNode(debugLabel: 'product search');
  bool _busy = false;
  String? _selectedLineId;

  /// The full product search is open in place of the grid; the cart stays.
  bool _searchOpen = false;

  @override
  void initState() {
    super.initState();
    WidgetsBinding.instance.addPostFrameCallback((_) async {
      final session = context.read<AppSession>();
      session.refreshPendingSyncCount();
      // Phase 13: when the merchant requires shifts and this till has
      // none open, start on the shift screen; billing stays closed (the
      // shift gate below) until one is opened.
      await session.refreshShift();
      session.refreshPermissions();
      session.refreshAttendance();
      if (mounted && session.sellingBlockedByShift) {
        await _openShift();
      }
    });
  }

  @override
  void dispose() {
    _scanController.dispose();
    _scanFocus.dispose();
    _searchFocus.dispose();
    super.dispose();
  }

  // ------------------------------------------------------------- helpers

  void _snack(String text) {
    if (!mounted) return;
    ScaffoldMessenger.of(context)
      ..hideCurrentSnackBar()
      ..showSnackBar(SnackBar(content: Text(text)));
  }

  Future<T?> _withBusy<T>(Future<T> Function() fn) async {
    setState(() => _busy = true);
    try {
      return await fn();
    } finally {
      if (mounted) setState(() => _busy = false);
    }
  }

  void _refocusScan() {
    if (mounted) _scanFocus.requestFocus();
  }

  void _openSearch() {
    if (context.read<AppSession>().offlineMode) return; // the search is the server's
    setState(() => _searchOpen = true);
  }

  void _closeSearch() {
    if (!_searchOpen) return;
    setState(() => _searchOpen = false);
    WidgetsBinding.instance.addPostFrameCallback((_) => _refocusScan());
  }

  /// Dialogs and sheets are routes above this screen; hand them the
  /// session explicitly so the screen works wherever its provider sits.
  Widget _scoped(Widget child) => ChangeNotifierProvider<AppSession>.value(value: context.read<AppSession>(), child: child);

  bool get _liveCart {
    final s = context.read<AppSession>();
    final o = s.currentOrder;
    return o != null && o.status == 'cart' && !s.isCurrentOrderLocal && !s.offlineMode;
  }

  OrderLine? get _selectedLine {
    final lines = context.read<AppSession>().currentOrder?.lines ?? const <OrderLine>[];
    for (final l in lines) {
      if (l.lineId == _selectedLineId) return l;
    }
    return null;
  }

  // -------------------------------------------------------------- actions

  Future<void> _onScanSubmitted(String code) async {
    final trimmed = code.trim();
    if (trimmed.isEmpty || _busy) return;
    if (_needsShift()) return;
    final session = context.read<AppSession>();
    await _withBusy(() async {
      var product = await session.scanBarcode(trimmed);
      // One code on several colours, or an item in several MRP lots in
      // stock: the cashier says which (erp-core-go migrations/083).
      if (product != null && product.choiceRequired && product.options.isNotEmpty && mounted) {
        final picked = await showScanChoice(context, product);
        if (picked == null) return;
        product = product.withOption(picked);
      }
      if (product != null && mounted) {
        // A pack barcode adds its contents (a tray of 30), a scale barcode its weight (erp-core-go migrations/076).
        if (await addProductToCart(context, session, product, product.packQty)) {
          _selectLast(session);
          _scanController.clear();
        }
      }
    });
    _refocusScan();
    if (session.lastError != null) _snack(session.lastError!);
  }

  Future<void> _addFromGrid(GridProduct item) async {
    if (_needsShift()) return;
    final session = context.read<AppSession>();
    final ok = await _withBusy(() => addProductToCart(context, session, item.lookup, 1));
    if (ok == true) {
      _selectLast(session);
    } else if (session.lastError != null) {
      _snack(session.lastError!);
    }
    _refocusScan();
  }

  void _selectLast(AppSession session) {
    final lines = session.currentOrder?.lines ?? const <OrderLine>[];
    if (lines.isNotEmpty) setState(() => _selectedLineId = lines.last.lineId);
  }

  Future<void> _stepLine(OrderLine line, double delta) async {
    if (!_liveCart) {
      _snack(_offlineReason);
      return;
    }
    final next = (double.tryParse(line.quantity) ?? 0) + delta;
    if (next < 1) return;
    final session = context.read<AppSession>();
    final ok = await _withBusy(() => session.updateLineQuantity(line.lineId, next));
    if (ok != true && session.lastError != null) _snack(session.lastError!);
    _noteClearedDiscounts(ok == true);
    _refocusScan();
  }

  /// Editing or removing a line undoes the cart's discounts on the server
  /// (each was sized against the old cart); say so, or the cashier would
  /// take payment believing the discount still stands.
  void _noteClearedDiscounts(bool ok) {
    if (ok && mounted && context.read<AppSession>().currentOrder?.discountsCleared == true) {
      _snack(tr('Discounts were removed because the cart changed. Apply them again before payment.'));
    }
  }

  Future<void> _removeLine(OrderLine line) async {
    final session = context.read<AppSession>();
    final ok = await _withBusy(() => session.removeLine(line.lineId));
    if (ok == true && _selectedLineId == line.lineId) setState(() => _selectedLineId = null);
    if (ok != true && session.lastError != null) _snack(session.lastError!);
    _noteClearedDiscounts(ok == true);
    _refocusScan();
  }

  Future<void> _editQuantity(OrderLine line) async {
    final value = await _promptText(context, title: line.productName, label: tr('Quantity'), confirm: tr('Update'));
    final qty = double.tryParse(value ?? '');
    if (qty == null || qty <= 0 || !mounted) return;
    if (line.unitDecimals == 0 && qty != qty.roundToDouble()) {
      _snack(tr('{0} is counted in whole {1}', [line.productName, line.unitSymbol ?? 'pcs']));
      return _refocusScan();
    }
    final session = context.read<AppSession>();
    final ok = await _withBusy(() => session.updateLineQuantity(line.lineId, qty));
    if (ok != true && session.lastError != null) _snack(session.lastError!);
    _noteClearedDiscounts(ok == true);
    _refocusScan();
  }

  Future<void> _pickCustomer() async {
    if (!_liveCart) return;
    final session = context.read<AppSession>();
    final result = await showDialog<_CustomerPickResult>(context: context, builder: (_) => _scoped(const _CustomerPickerDialog()));
    if (result == null) return _refocusScan();
    final ok = await _withBusy(() => _applyCustomerPick(session, result));
    if (ok != true && session.lastError != null) _snack(session.lastError!);
    if (ok == true && mounted) {
      if (session.customerChangeClearedDiscounts) {
        _snack(tr('The customer’s points and discounts came off. Apply discounts again before payment.'));
      } else if (result.clear) {
        _snack(tr('Walk-in sale — customer cleared'));
      }
    }
    _refocusScan();
  }

  Future<void> _applyDiscount() async {
    if (!_liveCart) return;
    final session = context.read<AppSession>();
    final input = await showDialog<_DiscountInput>(context: context, builder: (_) => _scoped(const _DiscountDialog()));
    if (input == null) return _refocusScan();
    final ok = await _withBusy(() => session.applyManualDiscount(
          valuePercent: input.fixed ? 0 : input.value,
          amount: input.fixed ? input.value : null,
          authorizedByCode: input.approverCode,
          authorizedPin: input.approverPin,
          reason: input.reason,
        ));
    _snack(ok == true
        ? (input.fixed ? tr('{0} discount applied', [formatRupeesNum(input.value)]) : tr('Discount applied'))
        : (session.lastError?.contains('authorizer') == true
            ? tr('The approver’s code or PIN doesn’t allow a discount this size')
            : session.lastError ?? tr('Could not apply the discount')));
    _refocusScan();
  }

  Future<void> _holdOrder() async {
    if (!_liveCart) return;
    final session = context.read<AppSession>();
    final note = await _promptText(context, title: tr('Hold this cart'), label: tr('Note (optional)'), confirm: tr('Hold'));
    if (note == null) return _refocusScan();
    final ok = await _withBusy(() => session.holdCurrentOrder(note: note.isEmpty ? null : note));
    if (ok == true) setState(() => _selectedLineId = null);
    _snack(ok == true ? tr('Cart held — recall it with F9') : (session.lastError ?? tr('Could not hold the cart')));
    _refocusScan();
  }

  Future<void> _openHeldOrders() async {
    if (context.read<AppSession>().offlineMode) {
      _snack(tr('Held orders need a connection'));
      return;
    }
    final unavailable = await Navigator.of(context).push<List<UnavailableLine>>(MaterialPageRoute(builder: (_) => const HeldOrdersScreen()));
    if (unavailable == null || !mounted) return _refocusScan();
    if (unavailable.isEmpty) {
      _snack(tr('Cart recalled'));
    } else {
      await showDialog<void>(
        context: context,
        builder: (ctx) => AlertDialog(
          title: Text(tr('Cart recalled — some items need attention')),
          content: Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              Text(tr('Stock could not be held for:')),
              const SizedBox(height: 8),
              for (final line in unavailable) Text('• ${line.reason}'),
              const SizedBox(height: 8),
              Text(tr('Remove or adjust these lines before checkout.')),
            ],
          ),
          actions: [FilledButton(onPressed: () => Navigator.pop(ctx), child: const Text('OK'))],
        ),
      );
    }
    _refocusScan();
  }

  /// When the merchant requires shifts and none is open, billing waits for
  /// one: says so and opens the shift screen. Returns whether it did.
  bool _needsShift() {
    if (!context.read<AppSession>().sellingBlockedByShift) return false;
    _snack(tr('Open a shift to start billing'));
    unawaited(_openShift());
    return true;
  }

  Future<void> _pay() async {
    final session = context.read<AppSession>();
    final order = session.currentOrder;
    if (order == null || order.status != 'cart' || order.lines.isEmpty || _busy) return;
    if (_needsShift()) return;

    final wide = MediaQuery.sizeOf(context).width >= 640;
    final result = wide
        ? await showDialog<_PaymentResult>(
            context: context,
            builder: (_) => _scoped(Dialog(
              insetPadding: const EdgeInsets.all(24),
              child: ConstrainedBox(
                constraints: const BoxConstraints(maxWidth: 560),
                child: const SingleChildScrollView(padding: EdgeInsets.all(24), child: _PaymentSheet()),
              ),
            )),
          )
        : await showModalBottomSheet<_PaymentResult>(
            context: context,
            isScrollControlled: true,
            useSafeArea: true,
            showDragHandle: true,
            builder: (ctx) => _scoped(SingleChildScrollView(
              padding: EdgeInsets.fromLTRB(16, 0, 16, 16 + MediaQuery.viewInsetsOf(ctx).bottom),
              child: const _PaymentSheet(),
            )),
          );
    if (result == null || result.payments.isEmpty) return _refocusScan();

    final ok = await _withBusy(() => session.checkout(result.payments, roundOff: result.roundOff, previousDueCollect: result.previousDueCollect));
    if (!mounted) return;
    if (ok != true) {
      if (session.lastError != null) _snack(session.lastError!);
      return _refocusScan();
    }
    final receipt = await session.fetchReceipt();
    if (!mounted) return;
    if (receipt != null) {
      await Navigator.of(context).push(MaterialPageRoute(builder: (_) => ReceiptScreen(receipt: receipt)));
    } else {
      final o = session.currentOrder!;
      await showDialog<void>(
        context: context,
        builder: (ctx) => AlertDialog(
          title: Text(tr('Sale complete')),
          content: Text(tr('Receipt {0}\nTotal {1}{2}', [o.orderNumber, formatRupees(o.payableTotal), session.isCurrentOrderLocal ? '\n${tr('Saved offline — it will sync automatically.')}' : ''])),
          actions: [FilledButton(onPressed: () => Navigator.pop(ctx), child: const Text('OK'))],
        ),
      );
    }
    session.startNewSale();
    setState(() => _selectedLineId = null);
    _refocusScan();
  }

  Future<void> _sync() async {
    final session = context.read<AppSession>();
    await _withBusy(session.syncNow);
    _snack(session.offlineMode
        ? tr('Still offline — sales are safe on this device and will sync when the connection is back')
        : session.pendingSyncCount == 0
            ? tr('All sales synced')
            : '${session.pendingSyncCount} sale(s) still waiting to sync');
  }

  /// Phase 13: history works offline too (it then shows this device's
  /// queued sales only); returns inside it need the server.
  bool _shiftScreenOpen = false;

  Future<void> _openShift() async {
    if (_shiftScreenOpen) return; // already on it
    _shiftScreenOpen = true;
    try {
      await Navigator.of(context).push(MaterialPageRoute(builder: (_) => _scoped(const ShiftScreen())));
    } finally {
      _shiftScreenOpen = false;
    }
    // After the frame: a shift just opened swaps the gate for the billing
    // layout, whose scan field takes the focus.
    WidgetsBinding.instance.addPostFrameCallback((_) => _refocusScan());
  }

  Future<void> _openAttendance() async {
    await Navigator.of(context).push(MaterialPageRoute(builder: (_) => _scoped(const AttendanceScreen())));
    if (mounted) context.read<AppSession>().refreshAttendance();
    _refocusScan();
  }

  Future<void> _openSalesHistory() async {
    await Navigator.of(context).push(MaterialPageRoute(builder: (_) => _scoped(const OrdersScreen())));
    _refocusScan();
  }

  Future<void> _onMenu(_MenuAction action) async {
    final session = context.read<AppSession>();
    switch (action) {
      case _MenuAction.heldOrders:
        await _openHeldOrders();
      case _MenuAction.salesHistory:
        await _openSalesHistory();
      case _MenuAction.tillReports:
        await Navigator.of(context).push(MaterialPageRoute(builder: (_) => _scoped(const TillReportsScreen())));
        _refocusScan();
      case _MenuAction.productSearch:
        _openSearch();
      case _MenuAction.productLookup:
        await Navigator.of(context).push(MaterialPageRoute(builder: (_) => _scoped(const ProductSearchScreen(lookupMode: true))));
        _refocusScan();
      case _MenuAction.enquiries:
        await Navigator.of(context).push(MaterialPageRoute(builder: (_) => _scoped(const EnquiriesScreen())));
        _refocusScan();
      case _MenuAction.syncNow:
        await _sync();
      case _MenuAction.syncQueue:
        await Navigator.of(context).push(MaterialPageRoute(builder: (_) => _scoped(const SyncQueueScreen())));
        _refocusScan();
      case _MenuAction.printer:
        await Navigator.of(context).push(MaterialPageRoute(builder: (_) => const PrinterSettingsScreen()));
        _refocusScan();
      case _MenuAction.signOut:
        final o = session.currentOrder;
        if (o != null && o.status == 'cart' && o.lines.isNotEmpty) {
          final ok = await showDialog<bool>(
            context: context,
            builder: (ctx) => AlertDialog(
              title: Text(tr('Sign out with items in the cart?')),
              content: Text(tr('Hold the cart first (F8) if you want to come back to it.')),
              actions: [
                TextButton(onPressed: () => Navigator.pop(ctx, false), child: Text(tr('Cancel'))),
                FilledButton(onPressed: () => Navigator.pop(ctx, true), child: Text(tr('Sign out'))),
              ],
            ),
          );
          if (ok != true) return;
        }
        session.logout();
    }
  }

  // ------------------------------------------------------------ shortcuts

  Map<ShortcutActivator, VoidCallback> get _shortcuts => {
        const SingleActivator(LogicalKeyboardKey.f2): () {
          _closeSearch();
          _scanController.selection = TextSelection(baseOffset: 0, extentOffset: _scanController.text.length);
          _scanFocus.requestFocus();
        },
        const SingleActivator(LogicalKeyboardKey.f4): _pickCustomer,
        const SingleActivator(LogicalKeyboardKey.f7): _applyDiscount,
        const SingleActivator(LogicalKeyboardKey.f8): _holdOrder,
        const SingleActivator(LogicalKeyboardKey.f6): _openSalesHistory,
        const SingleActivator(LogicalKeyboardKey.f9): _openHeldOrders,
        const SingleActivator(LogicalKeyboardKey.f12): _pay,
        const SingleActivator(LogicalKeyboardKey.numpadAdd): () => _stepSelected(1),
        const SingleActivator(LogicalKeyboardKey.numpadSubtract): () => _stepSelected(-1),
        // Plain +/−/Delete only reach here when the scan field is empty —
        // a non-empty field keeps them as text (see _keyFilter).
        const SingleActivator(LogicalKeyboardKey.equal, shift: true): () => _stepSelected(1),
        const SingleActivator(LogicalKeyboardKey.minus): () => _stepSelected(-1),
        const SingleActivator(LogicalKeyboardKey.delete): () {
          final l = _selectedLine;
          if (l != null) _removeLine(l);
        },
        const SingleActivator(LogicalKeyboardKey.escape): () => setState(() => _selectedLineId = null),
        const SingleActivator(LogicalKeyboardKey.f3): _openSearch,
      };

  void _stepSelected(double delta) {
    final l = _selectedLine;
    if (l != null) _stepLine(l, delta);
  }

  /// While the cashier is typing a search into the scan field, + − Delete
  /// are text editing, not cart commands; once the field is empty they act
  /// on the selected cart line. Function keys always work.
  KeyEventResult _keyFilter(FocusNode node, KeyEvent event) {
    if (event is! KeyDownEvent) return KeyEventResult.ignored;
    final k = event.logicalKey;
    final editingKey = k == LogicalKeyboardKey.minus || k == LogicalKeyboardKey.equal || k == LogicalKeyboardKey.delete;
    if (editingKey && _scanFocus.hasFocus && _scanController.text.isNotEmpty) return KeyEventResult.skipRemainingHandlers;
    // Typing in the product search: + − Delete are text there too.
    if (editingKey && _searchFocus.hasFocus) return KeyEventResult.skipRemainingHandlers;
    return KeyEventResult.ignored;
  }

  // --------------------------------------------------------------- layout

  @override
  Widget build(BuildContext context) {
    final session = context.watch<AppSession>();
    final theme = Theme.of(context);

    // The full search takes the grid's place, never the cart's; the grid
    // stays built underneath so its category and query are kept.
    final productPane = Stack(fit: StackFit.expand, children: [
      Offstage(
        offstage: _searchOpen,
        child: _ProductPane(
          scanController: _scanController,
          scanFocus: _scanFocus,
          busy: _busy,
          onScanSubmitted: _onScanSubmitted,
          onAdd: _addFromGrid,
          onOpenSearch: _openSearch,
        ),
      ),
      if (_searchOpen)
        Material(
          key: const Key('embedded-product-search'),
          color: theme.colorScheme.surface,
          child: ProductSearchView(
            focusNode: _searchFocus,
            onClose: _closeSearch,
            onBarcode: _onScanSubmitted,
          ),
        ),
    ]);
    Widget cartPanel() => _CartPanel(
          busy: _busy,
          selectedLineId: _selectedLineId,
          onSelect: (id) => setState(() => _selectedLineId = id),
          onStep: _stepLine,
          onRemove: _removeLine,
          onEditQuantity: _editQuantity,
          onCustomer: _pickCustomer,
          onHold: _holdOrder,
          onDiscount: _applyDiscount,
          onPay: _pay,
        );

    // No shift while the merchant requires one: the billing layout (and its
    // keys) gives way to the gate until a shift is opened. The status bar
    // and its menu stay, so the cashier can still sign out or see reports.
    final gated = session.sellingBlockedByShift;

    return Focus(
      onKeyEvent: _keyFilter,
      child: CallbackShortcuts(
        bindings: gated ? const <ShortcutActivator, VoidCallback>{} : _shortcuts,
        child: Scaffold(
          appBar: _StatusBar(busy: _busy, onSync: _sync, onShift: _openShift, onAttendance: _openAttendance, onMenu: _onMenu),
          body: Column(
            children: [
              if (session.offlineMode)
                Container(
                  key: const Key('offline-banner'),
                  width: double.infinity,
                  color: theme.pos.warnSoft,
                  padding: const EdgeInsets.symmetric(horizontal: 16, vertical: 8),
                  child: Text(
                    tr('Offline — cash, card and UPI sales continue and sync later. Discounts, customers, coupons and credit need a connection.'),
                    style: TextStyle(color: theme.pos.warn),
                  ),
                ),
              Expanded(
                child: gated ? _ShiftGate(onOpen: _openShift) : LayoutBuilder(builder: (context, constraints) {
                  final w = constraints.maxWidth;
                  if (w >= 1000) {
                    // The cart's side is physical (Localization, migrations/064:
                    // the terminal's cart side), the same in either text direction.
                    final cart = SizedBox(width: w >= 1280 ? 420 : 380, child: cartPanel());
                    return Row(
                      textDirection: TextDirection.ltr,
                      crossAxisAlignment: CrossAxisAlignment.stretch,
                      children: PosLocale.cartOnLeft ? [cart, Expanded(child: productPane)] : [Expanded(child: productPane), cart],
                    );
                  }
                  if (w >= 640) {
                    return Column(crossAxisAlignment: CrossAxisAlignment.stretch, children: [
                      Expanded(flex: 5, child: productPane),
                      Expanded(flex: 6, child: cartPanel()),
                    ]);
                  }
                  return Column(crossAxisAlignment: CrossAxisAlignment.stretch, children: [
                    Expanded(child: productPane),
                    _PhoneCartBar(
                      onOpen: () => Navigator.of(context).push(MaterialPageRoute(
                        builder: (_) => _scoped(Scaffold(appBar: AppBar(title: Text(tr('Cart'))), body: SafeArea(child: cartPanel()))),
                      )),
                    ),
                  ]);
                }),
              ),
            ],
          ),
        ),
      ),
    );
  }
}

/// Shown in place of billing while the merchant requires a shift and this
/// till has none open (Sales Policy, `shifts_required`): nothing can be
/// scanned or paid until the cashier opens one.
class _ShiftGate extends StatelessWidget {
  final VoidCallback onOpen;

  const _ShiftGate({required this.onOpen});

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Center(
      key: const Key('shift-gate'),
      child: SingleChildScrollView(
        padding: const EdgeInsets.all(24),
        child: ConstrainedBox(
          constraints: const BoxConstraints(maxWidth: 420),
          child: Column(mainAxisSize: MainAxisSize.min, children: [
            Icon(Icons.lock_outline, size: 48, color: theme.pos.warn),
            const SizedBox(height: 12),
            Text(tr('Open a shift to start billing'), style: theme.textTheme.titleLarge, textAlign: TextAlign.center),
            const SizedBox(height: 8),
            Text(
              tr('This store requires an open shift on the till before any sale. Count the cash in the drawer and open a shift.'),
              style: theme.textTheme.bodyMedium?.copyWith(color: theme.colorScheme.onSurfaceVariant),
              textAlign: TextAlign.center,
            ),
            const SizedBox(height: 20),
            FilledButton.icon(
              key: const Key('shift-gate-open'),
              autofocus: true,
              style: FilledButton.styleFrom(minimumSize: const Size(220, 52)),
              onPressed: onOpen,
              icon: const Icon(Icons.lock_open),
              label: Text(tr('Open shift')),
            ),
          ]),
        ),
      ),
    );
  }
}

/// Phone layout's bottom bar (design system §06, phone mock): item count
/// and total, opening the full cart and payment.
class _PhoneCartBar extends StatelessWidget {
  final VoidCallback onOpen;

  const _PhoneCartBar({required this.onOpen});

  @override
  Widget build(BuildContext context) {
    final session = context.watch<AppSession>();
    final pos = Theme.of(context).pos;
    final order = session.currentOrder;
    final lines = order?.lines ?? const <OrderLine>[];
    final count = lines.fold<double>(0, (s, l) => s + (double.tryParse(l.quantity) ?? 0));
    return SafeArea(
      top: false,
      child: Padding(
        padding: const EdgeInsets.fromLTRB(12, 8, 12, 12),
        child: FilledButton(
          key: const Key('phone-cart-bar'),
          style: FilledButton.styleFrom(backgroundColor: pos.pay, foregroundColor: pos.onPay, minimumSize: const Size.fromHeight(60)),
          onPressed: lines.isEmpty ? null : onOpen,
          child: Row(children: [
            Expanded(
              child: Text(lines.isEmpty
                  ? tr('Cart is empty')
                  : '${count == 1 ? tr('1 item') : tr('{0} items', [formatQty(count.toString())])} · ${formatRupees(order!.grandTotal)}'),
            ),
            Text(tr('Review & pay')),
            const Icon(Icons.chevron_right),
          ]),
        ),
      ),
    );
  }
}
