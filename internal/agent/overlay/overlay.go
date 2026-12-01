// Package overlay builds this node's end of the private network overlay: one
// WireGuard interface to the other nodes staff enabled, a /32 route to each
// of them, and firewall chains of its own; and, for each private network with
// VMs on other nodes, a VXLAN link carried inside it (vpclink.go). It runs
// ip, wg, iptables, bridge and tc; there is no netlink or cgo here.
//
// What it never does: add a default route, accept more than a peer's own /32,
// or change an address, route or rule it did not create. The private key is
// generated here, kept in a 0600 file, and handed to wg on standard input, so
// it is never on a command line, in a log or in an answer.
package overlay

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/maburvm/panel/internal/shared/models"
)

const (
	// Interface is the WireGuard interface.
	Interface = models.OverlayInterface
	// InputChain (filter table) accepts the WireGuard port from the peers'
	// endpoints. It is installed only when the node's INPUT path can drop a
	// packet.
	InputChain = "MABURVM-OVERLAY-IN"
	// ForwardChain (mangle table) keeps routed traffic off the overlay. Only
	// the node itself talks over it; without this a guest behind the node's
	// NAT could reach the other nodes from an overlay address. It is in
	// mangle because that runs before the filter table, where libvirt, the
	// floating IP and the scan guard chains each put themselves first and
	// accept guest traffic.
	ForwardChain = "MABURVM-OVERLAY-FWD"
	// PreChain (mangle PREROUTING) drops packets to or from the overlay range
	// that did not come in on the overlay. Without it a guest, or anything on
	// the public segment, could reach this node's own overlay address, which
	// the forward guard does not cover because that is local delivery.
	PreChain = "MABURVM-OVERLAY-PRE"
	// OutChain (mangle OUTPUT) drops what this node sends to the overlay range
	// by any way but the overlay. A packet for another node, VXLAN included,
	// can then never leave on a public interface, whatever the routes say.
	OutChain = "MABURVM-OVERLAY-OUT"
	// LocalChain (mangle INPUT) lets VXLAN reach this node from the overlay
	// only. The kernel takes VXLAN on its port from any interface and any
	// address, so without this anyone on the internet could put frames into
	// a private network. INPUT, not PREROUTING: guests' own VXLAN traffic is
	// forwarded or bridged past the node and must not be touched.
	LocalChain = "MABURVM-OVERLAY-LOCAL"

	ruleComment = "maburvm-overlay"
)

// Dir holds the key and the saved settings. The agent points it under its
// data directory.
var Dir = "/var/lib/maburvm/overlay"

// MTU is set on the interface when not 0; 0 leaves WireGuard's 1420.
var MTU int

// VXLANPort is the UDP port private networks that span nodes use between
// nodes. It must be the same on every node.
var VXLANPort = models.OverlayVXLANPort

// Run runs a command, giving it stdin, and returns its combined output.
// Tests replace it.
var Run = func(ctx context.Context, stdin, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// mu lets one change of the overlay run at a time.
var mu sync.Mutex

// Peer is another node of the mesh.
type Peer struct {
	NodeID    string `json:"node_id"`
	PublicKey string `json:"public_key"`
	// Endpoint is an IPv4 address and UDP port.
	Endpoint string `json:"endpoint"`
	// Address is the peer's overlay address, its only allowed address.
	Address string `json:"address"`
}

// Config is the overlay as the panel wants it on this node.
type Config struct {
	ListenPort int    `json:"listen_port"`
	Address    string `json:"address"`
	Range      string `json:"range"`
	Keepalive  int    `json:"keepalive"`
	Peers      []Peer `json:"peers"`
}

// state is what is saved: the settings last applied and the public key.
type state struct {
	Config
	PublicKey string `json:"public_key"`
}

func statePath() string { return filepath.Join(Dir, "overlay.json") }
func keyPath() string   { return filepath.Join(Dir, "private.key") }

var nodeIDRe = regexp.MustCompile(`^[A-Za-z0-9-]{0,64}$`)

// normalize checks the settings and puts the peers in a fixed order. Every
// value ends up in a command or in wg's configuration, so each is parsed
// here rather than passed on as text.
func (c *Config) normalize() error {
	if c.ListenPort < 1 || c.ListenPort > 65535 {
		return fmt.Errorf("the overlay port must be between 1 and 65535")
	}
	if c.ListenPort == VXLANPort {
		// The kernel's VXLAN socket of a private network's link holds it.
		return fmt.Errorf("the overlay port %d is the UDP port private networks use between nodes; choose another", c.ListenPort)
	}
	rng, err := models.ParseOverlayRange(c.Range)
	if err != nil {
		return err
	}
	c.Range = rng.String()
	addr, err := netip.ParseAddr(c.Address)
	if err != nil || !rng.Contains(addr) {
		return fmt.Errorf("the overlay address %q is not inside %s", c.Address, rng)
	}
	c.Address = addr.String()
	if c.Keepalive == 0 {
		c.Keepalive = models.OverlayKeepalive
	}
	if c.Keepalive < 1 || c.Keepalive > 600 {
		return fmt.Errorf("the keepalive must be between 1 and 600 seconds")
	}
	seen := map[string]bool{c.Address: true}
	for i := range c.Peers {
		p := &c.Peers[i]
		if !nodeIDRe.MatchString(p.NodeID) {
			return fmt.Errorf("a peer has an unusable node id")
		}
		if !models.ValidWGKey(p.PublicKey) {
			return fmt.Errorf("peer %s has no usable public key", p.NodeID)
		}
		ep, err := netip.ParseAddrPort(p.Endpoint)
		if err != nil || !ep.Addr().Is4() || ep.Port() == 0 || !ep.Addr().IsGlobalUnicast() {
			return fmt.Errorf("peer %s: the endpoint %q is not an IPv4 address and port", p.NodeID, p.Endpoint)
		}
		if rng.Contains(ep.Addr()) {
			// Its route would point into the tunnel that should carry it.
			return fmt.Errorf("peer %s: the endpoint %s is inside the overlay range %s", p.NodeID, ep.Addr(), rng)
		}
		p.Endpoint = ep.String()
		pa, err := netip.ParseAddr(p.Address)
		if err != nil || !rng.Contains(pa) {
			return fmt.Errorf("peer %s: the overlay address %q is not inside %s", p.NodeID, p.Address, rng)
		}
		p.Address = pa.String()
		if seen[p.Address] || seen[p.PublicKey] {
			return fmt.Errorf("peer %s repeats an overlay address or a key", p.NodeID)
		}
		seen[p.Address], seen[p.PublicKey] = true, true
	}
	sort.Slice(c.Peers, func(i, j int) bool { return c.Peers[i].PublicKey < c.Peers[j].PublicKey })
	return nil
}

// render is the configuration wg reads from standard input. A peer is
// allowed its own /32 and nothing else.
func render(c Config, privateKey string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Interface]\nPrivateKey = %s\nListenPort = %d\n", privateKey, c.ListenPort)
	for _, p := range c.Peers {
		fmt.Fprintf(&b, "\n[Peer]\nPublicKey = %s\nEndpoint = %s\nAllowedIPs = %s/32\nPersistentKeepalive = %d\n",
			p.PublicKey, p.Endpoint, p.Address, c.Keepalive)
	}
	return b.String()
}

// run runs one command and puts its output in the error. secret, when set,
// is cut out of that output.
func run(ctx context.Context, stdin, secret string, args ...string) (string, error) {
	out, err := Run(ctx, stdin, args[0], args[1:]...)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return out, fmt.Errorf("%s is not installed on this node", args[0])
		}
		msg := strings.TrimSpace(out)
		if secret != "" {
			msg = strings.ReplaceAll(msg, secret, "(key)")
		}
		return out, fmt.Errorf("%s: %v (%s)", strings.Join(args, " "), err, msg)
	}
	return out, nil
}

func ipt(ctx context.Context, table string, args ...string) (string, error) {
	return run(ctx, "", "", append([]string{"iptables", "-w", "5", "-t", table}, args...)...)
}

// generateKey makes a WireGuard key pair (X25519), base64 as wg prints it.
func generateKey() (private, public string, err error) {
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(k.Bytes()), base64.StdEncoding.EncodeToString(k.PublicKey().Bytes()), nil
}

// publicOf derives the public key of a private key.
func publicOf(private string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(private))
	if err != nil {
		return "", fmt.Errorf("not a WireGuard key")
	}
	k, err := ecdh.X25519().NewPrivateKey(raw)
	if err != nil {
		return "", fmt.Errorf("not a WireGuard key")
	}
	return base64.StdEncoding.EncodeToString(k.PublicKey().Bytes()), nil
}

// loadKey reads this node's key pair.
func loadKey() (private, public string, err error) {
	b, err := os.ReadFile(keyPath())
	if err != nil {
		return "", "", err
	}
	private = strings.TrimSpace(string(b))
	public, err = publicOf(private)
	return private, public, err
}

// ensureKey returns this node's key pair, making one when there is none (or
// none that can be read).
func ensureKey() (private, public string, err error) {
	if private, public, err = loadKey(); err == nil {
		return private, public, nil
	}
	if private, public, err = generateKey(); err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(Dir, 0o700); err != nil {
		return "", "", err
	}
	if err := writeFile(keyPath(), []byte(private+"\n")); err != nil {
		return "", "", err
	}
	return private, public, nil
}

// writeFile replaces path, mode 0600, never leaving it half written.
func writeFile(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func load() (state, bool) {
	var st state
	b, err := os.ReadFile(statePath())
	if err != nil || json.Unmarshal(b, &st) != nil || st.Address == "" {
		return state{}, false
	}
	return st, true
}

func save(st state) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(Dir, 0o700); err != nil {
		return err
	}
	return writeFile(statePath(), b)
}

// Conflict names an address or route of this node, outside the overlay
// interface, that overlaps the overlay range; "" when there is none. addrs is
// the output of `ip -4 -o addr show`, routes that of `ip -4 route show`.
func Conflict(rng netip.Prefix, addrs, routes string) string {
	for _, line := range strings.Split(addrs, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[1] == Interface {
			continue
		}
		for i := 2; i+1 < len(f); i++ {
			if f[i] != "inet" {
				continue
			}
			if p, err := netip.ParsePrefix(f[i+1]); err == nil && rng.Contains(p.Addr()) {
				return fmt.Sprintf("this node's address %s on %s is inside the overlay range %s", p.Addr(), f[1], rng)
			}
		}
	}
	for _, line := range strings.Split(routes, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		dst := f[0]
		switch dst {
		case "unreachable", "blackhole", "prohibit", "throw", "local", "broadcast":
			if len(f) < 2 {
				continue
			}
			dst = f[1]
		}
		if dst == "default" || fieldAfter(f, "dev") == Interface {
			continue
		}
		if !strings.Contains(dst, "/") {
			dst += "/32"
		}
		if p, err := netip.ParsePrefix(dst); err == nil && p.Bits() > 0 && p.Overlaps(rng) {
			return fmt.Sprintf("this node's route %s overlaps the overlay range %s", strings.Join(f[:min(len(f), 5)], " "), rng)
		}
	}
	return ""
}

func fieldAfter(f []string, name string) string {
	for i := 0; i+1 < len(f); i++ {
		if f[i] == name {
			return f[i+1]
		}
	}
	return ""
}

// Apply builds the overlay on this node as c says, or brings it in line with
// c, and returns this node's public key. A first enable that fails leaves
// nothing behind; a change that fails goes back to the settings that worked.
func Apply(ctx context.Context, c Config) (string, error) {
	if err := c.normalize(); err != nil {
		return "", err
	}
	mu.Lock()
	defer mu.Unlock()

	// The range must be free on this node before anything is created.
	// ponytail: the main routing table only. A node that routes the range
	// from a policy-routing table is not seen; read `ip route show table all`
	// if such a node turns up.
	rng, _ := netip.ParsePrefix(c.Range)
	addrs, err := run(ctx, "", "", "ip", "-4", "-o", "addr", "show")
	if err != nil {
		return "", err
	}
	routes, err := run(ctx, "", "", "ip", "-4", "route", "show")
	if err != nil {
		return "", err
	}
	if why := Conflict(rng, addrs, routes); why != "" {
		return "", errors.New(why)
	}

	prev, had := load()
	private, public, err := ensureKey()
	if err != nil {
		return "", fmt.Errorf("could not keep a key under %s: %w", Dir, err)
	}
	for _, p := range c.Peers {
		if p.PublicKey == public {
			return "", fmt.Errorf("peer %s has this node's own key", p.NodeID)
		}
	}
	st := state{Config: c, PublicKey: public}
	if _, err := ensure(ctx, st, private); err != nil {
		// Undone even when the panel gave up waiting: a cancelled context
		// would leave half a change behind.
		undo := context.WithoutCancel(ctx)
		if had && prev.PublicKey == public {
			_, _ = ensure(undo, prev, private)
		} else {
			_ = remove(undo)
		}
		return "", err
	}
	if err := save(st); err != nil {
		return "", fmt.Errorf("could not save the overlay settings: %w", err)
	}
	return public, nil
}

// Restore puts the overlay back from the saved settings: at start-up, after a
// reboot, and on every drift check. It needs nothing from the panel. repaired
// names what was missing; enabled is false when the overlay is off here.
func Restore(ctx context.Context) (repaired []string, enabled bool, err error) {
	mu.Lock()
	defer mu.Unlock()
	st, ok := load()
	if !ok {
		return nil, false, nil
	}
	private, public, err := loadKey()
	if err != nil || public != st.PublicKey {
		return nil, true, fmt.Errorf("the overlay's key under %s is missing or is not the one its settings were made for; the panel's next check gives this node a new one", Dir)
	}
	repaired, err = ensure(ctx, st, private)
	return repaired, true, err
}

// Remove takes the overlay off this node: the interface (its address and
// routes go with it), its firewall chains, the key and the saved settings.
func Remove(ctx context.Context) error {
	mu.Lock()
	defer mu.Unlock()
	return remove(ctx)
}

func remove(ctx context.Context) error {
	// Run to the end once started (each command is still bounded): a caller
	// giving up half way would otherwise drop the key and settings while the
	// interface stays.
	ctx = context.WithoutCancel(ctx)
	// First the links of private networks, while the guards are still there.
	removeVPCLinks(ctx)
	if linkExists(ctx) {
		if _, err := run(ctx, "", "", "ip", "link", "del", Interface); err != nil {
			return err
		}
	}
	for _, c := range [][3]string{{"filter", "INPUT", InputChain}, {"mangle", "FORWARD", ForwardChain}, {"mangle", "PREROUTING", PreChain}, {"mangle", "OUTPUT", OutChain}, {"mangle", "INPUT", LocalChain}} {
		// Errors are a jump or a chain that is already gone.
		_, _ = ipt(ctx, c[0], "-D", c[1], "-j", c[2])
		_, _ = ipt(ctx, c[0], "-F", c[2])
		_, _ = ipt(ctx, c[0], "-X", c[2])
	}
	return os.RemoveAll(Dir)
}

func linkExists(ctx context.Context) bool {
	_, err := Run(ctx, "", "ip", "-o", "link", "show", "dev", Interface)
	return err == nil
}

// ensure makes the host match st and says what it had to put back. Every
// step leaves a part that is already right alone.
func ensure(ctx context.Context, st state, private string) (repaired []string, err error) {
	// The firewall first: a route to a peer never exists without the forward
	// guard, and the VXLAN guard holds even when the interface cannot be made
	// (a reboot into a kernel without wireguard), while VPC links are rebuilt.
	repaired, err = ensureFirewall(ctx, st.Config)
	if err != nil {
		return repaired, err
	}
	if !linkExists(ctx) {
		if _, err := run(ctx, "", "", "ip", "link", "add", Interface, "type", "wireguard"); err != nil {
			return nil, fmt.Errorf("could not create the WireGuard interface (is the wireguard kernel module available?): %w", err)
		}
		repaired = append(repaired, "interface")
	}
	// syncconf changes only what differs, so sessions that are up stay up.
	if _, err := run(ctx, render(st.Config, private), private, "wg", "syncconf", Interface, "/dev/stdin"); err != nil {
		return repaired, err
	}
	if MTU > 0 {
		if _, err := run(ctx, "", "", "ip", "link", "set", Interface, "mtu", strconv.Itoa(MTU)); err != nil {
			return repaired, err
		}
	}

	want := st.Address + "/32"
	out, _ := run(ctx, "", "", "ip", "-4", "-o", "addr", "show", "dev", Interface)
	if have := inetFields(out); len(have) != 1 || have[0] != want {
		if len(have) > 0 {
			if _, err := run(ctx, "", "", "ip", "-4", "addr", "flush", "dev", Interface); err != nil {
				return repaired, err
			}
		}
		if _, err := run(ctx, "", "", "ip", "addr", "add", want, "dev", Interface); err != nil {
			return repaired, err
		}
		repaired = append(repaired, "address")
	}
	if _, err := run(ctx, "", "", "ip", "link", "set", Interface, "up"); err != nil {
		return repaired, err
	}

	// One /32 per peer. "add", never "replace": a route that already exists
	// elsewhere for the address is an error, not something to take over.
	out, err = run(ctx, "", "", "ip", "-4", "route", "show", "dev", Interface)
	if err != nil {
		return repaired, err
	}
	have := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) > 0 {
			have[strings.TrimSuffix(f[0], "/32")] = true
		}
	}
	for _, p := range st.Peers {
		if have[p.Address] {
			delete(have, p.Address)
			continue
		}
		if _, err := run(ctx, "", "", "ip", "route", "add", p.Address+"/32", "dev", Interface); err != nil {
			return repaired, err
		}
		repaired = append(repaired, "route to "+p.Address)
	}
	for stale := range have {
		if _, err := run(ctx, "", "", "ip", "route", "del", stale, "dev", Interface); err != nil {
			return repaired, err
		}
	}
	return repaired, nil
}

// inetFields lists the IPv4 addresses (with prefix) in `ip -o addr` output.
func inetFields(out string) []string {
	var addrs []string
	f := strings.Fields(out)
	for i := 0; i+1 < len(f); i++ {
		if f[i] == "inet" {
			addrs = append(addrs, f[i+1])
		}
	}
	return addrs
}

func inputRules(c Config) [][]string {
	var rules [][]string
	seen := map[string]bool{}
	for _, p := range c.Peers {
		ep, err := netip.ParseAddrPort(p.Endpoint)
		if err != nil || seen[ep.Addr().String()] {
			continue
		}
		seen[ep.Addr().String()] = true
		rules = append(rules, []string{"-s", ep.Addr().String() + "/32", "-p", "udp", "--dport", strconv.Itoa(c.ListenPort),
			"-m", "comment", "--comment", ruleComment, "-j", "ACCEPT"})
	}
	// VPC links' VXLAN from the other nodes, through the overlay only. A node
	// whose INPUT drops would otherwise drop it after the VXLAN guard let it in.
	return append(rules, []string{"-i", Interface, "-p", "udp", "--dport", strconv.Itoa(VXLANPort),
		"-m", "comment", "--comment", ruleComment, "-j", "ACCEPT"})
}

func forwardRules() [][]string {
	return [][]string{
		{"-o", Interface, "-m", "comment", "--comment", ruleComment, "-j", "DROP"},
		{"-i", Interface, "-m", "comment", "--comment", ruleComment, "-j", "DROP"},
	}
}

// preRules take only VXLAN and ICMP from the overlay: another node has no
// other business here. They match nothing but mvw0. With br_netfilter on,
// PREROUTING also sees every bridged frame, and an ISP's CGNAT subscribers can
// hold addresses in the overlay range, so the range itself is guarded on
// INPUT (localRules), which sees only what is delivered to this node.
func preRules() [][]string {
	return [][]string{
		{"-i", Interface, "-p", "udp", "--dport", strconv.Itoa(VXLANPort), "-m", "comment", "--comment", ruleComment, "-j", "RETURN"},
		// The later pieces of a VXLAN packet that was split carry no port.
		{"-i", Interface, "-p", "udp", "-f", "-m", "comment", "--comment", ruleComment, "-j", "RETURN"},
		{"-i", Interface, "-p", "icmp", "-m", "comment", "--comment", ruleComment, "-j", "RETURN"},
		{"-i", Interface, "-m", "comment", "--comment", ruleComment, "-j", "DROP"},
	}
}

// outRules keep what this node sends to the overlay range on the overlay.
func outRules(c Config) [][]string {
	return [][]string{
		{"-o", Interface, "-m", "comment", "--comment", ruleComment, "-j", "RETURN"},
		{"-o", "lo", "-m", "comment", "--comment", ruleComment, "-j", "RETURN"},
		{"-d", c.Range, "-m", "comment", "--comment", ruleComment, "-j", "DROP"},
	}
}

// localRules drop VXLAN for this node that did not come through the overlay,
// and let the overlay range reach the node only through the overlay (or from
// itself on lo): a guest cannot reach this node's own overlay address or pose
// as another node. Forwarded and bridged traffic never passes INPUT.
func localRules(c Config) [][]string {
	return [][]string{
		{"-i", Interface, "-m", "comment", "--comment", ruleComment, "-j", "RETURN"},
		{"-p", "udp", "--dport", strconv.Itoa(VXLANPort), "-m", "comment", "--comment", ruleComment, "-j", "DROP"},
		{"-i", "lo", "-m", "comment", "--comment", ruleComment, "-j", "RETURN"},
		{"-d", c.Range, "-m", "comment", "--comment", ruleComment, "-j", "DROP"},
		{"-s", c.Range, "-m", "comment", "--comment", ruleComment, "-j", "DROP"},
	}
}

// ensureFirewall keeps the forward, inbound and outbound guards in place
// always, each the first thing its mangle chain does, and the accepts for the
// WireGuard port and the overlay's VXLAN when the node's INPUT path can drop a
// packet. A node whose INPUT accepts everything gets no rule there.
func ensureFirewall(ctx context.Context, c Config) (repaired []string, err error) {
	listing, err := ipt(ctx, "mangle", "-S")
	if err != nil {
		return nil, err
	}
	mangle := parseTable(listing)
	first := len(mangle.rules["FORWARD"]) > 0 && mangle.rules["FORWARD"][0] == jumpLine("FORWARD", ForwardChain)
	if changed, err := ensureChain(ctx, "mangle", mangle, "FORWARD", ForwardChain, forwardRules(), first); err != nil {
		return nil, err
	} else if changed {
		repaired = append(repaired, "forward guard")
	}
	first = len(mangle.rules["PREROUTING"]) > 0 && mangle.rules["PREROUTING"][0] == jumpLine("PREROUTING", PreChain)
	if changed, err := ensureChain(ctx, "mangle", mangle, "PREROUTING", PreChain, preRules(), first); err != nil {
		return repaired, err
	} else if changed {
		repaired = append(repaired, "inbound guard")
	}
	first = len(mangle.rules["OUTPUT"]) > 0 && mangle.rules["OUTPUT"][0] == jumpLine("OUTPUT", OutChain)
	if changed, err := ensureChain(ctx, "mangle", mangle, "OUTPUT", OutChain, outRules(c), first); err != nil {
		return repaired, err
	} else if changed {
		repaired = append(repaired, "outbound guard")
	}
	first = len(mangle.rules["INPUT"]) > 0 && mangle.rules["INPUT"][0] == jumpLine("INPUT", LocalChain)
	if changed, err := ensureChain(ctx, "mangle", mangle, "INPUT", LocalChain, localRules(c), first); err != nil {
		return repaired, err
	} else if changed {
		repaired = append(repaired, "VXLAN guard")
	}

	if listing, err = ipt(ctx, "filter", "-S"); err != nil {
		return repaired, err
	}
	filter := parseTable(listing)
	if !filter.canDrop("INPUT", map[string]bool{}) {
		return repaired, nil
	}
	if changed, err := ensureChain(ctx, "filter", filter, "INPUT", InputChain, inputRules(c), filter.reached("INPUT", InputChain)); err != nil {
		return repaired, err
	} else if changed {
		repaired = append(repaired, "accept for the WireGuard port")
	}
	return repaired, nil
}

// table is one iptables table as `iptables -S` lists it.
type table struct {
	policy map[string]string   // built-in chain -> policy
	rules  map[string][]string // chain -> its -A lines
	exists map[string]bool
}

func parseTable(listing string) table {
	t := table{policy: map[string]string{}, rules: map[string][]string{}, exists: map[string]bool{}}
	for _, line := range strings.Split(listing, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "-P":
			t.exists[f[1]] = true
			if len(f) > 2 {
				t.policy[f[1]] = f[2]
			}
		case "-N":
			t.exists[f[1]] = true
		case "-A":
			t.rules[f[1]] = append(t.rules[f[1]], strings.TrimSpace(line))
		}
	}
	return t
}

func jumpLine(parent, chain string) string { return "-A " + parent + " -j " + chain }

// ruleDrops reports whether a rule can drop a packet: its target is DROP,
// REJECT or anything else not known to let packets on, or a chain that can.
func (t table) ruleDrops(line string, visited map[string]bool) bool {
	f := strings.Fields(line)
	target := fieldAfter(f, "-j")
	if target == "" {
		target = fieldAfter(f, "-g")
	}
	switch target {
	case "", "ACCEPT", "RETURN", "LOG", "NFLOG", InputChain:
		return false
	}
	return !t.exists[target] || t.canDrop(target, visited)
}

// canDrop reports whether a packet entering chain can be dropped: a policy
// other than ACCEPT, or a rule here or in a chain it jumps to that can.
func (t table) canDrop(chain string, visited map[string]bool) bool {
	if visited[chain] {
		return false
	}
	visited[chain] = true
	if p, ok := t.policy[chain]; ok && p != "ACCEPT" {
		return true
	}
	for _, line := range t.rules[chain] {
		if t.ruleDrops(line, visited) {
			return true
		}
	}
	return false
}

// reached reports whether parent jumps to chain before any rule that can
// drop a packet.
func (t table) reached(parent, chain string) bool {
	for _, line := range t.rules[parent] {
		if line == jumpLine(parent, chain) {
			return true
		}
		if t.ruleDrops(line, map[string]bool{}) {
			return false
		}
	}
	return false
}

// ruleKey reduces a rule, as built or as `iptables -S` prints it, to what it
// matches and does, so the two spellings compare equal.
func ruleKey(f []string) string {
	var parts []string
	for i := 0; i+1 < len(f); i++ {
		switch f[i] {
		case "-s", "-d", "-i", "-o", "-p", "--dport", "-j":
			parts = append(parts, f[i]+"="+f[i+1])
		case "-f":
			parts = append(parts, "-f")
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

// ensureChain makes chain hold exactly rules, and puts its jump at the top
// of parent unless placed says the jump is already where it must be. It
// reports whether anything changed.
func ensureChain(ctx context.Context, name string, t table, parent, chain string, rules [][]string, placed bool) (bool, error) {
	changed := false
	if !t.exists[chain] {
		if _, err := ipt(ctx, name, "-N", chain); err != nil {
			return false, err
		}
		changed = true
	}
	want := make([]string, len(rules))
	for i, r := range rules {
		want[i] = ruleKey(r)
	}
	have := make([]string, len(t.rules[chain]))
	for i, line := range t.rules[chain] {
		have[i] = ruleKey(strings.Fields(line))
	}
	if strings.Join(have, "\n") != strings.Join(want, "\n") {
		if _, err := ipt(ctx, name, "-F", chain); err != nil {
			return changed, err
		}
		for _, r := range rules {
			if _, err := ipt(ctx, name, append([]string{"-A", chain}, r...)...); err != nil {
				return changed, err
			}
		}
		changed = true
	}
	if placed {
		return changed, nil
	}
	// The new jump goes in before the misplaced one is taken out, so the
	// chain is never without one.
	if _, err := ipt(ctx, name, "-I", parent, "1", "-j", chain); err != nil {
		return changed, err
	}
	for i, line := range t.rules[parent] {
		if line == jumpLine(parent, chain) {
			// Rule 1 is the new jump; the old one moved down by one.
			_, _ = ipt(ctx, name, "-D", parent, strconv.Itoa(i+2))
			break
		}
	}
	return true, nil
}

// PeerStatus is a peer with what the interface says of it.
type PeerStatus struct {
	Peer
	LatestHandshake int64 // unix seconds; 0 is never
	// HandshakeAge is seconds since that handshake by this node's clock; -1
	// is never.
	HandshakeAge int64
	RxBytes      int64
	TxBytes      int64
}

// Status is the overlay on this node.
type Status struct {
	Enabled bool
	Config
	PublicKey string
	// Up is false when the interface is missing or down.
	Up      bool
	Peers   []PeerStatus
	Problem string
}

// GetStatus reads the saved settings and the interface. It changes nothing
// and never reads the private key.
func GetStatus(ctx context.Context) Status {
	st, ok := load()
	if !ok {
		return Status{}
	}
	s := Status{Enabled: true, Config: st.Config, PublicKey: st.PublicKey}
	if out, err := Run(ctx, "", "ip", "-o", "link", "show", "dev", Interface); err == nil {
		s.Up = linkUp(out)
	}
	hs, err := run(ctx, "", "", "wg", "show", Interface, "latest-handshakes")
	if err != nil {
		s.Problem = err.Error()
	}
	tr, _ := run(ctx, "", "", "wg", "show", Interface, "transfer")
	seen, moved := parseCounters(hs), parseCounters(tr)
	now := time.Now().Unix()
	for _, p := range st.Peers {
		ps := PeerStatus{Peer: p, HandshakeAge: -1}
		if v := seen[p.PublicKey]; len(v) > 0 && v[0] > 0 {
			ps.LatestHandshake = v[0]
			ps.HandshakeAge = max(now-v[0], 0)
		}
		if v := moved[p.PublicKey]; len(v) > 1 {
			ps.RxBytes, ps.TxBytes = v[0], v[1]
		}
		s.Peers = append(s.Peers, ps)
	}
	if !s.Up && s.Problem == "" {
		s.Problem = "the interface " + Interface + " is missing or down"
	}
	return s
}

// linkUp reads the UP flag from `ip -o link show`.
func linkUp(out string) bool {
	open, end := strings.Index(out, "<"), strings.Index(out, ">")
	if open < 0 || end < open {
		return false
	}
	for _, flag := range strings.Split(out[open+1:end], ",") {
		if flag == "UP" {
			return true
		}
	}
	return false
}

// parseCounters reads wg's "key<TAB>number..." lines.
func parseCounters(out string) map[string][]int64 {
	m := map[string][]int64{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		for _, v := range f[1:] {
			n, _ := strconv.ParseInt(v, 10, 64)
			m[f[0]] = append(m[f[0]], n)
		}
	}
	return m
}
