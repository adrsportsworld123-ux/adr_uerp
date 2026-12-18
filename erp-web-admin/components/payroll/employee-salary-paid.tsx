"use client";

// One employee's salary paid (erp-core-go §3.93,
// GET /payroll/employees/{id}/salary-payments): the employee's own record
// of what was paid, month by month. HR › Employees shows it with a "Pay
// salary" button (payroll.manage); My Leave & Payslips shows the signed-in
// employee their own (posted only). Renders nothing when the plan has no
// payroll or the API refuses, so neither page changes for those merchants.
import { useCallback, useEffect, useState } from "react";
import { api } from "@/lib/api-client";
import type { SalaryPayment } from "@/lib/types";
import { rupees, shortDate } from "@/lib/format";
import { usePermissions } from "@/lib/permissions";
import { Button } from "@/components/ui/button";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { StatusChip } from "@/components/data/status-chip";
import { Panel } from "@/components/data/panel";
import {
  PaySalaryDialog,
  SALARY_METHOD_LABEL,
  monthLabel,
} from "@/components/payroll/salary-payment";

export function EmployeeSalaryPaid({
  userId,
  userName,
  mine = false,
}: {
  userId: string;
  userName: string;
  mine?: boolean;
}) {
  const { has, can } = usePermissions();
  const [rows, setRows] = useState<SalaryPayment[] | null>(null);
  const [total, setTotal] = useState("0");
  const [failed, setFailed] = useState(false);
  const [paying, setPaying] = useState(false);
  const enabled = has("payroll") && (mine || can("payroll.manage"));

  const load = useCallback(() => {
    if (!enabled || !userId) return;
    api
      .get<{ salary_payments: SalaryPayment[]; total_paid: string }>(
        `/api/v1/payroll/employees/${userId}/salary-payments`,
      )
      .then((d) => {
        setRows(d.salary_payments);
        setTotal(d.total_paid);
        setFailed(false);
      })
      .catch(() => setFailed(true));
  }, [enabled, userId]);
  useEffect(load, [load]);

  if (!enabled || failed) return null;

  const table = (
    <Table>
      <TableHeader>
        <TableRow>
          <TableHead>Month</TableHead>
          <TableHead>Paid on</TableHead>
          <TableHead>How</TableHead>
          <TableHead>Number</TableHead>
          <TableHead className="text-right">Amount</TableHead>
          {!mine && <TableHead>Status</TableHead>}
        </TableRow>
      </TableHeader>
      <TableBody>
        {(rows ?? []).map((p) => (
          <TableRow
            key={p.salary_payment_id}
            className={
              p.status === "cancelled" ? "text-muted-foreground" : undefined
            }
          >
            <TableCell>{monthLabel(p.period_month, p.period_year)}</TableCell>
            <TableCell>{shortDate(p.paid_on)}</TableCell>
            <TableCell>
              {SALARY_METHOD_LABEL[p.method] ?? p.method}
              {p.cheque_number && (
                <span className="text-xs text-muted-foreground">
                  {" "}
                  · #{p.cheque_number}
                </span>
              )}
              {!p.cheque_number && p.reference_no && (
                <span className="text-xs text-muted-foreground">
                  {" "}
                  · {p.reference_no}
                </span>
              )}
            </TableCell>
            <TableCell className="text-xs">{p.payment_number}</TableCell>
            <TableCell className="tabular text-right">
              {rupees(p.amount)}
            </TableCell>
            {!mine && (
              <TableCell title={p.cancel_reason ?? ""}>
                {p.status === "posted" ? (
                  <StatusChip status="paid" label="Paid" />
                ) : (
                  <StatusChip status="cancelled" />
                )}
              </TableCell>
            )}
          </TableRow>
        ))}
        {rows?.length === 0 && (
          <TableRow>
            <TableCell
              colSpan={mine ? 5 : 6}
              className="py-4 text-center text-sm text-muted-foreground"
            >
              No salary paid yet
            </TableCell>
          </TableRow>
        )}
      </TableBody>
    </Table>
  );

  if (mine) {
    return (
      <Panel
        title="Salary paid"
        description={`What the shop has paid you as salary. Total ${rupees(total)}.`}
      >
        <div data-testid="employee-salary-paid">{table}</div>
      </Panel>
    );
  }
  return (
    <div data-testid="employee-salary-paid">
      <div className="mb-2 flex flex-wrap items-center justify-between gap-2">
        <p className="text-sm font-medium">
          Salary paid
          <span className="ml-2 font-normal text-muted-foreground">
            Total {rupees(total)}
          </span>
        </p>
        <Button size="sm" onClick={() => setPaying(true)}>
          Pay salary
        </Button>
      </div>
      {table}
      {paying && (
        <PaySalaryDialog
          prefill={{ userId, userName }}
          onClose={() => setPaying(false)}
          onDone={() => {
            setPaying(false);
            load();
          }}
        />
      )}
    </div>
  );
}
