"use client";

// Salary Payments (erp-core-go §3.93, migrations/088): salary actually paid
// to employees, by month, with "Pay salary" for anyone (a shop without
// payroll runs pays fixed wages here) and cancel (the entry is reversed,
// nothing deleted). A finalized payroll run's payslips are paid from the
// Payroll page, where each shows paid / partly paid / unpaid. payroll.manage.
import { useCallback, useEffect, useState } from "react";
import Link from "next/link";
import { Plus } from "lucide-react";
import { api, ApiError } from "@/lib/api-client";
import { missingPermissionHint, usePermissions } from "@/lib/permissions";
import type { SalaryPayment } from "@/lib/types";
import { dateTime, rupees } from "@/lib/format";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { PageHeader } from "@/components/data/page-header";
import { Field, FilterBar, Panel, selectClass } from "@/components/data/panel";
import { StatusChip } from "@/components/data/status-chip";
import { CancelSalaryDialog, MONTHS, PaySalaryDialog, SALARY_METHOD_LABEL, monthLabel } from "@/components/payroll/salary-payment";

export default function SalaryPaymentsPage() {
  const { can } = usePermissions();
  const allowed = can("payroll.manage");
  const now = new Date();
  const [month, setMonth] = useState("");
  const [year, setYear] = useState(String(now.getFullYear()));
  const [status, setStatus] = useState("posted");
  const [q, setQ] = useState("");
  const [rows, setRows] = useState<SalaryPayment[]>([]);
  const [total, setTotal] = useState("0");
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [paying, setPaying] = useState(false);
  const [cancelling, setCancelling] = useState<SalaryPayment | null>(null);

  const load = useCallback(() => {
    if (!allowed) return;
    const qs = new URLSearchParams({ ...(month ? { month } : {}), ...(year ? { year } : {}), ...(status ? { status } : {}), ...(q.trim() ? { q: q.trim() } : {}) });
    api
      .get<{ salary_payments: SalaryPayment[]; total_paid: string }>(`/api/v1/payroll/salary-payments?${qs}`)
      .then((d) => {
        setRows(d.salary_payments);
        setTotal(d.total_paid);
        setError(null);
      })
      .catch((e) => setError(e instanceof ApiError ? e.message : "Could not load the salary payments"))
      .finally(() => setLoading(false));
  }, [allowed, month, year, status, q]);
  useEffect(load, [load]);

  return (
    <div className="space-y-5">
      <PageHeader
        title="Salary Payments"
        description="Salary paid to employees, month by month. Each payment is booked to Salaries & Wages."
        actions={
          <>
            <Link href="/payroll" className="text-sm text-muted-foreground underline-offset-4 hover:underline">
              Pay from a payroll run
            </Link>
            <Button disabled={!allowed} onClick={() => setPaying(true)}>
              <Plus /> Pay salary
            </Button>
          </>
        }
      />
      {!allowed && <p className="text-sm text-muted-foreground">{missingPermissionHint("payroll.manage")}</p>}
      <FilterBar>
        <Field label="Month" htmlFor="sp-month">
          <select id="sp-month" value={month} onChange={(e) => setMonth(e.target.value)} className={selectClass}>
            <option value="">Every month</option>
            {MONTHS.map((m, i) => (
              <option key={m} value={i + 1}>
                {m}
              </option>
            ))}
          </select>
        </Field>
        <Field label="Year" htmlFor="sp-year">
          <Input id="sp-year" type="number" min="2000" max="2100" value={year} onChange={(e) => setYear(e.target.value)} className="w-24" />
        </Field>
        <Field label="Status" htmlFor="sp-status">
          <select id="sp-status" value={status} onChange={(e) => setStatus(e.target.value)} className={selectClass}>
            <option value="posted">Paid</option>
            <option value="cancelled">Cancelled</option>
            <option value="">All</option>
          </select>
        </Field>
        <Field label="Search" htmlFor="sp-q">
          <Input id="sp-q" type="search" placeholder="Employee, code or payment no." value={q} onChange={(e) => setQ(e.target.value)} className="w-56" />
        </Field>
      </FilterBar>
      <Panel title={`Payments (${rows.length})`} description={`${rupees(total)} paid`}>
        {error && <p className="text-sm text-destructive">{error}</p>}
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Payment</TableHead>
              <TableHead>Employee</TableHead>
              <TableHead>For</TableHead>
              <TableHead>Paid by</TableHead>
              <TableHead className="text-right">Amount</TableHead>
              <TableHead>Status</TableHead>
              <TableHead />
            </TableRow>
          </TableHeader>
          <TableBody>
            {rows.map((p) => (
              <TableRow key={p.salary_payment_id} data-testid="salary-row">
                <TableCell className="font-medium">
                  {p.payment_number}
                  <span className="block text-xs font-normal text-muted-foreground">
                    {p.paid_on}
                    {p.created_by_name && ` · ${p.created_by_name}`}
                  </span>
                </TableCell>
                <TableCell>
                  {p.employee_name}
                  {p.employee_code && <span className="block text-xs text-muted-foreground">{p.employee_code}</span>}
                </TableCell>
                <TableCell>
                  {monthLabel(p.period_month, p.period_year)}
                  <span className="block text-xs text-muted-foreground">
                    {p.payslip_id ? (p.due !== null && p.due !== undefined && Number(p.due) > 0 ? `payslip · ${rupees(p.due)} still due` : "payslip · paid in full") : "no payslip"}
                  </span>
                </TableCell>
                <TableCell className="text-sm">
                  {SALARY_METHOD_LABEL[p.method] ?? p.method}
                  <span className="block text-xs text-muted-foreground">
                    {[p.bank_account, p.cheque_number && `cheque ${p.cheque_number}`, p.reference_no].filter(Boolean).join(" · ")}
                  </span>
                </TableCell>
                <TableCell className="tabular text-right">{rupees(p.amount)}</TableCell>
                <TableCell>
                  {p.status === "posted" ? (
                    <StatusChip status="paid" label="Paid" />
                  ) : (
                    <span title={p.cancel_reason ?? ""}>
                      <StatusChip status="cancelled" />
                      {p.cancelled_at && <span className="block text-xs text-muted-foreground">{dateTime(p.cancelled_at)}</span>}
                    </span>
                  )}
                </TableCell>
                <TableCell className="text-right">
                  {p.status === "posted" && (
                    <Button size="sm" variant="ghost" onClick={() => setCancelling(p)}>
                      Cancel
                    </Button>
                  )}
                </TableCell>
              </TableRow>
            ))}
            {!loading && rows.length === 0 && allowed && (
              <TableRow>
                <TableCell colSpan={7} className="py-6 text-center text-sm text-muted-foreground">
                  No salary payments match.
                </TableCell>
              </TableRow>
            )}
          </TableBody>
        </Table>
      </Panel>
      {paying && <PaySalaryDialog onClose={() => setPaying(false)} onDone={load} />}
      {cancelling && <CancelSalaryDialog payment={cancelling} onClose={() => setCancelling(null)} onDone={load} />}
    </div>
  );
}
