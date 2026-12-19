package inventory

import (
	"encoding/json"
	"testing"
)

func TestParseExpiryField(t *testing.T) {
	cases := []struct {
		name        string
		raw         string
		wantDate    string // "" = nil
		wantPresent bool
		wantErr     bool
	}{
		{"absent", "", "", false, false},
		{"null clears", "null", "", true, false},
		{"date sets", `"2027-03-31"`, "2027-03-31", true, false},
		{"date trimmed", `" 2027-03-31 "`, "2027-03-31", true, false},
		{"past date allowed", `"2020-01-01"`, "2020-01-01", true, false},
		{"bad format", `"31/03/2027"`, "", true, true},
		{"empty string", `""`, "", true, true},
		{"number", `20270331`, "", true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var raw json.RawMessage
			if c.raw != "" {
				raw = json.RawMessage(c.raw)
			}
			got, present, err := parseExpiryField(raw)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, c.wantErr)
			}
			if present != c.wantPresent {
				t.Fatalf("present = %v, want %v", present, c.wantPresent)
			}
			if c.wantErr {
				return
			}
			if c.wantDate == "" && got != nil {
				t.Fatalf("got %q, want nil", *got)
			}
			if c.wantDate != "" && (got == nil || *got != c.wantDate) {
				t.Fatalf("got %v, want %q", got, c.wantDate)
			}
		})
	}
}

func TestBatchExpiryRequestDistinguishesNullFromAbsent(t *testing.T) {
	var absent, null batchExpiryRequest
	if err := json.Unmarshal([]byte(`{"reason":"x"}`), &absent); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"expiry_date":null,"reason":"x"}`), &null); err != nil {
		t.Fatal(err)
	}
	if _, present, _ := parseExpiryField(absent.ExpiryDate); present {
		t.Fatal("omitted expiry_date must not count as present (it would clear the date)")
	}
	if _, present, _ := parseExpiryField(null.ExpiryDate); !present {
		t.Fatal("explicit null must count as present (clear)")
	}
}
