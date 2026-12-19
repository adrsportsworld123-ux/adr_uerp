"use client";

// New sale from the back office (Phase 14). Not a second sales engine: it
// opens a cart with channel "backoffice" and then calls exactly the till's
// endpoints (add line, quantity, discount, customer, checkout), so pricing,
// tax, promotions, credit limits, open-price rules and stock reservation are
// the same code and give the same totals to the paisa. Needs
// sales.backoffice; shifts don't apply to the back office.
//
// Promotions apply on the server as items go in (erp-core-go
// promotions.Reapply, best price per line), so each line shows its offer.
// "Discard sale" releases the cart (POST .../release): its stock goes back
// on sale at once instead of sitting reserved; leaving the page with items
// in the cart asks first.
//
// Round-off (Sales Policy, erp-core-go migrations/059): when the merchant
// allows it, a small balance can be waived (₹105.75 settled for ₹105), up
// to their limit. The server checks the limit and records the waiver; the
// sums here are only for the on-screen amount due.
import { useEffect, useState } from "react";
import { useRouter } from "next/navigation";
import { Ban, Loader2, Minus, Pencil, Plus, Trash2, UserRound, X } from "lucide-react";
import { toast } from "sonner";
import { api, ApiError, SEED_BRANCH_ID } from "@/lib/api-client";
import { Branch, CartOrder, Customer, ExpiryAlert, PreviousDue } from "@/lib/types";
import { METHOD_LABEL, qty, rupees } from "@/lib/format";
import { missingPermissionHint, usePermissions } from "@/lib/permissions";
import { Button } from "@/components/ui/button";
import { Modal } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { PlaceOfSupply, TaxRowsDl } from "@/components/tax/tax-breakup";
import { PageHeader } from "@/components/data/page-header";
import { MrpDiscountNote, MrpNote, SavingsRowsDl } from "@/components/sales/mrp";
import { ProductPicker, VariantOption } from "@/components/data/product-picker";
import { checkExpiryAlert, ExpiryAlertDialog } from "@/components/inventory/expiry-alert";

import { currencySymbol } from "@/lib/currency";
type OpenPrice = { min: string; max: string; approval_above: string | null };
type Payment = { method: string; amount: string; reference: string };

const selectClass = "h-9 rounded-lg border bg-card px-2 text-sm";

function newKey() {
  return `admin-sale-${Date.now()}-${Math.random().toString(16).slice(2)}`;
}

export default function NewSalePage() {
  const router = useRouter();
  const { can } = usePermissions();
  const [branches, setBranches] = useState<Branch[]>([]);
  const [branchId, setBranchId] = useState(SEED_BRANCH_ID);
  const [cartKey, setCartKey] = useState(newKey); // a retried "open cart" reuses the same cart; a new one after a discard
  const [discarding, setDiscarding] = useState(false);
  const [order, setOrder] = useState<CartOrder | null>(null);
  const [picked, setPicked] = useState<VariantOption | null>(null);
  const [addQty, setAddQty] = useState("1");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // Open price: the server answers OPEN_PRICE_REQUIRED with the range.
  const [openPrice, setOpenPrice] = useState<{ range: OpenPrice; suggested: string } | null>(null);
  // An open-price item's own description (erp-core-go migrations/062),
  // printed on the receipt and invoice instead of the catalog name.
  const [description, setDescription] = useState("");
  const [editing, setEditing] = useState<{ lineId: string; text: string } | null>(null);
  const [expiryAlert, setExpiryAlert] = useState<ExpiryAlert | null>(null);
  const [price, setPrice] = useState("");
  const [approverCode, setApproverCode] = useState("");
  const [approverPin, setApproverPin] = useState("");
  // Customer, discount, payment.
  const [customerQuery, setCustomerQuery] = useState("");
  const [customerHits, setCustomerHits] = useState<Customer[]>([]);
  const [customer, setCustomer] = useState<Customer | null>(null);
  // A percent off, or a fixed rupee amount off the sale (₹100 off).
  const [discountMode, setDiscountMode] = useState<"percent" | "amount">("percent");
  const [discount, setDiscount] = useState("");
  const [discountReason, setDiscountReason] = useState("");
  const [payments, setPayments] = useState<Payment[]>([{ method: "cash", amount: "", reference: "" }]);
  // Round-off: the merchant's limit (0 = off) and default, whether this
  // sale takes it, and an amount the cashier typed (null = the paise).
  const [roundOffMax, setRoundOffMax] = useState(0);
  const [roundOn, setRoundOn] = useState(false);
  const [customWaive, setCustomWaive] = useState<string | null>(null);
  // The customer's previous outstanding (erp-core-go previous_due.go):
  // kept on this bill by default, all of it collected unless an amount is
  // typed (null = all); unticked = left off, and checkout sends nothing.
  const [previousData, setPreviousData] = useState<PreviousDue | null>(null);
  const [keepPrevious, setKeepPrevious] = useState(true);
  const [collectText, setCollectText] = useState<string | null>(null);

  useEffect(() => {
    api
      .get<{ round_off_max: string; round_off_auto: boolean }>("/api/v1/sales/settings")
      .then((st) => {
        setRoundOffMax(Number(st.round_off_max) || 0);
        setRoundOn(Number(st.round_off_max) > 0 && st.round_off_auto);
      })
      .catch(() => {});
  }, []);

  useEffect(() => {
    api
      .get<{ branches: Branch[] }>("/api/v1/branches?status=active&scope=mine")
      .then((d) => {
        setBranches(d.branches);
        if (d.branches.length && !d.branches.some((b) => b.branch_id === SEED_BRANCH_ID)) setBranchId(d.branches[0].branch_id);
      })
      .catch(() => {});
  }, []);

  useEffect(() => {
    if (customerQuery.trim().length < 2) return; // shorter queries show no list (see render)
    const t = setTimeout(() => {
      api
        .get<{ customers: Customer[] }>(`/api/v1/customers?q=${encodeURIComponent(customerQuery.trim())}&limit=8&page=1`)
        .then((d) => setCustomerHits(d.customers))
        .catch(() => setCustomerHits([]));
    }, 250);
    return () => clearTimeout(t);
  }, [customerQuery]);

  const allowed = can("sales.backoffice");
  const oid = order?.order_id;
  const customerId = customer?.customer_id;
  // Read again whenever the sale's customer changes; each read starts kept.
  // A read for another customer (or none) is simply not shown.
  useEffect(() => {
    if (!oid || !customerId) return;
    let live = true;
    api
      .get<PreviousDue>(`/api/v1/sales/orders/${oid}/previous-due`)
      .then((d) => {
        if (!live) return;
        setPreviousData(Number(d.outstanding) > 0 ? d : null);
        setKeepPrevious(true);
        setCollectText(null);
      })
      .catch(() => live && setPreviousData(null));
    return () => {
      live = false;
    };
  }, [oid, customerId]);
  const previous = previousData && customerId && previousData.customer_id === customerId ? previousData : null;
  const unfinished = !!order?.lines?.length;

  // Leaving with items in the cart would leave their stock reserved.
  useEffect(() => {
    if (!unfinished) return;
    const warn = (e: BeforeUnloadEvent) => e.preventDefault();
    window.addEventListener("beforeunload", warn);
    return () => window.removeEventListener("beforeunload", warn);
  }, [unfinished]);

  const discard = () =>
    run(async () => {
      if (!oid) return;
      await api.post(`/api/v1/sales/orders/${oid}/release`, { reason: "Discarded from the back-office New sale page" });
      setDiscarding(false);
      setOrder(null);
      setCustomer(null);
      setPayments([{ method: "cash", amount: "", reference: "" }]);
      setCustomWaive(null);
      setDiscount("");
      setDiscountReason("");
      setCartKey(newKey());
      toast.success("Sale discarded — its items are back on sale");
    });

  async function run<T>(fn: () => Promise<T>): Promise<T | undefined> {
    setBusy(true);
    setError(null);
    try {
      return await fn();
    } catch (e) {
      setError(e instanceof ApiError ? e.message : "Something went wrong");
      return undefined;
    } finally {
      setBusy(false);
    }
  }

  async function ensureCart(): Promise<string> {
    if (oid) return oid;
    const o = await api.post<CartOrder>("/api/v1/sales/orders", { branch_id: branchId, channel: "backoffice", idempotency_key: cartKey });
    setOrder(o);
    return o.order_id;
  }

  async function addItem() {
    if (!picked) return;
    const q = Number(addQty);
    if (!(q > 0)) {
      setError("Enter a quantity above zero");
      return;
    }
    setBusy(true);
    setError(null);
    try {
      const id = await ensureCart();
      const body: Record<string, unknown> = { variant_id: picked.variantId, quantity: q };
      if (openPrice) {
        body.unit_price = Number(price);
        if (description.trim()) body.description = description.trim();
        if (approverCode) {
          body.approver_code = approverCode;
          body.approver_pin = approverPin;
        }
      }
      const o = await api.post<CartOrder>(`/api/v1/sales/orders/${id}/lines`, body);
      setOrder(o);
      // §3.94: expired / expiring-soon popup, judged on the batch this cart drew.
      void checkExpiryAlert(branchId, picked.variantId, id).then((a) => a && setExpiryAlert(a));
      setPicked(null);
      setAddQty("1");
      setOpenPrice(null);
      setPrice("");
      setDescription("");
      setApproverCode("");
      setApproverPin("");
    } catch (e) {
      if (e instanceof ApiError && e.code === "OPEN_PRICE_REQUIRED" && e.details) {
        const d = e.details as { open_price: OpenPrice; suggested_price: string };
        setOpenPrice({ range: d.open_price, suggested: d.suggested_price });
        setPrice(d.suggested_price);
      } else {
        setError(e instanceof ApiError ? e.message : "Could not add the item");
        // Refused as expired: say which batch and date.
        if (e instanceof ApiError && e.code === "STOCK_EXPIRED") {
          void checkExpiryAlert(branchId, picked.variantId).then((a) => {
            if (!a) return;
            setError(null); // the popup says it, with the batches and dates
            setExpiryAlert(a);
          });
        }
      }
    } finally {
      setBusy(false);
    }
  }

  const step = (lineId: string, quantity: number) =>
    run(async () => {
      if (!oid) return;
      setOrder(
        quantity <= 0
          ? await api.delete<CartOrder>(`/api/v1/sales/orders/${oid}/lines/${lineId}`)
          : await api.patch<CartOrder>(`/api/v1/sales/orders/${oid}/lines/${lineId}`, { quantity }),
      );
    });

  // Goods delivered to another state (erp-core-go migrations/061): the
  // delivery state is the place of supply, so the sale is IGST.
  const [states, setStates] = useState<{ code: string; name: string }[]>([]);
  useEffect(() => {
    api
      .get<{ states: { code: string; name: string }[] }>("/api/v1/tax/settings")
      .then((s) => setStates(s.states ?? []))
      .catch(() => setStates([]));
  }, []);
  const setShipTo = (code: string) =>
    run(async () => {
      const id = await ensureCart();
      setOrder(await api.put<CartOrder>(`/api/v1/sales/orders/${id}/place-of-supply`, { state_code: code || null }));
    });

  const attach = (c: Customer) =>
    run(async () => {
      const id = await ensureCart();
      await api.post(`/api/v1/sales/orders/${id}/customer`, { customer_id: c.customer_id });
      setCustomer(c);
      setCustomerQuery("");
      setCustomerHits([]);
      setOrder(await api.get<CartOrder>(`/api/v1/sales/orders/${id}`));
    });

  // Back to a walk-in sale (erp-core-go DELETE /sales/orders/{id}/customer):
  // loyalty points redeemed for the customer come off with the cart's
  // discounts, which the server then says to apply again.
  const walkIn = () =>
    run(async () => {
      if (!oid) {
        setCustomer(null);
        return;
      }
      const o = await api.delete<CartOrder & { discounts_cleared?: boolean }>(`/api/v1/sales/orders/${oid}/customer`);
      setOrder(o);
      setCustomer(null);
      toast.success(o.discounts_cleared ? "Walk-in sale — the customer's points and the discounts came off; apply discounts again" : "Walk-in sale — no customer");
    });

  const saveDescription = (lineId: string, text: string) =>
    run(async () => {
      if (!oid) return;
      setOrder(await api.put<CartOrder>(`/api/v1/sales/orders/${oid}/lines/${lineId}/description`, { description: text.trim() || null }));
      setEditing(null);
    });

  const applyDiscount = () =>
    run(async () => {
      if (!oid) return;
      const value = Number(discount);
      const body: Record<string, unknown> =
        discountMode === "amount"
          ? { type: "manual", mode: "amount", amount: value, reason: discountReason.trim() }
          : { type: "manual", value, reason: discountReason.trim() };
      if (needsDiscountApproval) {
        body.authorized_by_code = approverCode;
        body.authorized_pin = approverPin;
      }
      setOrder(await api.post<CartOrder>(`/api/v1/sales/orders/${oid}/discounts`, body));
      setDiscount("");
      setDiscountReason("");
      toast.success(discountMode === "amount" ? `Discount of ${rupees(value)} applied` : `Discount of ${value}% applied`);
    });

  const total = Number(order?.grand_total ?? 0);
  // The paise of the bill: what "round off" waives unless the cashier types an amount.
  const paise = Math.round((total - Math.floor(total)) * 100) / 100;
  const waive = roundOffMax > 0 && roundOn ? Math.round((customWaive !== null ? Number(customWaive) || 0 : paise) * 100) / 100 : 0;
  const waiveInvalid = waive < 0 || waive > roundOffMax + 0.004 || (waive > 0 && waive >= total);
  const payable = Math.round((total - waive) * 100) / 100;
  const owed = Number(previous?.outstanding ?? 0);
  const collect = previous && keepPrevious ? Math.round((collectText !== null ? Number(collectText) || 0 : owed) * 100) / 100 : 0;
  const collectInvalid = collect < 0 || collect > owed + 0.004;
  // What the payments cover: the bill, plus what is collected of the
  // previous outstanding (applied to the oldest sales first, server-side).
  const toCollect = Math.round((payable + collect) * 100) / 100;
  const paid = payments.reduce((s, p) => s + (Number(p.amount) || 0), 0);
  const remaining = Math.round((toCollect - paid) * 100) / 100;
  // Credit can't pay credit: cash, card and UPI must cover what is collected.
  // (Without a credit tender, paying the full amount already covers it.)
  const nonCreditPaid = payments.filter((p) => p.method !== "credit").reduce((s, p) => s + (Number(p.amount) || 0), 0);
  const hasCredit = payments.some((p) => p.method === "credit" && Number(p.amount) > 0);
  const previousNotCovered = collect > 0 && hasCredit && nonCreditPaid + 0.004 < collect;
  const creditWithoutCustomer = payments.some((p) => p.method === "credit" && Number(p.amount) > 0) && !customer;

  const checkout = () =>
    run(async () => {
      if (!oid) return;
      const body = {
        payments: payments
          .filter((p) => Number(p.amount) > 0)
          .map((p) => ({ method: p.method, amount: Number(p.amount), reference: p.reference.trim() || undefined })),
        ...(waive > 0 ? { round_off: -waive } : {}),
        ...(previous && keepPrevious ? { previous_due: { collect } } : {}),
      };
      const done = await api.post<CartOrder>(`/api/v1/sales/orders/${oid}/checkout`, body);
      toast.success(`Sale ${done.order_number} completed`);
      router.push(`/sales/${oid}`);
    });

  const discountValue = Number(discount);
  // What the server measures a discount against (and the approval tier by):
  // the lines' price × quantity before any discount. Display math only.
  const discountBase = (order?.lines ?? []).reduce((s, l) => s + Number(l.unit_price) * Number(l.quantity), 0);
  const discountPercent = discountMode === "amount" ? (discountBase > 0 ? (discountValue / discountBase) * 100 : 0) : discountValue;
  const needsDiscountApproval = discountPercent > 5;
  const openPriceNeedsApproval = openPrice?.range.approval_above != null && Number(price) > Number(openPrice.range.approval_above);

  return (
    <div className="flex flex-col gap-5">
      <PageHeader
        title="New sale"
        description="Rung up in the back office with the till's own rules: prices, tax, promotions, credit limits and stock are the same code."
        actions={
          oid ? (
            <Button variant="outline" disabled={busy} onClick={() => setDiscarding(true)}>
              <Ban /> Discard sale
            </Button>
          ) : undefined
        }
      />
      {discarding && (
        <Modal
          open
          onOpenChange={(o) => !o && setDiscarding(false)}
          title="Discard this sale?"
          description="Nothing is sold: the items go back on sale and the cart is kept only as a released record."
          footer={
            <>
              <Button variant="outline" onClick={() => setDiscarding(false)}>
                Keep selling
              </Button>
              <Button variant="destructive" disabled={busy} onClick={discard}>
                Discard sale
              </Button>
            </>
          }
        >
          {null}
        </Modal>
      )}
      {!allowed && <p className="text-sm text-muted-foreground">{missingPermissionHint("sales.backoffice")}</p>}

      <div className="grid gap-5 xl:grid-cols-[minmax(0,1fr)_380px]">
        <div className="flex min-w-0 flex-col gap-4">
          <div className="flex flex-wrap items-end gap-3 rounded-xl border bg-card p-4">
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="sale-branch">Branch</Label>
              <select id="sale-branch" value={branchId} disabled={!!order} onChange={(e) => setBranchId(e.target.value)} className={selectClass}>
                {branches.map((b) => (
                  <option key={b.branch_id} value={b.branch_id}>
                    {b.name}
                  </option>
                ))}
              </select>
            </div>
            <div className="flex min-w-72 flex-1 flex-col gap-1.5">
              <span className="text-sm font-medium">Product</span>
              <ProductPicker
                value={picked}
                onChange={(o) => {
                  setPicked(o);
                  setOpenPrice(null);
                }}
                placeholder="Search by name, SKU or barcode"
              />
            </div>
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="sale-qty">Qty</Label>
              <Input id="sale-qty" className="w-20" type="number" min={0} step="1" value={addQty} onChange={(e) => setAddQty(e.target.value)} />
            </div>
            <Button disabled={!allowed || !picked || busy || (!!openPrice && (!price || (openPriceNeedsApproval && (!approverCode || approverPin.length < 4))))} onClick={addItem}>
              {busy ? <Loader2 className="animate-spin" /> : <Plus />} Add
            </Button>
            {openPrice && (
              <div className="flex w-full flex-wrap items-end gap-3 rounded-lg bg-muted/50 p-3">
                <div className="flex flex-col gap-1.5">
                  <Label htmlFor="sale-open-price">
                    Price ({rupees(openPrice.range.min)} to {rupees(openPrice.range.max)})
                  </Label>
                  <Input id="sale-open-price" className="w-32" type="number" step="0.01" value={price} onChange={(e) => setPrice(e.target.value)} />
                </div>
                {openPriceNeedsApproval && (
                  <>
                    <div className="flex flex-col gap-1.5">
                      <Label htmlFor="op-code">Manager&apos;s code</Label>
                      <Input id="op-code" className="w-32" value={approverCode} onChange={(e) => setApproverCode(e.target.value.toUpperCase())} />
                    </div>
                    <div className="flex flex-col gap-1.5">
                      <Label htmlFor="op-pin">PIN</Label>
                      <Input id="op-pin" className="w-24" type="password" inputMode="numeric" value={approverPin} onChange={(e) => setApproverPin(e.target.value.replace(/\D/g, ""))} />
                    </div>
                  </>
                )}
                <div className="flex min-w-64 flex-1 flex-col gap-1.5">
                  <Label htmlFor="sale-open-description">Description (optional)</Label>
                  <Input
                    id="sale-open-description"
                    maxLength={120}
                    placeholder="Prints on the receipt instead of the item name"
                    value={description}
                    onChange={(e) => setDescription(e.target.value)}
                  />
                </div>
                <p className="text-xs text-muted-foreground">
                  Open-price item{openPrice.range.approval_above ? `; above ${rupees(openPrice.range.approval_above)} a manager approves` : ""}.
                </p>
              </div>
            )}
          </div>

          <div className="rounded-xl border bg-card">
            <table className="w-full text-sm">
              <thead className="border-b text-left text-xs text-muted-foreground">
                <tr>
                  <th className="px-4 py-2 font-medium">Item</th>
                  <th className="px-2 py-2 text-center font-medium">Qty</th>
                  <th className="px-2 py-2 text-right font-medium">Price</th>
                  <th className="px-2 py-2 text-right font-medium">Tax</th>
                  <th className="px-4 py-2 text-right font-medium">Total</th>
                </tr>
              </thead>
              <tbody>
                {(order?.lines ?? []).map((l) => (
                  <tr key={l.line_id} className="border-b last:border-0">
                    <td className="px-4 py-2">
                      {editing?.lineId === l.line_id ? (
                        <form
                          className="flex items-center gap-1"
                          onSubmit={(e) => {
                            e.preventDefault();
                            saveDescription(l.line_id, editing.text);
                          }}
                        >
                          <Input
                            aria-label={`Description of ${l.catalog_name ?? l.product_name}`}
                            className="h-8"
                            maxLength={120}
                            autoFocus
                            value={editing.text}
                            onChange={(e) => setEditing({ lineId: l.line_id, text: e.target.value })}
                          />
                          <Button type="submit" size="sm" disabled={busy}>
                            Save
                          </Button>
                          <Button type="button" size="sm" variant="ghost" onClick={() => setEditing(null)}>
                            Cancel
                          </Button>
                        </form>
                      ) : (
                        <div className="flex items-center gap-1 font-medium">
                          {l.product_name}
                          {l.open_price && (
                            <Button
                              type="button"
                              variant="ghost"
                              size="icon-sm"
                              aria-label={`Edit description of ${l.product_name}`}
                              onClick={() => setEditing({ lineId: l.line_id, text: l.description ?? "" })}
                            >
                              <Pencil />
                            </Button>
                          )}
                        </div>
                      )}
                      <div className="text-xs text-muted-foreground">
                        {l.sku}
                        {l.open_price ? " · open price" : ""}
                        {l.description && l.catalog_name ? ` · ${l.catalog_name}` : ""}
                      </div>
                      {Number(l.discount_amount) > 0 && (
                        <div className="text-xs font-medium text-pay" data-testid="line-discount">
                          Offer −{rupees(l.discount_amount)}
                        </div>
                      )}
                      <MrpDiscountNote line={l} show={order?.show_mrp_discount} />
                    </td>
                    <td className="px-2 py-2">
                      <div className="flex items-center justify-center gap-1">
                        <Button variant="ghost" size="icon-sm" aria-label={`One less ${l.product_name}`} onClick={() => step(l.line_id, Number(l.quantity) - 1)}>
                          {Number(l.quantity) <= 1 ? <Trash2 /> : <Minus />}
                        </Button>
                        <span className="tabular min-w-8 text-center">
                          {qty(l.quantity)}
                          {l.unit_symbol && l.unit_symbol !== "pcs" ? ` ${l.unit_symbol}` : ""}
                        </span>
                        <Button variant="ghost" size="icon-sm" aria-label={`One more ${l.product_name}`} onClick={() => step(l.line_id, Number(l.quantity) + 1)}>
                          <Plus />
                        </Button>
                      </div>
                    </td>
                    <td className="tabular px-2 py-2 text-right">
                      {rupees(l.unit_price)}
                      <MrpNote line={l} />
                    </td>
                    <td className="tabular px-2 py-2 text-right">{rupees(l.tax_amount)}</td>
                    <td className="tabular px-4 py-2 text-right font-medium">{rupees(l.line_total)}</td>
                  </tr>
                ))}
                {!order?.lines?.length && (
                  <tr>
                    <td colSpan={5} className="px-4 py-8 text-center text-muted-foreground">
                      Add a product to start the sale.
                    </td>
                  </tr>
                )}
              </tbody>
            </table>
          </div>
          {error && (
            <p className="text-sm text-destructive" role="alert">
              {error}
            </p>
          )}
        </div>

        <div className="flex flex-col gap-4">
          <div className="flex flex-col gap-2 rounded-xl border bg-card p-4">
            <span className="text-sm font-semibold">Customer</span>
            {customer ? (
              <div className="flex items-center justify-between gap-2 text-sm">
                <span className="flex items-center gap-2">
                  <UserRound className="size-4" /> {customer.name} · {customer.phone}
                </span>
                <Button size="sm" variant="ghost" onClick={walkIn} disabled={!allowed || busy} title="Take the customer off: a walk-in sale">
                  <X aria-hidden /> Walk-in
                </Button>
              </div>
            ) : (
              <>
                <span className="text-xs text-muted-foreground">Walk-in customer — or find one for credit, loyalty or a named bill.</span>
                <Input
                  aria-label="Find a customer"
                  placeholder="Name or phone (needed for credit)"
                  value={customerQuery}
                  disabled={!allowed}
                  onChange={(e) => setCustomerQuery(e.target.value)}
                />
                {customerQuery.trim().length >= 2 && customerHits.length > 0 && (
                  <ul className="rounded-lg border text-sm">
                    {customerHits.map((c) => (
                      <li key={c.customer_id}>
                        <button type="button" className="w-full px-3 py-1.5 text-left hover:bg-muted" onClick={() => attach(c)}>
                          {c.name} · {c.phone}
                        </button>
                      </li>
                    ))}
                  </ul>
                )}
              </>
            )}
          </div>

          {order?.tax_breakup?.regime !== "single" && states.length > 0 && (
            <div className="flex flex-col gap-2 rounded-xl border bg-card p-4">
              <Label htmlFor="ship-to" className="text-sm font-semibold">
                Place of supply
              </Label>
              <select
                id="ship-to"
                value={order?.ship_to_state ?? ""}
                disabled={!allowed || busy}
                onChange={(e) => setShipTo(e.target.value)}
                className="h-9 rounded-lg border bg-card px-2 text-sm"
              >
                <option value="">Customer&apos;s GSTIN state, else this branch</option>
                {states.map((s) => (
                  <option key={s.code} value={s.code}>
                    Delivered to {s.code} – {s.name}
                  </option>
                ))}
              </select>
              {order?.tax_breakup?.place_of_supply && (
                <p className="text-xs text-muted-foreground">
                  <PlaceOfSupply breakup={order.tax_breakup} />
                </p>
              )}
            </div>
          )}

          <div className="flex flex-col gap-2 rounded-xl border bg-card p-4">
            <div className="flex items-center justify-between gap-2">
              <span className="text-sm font-semibold">Discount</span>
              <div className="flex gap-1" role="group" aria-label="Discount type">
                {(["percent", "amount"] as const).map((m) => (
                  <Button
                    key={m}
                    type="button"
                    size="sm"
                    variant={discountMode === m ? "default" : "outline"}
                    aria-pressed={discountMode === m}
                    onClick={() => {
                      setDiscountMode(m);
                      setDiscount("");
                    }}
                  >
                    {m === "percent" ? "%" : `${currencySymbol()}`}
                  </Button>
                ))}
              </div>
            </div>
            <div className="flex gap-2">
              {discountMode === "percent" ? (
                <Input aria-label="Discount percent" className="w-24" type="number" min={0} max={25} step="0.5" placeholder="%" value={discount} onChange={(e) => setDiscount(e.target.value)} />
              ) : (
                <Input aria-label="Discount amount" className="w-28" type="number" min={0} step="0.01" placeholder={`${currencySymbol()}`} value={discount} onChange={(e) => setDiscount(e.target.value)} />
              )}
              <Input aria-label="Discount reason" placeholder="Reason" value={discountReason} onChange={(e) => setDiscountReason(e.target.value)} />
            </div>
            {discountMode === "amount" && discountValue > 0 && discountBase > 0 && (
              <p className="text-xs text-muted-foreground" data-testid="discount-equivalent">
                {discountPercent.toFixed(2)}% of the sale
              </p>
            )}
            {needsDiscountApproval && (
              <div className="grid grid-cols-1 sm:grid-cols-2 gap-2">
                <Input aria-label="Approver employee code" placeholder="Manager's code" value={approverCode} onChange={(e) => setApproverCode(e.target.value.toUpperCase())} />
                <Input aria-label="Approver PIN" placeholder="PIN" type="password" inputMode="numeric" value={approverPin} onChange={(e) => setApproverPin(e.target.value.replace(/\D/g, ""))} />
              </div>
            )}
            <Button variant="outline" disabled={!oid || !(discountValue > 0) || busy || (needsDiscountApproval && (!approverCode || approverPin.length < 4))} onClick={applyDiscount}>
              Apply discount
            </Button>
            <p className="text-xs text-muted-foreground">
              Up to 5% needs no approval; above that a manager approves, up to 25%. A fixed amount counts as the percent of the sale it comes to.
            </p>
          </div>

          <div className="flex flex-col gap-3 rounded-xl border bg-card p-4">
            <dl className="grid grid-cols-1 sm:grid-cols-2 gap-y-1 text-sm">
              <dt className="text-muted-foreground">Subtotal</dt>
              <dd className="tabular text-right">{rupees(order?.subtotal ?? 0)}</dd>
              <dt className="text-muted-foreground">Discount</dt>
              <dd className="tabular text-right">{Number(order?.discount_total ?? 0) ? `−${rupees(order!.discount_total)}` : "—"}</dd>
              <TaxRowsDl breakup={order?.tax_breakup} taxTotal={order?.tax_total ?? "0"} />
              <dt className={waive > 0 ? "text-muted-foreground" : "font-semibold"}>Total</dt>
              <dd className={waive > 0 ? "tabular text-right" : "tabular text-right text-xl font-semibold"} data-testid="sale-total">
                {rupees(total)}
              </dd>
              {waive > 0 && (
                <>
                  <dt className="text-muted-foreground">Round off</dt>
                  <dd className="tabular text-right" data-testid="sale-round-off">
                    −{rupees(waive)}
                  </dd>
                  <dt className="font-semibold">Net payable</dt>
                  <dd className="tabular text-right text-xl font-semibold" data-testid="sale-payable">
                    {rupees(payable)}
                  </dd>
                </>
              )}
              <SavingsRowsDl order={order} />
              {collect > 0 && (
                <>
                  <dt className="text-muted-foreground">Previous outstanding collected</dt>
                  <dd className="tabular text-right" data-testid="sale-previous-collect">
                    {rupees(collect)}
                  </dd>
                  <dt className="font-semibold">To collect</dt>
                  <dd className="tabular text-right text-xl font-semibold" data-testid="sale-to-collect">
                    {rupees(toCollect)}
                  </dd>
                </>
              )}
            </dl>
            {previous && (
              <div className="flex flex-col gap-2 rounded-lg border border-warn/50 bg-warn-soft/40 p-2 text-sm" data-testid="previous-due">
                <div className="flex flex-wrap items-center gap-2">
                  <label className="flex items-center gap-2 font-medium">
                    <input
                      type="checkbox"
                      checked={keepPrevious}
                      onChange={(e) => {
                        setKeepPrevious(e.target.checked);
                        setCollectText(null);
                      }}
                    />
                    Previous outstanding {rupees(previous.outstanding)}
                  </label>
                  <span className="text-xs text-muted-foreground">
                    {previous.invoices.length === 1 ? "1 earlier bill" : `${previous.invoices.length} earlier bills`} — tick to add it to this bill
                  </span>
                </div>
                {keepPrevious && (
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="text-muted-foreground">collect now {currencySymbol()}</span>
                    <Input
                      aria-label="Previous outstanding collected now"
                      className="h-8 w-28"
                      type="number"
                      min={0}
                      max={owed}
                      step="0.01"
                      value={collectText ?? owed.toFixed(2)}
                      aria-invalid={collectInvalid}
                      onChange={(e) => setCollectText(e.target.value)}
                    />
                    <span className={collectInvalid ? "text-xs text-destructive" : "text-xs text-muted-foreground"}>
                      {collectInvalid
                        ? `Up to ${rupees(owed)}`
                        : collect > 0
                          ? `applied to the oldest bills first: ${previous.invoices.map((i) => `${i.order_number} ${rupees(i.outstanding)}`).join(", ")}`
                          : "shown on the receipt, nothing collected now"}
                    </span>
                  </div>
                )}
              </div>
            )}
            {roundOffMax > 0 && total > 0 && (
              <div className="flex flex-wrap items-center gap-2 rounded-lg bg-muted/50 p-2 text-sm">
                <label className="flex items-center gap-2">
                  <input
                    type="checkbox"
                    checked={roundOn}
                    onChange={(e) => {
                      setRoundOn(e.target.checked);
                      setCustomWaive(null);
                    }}
                  />
                  Round off
                </label>
                {roundOn && (
                  <>
                    <span className="text-muted-foreground">waive {currencySymbol()}</span>
                    <Input
                      aria-label="Amount waived"
                      className="h-8 w-20"
                      type="number"
                      min={0}
                      max={roundOffMax}
                      step="0.01"
                      value={customWaive ?? paise.toFixed(2)}
                      aria-invalid={waiveInvalid}
                      onChange={(e) => setCustomWaive(e.target.value)}
                    />
                    <span className={waiveInvalid ? "text-xs text-destructive" : "text-xs text-muted-foreground"}>
                      {waiveInvalid ? `Up to ${rupees(Math.min(roundOffMax, total))}` : `up to ${rupees(roundOffMax)}`}
                    </span>
                  </>
                )}
              </div>
            )}
            <span className="text-sm font-semibold">Payment</span>
            {payments.map((p, i) => (
              <div key={i} className="flex flex-wrap gap-2">
                <select aria-label={`Payment ${i + 1} method`} value={p.method} onChange={(e) => setPayments((ps) => ps.map((x, j) => (j === i ? { ...x, method: e.target.value } : x)))} className={selectClass}>
                  {Object.entries(METHOD_LABEL).map(([k, v]) => (
                    <option key={k} value={k}>
                      {v}
                    </option>
                  ))}
                </select>
                <Input
                  aria-label={`Payment ${i + 1} amount`}
                  className="w-28"
                  type="number"
                  step="0.01"
                  value={p.amount}
                  onChange={(e) => setPayments((ps) => ps.map((x, j) => (j === i ? { ...x, amount: e.target.value } : x)))}
                />
                {(p.method === "card" || p.method === "upi") && (
                  <Input
                    aria-label={`Payment ${i + 1} reference`}
                    className="w-32"
                    placeholder="Reference"
                    value={p.reference}
                    onChange={(e) => setPayments((ps) => ps.map((x, j) => (j === i ? { ...x, reference: e.target.value } : x)))}
                  />
                )}
                {payments.length > 1 && (
                  <Button variant="ghost" size="icon-sm" aria-label={`Remove payment ${i + 1}`} onClick={() => setPayments((ps) => ps.filter((_, j) => j !== i))}>
                    <X />
                  </Button>
                )}
              </div>
            ))}
            <div className="flex flex-wrap gap-2">
              <Button
                variant="outline"
                size="sm"
                disabled={remaining <= 0}
                onClick={() =>
                  setPayments((ps) => {
                    const empty = ps.findIndex((x) => !Number(x.amount));
                    if (empty >= 0) return ps.map((x, j) => (j === empty ? { ...x, amount: remaining.toFixed(2) } : x));
                    return [...ps, { method: "card", amount: remaining.toFixed(2), reference: "" }];
                  })
                }
              >
                Fill remaining {rupees(Math.max(remaining, 0))}
              </Button>
              <Button variant="ghost" size="sm" onClick={() => setPayments((ps) => [...ps, { method: "upi", amount: "", reference: "" }])}>
                <Plus /> Split
              </Button>
            </div>
            {creditWithoutCustomer && <p className="text-xs text-destructive">A credit payment needs a customer.</p>}
            {previousNotCovered && (
              <p className="text-xs text-destructive">Cash, card or UPI must cover the previous outstanding collected — credit can&apos;t pay it.</p>
            )}
            <Button
              size="lg"
              disabled={
                !allowed ||
                !order?.lines?.length ||
                busy ||
                Math.abs(remaining) > 0.004 ||
                creditWithoutCustomer ||
                waiveInvalid ||
                collectInvalid ||
                previousNotCovered
              }
              onClick={checkout}
            >
              Complete sale · {rupees(toCollect)}
            </Button>
          </div>
        </div>
      </div>
      <ExpiryAlertDialog alert={expiryAlert} onClose={() => setExpiryAlert(null)} />
    </div>
  );
}
