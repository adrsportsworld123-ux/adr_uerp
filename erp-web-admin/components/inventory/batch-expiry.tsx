"use client";

// Batch expiry actions (erp-core-go phase0_1_design.md §3.94), used by
// Inventory › Expiring Batches.
//  - EditExpiryDialog: PATCH /inventory/batches/{id} — correct a wrong
//    expiry date, fill in a missing one, mark a batch expired (a past
//    date), or clear it. Takes effect at the next sale: the till refuses
//    a batch whose date has passed.
//  - WriteOffDialog: removes a batch's stock through the existing
//    POST /inventory/adjustments with the batch named (negative delta),
//    so stock, the batch ledger, the shrinkage journal, the audit log and
//    the approval policy behave exactly as a manual adjustment does.
import { useState } from "react";
import { toast } from "sonner";
import { api, ApiError } from "@/lib/api-client";
import { ExpiringBatch } from "@/lib/types";
import { localDate, rupees } from "@/lib/format";
import { Modal } from "@/components/ui/dialog";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Field } from "@/components/data/panel";
import { StatusChip } from "@/components/data/status-chip";

function BatchSummary({ batch }: { batch: ExpiringBatch }) {
  return (
    <dl className="mb-4 grid grid-cols-1 gap-x-4 gap-y-1 rounded-lg border bg-muted/30 p-3 text-sm sm:grid-cols-2">
      <dt className="text-muted-foreground">Product</dt>
      <dd>
        {batch.product_name} <span className="text-xs text-muted-foreground">({batch.sku})</span>
      </dd>
      <dt className="text-muted-foreground">Batch</dt>
      <dd>{batch.batch_no}</dd>
      {batch.branch_name && (
        <>
          <dt className="text-muted-foreground">Branch</dt>
          <dd>{batch.branch_name}</dd>
        </>
      )}
      <dt className="text-muted-foreground">Current expiry</dt>
      <dd>{batch.expiry_date ?? "Not set"}</dd>
      <dt className="text-muted-foreground">Remaining</dt>
      <dd className="tabular-nums">{batch.quantity_remaining}</dd>
    </dl>
  );
}

type DialogProps = {
  batch: ExpiringBatch | null;
  onClose: () => void;
  onSaved: () => void;
};
type FormProps = {
  batch: ExpiringBatch;
  onClose: () => void;
  onSaved: () => void;
};

// Each opening mounts a fresh form (keyed by batch), so its fields start
// from that batch without resetting state in an effect.
export function EditExpiryDialog({ batch, onClose, onSaved }: DialogProps) {
  return batch ? <EditExpiryForm key={batch.batch_id} batch={batch} onClose={onClose} onSaved={onSaved} /> : null;
}

function EditExpiryForm({ batch, onClose, onSaved }: FormProps) {
  const [date, setDate] = useState(batch.expiry_date ?? "");
  const [noExpiry, setNoExpiry] = useState(false);
  const [reason, setReason] = useState(batch.expiry_date ? "" : "Expiry date filled in");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const today = localDate();
  const unchanged = !noExpiry && date === (batch.expiry_date ?? "");
  const invalid = (!noExpiry && !date) || !reason.trim() || unchanged || (noExpiry && !batch.expiry_date);

  async function save() {
    if (invalid) return;
    setBusy(true);
    setError(null);
    try {
      await api.patch(`/api/v1/inventory/batches/${batch.batch_id}`, {
        expiry_date: noExpiry ? null : date,
        reason: reason.trim(),
      });
      toast.success(noExpiry ? "Expiry date cleared" : "Expiry date saved");
      onSaved();
      onClose();
    } catch (e) {
      setError(e instanceof ApiError ? e.message : "Could not save the expiry date");
    } finally {
      setBusy(false);
    }
  }

  return (
    <Modal
      open
      onOpenChange={(o) => !o && !busy && onClose()}
      title={batch.expiry_date ? "Edit expiry date" : "Fill in expiry date"}
      description="Applies from the next sale: a batch whose date has passed can't be sold."
      footer={
        <>
          <Button variant="outline" onClick={onClose} disabled={busy}>
            Cancel
          </Button>
          <Button type="submit" form="edit-expiry-form" disabled={busy || invalid}>
            {busy ? "Saving..." : "Save"}
          </Button>
        </>
      }
    >
      <form
        id="edit-expiry-form"
        className="flex flex-col gap-4"
        onSubmit={(e) => {
          e.preventDefault();
          void save();
        }}
      >
        <BatchSummary batch={batch} />
        <Field label="Expiry date" htmlFor="expiry-date">
          <Input id="expiry-date" type="date" value={date} disabled={noExpiry} onChange={(e) => setDate(e.target.value)} />
        </Field>
        {!noExpiry && date && date < today && (
          <p className="text-sm text-amber-700 dark:text-amber-400">
            This date is in the past: the batch will be treated as expired and the till will stop selling it.
          </p>
        )}
        {batch.expiry_date && (
          <label className="flex items-center gap-2 text-sm">
            <input type="checkbox" checked={noExpiry} onChange={(e) => setNoExpiry(e.target.checked)} />
            This batch has no expiry date (clear it)
          </label>
        )}
        <Field label="Reason" htmlFor="expiry-reason">
          <Input
            id="expiry-reason"
            value={reason}
            onChange={(e) => setReason(e.target.value)}
            placeholder="e.g. Wrong date entered at GRN"
          />
        </Field>
        {error && <p className="text-sm text-destructive">{error}</p>}
      </form>
    </Modal>
  );
}

export function WriteOffDialog({ batch, onClose, onSaved }: DialogProps) {
  return batch ? <WriteOffForm key={batch.batch_id} batch={batch} onClose={onClose} onSaved={onSaved} /> : null;
}

function WriteOffForm({ batch, onClose, onSaved }: FormProps) {
  const expired = batch.days_until_expiry !== null && batch.days_until_expiry < 0;
  const [quantity, setQuantity] = useState(batch.quantity_remaining);
  const [reason, setReason] = useState(
    expired ? `Expired stock write-off (batch ${batch.batch_no})` : `Stock write-off (batch ${batch.batch_no})`,
  );
  const [needsApprover, setNeedsApprover] = useState(false);
  const [approverCode, setApproverCode] = useState("");
  const [approverPin, setApproverPin] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const qty = Number(quantity);
  const tooMuch = qty > Number(batch.quantity_remaining);
  const approverMissing = needsApprover && (!approverCode.trim() || approverPin.length < 4);
  const invalid = !(qty > 0) || tooMuch || !reason.trim() || approverMissing;

  async function save() {
    if (invalid) return;
    setBusy(true);
    setError(null);
    try {
      await api.post("/api/v1/inventory/adjustments", {
        variant_id: batch.variant_id,
        branch_id: batch.branch_id,
        quantity_delta: -qty,
        reason: reason.trim(),
        batch_no: batch.batch_no,
        ...(needsApprover ? { approver_code: approverCode.trim(), approver_pin: approverPin } : {}),
      });
      toast.success(`Wrote off ${quantity} from batch ${batch.batch_no}`);
      onSaved();
      onClose();
    } catch (e) {
      if (e instanceof ApiError && e.code === "ADJUSTMENT_NOT_APPROVED") {
        if (needsApprover) setApproverPin("");
        setNeedsApprover(true);
      }
      setError(e instanceof ApiError ? e.message : "Could not write off the stock");
    } finally {
      setBusy(false);
    }
  }

  return (
    <Modal
      open
      onOpenChange={(o) => !o && !busy && onClose()}
      title="Write off batch stock"
      description="Removes the stock from this batch and books it to inventory loss, with the reason on record."
      footer={
        <>
          <Button variant="outline" onClick={onClose} disabled={busy}>
            Cancel
          </Button>
          <Button type="submit" form="write-off-form" variant="destructive" disabled={busy || invalid}>
            {busy ? "Writing off..." : "Write off"}
          </Button>
        </>
      }
    >
      <form
        id="write-off-form"
        className="flex flex-col gap-4"
        onSubmit={(e) => {
          e.preventDefault();
          void save();
        }}
      >
        <BatchSummary batch={batch} />
        <Field label="Quantity to write off" htmlFor="write-off-qty">
          <Input id="write-off-qty" type="number" min="0" step="any" value={quantity} onChange={(e) => setQuantity(e.target.value)} />
        </Field>
        {tooMuch && <p className="text-sm text-destructive">The batch only has {batch.quantity_remaining} left.</p>}
        {batch.cost_price && <p className="text-sm text-muted-foreground">Batch cost: {rupees(batch.cost_price)} per unit.</p>}
        <Field label="Reason" htmlFor="write-off-reason">
          <Input id="write-off-reason" value={reason} onChange={(e) => setReason(e.target.value)} />
        </Field>
        {needsApprover && (
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <Field label="Approver code" htmlFor="write-off-approver">
              <Input id="write-off-approver" value={approverCode} onChange={(e) => setApproverCode(e.target.value)} />
            </Field>
            <Field label="Approver PIN" htmlFor="write-off-pin">
              <Input
                id="write-off-pin"
                type="password"
                inputMode="numeric"
                value={approverPin}
                onChange={(e) => setApproverPin(e.target.value)}
              />
            </Field>
          </div>
        )}
        {error && <p className="text-sm text-destructive">{error}</p>}
      </form>
    </Modal>
  );
}

// A batch's expiry state as a chip: expired / today / within a week / ok.
export function ExpiryChip({ batch }: { batch: Pick<ExpiringBatch, "expiry_date" | "days_until_expiry"> }) {
  const d = batch.days_until_expiry;
  if (batch.expiry_date === null || d === null) return <StatusChip status="no_expiry" tone="muted" label="No expiry date" />;
  if (d < 0) return <StatusChip status="expired" tone="bad" label={`Expired ${-d} day(s) ago`} />;
  if (d === 0) return <StatusChip status="expires_today" tone="bad" label="Expires today" />;
  if (d <= 7) return <StatusChip status="expiring" tone="warn" label={`${d} day(s) left`} />;
  return <StatusChip status="ok" tone="ok" label={`${d} day(s) left`} />;
}
