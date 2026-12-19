package inventory

import (
	"errors"
	"testing"
)

func str(s string) *string { return &s }

func TestPlanOpeningBatches(t *testing.T) {
	stock := []branchStockRow{{branchID: "A", onHand: 12}, {branchID: "B", onHand: 0}, {branchID: "C", onHand: 2.5}}
	t.Run("one batch per stocked branch, quantity = on_hand", func(t *testing.T) {
		plan, err := planOpeningBatches(stock, []openingBatchInput{
			{BranchID: "A", BatchNo: " OPEN-A ", ExpiryDate: str("2027-03-31")},
			{BranchID: "C", BatchNo: "OPEN-C", ExpiryDate: str("")},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(plan) != 2 || plan[0].BranchID != "A" || plan[0].BatchNo != "OPEN-A" || plan[0].Quantity != "12.000" || *plan[0].ExpiryDate != "2027-03-31" {
			t.Fatalf("plan[0] = %+v", plan[0])
		}
		if plan[1].Quantity != "2.500" || plan[1].ExpiryDate != nil {
			t.Fatalf("plan[1] = %+v (empty expiry means none)", plan[1])
		}
	})
	t.Run("no stock anywhere: nothing to create", func(t *testing.T) {
		plan, err := planOpeningBatches(nil, nil)
		if err != nil || len(plan) != 0 {
			t.Fatalf("plan=%v err=%v", plan, err)
		}
	})
	code := func(err error) string {
		var se *stockErr
		if errors.As(err, &se) {
			return se.code
		}
		return ""
	}
	cases := []struct {
		name  string
		stock []branchStockRow
		in    []openingBatchInput
		want  string
	}{
		{"stocked branch without a batch", stock, []openingBatchInput{{BranchID: "A", BatchNo: "X"}}, "INVALID_REQUEST"},
		{"blank batch number", stock, []openingBatchInput{{BranchID: "A", BatchNo: " "}, {BranchID: "C", BatchNo: "Y"}}, "INVALID_REQUEST"},
		{"batch for a branch with no stock", stock, []openingBatchInput{{BranchID: "A", BatchNo: "X"}, {BranchID: "C", BatchNo: "Y"}, {BranchID: "B", BatchNo: "Z"}}, "INVALID_REQUEST"},
		{"same branch twice", stock, []openingBatchInput{{BranchID: "A", BatchNo: "X"}, {BranchID: "A", BatchNo: "Y"}}, "INVALID_REQUEST"},
		{"bad date", stock, []openingBatchInput{{BranchID: "A", BatchNo: "X", ExpiryDate: str("31/03/2027")}, {BranchID: "C", BatchNo: "Y"}}, "INVALID_REQUEST"},
		{"reserved in a cart", []branchStockRow{{branchID: "A", onHand: 5, reserved: 1}}, []openingBatchInput{{BranchID: "A", BatchNo: "X"}}, "STOCK_RESERVED"},
		{"negative stock", []branchStockRow{{branchID: "A", onHand: -2}}, nil, "NEGATIVE_STOCK"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := planOpeningBatches(c.stock, c.in); code(err) != c.want {
				t.Fatalf("err = %v, want %s", err, c.want)
			}
		})
	}
}
