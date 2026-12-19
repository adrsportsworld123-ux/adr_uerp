"use client";

// Phase 1's Product & Catalog Management — the actual product-creation
// gap, found during an explicit "review previous phases for anything
// missing" audit: POST /products (and PATCH /products/{id}) had existed
// in phase0_1_design.md's own contract table since Phase 0/1, but
// neither the endpoint nor any UI for it was ever built — after four
// phases of "fully complete" work, there was still no way to add a
// second product to the one hard-seeded in migrations/002_seed.sql.
// Gated by the new catalog.manage permission (Branch Manager/Merchant
// Admin), same tiered-role pattern pricing.manage/credit.manage already
// use.
import { useEffect, useState } from "react";
import { UnitSelect, useUnits } from "@/components/catalog/units";
import { useRouter } from "next/navigation";
import { toast } from "sonner";
import { api, ApiError } from "@/lib/api-client";
import { Category, CatalogBrand, TaxSlab, CreatedProduct, CategoryAttribute, CollectionSummary, PricingSettings } from "@/lib/types";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { SearchSelect, categoryOption } from "@/components/data/search-select";

import { currencySymbol } from "@/lib/currency";
import { SuggestionHint, useLiveSuggestion, useSuggestionSettings } from "@/components/pricing/suggestions";
import { PageHeader } from "@/components/data/page-header";

export default function NewProductPage() {
  const router = useRouter();

  const [name, setName] = useState("");
  const [shortDescription, setShortDescription] = useState("");
  const [hsnCode, setHsnCode] = useState("");
  const [categoryId, setCategoryId] = useState("");
  const [brandId, setBrandId] = useState("");
  const [taxSlabId, setTaxSlabId] = useState("");

  const [sku, setSku] = useState("");
  const [costPrice, setCostPrice] = useState("");
  const [mrp, setMrp] = useState("");
  const [sellingPrice, setSellingPrice] = useState("");
  // Price suggestions (§3.83): until a price is typed, the field shows the
  // suggestion for the cost, MRP, category, brand and GST entered.
  const [priceTyped, setPriceTyped] = useState(false);
  // Pre-filled from the merchant's default (GET /pricing/settings) once it
  // loads; the user can still flip it per product before saving.
  const [priceIncludesTax, setPriceIncludesTax] = useState(false);
  const { enabled: suggestionsOn } = useSuggestionSettings();
  const suggestion = useLiveSuggestion(
    Number(costPrice) > 0
      ? {
          key: "new",
          cost_price: Number(costPrice),
          mrp: Number(mrp) || 0,
          category_id: categoryId,
          brand_id: brandId,
          tax_slab_id: taxSlabId,
          price_includes_tax: priceIncludesTax,
        }
      : null,
    suggestionsOn,
  );
  const shownPrice = priceTyped || suggestion?.suggested_price == null ? sellingPrice : String(suggestion.suggested_price);

  const [categories, setCategories] = useState<Category[]>([]);
  const [brands, setBrands] = useState<CatalogBrand[]>([]);
  const [taxSlabs, setTaxSlabs] = useState<TaxSlab[]>([]);
  const [collections, setCollections] = useState<CollectionSummary[]>([]);
  const [collectionId, setCollectionId] = useState("");

  // Phase 8: Vertical Expansion — Grocery/FMCG. trackBatch opts this
  // variant into batch/lot + expiry tracking (received via GRN, sold
  // FIFO); pluCode is only meaningful alongside a weighing-scale barcode.
  const [trackBatch, setTrackBatch] = useState(false);
  const [pluCode, setPluCode] = useState("");
  // What the stock is counted in (erp-core-go §3.79); Pieces until chosen.
  const { units } = useUnits();
  const [unitId, setUnitId] = useState("");
  const shownUnit = unitId || units.find((u) => u.code === "PCS")?.unit_id || "";

  // Barcode: the real one already on the product (manually entered — the
  // backend auto-detects/validates EAN-13 for a 13-digit code) and/or a
  // system-generated one. Both can be set together; they coexist rather
  // than one replacing the other — see internal/catalog/barcode_assign.go.
  const [originalBarcode, setOriginalBarcode] = useState("");
  const [generateBarcode, setGenerateBarcode] = useState(false);

  // Phase 8: Vertical Expansion — the category's own declared attribute
  // set (Product Attributes screen), rendered as real form fields here
  // instead of a free-form JSON blob. Empty set (no category, or a
  // category with nothing configured) means no fields render at all —
  // identical to this page's behavior before Phase 8 existed.
  const [categoryAttributes, setCategoryAttributes] = useState<CategoryAttribute[]>([]);
  const [attributeValues, setAttributeValues] = useState<Record<string, string>>({});

  const [newCategoryName, setNewCategoryName] = useState("");
  const [newBrandName, setNewBrandName] = useState("");
  const [newCollectionName, setNewCollectionName] = useState("");

  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  function loadLookups() {
    api.get<{ categories: Category[] }>("/api/v1/categories").then((d) => setCategories(d.categories)).catch(() => {});
    api.get<{ brands: CatalogBrand[] }>("/api/v1/brands").then((d) => setBrands(d.brands)).catch(() => {});
    api.get<{ tax_slabs: TaxSlab[] }>("/api/v1/tax-slabs").then((d) => setTaxSlabs(d.tax_slabs)).catch(() => {});
    api.get<{ collections: CollectionSummary[] }>("/api/v1/collections").then((d) => setCollections(d.collections)).catch(() => {});
  }
  useEffect(loadLookups, []);
  useEffect(() => {
    api
      .get<PricingSettings>("/api/v1/pricing/settings")
      .then((d) => setPriceIncludesTax(d.prices_include_tax_default))
      .catch(() => {});
  }, []);

  useEffect(() => {
    // No setState directly in the effect body (even for the "no category"
    // case) — every branch goes through a promise resolution instead, so
    // this stays a "synchronize with an external fetch" effect rather than
    // the synchronous-setState-in-effect anti-pattern.
    const load = categoryId
      ? api.get<{ attributes: CategoryAttribute[] }>(`/api/v1/categories/${categoryId}/attributes`).then((d) => d.attributes)
      : Promise.resolve<CategoryAttribute[]>([]);
    load
      .then((attrs) => {
        setCategoryAttributes(attrs);
        setAttributeValues({});
      })
      .catch(() => {
        setCategoryAttributes([]);
        setAttributeValues({});
      });
  }, [categoryId]);

  async function addCategory() {
    if (!newCategoryName.trim()) return;
    try {
      const c = await api.post<Category>("/api/v1/categories", { name: newCategoryName.trim() });
      setCategories((prev) => [...prev, c]);
      setCategoryId(c.category_id);
      setNewCategoryName("");
    } catch (e) {
      toast.error(e instanceof ApiError ? e.message : "Could not create category");
    }
  }

  async function addBrand() {
    if (!newBrandName.trim()) return;
    try {
      const b = await api.post<CatalogBrand>("/api/v1/brands", { name: newBrandName.trim() });
      setBrands((prev) => [...prev, b]);
      setBrandId(b.brand_id);
      setNewBrandName("");
    } catch (e) {
      toast.error(e instanceof ApiError ? e.message : "Could not create brand");
    }
  }

  async function addCollection() {
    if (!newCollectionName.trim()) return;
    try {
      const c = await api.post<CollectionSummary>("/api/v1/collections", { name: newCollectionName.trim() });
      setCollections((prev) => [...prev, c]);
      setCollectionId(c.collection_id);
      setNewCollectionName("");
    } catch (e) {
      toast.error(e instanceof ApiError ? e.message : "Could not create collection");
    }
  }

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      const product = await api.post<CreatedProduct>("/api/v1/products", {
        name,
        short_description: shortDescription,
        hsn_code: hsnCode,
        category_id: categoryId || undefined,
        brand_id: brandId || undefined,
        tax_slab_id: taxSlabId || undefined,
        price_includes_tax: priceIncludesTax,
        collection_id: collectionId || undefined,
        unit_id: unitId || undefined,
        variants: [
          {
            sku,
            cost_price: Number(costPrice) || 0,
            mrp: Number(mrp),
            selling_price: Number(shownPrice),
            track_batch: trackBatch,
            plu_code: pluCode || undefined,
            original_barcode: originalBarcode || undefined,
            generate_barcode: generateBarcode,
            attribute_combo: Object.fromEntries(Object.entries(attributeValues).filter(([, v]) => v !== "")),
          },
        ],
      });
      const barcodeBits = [
        product.variants[0]?.original_barcode ? `original ${product.variants[0].original_barcode}` : null,
        product.variants[0]?.generated_barcode ? `system ${product.variants[0].generated_barcode}` : null,
      ].filter(Boolean);
      toast.success(`Created ${product.name}${barcodeBits.length ? ` — barcode: ${barcodeBits.join(", ")}` : ""}`);
      router.push("/pricing");
    } catch (e) {
      setError(e instanceof ApiError ? e.message : "Could not create product");
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="flex flex-col gap-6 max-w-2xl">
      <PageHeader title="New Product" description="A product with its first variant, prices, tax and barcode." />
      <form onSubmit={submit}>
        <Card>
          <CardHeader>
            <CardTitle className="text-base">Product</CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-4">
            <div className="flex flex-col gap-2">
              <Label htmlFor="name">Name</Label>
              <Input id="name" required value={name} onChange={(e) => setName(e.target.value)} />
            </div>
            <div className="flex flex-col gap-2">
              <Label htmlFor="shortDescription">Short description</Label>
              <Input id="shortDescription" value={shortDescription} onChange={(e) => setShortDescription(e.target.value)} />
            </div>
            <div className="flex flex-col gap-2">
              <Label htmlFor="hsnCode">HSN code</Label>
              <Input id="hsnCode" value={hsnCode} onChange={(e) => setHsnCode(e.target.value)} />
            </div>
            <div className="flex flex-col gap-2">
              <Label htmlFor="unit">Counted in</Label>
              <UnitSelect id="unit" value={shownUnit} onChange={setUnitId} units={units} />
            </div>

            <div className="flex items-end gap-2">
              <div className="flex flex-col gap-2 flex-1">
                <Label htmlFor="productCategory">Category (optional)</Label>
                <SearchSelect
                  id="productCategory"
                  ariaLabel="Category"
                  value={categoryId}
                  onChange={setCategoryId}
                  options={categories.map(categoryOption)}
                  noneLabel="None"
                  placeholder="None"
                />
              </div>
              <Input
                placeholder="New category"
                value={newCategoryName}
                onChange={(e) => setNewCategoryName(e.target.value)}
                className="w-40"
              />
              <Button type="button" variant="outline" onClick={addCategory} disabled={!newCategoryName.trim()}>
                Add
              </Button>
            </div>

            {categoryAttributes.length > 0 && (
              <div className="flex flex-col gap-3 border rounded p-3">
                <p className="text-xs text-muted-foreground">
                  This category has a configured attribute set (Product Attributes screen) — fill in what applies.
                </p>
                {categoryAttributes.map((a) => (
                  <div key={a.attribute_id} className="flex flex-col gap-2">
                    <Label>
                      {a.name}
                      {a.unit ? ` (${a.unit})` : ""}
                      {a.required ? " *" : ""}
                    </Label>
                    {a.input_type === "select" ? (
                      <Select
                        value={attributeValues[a.name] ?? ""}
                        onValueChange={(v) => setAttributeValues((prev) => ({ ...prev, [a.name]: v ?? "" }))}
                        items={Object.fromEntries(a.values.map((v) => [v.value, v.value]))}
                      >
                        <SelectTrigger><SelectValue placeholder={a.required ? "Required" : "Optional"} /></SelectTrigger>
                        <SelectContent>
                          {a.values.map((v) => (
                            <SelectItem key={v.value_id} value={v.value}>{v.value}</SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    ) : (
                      <Input
                        type={a.input_type === "number" ? "number" : "text"}
                        required={a.required}
                        value={attributeValues[a.name] ?? ""}
                        onChange={(e) => setAttributeValues((prev) => ({ ...prev, [a.name]: e.target.value }))}
                      />
                    )}
                  </div>
                ))}
              </div>
            )}

            <div className="flex items-end gap-2">
              <div className="flex flex-col gap-2 flex-1">
                <Label htmlFor="productBrand">Brand (optional)</Label>
                <SearchSelect
                  id="productBrand"
                  ariaLabel="Brand"
                  value={brandId}
                  onChange={setBrandId}
                  options={brands.map((b) => ({ value: b.brand_id, label: b.name }))}
                  noneLabel="None"
                  placeholder="None"
                />
              </div>
              <Input placeholder="New brand" value={newBrandName} onChange={(e) => setNewBrandName(e.target.value)} className="w-40" />
              <Button type="button" variant="outline" onClick={addBrand} disabled={!newBrandName.trim()}>
                Add
              </Button>
            </div>

            <div className="flex flex-col gap-2">
              <Label>Tax slab</Label>
              <Select
                value={taxSlabId}
                onValueChange={(v) => setTaxSlabId(v ?? "")}
                items={Object.fromEntries(taxSlabs.map((t) => [t.tax_slab_id, `${t.name} (CGST ${t.cgst_rate}% + SGST ${t.sgst_rate}%)`]))}
              >
                <SelectTrigger>
                  <SelectValue placeholder="None (0% GST)" />
                </SelectTrigger>
                <SelectContent>
                  {taxSlabs.map((t) => (
                    <SelectItem key={t.tax_slab_id} value={t.tax_slab_id}>
                      {t.name} (CGST {t.cgst_rate}% + SGST {t.sgst_rate}%)
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>

            <div className="flex flex-col gap-1">
              <label className="flex items-center gap-2 text-sm">
                <input
                  id="priceIncludesTax"
                  type="checkbox"
                  checked={priceIncludesTax}
                  onChange={(e) => setPriceIncludesTax(e.target.checked)}
                />
                Selling price includes GST
              </label>
              <p className="text-xs text-muted-foreground">
                {priceIncludesTax
                  ? "The customer pays exactly the selling price; GST is extracted from it on the bill."
                  : "GST is added on top of the selling price on the bill."}
              </p>
            </div>

            <div className="flex items-end gap-2">
              <div className="flex flex-col gap-2 flex-1">
                <Label>Collection (optional — Apparel)</Label>
                <Select value={collectionId} onValueChange={(v) => setCollectionId(v ?? "")} items={Object.fromEntries(collections.map((c) => [c.collection_id, c.name]))}>
                  <SelectTrigger>
                    <SelectValue placeholder="None" />
                  </SelectTrigger>
                  <SelectContent>
                    {collections.map((c) => (
                      <SelectItem key={c.collection_id} value={c.collection_id}>
                        {c.name}{c.season ? ` (${c.season})` : ""}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
              <Input
                placeholder="New collection"
                value={newCollectionName}
                onChange={(e) => setNewCollectionName(e.target.value)}
                className="w-40"
              />
              <Button type="button" variant="outline" onClick={addCollection} disabled={!newCollectionName.trim()}>
                Add
              </Button>
            </div>
          </CardContent>
        </Card>

        <Card className="mt-4">
          <CardHeader>
            <CardTitle className="text-base">Initial variant</CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-4">
            <p className="text-xs text-muted-foreground">
              A product needs at least one sellable variant to exist — this creates the first one. Add further size/color
              variants afterward from Pricing; barcodes can be entered/generated right here, or later from Pricing too.
            </p>
            <div className="flex flex-col gap-2">
              <Label htmlFor="sku">SKU</Label>
              <Input id="sku" required value={sku} onChange={(e) => setSku(e.target.value)} />
            </div>
            <div className="grid grid-cols-1 sm:grid-cols-3 gap-4">
              <div className="flex flex-col gap-2">
                <Label htmlFor="costPrice">Cost price ({currencySymbol()})</Label>
                <Input id="costPrice" type="number" min="0" step="0.01" value={costPrice} onChange={(e) => setCostPrice(e.target.value)} />
              </div>
              <div className="flex flex-col gap-2">
                <Label htmlFor="mrp">MRP ({currencySymbol()})</Label>
                <Input id="mrp" type="number" min="0.01" step="0.01" required value={mrp} onChange={(e) => setMrp(e.target.value)} />
              </div>
              <div className="flex flex-col gap-2">
                <Label htmlFor="sellingPrice">Selling price ({currencySymbol()}, {priceIncludesTax ? "incl." : "excl."} GST)</Label>
                <Input
                  id="sellingPrice"
                  type="number"
                  min="0.01"
                  step="0.01"
                  required
                  value={shownPrice}
                  onChange={(e) => {
                    setSellingPrice(e.target.value);
                    setPriceTyped(true);
                  }}
                />
              </div>
            </div>
            {suggestion && (
              <SuggestionHint
                s={suggestion}
                current={shownPrice}
                onUse={(p) => {
                  setSellingPrice(String(p));
                  setPriceTyped(false);
                }}
              />
            )}

            <div className="flex flex-col gap-3 border rounded p-3">
              <p className="text-xs text-muted-foreground">
                Barcode — enter the real one already on the product, generate one of our own, or both (they&apos;re kept
                separately, not one replacing the other).
              </p>
              <div className="flex flex-col gap-2">
                <Label htmlFor="originalBarcode">Original barcode (optional)</Label>
                <Input
                  id="originalBarcode"
                  value={originalBarcode}
                  onChange={(e) => setOriginalBarcode(e.target.value)}
                  placeholder="Scan or type the barcode printed on the product"
                />
              </div>
              <label className="flex items-center gap-2 text-sm">
                <input type="checkbox" checked={generateBarcode} onChange={(e) => setGenerateBarcode(e.target.checked)} />
                Also generate a system barcode
              </label>
            </div>

            <div className="flex flex-col gap-3 border rounded p-3">
              <p className="text-xs text-muted-foreground">Phase 8: Vertical Expansion — Grocery/FMCG</p>
              <label className="flex items-center gap-2 text-sm">
                <input type="checkbox" checked={trackBatch} onChange={(e) => setTrackBatch(e.target.checked)} />
                Track batch/lot number and expiry (perishables)
              </label>
              <p className="text-xs text-muted-foreground">
                The expiry date goes on each batch of stock: after saving, open the product and use Batches &amp; expiry › Add stock with
                expiry, or receive the stock on a GRN.
              </p>
              <div className="flex flex-col gap-2">
                <Label htmlFor="pluCode">Weighing-scale PLU code (optional — for items sold by weight)</Label>
                <Input id="pluCode" value={pluCode} onChange={(e) => setPluCode(e.target.value)} placeholder="e.g. 12345" maxLength={5} />
              </div>
            </div>

            {error && <p className="text-sm text-destructive">{error}</p>}
            <Button type="submit" disabled={busy} className="w-fit">
              {busy ? "Creating..." : "Create product"}
            </Button>
          </CardContent>
        </Card>
      </form>
    </div>
  );
}
