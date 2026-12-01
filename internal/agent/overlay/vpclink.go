package overlay

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/maburvm/panel/internal/shared/models"
)

// A private network (VPC) with VMs on more than one node is joined by one
// VXLAN interface per node, a port of that VPC's own guest bridge and of no
// other. Its packets go to the other nodes' overlay addresses, so they only
// ever travel inside the WireGuard overlay:
//
//   - the interface sends from this node's overlay address, which exists on
//     the overlay interface only;
//   - every forwarding entry names the overlay interface as its way out;
//   - the overlay's outbound guard drops anything for the overlay range that
//     would leave another way.
//
// Nothing is learned from the tunnel. Broadcasts go to each other node of
// the VPC (an all-zero entry per node), and each VM on another node has an
// entry of its own, which the panel keeps current.
//
// Every node that hosts the VPC has the VPC's gateway, with the same address
// and MAC, and sends its own VMs out through its own public address. So the
// gateway must never be seen through the tunnel, and DHCP stays on the node
// that holds the lease. Filters on the VXLAN interface itself (tc flower, in
// both directions) see to that; they need no bridge netfilter, and they go
// away with the interface.

const (
	// VPCLinkPrefix starts the name of every VPC's VXLAN interface.
	VPCLinkPrefix = "mvx"
	// gatewayIf is the gateway's interface inside a VPC's router namespace.
	gatewayIf = "eth-int"
	// vpcInnerMTU is what the VXLAN interface carries. A guest still at 1500
	// keeps working: a packet of its that is too large for the overlay is
	// sent on in two pieces (and, on kernel 5.9 and later, a guest that
	// forbids that is told the size that fits). Guests are told the smaller
	// MTU so that it does not come to this.
	vpcInnerMTU = models.UnderlayMTU

	zeroMAC = "00:00:00:00:00:00"
)

// VPCLink is this node's end of one VPC's link to the other nodes.
type VPCLink struct {
	// Device is the VXLAN interface and Bridge the VPC's guest bridge.
	Device string
	Bridge string
	// GatewayPort is the bridge port the VPC's router namespace is behind,
	// and Netns that namespace.
	GatewayPort string
	Netns       string
	VNI         int
	// Gateway is the VPC's gateway address, GatewayMAC the MAC it answers
	// with on every node.
	Gateway    string
	GatewayMAC string
	// Peers are the overlay addresses of the other nodes that host the VPC.
	Peers []string
	// RemoteMACs maps the MAC of each VM on another node to that node's
	// overlay address.
	RemoteMACs map[string]string
}

var netnsRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,32}$`)

// checkGateway checks what SetVPCGatewayMAC and the filters put on a command
// line.
func (l *VPCLink) checkGateway() error {
	if !models.ValidInterfaceName(l.GatewayPort) || !netnsRe.MatchString(l.Netns) {
		return fmt.Errorf("unusable gateway port %q or namespace %q", l.GatewayPort, l.Netns)
	}
	mac, err := models.NormalizeMAC(l.GatewayMAC)
	if err != nil {
		return fmt.Errorf("gateway MAC: %w", err)
	}
	l.GatewayMAC = mac
	return nil
}

// normalize checks the link against the overlay as it is on this node. Every
// value ends up on a command line, so each is parsed here.
func (l *VPCLink) normalize(st state) error {
	if !models.ValidInterfaceName(l.Device) || !strings.HasPrefix(l.Device, VPCLinkPrefix) || !models.ValidInterfaceName(l.Bridge) {
		return fmt.Errorf("unusable interface name %q or %q", l.Device, l.Bridge)
	}
	if err := l.checkGateway(); err != nil {
		return err
	}
	if l.VNI < 1 || l.VNI > models.VPCMaxVNI {
		return fmt.Errorf("the network id %d is not between 1 and %d", l.VNI, models.VPCMaxVNI)
	}
	gw, err := netip.ParseAddr(l.Gateway)
	if err != nil || !gw.Is4() {
		return fmt.Errorf("the gateway %q is not an IPv4 address", l.Gateway)
	}
	l.Gateway = gw.String()
	if len(l.Peers) == 0 {
		return errors.New("a link needs at least one other node")
	}
	known := map[string]bool{}
	for _, p := range st.Peers {
		known[p.Address] = true
	}
	peers := map[string]bool{}
	for i, p := range l.Peers {
		a, err := netip.ParseAddr(p)
		if err != nil || !known[a.String()] {
			// Only a node the overlay already talks to: anything else would
			// not be carried by WireGuard.
			return fmt.Errorf("%q is not the overlay address of a node this node's overlay knows", p)
		}
		if peers[a.String()] {
			return fmt.Errorf("the node at %s is listed twice", a)
		}
		peers[a.String()] = true
		l.Peers[i] = a.String()
	}
	sort.Strings(l.Peers)
	macs := map[string]string{}
	for mac, dst := range l.RemoteMACs {
		m, err := models.NormalizeMAC(mac)
		if err != nil {
			return err
		}
		if m == l.GatewayMAC {
			return fmt.Errorf("%s is the gateway's MAC and cannot be a VM's on another node", m)
		}
		a, err := netip.ParseAddr(dst)
		if err != nil || !peers[a.String()] {
			return fmt.Errorf("the VM with MAC %s is on a node (%q) that is not one of this link's", m, dst)
		}
		macs[m] = a.String()
	}
	l.RemoteMACs = macs
	return nil
}

// filters are what the VXLAN interface drops, the same in both directions:
// anything from or to the gateway's MAC, ARP about the gateway's address,
// and DHCP.
func (l VPCLink) filters() [][]string {
	return [][]string{
		{"pref", "1", "protocol", "all", "flower", "src_mac", l.GatewayMAC, "action", "drop"},
		{"pref", "2", "protocol", "all", "flower", "dst_mac", l.GatewayMAC, "action", "drop"},
		{"pref", "3", "protocol", "arp", "flower", "arp_tip", l.Gateway, "action", "drop"},
		{"pref", "4", "protocol", "arp", "flower", "arp_sip", l.Gateway, "action", "drop"},
		{"pref", "5", "protocol", "ip", "flower", "ip_proto", "udp", "dst_port", "67", "action", "drop"},
		{"pref", "6", "protocol", "ip", "flower", "ip_proto", "udp", "dst_port", "68", "action", "drop"},
	}
}

// SetVPCGatewayMAC gives a VPC's gateway the MAC it has on every node and
// pins that MAC to the gateway's own bridge port, so a frame for the gateway
// is never flooded. It reports whether the MAC changed: guests then need
// telling (a gratuitous ARP). Nothing is done when it is already right.
func SetVPCGatewayMAC(ctx context.Context, l VPCLink) (changed bool, err error) {
	if err := l.checkGateway(); err != nil {
		return false, err
	}
	mu.Lock()
	defer mu.Unlock()
	cur, err := run(ctx, "", "", "ip", "netns", "exec", l.Netns, "cat", "/sys/class/net/"+gatewayIf+"/address")
	if err != nil {
		return false, err
	}
	if strings.EqualFold(strings.TrimSpace(cur), l.GatewayMAC) {
		return false, nil
	}
	// Pinned first: once the MAC is set, a failed pin would never be retried.
	if _, err := run(ctx, "", "", "bridge", "fdb", "replace", l.GatewayMAC, "dev", l.GatewayPort, "master", "static"); err != nil {
		return false, err
	}
	if _, err := run(ctx, "", "", "ip", "netns", "exec", l.Netns, "ip", "link", "set", "dev", gatewayIf, "address", l.GatewayMAC); err != nil {
		return false, err
	}
	return true, nil
}

// EnsureVPCLink builds this node's end of a VPC's link, or brings it in line
// with l. built is true when the interface had to be made. A link that
// cannot be built whole is not left half built.
func EnsureVPCLink(ctx context.Context, l VPCLink) (built bool, err error) {
	mu.Lock()
	defer mu.Unlock()
	st, ok := load()
	if !ok {
		return false, errors.New("the private network overlay is not enabled on this node")
	}
	if err := l.normalize(st); err != nil {
		return false, err
	}
	// The overlay's guards before any link: the kernel takes VXLAN on its port
	// from every interface, so without them a link would take frames from the
	// internet. They may be missing when the overlay could not be put back
	// (after a reboot, say). No guards, no link.
	if _, err := ensureFirewall(ctx, st.Config); err != nil {
		if ctx.Err() != nil {
			return false, err // the caller gave up; iptables did not fail
		}
		_, _ = run(ctx, "", "", "ip", "link", "del", l.Device)
		return false, fmt.Errorf("the overlay's firewall guards are not in place, so the link is down: %w", err)
	}

	out, lerr := Run(ctx, "", "ip", "-d", "-o", "link", "show", "dev", l.Device)
	exists := lerr == nil
	if exists && !(l.deviceMatches(out, st.Address) && l.filtersInPlace(ctx)) {
		// Made again from nothing rather than patched: the filters are in
		// place before it carries a frame.
		if _, err := run(ctx, "", "", "ip", "link", "del", l.Device); err != nil {
			return false, err
		}
		exists = false
	}
	if !exists {
		if err := l.build(ctx, st.Address); err != nil {
			_, _ = run(context.WithoutCancel(ctx), "", "", "ip", "link", "del", l.Device)
			return false, err
		}
		built = true
	}
	return built, l.syncFDB(ctx)
}

// RemoveVPCLink takes a VPC's link off this node. Its filters and forwarding
// entries go with the interface.
func RemoveVPCLink(ctx context.Context, device string) error {
	if !models.ValidInterfaceName(device) || !strings.HasPrefix(device, VPCLinkPrefix) {
		return fmt.Errorf("unusable interface name %q", device)
	}
	mu.Lock()
	defer mu.Unlock()
	if _, err := Run(ctx, "", "ip", "-o", "link", "show", "dev", device); err != nil {
		return nil // not there
	}
	_, err := run(ctx, "", "", "ip", "link", "del", device)
	return err
}

// removeVPCLinks takes every VPC's link off this node. A link cannot outlive
// the overlay: without the overlay's guards its port would take VXLAN from
// anywhere.
func removeVPCLinks(ctx context.Context) {
	out, err := Run(ctx, "", "ip", "-o", "link", "show", "type", "vxlan")
	if err != nil {
		return
	}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimSuffix(f[1], ":"), "@")
		if strings.HasPrefix(name, VPCLinkPrefix) && models.ValidInterfaceName(name) {
			_, _ = run(ctx, "", "", "ip", "link", "del", name)
		}
	}
}

// build makes the interface. It joins the bridge and comes up only after its
// filters are in place.
func (l VPCLink) build(ctx context.Context, local string) error {
	steps := [][]string{
		// No "dev": bound to the overlay interface it could not carry more
		// than that interface's MTU less the VXLAN header.
		{"ip", "link", "add", l.Device, "type", "vxlan", "id", strconv.Itoa(l.VNI), "local", local,
			"dstport", strconv.Itoa(VXLANPort), "nolearning"},
		{"ip", "link", "set", "dev", l.Device, "mtu", strconv.Itoa(vpcInnerMTU)},
		{"tc", "qdisc", "add", "dev", l.Device, "clsact"},
	}
	for _, dir := range []string{"egress", "ingress"} {
		for _, f := range l.filters() {
			steps = append(steps, append([]string{"tc", "filter", "add", "dev", l.Device, dir}, f...))
		}
	}
	steps = append(steps,
		[]string{"ip", "link", "set", "dev", l.Device, "master", l.Bridge},
		[]string{"ip", "link", "set", "dev", l.Device, "up"})
	for _, s := range steps {
		if _, err := run(ctx, "", "", s...); err != nil {
			if s[0] == "tc" {
				return fmt.Errorf("the link's filters could not be installed (does this node's kernel have sch_ingress and cls_flower?): %w", err)
			}
			return err
		}
	}
	return nil
}

// deviceMatches reads `ip -d -o link show` and reports whether the interface
// is the one l asks for: its network id, source address, port, bridge and MTU.
func (l VPCLink) deviceMatches(out, local string) bool {
	f := strings.Fields(out)
	return fieldAfter(f, "id") == strconv.Itoa(l.VNI) && fieldAfter(f, "local") == local &&
		fieldAfter(f, "dstport") == strconv.Itoa(VXLANPort) && fieldAfter(f, "master") == l.Bridge &&
		fieldAfter(f, "mtu") == strconv.Itoa(vpcInnerMTU) && strings.Contains(out, " nolearning") && linkUp(out)
}

// filtersInPlace reports whether every filter is still on the interface.
func (l VPCLink) filtersInPlace(ctx context.Context) bool {
	for _, dir := range []string{"egress", "ingress"} {
		out, err := run(ctx, "", "", "tc", "filter", "show", "dev", l.Device, dir)
		if err != nil {
			return false
		}
		for _, f := range l.filters() {
			if !strings.Contains(out, "pref "+f[1]+" flower") {
				return false
			}
		}
	}
	return true
}

// fdbEntry is one destination of a MAC on the VXLAN interface.
type fdbEntry struct{ dst, via string }

// parseFDB reads `bridge fdb show dev <vxlan>`: the entries that name a
// destination node, by MAC. The bridge's own entries for the port have none.
func parseFDB(out string) map[string][]fdbEntry {
	have := map[string][]fdbEntry{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		if dst := fieldAfter(f, "dst"); dst != "" {
			mac := strings.ToLower(f[0])
			have[mac] = append(have[mac], fdbEntry{dst: dst, via: fieldAfter(f, "via")})
		}
	}
	return have
}

// syncFDB makes the interface's forwarding entries exactly the ones l asks
// for, changing only those that differ.
func (l VPCLink) syncFDB(ctx context.Context) error {
	out, err := run(ctx, "", "", "bridge", "fdb", "show", "dev", l.Device)
	if err != nil {
		return err
	}
	have := parseFDB(out)
	want := map[string][]string{zeroMAC: l.Peers}
	for mac, dst := range l.RemoteMACs {
		want[mac] = []string{dst}
	}
	macs := make([]string, 0, len(have)+len(want))
	for m := range want {
		macs = append(macs, m)
	}
	for m := range have {
		if _, ok := want[m]; !ok {
			macs = append(macs, m)
		}
	}
	sort.Strings(macs)
	for _, mac := range macs {
		wanted := map[string]bool{}
		for _, d := range want[mac] {
			wanted[d] = true
		}
		present := map[string]bool{}
		foreign := false
		for _, e := range have[mac] {
			if e.via != Interface {
				foreign = true // not through the overlay: never left in place
			}
		}
		if foreign {
			if _, err := run(ctx, "", "", "bridge", "fdb", "del", mac, "dev", l.Device, "self"); err != nil {
				return err
			}
		} else {
			for _, e := range have[mac] {
				if wanted[e.dst] {
					present[e.dst] = true
					continue
				}
				if _, err := run(ctx, "", "", "bridge", "fdb", "del", mac, "dev", l.Device, "dst", e.dst, "via", Interface, "self"); err != nil {
					return err
				}
			}
		}
		for _, d := range want[mac] {
			if present[d] {
				continue
			}
			if _, err := run(ctx, "", "", "bridge", "fdb", "append", mac, "dev", l.Device, "dst", d, "via", Interface, "self", "permanent"); err != nil {
				return err
			}
		}
	}
	return nil
}
