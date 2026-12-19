"use client";

// "Batches & expiry" on the product edit page (erp-core-go §3.95): where a
// manually created product gets, shows and changes its expiry dates. An
// expiry belongs to a batch of stock, not to the product, so:
//  - a variant that tracks batches lists its batches at every branch, each
//    with Edit / Fill expiry and Write off (the dialogs of Expiring
//    Batches), and "Add stock with expiry" (an inventory adjustment naming
//    the batch — the same call as Inventory › adjust stock);
//  - a variant that holds stock but doesn't track batches offers "Start
//    expiry tracking": its stock at each branch becomes an opening batch
//    with the number and expiry given (POST .../start-batch-tracking),
//    which the "Batch / expiry tracking" switch can't do once there's stock;
//  - a variant with no stock and no tracking: tick the switch and save.
import { useCallback, useEffect, useState } from "react";
import { toast } from "sonner";
import { api, ApiError } from "@/lib/api-client";
import { ExpiringBatch, ProductDetailVariant, VariantBranchStock } from "@/lib/types";
import { localDate } from "@/lib/format";
import { usePermissions, missingPermissionHint } from "@/lib/permissions";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Modal } from "@/components/ui/dialog";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Field, selectClass } from "@/components/data/panel";
import { useMyBranches } from "@/components/data/branch-select";
import { EditExpiryDialog, ExpiryChip, WriteOffDialog } from "@/components/inventory/batch-expiry";

export function VariantBatches({ variant, onChanged }: { variant: ProductDetailVariant; onChanged: () => void }) {
  const { can } = usePermissions();
  const canAdjust = can("inventory.adjust");
  const canStart = canAdjust && can("catalog.manage");
  const hasStock = Number(variant.on_hand_total) !== 0;
  const [batches, setBatches] = useState<ExpiringBatch[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [editing, setEditing] = useState<ExpiringBatch | null>(null);
  const [writingOff, setWritingOff] = useState<ExpiringBatch | null>(null);
  const [adding, setAdding] = useState(false);
  const [starting, setStarting] = useState(false);

  const fetchBatches = useCallback(
    () =>
      api
        .get<{ batches: ExpiringBatch[] }>(`/api/v1/inventory/expiring-batches?status=all&variant_id=${variant.variant_id}`)
        .then((d) => {
          setBatches(d.batches);
          setError(null);
        })
        .catch((e) => setError(e instanceof ApiError ? e.message : "Could not load the batches")),
    [variant.variant_id],
  );

  useEffect(() => {
    if (variant.track_batch) void fetchBatches();
  }, [variant.track_batch, fetchBatches]);

  const changed = () => {
    void fetchBatches();
    onChanged();
  };

  if (!variant.track_batch) {
    if (!hasStock) {
      return (
        <p className="text-xs text-muted-foreground" data-testid={`batches-hint-${variant.sku}`}>
          Expiry dates go on each batch of stock. Tick &quot;Batch / expiry tracking&quot; and save the variant; then add stock here with its batch
          number and expiry date (or receive it on a GRN).
        </p>
      );
    }
    return (
      <div className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-dashed p-3" data-testid={`batches-start-${variant.sku}`}>
        <p className="text-sm">
          This item holds stock ({variant.on_hand_total}) without expiry dates.
          <span className="block text-xs text-muted-foreground">
            Start expiry tracking to put the current stock at each branch into a batch with its expiry date.
          </span>
        </p>
        <Button
          size="sm"
          variant="outline"
          disabled={!canStart}
          title={canStart ? undefined : missingPermissionHint("inventory.adjust and catalog.manage")}
          onClick={() => setStarting(true)}
        >
          Start expiry tracking
        </Button>
        {starting && <StartTrackingDialog variant={variant} onClose={() => setStarting(false)} onDone={onChanged} />}
      </div>
    );
  }

  return (
    <div className="flex flex-col gap-2 rounded-lg border p-3" data-testid={`batches-${variant.sku}`}>
      <div className="flex flex-wrap items-center justify-between gap-2">
        <p className="text-sm font-medium">Batches &amp; expiry</p>
        <Button
          size="sm"
          variant="outline"
          disabled={!canAdjust}
          title={canAdjust ? undefined : missingPermissionHint("inventory.adjust")}
          onClick={() => setAdding(true)}
        >
          Add stock with expiry
        </Button>
      </div>
      {error && <p className="text-sm text-destructive">{error}</p>}
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>Branch</TableHead>
            <TableHead>Batch</TableHead>
            <TableHead>Expiry</TableHead>
            <TableHead className="text-right">Remaining</TableHead>
            <TableHead>Status</TableHead>
            <TableHead className="text-right">Actions</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {(batches ?? []).map((b) => (
            <TableRow key={b.batch_id}>
              <TableCell>{b.branch_name}</TableCell>
              <TableCell>{b.batch_no}</TableCell>
              <TableCell>{b.expiry_date ?? "—"}</TableCell>
              <TableCell className="text-right tabular-nums">{b.quantity_remaining}</TableCell>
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
                    variant="outline"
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
          {batches !== null && batches.length === 0 && (
            <TableRow>
              <TableCell colSpan={6} className="py-4 text-center text-sm text-muted-foreground">
                No stock in any batch yet. Use &quot;Add stock with expiry&quot;, or receive it on a GRN.
              </TableCell>
            </TableRow>
          )}
        </TableBody>
      </Table>
      <EditExpiryDialog batch={editing} onClose={() => setEditing(null)} onSaved={changed} />
      <WriteOffDialog batch={writingOff} onClose={() => setWritingOff(null)} onSaved={changed} />
      {adding && <AddBatchStockDialog variant={variant} onClose={() => setAdding(false)} onSaved={changed} />}
    </div>
  );
}

// Stock in with its batch and expiry: POST /inventory/adjustments, exactly
// as Inventory › adjust stock sends it (approval policy included).
function AddBatchStockDialog({ variant, onClose, onSaved }: { variant: ProductDetailVariant; onClose: () => void; onSaved: () => void }) {
  const { branches, defaultBranchId } = useMyBranches();
  const [branchId, setBranchId] = useState("");
  const [quantity, setQuantity] = useState("");
  const [batchNo, setBatchNo] = useState("");
  const [expiry, setExpiry] = useState("");
  const [reason, setReason] = useState("Opening stock");
  const [needsApprover, setNeedsApprover] = useState(false);
  const [approverCode, setApproverCode] = useState("");
  const [approverPin, setApproverPin] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const branch = branchId || defaultBranchId;
  const qty = Number(quantity);
  const invalid =
    !branch || !(qty > 0) || !batchNo.trim() || !reason.trim() || (needsApprover && (!approverCode.trim() || approverPin.length < 4));

  async function save() {
    if (invalid) return;
    setBusy(true);
    setError(null);
    try {
      await api.post("/api/v1/inventory/adjustments", {
        variant_id: variant.variant_id,
        branch_id: branch,
        quantity_delta: qty,
        reason: reason.trim(),
        batch_no: batchNo.trim(),
        ...(expiry ? { expiry_date: expiry } : {}),
        ...(needsApprover ? { approver_code: approverCode.trim(), approver_pin: approverPin } : {}),
      });
      toast.success(`Added ${quantity} in batch ${batchNo.trim()}`);
      onSaved();
      onClose();
    } catch (e) {
      if (e instanceof ApiError && e.code === "ADJUSTMENT_NOT_APPROVED") {
        if (needsApprover) setApproverPin("");
        setNeedsApprover(true);
      }
      setError(e instanceof ApiError ? e.message : "Could not add the stock");
    } finally {
      setBusy(false);
    }
  }

  return (
    <Modal
      open
      onOpenChange={(o) => !o && !busy && onClose()}
      title={`Add stock with expiry · ${variant.sku}`}
      description="Adds stock to a batch. Using an existing batch number adds to that batch and keeps its expiry date."
      footer={
        <>
          <Button variant="outline" onClick={onClose} disabled={busy}>
            Cancel
          </Button>
          <Button type="submit" form="add-batch-stock-form" disabled={busy || invalid}>
            {busy ? "Adding..." : "Add stock"}
          </Button>
        </>
      }
    >
      <form
        id="add-batch-stock-form"
        className="flex flex-col gap-4"
        onSubmit={(e) => {
          e.preventDefault();
          void save();
        }}
      >
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
          <Field label="Branch" htmlFor="add-batch-branch">
            <select id="add-batch-branch" className={selectClass} value={branch} onChange={(e) => setBranchId(e.target.value)}>
              {branches.map((b) => (
                <option key={b.branch_id} value={b.branch_id}>
                  {b.name}
                </option>
              ))}
            </select>
          </Field>
          <Field label="Quantity" htmlFor="add-batch-qty">
            <Input id="add-batch-qty" type="number" min="0" step="any" value={quantity} onChange={(e) => setQuantity(e.target.value)} />
          </Field>
          <Field label="Batch / lot number" htmlFor="add-batch-no">
            <Input id="add-batch-no" value={batchNo} onChange={(e) => setBatchNo(e.target.value)} placeholder="As printed on the pack" />
          </Field>
          <Field label="Expiry date" htmlFor="add-batch-expiry">
            <Input id="add-batch-expiry" type="date" value={expiry} onChange={(e) => setExpiry(e.target.value)} />
          </Field>
        </div>
        {!expiry && <p className="text-xs text-muted-foreground">Leave the expiry empty for stock that doesn&apos;t expire.</p>}
        {expiry && expiry < localDate() && (
          <p className="text-sm text-amber-700 dark:text-amber-400">This date is in the past: the stock will count as expired and can&apos;t be sold.</p>
        )}
        <Field label="Reason" htmlFor="add-batch-reason">
          <Input id="add-batch-reason" value={reason} onChange={(e) => setReason(e.target.value)} />
        </Field>
        {needsApprover && (
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <Field label="Approver code" htmlFor="add-batch-approver">
              <Input id="add-batch-approver" value={approverCode} onChange={(e) => setApproverCode(e.target.value)} />
            </Field>
            <Field label="Approver PIN" htmlFor="add-batch-pin">
              <Input id="add-batch-pin" type="password" inputMode="numeric" value={approverPin} onChange={(e) => setApproverPin(e.target.value)} />
            </Field>
          </div>
        )}
        {error && <p className="text-sm text-destructive">{error}</p>}
      </form>
    </Modal>
  );
}

// Start tracking for an item with stock: one opening batch per branch that
// holds it (POST /inventory/variants/{id}/start-batch-tracking).
function StartTrackingDialog({ variant, onClose, onDone }: { variant: ProductDetailVariant; onClose: () => void; onDone: () => void }) {
  const [stock, setStock] = useState<VariantBranchStock[] | null>(null);
  const [inputs, setInputs] = useState<Record<string, { batchNo: string; expiry: string }>>({});
  const [reason, setReason] = useState("Expiry tracking started for existing stock");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const defaultBatch = `OPEN-${localDate().replaceAll("-", "")}`;

  useEffect(() => {
    api
      .get<{ branches: VariantBranchStock[] }>(`/api/v1/inventory/variants/${variant.variant_id}/branches`)
      .then((d) => setStock(d.branches.filter((b) => Number(b.on_hand) !== 0 || Number(b.reserved) !== 0)))
      .catch((e) => setError(e instanceof ApiError ? e.message : "Could not load the stock"));
  }, [variant.variant_id]);

  const stocked = (stock ?? []).filter((b) => Number(b.on_hand) > 0);
  const blocked = (stock ?? []).filter((b) => Number(b.reserved) > 0 || Number(b.on_hand) < 0);
  const value = (id: string) => inputs[id] ?? { batchNo: defaultBatch, expiry: "" };
  const set = (id: string, patch: Partial<{ batchNo: string; expiry: string }>) => setInputs((p) => ({ ...p, [id]: { ...value(id), ...patch } }));
  const invalid = stock === null || blocked.length > 0 || !reason.trim() || stocked.some((b) => !value(b.branch_id).batchNo.trim());

  async function save() {
    if (invalid) return;
    setBusy(true);
    setError(null);
    try {
      await api.post(`/api/v1/inventory/variants/${variant.variant_id}/start-batch-tracking`, {
        reason: reason.trim(),
        batches: stocked.map((b) => ({
          branch_id: b.branch_id,
          batch_no: value(b.branch_id).batchNo.trim(),
          expiry_date: value(b.branch_id).expiry || null,
        })),
      });
      toast.success(`Expiry tracking started for ${variant.sku}`);
      onDone();
      onClose();
    } catch (e) {
      setError(e instanceof ApiError ? e.message : "Could not start expiry tracking");
    } finally {
      setBusy(false);
    }
  }

  return (
    <Modal
      open
      onOpenChange={(o) => !o && !busy && onClose()}
      title={`Start expiry tracking · ${variant.sku}`}
      description="The stock at each branch becomes one batch with the number and expiry date you give. Quantities don't change."
      width={620}
      footer={
        <>
          <Button variant="outline" onClick={onClose} disabled={busy}>
            Cancel
          </Button>
          <Button type="submit" form="start-tracking-form" disabled={busy || invalid}>
            {busy ? "Starting..." : "Start tracking"}
          </Button>
        </>
      }
    >
      <form
        id="start-tracking-form"
        className="flex flex-col gap-4"
        onSubmit={(e) => {
          e.preventDefault();
          void save();
        }}
      >
        {stock === null && !error && <p className="text-sm text-muted-foreground">Loading stock…</p>}
        {blocked.length > 0 && (
          <p className="text-sm text-destructive">
            {blocked.map((b) => b.branch_name).join(", ")}: stock is in an open cart or below zero. Finish or clear those sales (or correct the
            stock) first.
          </p>
        )}
        {stocked.map((b) => (
          <div key={b.branch_id} className="grid grid-cols-1 items-end gap-3 rounded-lg border p-3 sm:grid-cols-3">
            <div className="text-sm">
              <p className="font-medium">{b.branch_name}</p>
              <p className="text-muted-foreground tabular-nums">{b.on_hand} in stock</p>
            </div>
            <Field label="Batch / lot number" htmlFor={`start-batch-${b.branch_id}`}>
              <Input
                id={`start-batch-${b.branch_id}`}
                value={value(b.branch_id).batchNo}
                onChange={(e) => set(b.branch_id, { batchNo: e.target.value })}
              />
            </Field>
            <Field label="Expiry date" htmlFor={`start-expiry-${b.branch_id}`}>
              <Input
                id={`start-expiry-${b.branch_id}`}
                type="date"
                value={value(b.branch_id).expiry}
                onChange={(e) => set(b.branch_id, { expiry: e.target.value })}
              />
            </Field>
          </div>
        ))}
        <p className="text-xs text-muted-foreground">
          An empty expiry means the stock doesn&apos;t expire; you can fill it in later with &quot;Fill expiry&quot;. From now on new stock for this
          item needs a batch number (GRN, adjustments).
        </p>
        <Field label="Reason" htmlFor="start-reason">
          <Input id="start-reason" value={reason} onChange={(e) => setReason(e.target.value)} />
        </Field>
        {error && <p className="text-sm text-destructive">{error}</p>}
      </form>
    </Modal>
  );
}
