package cloudinit

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestNetworkConfigStatic(t *testing.T) {
	got := networkConfig(Config{
		InstanceID: "vm-1",
		MACAddress: "52:54:00:AB:CD:EF",
		IPAddress:  "203.0.113.10",
		Prefix:     24,
		Gateway:    "203.0.113.1",
	})
	for _, want := range []string{
		"version: 2",
		`macaddress: "52:54:00:ab:cd:ef"`, // lower-cased
		"set-name: eth0",
		"dhcp4: false",
		"- 203.0.113.10/24",
		"via: 203.0.113.1",
		"addresses: [1.1.1.1, 8.8.8.8]",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("static network-config missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "dhcp4: true") {
		t.Errorf("static config should not enable dhcp4:\n%s", got)
	}
}

func TestNetworkConfigDHCPWhenNoIP(t *testing.T) {
	got := networkConfig(Config{InstanceID: "vm-2", MACAddress: "52:54:00:11:22:33"})
	if !strings.Contains(got, "dhcp4: true") {
		t.Errorf("expected dhcp4: true when no IP set:\n%s", got)
	}
	if strings.Contains(got, "addresses:") {
		t.Errorf("DHCP config should not contain static addresses:\n%s", got)
	}
}

func TestNetworkConfigStaticWithIPv6(t *testing.T) {
	got := networkConfig(Config{
		InstanceID:  "vm-6",
		MACAddress:  "52:54:00:12:34:56",
		IPAddress:   "192.0.2.58",
		Prefix:      25,
		Gateway:     "192.0.2.1",
		IPv6Address: "2001:db8:20:5::1/64",
		IPv6Gateway: "fe80::1",
	})
	for _, want := range []string{
		"accept-ra: false",
		"ipv6-address-generation: eui64",
		"- 192.0.2.58/25\n      - 2001:db8:20:5::1/64",
		"- to: default\n        via: 192.0.2.1",
		"- to: \"::/0\"\n        via: fe80::1\n        on-link: true",
		"addresses: [1.1.1.1, 8.8.8.8, 2606:4700:4700::1111, 2001:4860:4860::8888]",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("v6 network-config missing %q in:\n%s", want, got)
		}
	}
	// And a v4-only config is unchanged by the feature.
	v4 := networkConfig(Config{InstanceID: "vm-7", MACAddress: "52:54:00:12:34:56", IPAddress: "192.0.2.58", Prefix: 25, Gateway: "192.0.2.1"})
	for _, unwanted := range []string{"accept-ra", "::/0", "2606:"} {
		if strings.Contains(v4, unwanted) {
			t.Errorf("v4-only config must not contain %q:\n%s", unwanted, v4)
		}
	}
}

func TestMetaDataAndUserData(t *testing.T) {
	cfg := Config{InstanceID: "vm-3", Hostname: "web01", SSHPublicKey: "ssh-ed25519 AAAA... user@host"}

	md := metaData(cfg)
	if !strings.Contains(md, "instance-id: vm-3") || !strings.Contains(md, "local-hostname: web01") {
		t.Errorf("meta-data incorrect:\n%s", md)
	}

	ud := userData(cfg)
	if !strings.HasPrefix(ud, "#cloud-config") {
		t.Errorf("user-data must start with #cloud-config:\n%s", ud)
	}
	for _, want := range []string{"hostname: web01", "ssh_authorized_keys:", "ssh-ed25519 AAAA... user@host"} {
		if !strings.Contains(ud, want) {
			t.Errorf("user-data missing %q in:\n%s", want, ud)
		}
	}
}

func TestMetaDataFallsBackToInstanceID(t *testing.T) {
	md := metaData(Config{InstanceID: "vm-4"})
	if !strings.Contains(md, "local-hostname: vm-4") {
		t.Errorf("expected hostname to fall back to instance id:\n%s", md)
	}
}

func TestUserDataPasswordAndMultipleKeys(t *testing.T) {
	cfg := Config{
		InstanceID:   "vm-5",
		Hostname:     "db01",
		Password:     "S3cretPass",
		SSHPublicKey: "ssh-ed25519 AAAAkeyone one@host\nssh-rsa AAAAkeytwo two@host",
		SSHKeys:      []string{"ssh-ed25519 AAAAkeythree three@host", "ssh-ed25519 AAAAkeyone one@host"}, // last is a dup
	}
	ud := userData(cfg)
	for _, want := range []string{
		"ssh_pwauth: true",
		"chpasswd:",
		"expire: false",
		"root:S3cretPass",
		"ssh_authorized_keys:",
		"ssh-ed25519 AAAAkeyone one@host",
		"ssh-rsa AAAAkeytwo two@host",
		"ssh-ed25519 AAAAkeythree three@host",
	} {
		if !strings.Contains(ud, want) {
			t.Errorf("user-data missing %q in:\n%s", want, ud)
		}
	}
	// The duplicate key must appear only once.
	if n := strings.Count(ud, "AAAAkeyone"); n != 1 {
		t.Errorf("expected deduped key to appear once, got %d:\n%s", n, ud)
	}
}

func TestUserDataNoPasswordOrKeys(t *testing.T) {
	ud := userData(Config{InstanceID: "vm-6", Hostname: "x"})
	if strings.Contains(ud, "chpasswd") || strings.Contains(ud, "ssh_authorized_keys") {
		t.Errorf("user-data should omit password/keys when none set:\n%s", ud)
	}
	// write_files is always emitted now: it carries the sudoers backstop even when
	// there is no recipe. Only the recipe entry itself should be absent.
	if strings.Contains(ud, "maburvm-recipe.sh") {
		t.Errorf("user-data should omit the recipe entry when no recipe set:\n%s", ud)
	}
}

// A VM created with only an SSH key (no password) must still be administrable:
// the default user needs passwordless sudo, because there is no password to type.
func TestUserDataAlwaysGrantsPasswordlessSudo(t *testing.T) {
	for _, cfg := range []Config{
		{InstanceID: "vm-8", Hostname: "keyonly", SSHPublicKey: "ssh-ed25519 AAAAkey user@host"},
		{InstanceID: "vm-9", Hostname: "bare"},
	} {
		ud := userData(cfg)
		if !strings.Contains(ud, "/etc/sudoers.d/90-maburvm-default-user") {
			t.Fatalf("user-data must write the sudoers backstop:\n%s", ud)
		}
		// Content is base64 so YAML-special characters survive; decode and check it.
		var found bool
		for line := range strings.SplitSeq(ud, "\n") {
			enc, ok := strings.CutPrefix(strings.TrimSpace(line), "content: ")
			if !ok {
				continue
			}
			raw, err := base64.StdEncoding.DecodeString(enc)
			if err != nil {
				continue
			}
			if strings.Contains(string(raw), "%sudo ALL=(ALL) NOPASSWD:ALL") &&
				strings.Contains(string(raw), "%wheel ALL=(ALL) NOPASSWD:ALL") {
				found = true
			}
		}
		if !found {
			t.Fatalf("sudoers backstop must grant NOPASSWD to sudo and wheel:\n%s", ud)
		}
	}
}

// The panel's reset-password and rescue actions drive the guest agent, so every
// guest must try to install it - the stock cloud images do not ship it.
func TestUserDataInstallsGuestAgent(t *testing.T) {
	ud := userData(Config{InstanceID: "vm-10", Hostname: "ga"})
	if !strings.Contains(ud, "qemu-guest-agent") {
		t.Fatalf("user-data must install qemu-guest-agent:\n%s", ud)
	}
	if !strings.Contains(ud, "command -v qemu-ga") {
		t.Fatalf("guest agent install should be idempotent (skip when present):\n%s", ud)
	}
}

func TestUserDataRecipe(t *testing.T) {
	script := "#!/bin/bash\necho 'hello' > /root/recipe.out\n"
	ud := userData(Config{InstanceID: "vm-7", Hostname: "rec", UserData: script})
	if !strings.Contains(ud, "write_files:") || !strings.Contains(ud, "encoding: b64") {
		t.Fatalf("recipe should be written via base64 write_files:\n%s", ud)
	}
	if !strings.Contains(ud, "/var/lib/cloud/scripts/per-instance/maburvm-recipe.sh") {
		t.Fatalf("recipe should target the per-instance scripts dir:\n%s", ud)
	}
	// The base64 of the (trimmed) script must be present so it's preserved verbatim.
	enc := base64.StdEncoding.EncodeToString([]byte(strings.TrimSpace(script)))
	if !strings.Contains(ud, enc) {
		t.Fatalf("recipe content (base64) missing from user-data:\n%s", ud)
	}
}

// Cloud images ship with empty apt lists, so a bare `apt-get install` fails with
// "unable to locate package". The guest agent install must refresh and retry.
func TestUserDataGuestAgentRefreshesPackageLists(t *testing.T) {
	ud := userData(Config{InstanceID: "vm-11", Hostname: "ga2"})
	if !strings.Contains(ud, "apt-get update") {
		t.Fatalf("guest agent install must retry after refreshing apt lists:\n%s", ud)
	}
}

func TestWindowsSeed(t *testing.T) {
	cfg := Config{InstanceID: "vm-1", Hostname: "win-01", MACAddress: "52:54:00:AB:CD:EF", IPAddress: "192.0.2.10", Prefix: 24,
		Gateway: "192.0.2.1", Password: `Pa55 "quoted" $x`, SSHPublicKey: "ssh-ed25519 AAAA x", UserData: "#!/bin/sh\necho hi", Windows: true}
	ud := userData(cfg)
	// The password goes to the Administrator account as one unbreakable scalar,
	// and nothing meant for Linux is written.
	if !strings.Contains(ud, "- name: Administrator\n    passwd: \"Pa55 \\\"quoted\\\" $x\"\n") {
		t.Errorf("user-data does not set the Administrator password:\n%s", ud)
	}
	for _, linuxOnly := range []string{"chpasswd", "ssh_authorized_keys", "runcmd", "write_files", "sudoers"} {
		if strings.Contains(ud, linuxOnly) {
			t.Errorf("Windows user-data carries %q:\n%s", linuxOnly, ud)
		}
	}
	nc := networkConfig(cfg)
	for _, want := range []string{`macaddress: "52:54:00:ab:cd:ef"`, "- 192.0.2.10/24", "gateway4: 192.0.2.1", "dhcp4: false"} {
		if !strings.Contains(nc, want) {
			t.Errorf("network-config lacks %q:\n%s", want, nc)
		}
	}
	if strings.Contains(nc, "set-name") || strings.Contains(nc, "routes:") {
		t.Errorf("network-config uses forms cloudbase-init does not read:\n%s", nc)
	}
}

// A pool's resolvers replace the built-in ones, for Linux and Windows seeds
// alike, and anything that is not an address is dropped.
func TestNetworkConfigUsesPoolNameservers(t *testing.T) {
	cfg := Config{MACAddress: "52:54:00:aa:bb:cc", IPAddress: "192.0.2.10", Prefix: 24, Gateway: "192.0.2.1",
		Nameservers: []string{"9.9.9.9", "bad\nrunc: x"}, IPv6Address: "2001:db8::1/64"}
	for _, windows := range []bool{false, true} {
		cfg.Windows = windows
		got := networkConfig(cfg)
		if !strings.Contains(got, "addresses: [9.9.9.9, 2606:4700:4700::1111, 2001:4860:4860::8888]") || strings.Contains(got, "1.1.1.1") || strings.Contains(got, "bad") {
			t.Errorf("windows=%v:\n%s", windows, got)
		}
	}
}

// The guest of a private network that spans nodes is given its MTU at first
// boot, Linux and Windows alike; any other guest's config is unchanged.
func TestNetworkConfigMTU(t *testing.T) {
	cfg := Config{MACAddress: "52:54:00:AA:BB:CC", IPAddress: "10.0.0.5", Prefix: 24, Gateway: "10.0.0.1", MTU: 1370}
	if got := networkConfig(cfg); !strings.Contains(got, "    set-name: eth0\n    mtu: 1370\n    dhcp4: false\n") {
		t.Fatalf("mtu missing or misplaced:\n%s", got)
	}
	cfg.Windows = true
	if got := networkConfig(cfg); !strings.Contains(got, "\n    mtu: 1370\n") {
		t.Fatalf("mtu missing for Windows:\n%s", got)
	}
	cfg.MTU, cfg.Windows = 0, false
	if got := networkConfig(cfg); strings.Contains(got, "mtu") {
		t.Fatalf("no MTU was asked for:\n%s", got)
	}
}
