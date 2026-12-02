package models

import "testing"

func TestIPOrCIDR(t *testing.T) {
	type r struct {
		S string `validate:"ip_or_cidr"`
	}
	for s, ok := range map[string]bool{
		"": true, "10.0.0.1": true, "103.122.246.0/24": true,
		"2602:fac2:20::/44": true, "2001:db8::1": true,
		"999.1.1.1": false, "10.0.0.0/33": false, "2001:db8::/129": false, "nope": false,
	} {
		if got := validate.Struct(r{s}) == nil; got != ok {
			t.Errorf("%q: valid=%v, want %v", s, got, ok)
		}
	}
}
