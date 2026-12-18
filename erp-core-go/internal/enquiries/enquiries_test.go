package enquiries

import "testing"

func TestCreateRequestDefaultsAndChecks(t *testing.T) {
	r := createRequest{Subject: "  Size 9 football boots  ", CustomerName: " Ravi ", Phone: " 98400 00000 "}
	r.normalize()
	if r.Type != "product" || r.PreferredContact != "phone" || r.Priority != "normal" || r.Source != "web_admin" {
		t.Fatalf("defaults: %+v", r)
	}
	if r.Subject != "Size 9 football boots" || r.CustomerName != "Ravi" {
		t.Fatalf("not trimmed: %+v", r)
	}
	if err := r.check(); err != nil {
		t.Fatalf("valid request refused: %v", err)
	}

	pos := createRequest{Subject: "x", POSTerminalID: "t1"}
	pos.normalize()
	if pos.Source != "pos" {
		t.Fatalf("a till's enquiry should be source pos, got %q", pos.Source)
	}

	bad := []createRequest{
		{Subject: ""},
		{Subject: "x", Type: "gossip"},
		{Subject: "x", Priority: "asap"},
		{Subject: "x", PreferredContact: "pigeon"},
		{Subject: "x", Email: "not-an-email"},
		{Subject: "x", FollowUpOn: "31-12-2026"},
		{Subject: "x", Source: "kiosk"},
	}
	for i, b := range bad {
		b.normalize()
		if err := b.check(); err == nil {
			t.Errorf("case %d: expected a refusal for %+v", i, b)
		}
	}
}

func TestStatusOrder(t *testing.T) {
	order := []string{"new", "reviewed", "acknowledged", "addressed"}
	for i := 1; i < len(order); i++ {
		if statusRank[order[i-1]] >= statusRank[order[i]] {
			t.Fatalf("%s should come before %s", order[i-1], order[i])
		}
	}
}
