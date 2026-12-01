# Runbooks

What to do when something goes wrong. Each runbook says how the problem shows,
what to check, how to fix it and what to check afterwards. Commands on the
panel host run in the repository directory with:

```bash
DC="docker compose -f docker-compose.production.yml --env-file .env.production"
```

and database queries with `$DC exec postgres psql -U maburvm -d maburvm`
(use your `POSTGRES_USER` and `POSTGRES_DB`). Read before you write: run a
`SELECT` with the same `WHERE` first.

1. [Node down](#1-node-down)
2. [Restoring the panel from a backup](#2-restoring-the-panel-from-a-backup)
3. [Failed backups and broken backup chains](#3-failed-backups-and-broken-backup-chains)
4. [Failed move to another node](#4-failed-move-to-another-node)
5. [Storage pool full](#5-storage-pool-full)
6. [Abuse report about an address](#6-abuse-report-about-an-address)
7. [Lost access to the Owner account](#7-lost-access-to-the-owner-account)
8. [A VM that keeps crashing, or a guest agent that does not answer](#8-a-vm-that-keeps-crashing-or-a-guest-agent-that-does-not-answer)
9. [Shared pool not usable on a node](#9-shared-pool-not-usable-on-a-node)
10. [Attaching an existing Ceph cluster](#10-attaching-an-existing-ceph-cluster)
11. [Private network overlay between nodes](#11-private-network-overlay-between-nodes)
12. [Private networks across nodes](#12-private-networks-across-nodes)

## 1. Node down

**Shows as:** a "Node offline" or "Node not reporting" alert; the node offline
on the Nodes page; its VMs in "State unknown"; `maburvm_node_up` 0. Customers'
VMs may well still be running: the panel only knows it cannot reach the agent.

**Check, in order:**

1. **Is the host up?** Ping it and SSH to it from outside. If not, use your
   provider's console or IPMI. VMs the panel created are set to start with the
   host, and the agent restores their network rules and private networks after
   a reboot.
2. **Is the agent running?** On the node: `systemctl status maburvm-agent` and
   `journalctl -u maburvm-agent -n 200`. Also `systemctl status libvirtd` (or
   `virtqemud`) and `df -h /` (a full root filesystem stops libvirt and the
   agent).
3. **Can the panel reach it?** From the panel host: `nc -vz <node address>
   50051`. A firewall change on the node or in between, or a new outgoing
   address for the panel, breaks this.
4. **Does the agent accept the panel?** In the agent's log:
   - connections refused before TLS: the panel's outgoing address is not in
     `AGENT_ALLOWED_PANEL_IPS`. Add it in `/etc/maburvm-agent.env` and restart
     the agent;
   - unauthenticated calls: the token differs from the panel's (after
     **Regenerate token**, say). Put the token from the node's page in
     `AGENT_AUTH_TOKEN` and restart the agent;
   - in the panel's log (`$DC logs panel | grep -i 'fingerprint mismatch'`), a
     certificate that does not match the pinned one: the agent's
     `/var/lib/maburvm/agent-cert.pem` was lost or replaced. **Only if you know
     why** (the node was reinstalled, the directory was wiped), compare the
     node's fingerprint with the one the panel holds and clear the pin, so the
     panel trusts the new certificate on its next connection:

     ```bash
     # On the node
     openssl x509 -in /var/lib/maburvm/agent-cert.pem -outform der | sha256sum
     # On the panel host
     $DC exec postgres psql -U maburvm -d maburvm -c \
       "SELECT name, cert_fingerprint FROM nodes WHERE name = '<node>'"
     $DC exec postgres psql -U maburvm -d maburvm -c \
       "UPDATE nodes SET cert_fingerprint = '' WHERE name = '<node>'"
     ```

     A certificate that changed without a reason you know of is someone else
     answering on the node's address: do not clear the pin.
5. **Is the agent too old?** "Node not reporting" with the port open can be an
   agent older than the panel. Update it ([node-setup.md §7](node-setup.md#7-updating-an-agent)).

**When it is back:** the node turns active on the first answered check and the
alert closes after the settle time. Open a VM console, and look at the node's
host checks.

**When the node is gone, or will be for too long:**

Moves and drains need both nodes alive. Use **Recover VMs on other nodes** on
the node's page (`node:recover`;
[admin-guide.md §10.1](admin-guide.md#101-recovering-the-vms-of-a-node-that-went-down)).

1. **Make sure the node is off.** Power it off at the provider's console or
   IPMI, or cut it off from its storage and its VM network. A node that is only
   unreachable from the panel may still run its VMs; recovering one then runs
   it twice, which destroys a disk on shared storage and breaks the address of
   any VM. If you cannot make sure, do not recover.
2. For each VM choose a node. A VM on shared storage is defined on the other
   node on its own disks, with nothing lost. Any other VM is restored from its
   newest backup; what it wrote since is on the dead node only. A VM without
   either is listed with the reason.
3. A node in another site does not carry the VM's address pool: tick **Give it
   a new address**, and tell the customer. A VM in a private network or with
   several network cards is not recovered this way: use **Restore as new VM**
   from its backup (VM page, Backups).
4. Type the node's name and start. Each VM is a job on the card; a failed one
   says why and changed nothing unless it says the records already moved.

**"is open in a running VM":** the node is not down, or another node already
runs the VM. Stop and find out where it runs before anything else. One
exception: on an NFSv3 export the server keeps a dead client's locks until
that client comes back. If the node is certainly powered off, release its
locks on the NFS server (on Linux, `echo <node address> >
/proc/fs/nfsd/unlock_ip`), then recover again. With NFSv4 they expire by
themselves after the lease time, about 90 seconds.

**"a backup of the VM was under way ... and left <file>":** the node died in
the middle of a backup, while the VM wrote to a temporary overlay beside its
disk. On a member node, compare the two files' modification times. If the
overlay is the newer one it holds the VM's latest writes: commit it into the
disk with `qemu-img commit <overlay>`, then remove it. If the disk is newer
the backup had already finished: remove the overlay. Then recover again.

**"is built on ..., which is not in the shared pool":** the VM's disk is an
overlay on a backing image outside the pool, usually an older node's own
template copy. Another node would open a different file at that path. Recover
the VM from its backup onto a node that is not a member of the pool.

**"already has a definition of this VM, left from an earlier move":** the
chosen node still has the VM defined from a time it lived there. On that node,
`virsh undefine <vm id>` (never with `--remove-all-storage`), then recover
again.

**When a recovered-from node comes back:**

1. If you can reach its console first, keep the old copies from starting:
   unplug its VM network, or delete the recovered VMs' files from
   `/etc/libvirt/qemu/autostart/` before libvirt starts.
2. The panel tells the agent which VMs live elsewhere at the first answered
   check; from then on the node will not start them. An alert **"runs on
   <node> although it was recovered onto <node>"** means the old copy started
   before that. Decide which copy to keep; normally the recovered one. Power
   the old copy off from **Recovery leftovers** on the node's page (Remove,
   which offers to power it off), or with `virsh destroy <vm id>` on the node.
3. For a VM restored from a backup, copy what you still need off the old disk
   (the leftovers list shows its path), then **Remove** the old copy. For a VM
   on shared storage, Remove deletes only the old definition. Until the old
   copy is removed, the VM cannot be moved or recovered back onto that node.
4. An alert that the node **"may run VMs that were recovered elsewhere"** is
   an agent too old to be told: update it now
   ([node-setup.md §7](node-setup.md#7-updating-an-agent)), and check with
   `virsh list` that none of the VMs on the card runs there.

Do not define and start a VM on another node by hand while its old node might
still be running it.

## 2. Restoring the panel from a backup

**When:** the panel host is lost, its database is damaged, or you are
rehearsing (do it at least once a quarter, on a scratch machine).

You need a host with Docker and the Compose plugin, this repository at the
version that took the backup **or newer**, the backup file and the age private
key. The full procedure is [DEPLOYMENT.md §9.3](DEPLOYMENT.md#93-restore-onto-a-fresh-host);
in short:

```bash
rclone copy offsite:my-bucket/maburvm-panel/maburvm-panel-<time>.tar.age .
scripts/panel-restore.sh maburvm-panel-<time>.tar.age maburvm-backup.key
```

Then, before letting anyone in:

1. **Switch the old host off for good** if it may come back: two panels would
   drive the same nodes. Delete the age key from the new host.
2. **Move DNS and the TLS proxy** to the new host
   ([DEPLOYMENT.md §7](DEPLOYMENT.md#7-tls--reverse-proxy)).
3. **Let the new panel reach the nodes:** if its outgoing address changed, add
   it to `AGENT_ALLOWED_PANEL_IPS` on every node and restart each agent, and
   allow it on port 50051 in any firewall.
4. **Sign in with an account that has two-factor.** An accepted code proves
   `secrets.json` matches the database.
5. **Check every node comes online.** ISOs uploaded to the panel are not in
   its backups (the nodes keep their copies): upload any you will add to new
   nodes again from the ISOs page.
6. **Reconcile with the nodes.** The panel knows the fleet as it was at backup
   time, up to a day earlier. On each node compare `virsh list --all` with the
   panel's VMs: a VM created after the backup still runs but is unknown to the
   panel (and its address looks free; adopt it with the node's **Import**); a
   VM deleted since is listed but gone; changes since are back at their old
   values; jobs queued at backup time run again.
7. **Billing:** if the panel's address changed, update it in the billing system
   (for WHMCS, the server's hostname), and check Settings, System, API, Billing
   deliveries for events that failed while the panel was down.

**If `secrets.json` is lost** and only a database dump survives, the database
restores but nothing encrypted in it can be read. Then: every node needs a new
token (node page, **Regenerate token**, then `AGENT_AUTH_TOKEN` on the node);
every account with two-factor needs it reset (user page; your own with the
tool in [runbook 7](#7-lost-access-to-the-owner-account)); re-enter the mail
password, DNS provider key, billing secrets, captcha secret, backup destination
credentials and alert webhook; kept initial passwords are gone; everyone signs
in again.

## 3. Failed backups and broken backup chains

**Shows as:** a "Backup failed" alert and email to the owner; the VM failing or
stale on the **Backups** page; a restore that refuses with "an earlier backup of
its chain is failed" (or deleted).

**Check:**

1. The reason on the failed backup (VM page, Backups). A backup that will fail
   the same way again (no destination, refused credentials, missing VM or disk)
   is not retried.
2. **Test destination** (Settings, System, Backup) from the panel and the VM's
   node. A changed SFTP host key is refused on purpose: check with the provider
   before pasting the new one.
3. Room on the node. An export is written beside the source disk and needs the
   disk's size plus 20 GiB free; an incremental copy needs the disks' size plus
   the largest one. On the node: `df -h <pool path>` and
   `journalctl -u maburvm-agent | grep -i backup`.
4. For a chain, the note on each backup says why it was full or incremental.
   The panel never builds on a chain it cannot use: a deleted or failed parent,
   a changed destination, a move, replaced disks, a lost checkpoint (a VM that
   was powered off rather than shut down) or a chain at its longest all start a
   new one with a full backup.

**Fix:**

- Fix the cause (credentials, space, the mount on the node), then **take a
  backup by hand**: manual backups are always full, so this gives a restore
  point that depends on nothing else.
- A chain whose parent failed or whose file is missing in the destination
  cannot restore its later backups. Restore from a full backup or a newer chain
  instead, then delete the broken chain's backups, **newest first** (the panel
  refuses to delete a backup a kept one builds on).
- A delete that reports the file was not removed (the destination was
  unreachable) can be repeated once the destination answers.

**Afterwards:** restore the new full backup as a new VM on a test node, check it
boots, then delete the test VM.

## 4. Failed move to another node

**Shows as:** the move failed on the VM's Settings tab (status, phase, error),
a "Job failed" alert, or a drain report with VMs left behind and why.

**What a failed move leaves:** the VM on its original node, as it was; the
files it prepared on the destination removed. The VM changes node in the panel
only once it has been seen running on the destination.

**Check:**

1. The error on the move. "Needs an agent update" means one of the two agents
   is older: update it (VMs on logical volumes, or moving onto an LVM pool,
   need the current agent on both nodes). A refusal listed by **Check**
   (snapshots, an ISO, floating IPs, a NAT VM, no room, a CPU mismatch for a
   live move) needs that cause removed, or an offline move.
2. The job queue: a move interrupted by a panel restart is picked up by the
   next try and follows what the nodes are doing; let it finish.
3. On both nodes, `virsh list --all | grep <vm id>` and `virsh domstate
   <domain>`. Expected after a failure: running (or shut off) on the original
   node only.
4. Live moves need TCP 49152-49215 open between the nodes and SSH between them
   (`journalctl -u maburvm-agent` on both nodes names the connection that
   failed).

**Fix:**

- Retry the move once the cause is gone, or move it offline.
- **"<VM> moved, but its old copy on <node> was left"**: the VM runs on the
  destination and the panel shows it there; only the clean-up failed. On the
  old node, check the domain is shut off and not running anywhere else
  (`virsh domstate <domain>`), then `virsh undefine <domain>`; its old disk
  files and volumes then show under Storage, Orphaned disks, where they are
  deleted after a check. Never start the old copy: two copies
  of one VM with the same address corrupt each other's view of the network and
  the customer's data diverges.
  **If the VM's disks are in a shared pool, the files on the old node are the
  disks the VM is running on now.** Undefine only: never
  `virsh undefine --remove-all-storage`, and never delete the files by hand.
  The orphaned-disk list does not offer them.
- A VM defined on both nodes after an interrupted move: leave the running copy
  alone, `virsh autostart --disable <domain>` on the other, and let the move's
  job finish before removing anything.

## 5. Storage pool full

**Shows as:** a "Storage pool" alert (warning at the pool's level, critical at
the panel-wide level); VMs on the pool **paused** (a guest that cannot write is
paused by QEMU); new orders refused on that node; backups failing for lack of
room.

**Stop it getting worse:**

1. On the node's page, **Pause new VMs**.
2. Set the disk overcommit ratio (Settings, System, Quotas) above what the
   Storage page shows as allocated on the other pools but below this pool's
   figure, so no new disk lands here.

**Free space:**

- Storage, the pool, **Volumes**: volumes a deleted VM left behind are listed
  there; delete them.
- Storage, **Orphaned disks**: files and volumes in the node's pools that no VM
  uses (left by failed creates, restores, moves and removed VMs), deleted after
  a check.
- Move a disk to another pool of the node from its VM's page (Disks, Move),
  while the VM runs.
- When the agent's `TEMPLATE_CACHE_DIR` is on the same filesystem: set
  `TEMPLATE_CACHE_MAX_GB` in the agent's settings, or remove unused downloads
  under it by hand. Images you placed there yourself are yours to remove.
- Old snapshots of the VMs on the pool (each holds its changed blocks in the
  disk file).
- Move VMs to another pool or node ([admin guide §10](admin-guide.md#10-moving-vms-and-draining-nodes)).
- For an **LVM thin pool**, the metadata area fills independently of the data:
  the Storage page shows both. Extend the thin pool or its metadata with
  `lvextend` on the node.

**Resume the VMs:** on the node, `virsh list --all` shows them as `paused`;
`virsh resume <domain>` each once there is room, then check them from the panel.
Expect the guests to log disk errors; ask their owners to check their file
systems.

**Afterwards:** set each pool's alert level so the warning comes with time to
act, set the disk overcommit ratio, and keep an eye on the Storage page's
allocated figure.

A disk move that failed or was cancelled leaves the disk where it was; a copy
it had made shows under Orphaned disks. A VM whose offline disk copy is
running cannot be started until it ends: wait, or cancel the move on its page.

## 6. Abuse report about an address

**Shows as:** a report from an upstream provider, a blocklist, or IP
Reputation, naming an address and usually a time.

1. **Who held it then:** Abuse, **Who held an address**: the address and the
   time from the report (your local time). The answer lists every VM that held
   it then with its owner, newest first, including floating IPs and IPv6
   prefixes. The same lookup is `GET /api/v1/ip-history?address=...&at=...`.
2. **Is it still going on?** The Abuse page ranks guests by new connections
   and packets per second; a scanning or flooding VM is near the top, and its
   episodes on the timeline carry the readings. IP Reputation shows whether
   your addresses are listed.
3. **Stop it:** **Quarantine** the guest (Abuse page) to cut its traffic while
   it keeps running, so the owner can still reach it on the console;
   or suspend the VM (VM page) or the whole account (user page). For spam, block
   outbound mail on the VM (Firewall tab).
4. **Tell the owner** and keep the evidence: the history lookup, the report,
   and the audit log rows for the VM.
5. When cleaned, lift the quarantine (**Restore**, or **Release** on its
   timeline episode) and ask the reporter or blocklist to delist.

**A guest is under attack** (packets in far above the others, other guests on
the node slow): **Null-route** the attacked address from the Abuse page for a
while; the node drops traffic to it and lifts the null-route by itself when the
time is up. That protects the node, not the link into it: if the link is full,
ask your upstream to blackhole the address. To have the panel do this on its
own, set the inbound packets reading to Null-route in the Abuse policy. The
null-routes in force on a node are listed in `/etc/maburvm/nullroutes`.

**The address is a node's own address:** NAT VMs and port forwards share it.
For inbound abuse, the reported port identifies the VM: on the panel host,

```bash
$DC exec postgres psql -U maburvm -d maburvm -c "
  SELECT v.hostname, u.email, b.start_port, b.start_port + b.port_count - 1 AS end_port
  FROM nat_port_blocks b JOIN vms v ON v.id = b.vm_id JOIN users u ON u.id = v.user_id
  JOIN nodes n ON n.id = b.node_id
  WHERE n.name = '<node>' AND <port> BETWEEN b.start_port AND b.start_port + b.port_count - 1"
```

Outbound traffic from NAT VMs leaves from the node's address with any source
port; use the Abuse page's connection ranking for that node to find the VM.

## 7. Lost access to the Owner account

The Owner is the founding administrator. Other staff, Administrators included,
cannot change the Owner's password or two-factor from the panel, by design.

1. **Lost the authenticator only:** sign in with one of the backup codes shown
   when two-factor was turned on; each works once. Then turn two-factor off and
   on again under Profile to get a new device and new codes.
2. **Forgot the password:** **Forgot password** on the sign-in page, if
   outgoing mail works.
3. **Locked out after failed sign-ins:** wait the lockout time, or reset the
   password as above.
4. **None of that works:** reset the account on the panel host with
   `cmd/reset-admin-password`, which sets a new password, can turn two-factor
   off and lifts the sign-in lock. It is not in the panel image; build it from
   the repository at the panel's version and run it beside the database:

   ```bash
   docker run --rm -v "$PWD":/src -w /src -e CGO_ENABLED=0 golang:1.25 \
     go build -o reset-admin-password ./cmd/reset-admin-password
   NET=$(docker network ls --format '{{.Name}}' | grep '_data$')
   docker run --rm -it --network "$NET" -v "$PWD":/src:ro -w /src \
     -e DB_HOST=postgres -e DB_USER=maburvm -e DB_NAME=maburvm -e DB_SSL_MODE=disable \
     -e DB_PASSWORD_FILE=/src/deploy/secrets/postgres_password \
     -e MABURVM_DATA_DIR=/tmp/scratch \
     alpine:3.24 ./reset-admin-password --email owner@example.com --clear-2fa
   rm reset-admin-password
   ```

   It asks for the new password twice (at least 12 characters with upper and
   lower case, a digit and a symbol). `MABURVM_DATA_DIR` points at a throwaway
   directory so the tool never touches the panel's `secrets.json`.
5. **Locked out by the account's IP whitelist:** clear it in the database:

   ```bash
   $DC exec postgres psql -U maburvm -d maburvm -c \
     "UPDATE users SET ip_whitelist = '[]'::jsonb WHERE email = 'owner@example.com'"
   ```

**Afterwards:** sign in, turn two-factor on again and store the backup codes
away from the authenticator, look at the account's sign-in history and the
audit log for anything you did not do, and end sessions you do not recognise.
If you suspect the account was taken over rather than forgotten, change the
billing webhook key and secret, the metrics token and each node's agent token
too.

## 8. A VM that keeps crashing, or a guest agent that does not answer

**How it shows.** The alert *A VM keeps crashing*: a VM set to restart on crash
crashed twice within an hour (warning), or four times, after which its node
left it off (critical). Separately, a VM whose guest agent stops answering shows
its addresses from the node's DHCP leases and ARP table, and the agent's log
says nothing alarming: its status calls give the guest agent two seconds and
then leave it alone for one to fifteen minutes, so the panel's status, graphs
and transfer counters keep coming.

**Check.**

1. The VM's console: a kernel panic, a boot loop, out of memory.
2. On the node, `journalctl -u maburvm-agent | grep <vm id>` shows each
   restart ("crashed and was started again") and when it gave up.
3. `virsh domstate --reason <vm id>`: `shut off (crashed)` is a crash the
   agent sees; `shut off (destroyed)` is a stop, which it never restarts.
4. For a guest agent: `virsh qemu-agent-command <vm id> '{"execute":"guest-ping"}' --timeout 5`.

**Fix.** Repair the guest (rescue mode if it does not boot), then start it from
the panel: a VM the node gave up on stays off until someone starts it, and the
alert closes an hour after its last crash. To stop the restarts while you work
on it, clear **Restart on crash** under its Hardware (it takes effect at the
next power off and on; the node forgets the crashes at once). A hung guest
agent is the guest's: restart `qemu-guest-agent` inside it. A password reset
while it does not answer works with the VM stopped: it is then written onto the
disk.

**Afterwards.** The VM page shows it running, and the alert resolves.

## 9. Shared pool not usable on a node

**Shows as:** a critical "Shared pool <name> is not usable on <node>" alert;
the node marked **Not usable** on the pool's card on the Storage page, with the
reason; a move refused with "does not have the shared storage" or "not looking
at the same storage".

**What it means:** the node's path for the pool is not the shared storage
right now. Usually the mount is gone, and the path is an empty directory on
the node's own disk. The node writes nothing there while this lasts: new disks,
moves, backup restores, reinstalls and rescue onto the pool are refused on that
node. VMs already running there
keep their open disks only if the storage itself is still reachable; a VM
whose storage is gone is paused or fails I/O.

**Check, on the node:**

1. `findmnt <path>` (for an NFS pool the path is
   `/var/lib/maburvm/pools/<pool id>`, shown on the card). Nothing printed
   means it is not mounted.
2. For an NFS pool: `systemctl status 'var-lib-maburvm-pools-*.mount'` and
   `journalctl -u '<that unit>'` name the mount error; `showmount -e <server>`
   and a ping tell whether the server is reachable.
3. `ls -la <path>/.maburvm-shared-pool`: the marker file must be there and
   hold the pool's id. If the storage is mounted but the marker is missing,
   someone removed it; `cat` it on a healthy member and write the same content
   back.

**Fix:** bring the mount back (`systemctl start '<unit>'` for an NFS pool, your
own mount otherwise). The node reports the pool usable again within a minute
and the alert closes; **Check now** on the card confirms every node sees the
same storage. If files were written into the empty directory while it was
unmounted (by hand; the agent refuses to), move them away before mounting, or
the mount hides them.

**Do not** remove and re-add the node to "reset" it while VMs on it have disks
in the pool: removal is refused for that reason.

## 10. Attaching an existing Ceph cluster

MaburVM attaches to a Ceph cluster you already run and manage. It is a
client: it reads the cluster's health and capacity and uses RBD pools you
name. It is opt-in per cluster and per node; installs without Ceph are not
affected.

VM disks can then be placed in those RBD pools; what works on such a VM and
what is refused is in 10.7 and in the admin guide, section 4.8.

**What MaburVM does not do.** It does not bootstrap a cluster (there is no
cephadm wizard), add or remove monitors or OSDs, create pools or placement
groups, change CRUSH rules, create users or change their caps, repair a
degraded cluster, or upgrade Ceph. `HEALTH_WARN` and `HEALTH_ERR` are shown
and alerted; fixing them is the cluster administrator's work.

### 10.1 What the cluster must provide

| Need | Detail |
|---|---|
| Version | Nautilus (14.2) or later. Only `ceph status`, `ceph df`, `rbd`, `qemu-img` and libvirt's RBD network disks are used. Luminous (12.2) answers too, without namespaces. Install a `ceph-common` on the nodes that is close to the cluster's release. A pool with a namespace also needs QEMU 5.0 and libvirt 6.8 or later on the nodes. |
| A dedicated RBD pool | One pool for MaburVM's images (or a namespace in a pool), with the `rbd` application enabled. Do not share it with images other systems manage. |
| A cephx user | A user of its own with the `rbd` profile on that pool. Never the admin key. |
| Network | Every node the cluster is enabled on reaches all monitors (TCP 3300, and 6789 for the older protocol) and all OSDs (TCP 6800-7300) on the cluster's public network. Ceph expects LAN latency: enable a cluster only on nodes in its own site. |
| RBD features | Leave the default set on new images: `layering`, `exclusive-lock`, `object-map`, `fast-diff`, `deep-flatten`. `exclusive-lock` lets one client write an image at a time and is needed by `object-map` and `fast-diff`, which make usage, snapshot and copy operations fast. The `rbd` profile on the monitors allows a client to blocklist a dead lock holder, which taking over its lock needs: recovering a VM from a failed node depends on it (10.8). |
| Time | Clocks in sync between nodes and monitors (cephx tickets expire). |

### 10.2 Prepare the cluster

On a host with the cluster's admin keyring:

```bash
# A pool for VM images, with the rbd application enabled. Add a placement
# group count after the name on releases that ask for one.
ceph osd pool create maburvm-vms
rbd pool init maburvm-vms

# Optional: a namespace, to keep these images apart inside a shared pool.
rbd namespace create --pool maburvm-vms --namespace panel

# A user that can use only this pool.
ceph auth get-or-create client.maburvm \
  mon 'profile rbd' \
  osd 'profile rbd pool=maburvm-vms' \
  mgr 'profile rbd pool=maburvm-vms'
# With a namespace: osd 'profile rbd pool=maburvm-vms namespace=panel'

# What to type into the panel:
ceph mon dump                           # the monitors: use each one's address
ceph auth get-key client.maburvm; echo  # the key
ceph fsid                               # optional, pins the cluster
```

If your cluster overrides the default image features, set them back for this
client: `ceph config set client.maburvm rbd_default_features 61`.

The `rbd` profile on the monitors lets the client read the cluster's status
and usage (`ceph status`, `ceph df`), which is where the panel's health and
capacity figures come from. A client that may not read usage still works;
capacity then shows as not reported.

### 10.3 Prepare each node

```bash
# Debian, Ubuntu
apt install ceph-common qemu-block-extra
# RHEL family
dnf install ceph-common qemu-kvm-block-rbd
```

Then open the node's page, **Host checks**, **Check now**: "Ceph client",
"QEMU RBD driver" and "libvirt secrets" must no longer say "Optional, not
installed". Check the network from the node: `nc -vz <monitor> 3300` (or
`6789`) for each monitor.

A node that will hold VMs on RBD also needs free room in its template cache
directory (`/var/lib/libvirt/templates`, or `TEMPLATE_CACHE_DIR`): a new or
reinstalled disk is prepared there as a file before it is imported, and a
backup's compressed copy waits there to be uploaded. Allow the size of your
largest template plus the largest disk you back up.

The node needs nothing in `/etc/ceph`. MaburVM keeps its own conf and keyring
under `/var/lib/maburvm/ceph/<cluster id>/` and never reads or writes
`/etc/ceph`, so a node that is also a Ceph host keeps its own configuration.

### 10.4 Register in the panel

1. **Storage, Add Ceph cluster**: name, monitor addresses separated by
   commas, client id (`maburvm`, without `client.`), the key, and optionally
   the fsid. Nothing happens on any node yet.
2. On the cluster's card, **Enable** on each node that reaches the cluster.
   The node writes the conf and keyring, defines the libvirt secret, and reads
   the cluster's fsid and health. The first node's fsid is recorded; a later
   node that reports another is refused.
3. **Add shared pool**, kind **RBD pool of a Ceph cluster**: choose the
   cluster and type the pool (`maburvm-vms`) and the namespace if you made
   one. Every node the cluster is enabled on must be able to list the pool's
   images; a pool none can list is refused with the reason.
4. Check the card: health, raw capacity, the pool's use, and "Reaches the
   cluster" on every node.

### 10.5 When a node cannot use the cluster

**Shows as:** a critical "Node <node> cannot use Ceph cluster <name>" or
"Shared pool <name> is not usable on <node>" alert, and the reason on the
cluster's card.

Run the agent's own check by hand on the node (it uses the same files):

```bash
D=/var/lib/maburvm/ceph/<cluster id>
ceph --conf $D/ceph.conf --keyring $D/keyring --id maburvm --connect-timeout 10 status
rbd  --conf $D/ceph.conf --keyring $D/keyring --id maburvm ls --pool maburvm-vms
virsh secret-list          # the cluster's id, usage ceph maburvm-ceph-<id>
```

| Reason shown | Usual cause and fix |
|---|---|
| "did not answer ... within 12s" | The node does not reach the monitors or the OSDs: routing, a firewall, a monitor address that changed. Fix the network, or **Edit** the cluster with the new monitor addresses. |
| "ceph is not installed" | Install `ceph-common` (10.3). |
| `ceph: Error EACCES: access denied` | The user's monitor caps do not allow reading the cluster's status. Give it `mon 'profile rbd'` (10.2). |
| `rbd: ... (1) Operation not permitted` or `(13) Permission denied` | The user's caps do not cover the pool or namespace. Fix them with `ceph auth caps`, then **Check now**. |
| `rbd: error opening pool ...: (2) No such file or directory` | The pool was renamed or removed on the cluster. |
| "reaches another cluster (fsid ...)" | The node's monitors belong to a different cluster. Correct the monitor list; never mix clusters under one record. |
| "no longer holds the cluster's secret" | libvirt's secret was removed. **Check now** on the card defines it again. |
| Authentication errors after a key rotation | **Edit** the cluster and paste the new key. Each node proves it before replacing the old one. |
| "needs an agent update" | Update the node's agent (Settings, System). |

VMs already running keep their open disks while the cluster itself is
reachable from QEMU. The panel changes nothing on a node while it shows a
problem; it only reports.

**`HEALTH_ERR`** is the cluster's own state, read through whichever node
answered last. Look at the checks listed on the card and repair the cluster
with its own tools; the alert closes when the cluster leaves `HEALTH_ERR`.

### 10.6 Detaching

In this order: move or delete the VMs with disks on the cluster; delete the
RBD pools on the Storage page (records only, images stay); **Disable** the
cluster on each node (removes the conf, keyring and libvirt secret there;
refused while a VM on the node still uses the cluster); then unregister the
cluster. Afterwards remove the cephx user on the cluster with
`ceph auth del client.maburvm` if nothing else uses it.

### 10.7 VM disks on an RBD pool

A pool takes VMs only where you choose it: **Use for new VMs** on a node's
row of the pool's card, a storage tier on the pool, or the pool named when a
VM is created. Try the first VM on a pool with a throwaway VM.

What the node does, with the commands to look at it by hand
(`R="--conf $D/ceph.conf --keyring $D/keyring --id maburvm"` as in 10.5):

| Operation | On the cluster | Look |
|---|---|---|
| Create | The disk is built as a file in the template cache directory, imported as `maburvm-<vm id>-vda.new` with `qemu-img convert`, grown to the plan's size and renamed to `maburvm-<vm id>-vda`. An image of that name already there is refused, never replaced. | `rbd $R ls --pool maburvm-vms`, `rbd $R info maburvm-vms/maburvm-<vm id>-vda` |
| Data disk | `maburvm-<vm id>-d<tag>`, created empty. | |
| Snapshot | `mvm-<name>` on each of the VM's images. | `rbd $R snap ls maburvm-vms/<image>` |
| Backup | `maburvm-backup` on each image while the copy is read, then removed. One left by an agent that stopped is removed by the next backup. | |
| Reinstall, restore | A second image `<image>.new` is written, the image is renamed `<image>.old`, the new one takes its name, and `.old` is removed with its snapshots. | |
| Delete | `rbd snap purge`, `rbd rm`, only once `rbd status` lists no watcher. A VM just powered off is still listed for about 30 seconds and is waited for, up to 45; an image still open then is kept. | `rbd $R status maburvm-vms/<image>` |

**Refused, with the reason shown:** a snapshot with the memory of a running
VM; an incremental backup (a full one is made instead); moving a disk to or
from an RBD pool; moving a VM to a node without the pool; cloning a VM whose
disks are on RBD; a password reset or a router's change written to the disk
while the VM is stopped; volumes that belong to no VM; a data disk on a
different kind of storage than the VM's system disk.

**An image is left behind.** A delete keeps an image another client has open
and says so in the delete's record ("RBD image(s) kept in the Ceph pool").
The panel does not list images in a pool. Once you know nothing uses it
(`rbd status` shows no watcher, and no VM in the panel has that id):

```bash
rbd $R snap purge maburvm-vms/maburvm-<vm id>-vda
rbd $R rm maburvm-vms/maburvm-<vm id>-vda
```

The same goes for `*.new` and `*.old` images: they are left only by an agent
that stopped in the middle of a create, reinstall or restore. If an image
exists only as `<image>.old`, it is the VM's whole disk and the next
reinstall or restore puts it back; to do it by hand, `rbd rename` it to its
name without `.old`.

**"The RBD image ... exists already" on create.** A VM with the same id
already has a disk in the pool: a create that died after the import, or a VM
being restored from a backup into the pool its old disks are still in.
Remove the image as above if it is debris; otherwise recover the VM on its
own disks instead (10.8).

**A VM does not start, "secret not found" or "error connecting".** libvirt
lost the cluster's secret, or QEMU on the node cannot reach the monitors or
lacks the RBD driver. **Check now** on the cluster's card defines the secret
again and names the problem; see 10.3 for the driver.

### 10.8 Recovering VMs on RBD from a failed node

Section 1 applies. A VM whose disks are all on RBD is recovered on its own
disks ("shared" in the plan) onto any node that has the pool online. Before
the new node defines the VM it:

1. breaks every lock the failed node's QEMU holds on the VM's images
   (`rbd lock rm`), which first puts that client on the cluster's blocklist;
2. puts any client that still has an image open without a lock on the
   blocklist (`ceph osd blocklist add`).

A VM still running on the failed node (the node was cut off from the panel
but not from Ceph) then gets I/O errors and cannot write the disk the new
node is about to use. Both steps need `mon 'profile rbd'` on the cephx user.
If the cluster refuses, the VM is **not** defined, and the recovery says so:
fix the caps (`ceph auth caps client.maburvm mon 'profile rbd' ...`) and run
it again.

A blocklist covers the QEMU that was running, not one started later. So a VM
on RBD is never started by libvirt at boot (its libvirt autostart stays off;
the agent keeps the flag in `rbd-autostart.json` in its data directory). After
a boot the agent starts those VMs itself, and every start of a stopped VM on
RBD (Start, Restart, a crash restart) is refused while any client has one of
its images open, naming the client: a VM recovered elsewhere and running there
is never started a second time on the returned node.

A blocklist entry expires (one hour by default,
`mon_osd_blocklist_default_expire`). Before the failed node is brought back
onto the network, power it off or make sure its VMs are not running: when it
returns, the panel tells its agent which VMs live elsewhere and the agent
never starts them, but a QEMU that kept running through the outage is not
stopped by the panel (section 1, "When a recovered-from node comes back").

The VM's cloud-init disc was a file on the failed node. For a VM made from a
template the new node writes it again with the same instance id and the VM's
addresses, so cloud-init treats the system as the one it already set up. A VM
installed from an ISO never had one and gets none. Snapshots are RBD
snapshots of the images and are kept.

To see what holds an image: `rbd $R lock ls maburvm-vms/<image>`,
`rbd $R status maburvm-vms/<image>`, and `ceph osd blocklist ls` with the
cluster's admin key.

## 11. Private network overlay between nodes

The overlay is a WireGuard mesh between the nodes staff enable it on (admin
guide, section 5.4a). This runbook sets it up on two nodes, proves it with
throwaway VMs, and says what to do when a link is down. Nothing here touches
a node the overlay is not enabled on, and on an enabled node only the
interface `mvw0`, its /32 routes and the chains `MABURVM-OVERLAY-IN`,
`MABURVM-OVERLAY-FWD`, `MABURVM-OVERLAY-PRE`, `MABURVM-OVERLAY-OUT` and
`MABURVM-OVERLAY-LOCAL` are created. Putting a private network on both nodes
is [section 12](#12-private-networks-across-nodes).

Below, **A** and **B** are the two nodes, `A_PUB` and `B_PUB` their endpoint
addresses, and the default range and port are used (A gets `100.96.0.1`, B
`100.96.0.2`, UDP 51820). Commands run as root on the node named.

### 11.1 Before enabling

1. Update the agent on both nodes (Settings, System), one node at a time. A
   node that was not updated shows "Needs an agent update" and is refused.
2. On both nodes: `apt install wireguard-tools` (`dnf install
   wireguard-tools` on the RHEL family). Run **Check now** under Host checks
   on each node's page; "WireGuard" and "VXLAN" must pass without the word
   "Optional".
3. Open UDP 51820 between `A_PUB` and `B_PUB`, both directions, on any
   firewall outside the nodes. Nothing else on either node may receive UDP
   51820: `ss -ulnp | grep 51820` prints nothing, and
   `iptables -t nat -S | grep -- '--dport 51820'` shows no forward to a VM
   (the panel refuses to enable the overlay on a port a forward or NAT port
   block holds, and keeps forwards off it afterwards).
4. Make sure the range is free: on both nodes
   `ip -4 route show | grep -E '^100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\.'`
   and `ip -4 addr show | grep 'inet 100\.'` should print nothing that
   overlaps `100.96.0.0/24`. If they do, set another range first (node page,
   while no node is enabled).
5. Save what each node looks like now, to compare afterwards:

   ```bash
   mkdir -p /root/overlay-test && cd /root/overlay-test
   ip -4 addr show > addr.before; ip -4 route show > route.before
   ip rule show > rule.before; iptables-save | grep -v '^#' | sed 's/\[[0-9:]*\]//' > ipt.before
   ```

### 11.2 Enable and prove the link

1. On A's page, Private network overlay, **Enable on this node**. Expect "In
   the mesh", overlay address `100.96.0.1`, and "No other node is enabled
   yet". On A:

   ```bash
   ip -4 addr show dev mvw0        # inet 100.96.0.1/32
   wg show mvw0                    # listening port 51820, no peers
   ls -l /var/lib/maburvm/overlay  # private.key is -rw------- root
   journalctl -u maburvm-agent -n 50 | grep -ci 'privatekey\|private.key = '   # 0
   ```

   B must be untouched: `ip link show mvw0` fails there.
2. On B's page, **Enable on this node**. Within half a minute on both nodes:

   ```bash
   wg show mvw0                    # one peer, "latest handshake: N seconds ago", allowed ips <peer>/32
   ip -4 route show dev mvw0       # exactly one line: the other node's overlay address
   ```

   From A: `ping -c 3 100.96.0.2`. From B: `ping -c 3 100.96.0.1`. Both
   answer, unless a node's own `INPUT` drops ICMP: then the handshake and
   `wg show mvw0 transfer` growing on both sides are the proof. `tcpdump -ni <uplink> udp port 51820 -c 5` on either node shows
   only WireGuard packets between `A_PUB` and `B_PUB`.
3. Both pages show the link **Up** with a recent handshake after **Check
   now**.
4. Nothing else changed. On each node:

   ```bash
   cd /root/overlay-test
   ip -4 addr show > addr.after; ip -4 route show > route.after
   ip rule show > rule.after; iptables-save | grep -v '^#' | sed 's/\[[0-9:]*\]//' > ipt.after
   diff addr.before addr.after; diff route.before route.after; diff rule.before rule.after; diff ipt.before ipt.after
   ```

   The only differences: `mvw0` and its address; one route
   `100.96.0.x dev mvw0 scope link`; in the mangle table the chains
   `MABURVM-OVERLAY-FWD`, `MABURVM-OVERLAY-PRE`, `MABURVM-OVERLAY-OUT` and
   `MABURVM-OVERLAY-LOCAL` with their jumps at the top of `FORWARD`,
   `PREROUTING`, `OUTPUT` and `INPUT`; and, only on
   a node whose `INPUT` filters, in the filter table `MABURVM-OVERLAY-IN`
   with one accept for the other node's address, one for VXLAN (UDP 4789)
   arriving on `mvw0`, and its jump at the top of `INPUT`. No default route, no change to a bridge, a
   VPC namespace or a VM's rules. `rule` shows no difference.

### 11.3 Guests cannot use the overlay (throwaway VM)

1. Create a throwaway VM on A in a private network (or on a NAT plan), log in
   on its console.
2. From the VM: `ping -c 3 1.1.1.1` answers (its internet is as before), and
   `ping -c 3 -W 2 100.96.0.2` (the other node) and `ping -c 3 -W 2
   100.96.0.1` (its own node) both get **no** answer.
3. On A, `iptables -t mangle -vnL MABURVM-OVERLAY-LOCAL` shows the packet
   counter of the `-d 100.96.0.0/24` rule grown by the pings to A's own
   address, `iptables -t mangle -vnL MABURVM-OVERLAY-FWD` the `-o mvw0` rule
   grown by the pings to the other node, and A's own `ping -c 1 100.96.0.1`
   still answers (it goes over `lo`).
4. Bridged VMs are untouched: `iptables -t mangle -vnL MABURVM-OVERLAY-PRE`
   counts nothing but packets on `mvw0`.
5. Delete the throwaway VM.

### 11.4 It puts itself back

On A, with the link up (each step restores within five minutes, the agent's
check interval; `journalctl -u maburvm-agent -f` shows the line):

```bash
iptables -t mangle -F MABURVM-OVERLAY-FWD  # back: "private network overlay: put back forward guard"
iptables -t mangle -F MABURVM-OVERLAY-PRE  # back: "... inbound guard"
iptables -t mangle -F MABURVM-OVERLAY-OUT  # back: "... outbound guard"
iptables -t mangle -F MABURVM-OVERLAY-LOCAL  # back: "... VXLAN guard"
ip route del 100.96.0.2 dev mvw0         # back: "... route to 100.96.0.2"
ip link del mvw0                         # back: interface, address, route; handshake resumes
systemctl restart maburvm-agent          # mvw0 stays up throughout; wg show keeps its handshake
```

After a reboot of the node (do not reboot a production node for this; check
at its next planned reboot) `mvw0` and its peers are back before the agent
serves, with the panel reachable or not.

### 11.5 The alert

1. On B, drop the port by hand, in the raw table (a drop in `INPUT` would
   be answered by the agent's own accept at its next check):
   `iptables -t raw -I PREROUTING -p udp --dport 51820 -m comment --comment overlay-test -j DROP`
2. After about seven minutes (five without a handshake, then the panel's
   next checks) the link shows **Down** on both pages and Alerts lists "Nodes
   A and B have lost their private network link".
3. Remove the rule:
   `iptables -t raw -D PREROUTING -p udp --dport 51820 -m comment --comment overlay-test -j DROP`
   The handshake resumes within half a minute, the link shows **Up**, and
   the alert closes after the settle time (ten minutes by default).

### 11.6 When a link is Down

Work from one node of the pair, then the other:

1. `wg show mvw0`: is the peer listed, with the endpoint you expect? "latest
   handshake" missing or old means packets are not getting through or the
   keys do not match. A peer that is not listed: press **Check now**; the
   panel sends the list again.
2. Reachability: `tcpdump -ni <uplink> udp port 51820` on both nodes. Packets
   leaving one and not arriving at the other is a firewall or route between
   the sites. Arriving but unanswered: `iptables -vnL INPUT | head` and
   `iptables -vnL MABURVM-OVERLAY-IN` on the receiving node (the chain exists
   only where `INPUT` can drop); an nftables
   table of your own (`nft list ruleset | grep -n 51820`) is not managed by
   the agent.
3. A node behind NAT, or reached by the panel on another network than the
   nodes use between them: set its **Endpoint address** on its page.
4. Keys: the public key on each node's page must be the one `wg show mvw0`
   prints as `public key` on that node, and as `peer` on the other. If a
   node's data directory was restored or wiped, **Check now** rebuilds its
   end with a new key and the others follow at their next check.
5. "Needs attention" with a note about a route or address overlapping the
   range: something on that node now uses the range. Remove it, or disable
   the overlay everywhere and set another range.
6. Large packets stall while pings work: the path carries less than 1500
   bytes. Set `MABURVM_OVERLAY_MTU` on both nodes
   ([node-setup.md §6](node-setup.md#6-agent-settings-reference)).

### 11.7 Taking it off

Disable it on each node's page. Check on the node:

```bash
ip link show mvw0                          # Device "mvw0" does not exist.
iptables-save | grep -c MABURVM-OVERLAY    # 0
ls /var/lib/maburvm/overlay                # No such file or directory
```

and the comparison from 11.2 step 4 now shows no difference. A node that
does not answer is refused; **Take it out without the node** makes the
others drop it. When that node is back, enable and disable the overlay on it
once to remove what it still has, or remove it by hand: `ip link del mvw0`,
delete the five chains (`iptables -t mangle -D FORWARD -j
MABURVM-OVERLAY-FWD; iptables -t mangle -F MABURVM-OVERLAY-FWD; iptables -t
mangle -X MABURVM-OVERLAY-FWD`, the same with `PREROUTING` and
`MABURVM-OVERLAY-PRE`, `OUTPUT` and `MABURVM-OVERLAY-OUT`, `INPUT` and
`MABURVM-OVERLAY-LOCAL`, and without `-t mangle` for `INPUT` and
`MABURVM-OVERLAY-IN`), and
`rm -r /var/lib/maburvm/overlay`. Rolling the
panel back past migration 096 is refused while the overlay is enabled on a
node. Disabling is refused while a private network uses the node to reach
another (section 12): move or delete those VMs first.

Only VXLAN (UDP 4789) and ICMP are taken from another node over `mvw0`; a
TCP test between two overlay addresses (`iperf3`, `ssh`) is dropped by
`MABURVM-OVERLAY-PRE` and is not a fault.

## 12. Private networks across nodes

A private network (VPC) may have VMs on any node the overlay is enabled on
(admin guide, section 5.4b). This runbook puts one on two nodes with
throwaway VMs and proves each property. Do section 11 first: the overlay
must be enabled on both nodes with the link **Up**.

Nothing here touches an existing VM, private network, bridge, route or
firewall rule. A private network changes on a node only when a VM of it is
placed on a second node.

Below, **A** is the node the test network is created on and **B** the other;
`A_PUB`, `B_PUB` are their public addresses and `100.96.0.1`, `100.96.0.2`
their overlay addresses. Use a test customer account (**T1**) and a second
one (**T2**) for the isolation test. Commands run as root on the node named,
or in the guest named.

### 12.1 Before

1. Both agents and the panel are on the release with this feature. On each
   node's page, Host checks, **Check now**: "VXLAN" passes without the word
   "Optional" (it needs the `vxlan`, `sch_ingress` and `cls_flower` modules
   and `ip`, `bridge` and `tc`).
2. Save what each node looks like now:

   ```bash
   mkdir -p /root/vpc-test && cd /root/vpc-test
   ip -o link show | awk -F': ' '{print $2}' | sort > link.before
   ip netns list | awk '{print $1}' | sort > netns.before
   iptables-save | grep -v '^#' | sed 's/\[[0-9:]*\]//' > ipt.before
   ebtables-save 2>/dev/null | grep -v '^#' > ebt.before
   pgrep -af dnsmasq | sort > dnsmasq.before
   ```

### 12.2 One network, two nodes

1. As T1 create the private network `span-test`, `10.77.0.0/24`, in A's
   region. Order the VM **a1** into it with no node chosen: it lands on A,
   as always. On A, note the network's short id (`ID` below):

   ```bash
   ip netns list | grep mvpc-          # mvpc-<ID>
   ip -o link show | grep -c mvx       # 0: nothing spans yet
   ```

   On B nothing of it exists: `ip link show mvb<ID>` fails.
2. Create **b1** in the same network on node B. As staff: New VM, choose
   node B; the pool `vpc-...` of `span-test` is now offered there. (A
   customer does it by ordering in B's region.) The VM reaches Running.
3. On **both** nodes:

   ```bash
   ip -d link show mvx<ID>
   #   mtu 1500 ... master mvb<ID> ... vxlan id 4096 local 100.96.0.<own> ... dstport 4789 nolearning
   bridge fdb show dev mvx<ID> | grep dst
   #   00:00:00:00:00:00 dst 100.96.0.<other> via mvw0 self permanent
   #   <MAC of the VM on the other node> dst 100.96.0.<other> via mvw0 self permanent
   tc filter show dev mvx<ID> egress | grep -c 'pref .* flower.*handle'    # 6
   tc filter show dev mvx<ID> ingress | grep -c 'pref .* flower.*handle'   # 6
   ip netns exec mvpc-<ID> cat /sys/class/net/eth-int/address              # the same MAC on A and on B
   ```

   No entry may name anything but an overlay address and `via mvw0`.
4. The private network's page shows both nodes with one VM each and
   **MTU 1370**.
5. The interface is built once and then left alone. A few minutes later on
   both nodes, `journalctl -u maburvm-agent | grep -c 'VPCLink.*links
   bridge'` still prints 1, and `ip -s link show mvx<ID>` shows counters
   that kept growing (an interface made again every minute would start
   from zero each time; if you see that, stop and report it).

### 12.3 Reachability, and where the packets travel

1. From a1: `ping -c 5 <b1>`. From b1: `ping -c 5 <a1>`. Both answer.
2. While a ping runs, on A:

   ```bash
   tcpdump -ni mvw0 udp port 4789 -c 4        # VXLAN, between 100.96.0.1 and 100.96.0.2
   timeout 10 tcpdump -ni <uplink> udp port 4789   # 0 packets: never on the public interface
   tcpdump -ni <uplink> udp port 51820 -c 4   # WireGuard between A_PUB and B_PUB
   ```

3. Each guest uses its own node's gateway. In a1 and in b1:

   ```bash
   ping -c 3 10.77.0.1
   ip neigh show 10.77.0.1       # the same gateway MAC in both guests (12.2 step 3)
   curl -s https://ifconfig.me   # a1: A's address; b1: B's address
   traceroute -n -m 3 1.1.1.1    # first hop 10.77.0.1, then that node's own upstream
   ```

4. The gateway and DHCP do not cross. On A, while b1 runs `ping 10.77.0.1`
   and then renews its lease (`networkctl renew eth0`, or `dhclient -v eth0`):

   ```bash
   timeout 20 tcpdump -eni mvx<ID> 'arp host 10.77.0.1 or port 67 or port 68'   # 0 packets
   ```

   and on B `tc -s filter show dev mvx<ID> egress` shows the packet counters
   of filters 3 (ARP for the gateway) and 5 or 6 (DHCP) growing: dropped
   there, before the tunnel. b1 gets its lease from B.

### 12.4 MTU

b1 was created after the network spanned; a1 before.

1. In b1: `ip link show eth0` says `mtu 1370`.

   ```bash
   ping -c 3 -M do -s 1342 <a1>    # answers: 1342 + 28 = 1370
   ping -c 3 -M do -s 1343 <a1>    # refused locally: "message too long, mtu=1370"
   ```

2. In a1 (still at 1500):

   ```bash
   ping -c 3 -M do -s 1342 <b1>    # answers
   ping -c 3 -s 1472 <b1>          # answers: carried between the nodes in two pieces
   ping -c 3 -M do -s 1472 <b1>
   ```

   The last one must never be lost silently. On kernel 5.9 or later the node
   answers "Frag needed and DF set (mtu = 1370)" and `ip route get <b1>` in
   a1 then shows `mtu 1370`; on an older kernel the ping answers (carried in
   two pieces). Run it for ten seconds: no run of plain timeouts.
3. `tracepath -n <b1>` from a1 ends with `pmtu 1370` (kernel 5.9 or later).
4. Lower a1's MTU the way a customer would: reboot it (DHCP guests), or
   `ip link set dev eth0 mtu 1370`. Then step 1 holds in a1 too.

### 12.5 Throughput

In b1 `iperf3 -s`; in a1 `iperf3 -c <b1> -t 20`, then `-R`. Note both
figures, and `top` on both nodes meanwhile (WireGuard's `kworker` threads).
Repeat before step 12.4.4 and after it: a guest at 1500 is slower for bulk
transfers to the other node than one at 1370. Compare with the same test
between the nodes' public addresses to see what the path itself gives.

### 12.6 Another customer with the same subnet

1. As T2 create `span-other` with the **same** `10.77.0.0/24` in A's region,
   and a VM **o1** in it on B (its short id is `OID`). Create **o2** in it on
   A, so that it spans too.
2. On both nodes: `ip -d link show mvx<OID>` shows `vxlan id 4097` and
   `master mvb<OID>`: another id, another bridge. `bridge fdb show dev
   mvx<OID> | grep dst` lists o1's or o2's MAC only, never a1's or b1's, and
   `bridge fdb show dev mvx<ID> | grep dst` never o1's or o2's.
3. o1 and o2 reach each other. From o1 and o2, ping the addresses of a1 and
   b1 that their own network does not use: no answer, and `ip neigh` shows
   them `FAILED`. Where an address exists in both networks, the answer comes
   from the customer's own VM: `arping -c 3 -I eth0 <address>` in b1 gets
   replies from one MAC only, a1's.
4. Guests cannot reach the overlay: from b1 and from o1,
   `ping -c 2 -W 2 100.96.0.1` and `ping -c 2 -W 2 100.96.0.2` get no
   answer. Nor can a network's router: on B
   `ip netns exec mvpc-<ID> ping -c 2 -W 2 100.96.0.1` gets none.
5. VXLAN from outside the overlay is refused. From A:
   `echo x | nc -u -w 1 B_PUB 4789`. On B
   `iptables -t mangle -vnL MABURVM-OVERLAY-LOCAL` shows the DROP rule's
   counter grown by one.
6. Neither network's pool is ever picked by itself. As staff, on o1's page
   add an IPv4 address without choosing a pool (or grant an IP request of
   T2's for o1): the address comes from a public pool of B, never from
   `10.77.0.0/24`, and o1 gets no card on `mvb<ID>`. Release it again.

### 12.7 It puts itself back

On B, with a ping from a1 to b1 running:

```bash
systemctl restart maburvm-agent    # the ping loses nothing; mvx<ID> is not remade
ip link del mvx<ID>                # back within about a minute (the panel's next pass), at the latest
                                   # five (the agent's own check), with filters and entries
tc qdisc del dev mvx<ID> clsact    # the interface is made again from nothing, filters first
bridge fdb del 00:00:00:00:00:00 dev mvx<ID>   # the entry is back
iptables -t mangle -F MABURVM-OVERLAY-LOCAL    # the VXLAN guard is back as the link is next checked (a minute, at most five)
```

After each, repeat 12.2 step 3 on B. `journalctl -u maburvm-agent | grep
VPCLink` shows the rebuild.

A reboot of the node (do not reboot a production node for this; check at its
next planned reboot): bridge, namespace, VXLAN interface, entries and
filters are back before the agent serves, with the panel reachable or not;
the network's VMs set to autostart are started; b1 answers a1 again.

### 12.8 Moving a VM across

1. b1's page, Move, destination A, **Check**: it can move, with the note
   that the network has VMs on more than one node. Move it live. The ping
   from a1 loses a few seconds at most.
2. Now no VM of `span-test` is on B. Within about three minutes, on B:
   `ip link show mvx<ID>`, `ip link show mvb<ID>` and
   `ip netns list | grep mvpc-<ID>` all find nothing. On A `ip link show
   mvx<ID>` fails too (one node again), a1 and b1 still reach each other
   and the gateway, and the gateway keeps its MAC.
3. Move b1 back to B, live. The network is built on B before the VM
   arrives (12.2 step 3 holds on both nodes); on A
   `bridge fdb show dev mvx<ID> | grep <b1's MAC>` names `100.96.0.2`.
4. Refusals, each with its reason and nothing changed:
   - a move of b1 to a node without the overlay (if you have one): Check
     names the node the overlay is missing on;
   - a floating IP from A's range attached to b1 (on B): refused, its range
     is not routed to the VM's node. Attached to a1 it works, and a1 then
     does not move until it is detached;
   - Disable the overlay on B's page: refused, naming `span-test`.

### 12.9 Taking it all away

1. Delete a1, b1, o1, o2, then both private networks.
2. Within about five minutes, on **both** nodes:

   ```bash
   cd /root/vpc-test
   ip -o link show | awk -F': ' '{print $2}' | sort > link.after;  diff link.before link.after
   ip netns list | awk '{print $1}' | sort > netns.after;          diff netns.before netns.after
   iptables-save | grep -v '^#' | sed 's/\[[0-9:]*\]//' > ipt.after; diff ipt.before ipt.after
   ebtables-save 2>/dev/null | grep -v '^#' > ebt.after;           diff ebt.before ebt.after
   pgrep -af dnsmasq | sort > dnsmasq.after;                       diff dnsmasq.before dnsmasq.after
   grep -c '<ID>\|<OID>' /var/lib/maburvm/vpc-config.json          # 0
   ls /var/lib/maburvm/dhcp-mvb<ID>.* /var/lib/maburvm/dhcp-mvb<OID>.* 2>/dev/null   # nothing
   bridge fdb show | grep -c 'dst 100\.96\.'                       # 0
   ```

   No difference: no `mvx`, `mvb`, `mvi`, `mvu` interface, no `mvpc-`
   namespace, no rule, no lease server and no forwarding entry is left.
3. On the panel host: `SELECT * FROM vpc_nodes;` returns no row.

### 12.10 When a VM cannot reach the others

1. The link between the two nodes: section 11.6. A link that is Down stops
   all traffic of every private network between those two nodes; VMs on one
   node keep reaching each other and the internet.
2. On each node, 12.2 step 3. A missing interface or entry: the panel sends
   them again every minute, so look at why it fails. `journalctl -u
   maburvm-agent | grep -i 'VPCLink\|link to the other nodes'` on the node,
   and the panel's log for "private networks not in line on every node".
   - "the private network overlay is not enabled on this node": enable it
     (section 11), or move the VM off.
   - "is not the overlay address of a node this node's overlay knows": the
     node has not taken the current list of nodes; **Check now** on its
     overlay card.
   - "filters could not be installed": the node lacks `tc`, `sch_ingress`
     or `cls_flower`. Install them; nothing is left half built meanwhile.
   - "the overlay's firewall guards are not in place, so the link is down":
     `iptables` failed on the node (`iptables -t mangle -S | head` to see
     why). The link stays down until the guards are back, since without
     them the node would take VXLAN from the internet.
   - "too old to link a private network": update the node's agent.
3. Counters: `tc -s filter show dev mvx<ID> egress` and `ingress`. Filters
   1 and 2 (the gateway's MAC) growing fast on ingress means the other
   node's gateway frames arrive here: that node's filters are missing; run
   step 2 there.
4. Large transfers between sites are slow or stall while pings work: the
   guest's MTU (12.4), then the path's (section 11.6, step 6). After
   lowering `MABURVM_OVERLAY_MTU`, set the panel's `MABURVM_VPC_MTU` (admin
   guide, section 5.4b).
5. A VM that was just created, moved or deleted is followed within a
   minute. A node that was down is brought in line when it answers again; a
   network is taken off a node it no longer has VMs on, or that was deleted
   while the node was down, once that node answers (`vpc_nodes` keeps the
   node's row until then).
