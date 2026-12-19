"use client";

// Expiry alert rule (erp-core-go phase0_1_design.md §3.94): the window in
// which a batch counts as "expiring soon" for the popup at the till and on
// New sale, whether the popup is on, and each category's own window and
// minimum shelf life (a batch inside it can't be sold — the existing
// categories.min_shelf_life_days rule, settable here for the first time).
// Saving needs sales.settings.
import { useEffect, useState } from "react";
import { toast } from "sonner";
import { api, ApiError } from "@/lib/api-client";
import { Category, CategoryExpiryRule, ExpiryRules } from "@/lib/types";
import { usePermissions, missingPermissionHint } from "@/lib/permissions";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Modal } from "@/components/ui/dialog";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Field, Panel } from "@/components/data/panel";
import { SearchSelect } from "@/components/data/search-select";

export function ExpiryRulesPanel() {
  const { can } = usePermissions();
  const canEdit = can("sales.settings");
  const [rules, setRules] = useState<ExpiryRules | null>(null);
  const [enabled, setEnabled] = useState(true);
  const [alertDays, setAlertDays] = useState("30");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [editing, setEditing] = useState<CategoryExpiryRule | "new" | null>(null);

  function apply(r: ExpiryRules) {
    setRules(r);
    setEnabled(r.enabled);
    setAlertDays(String(r.alert_days));
  }

  useEffect(() => {
    api
      .get<ExpiryRules>("/api/v1/inventory/expiry-rules")
      .then(apply)
      .catch((e) => setError(e instanceof ApiError ? e.message : "Could not load the expiry rule"));
  }, []);

  const days = Number(alertDays);
  const daysValid = Number.isInteger(days) && days >= 0 && days <= 3650;
  const dirty = rules !== null && (enabled !== rules.enabled || days !== rules.alert_days);

  async function save() {
    if (!daysValid) return;
    setBusy(true);
    try {
      apply(await api.put<ExpiryRules>("/api/v1/inventory/expiry-rules", { enabled, alert_days: days }));
      toast.success("Expiry alert rule saved");
    } catch (e) {
      toast.error(e instanceof ApiError ? e.message : "Could not save the expiry rule");
    } finally {
      setBusy(false);
    }
  }

  const locked = !canEdit || rules?.available === false;
  const lockHint = !canEdit ? missingPermissionHint("sales.settings") : "The database needs upgrading (migrations/089) before this can be saved.";

  return (
    <Panel
      title="Expiry alert rule"
      description="When a cashier scans or adds a batch-tracked item, the till and New sale show a popup if it has expired or expires within this window."
    >
      {error && <p className="text-sm text-destructive">{error}</p>}
      {rules?.available === false && (
        <p className="mb-3 text-sm text-amber-700 dark:text-amber-400">
          The popup works with the default rule (on, 30 days); saving a rule needs the database upgrade (migrations/089).
        </p>
      )}
      {rules && (
        <div className="flex flex-col gap-5">
          <div className="flex flex-wrap items-end gap-4">
            <label className="flex h-9 items-center gap-2 text-sm">
              <input type="checkbox" checked={enabled} disabled={locked} onChange={(e) => setEnabled(e.target.checked)} />
              Show the expiry popup
            </label>
            <Field label="Expiring soon within (days)" htmlFor="alert-days" className="w-48">
              <Input
                id="alert-days"
                type="number"
                min="0"
                max="3650"
                value={alertDays}
                disabled={locked}
                onChange={(e) => setAlertDays(e.target.value)}
              />
            </Field>
            <Button onClick={save} disabled={locked || busy || !dirty || !daysValid} title={locked ? lockHint : undefined}>
              {busy ? "Saving..." : "Save"}
            </Button>
          </div>

          <div className="flex flex-col gap-2">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <p className="text-sm font-medium">Category rules</p>
              <Button size="sm" variant="outline" disabled={locked} title={locked ? lockHint : undefined} onClick={() => setEditing("new")}>
                Add a category rule
              </Button>
            </div>
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Category</TableHead>
                  <TableHead className="text-right">Expiring soon within</TableHead>
                  <TableHead className="text-right">Can&apos;t sell within</TableHead>
                  <TableHead className="text-right">Actions</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {rules.categories.map((c) => (
                  <TableRow key={c.category_id}>
                    <TableCell>{c.path || c.name}</TableCell>
                    <TableCell className="text-right tabular-nums">
                      {c.expiry_alert_days === null ? (
                        <span className="text-muted-foreground">{c.effective_alert_days} days (default)</span>
                      ) : (
                        `${c.expiry_alert_days} days`
                      )}
                    </TableCell>
                    <TableCell className="text-right tabular-nums">{c.min_shelf_life_days ? `${c.min_shelf_life_days} days of expiry` : "—"}</TableCell>
                    <TableCell className="text-right">
                      <Button size="sm" variant="outline" disabled={locked} title={locked ? lockHint : undefined} onClick={() => setEditing(c)}>
                        Edit
                      </Button>
                    </TableCell>
                  </TableRow>
                ))}
                {rules.categories.length === 0 && (
                  <TableRow>
                    <TableCell colSpan={4} className="py-4 text-center text-sm text-muted-foreground">
                      Every category uses the window above.
                    </TableCell>
                  </TableRow>
                )}
              </TableBody>
            </Table>
          </div>
        </div>
      )}
      {editing && (
        <CategoryRuleDialog
          key={editing === "new" ? "new" : editing.category_id}
          rule={editing === "new" ? null : editing}
          defaultDays={rules?.alert_days ?? 30}
          onClose={() => setEditing(null)}
          onSaved={apply}
        />
      )}
    </Panel>
  );
}

function CategoryRuleDialog({
  rule,
  defaultDays,
  onClose,
  onSaved,
}: {
  rule: CategoryExpiryRule | null;
  defaultDays: number;
  onClose: () => void;
  onSaved: (r: ExpiryRules) => void;
}) {
  const [categories, setCategories] = useState<Category[]>([]);
  const [categoryId, setCategoryId] = useState(rule?.category_id ?? "");
  const [ownWindow, setOwnWindow] = useState(rule ? rule.expiry_alert_days !== null : true);
  const [alertDays, setAlertDays] = useState(String(rule?.expiry_alert_days ?? defaultDays));
  const [minShelf, setMinShelf] = useState(String(rule?.min_shelf_life_days ?? 0));
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (rule) return;
    api
      .get<{ categories: Category[] }>("/api/v1/categories")
      .then((d) => setCategories(d.categories))
      .catch(() => {});
  }, [rule]);

  const a = Number(alertDays);
  const m = Number(minShelf);
  const ok = (n: number) => Number.isInteger(n) && n >= 0 && n <= 3650;
  const invalid = !categoryId || (ownWindow && !ok(a)) || !ok(m);

  async function save() {
    if (invalid) return;
    setBusy(true);
    setError(null);
    try {
      const r = await api.put<ExpiryRules>(`/api/v1/inventory/expiry-rules/categories/${categoryId}`, {
        expiry_alert_days: ownWindow ? a : null,
        min_shelf_life_days: m,
      });
      toast.success("Category rule saved");
      onSaved(r);
      onClose();
    } catch (e) {
      setError(e instanceof ApiError ? e.message : "Could not save the category rule");
    } finally {
      setBusy(false);
    }
  }

  return (
    <Modal
      open
      onOpenChange={(o) => !o && !busy && onClose()}
      title={rule ? `Expiry rule · ${rule.name}` : "Add a category rule"}
      description="Applies to every product in the category."
      footer={
        <>
          <Button variant="outline" onClick={onClose} disabled={busy}>
            Cancel
          </Button>
          <Button type="submit" form="category-expiry-form" disabled={busy || invalid}>
            {busy ? "Saving..." : "Save"}
          </Button>
        </>
      }
    >
      <form
        id="category-expiry-form"
        className="flex flex-col gap-4"
        onSubmit={(e) => {
          e.preventDefault();
          void save();
        }}
      >
        {!rule && (
          <Field label="Category" htmlFor="rule-category">
            <SearchSelect
              id="rule-category"
              value={categoryId}
              onChange={setCategoryId}
              options={categories.map((c) => ({ value: c.category_id, label: c.path || c.name }))}
              placeholder="Choose a category"
            />
          </Field>
        )}
        <label className="flex items-center gap-2 text-sm">
          <input type="checkbox" checked={ownWindow} onChange={(e) => setOwnWindow(e.target.checked)} />
          Its own &quot;expiring soon&quot; window (otherwise {defaultDays} days)
        </label>
        {ownWindow && (
          <Field label="Expiring soon within (days)" htmlFor="rule-alert-days">
            <Input id="rule-alert-days" type="number" min="0" max="3650" value={alertDays} onChange={(e) => setAlertDays(e.target.value)} />
          </Field>
        )}
        <Field label="Can't be sold within (days of expiry)" htmlFor="rule-min-shelf">
          <Input id="rule-min-shelf" type="number" min="0" max="3650" value={minShelf} onChange={(e) => setMinShelf(e.target.value)} />
        </Field>
        <p className="text-xs text-muted-foreground">
          0 = sellable until the expiry date. Above 0, the till refuses a batch that close to its date (as it already does for
          expired stock).
        </p>
        {error && <p className="text-sm text-destructive">{error}</p>}
      </form>
    </Modal>
  );
}
