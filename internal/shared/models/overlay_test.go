package models

import (
	"net"
	"net/netip"
	"testing"
)

// Customer networks are RFC 1918 and their host links link-local; the overlay
// range must be in neither, so no address can ever mean two things.
func TestParseOverlayRange(t *testing.T) {
	for in, want := range map[string]string{
		DefaultOverlayRange: "100.96.0.0/24",
		" 100.127.9.77/28 ": "100.127.9.64/28",
		"100.64.0.0/16":     "100.64.0.0/16",
	} {
		if got, err := ParseOverlayRange(in); err != nil || got.String() != want {
			t.Errorf("ParseOverlayRange(%q) = %v, %v; want %s", in, got, err, want)
		}
	}
	for _, in := range []string{"", "10.0.0.0/24", "172.16.0.0/24", "192.168.1.0/24", "169.254.128.0/24", "203.0.113.0/24",
		"100.128.0.0/24", "100.64.0.0/10", "100.64.0.0/15", "100.96.0.0/29", "100.96.0.1", "fd00::/64", "0.0.0.0/0"} {
		if got, err := ParseOverlayRange(in); err == nil {
			t.Errorf("ParseOverlayRange(%q) = %v, want it refused", in, got)
		}
	}
}

func TestNextOverlayAddress(t *testing.T) {
	p := netip.MustParsePrefix("100.96.0.0/28")
	used := map[string]bool{}
	var got []string
	for {
		a, ok := NextOverlayAddress(p, used)
		if !ok {
			break
		}
		used[a] = true
		got = append(got, a)
	}
	// Never the network or the broadcast address.
	if len(got) != 14 || got[0] != "100.96.0.1" || got[13] != "100.96.0.14" {
		t.Fatalf("addresses = %v", got)
	}
	delete(used, "100.96.0.5")
	if a, _ := NextOverlayAddress(p, used); a != "100.96.0.5" {
		t.Errorf("a freed address is handed out again, got %s", a)
	}
}

func TestValidWGKey(t *testing.T) {
	if !ValidWGKey("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=") {
		t.Error("a 32-byte base64 key was refused")
	}
	for _, k := range []string{"", "abc", "MDEyMzQ1Njc4OWFiY2RlZg==", "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=\n[Peer]",
		"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=\n", "MDEyMzQ1Njc4OWFi\nY2RlZjAxMjM0NTY3ODlhYmNkZWY="} {
		if ValidWGKey(k) {
			t.Errorf("%q was taken for a key", k)
		}
	}
}

// The MTU guests of a spanning VPC are told must fit, with every header the
// two tunnels add, in the 1500 bytes the path between sites carries, whether
// the nodes reach each other over IPv4 or IPv6.
func TestVPCSpanMTUArithmetic(t *testing.T) {
	if WireGuardOverheadV4 != 60 || WireGuardOverheadV6 != 80 || VXLANOverhead != 50 {
		t.Fatalf("overheads = %d, %d, %d; want 60, 80, 50", WireGuardOverheadV4, WireGuardOverheadV6, VXLANOverhead)
	}
	if OverlayMTU != 1420 || VPCSpanMTU != 1370 {
		t.Fatalf("overlay MTU %d, VPC MTU %d; want 1420 and 1370", OverlayMTU, VPCSpanMTU)
	}
	for _, wg := range []int{WireGuardOverheadV4, WireGuardOverheadV6} {
		if outer := VPCSpanMTU + VXLANOverhead + wg; outer > UnderlayMTU {
			t.Errorf("a %d-byte guest packet becomes %d bytes on the wire, over %d", VPCSpanMTU, outer, UnderlayMTU)
		}
	}
	// One byte more would no longer fit beside the larger header.
	if VPCSpanMTU+1+VXLANOverhead+WireGuardOverheadV6 <= UnderlayMTU {
		t.Error("the VPC MTU is not the largest that fits")
	}
	// A node whose overlay MTU was lowered carries that much less.
	if got := VPCMTUFor(1380); got != 1330 {
		t.Errorf("VPCMTUFor(1380) = %d, want 1330", got)
	}
	if VPCMTUFor(OverlayMTU) != VPCSpanMTU {
		t.Error("VPCMTUFor disagrees with VPCSpanMTU")
	}
}

// Every node must work out the same gateway MAC, and it must be one a guest
// card can never have.
func TestVPCGatewayMAC(t *testing.T) {
	a := VPCGatewayMAC("8e369345-e81a-4f44-9d23-15454b85b4af")
	if a != VPCGatewayMAC("8e369345-e81a-4f44-9d23-15454b85b4af") {
		t.Fatal("not stable")
	}
	if a == VPCGatewayMAC("1ab67382-897d-460c-afbb-55c3b309299f") {
		t.Fatal("two VPCs share a gateway MAC")
	}
	hw, err := net.ParseMAC(a)
	if err != nil || len(hw) != 6 {
		t.Fatalf("%q is not a MAC", a)
	}
	// Unicast and locally administered; guest cards are 52:54:00.
	if hw[0]&1 != 0 || hw[0]&2 == 0 || hw[0] == 0x52 {
		t.Fatalf("%s must be a locally administered unicast MAC outside the guest prefix", a)
	}
	if _, err := NormalizeMAC(a); err != nil {
		t.Fatal(err)
	}
}
