"use client";

// Phase 8: Vertical Expansion — Grocery/FMCG's "expiry tracking" report
// (erp-core-go's phased_roadmap.md; internal/inventory/batches.go). Every
// non-exhausted batch expiring within the chosen window, soonest first —
// already-expired batches are included too (not hidden once the deadline
// passes), which is exactly what "stricter expiry compliance" needs
// surfaced for review.
//
// §3.94 adds the Show filter (expiring / expired / no expiry date / all)
// and, for inventory.adjust, each batch's Edit expiry (correct, fill in,
// mark expired, clear) and Write off (an adjustment against that batch).
import { useCallback, useEffect, useState } from "react";
import { api, ApiError } from "@/lib/api-client";
import { ExpiringBatch, ExpiryReportStatus } from "@/lib/types";
import { rupees } from "@/lib/format";
import { usePermissions, missingPermissionHint } from "@/lib/permissions";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { PageHeader } from "@/components/data/page-header";
import { FilterBar, Field, Panel, selectClass } from "@/components/data/panel";
import { useMyBranches } from "@/components/data/branch-select";
import { EditExpiryDialog, ExpiryChip, WriteOffDialog } from "@/components/inventory/batch-expiry";
import { ExpiryRulesPanel } from "@/components/inventory/expiry-rules";

const SHOW_OPTIONS: { value: ExpiryReportStatus; label: string }[] = [
  { value: "expiring", label: "Expired + expiring soon" },
  { value: "expired", label: "Expired only" },
  { value: "no_expiry", label: "No expiry date" },
  { value: "all", label: "All batches" },
];

export default function ExpiringBatchesPage() {
  const { can } = usePermissions();
  const canAdjust = can("inventory.adjust");
  const { branches } = useMyBranches();
  const [branchId, setBranchId] = useState("");
  const [days, setDays] = useState("7");
  const [status, setStatus] = useState<ExpiryReportStatus>("expiring");
  const [batches, setBatches] = useState<ExpiringBatch[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [editing, setEditing] = useState<ExpiringBatch | null>(null);
  const [writingOff, setWritingOff] = useState<ExpiringBatch | null>(null);

  const fetchBatches = useCallback(
    (forStatus: ExpiryReportStatus) => {
      const params = new URLSearchParams();
      if (branchId) params.set("branch_id", branchId);
      if (days) params.set("days", days);
      params.set("status", forStatus);
      return api
        .get<{ batches: ExpiringBatch[] }>(`/api/v1/inventory/expiring-batches?${params.toString()}`)
        .then((d) => {
          setBatches(d.batches);
          setError(null);
        })
        .catch((e) => setError(e instanceof ApiError ? e.message : "Could not load expiring batches"))
        .finally(() => setLoading(false));
    },
    [branchId, days],
  );

  function load(next: { status?: ExpiryReportStatus } = {}) {
    setLoading(true);
    void fetchBatches(next.status ?? status);
  }

  useEffect(() => {
    void fetchBatches("expiring");
    // Loads once on open; the filters apply on Refresh (or a Show change).
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const showBranch = branches.length > 1;

  return (
    <div className="flex flex-col gap-6">
      <PageHeader
        title="Expiring Batches"
        description={
          <>
            Every batch-tracked variant&apos;s remaining stock, soonest-to-expire first. A sale already refuses to draw from an expired
            batch — this is the visibility to act before it gets there: correct or fill in an expiry date, or write expired stock off.
          </>
        }
      />
      {error && <p className="text-sm text-destructive">{error}</p>}

      <FilterBar onSubmit={() => load()}>
        <Field label="Show" htmlFor="show">
          <select
            id="show"
            className={`${selectClass} w-56`}
            value={status}
            onChange={(e) => {
              const next = e.target.value as ExpiryReportStatus;
              setStatus(next);
              load({ status: next });
            }}
          >
            {SHOW_OPTIONS.map((o) => (
              <option key={o.value} value={o.value}>
                {o.label}
              </option>
            ))}
          </select>
        </Field>
        <Field label="Branch" htmlFor="branch">
          <select id="branch" className={`${selectClass} w-48`} value={branchId} onChange={(e) => setBranchId(e.target.value)}>
            <option value="">All branches</option>
            {branches.map((b) => (
              <option key={b.branch_id} value={b.branch_id}>
                {b.name}
              </option>
            ))}
          </select>
        </Field>
        {status === "expiring" && (
          <Field label="Window (days)" htmlFor="days" className="w-36">
            <Input id="days" type="number" min="1" value={days} onChange={(e) => setDays(e.target.value)} />
          </Field>
        )}
        <Button type="submit" disabled={loading}>
          {loading ? "Loading..." : "Refresh"}
        </Button>
      </FilterBar>

      <Panel>
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Product</TableHead>
              {showBranch && <TableHead>Branch</TableHead>}
              <TableHead>Batch</TableHead>
              <TableHead>Expiry</TableHead>
              <TableHead className="text-right">Remaining</TableHead>
              <TableHead className="text-right">Cost</TableHead>
              <TableHead>Status</TableHead>
              <TableHead className="text-right">Actions</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {batches.map((b) => (
              <TableRow key={b.batch_id}>
                <TableCell>
                  {b.product_name} <span className="text-xs text-muted-foreground">({b.sku})</span>
                </TableCell>
                {showBranch && <TableCell>{b.branch_name}</TableCell>}
                <TableCell>{b.batch_no}</TableCell>
                <TableCell>{b.expiry_date ?? "—"}</TableCell>
                <TableCell className="text-right tabular-nums">{b.quantity_remaining}</TableCell>
                <TableCell className="text-right tabular-nums">{b.cost_price ? rupees(b.cost_price) : "—"}</TableCell>
                <TableCell>
                  <ExpiryChip batch={b} />
                </TableCell>
                <TableCell className="text-right">
                  <div className="flex justify-end gap-2">
                    <Button
                      size="sm"
                      variant="outline"
                      disabled={!canAdjust}
                      title={canAdjust ? undefined : missingPermissionHint("inventory.adjust")}
                      onClick={() => setEditing(b)}
                    >
                      {b.expiry_date ? "Edit expiry" : "Fill expiry"}
                    </Button>
                    <Button
                      size="sm"
                      variant={b.days_until_expiry !== null && b.days_until_expiry < 0 ? "destructive" : "outline"}
                      disabled={!canAdjust}
                      title={canAdjust ? undefined : missingPermissionHint("inventory.adjust")}
                      onClick={() => setWritingOff(b)}
                    >
                      Write off
                    </Button>
                  </div>
                </TableCell>
              </TableRow>
            ))}
            {batches.length === 0 && !loading && (
              <TableRow>
                <TableCell colSpan={showBranch ? 8 : 7} className="text-center text-sm text-muted-foreground py-6">
                  {status === "expiring" ? "Nothing expiring in this window" : "No batches to show"}
                </TableCell>
              </TableRow>
            )}
          </TableBody>
        </Table>
      </Panel>

      <ExpiryRulesPanel />

      <EditExpiryDialog batch={editing} onClose={() => setEditing(null)} onSaved={() => load()} />
      <WriteOffDialog batch={writingOff} onClose={() => setWritingOff(null)} onSaved={() => load()} />
    </div>
  );
}
