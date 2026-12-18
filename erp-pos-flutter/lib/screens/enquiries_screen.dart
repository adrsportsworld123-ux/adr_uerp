import 'package:flutter/material.dart';
import 'package:provider/provider.dart';

import '../api/api_client.dart';
import '../l10n/l10n.dart';
import '../state/session.dart';
import '../ui/format.dart';

/// Customer enquiries at the till (erp-core-go §3.93; menu → "Customer
/// enquiries"). The cashier takes what a customer asked about — an item
/// not on the shelf, a price, an order — with a phone number to get back
/// to them. The back office reviews, acknowledges and addresses it; a user
/// with enquiries.manage can do that here too. Needs the server: an
/// enquiry is never queued offline, so it can't be lost silently.
class EnquiriesScreen extends StatefulWidget {
  const EnquiriesScreen({super.key});

  @override
  State<EnquiriesScreen> createState() => _EnquiriesScreenState();
}

const enquiryTypes = <String, String>{
  'product': 'Product',
  'availability': 'Availability',
  'price': 'Price / quote',
  'order': 'Order',
  'service': 'Service / repair',
  'complaint': 'Complaint',
  'feedback': 'Feedback',
  'other': 'Other',
};
const enquiryStatusLabel = <String, String>{'new': 'New', 'reviewed': 'Reviewed', 'acknowledged': 'Acknowledged', 'addressed': 'Addressed'};
const _steps = ['new', 'reviewed', 'acknowledged', 'addressed'];
const _contactLabel = <String, String>{
  'phone': 'Phone call',
  'whatsapp': 'WhatsApp',
  'sms': 'SMS',
  'email': 'Email',
  'visit': 'In person',
  'in_person': 'In person',
};

Color _statusColor(String status, ColorScheme c) => switch (status) {
      'new' => c.primary,
      'reviewed' => c.tertiary,
      'acknowledged' => Colors.orange.shade700,
      _ => Colors.green.shade700,
    };

String _shortTime(String iso) {
  final t = PosClock.parse(iso);
  if (t == null) return iso;
  String two(int v) => v.toString().padLeft(2, '0');
  return '${two(t.day)}/${two(t.month)} ${two(t.hour)}:${two(t.minute)}';
}

class _EnquiriesScreenState extends State<EnquiriesScreen> {
  EnquiryPage? _page;
  String? _error;
  String _status = 'open';
  bool _mine = true;

  @override
  void initState() {
    super.initState();
    _load();
  }

  Future<void> _load() async {
    setState(() => _error = null);
    try {
      final p = await context.read<AppSession>().api.listEnquiries(status: _status, mine: _mine);
      if (mounted) setState(() => _page = p);
    } on ApiException catch (e) {
      if (mounted) setState(() => _error = e.message);
    } catch (_) {
      if (mounted) setState(() => _error = tr('Customer enquiries need a connection to the server.'));
    }
  }

  Future<void> _new() async {
    final session = context.read<AppSession>();
    final saved = await showDialog<CustomerEnquiry>(
      context: context,
      barrierDismissible: false,
      builder: (_) => ChangeNotifierProvider<AppSession>.value(value: session, child: const EnquiryFormDialog()),
    );
    if (saved != null && mounted) {
      ScaffoldMessenger.of(context).showSnackBar(SnackBar(content: Text(tr('Enquiry {0} saved', [saved.number]))));
      _load();
    }
  }

  Future<void> _open(CustomerEnquiry e) async {
    final session = context.read<AppSession>();
    await showDialog<void>(
      context: context,
      builder: (_) => ChangeNotifierProvider<AppSession>.value(
        value: session,
        child: EnquiryDetailDialog(enquiryId: e.id, canManage: _page?.canManage ?? false),
      ),
    );
    if (mounted) _load();
  }

  @override
  Widget build(BuildContext context) {
    final page = _page;
    final theme = Theme.of(context);
    return Scaffold(
      appBar: AppBar(
        title: Text(tr('Customer enquiries')),
        actions: [IconButton(tooltip: tr('Refresh'), onPressed: _load, icon: const Icon(Icons.refresh))],
      ),
      floatingActionButton: FloatingActionButton.extended(onPressed: _new, icon: const Icon(Icons.add_comment_outlined), label: Text(tr('New enquiry'))),
      body: Column(
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          Padding(
            padding: const EdgeInsets.fromLTRB(12, 12, 12, 4),
            child: Wrap(
              spacing: 8,
              runSpacing: 8,
              crossAxisAlignment: WrapCrossAlignment.center,
              children: [
                for (final s in ['open', ..._steps, ''])
                  ChoiceChip(
                    label: Text(s == 'open'
                        ? tr('Open')
                        : s.isEmpty
                            ? tr('All')
                            : tr(enquiryStatusLabel[s]!)),
                    selected: _status == s,
                    onSelected: (_) {
                      setState(() => _status = s);
                      _load();
                    },
                  ),
                if (page?.canManage ?? false)
                  FilterChip(
                    label: Text(tr('Only mine')),
                    selected: _mine,
                    onSelected: (v) {
                      setState(() => _mine = v);
                      _load();
                    },
                  ),
              ],
            ),
          ),
          if (_error != null) Padding(padding: const EdgeInsets.all(12), child: Text(_error!, style: TextStyle(color: theme.colorScheme.error))),
          Expanded(
            child: page == null
                ? (_error == null ? const Center(child: CircularProgressIndicator()) : const SizedBox())
                : page.enquiries.isEmpty
                    ? Center(child: Text(tr('No enquiries here.')))
                    : RefreshIndicator(
                        onRefresh: _load,
                        child: ListView.separated(
                          padding: const EdgeInsets.only(bottom: 88),
                          itemCount: page.enquiries.length,
                          separatorBuilder: (_, __) => const Divider(height: 1),
                          itemBuilder: (_, i) {
                            final e = page.enquiries[i];
                            return ListTile(
                              key: Key('enquiry-${e.number}'),
                              onTap: () => _open(e),
                              title: Text(e.subject, maxLines: 1, overflow: TextOverflow.ellipsis),
                              subtitle: Text(
                                [
                                  e.number,
                                  e.customerName,
                                  if (e.phone != null) e.phone!,
                                  tr(enquiryTypes[e.enquiryType] ?? e.enquiryType),
                                  _shortTime(e.createdAt),
                                ].join(' · '),
                                maxLines: 2,
                              ),
                              trailing: _StatusPill(status: e.status, urgent: e.priority == 'urgent' || e.priority == 'high'),
                            );
                          },
                        ),
                      ),
          ),
        ],
      ),
    );
  }
}

class _StatusPill extends StatelessWidget {
  final String status;
  final bool urgent;
  const _StatusPill({required this.status, this.urgent = false});

  @override
  Widget build(BuildContext context) {
    final color = _statusColor(status, Theme.of(context).colorScheme);
    return Row(
      mainAxisSize: MainAxisSize.min,
      children: [
        if (urgent) Padding(padding: const EdgeInsets.only(right: 6), child: Icon(Icons.priority_high, size: 18, color: Colors.red.shade700)),
        Container(
          padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 4),
          decoration: BoxDecoration(color: color.withValues(alpha: 0.12), borderRadius: BorderRadius.circular(20)),
          child: Text(tr(enquiryStatusLabel[status] ?? status), style: TextStyle(color: color, fontWeight: FontWeight.w600, fontSize: 12)),
        ),
      ],
    );
  }
}

/// The enquiry form. Starts from the customer on the cart when there is
/// one; a phone number that matches exactly one customer on file links it.
class EnquiryFormDialog extends StatefulWidget {
  const EnquiryFormDialog({super.key});

  @override
  State<EnquiryFormDialog> createState() => _EnquiryFormDialogState();
}

class _EnquiryFormDialogState extends State<EnquiryFormDialog> {
  final _form = GlobalKey<FormState>();
  final _name = TextEditingController();
  final _phone = TextEditingController();
  final _email = TextEditingController();
  final _subject = TextEditingController();
  final _item = TextEditingController();
  final _qty = TextEditingController();
  final _details = TextEditingController();
  String _type = 'availability';
  String _contact = 'phone';
  String _priority = 'normal';
  String? _customerId;
  String? _customerLabel;
  bool _busy = false;
  String? _error;
  // One key per form opening: a retry after a timeout saves once.
  late final String _key = context.read<AppSession>().newIdempotencyKey();

  @override
  void initState() {
    super.initState();
    final s = context.read<AppSession>();
    if (s.attachedCustomerId != null) {
      _customerId = s.attachedCustomerId;
      _customerLabel = s.attachedCustomerName;
      _name.text = s.attachedCustomerName ?? '';
    }
  }

  @override
  void dispose() {
    for (final c in [_name, _phone, _email, _subject, _item, _qty, _details]) {
      c.dispose();
    }
    super.dispose();
  }

  Future<void> _lookupPhone() async {
    final phone = _phone.text.trim();
    if (phone.length < 6 || _customerId != null) return;
    try {
      final found = await context.read<AppSession>().api.searchCustomers(phone);
      if (!mounted || found.length != 1) return;
      final c = found.first;
      setState(() {
        _customerId = c.customerId;
        _customerLabel = c.name.isNotEmpty ? c.name : c.phone;
        if (_name.text.trim().isEmpty) _name.text = c.name;
        if (_email.text.trim().isEmpty) _email.text = c.email;
      });
    } catch (_) {
      // Not linking is fine: the enquiry keeps the typed name and phone.
    }
  }

  Future<void> _save() async {
    if (!_form.currentState!.validate()) return;
    setState(() {
      _busy = true;
      _error = null;
    });
    try {
      final e = await context.read<AppSession>().api.createEnquiry(
            customerId: _customerId,
            customerName: _name.text.trim(),
            phone: _phone.text.trim(),
            email: _email.text.trim(),
            enquiryType: _type,
            subject: _subject.text.trim(),
            itemText: _item.text.trim(),
            quantity: _qty.text.trim(),
            details: _details.text.trim(),
            preferredContact: _contact,
            priority: _priority,
            idempotencyKey: _key,
          );
      if (mounted) Navigator.pop(context, e);
    } on ApiException catch (e) {
      setState(() => _error = e.message);
    } catch (_) {
      setState(() => _error = tr('Could not reach the server. Check the connection and save again.'));
    } finally {
      if (mounted) setState(() => _busy = false);
    }
  }

  Widget _dropdown(String label, String value, Map<String, String> options, ValueChanged<String> onChanged) => DropdownButtonFormField<String>(
        isExpanded: true,
        initialValue: value,
        decoration: InputDecoration(labelText: tr(label)),
        items: [for (final o in options.entries) DropdownMenuItem(value: o.key, child: Text(tr(o.value)))],
        onChanged: _busy ? null : (v) => onChanged(v!),
      );

  @override
  Widget build(BuildContext context) {
    final wide = MediaQuery.sizeOf(context).width > 700;
    Widget pair(Widget a, Widget b) => wide
        ? Row(crossAxisAlignment: CrossAxisAlignment.start, children: [Expanded(child: a), const SizedBox(width: 12), Expanded(child: b)])
        : Column(children: [a, b]);
    return AlertDialog(
      title: Text(tr('New customer enquiry')),
      content: SizedBox(
        width: 640,
        child: Form(
          key: _form,
          child: SingleChildScrollView(
            child: Column(
              mainAxisSize: MainAxisSize.min,
              children: [
                if (_customerId != null)
                  ListTile(
                    contentPadding: EdgeInsets.zero,
                    leading: const Icon(Icons.person_pin_outlined),
                    title: Text(tr('Customer on file: {0}', [_customerLabel ?? ''])),
                    trailing: TextButton(onPressed: () => setState(() => _customerId = null), child: Text(tr('Unlink'))),
                  ),
                pair(
                  TextFormField(
                    key: const Key('enq-name'),
                    controller: _name,
                    decoration: InputDecoration(labelText: tr('Customer name')),
                    textCapitalization: TextCapitalization.words,
                    maxLength: 120,
                    validator: (v) => (v ?? '').trim().isEmpty && _customerId == null ? tr('Enter the name') : null,
                  ),
                  Focus(
                    onFocusChange: (f) => f ? null : _lookupPhone(),
                    child: TextFormField(
                      key: const Key('enq-phone'),
                      controller: _phone,
                      decoration: InputDecoration(labelText: tr('Phone')),
                      keyboardType: TextInputType.phone,
                      maxLength: 30,
                      validator: (v) => (v ?? '').trim().isEmpty && _email.text.trim().isEmpty && _customerId == null
                          ? tr('A phone or an email is needed to answer them')
                          : null,
                    ),
                  ),
                ),
                pair(
                  TextFormField(
                      controller: _email,
                      decoration: InputDecoration(labelText: tr('Email (optional)')),
                      keyboardType: TextInputType.emailAddress,
                      maxLength: 160),
                  _dropdown('Reply by', _contact, const {'phone': 'Phone call', 'whatsapp': 'WhatsApp', 'sms': 'SMS', 'email': 'Email', 'visit': 'In person'},
                      (v) => setState(() => _contact = v)),
                ),
                pair(
                  _dropdown('About', _type, enquiryTypes, (v) => setState(() => _type = v)),
                  _dropdown('Priority', _priority, const {'low': 'Low', 'normal': 'Normal', 'high': 'High', 'urgent': 'Urgent'},
                      (v) => setState(() => _priority = v)),
                ),
                TextFormField(
                  key: const Key('enq-subject'),
                  controller: _subject,
                  decoration: InputDecoration(labelText: tr('What they asked'), hintText: tr('Is the size 9 in stock? Price for 50 jerseys?')),
                  maxLength: 200,
                  validator: (v) => (v ?? '').trim().isEmpty ? tr('Say what the customer asked') : null,
                ),
                pair(
                  TextFormField(controller: _item, decoration: InputDecoration(labelText: tr('Item (product, brand, size)')), maxLength: 200),
                  TextFormField(controller: _qty, decoration: InputDecoration(labelText: tr('Quantity')), maxLength: 60),
                ),
                TextFormField(controller: _details, decoration: InputDecoration(labelText: tr('Details')), minLines: 2, maxLines: 4, maxLength: 4000),
                if (_error != null)
                  Padding(padding: const EdgeInsets.only(top: 8), child: Text(_error!, style: TextStyle(color: Theme.of(context).colorScheme.error))),
              ],
            ),
          ),
        ),
      ),
      actions: [
        TextButton(onPressed: _busy ? null : () => Navigator.pop(context), child: Text(tr('Cancel'))),
        FilledButton.icon(
          key: const Key('enq-save'),
          onPressed: _busy ? null : _save,
          icon: _busy ? const SizedBox(width: 16, height: 16, child: CircularProgressIndicator(strokeWidth: 2)) : const Icon(Icons.save_outlined),
          label: Text(tr('Save enquiry')),
        ),
      ],
    );
  }
}

/// One enquiry with its history. With enquiries.manage the next steps are
/// buttons; anyone who can see it can add a note.
class EnquiryDetailDialog extends StatefulWidget {
  final String enquiryId;
  final bool canManage;
  const EnquiryDetailDialog({super.key, required this.enquiryId, required this.canManage});

  @override
  State<EnquiryDetailDialog> createState() => _EnquiryDetailDialogState();
}

class _EnquiryDetailDialogState extends State<EnquiryDetailDialog> {
  CustomerEnquiry? _e;
  String? _error;
  bool _busy = false;

  @override
  void initState() {
    super.initState();
    _load();
  }

  Future<void> _load() async {
    try {
      final e = await context.read<AppSession>().api.getEnquiry(widget.enquiryId);
      if (mounted) setState(() => _e = e);
    } on ApiException catch (e) {
      if (mounted) setState(() => _error = e.message);
    } catch (_) {
      if (mounted) setState(() => _error = tr('Customer enquiries need a connection to the server.'));
    }
  }

  /// Asks for the text a step needs, then sends it.
  Future<void> _act(String action) async {
    final text = TextEditingController();
    var via = _e!.preferredContact == 'visit' ? 'in_person' : _e!.preferredContact;
    final required = action == 'addressed' || action == 'note';
    final title = switch (action) {
      'reviewed' => tr('Mark reviewed'),
      'acknowledged' => tr('Mark acknowledged'),
      'addressed' => tr('Mark addressed'),
      _ => tr('Add note'),
    };
    final ok = await showDialog<bool>(
      context: context,
      builder: (ctx) => StatefulBuilder(
        builder: (ctx, setLocal) => AlertDialog(
          title: Text(title),
          content: SizedBox(
            width: 420,
            child: Column(
              mainAxisSize: MainAxisSize.min,
              children: [
                if (action == 'acknowledged')
                  DropdownButtonFormField<String>(
                    isExpanded: true,
                    initialValue: via,
                    decoration: InputDecoration(labelText: tr('Customer told by')),
                    items: [
                      for (final v in ['phone', 'whatsapp', 'sms', 'email', 'in_person']) DropdownMenuItem(value: v, child: Text(tr(_contactLabel[v]!))),
                    ],
                    onChanged: (v) => setLocal(() => via = v!),
                  ),
                TextField(
                  controller: text,
                  autofocus: true,
                  minLines: 2,
                  maxLines: 5,
                  maxLength: action == 'addressed' ? 4000 : 2000,
                  decoration: InputDecoration(
                      labelText: action == 'addressed'
                          ? tr('How it was addressed')
                          : required
                              ? tr('Note')
                              : tr('Note (optional)')),
                ),
              ],
            ),
          ),
          actions: [
            TextButton(onPressed: () => Navigator.pop(ctx, false), child: Text(tr('Back'))),
            FilledButton(onPressed: () => Navigator.pop(ctx, !required || text.text.trim().isNotEmpty), child: Text(title)),
          ],
        ),
      ),
    );
    if (ok != true || !mounted) return;
    setState(() => _busy = true);
    try {
      final api = context.read<AppSession>().api;
      final note = text.text.trim();
      final e = switch (action) {
        'note' => await api.addEnquiryNote(_e!.id, note),
        'addressed' => await api.setEnquiryStatus(_e!.id, action, resolution: note),
        'acknowledged' => await api.setEnquiryStatus(_e!.id, action, acknowledgedVia: via, note: note),
        _ => await api.setEnquiryStatus(_e!.id, action, note: note),
      };
      if (mounted) setState(() => _e = e);
    } on ApiException catch (e) {
      if (mounted) ScaffoldMessenger.of(context).showSnackBar(SnackBar(content: Text(e.message)));
    } catch (_) {
      if (mounted) ScaffoldMessenger.of(context).showSnackBar(SnackBar(content: Text(tr('Could not reach the server.'))));
    } finally {
      if (mounted) setState(() => _busy = false);
    }
  }

  @override
  Widget build(BuildContext context) {
    final e = _e;
    final theme = Theme.of(context);
    final rank = e == null ? 0 : _steps.indexOf(e.status);
    return AlertDialog(
      title: Text(e == null ? tr('Enquiry') : '${e.number} · ${e.customerName}'),
      content: SizedBox(
        width: 600,
        child: e == null
            ? (_error != null ? Text(_error!) : const Center(heightFactor: 2, child: CircularProgressIndicator()))
            : SingleChildScrollView(
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  mainAxisSize: MainAxisSize.min,
                  children: [
                    Wrap(
                      spacing: 4,
                      crossAxisAlignment: WrapCrossAlignment.center,
                      children: [
                        for (var i = 0; i < _steps.length; i++) ...[
                          Icon(i <= rank ? Icons.check_circle : Icons.radio_button_unchecked,
                              size: 16, color: i <= rank ? _statusColor(_steps[i], theme.colorScheme) : theme.disabledColor),
                          Text(tr(enquiryStatusLabel[_steps[i]]!), style: TextStyle(fontWeight: i == rank ? FontWeight.w700 : FontWeight.normal)),
                          if (i < _steps.length - 1) const Text(' › '),
                        ],
                      ],
                    ),
                    const SizedBox(height: 12),
                    Text(e.subject, style: theme.textTheme.titleMedium),
                    Text(
                      [
                        tr(enquiryTypes[e.enquiryType] ?? e.enquiryType),
                        if (e.itemText != null) e.itemText!,
                        if (e.quantity != null) tr('qty {0}', [e.quantity!])
                      ].join(' · '),
                      style: theme.textTheme.bodySmall,
                    ),
                    if (e.details != null) Padding(padding: const EdgeInsets.only(top: 6), child: Text(e.details!)),
                    const SizedBox(height: 8),
                    Text([
                      if (e.phone != null) e.phone!,
                      if (e.email != null) e.email!,
                      tr('reply by {0}', [tr(_contactLabel[e.preferredContact] ?? e.preferredContact)])
                    ].join(' · ')),
                    if (e.assignedName != null || e.followUpOn != null)
                      Text(
                        [
                          if (e.assignedName != null) tr('Assigned to {0}', [e.assignedName!]),
                          if (e.followUpOn != null) tr('follow up by {0}', [e.followUpOn!])
                        ].join(' · '),
                        style: theme.textTheme.bodySmall,
                      ),
                    if (e.resolution != null)
                      Container(
                        margin: const EdgeInsets.only(top: 10),
                        padding: const EdgeInsets.all(10),
                        decoration: BoxDecoration(color: Colors.green.withValues(alpha: 0.08), borderRadius: BorderRadius.circular(8)),
                        child: Text(tr('Resolution: {0}', [e.resolution!])),
                      ),
                    const Divider(height: 24),
                    Text(tr('History'), style: theme.textTheme.titleSmall),
                    for (final v in e.events)
                      ListTile(
                        dense: true,
                        contentPadding: EdgeInsets.zero,
                        leading: const Icon(Icons.circle, size: 10),
                        title: Text('${tr(_eventLabel[v.event] ?? v.event)} · ${_shortTime(v.at)}${v.byName != null ? ' · ${v.byName}' : ''}'),
                        subtitle: v.note == null ? null : Text(v.note!),
                      ),
                  ],
                ),
              ),
      ),
      actions: e == null
          ? [TextButton(onPressed: () => Navigator.pop(context), child: Text(tr('Close')))]
          : [
              TextButton(onPressed: _busy ? null : () => _act('note'), child: Text(tr('Add note'))),
              if (widget.canManage && rank < 1) OutlinedButton(onPressed: _busy ? null : () => _act('reviewed'), child: Text(tr('Reviewed'))),
              if (widget.canManage && rank < 2) OutlinedButton(onPressed: _busy ? null : () => _act('acknowledged'), child: Text(tr('Acknowledged'))),
              if (widget.canManage && rank < 3)
                OutlinedButton(key: const Key('enq-addressed'), onPressed: _busy ? null : () => _act('addressed'), child: Text(tr('Addressed'))),
              FilledButton(onPressed: () => Navigator.pop(context), child: Text(tr('Close'))),
            ],
    );
  }
}

const _eventLabel = <String, String>{
  'created': 'Taken',
  'reviewed': 'Reviewed',
  'acknowledged': 'Acknowledged',
  'addressed': 'Addressed',
  'reopened': 'Reopened',
  'note': 'Note',
  'updated': 'Changed',
};
