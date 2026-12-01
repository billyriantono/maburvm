package overlay

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fakeHost answers ip, wg and iptables the way a node would, and records
// every command with what it was given on standard input.
type fakeHost struct {
	link   bool
	addrs  []string            // on mvw0, with prefix
	routes map[string]bool     // on mvw0
	chains map[string][]string // "table/chain" -> rules as iptables -S prints them
	policy string              // filter INPUT policy
	noWG   bool
	cmds   []string
	stdin  []string
}

func newHost(t *testing.T) *fakeHost {
	h := &fakeHost{routes: map[string]bool{}, chains: emptyTables(), policy: "DROP"}
	Dir = filepath.Join(t.TempDir(), "overlay")
	prev := Run
	Run = h.run
	t.Cleanup(func() { Run = prev })
	return h
}

func emptyTables() map[string][]string {
	return map[string][]string{"filter/INPUT": nil, "filter/FORWARD": nil, "mangle/FORWARD": nil, "mangle/PREROUTING": nil, "mangle/OUTPUT": nil, "mangle/INPUT": nil}
}

func builtin(chain string) bool {
	return chain == "INPUT" || chain == "FORWARD" || chain == "PREROUTING" || chain == "OUTPUT"
}

func (h *fakeHost) run(_ context.Context, stdin, name string, args ...string) (string, error) {
	cmd := name + " " + strings.Join(args, " ")
	h.cmds = append(h.cmds, cmd)
	h.stdin = append(h.stdin, stdin)
	fail := errors.New("exit status 1")
	switch {
	case cmd == "ip -4 -o addr show":
		return "2: eth0    inet 192.0.2.10/24 brd 192.0.2.255 scope global eth0\n", nil
	case cmd == "ip -4 route show":
		return "default via 192.0.2.1 dev eth0\n192.0.2.0/24 dev eth0 proto kernel scope link src 192.0.2.10\n", nil
	case cmd == "ip -o link show dev mvw0":
		if !h.link {
			return "Device \"mvw0\" does not exist.", fail
		}
		return "7: mvw0: <POINTOPOINT,NOARP,UP,LOWER_UP> mtu 1420 qdisc noqueue state UNKNOWN\n", nil
	case cmd == "ip link add mvw0 type wireguard":
		h.link = true
	case cmd == "ip link del mvw0":
		h.link, h.addrs, h.routes = false, nil, map[string]bool{}
	case name == "wg" && h.noWG:
		return "", &exec.Error{Name: "wg", Err: exec.ErrNotFound}
	case cmd == "wg show mvw0 latest-handshakes":
		return peerKey + "\t1700000000\n", nil
	case cmd == "wg show mvw0 transfer":
		return peerKey + "\t111\t222\n", nil
	case cmd == "ip -4 -o addr show dev mvw0":
		out := ""
		for _, a := range h.addrs {
			out += "7: mvw0    inet " + a + " scope global mvw0\n"
		}
		return out, nil
	case cmd == "ip -4 addr flush dev mvw0":
		h.addrs = nil
	case strings.HasPrefix(cmd, "ip addr add "):
		h.addrs = append(h.addrs, args[2])
	case cmd == "ip -4 route show dev mvw0":
		out := ""
		for r := range h.routes {
			out += r + " scope link\n"
		}
		return out, nil
	case strings.HasPrefix(cmd, "ip route add "):
		h.routes[strings.TrimSuffix(args[2], "/32")] = true
	case strings.HasPrefix(cmd, "ip route del "):
		delete(h.routes, args[2])
	case name == "iptables":
		return h.iptables(args[3], args[4:])
	}
	return "", nil
}

func (h *fakeHost) iptables(table string, a []string) (string, error) {
	fail := errors.New("exit status 1")
	key := func(chain string) string { return table + "/" + chain }
	switch a[0] {
	case "-S":
		out := "-P FORWARD ACCEPT\n-P OUTPUT ACCEPT\n"
		if table == "filter" {
			out = "-P INPUT " + h.policy + "\n" + out
		}
		for k := range h.chains {
			if c, ok := strings.CutPrefix(k, table+"/"); ok && !builtin(c) {
				out += "-N " + c + "\n"
			}
		}
		for k, rules := range h.chains {
			if c, ok := strings.CutPrefix(k, table+"/"); ok {
				for _, r := range rules {
					out += "-A " + c + " " + r + "\n"
				}
			}
		}
		return out, nil
	case "-N":
		h.chains[key(a[1])] = nil
	case "-F":
		if _, ok := h.chains[key(a[1])]; !ok {
			return "No chain/target/match by that name.", fail
		}
		h.chains[key(a[1])] = nil
	case "-X":
		delete(h.chains, key(a[1]))
	case "-A":
		h.chains[key(a[1])] = append(h.chains[key(a[1])], strings.Join(a[2:], " "))
	case "-I":
		h.chains[key(a[1])] = append([]string{strings.Join(a[3:], " ")}, h.chains[key(a[1])]...)
	case "-D":
		rules := h.chains[key(a[1])]
		at := -1
		if n, err := strconv.Atoi(a[2]); err == nil { // by rule number
			at = n - 1
		} else {
			for i, r := range rules {
				if r == strings.Join(a[2:], " ") {
					at = i
					break
				}
			}
		}
		if at < 0 || at >= len(rules) {
			return "Bad rule (does a matching rule exist in that chain?).", fail
		}
		h.chains[key(a[1])] = append(append([]string(nil), rules[:at]...), rules[at+1:]...)
	}
	return "", nil
}

// ran reports whether a command starting with prefix was run.
func (h *fakeHost) ran(prefix string) bool {
	for _, c := range h.cmds {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

var peerKey = base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

func testConfig() Config {
	return Config{ListenPort: 51820, Address: "100.96.0.1", Range: "100.96.0.0/24",
		Peers: []Peer{{NodeID: "node-b", PublicKey: peerKey, Endpoint: "198.51.100.20:51820", Address: "100.96.0.2"}}}
}

// WireGuard's key pair is X25519; the vector is RFC 7748's.
func TestPublicKeyIsX25519(t *testing.T) {
	priv, _ := hex.DecodeString("77076d0a7318a57d3c16c17251b26645df4c2f87ebc0992ab177fba51db92c2a")
	pub, _ := hex.DecodeString("8520f0098930a754748b7ddcb43ef75a0dbf3a0d26381af4eba4a98eaa9b4e6a")
	got, err := publicOf(base64.StdEncoding.EncodeToString(priv))
	if err != nil || got != base64.StdEncoding.EncodeToString(pub) {
		t.Fatalf("publicOf = %q, %v", got, err)
	}
}

func TestApplyBuildsInterfacePeersRoutesAndRules(t *testing.T) {
	h := newHost(t)
	pub, err := Apply(context.Background(), testConfig())
	if err != nil {
		t.Fatal(err)
	}
	keyFile, err := os.ReadFile(keyPath())
	if err != nil {
		t.Fatal(err)
	}
	private := strings.TrimSpace(string(keyFile))
	if want, _ := publicOf(private); pub != want || pub == "" {
		t.Fatalf("returned public key %q is not that of the saved key", pub)
	}
	if fi, _ := os.Stat(keyPath()); fi.Mode().Perm() != 0o600 {
		t.Errorf("key file mode = %v, want 0600", fi.Mode().Perm())
	}

	// The key reaches wg on standard input only.
	conf := ""
	for i, c := range h.cmds {
		if strings.Contains(c, private) {
			t.Fatalf("the private key is on a command line: %s", strings.ReplaceAll(c, private, "(key)"))
		}
		if c == "wg syncconf mvw0 /dev/stdin" {
			conf = h.stdin[i]
		} else if h.stdin[i] != "" {
			t.Errorf("%s was given standard input", c)
		}
	}
	for _, want := range []string{"PrivateKey = " + private, "ListenPort = 51820", "PublicKey = " + peerKey,
		"Endpoint = 198.51.100.20:51820", "AllowedIPs = 100.96.0.2/32", "PersistentKeepalive = 25"} {
		if !strings.Contains(conf, want) {
			t.Errorf("wg configuration lacks %q", want)
		}
	}
	if strings.Contains(conf, "0.0.0.0/0") || strings.Count(conf, "AllowedIPs") != 1 {
		t.Errorf("a peer may only be allowed its own /32:\n%s", strings.ReplaceAll(conf, private, "(key)"))
	}
	if b, _ := os.ReadFile(statePath()); strings.Contains(string(b), private) {
		t.Error("the saved settings hold the private key")
	}

	if !h.link || len(h.addrs) != 1 || h.addrs[0] != "100.96.0.1/32" {
		t.Errorf("interface %v with addresses %v, want mvw0 with 100.96.0.1/32", h.link, h.addrs)
	}
	if !h.ran("ip link set mvw0 up") {
		t.Error("the interface was not brought up")
	}
	if len(h.routes) != 1 || !h.routes["100.96.0.2"] {
		t.Errorf("routes = %v, want only the peer's /32", h.routes)
	}
	for _, c := range h.cmds {
		if strings.Contains(c, "default") || strings.Contains(c, "route replace") {
			t.Errorf("must never touch a default or existing route: %s", c)
		}
	}

	// The forward guard is in place before any route to a peer exists.
	guard, route := -1, -1
	for i, c := range h.cmds {
		if strings.HasPrefix(c, "iptables -w 5 -t mangle -I FORWARD 1 -j "+ForwardChain) {
			guard = i
		}
		if strings.HasPrefix(c, "ip route add") && route < 0 {
			route = i
		}
	}
	if guard < 0 || route < guard {
		t.Errorf("forward guard at command %d, first route at %d", guard, route)
	}

	// INPUT drops here, so the port is accepted from the peer's endpoint only,
	// and VPC links' VXLAN from the overlay only.
	if got := strings.Join(h.chains["filter/"+InputChain], "; "); got != "-s 198.51.100.20/32 -p udp --dport 51820 -m comment --comment maburvm-overlay -j ACCEPT; "+
		"-i mvw0 -p udp --dport 4789 -m comment --comment maburvm-overlay -j ACCEPT" {
		t.Errorf("%s = %q", InputChain, got)
	}
	if got := h.chains["filter/INPUT"]; len(got) != 1 || got[0] != "-j "+InputChain {
		t.Errorf("INPUT = %q", got)
	}
	// Routed traffic is kept off the overlay in mangle, ahead of every accept
	// the filter table's FORWARD holds, which is left alone.
	if got := strings.Join(h.chains["mangle/"+ForwardChain], "; "); got != "-o mvw0 -m comment --comment maburvm-overlay -j DROP; -i mvw0 -m comment --comment maburvm-overlay -j DROP" {
		t.Errorf("%s = %q", ForwardChain, got)
	}
	if got := h.chains["mangle/FORWARD"]; len(got) != 1 || got[0] != "-j "+ForwardChain {
		t.Errorf("mangle FORWARD = %q", got)
	}
	// From the overlay only VXLAN (whole or in pieces) and ICMP are taken.
	// Nothing here may name the range: PREROUTING also sees bridged frames,
	// and a CGNAT subscriber of a bridged VM can hold an address in it.
	if got := strings.Join(h.chains["mangle/"+PreChain], "; "); got != "-i mvw0 -p udp --dport 4789 -m comment --comment maburvm-overlay -j RETURN; "+
		"-i mvw0 -p udp -f -m comment --comment maburvm-overlay -j RETURN; "+
		"-i mvw0 -p icmp -m comment --comment maburvm-overlay -j RETURN; "+
		"-i mvw0 -m comment --comment maburvm-overlay -j DROP" {
		t.Errorf("%s = %q", PreChain, got)
	}
	if got := h.chains["mangle/PREROUTING"]; len(got) != 1 || got[0] != "-j "+PreChain {
		t.Errorf("mangle PREROUTING = %q", got)
	}
	// What this node sends to the range leaves on the overlay or not at all.
	if got := strings.Join(h.chains["mangle/"+OutChain], "; "); got != "-o mvw0 -m comment --comment maburvm-overlay -j RETURN; "+
		"-o lo -m comment --comment maburvm-overlay -j RETURN; "+
		"-d 100.96.0.0/24 -m comment --comment maburvm-overlay -j DROP" {
		t.Errorf("%s = %q", OutChain, got)
	}
	if got := h.chains["mangle/OUTPUT"]; len(got) != 1 || got[0] != "-j "+OutChain {
		t.Errorf("mangle OUTPUT = %q", got)
	}
	// VXLAN for this node is taken from the overlay only: the kernel would
	// take it from any interface, the public one included. The range reaches
	// this node only through the overlay (or from itself on lo): a guest
	// cannot reach this node's own overlay address either.
	if got := strings.Join(h.chains["mangle/"+LocalChain], "; "); got != "-i mvw0 -m comment --comment maburvm-overlay -j RETURN; "+
		"-p udp --dport 4789 -m comment --comment maburvm-overlay -j DROP; "+
		"-i lo -m comment --comment maburvm-overlay -j RETURN; "+
		"-d 100.96.0.0/24 -m comment --comment maburvm-overlay -j DROP; "+
		"-s 100.96.0.0/24 -m comment --comment maburvm-overlay -j DROP" {
		t.Errorf("%s = %q", LocalChain, got)
	}
	if got := h.chains["mangle/INPUT"]; len(got) != 1 || got[0] != "-j "+LocalChain {
		t.Errorf("mangle INPUT = %q", got)
	}
	if got := h.chains["filter/FORWARD"]; len(got) != 0 {
		t.Errorf("filter FORWARD was changed: %q", got)
	}
}

// A node whose INPUT accepts everything gets no rule there.
func TestNoInputRuleWhenInputAcceptsEverything(t *testing.T) {
	h := newHost(t)
	h.policy = "ACCEPT"
	h.chains["filter/INPUT"] = []string{"-j LIBVIRT_INP"}
	h.chains["filter/LIBVIRT_INP"] = []string{"-i virbr0 -p udp -m udp --dport 53 -j ACCEPT"}
	if _, err := Apply(context.Background(), testConfig()); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.chains["filter/"+InputChain]; ok || len(h.chains["filter/INPUT"]) != 1 {
		t.Errorf("INPUT was changed on a node that accepts everything: %q", h.chains["filter/INPUT"])
	}
	if len(h.chains["mangle/"+ForwardChain]) != 2 {
		t.Error("the forward guard is installed either way")
	}
}

func TestCanDrop(t *testing.T) {
	for name, tc := range map[string]struct {
		listing string
		want    bool
	}{
		"empty accept":     {"-P INPUT ACCEPT\n", false},
		"policy drop":      {"-P INPUT DROP\n", true},
		"accept only":      {"-P INPUT ACCEPT\n-N L\n-A INPUT -j L\n-A L -p udp -j ACCEPT\n", false},
		"drop in a chain":  {"-P INPUT ACCEPT\n-N ufw\n-A INPUT -j ufw\n-A ufw -p tcp -j ACCEPT\n-A ufw -j DROP\n", true},
		"reject at end":    {"-P INPUT ACCEPT\n-A INPUT -i lo -j ACCEPT\n-A INPUT -j REJECT --reject-with icmp-host-prohibited\n", true},
		"own chain only":   {"-P INPUT ACCEPT\n-N " + InputChain + "\n-A INPUT -j " + InputChain + "\n", false},
		"unknown target":   {"-P INPUT ACCEPT\n-A INPUT -p tcp -j TARPIT\n", true},
		"chains in a loop": {"-P INPUT ACCEPT\n-N a\n-N b\n-A INPUT -j a\n-A a -j b\n-A b -j a\n", false},
	} {
		if got := parseTable(tc.listing).canDrop("INPUT", map[string]bool{}); got != tc.want {
			t.Errorf("%s: canDrop = %v, want %v", name, got, tc.want)
		}
	}
}

// The drift check: nothing is rewritten while the host matches, and a flush
// of the rules, a lost route or a lost interface is put back.
func TestRestoreRepairsOnlyWhatIsMissing(t *testing.T) {
	h := newHost(t)
	ctx := context.Background()
	if _, err := Apply(ctx, testConfig()); err != nil {
		t.Fatal(err)
	}
	h.cmds = nil
	repaired, enabled, err := Restore(ctx)
	if err != nil || !enabled || len(repaired) != 0 {
		t.Fatalf("Restore on a matching host = %v, %v, %v", repaired, enabled, err)
	}
	for _, c := range h.cmds {
		for _, change := range []string{"ip link add", "ip addr", "ip route add", "ip route del", " -A ", " -I ", " -F ", " -N ", " -D "} {
			if strings.HasPrefix(c, change) || (strings.HasPrefix(c, "iptables") && strings.Contains(c, change)) {
				t.Errorf("a matching host was changed: %s", c)
			}
		}
	}

	// iptables -F and a route removed by hand.
	h.chains = emptyTables()
	h.routes = map[string]bool{}
	repaired, _, err = Restore(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(repaired, ", "); got != "forward guard, inbound guard, outbound guard, VXLAN guard, accept for the WireGuard port, route to 100.96.0.2" {
		t.Errorf("repaired = %q", got)
	}
	if len(h.chains["filter/"+InputChain]) != 2 || len(h.chains["mangle/"+ForwardChain]) != 2 || len(h.chains["mangle/"+PreChain]) != 4 || len(h.chains["mangle/"+OutChain]) != 3 || len(h.chains["mangle/"+LocalChain]) != 5 || !h.routes["100.96.0.2"] {
		t.Errorf("not restored: %v %v", h.chains, h.routes)
	}

	// A reboot: the interface, its address and routes are gone.
	h.link, h.addrs, h.routes = false, nil, map[string]bool{}
	repaired, _, err = Restore(ctx)
	if err != nil || !h.link || len(h.addrs) != 1 || !h.routes["100.96.0.2"] {
		t.Fatalf("after a reboot: %v, %v, link %v addrs %v routes %v", repaired, err, h.link, h.addrs, h.routes)
	}
}

// A reboot into a node where the interface cannot be made (no wg, no module):
// the guards still come back, since VPC links are rebuilt from saved state
// next and their VXLAN port must not be open to the internet.
func TestRestorePutsTheGuardsBackWhenTheInterfaceCannotBeMade(t *testing.T) {
	h := newHost(t)
	ctx := context.Background()
	if _, err := Apply(ctx, testConfig()); err != nil {
		t.Fatal(err)
	}
	h.chains, h.link, h.addrs, h.routes = emptyTables(), false, nil, map[string]bool{}
	h.noWG = true
	if _, _, err := Restore(ctx); err == nil {
		t.Fatal("a restore without wg succeeded")
	}
	if len(h.chains["mangle/"+LocalChain]) != 5 || len(h.chains["mangle/"+PreChain]) != 4 || len(h.chains["mangle/"+OutChain]) != 3 {
		t.Errorf("guards not back: %v", h.chains)
	}
	if h.routes["100.96.0.2"] {
		t.Error("a route to a peer came back without the interface")
	}
}

// Another tool putting its rules above the overlay's must not open a way
// round them: the guard goes back to the top of mangle FORWARD, and the
// accept back above anything that can drop. An accept above it is left alone.
func TestRestoreKeepsItsJumpsAheadOfOtherRules(t *testing.T) {
	h := newHost(t)
	ctx := context.Background()
	if _, err := Apply(ctx, testConfig()); err != nil {
		t.Fatal(err)
	}
	h.chains["mangle/FORWARD"] = append([]string{"-i virbr0 -j ACCEPT"}, h.chains["mangle/FORWARD"]...)
	h.chains["filter/INPUT"] = append([]string{"-i lo -j ACCEPT"}, h.chains["filter/INPUT"]...)
	repaired, _, err := Restore(ctx)
	if err != nil || strings.Join(repaired, ", ") != "forward guard" {
		t.Fatalf("repaired = %v, %v", repaired, err)
	}
	if got := h.chains["mangle/FORWARD"]; len(got) != 2 || got[0] != "-j "+ForwardChain || got[1] != "-i virbr0 -j ACCEPT" {
		t.Errorf("mangle FORWARD = %q", got)
	}
	if got := h.chains["filter/INPUT"]; len(got) != 2 || got[0] != "-i lo -j ACCEPT" {
		t.Errorf("an accept above the overlay's jump is harmless, INPUT = %q", got)
	}

	h.chains["filter/INPUT"] = append([]string{"-p udp -j DROP"}, h.chains["filter/INPUT"]...)
	repaired, _, err = Restore(ctx)
	if err != nil || strings.Join(repaired, ", ") != "accept for the WireGuard port" {
		t.Fatalf("repaired = %v, %v", repaired, err)
	}
	if got := h.chains["filter/INPUT"]; len(got) != 3 || got[0] != "-j "+InputChain || got[1] != "-p udp -j DROP" {
		t.Errorf("INPUT = %q", got)
	}
}

// A changed peer list replaces the old peer's route and accept.
func TestApplyReplacesPeers(t *testing.T) {
	h := newHost(t)
	ctx := context.Background()
	first, err := Apply(ctx, testConfig())
	if err != nil {
		t.Fatal(err)
	}
	c := testConfig()
	c.Peers[0].Endpoint, c.Peers[0].Address = "203.0.113.9:51821", "100.96.0.3"
	second, err := Apply(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Error("the node's key changed on a peer update")
	}
	if len(h.routes) != 1 || !h.routes["100.96.0.3"] {
		t.Errorf("routes = %v", h.routes)
	}
	if got := h.chains["filter/"+InputChain]; len(got) != 2 || !strings.Contains(got[0], "-s 203.0.113.9/32") {
		t.Errorf("%s = %q", InputChain, got)
	}
}

func TestApplyRefusesWhatItCannotSafelyBuild(t *testing.T) {
	bad := map[string]func(*Config){
		"range outside the overlay space": func(c *Config) { c.Range, c.Address = "10.0.0.0/24", "10.0.0.1" },
		"address outside the range":       func(c *Config) { c.Address = "100.97.0.1" },
		"port":                            func(c *Config) { c.ListenPort = 0 },
		"peer key":                        func(c *Config) { c.Peers[0].PublicKey = "abc\n[Peer]" },
		"endpoint with a name":            func(c *Config) { c.Peers[0].Endpoint = "node.example:51820" },
		"endpoint anywhere":               func(c *Config) { c.Peers[0].Endpoint = "0.0.0.0:51820" },
		"endpoint broadcast":              func(c *Config) { c.Peers[0].Endpoint = "255.255.255.255:51820" },
		"peer address as a range":         func(c *Config) { c.Peers[0].Address = "0.0.0.0/0" },
		"peer address outside the range":  func(c *Config) { c.Peers[0].Address = "192.0.2.1" },
		"peer with this node's address":   func(c *Config) { c.Peers[0].Address = c.Address },
		"endpoint inside the range":       func(c *Config) { c.Peers[0].Endpoint = "100.96.0.7:51820" },
		"port of the VPC links' VXLAN":    func(c *Config) { c.ListenPort = VXLANPort },
	}
	for name, mutate := range bad {
		h := newHost(t)
		c := testConfig()
		mutate(&c)
		if _, err := Apply(context.Background(), c); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if h.link || len(h.cmds) > 0 {
			t.Errorf("%s: the host was touched", name)
		}
	}
}

func TestConflict(t *testing.T) {
	rng := netip.MustParsePrefix("100.96.0.0/24")
	const addrs = "2: eth0    inet 192.0.2.10/24 scope global eth0\n7: mvw0    inet 100.96.0.1/32 scope global mvw0\n"
	const routes = "default via 192.0.2.1 dev eth0\n192.0.2.0/24 dev eth0 proto kernel scope link\n100.96.0.2 dev mvw0 scope link\n"
	if got := Conflict(rng, addrs, routes); got != "" {
		t.Errorf("the overlay's own address and routes are no conflict: %s", got)
	}
	for name, tc := range map[string][2]string{
		"address in the range":   {addrs + "3: eth1    inet 100.96.0.9/24 scope global eth1\n", routes},
		"route inside the range": {addrs, routes + "100.96.0.128/25 via 192.0.2.1 dev eth0\n"},
		"route around the range": {addrs, routes + "100.64.0.0/10 dev cgn0 scope link\n"},
		"blackhole":              {addrs, routes + "blackhole 100.96.0.0/16\n"},
		"host route":             {addrs, routes + "100.96.0.2 via 192.0.2.1 dev eth0\n"},
	} {
		if Conflict(rng, tc[0], tc[1]) == "" {
			t.Errorf("%s: not seen", name)
		}
	}
}

func TestApplyRefusesAnOverlappingRouteAndLeavesNothing(t *testing.T) {
	h := newHost(t)
	inner := Run
	Run = func(ctx context.Context, stdin, name string, args ...string) (string, error) {
		if name+" "+strings.Join(args, " ") == "ip -4 route show" {
			return "default via 192.0.2.1 dev eth0\n100.64.0.0/10 dev eth9 scope link\n", nil
		}
		return inner(ctx, stdin, name, args...)
	}
	if _, err := Apply(context.Background(), testConfig()); err == nil || !strings.Contains(err.Error(), "overlaps the overlay range") {
		t.Fatalf("err = %v", err)
	}
	if h.link {
		t.Error("the interface was created")
	}
	if _, err := os.Stat(keyPath()); err == nil {
		t.Error("a key was left behind")
	}
}

// A first enable that fails half way (no wg tool) leaves nothing behind.
func TestFailedFirstEnableIsUndone(t *testing.T) {
	h := newHost(t)
	h.noWG = true
	_, err := Apply(context.Background(), testConfig())
	if err == nil || !strings.Contains(err.Error(), "wg is not installed") {
		t.Fatalf("err = %v", err)
	}
	if _, serr := os.Stat(Dir); h.link || serr == nil {
		t.Errorf("left behind: link %v, dir %v", h.link, serr == nil)
	}
}

// The panel giving up half way (its call cancelled) must not stop the undo:
// otherwise the key and settings go while the interface stays.
func TestFailedEnableIsUndoneAfterTheCallerGaveUp(t *testing.T) {
	h := newHost(t)
	ctx, cancel := context.WithCancel(context.Background())
	inner := Run
	Run = func(ctx context.Context, stdin, name string, args ...string) (string, error) {
		if ctx.Err() != nil { // as exec.CommandContext does
			return "", ctx.Err()
		}
		if name == "wg" {
			cancel()
			return "", errors.New("exit status 1")
		}
		return inner(ctx, stdin, name, args...)
	}
	if _, err := Apply(ctx, testConfig()); err == nil {
		t.Fatal("accepted")
	}
	if _, serr := os.Stat(Dir); h.link || serr == nil {
		t.Errorf("left behind: link %v, dir %v", h.link, serr == nil)
	}
}

func TestRemoveTakesEverythingOff(t *testing.T) {
	h := newHost(t)
	ctx := context.Background()
	if _, err := Apply(ctx, testConfig()); err != nil {
		t.Fatal(err)
	}
	if err := Remove(ctx); err != nil {
		t.Fatal(err)
	}
	if h.link || len(h.chains["filter/INPUT"]) != 0 || len(h.chains["mangle/FORWARD"]) != 0 || len(h.chains["mangle/PREROUTING"]) != 0 || len(h.chains["mangle/OUTPUT"]) != 0 || len(h.chains["mangle/INPUT"]) != 0 {
		t.Errorf("left behind: link %v, INPUT %q, FORWARD %q, PREROUTING %q", h.link, h.chains["filter/INPUT"], h.chains["mangle/FORWARD"], h.chains["mangle/PREROUTING"])
	}
	for _, c := range []string{"filter/" + InputChain, "mangle/" + ForwardChain, "mangle/" + PreChain, "mangle/" + OutChain, "mangle/" + LocalChain} {
		if _, ok := h.chains[c]; ok {
			t.Errorf("chain %s left behind", c)
		}
	}
	if _, err := os.Stat(Dir); err == nil {
		t.Error("the key and settings were left behind")
	}
	if _, enabled, _ := Restore(ctx); enabled {
		t.Error("the overlay comes back after a restart")
	}
	if GetStatus(ctx).Enabled {
		t.Error("status still says enabled")
	}
}

func TestStatusReportsPeersWithoutTheKey(t *testing.T) {
	h := newHost(t)
	ctx := context.Background()
	pub, err := Apply(ctx, testConfig())
	if err != nil {
		t.Fatal(err)
	}
	h.cmds = nil
	s := GetStatus(ctx)
	if !s.Enabled || !s.Up || s.PublicKey != pub || s.Problem != "" || len(s.Peers) != 1 {
		t.Fatalf("status = %+v", s)
	}
	if p := s.Peers[0]; p.LatestHandshake != 1700000000 || p.HandshakeAge <= 0 || p.RxBytes != 111 || p.TxBytes != 222 || p.NodeID != "node-b" {
		t.Errorf("peer = %+v", p)
	}
	// "wg show <if> dump" and "private-key" print the key; neither is used.
	if h.ran("wg show mvw0 dump") || h.ran("wg show mvw0 private-key") || h.ran("wg showconf") {
		t.Errorf("status read the private key: %v", h.cmds)
	}
	h.link = false
	if s := GetStatus(ctx); s.Up || s.Problem == "" {
		t.Errorf("a missing interface is not reported: %+v", s)
	}
}
