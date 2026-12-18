"use client";

// Salary paid (erp-core-go §3.93, migrations/088): the "Pay salary" dialog,
// used from Payroll (a finalized run's payslip, amount due filled in) and
// from Salary Payments (any employee and month). It shows what is already
// paid for that employee and month, so a month isn't paid twice by
// mistake; the API also refuses more than a finalized payslip's net pay.
// Posts Dr Salaries & Wages, Cr cash / the bank account; a cheque goes on
// the cheque register to print.
import { FormEvent, useEffect, useState } from "react";
import { Loader2 } from "lucide-react";
import { toast } from "sonner";
import { api, ApiError } from "@/lib/api-client";
import type { SalaryPayment } from "@/lib/types";
import { localDate, rupees } from "@/lib/format";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Modal } from "@/components/ui/dialog";
import { selectClass } from "@/components/data/panel";
import { PartyPicker } from "@/components/data/party-picker";
import { BankAccountSelect, defaultAccount, useBankAccounts } from "@/components/banking/bank-account-select";

export const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
export const SALARY_METHOD_LABEL: Record<string, string> = { cash: "Cash", bank_transfer: "Bank transfer", cheque: "Cheque" };
export const monthLabel = (m: number, y: number) => `${MONTHS[m - 1]} ${y}`;

export type SalaryPrefill = {
  userId?: string;
  userName?: string;
  payslipId?: string;
  month?: number;
  year?: number;
  /** What is still due on the payslip: the amount starts at it. */
  due?: string;
};

export function PaySalaryDialog({ prefill, onClose, onDone }: { prefill?: SalaryPrefill; onClose: () => void; onDone: (p: SalaryPayment) => void }) {
  const accounts = useBankAccounts();
  const now = new Date();
  const lastMonth = now.getMonth() === 0 ? 12 : now.getMonth();
  const [employee, setEmployee] = useState({ id: prefill?.userId ?? "", name: prefill?.userName ?? "" });
  const [month, setMonth] = useState(String(prefill?.month ?? lastMonth));
  const [year, setYear] = useState(String(prefill?.year ?? (lastMonth === 12 ? now.getFullYear() - 1 : now.getFullYear())));
  const [amount, setAmount] = useState(prefill?.due && Number(prefill.due) > 0 ? prefill.due : "");
  const [method, setMethod] = useState("bank_transfer");
  const [paidOn, setPaidOn] = useState(localDate());
  const [reference, setReference] = useState("");
  const [chequeNumber, setChequeNumber] = useState("");
  const [notes, setNotes] = useState("");
  const [bank, setBank] = useState<string | null>(null);
  const bankAccount = bank ?? defaultAccount(accounts)?.bank_account_id ?? "";
  const [already, setAlready] = useState<{ total: string; count: number } | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // One key per dialog opening: a double click or a retry pays once.
  const [key] = useState(() => `admin-salary-${Date.now()}-${Math.random().toString(16).slice(2)}`);
  const fixed = !!prefill?.payslipId;

  useEffect(() => {
    if (!employee.id || !month || !year) return;
    const qs = new URLSearchParams({ user_id: employee.id, month, year, status: "posted" });
    let live = true;
    api
      .get<{ salary_payments: SalaryPayment[]; total_paid: string }>(`/api/v1/payroll/salary-payments?${qs}`)
      .then((d) => live && setAlready({ total: d.total_paid, count: d.salary_payments.length }))
      .catch(() => live && setAlready(null));
    return () => {
      live = false;
    };
  }, [employee.id, month, year]);

  async function save(e: FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      const p = await api.post<SalaryPayment>("/api/v1/payroll/salary-payments", {
        user_id: employee.id,
        ...(prefill?.payslipId ? { payslip_id: prefill.payslipId } : {}),
        period_month: Number(month),
        period_year: Number(year),
        amount: Number(amount),
        method,
        paid_on: paidOn,
        reference_no: reference,
        notes,
        ...(method !== "cash" && bankAccount ? { bank_account_id: bankAccount } : {}),
        ...(method === "cheque" ? { cheque_number: chequeNumber } : {}),
        idempotency_key: key,
      });
      toast.success(`${p.payment_number}: ${rupees(p.amount)} paid to ${p.employee_name}${p.issued_cheque_id ? " — the cheque is on the register to print" : ""}`);
      onDone(p);
      onClose();
    } catch (err) {
      setError(err instanceof ApiError ? err.message : "Could not record the salary payment");
    } finally {
      setBusy(false);
    }
  }

  return (
    <Modal
      open
      onOpenChange={(o) => !o && onClose()}
      title="Pay salary"
      description="Records salary paid to an employee: it posts to Salaries & Wages and shows the month as paid."
      width={640}
      footer={
        <>
          <Button variant="outline" onClick={onClose}>
            Cancel
          </Button>
          <Button type="submit" form="pay-salary" disabled={busy || !employee.id || !(Number(amount) > 0)}>
            {busy && <Loader2 className="animate-spin" aria-hidden />}
            Record payment
          </Button>
        </>
      }
    >
      <form id="pay-salary" onSubmit={save} className="space-y-4">
        <div className="grid gap-3 sm:grid-cols-3">
          <div className="flex flex-col gap-1.5 col-span-full sm:col-span-2">
            <Label>Employee</Label>
            {fixed ? (
              <p className="h-9 content-center text-sm font-medium">{employee.name}</p>
            ) : (
              <PartyPicker type="employee" value={employee.id} initialLabel={employee.name} ariaLabel="Employee" onChange={(id, name) => setEmployee({ id, name })} />
            )}
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="ps-month">Salary for</Label>
            <div className="flex gap-1.5">
              <select id="ps-month" aria-label="Month" disabled={fixed} value={month} onChange={(e) => setMonth(e.target.value)} className={selectClass}>
                {MONTHS.map((m, i) => (
                  <option key={m} value={i + 1}>
                    {m}
                  </option>
                ))}
              </select>
              <Input aria-label="Year" type="number" min="2000" max="2100" disabled={fixed} value={year} onChange={(e) => setYear(e.target.value)} className="w-24" />
            </div>
          </div>
        </div>
        {already && Number(already.total) > 0 && (
          <p className="rounded-lg border border-warn/40 bg-warn-soft p-2 text-sm" role="status">
            Already paid for {monthLabel(Number(month), Number(year))}: <strong className="tabular">{rupees(already.total)}</strong> in {already.count} payment
            {already.count === 1 ? "" : "s"}.
          </p>
        )}
        {prefill?.due && (
          <p className="text-sm text-muted-foreground">
            Due on the payslip: <span className="tabular font-medium text-foreground">{rupees(prefill.due)}</span>
          </p>
        )}
        <div className="grid gap-3 sm:grid-cols-3">
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="ps-amount">Amount</Label>
            <Input id="ps-amount" type="number" min="0.01" step="0.01" max={prefill?.due} required value={amount} onChange={(e) => setAmount(e.target.value)} />
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="ps-method">Paid by</Label>
            <select id="ps-method" value={method} onChange={(e) => setMethod(e.target.value)} className={selectClass}>
              <option value="bank_transfer">Bank transfer / UPI</option>
              <option value="cash">Cash</option>
              <option value="cheque">Cheque</option>
            </select>
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="ps-on">Paid on</Label>
            <Input id="ps-on" type="date" max={localDate()} value={paidOn} onChange={(e) => setPaidOn(e.target.value)} />
          </div>
          {method !== "cash" && (
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="ps-bank">From account</Label>
              <BankAccountSelect id="ps-bank" accounts={accounts} value={bankAccount} onChange={setBank} allowNone className="w-full" />
            </div>
          )}
          {method === "cheque" && bankAccount && (
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="ps-cheque">Cheque number</Label>
              <Input id="ps-cheque" inputMode="numeric" value={chequeNumber} onChange={(e) => setChequeNumber(e.target.value.replace(/\D/g, ""))} placeholder="The next leaf" />
            </div>
          )}
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="ps-ref">Reference</Label>
            <Input id="ps-ref" maxLength={100} value={reference} onChange={(e) => setReference(e.target.value)} placeholder="UTR / transaction no." />
          </div>
          <div className="flex flex-col gap-1.5 col-span-full">
            <Label htmlFor="ps-notes">Notes</Label>
            <Input id="ps-notes" maxLength={500} value={notes} onChange={(e) => setNotes(e.target.value)} />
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

export function CancelSalaryDialog({ payment, onClose, onDone }: { payment: SalaryPayment; onClose: () => void; onDone: () => void }) {
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState(false);
  async function submit() {
    setBusy(true);
    try {
      await api.post(`/api/v1/payroll/salary-payments/${payment.salary_payment_id}/cancel`, { reason });
      toast.success(`${payment.payment_number} cancelled and reversed`);
      onDone();
      onClose();
    } catch (e) {
      toast.error(e instanceof ApiError ? e.message : "Could not cancel the payment");
    } finally {
      setBusy(false);
    }
  }
  return (
    <Modal
      open
      onOpenChange={(o) => !o && onClose()}
      title={`Cancel ${payment.payment_number}?`}
      description={`${rupees(payment.amount)} to ${payment.employee_name} for ${monthLabel(payment.period_month, payment.period_year)}. The entry is reversed today${payment.issued_cheque_id ? " and the cheque is cancelled" : ""}; nothing is deleted.`}
      footer={
        <>
          <Button variant="outline" onClick={onClose}>
            Keep it
          </Button>
          <Button variant="destructive" disabled={busy || !reason.trim()} onClick={submit}>
            {busy && <Loader2 className="animate-spin" aria-hidden />}
            Cancel payment
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-1.5">
        <Label htmlFor="cs-reason">Reason</Label>
        <Input id="cs-reason" maxLength={500} value={reason} onChange={(e) => setReason(e.target.value)} />
      </div>
    </Modal>
  );
}
