# Node setup guide

How to turn a new machine into a MaburVM node: what it needs, what the
installer does, how the bridge is created without locking you out, what the
agent changes on the host, and every setting the agent reads. Day-to-day node
management is in the [administrator guide](admin-guide.md#3-nodes).

> **Never run the installer on a machine that already carries VMs.** It is
> for new machines only and refuses such a host by itself (exit code 3) unless
> forced. Update an existing node's agent from the panel instead
> ([section 7](#7-updating-an-agent)).

## 1. Requirements

**Hardware.** A 64-bit x86 or ARM CPU with hardware virtualization (Intel VT-x
or AMD-V) switched on in the firmware, so `/dev/kvm` exists. Memory and disk
for the VMs you plan, plus room on the root filesystem: the template cache,
customer ISOs, clone copies and backup exports land there unless you move them
([section 6](#6-agent-settings-reference)), and a full root filesystem takes
libvirt and the agent down.

**Operating system.** Debian 12 or 13, or Ubuntu 22.04 or 24.04. The RHEL 9
family is best effort (`--any-os` to try anything else).

**Network.**

| From | To | Port | What for |
|---|---|---|---|
| The panel host | The node | TCP 50051 (`AGENT_GRPC_PORT`) | The panel drives the agent over gRPC with TLS. Allow only the panel's outgoing address. The agent never connects to the panel. |
| The node | The panel's public address | TCP 443 | Only during installation: the script, the agent binary and enrollment. |
| Other nodes | The node | TCP 22 | Moving VMs between nodes: root logins with a key, which the agents set up themselves. |
| Other nodes | The node | TCP 49152-49215 | Live moves: QEMU sends memory and disk **unencrypted**. Keep this on a private network or a VPN. |
| Customers | The node's publish address | The NAT port range, 80 and 443 | Only on nodes that offer NAT VPS and website hostnames. |

VM consoles do not need any port: each console listens on the node's loopback
and the panel reaches it through the agent.

**Time.** A synchronised clock (the installer installs `chrony`).

**Optional hardware for VMs.** None of these is installed by the installer;
add them on the nodes that should offer them, and the node's host checks
(preflight) show them:

- UEFI images, Secure Boot and Windows 11: the `ovmf` package (`edk2-ovmf` on
  the RHEL family). Secure Boot needs the full package, with
  `OVMF_CODE*.secboot.fd` and the `OVMF_VARS*.ms.fd` key store.
- A virtual TPM: `swtpm` and `swtpm-tools`.
- Huge pages for plans that ask for them: reserve them with
  `vm.nr_hugepages` in `/etc/sysctl.d/` (or `hugepages=` on the kernel command
  line), sized for those VMs; a VM that needs more than are free is refused.
- Dedicated cores: set the node's pool on its page. To keep other VMs and the
  host off those cores, isolate them on the host (for example `isolcpus=` and
  systemd's `CPUAffinity=`); the panel only hands them out.

An offline password reset and the built-in rescue system use
`libguestfs-tools` (`virt-customize`), which the installer already installs.

**Shared storage (optional).** A node joins a shared pool only when staff add
it on the Storage page; nothing is mounted otherwise. For a pool of kind NFS
the node needs the NFS client (`nfs-common` on Debian and Ubuntu, `nfs-utils`
on the RHEL family); the host checks show it as "NFS client". The node must
reach the NFS server, and the export must give root on the node write access
(`no_root_squash`, or ownership that lets QEMU's user write) and support
locking (NFSv4, or `lockd` for v3). For a directory you mount yourself, mount
it at the same path on every member node and make it mount at boot before
libvirt starts.

**Ceph (optional).** A node uses a Ceph cluster only when staff enable one on
it (admin guide, section 4.8); nothing is installed or written otherwise. Such
a node needs:

- `ceph-common` (the `ceph` and `rbd` commands; the agent runs them with its
  own conf and keyring, and is not linked against Ceph libraries);
- QEMU's RBD driver: `qemu-block-extra` on Debian and Ubuntu,
  `qemu-kvm-block-rbd` on the RHEL family. A QEMU built with modules lists
  `rbd` in `qemu-img --help` even without that package, so the host check
  also looks for its `block-rbd.so` module;
- libvirt's secret driver, part of the usual libvirt packages (on hosts with
  modular daemons, `virtsecretd` must run). libvirt's RBD storage pool driver
  is **not** needed: MaburVM does not use libvirt storage pools.

A node that holds VMs with disks on RBD also needs free room in the template
cache directory (`TEMPLATE_CACHE_DIR`, default `/var/lib/libvirt/templates`):
a new disk is prepared there as a file before it is imported into the pool,
and a backup's copy waits there for its upload. QEMU is given the monitors
and the key through libvirt, so it needs no access to the agent's files.

The host checks show the three as "Ceph client", "QEMU RBD driver" and
"libvirt secrets"; they are optional and never fail a node. The node must
reach the cluster's monitors (TCP 3300 and 6789) and OSDs (TCP 6800-7300) on
the cluster's public network. The cluster's side is in
[runbooks.md](runbooks.md#10-attaching-an-existing-ceph-cluster).

**Private network overlay (optional).** A node joins the encrypted mesh
between nodes only when staff enable it there (admin guide, section 5.4a);
nothing is installed or created otherwise. Such a node needs:

- the `wireguard` kernel module (part of the kernel from 5.6; on an older
  kernel install the distribution's `wireguard` package);
- `wireguard-tools` (the `wg` command, which the agent uses to configure the
  interface and read handshakes);
- for private networks that span nodes: the `vxlan`, `sch_ingress` and
  `cls_flower` kernel modules and a current `iproute2` (`ip`, `bridge` and
  `tc`). All are part of any current distribution; on Ubuntu the modules come
  with the kernel's `linux-modules-extra` package where the base one lacks
  them.

The host checks show them as "WireGuard" and "VXLAN"; they are optional and
never fail a node. VXLAN between nodes (UDP 4789) travels inside the
WireGuard link, so no further port is opened anywhere. **Open the node's overlay UDP port (default 51820, set per
node) from every other enabled node's endpoint address, in both directions,**
on any firewall outside the node: a router ACL, a provider's security group.
On the node itself the agent adds the accept to iptables when the node's
`INPUT` path filters; an nftables table of your own is yours to open. A node
behind NAT needs that UDP port forwarded to it and its public address set as
the endpoint on the node's page. The interface's MTU is 1420, which assumes
the path between two sites carries 1500 bytes; lower it with
`MABURVM_OVERLAY_MTU` where it does not.

**DHCP for IP pools.** A pool with DHCP turned on is served by `dnsmasq`
(`dnsmasq-base` on Debian and Ubuntu, usually present with libvirt; `dnsmasq` on
the RHEL family), version 2.81 or later. The agent runs one per bridge with
static leases only. Nothing else may hold UDP port 67 on that bridge (a
system-wide `dnsmasq` service bound to every interface does), and the node's own
firewall must accept DHCP (UDP 67) from the guests on it.

## 2. Before you start

In the panel, **Nodes, Add node**: give the node a name and the address the
panel reaches it on. The panel shows a single-use install command, valid for
one hour and shown once:

```bash
curl -fsSL https://panel.example.com/install-agent.sh | sudo bash -s -- --token mbe_...
```

Decide first:

- where VM disks go (`--pool-dir`; default `/var/lib/libvirt/images`, which is
  on the root filesystem on most machines);
- which bridge VMs attach to (`--bridge`), and whether it exists yet;
- the panel's outgoing address (`--allowed-panel-ips`), which can differ from
  the address its hostname resolves to;
- whether you sign agent builds (`--update-pubkey`; see
  [DEPLOYMENT.md §6](DEPLOYMENT.md#6-agent-deployment-separate-privileged)).

## 3. Running the installer

Add `--dry-run` first: it prints every step and file without changing anything
(root is not needed for that). Then, as root, in order the installer:

1. Stops with exit code 3 if the host already has libvirt domains or a MaburVM
   agent. `--force` goes on, but then leaves the network and bridge netfilter
   as they are.
2. Asks the panel whether the token is good and the node still has no agent,
   and whether the panel has an agent build for this CPU architecture.
3. Installs QEMU/KVM, libvirt, `qemu-utils`, `iputils-arping`, `ebtables`,
   `iptables`, `bridge-utils`, `libguestfs-tools`, `genisoimage`, `chrony` and
   `dnsmasq-base`, and starts libvirt and chrony.
4. Creates the storage pool directory, warning when it is on the root
   filesystem.
5. Loads `br_netfilter` and writes the module and sysctl files listed in
   [section 5](#5-what-the-agent-changes-on-a-host).
6. Creates the bridge, only with `--bridge` and only when it does not exist
   ([section 4](#4-the-bridge-and-its-rollback)).
7. Downloads the agent bundled with the panel, using the token; checks its
   SHA-256 against the digest in the script (and its signature with
   `--update-pubkey`); checks that it runs on this host.
8. Enrolls: the token is used up and the panel hands back the node's agent
   credential, written to `/etc/maburvm-agent.env` (mode 0600).
9. Installs the agent as `/usr/local/bin/maburvm-agent` with the systemd unit
   `maburvm-agent`, starts it and prints the host checks.

| Option | Meaning |
|---|---|
| `--token TOKEN` | The install token from the panel. Required. |
| `--dry-run` | Print every step, change nothing. |
| `--pool-dir DIR` | Where VM disks go. Default `/var/lib/libvirt/images`. |
| `--bridge NAME` | The bridge VMs attach to. An existing bridge is used as it is; otherwise it is created. |
| `--bridge-iface IFACE` | The uplink to put in the new bridge. Default: the interface of the IPv4 default route. |
| `--confirm-timeout SECS` | Time to confirm the new network, 30 to 3600. Default 120. |
| `--allowed-panel-ips LIST` | Written as `AGENT_ALLOWED_PANEL_IPS`. |
| `--update-pubkey KEY` | Written as `AGENT_UPDATE_PUBKEY`; the downloaded agent must carry a matching signature. |
| `--bind ADDRESS` | Written as `AGENT_BIND_ADDRESS`. Default `0.0.0.0`. |
| `--force` | Install on a host that already runs VMs or an agent. |
| `--any-os` | Try on a system that is not supported. |

The token works once and for one hour. The script and
`/api/v1/nodes/agent-binary/checksum` are public and hold nothing secret; the
binary download and the enrollment need the token in an `Authorization:
Bearer` header, never in a URL. All four are rate limited per address, and
each enrollment is in the audit log.

## 4. The bridge and its rollback

With `--bridge br0` and no such bridge, the installer moves the uplink's
addresses, routes and MAC address onto a new bridge. It does so only where
netplan or ifupdown configures the network and that configuration names
nothing but the uplink. With NetworkManager, a bond or VLAN, another
interface, DHCP under ifupdown, extra routes on the uplink, or anything it does
not recognise, it stops and says so: create the bridge yourself and run the
command again with `--bridge` naming it.

The change is built to undo itself:

1. The current configuration is copied to
   `/var/backups/maburvm-network-<time>/` with a `rollback.sh`.
2. A systemd timer, `maburvm-net-rollback-<time>`, is armed to run it after
   the confirmation time plus 30 seconds.
3. The change runs as its own systemd unit, so a dropped SSH session cannot
   stop it halfway.
4. If the panel is not reachable over the new network, the old one is put back
   at once.
5. Otherwise the installer asks you to open a **new** SSH session and type
   `keep`. Without that, or with no terminal, the old network comes back. It
   stops asking 15 seconds before the timer fires.

From another session, `systemctl stop maburvm-net-rollback-<time>.timer` keeps
the new network too. If your first session was cut, run the install command
again: the token is still unused and the new bridge is used as it is. A
cloud-init host also gets
`/etc/cloud/cloud.cfg.d/99-maburvm-disable-network-config.cfg`, so cloud-init
does not rewrite the network at the next boot. **Do not reboot during the
confirmation window**: the timer does not survive a reboot.

## 5. What the agent changes on a host

Installed by the installer:

| Path | What |
|---|---|
| `/usr/local/bin/maburvm-agent` | The agent. |
| `/etc/systemd/system/maburvm-agent.service` | Its unit: `Restart=always`, `KillMode=mixed` (an agent restart does not kill the disk copies it started). |
| `/etc/maburvm-agent.env` | Its settings and credential (mode 0600). |
| `/etc/modules-load.d/maburvm.conf` | Loads `br_netfilter` at boot. |
| `/etc/sysctl.d/99-maburvm-bridge.conf` | `net.bridge.bridge-nf-call-iptables` and `-ip6tables` = 1. |
| `/etc/sysctl.d/99-maburvm.conf` | IP forwarding. |

Kept by the agent while it runs:

| What | Where |
|---|---|
| Its TLS certificate and key (self-signed; the panel pins it on first contact) | `MABURVM_DATA_DIR` (`/var/lib/maburvm`): `agent-cert.pem`, `agent-key.pem` |
| Its migration key, pinned host keys of the other nodes, operation records, VLAN assignments and the VLAN bridges set from the panel | `/var/lib/maburvm/migration/`, `/var/lib/maburvm/operations/`, `/var/lib/maburvm/vlan-assignments.json`, `/var/lib/maburvm/vlan-bridges.json` |
| DHCP leases of pools that ask for it, one dnsmasq per bridge (stopped with the agent, started again by it) | `/var/lib/maburvm/dhcp-hosts.json`, `dhcp-<bridge>.conf` and `.pid` there |
| A managed block in root's `authorized_keys` accepting the other nodes' migration keys, each only from that node's address and only for the agent's migration shell | `/root/.ssh/authorized_keys` |
| The SSH wrapper moves use, with strict host key checking | `/usr/bin/maburvm-migration-ssh` |
| iptables and ip6tables chains | `MABURVM-FIREWALL` (VM firewalls), `MABURVM-NAT` (port forwards and NAT VPS), `MABURVM-FIP`, `MABURVM-FIP-FWD`, `MABURVM-FIP-POST` (floating IPs; its first rule, `maburvm-bridged-no-nat`, keeps every NAT rule off bridged frames, which `br_netfilter` would otherwise show to them: a private network's VMs reach their router across a bridge), `MABURVM-VPC-POST`, `MABURVM-ANTISPOOF`, `MABURVM-SCANGUARD`, `MABURVM-SCANCOUNT`, `MABURVM-SYNLIMIT` (per-guest connection counters, the outbound connection limit, quarantines and IPv4 null-routes), `MABURVM-NULLROUTE` (ip6tables: IPv6 null-routes, created only once one is set), `MABURVM-CONSOLE` (closes console ports of VMs started before consoles moved to loopback; its first rule accepts loopback, which the agent uses to reach every console) |
| libvirt network filters | `maburvm-clean-traffic*`, `maburvm-antispoof-*` |
| Per private network (VPC) on the node: a router network namespace, a guest bridge and veth links; and, while the VPC has VMs on other nodes too, a VXLAN interface on that bridge with its own tc filters and forwarding entries (admin guide, section 5.4b) | `mvpc-<id>`; `mvb<id>`, `mvi<id>`, `mvu<id>`, `mve<id>`; `mvx<id>`; saved in `/var/lib/maburvm/vpc-config.json` |
| Where staff enabled the private network overlay: the WireGuard interface with the node's overlay address and a /32 route per other node, its private key (mode 0600, never sent anywhere) and saved settings, and five iptables chains (written when staff enable it on the node, removed when they disable it) | `mvw0`; `/var/lib/maburvm/overlay/` (`private.key`, `overlay.json`); `MABURVM-OVERLAY-IN` (filter table: accepts the overlay UDP port from the other nodes' endpoints, and VXLAN on UDP 4789 arriving on `mvw0`; only where the node's `INPUT` path can drop), `MABURVM-OVERLAY-FWD` (mangle table: drops traffic routed through `mvw0`), `MABURVM-OVERLAY-PRE` (mangle table, first in `PREROUTING`: drops anything from `mvw0` but VXLAN and ICMP; matches nothing else, so bridged traffic is untouched), `MABURVM-OVERLAY-OUT` (mangle table, first in `OUTPUT`: drops what the node sends to the overlay range by any way but `mvw0`), `MABURVM-OVERLAY-LOCAL` (mangle table, first in `INPUT`: drops VXLAN, UDP 4789, addressed to the node that did not arrive on `mvw0`, and packets to or from the overlay range reaching the node by any way but `mvw0` or `lo`) |
| Speed limits on VM interfaces | tc and libvirt interface bandwidth |
| IPv6 routes and neighbour entries for routed prefixes, and NDP proxy entries for each guest's `::1` and further addresses | on the bridge |
| The shared pools the node is a member of, and a mount unit per NFS pool (written when staff add the node to the pool, removed when they take it out) | `/var/lib/maburvm/shared-pools.json`, `/etc/systemd/system/var-lib-maburvm-pools-<pool id>.mount`, mounted at `/var/lib/maburvm/pools/<pool id>` |
| Per Ceph cluster enabled on the node: a minimal conf, a keyring (mode 0600) and the client's name; and a libvirt secret of usage type `ceph` whose UUID is the cluster's id (written when staff enable the cluster on the node, removed when they disable it). `/etc/ceph` is never touched | `/var/lib/maburvm/ceph/<cluster id>/` (`ceph.conf`, `keyring`, `cluster.json`); `virsh secret-list` |
| The VMs that were recovered onto other nodes while this one was down, which the agent never starts again (written when the panel tells the returned node; a VM leaves the list when staff remove its old copy) | `/var/lib/maburvm/fenced-vms.json` |
| The VMs with disks on Ceph RBD that start with the node. libvirt's autostart stays off for them; after a boot the agent starts each one only when no other node has its images open | `/var/lib/maburvm/rbd-autostart.json` |
| Quarantined guests | `/etc/maburvm/quarantine` |
| Null-routed addresses | `/etc/maburvm/nullroutes` (address and expiry; the agent lifts each when it expires) |
| Downloaded templates, clone copies, scratch space for disks on LVM, customer ISOs | `TEMPLATE_CACHE_DIR` (`/var/lib/libvirt/templates`), customer ISOs in its `customer-iso` directory |
| Agent backups kept by updates from the panel (newest five) | `/root/maburvm-agent.bak-<time>` |
| Transient units for an update | `maburvm-agent-update-<time>` |

The agent checks every five minutes that each VM's firewall, NAT, port
forwards and anti-spoofing rules are still installed and puts back what is
missing; a node that needs this three times in an hour raises an alert. After a
reboot it restores VM network rules and rebuilds VPCs. The private network
overlay, where enabled, and the VXLAN links of private networks that span
nodes are checked and restored the same way, from the node's own saved
settings.

**Bridge netfilter.** VM firewalls and the outbound connection limit filter
nothing unless `br_netfilter` is loaded and the two sysctls are 1. Where it is
on, the agent keeps it across reboots. Where it is off (a node set up by hand),
the agent leaves it off and the panel warns: turning it on starts enforcing
rules that never applied to the running VMs. Set
`MABURVM_BRIDGE_NETFILTER=enforce` to have the agent turn it on at start; the
installer does so on a new host. Even then the agent does not turn it on while
the node's `FORWARD` policy is `DROP`.

**Not touched:** the node's own firewall rules outside the chains above, its
SSH configuration, and images you place on it by hand (a Windows template, an
ISO), wherever they are.

## 6. Agent settings reference

The agent reads these from `/etc/maburvm-agent.env` (the unit's
`EnvironmentFile`). Change one with `systemctl edit maburvm-agent` (adding
`Environment=NAME=value`) or by editing the file, then
`systemctl restart maburvm-agent`. Restarting the agent restarts no VM. The
node's page in the panel lists what the agent runs with.

**Connection and security**

| Variable | Default | Meaning |
|---|---|---|
| `AGENT_AUTH_TOKEN` | none | The node's credential from enrollment (or the node's page). Without it every call is refused. |
| `AGENT_BIND_ADDRESS` | `127.0.0.1` (the installer writes `0.0.0.0`) | Address the gRPC server listens on. |
| `AGENT_GRPC_PORT` | `50051` | Its port. Must match the node's address in the panel. |
| `AGENT_ALLOWED_PANEL_IPS` | none | The panel's outgoing addresses, IPs or CIDRs, comma separated. Connections from anywhere else (except the node itself) are closed before TLS. An invalid entry stops the agent from starting. The agent warns at start while it is unset. |
| `AGENT_UPDATE_PUBKEY` | none | An ed25519 public key. The node then installs only agent builds signed with its private key. |
| `AGENT_TLS_CERT_FILE`, `AGENT_TLS_KEY_FILE` | none | Your own certificate instead of the generated one. Changing the certificate changes what the panel pinned (see [runbooks.md](runbooks.md#1-node-down)). |
| `ENVIRONMENT` | `development` | `production` makes the agent refuse to start without `AGENT_AUTH_TOKEN` and its own certificate files. |
| `AGENT_CONSOLE_SHIELD` | on | `off` removes the console port rules. Only for a panel older than the agent. |
| `MABURVM_DATA_DIR` | `/var/lib/maburvm` | Where the agent keeps its certificate and state. |
| `LIBVIRT_URI` | `qemu:///system` | The libvirt connection. |

**Networking**

| Variable | Default | Meaning |
|---|---|---|
| `MABURVM_NAT_ADDRESS` | the default route's source address | The IPv4 address port forwards and NAT VPS ports are published on. Must be an address the node holds and not a floating IP. |
| `MABURVM_BRIDGE_NETFILTER` | unset | `enforce` turns bridge netfilter on at start ([section 5](#5-what-the-agent-changes-on-a-host)). |
| `MABURVM_OVERLAY_MTU` | `1420` | MTU of the private network overlay's interface `mvw0`, 1280 to 9000. Lower it when the path to another site carries less than 1500 bytes (the path's MTU minus 80). Applied at the agent's next start or check. |
| `MABURVM_VXLAN_PORT` | `4789` | UDP port private networks that span nodes use between nodes, inside the overlay only. It must be the same on every node. Change it only when something else on a node already receives VXLAN on 4789. |
| `MABURVM_VLAN_BRIDGES` | none | Bridges that may carry per-VM VLANs, each with its uplink: `br1:bond0,br2:eth3`. A VLAN on any other bridge is refused. Once bridges are set on the node's page in the panel (VLAN trunking), those win; "Use the agent's environment" there goes back to this. |

**Disks, templates and ISOs**

| Variable | Default | Meaning |
|---|---|---|
| `TEMPLATE_CACHE_DIR` | `/var/lib/libvirt/templates` | Where downloaded templates, ISOs uploaded to the panel, clone copies and disk scratch space go (an offline move of a qcow2 disk onto a logical volume fetches it here first). Absolute path; put it on a data volume. A template with a checksum is cached under it; a refreshed one is downloaded beside the old copy, which goes once nothing uses it. |
| `TEMPLATE_CACHE_MAX_GB` | no limit | Keeps downloads under this size, least recently used first. A download a VM uses, or used in the last six hours, is never removed. |
| `CUSTOMER_ISO_MAX_GB` | `8` | Largest ISO a customer may attach by URL. |
| `CUSTOMER_ISO_MIN_FREE_GB` | `10` | A customer ISO download is refused, or stopped, rather than leave less than this free. |
| `CUSTOMER_ISO_RETENTION_DAYS` | `7` | A customer ISO no VM uses is removed after this long. |

**Object storage for images** (and for backups made before backup
destinations were set in the panel). Each name is read as `STORAGE_<name>`
first, then `S3_<name>`.

| Variable | Meaning |
|---|---|
| `STORAGE_ENDPOINT` / `S3_ENDPOINT` | Host and port, without a scheme. |
| `STORAGE_BUCKET` / `S3_BUCKET` | Bucket. |
| `STORAGE_REGION` / `S3_REGION` | Region. |
| `STORAGE_ACCESS_KEY` / `S3_ACCESS_KEY`, `STORAGE_SECRET_KEY` / `S3_SECRET_KEY` | Credentials. |
| `STORAGE_FORCE_HTTP` / `S3_FORCE_HTTP` | `true` for plain HTTP. |
| `STORAGE_USE_PATH_STYLE` / `S3_USE_PATH_STYLE` | `true` for path-style addressing (MinIO). |

Backups of VMs go to the destination set in the panel, which it sends with
every backup; they do not need these. The node page also lists
`MABURVM_MANAGED_DIR_ROOTS`, `MABURVM_MANAGED_LVM_VGS` and
`MABURVM_MANAGED_ZFS_DATASETS`; they have no effect in this release.

The agent does not need the panel's database or object storage settings
(`DB_*`) to start.

## 7. Updating an agent

From the panel: Settings, System, Version, **Update** next to the node
([admin guide §3.5](admin-guide.md#35-updating-agents)). By hand, with the
agent built into the panel image:

```bash
# On the panel host
docker compose -f docker-compose.production.yml --env-file .env.production \
  cp panel:/app/bin/linux/agent-amd64 ./agent-amd64
sha256sum agent-amd64

# Copy it to the node, then on the node
/tmp/agent-amd64 --version          # must print the panel's commit
cp /usr/local/bin/maburvm-agent /root/maburvm-agent.bak-$(date +%Y%m%d%H%M%S)
install -m 0755 /tmp/agent-amd64 /usr/local/bin/maburvm-agent
systemctl restart maburvm-agent
journalctl -u maburvm-agent -n 50
```

To go back, `install -m 0755` the backup over the binary and restart again.

## 8. After installing

1. In the panel, add a **storage pool** for the pool directory (Storage, Add
   pool) and mark it primary.
2. Add an **IP pool** for the node with its bridge and gateway (IP Pools).
3. Open the node's page and read the **host checks**. The same checks run on
   the node with `maburvm-agent --preflight [--pool DIR] [--bridge NAME]
   [--json]`, which exits 1 when one fails.
4. Create a throwaway VM, open its console, check its address answers, delete
   it.
5. Before putting customers on it: back up the throwaway VM and restore it, and
   if you have several nodes, move it to another node and back.

Optional, on the node:

- `net.ipv6.conf.<bridge>.proxy_ndp=1` when the upstream router treats your
  IPv6 pool as on-link instead of routing it to the node.
- `AGENT_ALLOWED_PANEL_IPS` and `AGENT_UPDATE_PUBKEY`, if you did not pass them
  to the installer.
