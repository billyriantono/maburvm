// Package cloudinit generates NoCloud seed images so the panel can inject
// network configuration (static IP/gateway), hostname, and SSH keys into a
// guest at first boot. Cloud images (Ubuntu, Debian, Rocky, …) ship with
// cloud-init, which reads a "cidata" labelled volume attached to the VM.
package cloudinit

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/maburvm/panel/internal/shared/models"
)

// Config describes the guest configuration to inject via cloud-init.
type Config struct {
	InstanceID  string   // unique per VM (the VM ID)
	Hostname    string   // guest hostname
	MACAddress  string   // NIC MAC to match the static config against
	IPAddress   string   // static IPv4 (empty → DHCP)
	Prefix      int      // CIDR prefix length for the static IP (e.g. 24)
	Gateway     string   // default gateway
	Nameservers []string // DNS servers (defaults applied when empty)
	// Routed IPv6 (all empty = none): the guest's address in CIDR form, its
	// link-local gateway and v6 resolvers. Only rendered alongside a static IPv4.
	IPv6Address  string
	IPv6Gateway  string
	IPv6DNS      []string
	SSHPublicKey string   // optional authorized key(s); one per line for multiple
	SSHKeys      []string // optional additional authorized keys
	Password     string   // optional root password (plaintext) to set via chpasswd
	UserData     string   // optional first-boot script/recipe run once per instance
	// MTU, when not 0, is set on the guest's card: a private network that
	// spans nodes carries less than 1500 bytes in one packet.
	MTU int
	// Windows renders the seed for cloudbase-init, which reads the same disc
	// but understands a smaller vocabulary: the password is set for the
	// Administrator account, and nothing Linux-only is written.
	Windows bool
}

// resolvers is the guest's resolver list: the pool's (the defaults when it
// names none), then the IPv6 ones when the guest has IPv6. Only parsed
// addresses are kept, so nothing else reaches the YAML.
func (c Config) resolvers() []string {
	ns := c.Nameservers
	if len(ns) == 0 {
		ns = models.DefaultIPv4DNS
	}
	if c.IPv6Address != "" {
		v6 := c.IPv6DNS
		if len(v6) == 0 {
			v6 = models.DefaultIPv6DNS
		}
		ns = append(append([]string{}, ns...), v6...)
	}
	var out []string
	for _, n := range ns {
		if ip := net.ParseIP(strings.TrimSpace(n)); ip != nil && !slices.Contains(out, ip.String()) {
			out = append(out, ip.String())
		}
	}
	return out
}

// authorizedKeys returns the de-duplicated set of public keys from both
// SSHPublicKey (newline-separated) and SSHKeys.
func (c Config) authorizedKeys() []string {
	seen := make(map[string]bool)
	var out []string
	add := func(k string) {
		k = strings.TrimSpace(k)
		if k == "" || seen[k] {
			return
		}
		seen[k] = true
		out = append(out, k)
	}
	for _, line := range strings.Split(c.SSHPublicKey, "\n") {
		add(line)
	}
	for _, k := range c.SSHKeys {
		add(k)
	}
	return out
}

// hasControlChars reports whether s contains a newline, carriage return, or any
// other control character. Such characters in a hostname or password would let a
// caller break out of the generated YAML scalar and inject arbitrary cloud-config
// directives (e.g. extra runcmd/ssh_authorized_keys) that run as root on the guest.
func hasControlChars(s string) bool {
	for _, r := range s {
		if r == '\n' || r == '\r' || r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// validate rejects Config values that would corrupt or allow injection into the
// generated cloud-config YAML. It is the last line of defense regardless of any
// upstream input validation.
func (c Config) validate() error {
	if hasControlChars(c.Hostname) {
		return fmt.Errorf("hostname contains control characters")
	}
	if hasControlChars(c.Password) {
		return fmt.Errorf("root password contains control characters")
	}
	if hasControlChars(c.InstanceID) {
		return fmt.Errorf("instance id contains control characters")
	}
	return nil
}

// GenerateSeedISO writes a NoCloud seed ISO (volume label "cidata") to outPath.
// It returns an error if no ISO authoring tool is available on the host.
func GenerateSeedISO(cfg Config, outPath string) error {
	if err := cfg.validate(); err != nil {
		return fmt.Errorf("invalid cloud-init config: %w", err)
	}

	tmpDir, err := os.MkdirTemp("", "cloudinit-*")
	if err != nil {
		return fmt.Errorf("failed to create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	files := map[string]string{
		"meta-data":      metaData(cfg),
		"user-data":      userData(cfg),
		"network-config": networkConfig(cfg),
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(tmpDir, name), []byte(content), 0o644); err != nil {
			return fmt.Errorf("failed to write %s: %w", name, err)
		}
	}

	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Errorf("failed to create output dir: %w", err)
	}
	return writeISO(tmpDir, outPath)
}

func metaData(cfg Config) string {
	host := cfg.Hostname
	if host == "" {
		host = cfg.InstanceID
	}
	return fmt.Sprintf("instance-id: %s\nlocal-hostname: %s\n", cfg.InstanceID, host)
}

// windowsUserData sets the Administrator password. cloudbase-init takes it in
// the clear (Windows cannot be handed a hash), so the string is written as a
// JSON scalar, which YAML reads as is and which cannot be broken out of.
func windowsUserData(cfg Config) string {
	if cfg.Password == "" {
		return "#cloud-config\n"
	}
	quoted, _ := json.Marshal(cfg.Password)
	return "#cloud-config\nusers:\n  - name: Administrator\n    passwd: " + string(quoted) + "\n"
}

// windowsNetworkConfig is network-config v2 in the form cloudbase-init reads:
// gateway4/gateway6 rather than a routes list, and no interface renaming.
func windowsNetworkConfig(cfg Config) string {
	var b strings.Builder
	b.WriteString("version: 2\nethernets:\n  primary:\n")
	if cfg.MACAddress != "" {
		b.WriteString(fmt.Sprintf("    match:\n      macaddress: \"%s\"\n", strings.ToLower(cfg.MACAddress)))
	}
	if cfg.MTU > 0 {
		b.WriteString(fmt.Sprintf("    mtu: %d\n", cfg.MTU))
	}
	if cfg.IPAddress == "" || cfg.Prefix <= 0 {
		b.WriteString("    dhcp4: true\n")
		return b.String()
	}
	b.WriteString("    dhcp4: false\n    addresses:\n")
	b.WriteString(fmt.Sprintf("      - %s/%d\n", cfg.IPAddress, cfg.Prefix))
	ns := cfg.resolvers()
	if cfg.IPv6Address != "" {
		b.WriteString(fmt.Sprintf("      - %s\n", cfg.IPv6Address))
	}
	if cfg.Gateway != "" {
		b.WriteString(fmt.Sprintf("    gateway4: %s\n", cfg.Gateway))
	}
	if cfg.IPv6Address != "" {
		gw := cfg.IPv6Gateway
		if gw == "" {
			gw = "fe80::1"
		}
		b.WriteString(fmt.Sprintf("    gateway6: %s\n", gw))
	}
	b.WriteString(fmt.Sprintf("    nameservers:\n      addresses: [%s]\n", strings.Join(ns, ", ")))
	return b.String()
}

func userData(cfg Config) string {
	if cfg.Windows {
		return windowsUserData(cfg)
	}
	var b strings.Builder
	b.WriteString("#cloud-config\n")
	if cfg.Hostname != "" {
		b.WriteString(fmt.Sprintf("hostname: %s\n", cfg.Hostname))
		b.WriteString("manage_etc_hosts: true\n")
	}
	// Set the root password (chpasswd "list" form is the most broadly supported
	// across cloud-init versions) and enable password SSH auth so it's usable.
	if cfg.Password != "" {
		b.WriteString("ssh_pwauth: true\n")
		b.WriteString("chpasswd:\n")
		b.WriteString("  expire: false\n")
		b.WriteString("  list: |\n")
		b.WriteString(fmt.Sprintf("    root:%s\n", cfg.Password))
	}
	if keys := cfg.authorizedKeys(); len(keys) > 0 {
		b.WriteString("ssh_authorized_keys:\n")
		for _, k := range keys {
			b.WriteString(fmt.Sprintf("  - %s\n", k))
		}
	}
	// Everything that needs writing to the guest goes in a single write_files
	// block (cloud-config allows only one).
	b.WriteString("write_files:\n")
	// Guarantee the default user can escalate. cloud-init normally writes
	// /etc/sudoers.d/90-cloud-init-users itself, but that file ends up EMPTY if the
	// first boot is interrupted before the fs commits, leaving the default user with
	// sudo-by-group (which prompts) and a locked password — i.e. no way in at all
	// when the customer supplied only an SSH key. Granting by group rather than by
	// username keeps this distro-agnostic (sudo on Debian/Ubuntu, wheel on RHEL);
	// a group that doesn't exist simply never matches.
	sudoers := "# Managed by MaburVM - do not edit.\n" +
		"# Backstop for cloud-init's 90-cloud-init-users, which can be written empty\n" +
		"# if the first boot is interrupted. Without this a key-only VM is unusable.\n" +
		"%sudo ALL=(ALL) NOPASSWD:ALL\n" +
		"%wheel ALL=(ALL) NOPASSWD:ALL\n"
	b.WriteString("  - path: /etc/sudoers.d/90-maburvm-default-user\n")
	b.WriteString("    permissions: '0440'\n")
	b.WriteString("    owner: root:root\n")
	b.WriteString("    encoding: b64\n")
	b.WriteString(fmt.Sprintf("    content: %s\n", base64.StdEncoding.EncodeToString([]byte(sudoers))))
	// First-boot recipe/startup script (first-boot recipes). The script
	// is written, base64-encoded, into the per-instance scripts dir, which
	// cloud-init runs exactly once per instance on first boot. Base64 keeps any
	// content (quotes, newlines, YAML-special chars) intact without indentation
	// gymnastics.
	if script := strings.TrimSpace(cfg.UserData); script != "" {
		enc := base64.StdEncoding.EncodeToString([]byte(script))
		b.WriteString("  - path: /var/lib/cloud/scripts/per-instance/maburvm-recipe.sh\n")
		b.WriteString("    permissions: '0755'\n")
		b.WriteString("    encoding: b64\n")
		b.WriteString(fmt.Sprintf("    content: %s\n", enc))
	}
	// Ensure sshd actually starts on first boot. On Ubuntu 24.04 (noble) ssh is
	// socket-activated and can be triggered before cloud-init's ssh module has
	// generated host keys; sshd then fails "no hostkeys available" and crash-loops
	// past systemd's StartLimitBurst, so it stays dead even after the keys appear.
	// This first-boot runcmd regenerates any missing host keys (idempotent),
	// clears the failed state, and restarts ssh — distro-agnostic (ssh on
	// Debian/Ubuntu, sshd on RHEL/AlmaLinux).
	b.WriteString("runcmd:\n")
	b.WriteString("  - [ sh, -c, \"ssh-keygen -A 2>/dev/null || true; systemctl reset-failed ssh.service sshd.service 2>/dev/null || true; systemctl restart ssh.socket 2>/dev/null || true; systemctl restart ssh.service 2>/dev/null || systemctl restart sshd 2>/dev/null || true\" ]\n")
	// The panel's reset-password and rescue flows drive the guest agent, so the
	// guest is useless for those unless qemu-guest-agent is actually present — the
	// stock cloud images do NOT ship it. Best-effort: never fail the boot over it
	// (a guest with no package mirror reachable is still a valid guest).
	// The first install attempt is deliberately made WITHOUT refreshing the package
	// lists (cheap, and works on images whose lists are warm). Cloud images ship
	// with /var/lib/apt/lists empty, so that attempt fails "unable to locate
	// package" - hence the apt-get update retry before giving up.
	b.WriteString("  - [ sh, -c, \"command -v qemu-ga >/dev/null 2>&1 || { apt-get install -y -q qemu-guest-agent || { apt-get update -q; apt-get install -y -q qemu-guest-agent; } || dnf install -y qemu-guest-agent || yum install -y qemu-guest-agent; } >/dev/null 2>&1; systemctl enable --now qemu-guest-agent >/dev/null 2>&1 || true\" ]\n")
	return b.String()
}

// networkConfig renders cloud-init network-config v2 (netplan-style).
func networkConfig(cfg Config) string {
	if cfg.Windows {
		return windowsNetworkConfig(cfg)
	}
	var b strings.Builder
	b.WriteString("version: 2\n")
	b.WriteString("ethernets:\n")
	b.WriteString("  primary:\n")

	if cfg.MACAddress != "" {
		b.WriteString("    match:\n")
		b.WriteString(fmt.Sprintf("      macaddress: \"%s\"\n", strings.ToLower(cfg.MACAddress)))
		b.WriteString("    set-name: eth0\n")
	}
	if cfg.MTU > 0 {
		b.WriteString(fmt.Sprintf("    mtu: %d\n", cfg.MTU))
	}

	if cfg.IPAddress != "" && cfg.Prefix > 0 {
		b.WriteString("    dhcp4: false\n")
		if cfg.IPv6Address != "" {
			// No RA on a routed /64, and the host routes to the EUI-64 link-local.
			b.WriteString("    accept-ra: false\n")
			b.WriteString("    ipv6-address-generation: eui64\n")
		}
		b.WriteString("    addresses:\n")
		b.WriteString(fmt.Sprintf("      - %s/%d\n", cfg.IPAddress, cfg.Prefix))
		if cfg.IPv6Address != "" {
			b.WriteString(fmt.Sprintf("      - %s\n", cfg.IPv6Address))
		}
		if cfg.Gateway != "" || cfg.IPv6Address != "" {
			b.WriteString("    routes:\n")
		}
		if cfg.Gateway != "" {
			b.WriteString("      - to: default\n")
			b.WriteString(fmt.Sprintf("        via: %s\n", cfg.Gateway))
		}
		if cfg.IPv6Address != "" {
			gw := cfg.IPv6Gateway
			if gw == "" {
				gw = "fe80::1"
			}
			b.WriteString("      - to: \"::/0\"\n")
			b.WriteString(fmt.Sprintf("        via: %s\n", gw))
			b.WriteString("        on-link: true\n")
		}
		ns := cfg.resolvers()
		b.WriteString("    nameservers:\n")
		b.WriteString(fmt.Sprintf("      addresses: [%s]\n", strings.Join(ns, ", ")))
	} else {
		b.WriteString("    dhcp4: true\n")
	}

	return b.String()
}

// writeISO authors an ISO9660 image labelled "cidata" containing the seed files.
// It tries the common authoring tools found on KVM hosts in order.
func writeISO(srcDir, outPath string) error {
	ud := filepath.Join(srcDir, "user-data")
	md := filepath.Join(srcDir, "meta-data")
	nc := filepath.Join(srcDir, "network-config")

	candidates := [][]string{
		{"genisoimage", "-output", outPath, "-volid", "cidata", "-joliet", "-rock", ud, md, nc},
		{"mkisofs", "-output", outPath, "-volid", "cidata", "-joliet", "-rock", ud, md, nc},
		{"xorriso", "-as", "mkisofs", "-output", outPath, "-volid", "cidata", "-joliet", "-rock", ud, md, nc},
		// cloud-localds takes the network config as a flag, not a positional arg.
		{"cloud-localds", "--network-config=" + nc, outPath, ud, md},
	}

	var lastErr error
	for _, args := range candidates {
		if _, err := exec.LookPath(args[0]); err != nil {
			continue
		}
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			lastErr = fmt.Errorf("%s failed: %v (%s)", args[0], err, strings.TrimSpace(string(out)))
			continue
		}
		return nil
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("no ISO authoring tool found (install genisoimage, xorriso, or cloud-image-utils)")
}
