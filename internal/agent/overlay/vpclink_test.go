package overlay

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

// fakeVX is one VXLAN interface on the fake node.
type fakeVX struct {
	add     string // the command that made it
	mtu     string
	master  string
	up      bool
	qdisc   bool
	filters map[string][]string // direction -> "protocol P pref N flower ..."
	fdb     []string            // "mac dst ip via dev"
}

// linkHost is a fakeHost with the overlay up to two other nodes, that also
// answers the commands a VPC link needs.
type linkHost struct {
	*fakeHost
	vx     map[string]*fakeVX
	nsMAC  map[string]string // namespace -> its gateway interface's MAC
	pinned []string          // "mac port" pinned on a gateway port
	noTC   bool
}

const (
	peerB = "100.96.0.2"
	peerC = "100.96.0.3"
)

var peerKeyC = strings.Replace(peerKey, "M", "N", 1)

func newLinkHost(t *testing.T) *linkHost {
	h := &linkHost{fakeHost: newHost(t), vx: map[string]*fakeVX{}, nsMAC: map[string]string{}}
	inner := Run
	Run = func(ctx context.Context, stdin, name string, args ...string) (string, error) {
		if out, err, ok := h.link(name, args); ok {
			h.cmds = append(h.cmds, name+" "+strings.Join(args, " "))
			h.stdin = append(h.stdin, stdin)
			return out, err
		}
		return inner(ctx, stdin, name, args...)
	}
	c := testConfig()
	c.Peers = append(c.Peers, Peer{NodeID: "node-c", PublicKey: peerKeyC, Endpoint: "203.0.113.30:51820", Address: peerC})
	if _, err := Apply(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	h.cmds = nil
	return h
}

func (h *linkHost) link(name string, a []string) (string, error, bool) {
	fail := errors.New("exit status 1")
	cmd := name + " " + strings.Join(a, " ")
	dev := func(i int) *fakeVX {
		if i < len(a) {
			return h.vx[a[i]]
		}
		return nil
	}
	switch {
	case strings.HasPrefix(cmd, "ip -d -o link show dev "):
		v := dev(5)
		if v == nil {
			return "Device does not exist.", fail, true
		}
		flags := "BROADCAST,MULTICAST"
		if v.up {
			flags += ",UP,LOWER_UP"
		}
		f := strings.Fields(v.add)
		return "9: " + a[5] + ": <" + flags + "> mtu " + v.mtu + " qdisc noqueue master " + v.master + " state UNKNOWN mode DEFAULT qlen 1000\\    link/ether 6a:00:00:00:00:01 brd ff:ff:ff:ff:ff:ff promiscuity 1 " +
			strings.Join(f[5:], " ") + " ttl auto ageing 300 udpcsum bridge_slave state forwarding port_id 0x8002\n", nil, true
	case cmd == "ip -o link show type vxlan":
		out := "3: vxlan-other: <UP> mtu 1450\n"
		for name := range h.vx {
			out += "9: " + name + ": <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 qdisc noqueue master x\n"
		}
		return out, nil, true
	case strings.HasPrefix(cmd, "ip -o link show dev ") && a[4] != Interface:
		if dev(4) == nil {
			return "Device does not exist.", fail, true
		}
		return "9: " + a[4] + ": <UP>\n", nil, true
	case strings.HasPrefix(cmd, "ip link add ") && len(a) > 4 && a[4] == "vxlan":
		h.vx[a[2]] = &fakeVX{add: cmd, mtu: "1500", filters: map[string][]string{}}
	case strings.HasPrefix(cmd, "ip link set dev ") && dev(3) != nil:
		switch a[4] {
		case "mtu":
			dev(3).mtu = a[5]
		case "master":
			dev(3).master = a[5]
		case "up":
			dev(3).up = true
		}
	case strings.HasPrefix(cmd, "ip link del ") && dev(2) != nil:
		delete(h.vx, a[2])
	case name == "tc" && h.noTC:
		return "Error: Specified qdisc kind is unknown.", fail, true
	case strings.HasPrefix(cmd, "tc qdisc add dev "):
		dev(3).qdisc = true
	case strings.HasPrefix(cmd, "tc filter add dev "):
		v := dev(3)
		if !v.qdisc {
			return "Error: Parent Qdisc doesn't exists.", fail, true
		}
		v.filters[a[4]] = append(v.filters[a[4]], strings.Join(a[5:], " "))
	case strings.HasPrefix(cmd, "tc filter show dev "):
		out := ""
		if v := dev(3); v != nil {
			for _, f := range v.filters[a[4]] {
				w := strings.Fields(f) // pref N protocol P flower ...
				out += "filter protocol " + w[3] + " pref " + w[1] + " flower chain 0 handle 0x1\n  " + strings.Join(w[5:], " ") + "\n"
			}
		}
		return out, nil, true
	case strings.HasPrefix(cmd, "bridge fdb show dev "):
		v := dev(3)
		if v == nil {
			return "", fail, true
		}
		out := "6a:00:00:00:00:01 master " + v.master + " permanent\n"
		for _, e := range v.fdb {
			out += e + " self permanent\n"
		}
		return out, nil, true
	case strings.HasPrefix(cmd, "bridge fdb append "):
		v := dev(4)
		v.fdb = append(v.fdb, a[2]+" dst "+a[6]+" via "+a[8])
	case strings.HasPrefix(cmd, "bridge fdb del "):
		v := dev(4)
		var keep []string
		for _, e := range v.fdb {
			whole := len(a) == 6 // "del MAC dev DEV self"
			if strings.HasPrefix(e, a[2]+" ") && (whole || strings.HasPrefix(e, a[2]+" dst "+a[6]+" ")) {
				continue
			}
			keep = append(keep, e)
		}
		v.fdb = keep
	case strings.HasPrefix(cmd, "bridge fdb replace "):
		h.pinned = append(h.pinned, a[2]+" "+a[4])
	case strings.HasPrefix(cmd, "ip netns exec ") && a[3] == "cat":
		return h.nsMAC[a[2]] + "\n", nil, true
	case strings.HasPrefix(cmd, "ip netns exec ") && len(a) > 9 && a[8] == "address":
		h.nsMAC[a[2]] = a[9]
	default:
		return "", nil, false
	}
	return "", nil, true
}

const (
	gwMACa = "02:4d:aa:aa:aa:aa"
	gwMACb = "02:4d:bb:bb:bb:bb"
	vmOnB  = "52:54:00:00:00:0b"
	vmOnC  = "52:54:00:00:00:0c"
)

// tenantA and tenantB are two customers' VPCs with the very same subnet.
func tenantA() VPCLink {
	return VPCLink{Device: "mvxaaaaaaaa", Bridge: "mvbaaaaaaaa", GatewayPort: "mviaaaaaaaa", Netns: "mvpc-aaaaaaaa", VNI: 4096,
		Gateway: "10.0.0.1", GatewayMAC: gwMACa, Peers: []string{peerC, peerB}, RemoteMACs: map[string]string{vmOnB: peerB, vmOnC: peerC}}
}

func tenantB() VPCLink {
	return VPCLink{Device: "mvxbbbbbbbb", Bridge: "mvbbbbbbbbb", GatewayPort: "mvibbbbbbbb", Netns: "mvpc-bbbbbbbb", VNI: 4097,
		Gateway: "10.0.0.1", GatewayMAC: gwMACb, Peers: []string{peerB}, RemoteMACs: map[string]string{"52:54:00:00:00:bb": peerB}}
}

func index(cmds []string, prefix string) int {
	for i, c := range cmds {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

func TestVPCLinkIsBuiltInsideTheOverlay(t *testing.T) {
	h := newLinkHost(t)
	built, err := EnsureVPCLink(context.Background(), tenantA())
	if err != nil || !built {
		t.Fatalf("EnsureVPCLink = %v, %v", built, err)
	}
	v := h.vx["mvxaaaaaaaa"]
	if v == nil {
		t.Fatal("no VXLAN interface")
	}
	// From this node's overlay address, on the fixed port, learning nothing.
	if v.add != "ip link add mvxaaaaaaaa type vxlan id 4096 local 100.96.0.1 dstport 4789 nolearning" {
		t.Errorf("made with %q", v.add)
	}
	for _, word := range []string{" remote ", " group ", " dev "} {
		if strings.Contains(v.add, word) {
			t.Errorf("the interface must have no default destination or lower device: %s", v.add)
		}
	}
	if v.master != "mvbaaaaaaaa" || !v.up || v.mtu != "1500" {
		t.Errorf("master %q up %v mtu %s", v.master, v.up, v.mtu)
	}

	// The filters are whole before the interface joins the bridge or comes up.
	lastFilter := -1
	for i, c := range h.cmds {
		if strings.HasPrefix(c, "tc filter add dev mvxaaaaaaaa") {
			lastFilter = i
		}
	}
	join, up := index(h.cmds, "ip link set dev mvxaaaaaaaa master"), index(h.cmds, "ip link set dev mvxaaaaaaaa up")
	if lastFilter < 0 || join < lastFilter || up < join {
		t.Errorf("filters end at %d, bridge at %d, up at %d", lastFilter, join, up)
	}
	want := []string{
		"pref 1 protocol all flower src_mac " + gwMACa + " action drop",  // the gateway's own frames
		"pref 2 protocol all flower dst_mac " + gwMACa + " action drop",  // frames for the gateway
		"pref 3 protocol arp flower arp_tip 10.0.0.1 action drop",        // who has the gateway
		"pref 4 protocol arp flower arp_sip 10.0.0.1 action drop",        // the gateway answering
		"pref 5 protocol ip flower ip_proto udp dst_port 67 action drop", // DHCP to a server
		"pref 6 protocol ip flower ip_proto udp dst_port 68 action drop", // DHCP to a client
	}
	for _, dir := range []string{"egress", "ingress"} {
		if got := strings.Join(v.filters[dir], "\n"); got != strings.Join(want, "\n") {
			t.Errorf("%s filters:\n%s", dir, got)
		}
	}

	// Broadcasts go to each other node; each VM elsewhere has its own entry.
	wantFDB := []string{
		"00:00:00:00:00:00 dst 100.96.0.2 via mvw0",
		"00:00:00:00:00:00 dst 100.96.0.3 via mvw0",
		vmOnB + " dst 100.96.0.2 via mvw0",
		vmOnC + " dst 100.96.0.3 via mvw0",
	}
	if got := strings.Join(v.fdb, "\n"); got != strings.Join(wantFDB, "\n") {
		t.Errorf("forwarding entries:\n%s", got)
	}
	// Every VXLAN packet goes to an overlay address, out of the overlay
	// interface: never to a public address or interface.
	rng := netip.MustParsePrefix("100.96.0.0/24")
	for _, c := range h.cmds {
		if !strings.HasPrefix(c, "bridge fdb append") {
			continue
		}
		f := strings.Fields(c)
		if dst, err := netip.ParseAddr(fieldAfter(f, "dst")); err != nil || !rng.Contains(dst) || fieldAfter(f, "via") != Interface {
			t.Errorf("an entry leaves the overlay: %s", c)
		}
	}
}

func TestVPCLinkThatIsRightIsLeftAlone(t *testing.T) {
	h := newLinkHost(t)
	ctx := context.Background()
	if _, err := EnsureVPCLink(ctx, tenantA()); err != nil {
		t.Fatal(err)
	}
	h.cmds = nil
	built, err := EnsureVPCLink(ctx, tenantA())
	if err != nil || built {
		t.Fatalf("second EnsureVPCLink = %v, %v", built, err)
	}
	for _, c := range h.cmds {
		for _, change := range []string{"ip link add", "ip link set", "ip link del", "tc qdisc", "tc filter add", "bridge fdb append", "bridge fdb del"} {
			if strings.HasPrefix(c, change) {
				t.Errorf("a link that was right was changed: %s", c)
			}
		}
	}
}

// VMs are created, moved and deleted on other nodes, and nodes join and
// leave: only the entries that differ change.
func TestVPCLinkFollowsTheVMsElsewhere(t *testing.T) {
	h := newLinkHost(t)
	ctx := context.Background()
	if _, err := EnsureVPCLink(ctx, tenantA()); err != nil {
		t.Fatal(err)
	}
	h.cmds = nil
	// The VM on C moved to B; C has no VM of the VPC left.
	l := tenantA()
	l.Peers = []string{peerB}
	l.RemoteMACs = map[string]string{vmOnB: peerB, vmOnC: peerB}
	if built, err := EnsureVPCLink(ctx, l); err != nil || built {
		t.Fatalf("EnsureVPCLink = %v, %v", built, err)
	}
	want := []string{
		"00:00:00:00:00:00 dst 100.96.0.2 via mvw0",
		vmOnB + " dst 100.96.0.2 via mvw0",
		vmOnC + " dst 100.96.0.2 via mvw0",
	}
	if got := strings.Join(h.vx["mvxaaaaaaaa"].fdb, "\n"); got != strings.Join(want, "\n") {
		t.Errorf("forwarding entries:\n%s", got)
	}
	var changes []string
	for _, c := range h.cmds {
		if strings.HasPrefix(c, "bridge fdb append") || strings.HasPrefix(c, "bridge fdb del") {
			changes = append(changes, c)
		}
	}
	if len(changes) != 3 { // C's broadcast entry out; the moved VM's entry out and in
		t.Errorf("changed more than what differs: %q", changes)
	}

	// The VM is deleted: its entry goes.
	l.RemoteMACs = map[string]string{vmOnB: peerB}
	if _, err := EnsureVPCLink(ctx, l); err != nil {
		t.Fatal(err)
	}
	if got := h.vx["mvxaaaaaaaa"].fdb; len(got) != 2 {
		t.Errorf("forwarding entries after a delete: %q", got)
	}

	// An entry that does not go through the overlay is never left in place.
	v := h.vx["mvxaaaaaaaa"]
	v.fdb = append(v.fdb, vmOnB+" dst 198.51.100.20 via eth0")
	if _, err := EnsureVPCLink(ctx, l); err != nil {
		t.Fatal(err)
	}
	for _, e := range v.fdb {
		if !strings.HasSuffix(e, "via mvw0") || strings.Contains(e, "198.51.100.20") {
			t.Errorf("an entry outside the overlay was kept: %s", e)
		}
	}
	if len(v.fdb) != 2 {
		t.Errorf("forwarding entries: %q", v.fdb)
	}
}

// Two customers with the same subnet on the same nodes: each VPC has its own
// network id, its own interface in its own bridge only, and its own entries.
// Checked from both sides.
func TestTwoTenantsWithTheSameSubnetStayApart(t *testing.T) {
	h := newLinkHost(t)
	ctx := context.Background()
	a, b := tenantA(), tenantB()
	if a.Gateway != b.Gateway {
		t.Fatal("the test needs both tenants on the same subnet")
	}
	for _, l := range []VPCLink{a, b} {
		if _, err := EnsureVPCLink(ctx, l); err != nil {
			t.Fatal(err)
		}
	}
	va, vb := h.vx[a.Device], h.vx[b.Device]
	if !strings.Contains(va.add, " id 4096 ") || !strings.Contains(vb.add, " id 4097 ") {
		t.Errorf("network ids: %q / %q", va.add, vb.add)
	}
	for _, tc := range []struct {
		name        string
		own, other  VPCLink
		ownV        *fakeVX
		otherBridge string
	}{{"A", a, b, va, b.Bridge}, {"B", b, a, vb, a.Bridge}} {
		if tc.ownV.master != tc.own.Bridge || tc.ownV.master == tc.otherBridge {
			t.Errorf("tenant %s: its interface is in bridge %q", tc.name, tc.ownV.master)
		}
		for mac := range tc.other.RemoteMACs {
			for _, e := range tc.ownV.fdb {
				if strings.HasPrefix(e, mac) {
					t.Errorf("tenant %s's interface forwards to the other tenant's VM %s", tc.name, mac)
				}
			}
		}
		for _, f := range tc.ownV.filters["egress"] {
			if strings.Contains(f, tc.other.GatewayMAC) {
				t.Errorf("tenant %s's filters name the other tenant's gateway", tc.name)
			}
		}
	}
	// No command for one tenant names anything of the other.
	for _, c := range h.cmds {
		if strings.Contains(c, "aaaaaaaa") && strings.Contains(c, "bbbbbbbb") {
			t.Errorf("one command touches both tenants: %s", c)
		}
	}
	// Taking A's link off leaves B's whole, and the other way round.
	if err := RemoveVPCLink(ctx, a.Device); err != nil {
		t.Fatal(err)
	}
	if h.vx[a.Device] != nil || h.vx[b.Device] == nil || len(h.vx[b.Device].fdb) != 2 {
		t.Error("removing tenant A's link touched tenant B's")
	}
	if _, err := EnsureVPCLink(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := RemoveVPCLink(ctx, b.Device); err != nil {
		t.Fatal(err)
	}
	if h.vx[b.Device] != nil || h.vx[a.Device] == nil || len(h.vx[a.Device].fdb) != 4 {
		t.Error("removing tenant B's link touched tenant A's")
	}
}

// An interface that lost its filters, or is not the one asked for, is made
// again from nothing, filters first.
func TestVPCLinkIsRebuiltWhenItDrifted(t *testing.T) {
	for name, drift := range map[string]func(*fakeVX){
		"filters flushed": func(v *fakeVX) { v.filters = map[string][]string{} },
		"one filter gone": func(v *fakeVX) { v.filters["ingress"] = v.filters["ingress"][:5] },
		"other bridge":    func(v *fakeVX) { v.master = "br0" },
		"down":            func(v *fakeVX) { v.up = false },
		"smaller MTU":     func(v *fakeVX) { v.mtu = "1370" },
		"other id":        func(v *fakeVX) { v.add = strings.Replace(v.add, "id 4096", "id 9", 1) },
	} {
		h := newLinkHost(t)
		ctx := context.Background()
		if _, err := EnsureVPCLink(ctx, tenantA()); err != nil {
			t.Fatal(err)
		}
		drift(h.vx["mvxaaaaaaaa"])
		h.cmds = nil
		built, err := EnsureVPCLink(ctx, tenantA())
		v := h.vx["mvxaaaaaaaa"]
		if err != nil || !built || v == nil || len(v.filters["egress"]) != 6 || len(v.filters["ingress"]) != 6 ||
			v.master != "mvbaaaaaaaa" || !v.up || v.mtu != "1500" || len(v.fdb) != 4 || !strings.Contains(v.add, "id 4096") {
			t.Errorf("%s: built %v, err %v, interface %+v", name, built, err, v)
		}
		if index(h.cmds, "ip link del mvxaaaaaaaa") < 0 {
			t.Errorf("%s: patched instead of made again", name)
		}
	}
}

// The kernel takes VXLAN from every interface: a link is built only behind
// the overlay's guards, puts them back when they were flushed, and goes when
// they cannot be put back.
func TestVPCLinkNeverRunsWithoutTheGuards(t *testing.T) {
	h := newLinkHost(t)
	ctx := context.Background()
	h.chains = emptyTables() // a firewall reload flushed everything
	if _, err := EnsureVPCLink(ctx, tenantA()); err != nil {
		t.Fatal(err)
	}
	guard, add := -1, index(h.cmds, "ip link add mvxaaaaaaaa")
	for i, c := range h.cmds {
		if strings.HasPrefix(c, "iptables -w 5 -t mangle -I INPUT 1 -j "+LocalChain) {
			guard = i
		}
	}
	if guard < 0 || add < guard {
		t.Errorf("VXLAN guard at command %d, link made at %d", guard, add)
	}

	failIPT := false
	inner := Run
	Run = func(ctx context.Context, stdin, name string, args ...string) (string, error) {
		if ctx.Err() != nil { // as exec.CommandContext does
			return "", ctx.Err()
		}
		if name == "iptables" && failIPT {
			return "", errors.New("exit status 4")
		}
		return inner(ctx, stdin, name, args...)
	}
	// The panel giving up half way is no reason to take a working link down.
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := EnsureVPCLink(gone, tenantA()); err == nil || h.vx["mvxaaaaaaaa"] == nil {
		t.Fatalf("a cancelled call: err %v, link %v", err, h.vx["mvxaaaaaaaa"])
	}
	failIPT = true
	if _, err := EnsureVPCLink(ctx, tenantA()); err == nil {
		t.Fatal("a link was kept without its guards")
	}
	if h.vx["mvxaaaaaaaa"] != nil {
		t.Error("the link is still there without the guards")
	}
}

// Without tc the gateway and DHCP would cross, so there is no link at all.
func TestVPCLinkWithoutFiltersIsNotLeftBehind(t *testing.T) {
	h := newLinkHost(t)
	h.noTC = true
	_, err := EnsureVPCLink(context.Background(), tenantA())
	if err == nil || !strings.Contains(err.Error(), "cls_flower") {
		t.Fatalf("err = %v", err)
	}
	if len(h.vx) != 0 {
		t.Error("an interface without filters was left on the node")
	}
}

func TestVPCLinkRefusesWhatItCannotSafelyBuild(t *testing.T) {
	bad := map[string]func(*VPCLink){
		"a node the overlay does not know":   func(l *VPCLink) { l.Peers = []string{"100.96.0.9"} },
		"a public address as a node":         func(l *VPCLink) { l.Peers = []string{"198.51.100.20"} },
		"no other node":                      func(l *VPCLink) { l.Peers = nil; l.RemoteMACs = nil },
		"a node twice":                       func(l *VPCLink) { l.Peers = []string{peerB, peerB} },
		"a VM on a node that is not a peer":  func(l *VPCLink) { l.Peers = []string{peerB} },
		"the gateway's MAC as a VM's":        func(l *VPCLink) { l.RemoteMACs[gwMACa] = peerB },
		"a broadcast MAC":                    func(l *VPCLink) { l.RemoteMACs["ff:ff:ff:ff:ff:ff"] = peerB },
		"network id 0":                       func(l *VPCLink) { l.VNI = 0 },
		"network id too large":               func(l *VPCLink) { l.VNI = 1 << 24 },
		"interface name with a space":        func(l *VPCLink) { l.Device = "mvx1 master br0" },
		"another interface's name":           func(l *VPCLink) { l.Device = "eth0" },
		"bridge name too long":               func(l *VPCLink) { l.Bridge = "mvb0123456789abcdef" },
		"namespace with a slash":             func(l *VPCLink) { l.Netns = "../x" },
		"gateway that is not an address":     func(l *VPCLink) { l.Gateway = "10.0.0.1/24" },
		"gateway MAC that is not one":        func(l *VPCLink) { l.GatewayMAC = "action pass" },
		"IPv6 gateway":                       func(l *VPCLink) { l.Gateway = "fd00::1" },
		"a VM MAC with a command behind it":  func(l *VPCLink) { l.RemoteMACs["52:54:00:00:00:01 dev eth0"] = peerB },
		"a node address with a prefix":       func(l *VPCLink) { l.Peers = []string{"100.96.0.2/24"} },
		"this node's own address as a peer":  func(l *VPCLink) { l.Peers = []string{"100.96.0.1"} },
		"a VM pointed at this node's own ip": func(l *VPCLink) { l.RemoteMACs[vmOnB] = "100.96.0.1" },
	}
	for name, mutate := range bad {
		h := newLinkHost(t)
		l := tenantA()
		mutate(&l)
		if _, err := EnsureVPCLink(context.Background(), l); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if len(h.vx) != 0 || len(h.cmds) != 0 {
			t.Errorf("%s: the host was touched: %q", name, h.cmds)
		}
	}
}

// No overlay on this node, no link: there is nothing private to carry it.
// Taking the overlay off takes every VPC's link with it (and nothing else's):
// without the overlay's guards a link's port would take VXLAN from anywhere.
func TestVPCLinkNeedsTheOverlay(t *testing.T) {
	h := newLinkHost(t)
	ctx := context.Background()
	for _, l := range []VPCLink{tenantA(), tenantB()} {
		if _, err := EnsureVPCLink(ctx, l); err != nil {
			t.Fatal(err)
		}
	}
	if err := Remove(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.vx) != 0 {
		t.Fatalf("links outlived the overlay: %v", h.vx)
	}
	if index(h.cmds, "ip link del vxlan-other") >= 0 {
		t.Error("a VXLAN interface that is not a VPC link was removed")
	}
	if index(h.cmds, "ip link del mvx") > index(h.cmds, "ip link del mvw0") {
		t.Error("the links must go before the overlay and its guards do")
	}
	h.cmds = nil
	if _, err := EnsureVPCLink(ctx, tenantA()); err == nil || !strings.Contains(err.Error(), "not enabled") {
		t.Fatalf("err = %v", err)
	}
	if len(h.vx) != 0 {
		t.Error("a link was built with no overlay")
	}
}

func TestRemoveVPCLink(t *testing.T) {
	h := newLinkHost(t)
	ctx := context.Background()
	if _, err := EnsureVPCLink(ctx, tenantA()); err != nil {
		t.Fatal(err)
	}
	if err := RemoveVPCLink(ctx, "mvxaaaaaaaa"); err != nil || len(h.vx) != 0 {
		t.Fatalf("RemoveVPCLink = %v, left %v", err, h.vx)
	}
	h.cmds = nil
	if err := RemoveVPCLink(ctx, "mvxaaaaaaaa"); err != nil || index(h.cmds, "ip link del") >= 0 {
		t.Errorf("removing a link that is not there = %v, ran %q", err, h.cmds)
	}
	for _, name := range []string{"mvx1; reboot", "eth0", "mvw0"} {
		if err := RemoveVPCLink(ctx, name); err == nil {
			t.Errorf("%q was accepted as a VPC link to remove", name)
		}
	}
}

// The gateway takes the MAC it has on every node once, and that MAC is
// pinned to the gateway's own port so a frame for it is never flooded.
func TestSetVPCGatewayMAC(t *testing.T) {
	h := newLinkHost(t)
	ctx := context.Background()
	h.nsMAC["mvpc-aaaaaaaa"] = "6e:11:22:33:44:55"
	changed, err := SetVPCGatewayMAC(ctx, tenantA())
	if err != nil || !changed {
		t.Fatalf("SetVPCGatewayMAC = %v, %v", changed, err)
	}
	if h.nsMAC["mvpc-aaaaaaaa"] != gwMACa {
		t.Errorf("gateway MAC = %s", h.nsMAC["mvpc-aaaaaaaa"])
	}
	if index(h.cmds, "ip netns exec mvpc-aaaaaaaa ip link set dev eth-int address "+gwMACa) < 0 {
		t.Errorf("not set inside the namespace: %q", h.cmds)
	}
	if len(h.pinned) != 1 || h.pinned[0] != gwMACa+" mviaaaaaaaa" {
		t.Errorf("pinned = %q", h.pinned)
	}
	h.cmds = nil
	changed, err = SetVPCGatewayMAC(ctx, tenantA())
	if err != nil || changed || len(h.cmds) != 1 {
		t.Errorf("a gateway that already has its MAC: changed %v, err %v, ran %q", changed, err, h.cmds)
	}
}
