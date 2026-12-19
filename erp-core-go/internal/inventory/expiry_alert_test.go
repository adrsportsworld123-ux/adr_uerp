package inventory

import "testing"

func days(d int) *int { return &d }

func batch(no string, d *int, sellable bool) AlertBatch {
	var date *string
	if d != nil {
		s := "date"
		date = &s
	}
	return AlertBatch{BatchNo: no, ExpiryDate: date, DaysUntilExpiry: d, Quantity: "5", sellable: sellable}
}

func TestClassifyExpiry(t *testing.T) {
	cases := []struct {
		name         string
		enabled      bool
		alertDays    int
		stock, cart  []AlertBatch
		want         string
		wantNext     string
		wantExpiring int
		wantExpired  int
	}{
		{"no batches", true, 30, nil, nil, ExpiryStatusOK, "", 0, 0},
		{"far from expiry", true, 30, []AlertBatch{batch("A", days(90), true)}, nil, ExpiryStatusOK, "A", 0, 0},
		{"no expiry date", true, 30, []AlertBatch{batch("A", nil, true)}, nil, ExpiryStatusOK, "A", 0, 0},
		{"next within window", true, 30, []AlertBatch{batch("A", days(10), true), batch("B", days(90), true)}, nil,
			ExpiryStatusExpiringSoon, "A", 1, 0},
		{"window edge counts", true, 30, []AlertBatch{batch("A", days(30), true)}, nil, ExpiryStatusExpiringSoon, "A", 1, 0},
		{"expires today", true, 0, []AlertBatch{batch("A", days(0), true)}, nil, ExpiryStatusExpiringSoon, "A", 1, 0},
		{"all expired", true, 30, []AlertBatch{batch("A", days(-2), false)}, nil, ExpiryStatusExpired, "", 0, 1},
		{"short shelf life only", true, 30, []AlertBatch{batch("A", days(5), false)}, nil, ExpiryStatusExpired, "", 0, 1},
		{"expired on shelf, good stock sells", true, 30, []AlertBatch{batch("A", days(-2), false), batch("B", days(200), true)}, nil,
			ExpiryStatusExpiredOnShelf, "B", 0, 1},
		{"expired on shelf and next expiring", true, 30, []AlertBatch{batch("A", days(-2), false), batch("B", days(3), true)}, nil,
			ExpiryStatusExpiringSoon, "B", 1, 1},
		{"cart drew soon-expiring batch, next is fine", true, 30, []AlertBatch{batch("B", days(200), true)},
			[]AlertBatch{batch("A", days(4), true)}, ExpiryStatusExpiringSoon, "B", 0, 0},
		{"cart drew fine batch: judged on the cart", true, 30, []AlertBatch{batch("A", days(4), true)},
			[]AlertBatch{batch("B", days(200), true)}, ExpiryStatusOK, "A", 1, 0},
		{"switched off", false, 30, []AlertBatch{batch("A", days(-2), false)}, nil, ExpiryStatusOff, "", 0, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, next, expiring, expired := classifyExpiry(c.enabled, c.alertDays, c.stock, c.cart)
			if got != c.want {
				t.Fatalf("status = %q, want %q", got, c.want)
			}
			gotNext := ""
			if next != nil {
				gotNext = next.BatchNo
			}
			if gotNext != c.wantNext {
				t.Fatalf("next = %q, want %q", gotNext, c.wantNext)
			}
			if len(expiring) != c.wantExpiring || len(expired) != c.wantExpired {
				t.Fatalf("expiring/expired = %d/%d, want %d/%d", len(expiring), len(expired), c.wantExpiring, c.wantExpired)
			}
			if expiring == nil || expired == nil {
				t.Fatal("lists must be non-nil so they encode as []")
			}
		})
	}
}
