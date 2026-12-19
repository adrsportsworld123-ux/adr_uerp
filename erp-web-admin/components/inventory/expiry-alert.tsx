"use client";

// The expired / expiring-soon popup after an item is added to a sale
// (erp-core-go phase0_1_design.md §3.94). New sale calls checkExpiryAlert
// after an add (with the order, so it's judged on the batch this cart
// drew) and after a STOCK_EXPIRED refusal (to say which batch and date),
// and shows ExpiryAlertDialog when the answer has show_popup. The check is
// read-only and never stops a sale: any failure returns null.
import { useEffect, useRef } from "react";
import { AlertTriangle, CalendarClock } from "lucide-react";
import { api } from "@/lib/api-client";
import { ExpiryAlert, ExpiryAlertBatch } from "@/lib/types";
import { Modal } from "@/components/ui/dialog";
import { Button } from "@/components/ui/button";

export async function checkExpiryAlert(branchId: string, variantId: string, orderId?: string): Promise<ExpiryAlert | null> {
  const params = new URLSearchParams({ branch_id: branchId, variant_id: variantId });
  if (orderId) params.set("order_id", orderId);
  try {
    const a = await api.get<ExpiryAlert>(`/api/v1/inventory/expiry-alert?${params.toString()}`);
    return a.show_popup ? a : null;
  } catch {
    return null;
  }
}

function when(b: ExpiryAlertBatch): string {
  const d = b.days_until_expiry;
  if (b.expiry_date === null || d === null) return "no expiry date";
  if (d < 0) return `expired on ${b.expiry_date} (${-d} day${d === -1 ? "" : "s"} ago)`;
  if (d === 0) return `expires today (${b.expiry_date})`;
  return `expires on ${b.expiry_date} (in ${d} day${d === 1 ? "" : "s"})`;
}

function BatchLine({ b }: { b: ExpiryAlertBatch }) {
  return (
    <li className="flex flex-wrap justify-between gap-x-4">
      <span>
        Batch <span className="font-medium">{b.batch_no}</span> — {when(b)}
        {b.reason === "short_shelf_life" && " · inside the minimum shelf life, can't be sold"}
      </span>
      <span className="tabular-nums text-muted-foreground">{b.quantity} left</span>
    </li>
  );
}

const TITLE: Record<string, string> = {
  expired: "Expired — can't be sold",
  expiring_soon: "Expiring soon",
  expired_on_shelf: "Expired stock on the shelf",
};

export function ExpiryAlertDialog({ alert, onClose }: { alert: ExpiryAlert | null; onClose: () => void }) {
  const okRef = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (alert) setTimeout(() => okRef.current?.focus(), 0);
  }, [alert]);
  if (!alert) return null;
  const bad = alert.status === "expired";
  const soonInCart = alert.cart_batches.filter((b) => b.days_until_expiry !== null && b.days_until_expiry <= alert.alert_days);
  const soon = soonInCart.length > 0 ? soonInCart : alert.expiring_batches;
  return (
    <Modal
      open
      onOpenChange={(o) => !o && onClose()}
      title={TITLE[alert.status] ?? "Expiry"}
      description={
        <>
          {alert.product_name} <span className="text-xs">({alert.sku})</span>
        </>
      }
      footer={
        <Button ref={okRef} onClick={onClose} data-testid="expiry-alert-ok">
          OK
        </Button>
      }
    >
      <div className="flex flex-col gap-3 text-sm" data-testid="expiry-alert" data-status={alert.status}>
        <div className={`flex items-start gap-2 rounded-lg border p-3 ${bad ? "border-destructive/40 bg-destructive/10" : "border-amber-500/40 bg-amber-500/10"}`}>
          {bad ? <AlertTriangle className="mt-0.5 size-4 shrink-0 text-destructive" /> : <CalendarClock className="mt-0.5 size-4 shrink-0 text-amber-600" />}
          <p>
            {alert.status === "expired" && "Every batch of this item in stock here is past its expiry date (or too close to it to sell), so it wasn't added. Take it off the shelf and write it off."}
            {alert.status === "expiring_soon" &&
              (soonInCart.length > 0
                ? `The item added to this sale expires within ${alert.alert_days} day${alert.alert_days === 1 ? "" : "s"}. Check the date on the pack with the customer.`
                : `This item expires within ${alert.alert_days} day${alert.alert_days === 1 ? "" : "s"}.`)}
            {alert.status === "expired_on_shelf" && "The sale uses good stock, but expired units of this item are still in stock here. Take them off the shelf."}
          </p>
        </div>
        {alert.status === "expiring_soon" && soon.length > 0 && (
          <div>
            <p className="mb-1 font-medium">{soonInCart.length > 0 ? "In this sale" : "Expiring soon"}</p>
            <ul className="flex flex-col gap-1">
              {soon.map((b) => (
                <BatchLine key={`s-${b.batch_no}`} b={b} />
              ))}
            </ul>
          </div>
        )}
        {alert.expired_batches.length > 0 && (
          <div>
            <p className="mb-1 font-medium">Can&apos;t be sold</p>
            <ul className="flex flex-col gap-1">
              {alert.expired_batches.map((b) => (
                <BatchLine key={`e-${b.batch_no}`} b={b} />
              ))}
            </ul>
          </div>
        )}
        {alert.status !== "expired" && alert.next_batch && alert.status !== "expiring_soon" && (
          <p className="text-muted-foreground">
            Sold next: batch {alert.next_batch.batch_no}, {when(alert.next_batch)}.
          </p>
        )}
      </div>
    </Modal>
  );
}
