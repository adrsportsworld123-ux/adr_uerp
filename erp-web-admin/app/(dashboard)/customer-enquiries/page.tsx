"use client";

// Customer Enquiries (erp-core-go §3.93, migrations/088): every enquiry
// taken at a till or here, worked through new → reviewed → acknowledged →
// addressed. Tabs per status with counts, "Open" (not yet addressed) by
// default; overdue follow-ups and "assigned to me" filters. With
// enquiries.manage everyone's are listed and can be moved along; with only
// enquiries.create, the ones you took. Refreshes itself, so a till's new
// enquiry shows up without reloading.
import { useCallback, useEffect, useState } from "react";
import { Plus } from "lucide-react";
import { api, ApiError } from "@/lib/api-client";
import { missingPermissionHint, usePermissions } from "@/lib/permissions";
import type { CustomerEnquiry, EnquiryList, EnquiryStatus } from "@/lib/types";
import { dateTime, localDate } from "@/lib/format";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { PageHeader } from "@/components/data/page-header";
import { Field, FilterBar, Panel, selectClass } from "@/components/data/panel";
import { StatusChip } from "@/components/data/status-chip";
import { useLiveRefresh } from "@/components/data/use-live-refresh";
import {
  ENQUIRY_STATUS_LABEL,
  ENQUIRY_STEPS,
  ENQUIRY_TYPE_LABEL,
  EnquiryDialog,
  EnquiryStatusChip,
  NewEnquiryDialog,
  PRIORITY_LABEL,
  PRIORITY_TONE,
} from "@/components/enquiries/enquiries";

const TABS: { value: "open" | EnquiryStatus | ""; label: string }[] = [
  { value: "open", label: "Open" },
  ...ENQUIRY_STEPS.map((s) => ({ value: s, label: ENQUIRY_STATUS_LABEL[s] })),
  { value: "", label: "All" },
];

export default function CustomerEnquiriesPage() {
  const { can } = usePermissions();
  const allowed = can("enquiries.create") || can("enquiries.manage");
  const [tab, setTab] = useState<(typeof TABS)[number]["value"]>("open");
  const [type, setType] = useState("");
  const [priority, setPriority] = useState("");
  const [q, setQ] = useState("");
  const [assignedMe, setAssignedMe] = useState(false);
  const [overdue, setOverdue] = useState(false);
  const [data, setData] = useState<EnquiryList | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [creating, setCreating] = useState(false);
  const [open, setOpen] = useState<string | null>(null);

  const load = useCallback(() => {
    if (!allowed) return;
    const qs = new URLSearchParams({
      ...(tab ? { status: tab } : {}),
      ...(type ? { type } : {}),
      ...(priority ? { priority } : {}),
      ...(q.trim() ? { q: q.trim() } : {}),
      ...(assignedMe ? { assigned: "me" } : {}),
      ...(overdue ? { overdue: "1" } : {}),
      limit: "200",
    });
    api
      .get<EnquiryList>(`/api/v1/customer-enquiries?${qs}`)
      .then((d) => {
        setData(d);
        setError(null);
      })
      .catch((e) => setError(e instanceof ApiError ? e.message : "Could not load the enquiries"));
  }, [allowed, tab, type, priority, q, assignedMe, overdue]);
  useEffect(load, [load]);
  useLiveRefresh(load, { enabled: allowed });

  const counts = data?.counts;
  const openCount = counts ? counts.new + counts.reviewed + counts.acknowledged : 0;
  const tabCount = (v: string) => (!counts ? null : v === "open" ? openCount : v === "" ? openCount + counts.addressed : counts[v as EnquiryStatus]);
  const today = localDate();
  const list: CustomerEnquiry[] = data?.enquiries ?? [];

  return (
    <div className="space-y-5">
      <PageHeader
        title="Customer Enquiries"
        description="What customers asked at the till or by phone, and where each one is: reviewed, acknowledged to the customer, addressed."
        actions={
          <Button disabled={!allowed} onClick={() => setCreating(true)}>
            <Plus /> New enquiry
          </Button>
        }
      />
      {!allowed && <p className="text-sm text-muted-foreground">{missingPermissionHint("enquiries.create")}</p>}

      <div role="tablist" aria-label="Status" className="flex flex-wrap gap-1 border-b">
        {TABS.map((t) => (
          <button
            key={t.label}
            role="tab"
            aria-selected={tab === t.value}
            onClick={() => setTab(t.value)}
            className={`-mb-px border-b-2 px-3 py-2 text-sm ${tab === t.value ? "border-primary font-medium" : "border-transparent text-muted-foreground hover:text-foreground"}`}
          >
            {t.label}
            {tabCount(t.value) !== null && <span className="ms-1.5 rounded-full bg-muted px-1.5 text-xs tabular">{tabCount(t.value)}</span>}
          </button>
        ))}
      </div>

      <FilterBar>
        <Field label="Search" htmlFor="eq-q">
          <Input id="eq-q" type="search" placeholder="Number, customer, phone, item…" value={q} onChange={(e) => setQ(e.target.value)} className="w-64" />
        </Field>
        <Field label="About" htmlFor="eq-type">
          <select id="eq-type" value={type} onChange={(e) => setType(e.target.value)} className={selectClass}>
            <option value="">Anything</option>
            {Object.entries(ENQUIRY_TYPE_LABEL).map(([v, l]) => (
              <option key={v} value={v}>
                {l}
              </option>
            ))}
          </select>
        </Field>
        <Field label="Priority" htmlFor="eq-priority">
          <select id="eq-priority" value={priority} onChange={(e) => setPriority(e.target.value)} className={selectClass}>
            <option value="">Any</option>
            {Object.entries(PRIORITY_LABEL).map(([v, l]) => (
              <option key={v} value={v}>
                {l}
              </option>
            ))}
          </select>
        </Field>
        <label className="flex h-9 items-center gap-2 text-sm">
          <input type="checkbox" checked={overdue} onChange={(e) => setOverdue(e.target.checked)} /> Follow-up overdue
        </label>
        {data?.can_manage && (
          <label className="flex h-9 items-center gap-2 text-sm">
            <input type="checkbox" checked={assignedMe} onChange={(e) => setAssignedMe(e.target.checked)} /> Assigned to me
          </label>
        )}
      </FilterBar>

      <Panel title={`Enquiries (${data?.total ?? 0})`} description={data && !data.can_manage ? "The enquiries you took." : undefined}>
        {error && <p className="text-sm text-destructive">{error}</p>}
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Enquiry</TableHead>
              <TableHead>Customer</TableHead>
              <TableHead>Asked about</TableHead>
              <TableHead>Priority</TableHead>
              <TableHead>Follow-up</TableHead>
              <TableHead>Status</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {list.map((e) => {
              const late = e.status !== "addressed" && !!e.follow_up_on && e.follow_up_on < today;
              return (
                <TableRow key={e.enquiry_id} className="cursor-pointer" onClick={() => setOpen(e.enquiry_id)} data-testid="enquiry-row">
                  <TableCell className="font-medium">
                    {e.enquiry_number}
                    <span className="block text-xs font-normal text-muted-foreground">
                      {dateTime(e.created_at)} · {e.source === "pos" ? "Till" : "Back office"}
                      {e.branch && ` · ${e.branch}`}
                    </span>
                  </TableCell>
                  <TableCell>
                    {e.customer_name}
                    <span className="block text-xs text-muted-foreground">{e.phone ?? e.email}</span>
                  </TableCell>
                  <TableCell className="max-w-72">
                    <span className="line-clamp-1">{e.subject}</span>
                    <span className="block text-xs text-muted-foreground">
                      {ENQUIRY_TYPE_LABEL[e.enquiry_type] ?? e.enquiry_type}
                      {e.item_text && ` · ${e.item_text}`}
                    </span>
                  </TableCell>
                  <TableCell>
                    <StatusChip status={e.priority} tone={PRIORITY_TONE[e.priority]} label={PRIORITY_LABEL[e.priority]} />
                  </TableCell>
                  <TableCell className="text-sm">
                    {e.assigned_name ?? <span className="text-muted-foreground">—</span>}
                    {e.follow_up_on && <span className={`block text-xs ${late ? "font-medium text-destructive" : "text-muted-foreground"}`}>{late ? `overdue · ${e.follow_up_on}` : e.follow_up_on}</span>}
                  </TableCell>
                  <TableCell>
                    <EnquiryStatusChip status={e.status} />
                  </TableCell>
                </TableRow>
              );
            })}
            {data && list.length === 0 && (
              <TableRow>
                <TableCell colSpan={6} className="py-6 text-center text-sm text-muted-foreground">
                  No enquiries match.
                </TableCell>
              </TableRow>
            )}
          </TableBody>
        </Table>
      </Panel>

      {creating && (
        <NewEnquiryDialog
          onClose={() => setCreating(false)}
          onDone={(e) => {
            load();
            setOpen(e.enquiry_id);
          }}
        />
      )}
      {open && <EnquiryDialog enquiryId={open} canManage={!!data?.can_manage} onClose={() => setOpen(null)} onChanged={load} />}
    </div>
  );
}
