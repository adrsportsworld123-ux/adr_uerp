"use client";

// Phase 5's Payroll Run and Commission Engine sub-areas. Gated by
// payroll.manage. Challan generation is scoped honestly: this computes
// the correct total payable per statutory head from a run's payslips —
// the number that goes on a real EPFO/ESIC/PT challan — it does not
// produce or submit an actual government e-challan file (see
// internal/payroll/payroll.go's GetChallanSummary doc comment).
// Each payslip downloads as a PDF, and "Print all payslips" opens the run's
// payslips to print together (erp-core-go §3.78). The Leave column is what
// reduced the days paid: approved leave paid / unpaid, absences, and
// permission minutes beyond the free limit. A finalized run's payslips
// show whether the salary was paid (erp-core-go §3.93): paid / partly paid
// / unpaid, with "Pay" to record it (Payroll › Salary Payments lists them).
import { useCallback, useEffect, useState } from "react";
import Link from "next/link";
import { Printer } from "lucide-react";
import { toast } from "sonner";
import { api, ApiError } from "@/lib/api-client";
import { CommissionRule, PayrollRun, ChallanSummary, Payslip, RunSalaryStatus } from "@/lib/types";
import { Button, buttonVariants } from "@/components/ui/button";
import { DownloadPdfButton } from "@/components/data/document-actions";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Badge } from "@/components/ui/badge";
import { PageHeader } from "@/components/data/page-header";
import { StatusChip } from "@/components/data/status-chip";
import { PaySalaryDialog, SalaryPrefill } from "@/components/payroll/salary-payment";

/** "4 paid, 1 unpaid · absent 1 · 90 min" — what reduced the days paid. */
function leaveText(p: Payslip): string {
  const n = (v?: string) => Number(v ?? 0);
  const parts: string[] = [];
  if (n(p.leave_paid_days) || n(p.leave_unpaid_days)) parts.push(`${n(p.leave_paid_days)} paid, ${n(p.leave_unpaid_days)} unpaid`);
  if (n(p.absent_days)) parts.push(`absent ${n(p.absent_days)}`);
  if (p.permission_unpaid_minutes) parts.push(`${p.permission_unpaid_minutes} min`);
  return parts.join(" · ");
}

export default function PayrollPage() {
  const [rules, setRules] = useState<CommissionRule[]>([]);
  const [ruleName, setRuleName] = useState("");
  const [tier1Rate, setTier1Rate] = useState("1");
  const [tier2Min, setTier2Min] = useState("50000");
  const [tier2Rate, setTier2Rate] = useState("2");

  const [periodMonth, setPeriodMonth] = useState(String(new Date().getMonth() + 1));
  const [periodYear, setPeriodYear] = useState(String(new Date().getFullYear()));
  const [runs, setRuns] = useState<PayrollRun[]>([]);
  const [selectedRun, setSelectedRun] = useState<PayrollRun | null>(null);
  const [challan, setChallan] = useState<ChallanSummary | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [salary, setSalary] = useState<RunSalaryStatus | null>(null);
  const [paying, setPaying] = useState<SalaryPrefill | null>(null);

  const runId = selectedRun?.id;
  const runFinal = selectedRun?.status === "finalized";
  const loadSalary = useCallback(() => {
    if (!runId || !runFinal) return;
    api
      .get<RunSalaryStatus>(`/api/v1/payroll/runs/${runId}/salary-status`)
      .then(setSalary)
      .catch(() => setSalary(null));
  }, [runId, runFinal]);
  useEffect(loadSalary, [loadSalary]);
  const paidRow = (payslipId?: string) => (runFinal && salary ? salary.payslips.find((x) => x.payslip_id === payslipId) : undefined);

  const load = useCallback(() => {
    api
      .get<{ commission_rules: CommissionRule[] }>("/api/v1/payroll/commission-rules")
      .then((d) => {
        setRules(d.commission_rules);
        setError(null);
      })
      .catch((e) => setError(e instanceof ApiError ? e.message : "Could not load commission rules"));
    api.get<{ payroll_runs: PayrollRun[] }>("/api/v1/payroll/runs").then((d) => setRuns(d.payroll_runs)).catch(() => {});
  }, []);
  useEffect(load, [load]);

  async function createRule() {
    try {
      await api.post("/api/v1/payroll/commission-rules", {
        name: ruleName,
        tiers: [
          { min_net_sales: 0, rate_percent: Number(tier1Rate) },
          { min_net_sales: Number(tier2Min), rate_percent: Number(tier2Rate) },
        ],
      });
      toast.success("Commission rule created");
      setRuleName("");
      load();
    } catch (e) {
      toast.error(e instanceof ApiError ? e.message : "Could not create commission rule");
    }
  }

  async function computeCommission() {
    try {
      const resp = await api.post<{ commission_earnings: unknown[] }>("/api/v1/payroll/commission/compute", {
        period_month: Number(periodMonth),
        period_year: Number(periodYear),
      });
      toast.success(`Computed commission for ${resp.commission_earnings.length} cashier(s)`);
    } catch (e) {
      toast.error(e instanceof ApiError ? e.message : "Could not compute commission");
    }
  }

  async function runPayroll() {
    try {
      const run = await api.post<PayrollRun>("/api/v1/payroll/runs", { period_month: Number(periodMonth), period_year: Number(periodYear) });
      toast.success("Payroll run computed");
      setSelectedRun(run);
      setChallan(null);
      load();
    } catch (e) {
      toast.error(e instanceof ApiError ? e.message : "Could not run payroll");
    }
  }

  async function viewRun(id: string) {
    const run = await api.get<PayrollRun>(`/api/v1/payroll/runs/${id}`);
    setSalary(null);
    setSelectedRun(run);
    setChallan(null);
  }

  async function finalizeRun(id: string) {
    try {
      const run = await api.post<PayrollRun>(`/api/v1/payroll/runs/${id}/finalize`);
      toast.success("Payroll run finalized");
      setSelectedRun((prev) => (prev ? { ...prev, status: run.status, finalized_at: run.finalized_at } : prev));
      load();
    } catch (e) {
      toast.error(e instanceof ApiError ? e.message : "Could not finalize payroll run");
    }
  }

  async function loadChallan(id: string) {
    try {
      const summary = await api.get<ChallanSummary>(`/api/v1/payroll/runs/${id}/challan`);
      setChallan(summary);
    } catch (e) {
      toast.error(e instanceof ApiError ? e.message : "Could not load challan summary");
    }
  }

  return (
    <div className="flex flex-col gap-6 max-w-5xl">
      <PageHeader title="Payroll" description="Commission rules, payroll runs, payslips and statutory challans." />
      {error && <p className="text-sm text-destructive">{error}</p>}

      <Card>
        <CardHeader>
          <CardTitle className="text-base">Commission rules</CardTitle>
        </CardHeader>
        <CardContent className="flex flex-col gap-4">
          <div className="flex items-end gap-4 flex-wrap">
            <div className="flex flex-col gap-2 w-56">
              <Label htmlFor="ruleName">Name</Label>
              <Input id="ruleName" value={ruleName} onChange={(e) => setRuleName(e.target.value)} placeholder="Standard cashier commission" />
            </div>
            <div className="flex flex-col gap-2 w-28">
              <Label htmlFor="tier1Rate">Base rate %</Label>
              <Input id="tier1Rate" type="number" value={tier1Rate} onChange={(e) => setTier1Rate(e.target.value)} />
            </div>
            <div className="flex flex-col gap-2 w-32">
              <Label htmlFor="tier2Min">Tier-2 min sales ₹</Label>
              <Input id="tier2Min" type="number" value={tier2Min} onChange={(e) => setTier2Min(e.target.value)} />
            </div>
            <div className="flex flex-col gap-2 w-28">
              <Label htmlFor="tier2Rate">Tier-2 rate %</Label>
              <Input id="tier2Rate" type="number" value={tier2Rate} onChange={(e) => setTier2Rate(e.target.value)} />
            </div>
            <Button onClick={createRule} disabled={!ruleName}>Add rule</Button>
          </div>
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Name</TableHead>
                <TableHead>Tiers</TableHead>
                <TableHead>Status</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {rules.map((r) => (
                <TableRow key={r.id}>
                  <TableCell>{r.name}</TableCell>
                  <TableCell className="text-xs">{r.tiers.map((t) => `${t.rate_percent}% ≥₹${t.min_net_sales}`).join(", ")}</TableCell>
                  <TableCell><Badge variant="outline">{r.status}</Badge></TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle className="text-base">Run payroll</CardTitle>
        </CardHeader>
        <CardContent className="flex flex-col gap-4">
          <div className="flex items-end gap-4">
            <div className="flex flex-col gap-2 w-24">
              <Label htmlFor="month">Month</Label>
              <Input id="month" type="number" min={1} max={12} value={periodMonth} onChange={(e) => setPeriodMonth(e.target.value)} />
            </div>
            <div className="flex flex-col gap-2 w-28">
              <Label htmlFor="year">Year</Label>
              <Input id="year" type="number" value={periodYear} onChange={(e) => setPeriodYear(e.target.value)} />
            </div>
            <Button variant="outline" onClick={computeCommission}>Compute commission first</Button>
            <Button onClick={runPayroll}>Run / recompute payroll</Button>
          </div>
          <p className="text-xs text-muted-foreground">
            Compute commission after the return window on this period&apos;s sales has closed, not right at period-end —
            computing early can pay commission on a sale that&apos;s later returned or voided.
          </p>

          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Period</TableHead>
                <TableHead>Status</TableHead>
                <TableHead>Gross</TableHead>
                <TableHead>Deductions</TableHead>
                <TableHead>Net</TableHead>
                <TableHead></TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {runs.map((r) => (
                <TableRow key={r.id} className="cursor-pointer" onClick={() => viewRun(r.id)}>
                  <TableCell>{r.period_month}/{r.period_year}</TableCell>
                  <TableCell><Badge variant={r.status === "finalized" ? "default" : "outline"}>{r.status}</Badge></TableCell>
                  <TableCell>{r.total_gross}</TableCell>
                  <TableCell>{r.total_deductions}</TableCell>
                  <TableCell>{r.total_net}</TableCell>
                  <TableCell>
                    {r.status === "draft" && (
                      <Button size="sm" variant="outline" onClick={(e) => { e.stopPropagation(); finalizeRun(r.id); }}>Finalize</Button>
                    )}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </CardContent>
      </Card>

      {selectedRun && (
        <Card>
          <CardHeader>
            <CardTitle className="text-base flex items-center gap-2">
              Payslips — {selectedRun.period_month}/{selectedRun.period_year}
              <Badge variant={selectedRun.status === "finalized" ? "default" : "outline"}>{selectedRun.status}</Badge>
              <Button size="sm" variant="outline" onClick={() => loadChallan(selectedRun.id)}>Challan summary</Button>
              <Link href={`/payroll/runs/${selectedRun.id}/print`} target="_blank" className={buttonVariants({ size: "sm", variant: "outline" })}>
                <Printer aria-hidden /> Print all payslips
              </Link>
            </CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-4">
            {selectedRun.skipped_employees && selectedRun.skipped_employees.length > 0 && (
              <p className="text-xs text-muted-foreground">Skipped: {selectedRun.skipped_employees.join("; ")}</p>
            )}
            {runFinal && salary && (
              <p className="text-sm" data-testid="salary-summary">
                Salary paid <strong>₹{salary.total_paid}</strong> of ₹{salary.total_net}
                {Number(salary.total_due) > 0 ? <> · <strong>₹{salary.total_due}</strong> still to pay</> : " · all paid"}{" "}
                <Link href="/payroll/salary-payments" className="text-muted-foreground underline-offset-4 hover:underline">
                  Salary payments
                </Link>
              </p>
            )}
            {challan && (
              <div className="text-sm border rounded-lg p-3 flex flex-col gap-1">
                <div className="flex gap-6 flex-wrap">
                  <span>PF payable: <strong>₹{challan.pf_total}</strong></span>
                  <span>ESI payable: <strong>₹{challan.esi_total}</strong></span>
                  <span>PT payable: <strong>₹{challan.pt_total}</strong></span>
                  <span>TDS payable: <strong>₹{challan.tds_total}</strong></span>
                  <span>LWF payable: <strong>₹{challan.lwf_total}</strong></span>
                </div>
                <p className="text-xs text-muted-foreground">
                  PF employer split for the EPFO challan: EPS ₹{challan.pf_employer_eps} + EPF ₹{challan.pf_employer_epf}
                </p>
              </div>
            )}
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Employee</TableHead>
                  <TableHead>Gross</TableHead>
                  <TableHead>Days present</TableHead>
                  <TableHead>Leave</TableHead>
                  <TableHead>PF</TableHead>
                  <TableHead>ESI</TableHead>
                  <TableHead>PT</TableHead>
                  <TableHead>TDS</TableHead>
                  <TableHead>Loan</TableHead>
                  <TableHead>Net pay</TableHead>
                  {runFinal && <TableHead>Salary paid</TableHead>}
                  <TableHead className="text-right">Payslip</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {(selectedRun.payslips ?? []).map((p) => (
                  <TableRow key={p.user_id}>
                    <TableCell>{p.name}</TableCell>
                    <TableCell>{p.gross_earnings}</TableCell>
                    <TableCell>{p.days_present}/{p.days_in_period}</TableCell>
                    <TableCell className="text-xs" title="Approved leave paid / unpaid days, absences, and permission minutes beyond the free limit">
                      {leaveText(p) || "—"}
                    </TableCell>
                    <TableCell>{p.pf_employee}</TableCell>
                    <TableCell>{p.esi_employee}</TableCell>
                    <TableCell>{p.pt_amount}</TableCell>
                    <TableCell>{p.tds_amount}</TableCell>
                    <TableCell title="Employee loan and advance instalments">{Number(p.loan_deduction ?? 0) > 0 ? p.loan_deduction : "—"}</TableCell>
                    <TableCell className="font-medium">{p.net_pay}</TableCell>
                    {runFinal && (
                      <TableCell>
                        {(() => {
                          const row = paidRow(p.payslip_id);
                          if (!row) return "—";
                          return (
                            <div className="flex items-center gap-2">
                              <StatusChip status={row.payment_status} label={row.payment_status === "partly_paid" ? `Due ₹${row.due}` : undefined} />
                              {row.payment_status !== "paid" && (
                                <Button
                                  size="sm"
                                  variant="outline"
                                  onClick={() =>
                                    setPaying({
                                      userId: p.user_id,
                                      userName: p.name,
                                      payslipId: p.payslip_id,
                                      month: selectedRun.period_month,
                                      year: selectedRun.period_year,
                                      due: row.due,
                                    })
                                  }
                                >
                                  Pay
                                </Button>
                              )}
                            </div>
                          );
                        })()}
                      </TableCell>
                    )}
                    <TableCell className="text-right">
                      {p.payslip_id && <DownloadPdfButton path={`/api/v1/payroll/payslips/${p.payslip_id}/pdf`} label={`Payslip of ${p.name}`} size="icon-sm" />}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </CardContent>
        </Card>
      )}
      {paying && <PaySalaryDialog prefill={paying} onClose={() => setPaying(null)} onDone={loadSalary} />}
    </div>
  );
}
