"use client";

// Customer enquiries (erp-core-go §3.93, migrations/088): labels, the
// "New enquiry" dialog and the enquiry dialog that moves one through
// new → reviewed → acknowledged → addressed (and reopens it), with notes,
// assignment and its history. enquiries.create takes one; enquiries.manage
// does the rest — the API decides, these only hide what it would refuse.
import { FormEvent, useCallback, useEffect, useState } from "react";
import { Loader2 } from "lucide-react";
import { toast } from "sonner";
import { api, ApiError } from "@/lib/api-client";
import type { CustomerEnquiry, EnquiryStatus } from "@/lib/types";
import { dateTime, localDate } from "@/lib/format";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Modal } from "@/components/ui/dialog";
import { selectClass } from "@/components/data/panel";
import { StatusChip, Tone } from "@/components/data/status-chip";
import { PartyPicker } from "@/components/data/party-picker";

const message = (e: unknown, fallback: string) => (e instanceof ApiError ? e.message : fallback);
const textareaClass = "min-h-20 w-full rounded-lg border bg-card px-3 py-2 text-sm";

export const ENQUIRY_STEPS: EnquiryStatus[] = ["new", "reviewed", "acknowledged", "addressed"];
export const ENQUIRY_STATUS_LABEL: Record<EnquiryStatus, string> = { new: "New", reviewed: "Reviewed", acknowledged: "Acknowledged", addressed: "Addressed" };
export const ENQUIRY_STATUS_TONE: Record<EnquiryStatus, Tone> = { new: "info", reviewed: "plum", acknowledged: "warn", addressed: "ok" };
export const ENQUIRY_TYPE_LABEL: Record<string, string> = {
  product: "Product",
  price: "Price / quote",
  availability: "Availability",
  order: "Order",
  service: "Service / repair",
  complaint: "Complaint",
  feedback: "Feedback",
  other: "Other",
};
export const PRIORITY_LABEL: Record<string, string> = { low: "Low", normal: "Normal", high: "High", urgent: "Urgent" };
export const PRIORITY_TONE: Record<string, Tone> = { low: "muted", normal: "muted", high: "warn", urgent: "bad" };
export const CONTACT_LABEL: Record<string, string> = { phone: "Phone call", whatsapp: "WhatsApp", sms: "SMS", email: "Email", visit: "In person", in_person: "In person" };
const EVENT_LABEL: Record<string, string> = {
  created: "Taken",
  reviewed: "Reviewed",
  acknowledged: "Acknowledged",
  addressed: "Addressed",
  reopened: "Reopened",
  note: "Note",
  updated: "Changed",
};

export function EnquiryStatusChip({ status }: { status: EnquiryStatus }) {
  return <StatusChip status={status} tone={ENQUIRY_STATUS_TONE[status]} label={ENQUIRY_STATUS_LABEL[status]} />;
}

/** The four steps as a row of dots, the reached ones filled. */
export function EnquiryProgress({ status }: { status: EnquiryStatus }) {
  const at = ENQUIRY_STEPS.indexOf(status);
  return (
    <ol className="flex flex-wrap items-center gap-1 text-xs" aria-label={`Progress: ${ENQUIRY_STATUS_LABEL[status]}`}>
      {ENQUIRY_STEPS.map((s, i) => (
        <li key={s} className="flex items-center gap-1">
          <span className={`size-2 rounded-full ${i <= at ? "bg-primary" : "bg-muted-foreground/30"}`} aria-hidden />
          <span className={i <= at ? "font-medium" : "text-muted-foreground"}>{ENQUIRY_STATUS_LABEL[s]}</span>
          {i < ENQUIRY_STEPS.length - 1 && <span className="text-muted-foreground" aria-hidden>›</span>}
        </li>
      ))}
    </ol>
  );
}

export function NewEnquiryDialog({ onClose, onDone }: { onClose: () => void; onDone: (e: CustomerEnquiry) => void }) {
  const [customer, setCustomer] = useState({ id: "", name: "" });
  const [f, setF] = useState({
    customer_name: "",
    phone: "",
    email: "",
    enquiry_type: "product",
    subject: "",
    item_text: "",
    quantity: "",
    details: "",
    preferred_contact: "phone",
    priority: "normal",
    follow_up_on: "",
  });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // One key per dialog opening: a double click or a retry saves once.
  const [key] = useState(() => `admin-enq-${Date.now()}-${Math.random().toString(16).slice(2)}`);
  const set = (k: keyof typeof f, v: string) => setF({ ...f, [k]: v });
  const contactOk = !!customer.id || f.phone.trim() !== "" || f.email.trim() !== "";
  const nameOk = !!customer.id || f.customer_name.trim() !== "";

  async function save(e: FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      const saved = await api.post<CustomerEnquiry>("/api/v1/customer-enquiries", {
        ...f,
        ...(customer.id ? { customer_id: customer.id } : {}),
        source: "web_admin",
        idempotency_key: key,
      });
      toast.success(`Enquiry ${saved.enquiry_number} saved`);
      onDone(saved);
      onClose();
    } catch (err) {
      setError(message(err, "Could not save the enquiry"));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Modal
      open
      onOpenChange={(o) => !o && onClose()}
      title="New customer enquiry"
      description="What the customer asked about, and how to get back to them."
      width={720}
      footer={
        <>
          <Button variant="outline" onClick={onClose}>
            Cancel
          </Button>
          <Button type="submit" form="new-enquiry" disabled={busy || !f.subject.trim() || !nameOk || !contactOk}>
            {busy && <Loader2 className="animate-spin" aria-hidden />}
            Save enquiry
          </Button>
        </>
      }
    >
      <form id="new-enquiry" onSubmit={save} className="space-y-4">
        <fieldset className="grid gap-3 rounded-lg border p-3 sm:grid-cols-3">
          <legend className="px-1 text-sm font-medium">Customer</legend>
          <div className="col-span-full flex flex-col gap-1.5">
            <Label>A customer on file (optional)</Label>
            <PartyPicker type="customer" value={customer.id} initialLabel={customer.name} ariaLabel="Customer on file" onChange={(id, name) => setCustomer({ id, name })} />
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="ne-name">Name{customer.id ? " (from file if empty)" : ""}</Label>
            <Input id="ne-name" maxLength={120} value={f.customer_name} onChange={(e) => set("customer_name", e.target.value)} />
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="ne-phone">Phone</Label>
            <Input id="ne-phone" type="tel" maxLength={30} value={f.phone} onChange={(e) => set("phone", e.target.value)} />
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="ne-email">Email</Label>
            <Input id="ne-email" type="email" maxLength={160} value={f.email} onChange={(e) => set("email", e.target.value)} />
          </div>
          {!contactOk && <p className="col-span-full text-xs text-muted-foreground">A phone number or an email is needed to answer the customer.</p>}
        </fieldset>
        <div className="grid gap-3 sm:grid-cols-3">
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="ne-type">About</Label>
            <select id="ne-type" value={f.enquiry_type} onChange={(e) => set("enquiry_type", e.target.value)} className={selectClass}>
              {Object.entries(ENQUIRY_TYPE_LABEL).map(([v, l]) => (
                <option key={v} value={v}>
                  {l}
                </option>
              ))}
            </select>
          </div>
          <div className="flex flex-col gap-1.5 col-span-full sm:col-span-2">
            <Label htmlFor="ne-subject">What they asked</Label>
            <Input id="ne-subject" required maxLength={200} value={f.subject} onChange={(e) => set("subject", e.target.value)} placeholder="Is the size 9 in stock? Price for 50 jerseys?" />
          </div>
          <div className="flex flex-col gap-1.5 col-span-full sm:col-span-2">
            <Label htmlFor="ne-item">Item</Label>
            <Input id="ne-item" maxLength={200} value={f.item_text} onChange={(e) => set("item_text", e.target.value)} placeholder="Product, brand, model, size…" />
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="ne-qty">Quantity</Label>
            <Input id="ne-qty" maxLength={60} value={f.quantity} onChange={(e) => set("quantity", e.target.value)} />
          </div>
          <div className="col-span-full flex flex-col gap-1.5">
            <Label htmlFor="ne-details">Details</Label>
            <textarea id="ne-details" maxLength={4000} value={f.details} onChange={(e) => set("details", e.target.value)} className={textareaClass} />
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="ne-contact">Reply by</Label>
            <select id="ne-contact" value={f.preferred_contact} onChange={(e) => set("preferred_contact", e.target.value)} className={selectClass}>
              {["phone", "whatsapp", "sms", "email", "visit"].map((v) => (
                <option key={v} value={v}>
                  {CONTACT_LABEL[v]}
                </option>
              ))}
            </select>
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="ne-priority">Priority</Label>
            <select id="ne-priority" value={f.priority} onChange={(e) => set("priority", e.target.value)} className={selectClass}>
              {Object.entries(PRIORITY_LABEL).map(([v, l]) => (
                <option key={v} value={v}>
                  {l}
                </option>
              ))}
            </select>
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="ne-follow">Follow up on</Label>
            <Input id="ne-follow" type="date" min={localDate()} value={f.follow_up_on} onChange={(e) => set("follow_up_on", e.target.value)} />
          </div>
        </div>
        {error && (
          <p role="alert" className="text-sm text-destructive">
            {error}
          </p>
        )}
      </form>
    </Modal>
  );
}

type Action = "reviewed" | "acknowledged" | "addressed" | "reopen" | "note" | null;

export function EnquiryDialog({ enquiryId, canManage, onClose, onChanged }: { enquiryId: string; canManage: boolean; onClose: () => void; onChanged: () => void }) {
  const [e, setE] = useState<CustomerEnquiry | null>(null);
  const [action, setAction] = useState<Action>(null);
  const [note, setNote] = useState("");
  const [via, setVia] = useState("phone");
  const [assignee, setAssignee] = useState<{ id: string; name: string } | null>(null);
  const [busy, setBusy] = useState(false);

  const load = useCallback(() => {
    api
      .get<CustomerEnquiry>(`/api/v1/customer-enquiries/${enquiryId}`)
      .then(setE)
      .catch((err) => toast.error(message(err, "Could not load the enquiry")));
  }, [enquiryId]);
  useEffect(load, [load]);

  function start(a: Action) {
    setAction(a);
    setNote("");
    if (a === "acknowledged" && e) setVia(e.preferred_contact === "visit" ? "in_person" : e.preferred_contact);
  }

  async function run(fn: () => Promise<CustomerEnquiry>, done: string) {
    setBusy(true);
    try {
      setE(await fn());
      setAction(null);
      setNote("");
      toast.success(done);
      onChanged();
    } catch (err) {
      toast.error(message(err, "Could not update the enquiry"));
    } finally {
      setBusy(false);
    }
  }

  function submit() {
    if (!e || !action) return;
    const path = `/api/v1/customer-enquiries/${e.enquiry_id}`;
    if (action === "note") return run(() => api.post<CustomerEnquiry>(`${path}/notes`, { note }), "Note added");
    if (action === "reopen") return run(() => api.post<CustomerEnquiry>(`${path}/reopen`, { reason: note }), "Enquiry reopened");
    const body =
      action === "addressed" ? { status: action, resolution: note } : action === "acknowledged" ? { status: action, acknowledged_via: via, note } : { status: action, note };
    return run(() => api.post<CustomerEnquiry>(`${path}/status`, body), `Marked ${ENQUIRY_STATUS_LABEL[action].toLowerCase()}`);
  }

  function patch(body: Record<string, string>, done: string) {
    if (!e) return;
    return run(() => api.patch<CustomerEnquiry>(`/api/v1/customer-enquiries/${e.enquiry_id}`, body), done);
  }

  const rank = e ? ENQUIRY_STEPS.indexOf(e.status) : 0;
  const needsText = action === "addressed" || action === "reopen" || action === "note";
  const actionLabel: Record<Exclude<Action, null>, string> = {
    reviewed: "Mark reviewed",
    acknowledged: "Mark acknowledged",
    addressed: "Mark addressed",
    reopen: "Reopen",
    note: "Add note",
  };
  const textLabel = action === "addressed" ? "How it was addressed (resolution)" : action === "reopen" ? "Why it is reopened" : action === "note" ? "Note" : "Note (optional)";

  return (
    <Modal open onOpenChange={(o) => !o && onClose()} title={e ? `${e.enquiry_number} · ${e.customer_name}` : "Enquiry"} width={760} footer={<Button onClick={onClose}>Done</Button>}>
      {!e ? (
        <p className="text-sm text-muted-foreground">Loading…</p>
      ) : (
        <div className="space-y-4">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <EnquiryProgress status={e.status} />
            <div className="flex items-center gap-2">
              <StatusChip status={e.priority} tone={PRIORITY_TONE[e.priority]} label={PRIORITY_LABEL[e.priority]} />
              <EnquiryStatusChip status={e.status} />
            </div>
          </div>
          <div className="rounded-lg border p-3 text-sm">
            <p className="font-medium">{e.subject}</p>
            <p className="mt-1 text-xs text-muted-foreground">
              {ENQUIRY_TYPE_LABEL[e.enquiry_type] ?? e.enquiry_type}
              {e.item_text && ` · ${e.item_text}`}
              {e.quantity && ` · qty ${e.quantity}`}
            </p>
            {e.details && <p className="mt-2 whitespace-pre-wrap">{e.details}</p>}
          </div>
          <dl className="grid gap-2 text-sm grid-cols-2 sm:grid-cols-4">
            <div>
              <dt className="text-xs text-muted-foreground">Contact</dt>
              <dd>
                {e.phone && <span className="block">{e.phone}</span>}
                {e.email && <span className="block break-all">{e.email}</span>}
              </dd>
            </div>
            <div>
              <dt className="text-xs text-muted-foreground">Reply by</dt>
              <dd>{CONTACT_LABEL[e.preferred_contact] ?? e.preferred_contact}</dd>
            </div>
            <div>
              <dt className="text-xs text-muted-foreground">Taken</dt>
              <dd>
                {dateTime(e.created_at)}
                <span className="block text-xs text-muted-foreground">
                  {e.source === "pos" ? "At the till" : "Back office"}
                  {e.created_by_name && ` · ${e.created_by_name}`}
                  {e.branch && ` · ${e.branch}`}
                </span>
              </dd>
            </div>
            <div>
              <dt className="text-xs text-muted-foreground">Follow-up</dt>
              <dd>
                {e.assigned_name ?? "Unassigned"}
                <span className="block text-xs text-muted-foreground">{e.follow_up_on ? `by ${e.follow_up_on}` : "no date"}</span>
              </dd>
            </div>
          </dl>
          {e.resolution && (
            <div className="rounded-lg border border-pay/40 bg-pay-soft p-3 text-sm">
              <span className="block text-xs font-medium">Resolution</span>
              <p className="whitespace-pre-wrap">{e.resolution}</p>
            </div>
          )}

          {!action && (
            <div className="flex flex-wrap gap-2">
              {canManage && rank < 1 && <Button onClick={() => start("reviewed")}>Mark reviewed</Button>}
              {canManage && rank < 2 && (
                <Button variant={rank < 1 ? "outline" : "default"} onClick={() => start("acknowledged")}>
                  Mark acknowledged
                </Button>
              )}
              {canManage && rank < 3 && (
                <Button variant={rank < 2 ? "outline" : "default"} onClick={() => start("addressed")}>
                  Mark addressed
                </Button>
              )}
              {canManage && rank >= 2 && (
                <Button variant="outline" onClick={() => start("reopen")}>
                  Reopen
                </Button>
              )}
              <Button variant="ghost" onClick={() => start("note")}>
                Add note
              </Button>
            </div>
          )}
          {action && (
            <div className="space-y-3 rounded-lg border p-3">
              {action === "acknowledged" && (
                <div className="flex flex-col gap-1.5 sm:w-56">
                  <Label htmlFor="eq-via">Customer told by</Label>
                  <select id="eq-via" value={via} onChange={(ev) => setVia(ev.target.value)} className={selectClass}>
                    {["phone", "whatsapp", "sms", "email", "in_person"].map((v) => (
                      <option key={v} value={v}>
                        {CONTACT_LABEL[v]}
                      </option>
                    ))}
                  </select>
                </div>
              )}
              <div className="flex flex-col gap-1.5">
                <Label htmlFor="eq-note">{textLabel}</Label>
                <textarea id="eq-note" maxLength={action === "addressed" ? 4000 : 2000} value={note} onChange={(ev) => setNote(ev.target.value)} className={textareaClass} />
              </div>
              <div className="flex justify-end gap-2">
                <Button variant="ghost" onClick={() => setAction(null)}>
                  Back
                </Button>
                <Button disabled={busy || (needsText && !note.trim())} onClick={submit}>
                  {busy && <Loader2 className="animate-spin" aria-hidden />}
                  {actionLabel[action]}
                </Button>
              </div>
            </div>
          )}

          {canManage && !action && (
            <details className="rounded-lg border p-3 text-sm">
              <summary className="cursor-pointer font-medium">Assign, priority, follow-up date</summary>
              <div className="mt-3 grid gap-3 sm:grid-cols-3 sm:items-end">
                <div className="flex flex-col gap-1.5 col-span-full sm:col-span-2">
                  <Label>Assign to</Label>
                  <PartyPicker
                    type="employee"
                    value={assignee?.id ?? e.assigned_to ?? ""}
                    initialLabel={assignee?.name ?? e.assigned_name}
                    ariaLabel="Assign to"
                    onChange={(id, name) => {
                      setAssignee({ id, name });
                      patch({ assigned_to: id }, id ? `Assigned to ${name}` : "Unassigned");
                    }}
                  />
                </div>
                <div className="flex flex-col gap-1.5">
                  <Label htmlFor="eq-priority">Priority</Label>
                  <select id="eq-priority" value={e.priority} disabled={busy} onChange={(ev) => patch({ priority: ev.target.value }, "Priority changed")} className={selectClass}>
                    {Object.entries(PRIORITY_LABEL).map(([v, l]) => (
                      <option key={v} value={v}>
                        {l}
                      </option>
                    ))}
                  </select>
                </div>
                <div className="flex flex-col gap-1.5">
                  <Label htmlFor="eq-follow">Follow up on</Label>
                  <Input id="eq-follow" type="date" value={e.follow_up_on ?? ""} disabled={busy} onChange={(ev) => patch({ follow_up_on: ev.target.value }, "Follow-up date changed")} />
                </div>
              </div>
            </details>
          )}

          <div>
            <h3 className="mb-2 text-sm font-semibold">History</h3>
            <ol className="space-y-2 border-s ps-4 text-sm">
              {(e.events ?? []).map((v, i) => (
                <li key={i} className="relative">
                  <span className="absolute -start-[1.32rem] top-1.5 size-2 rounded-full bg-primary" aria-hidden />
                  <span className="font-medium">{EVENT_LABEL[v.event] ?? v.event}</span>
                  <span className="text-xs text-muted-foreground">
                    {" "}
                    · {dateTime(v.created_at)}
                    {v.performed_by_name && ` · ${v.performed_by_name}`}
                  </span>
                  {v.note && <p className="whitespace-pre-wrap text-muted-foreground">{v.note}</p>}
                </li>
              ))}
            </ol>
          </div>
        </div>
      )}
    </Modal>
  );
}
