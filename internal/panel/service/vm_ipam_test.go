package service

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/maburvm/panel/internal/panel/repository"
	"github.com/maburvm/panel/internal/shared/models"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestVMServiceCreateVMAllocatesIPAMAndNetwork(t *testing.T) {
	db := setupVMIPAMTestDB(t)
	ctx := context.Background()

	user, node, tmpl := seedVMIPAMDependencies(t, db)
	pool := &models.IPPool{Name: "public-v4", NodeID: &node.ID, Family: models.IPFamilyIPv4, CIDR: "203.0.113.0/24", Bridge: "viifbr0", Gateway: "203.0.113.1"}
	require.NoError(t, db.Create(pool).Error)
	addr := &models.IPAddress{PoolID: pool.ID, Address: "203.0.113.10", Family: models.IPFamilyIPv4, Status: models.IPAddressStatusAvailable}
	require.NoError(t, db.Create(addr).Error)

	svc := NewVMService(
		db,
		repository.NewVMRepository(db),
		repository.NewNodeRepository(db),
		repository.NewTemplateRepository(db),
		nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)

	resp, err := svc.CreateVM(ctx, &CreateVMRequest{
		UserID:       user.ID.String(),
		Hostname:     "ipam-create.example.test",
		OSTemplateID: tmpl.ID,
		Resources:    models.Resources{CPU: 1, RAM: 512, Disk: 10},
		NodeID:       node.ID,
		IPPoolID:     pool.ID,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)

	var network models.Network
	require.NoError(t, db.Where("vm_id = ?", resp.VM.ID).First(&network).Error)
	require.Equal(t, "203.0.113.10", network.IPAddress)

	var updated models.IPAddress
	require.NoError(t, db.First(&updated, "id = ?", addr.ID).Error)
	require.Equal(t, models.IPAddressStatusAssigned, updated.Status)
	require.NotNil(t, updated.VMID)
	require.Equal(t, resp.VM.ID, *updated.VMID)
}

// A pool with no bridge produces an unstartable VM (falls back to the
// non-existent virbr0), so creating from it must be rejected up front.
func TestVMServiceCreateVMRejectsBridgelessPool(t *testing.T) {
	db := setupVMIPAMTestDB(t)
	ctx := context.Background()

	user, node, tmpl := seedVMIPAMDependencies(t, db)
	pool := &models.IPPool{Name: "no-bridge", NodeID: &node.ID, Family: models.IPFamilyIPv4, CIDR: "203.0.113.0/24", Gateway: "203.0.113.1"}
	require.NoError(t, db.Create(pool).Error)
	require.NoError(t, db.Create(&models.IPAddress{PoolID: pool.ID, Address: "203.0.113.10", Family: models.IPFamilyIPv4, Status: models.IPAddressStatusAvailable}).Error)

	svc := NewVMService(
		db,
		repository.NewVMRepository(db),
		repository.NewNodeRepository(db),
		repository.NewTemplateRepository(db),
		nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)

	_, err := svc.CreateVM(ctx, &CreateVMRequest{
		UserID:       user.ID.String(),
		Hostname:     "bridgeless.example.test",
		OSTemplateID: tmpl.ID,
		Resources:    models.Resources{CPU: 1, RAM: 512, Disk: 10},
		NodeID:       node.ID,
		IPPoolID:     pool.ID,
	})
	require.ErrorIs(t, err, ErrPoolHasNoBridge)

	// No VM row should have been created for the rejected request.
	var count int64
	require.NoError(t, db.Model(&models.VM{}).Where("hostname = ?", "bridgeless.example.test").Count(&count).Error)
	require.Zero(t, count)
}

// Every pool full is out of capacity, which the billing webhook answers with
// a 409; an unwrapped error there read as a panel fault (500).
func TestVMServiceCreateVMAutoAssignAllPoolsFull(t *testing.T) {
	db := setupVMIPAMTestDB(t)
	user, node, tmpl := seedVMIPAMDependencies(t, db)
	pool := &models.IPPool{Name: "full", NodeID: &node.ID, Family: models.IPFamilyIPv4, CIDR: "203.0.113.0/24", Bridge: "br0", Gateway: "203.0.113.1"}
	require.NoError(t, db.Create(pool).Error)
	require.NoError(t, db.Create(&models.IPAddress{PoolID: pool.ID, Address: "203.0.113.10", Family: models.IPFamilyIPv4, Status: models.IPAddressStatusReserved}).Error)

	svc := NewVMService(db, repository.NewVMRepository(db), repository.NewNodeRepository(db), repository.NewTemplateRepository(db), nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	_, err := svc.CreateVM(context.Background(), &CreateVMRequest{
		UserID: user.ID.String(), Hostname: "full.example.test", OSTemplateID: tmpl.ID,
		Resources: models.Resources{CPU: 1, RAM: 512, Disk: 10}, NodeID: node.ID, AutoAssignIP: true,
	})
	require.ErrorIs(t, err, ErrNoAvailableIPAddress)
}

// A customer's private network has a pool listed on every node it is built
// on. Picking a pool for an ordinary order must never take it: the VM would
// sit on that customer's bridge with one of their addresses.
func TestVMServiceCreateVMAutoAssignSkipsPrivateNetworks(t *testing.T) {
	db := setupVMIPAMTestDB(t)
	user, node, tmpl := seedVMIPAMDependencies(t, db)
	other := "11111111-2222-3333-4444-555555555555"
	require.NoError(t, db.Exec(`INSERT INTO managed_networks (id, name, type, bridge, subnet, gateway, node_id, user_id) VALUES ('vpc-1', 'theirs', 'vpc', 'mvbaaaaaaaa', '10.0.0.0/24', '10.0.0.1', ?, ?)`, node.ID, other).Error)
	vpcPool := &models.IPPool{Name: "vpc-aaaaaaaa", Family: models.IPFamilyIPv4, CIDR: "10.0.0.0/24", Bridge: "mvbaaaaaaaa", Gateway: "10.0.0.1"}
	require.NoError(t, db.Create(vpcPool).Error)
	require.NoError(t, db.Exec(`INSERT INTO ip_pool_nodes (pool_id, node_id) VALUES (?, ?)`, vpcPool.ID, node.ID).Error)
	require.NoError(t, db.Create(&models.IPAddress{PoolID: vpcPool.ID, Address: "10.0.0.10", Family: models.IPFamilyIPv4, Status: models.IPAddressStatusAvailable}).Error)

	svc := NewVMService(db, repository.NewVMRepository(db), repository.NewNodeRepository(db), repository.NewTemplateRepository(db), nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	_, err := svc.CreateVM(context.Background(), &CreateVMRequest{
		UserID: user.ID.String(), Hostname: "auto.example.test", OSTemplateID: tmpl.ID,
		Resources: models.Resources{CPU: 1, RAM: 512, Disk: 10}, NodeID: node.ID, AutoAssignIP: true,
	})
	require.ErrorIs(t, err, ErrNoUsablePool)
	var a models.IPAddress
	require.NoError(t, db.First(&a, "address = ?", "10.0.0.10").Error)
	require.Equal(t, models.IPAddressStatusAvailable, a.Status)
}

// An address added to a running VM with no pool named (an IP request granted
// by itself, say) never comes from a customer's private network either: its
// pool is listed on every node the network spans to.
func TestAssignIPAddressAutoSkipsPrivateNetworks(t *testing.T) {
	ctx := context.Background()
	db := setupVMIPAMTestDB(t)
	user, node, tmpl := seedVMIPAMDependencies(t, db)
	require.NoError(t, db.Exec(`INSERT INTO managed_networks (id, name, type, bridge, subnet, gateway, node_id, user_id) VALUES ('vpc-1', 'theirs', 'vpc', 'mvbaaaaaaaa', '10.0.0.0/24', '10.0.0.1', ?, ?)`,
		node.ID, "11111111-2222-3333-4444-555555555555").Error)
	vpcPool := &models.IPPool{Name: "vpc-aaaaaaaa", Family: models.IPFamilyIPv4, CIDR: "10.0.0.0/24", Bridge: "mvbaaaaaaaa", Gateway: "10.0.0.1"}
	require.NoError(t, db.Create(vpcPool).Error)
	require.NoError(t, db.Exec(`INSERT INTO ip_pool_nodes (pool_id, node_id) VALUES (?, ?)`, vpcPool.ID, node.ID).Error)
	require.NoError(t, db.Create(&models.IPAddress{PoolID: vpcPool.ID, Address: "10.0.0.10", Family: models.IPFamilyIPv4, Status: models.IPAddressStatusAvailable}).Error)
	vm := &models.VM{UserID: user.ID.String(), NodeID: node.ID, Hostname: "extra.example.test", OSTemplateID: tmpl.ID, Status: models.VMStatusRunning}
	require.NoError(t, db.Create(vm).Error)

	net := NewNetworkService(db, repository.NewNetworkRepository(db), repository.NewFirewallRepository(db),
		repository.NewVMRepository(db), repository.NewNodeRepository(db), nil)
	net.SetIPAMService(NewIPAMService(db, repository.NewIPAMRepository(db)))
	_, err := net.AssignIPAddress(ctx, vm.ID, "", "")
	require.Error(t, err)
	var a models.IPAddress
	require.NoError(t, db.First(&a, "address = ?", "10.0.0.10").Error)
	require.Equal(t, models.IPAddressStatusAvailable, a.Status)
}

func TestVMServiceCreateVMEnforcesQuota(t *testing.T) {
	db := setupVMIPAMTestDB(t)
	ctx := context.Background()

	user, node, tmpl := seedVMIPAMDependencies(t, db)
	// Tight quota: at most 1 vCPU total across all VMs.
	require.NoError(t, db.Create(&models.UserQuota{UserID: user.ID.String(), MaxVCPU: 1}).Error)

	svc := NewVMService(
		db,
		repository.NewVMRepository(db),
		repository.NewNodeRepository(db),
		repository.NewTemplateRepository(db),
		nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)

	// Requesting 2 vCPUs exceeds the 1-vCPU quota; creation must be rejected
	// before any node/IP/job side effects.
	_, err := svc.CreateVM(ctx, &CreateVMRequest{
		UserID:       user.ID.String(),
		Hostname:     "quota-block.example.test",
		OSTemplateID: tmpl.ID,
		Resources:    models.Resources{CPU: 2, RAM: 512, Disk: 10},
		NodeID:       node.ID,
	})
	require.ErrorIs(t, err, ErrQuotaExceeded)

	// No VM row should have been created.
	var vmCount int64
	require.NoError(t, db.Model(&models.VM{}).Where("user_id = ?", user.ID.String()).Count(&vmCount).Error)
	require.Zero(t, vmCount)
}

func TestVMServiceUpdateVMEnforcesQuotaOnResize(t *testing.T) {
	db := setupVMIPAMTestDB(t)
	ctx := context.Background()

	user, node, tmpl := seedVMIPAMDependencies(t, db)
	// Existing stopped VM using 1 vCPU; quota caps total vCPU at 2.
	vm := &models.VM{UserID: user.ID.String(), NodeID: node.ID, Hostname: "resize.example.test", OSTemplateID: tmpl.ID, Resources: models.Resources{CPU: 1, RAM: 512, Disk: 10}, Status: models.VMStatusStopped}
	require.NoError(t, db.Create(vm).Error)
	require.NoError(t, db.Create(&models.UserQuota{UserID: user.ID.String(), MaxVCPU: 2}).Error)

	svc := NewVMService(
		db,
		repository.NewVMRepository(db),
		repository.NewNodeRepository(db),
		repository.NewTemplateRepository(db),
		nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)

	// Resizing 1 -> 4 vCPU exceeds the 2-vCPU cap and must be rejected before
	// any resize job is enqueued (riverClient is nil here, so reaching it would panic).
	_, err := svc.UpdateVM(ctx, &UpdateVMRequest{
		VMID:      vm.ID,
		Resources: &models.Resources{CPU: 4, RAM: 512, Disk: 10},
	})
	require.ErrorIs(t, err, ErrQuotaExceeded)

	// The stored resources must be unchanged.
	var stored models.VM
	require.NoError(t, db.First(&stored, "id = ?", vm.ID).Error)
	require.Equal(t, 1, stored.Resources.CPU)
}

func TestVMServiceRescueRequiresISO(t *testing.T) {
	t.Setenv("RESCUE_ISO_URL", "") // no fallback configured
	db := setupVMIPAMTestDB(t)
	ctx := context.Background()

	user, node, tmpl := seedVMIPAMDependencies(t, db)
	vm := &models.VM{UserID: user.ID.String(), NodeID: node.ID, Hostname: "rescue.example.test", OSTemplateID: tmpl.ID, Resources: models.Resources{CPU: 1, RAM: 512, Disk: 10}, Status: models.VMStatusStopped}
	require.NoError(t, db.Create(vm).Error)

	svc := NewVMService(
		db,
		repository.NewVMRepository(db),
		repository.NewNodeRepository(db),
		repository.NewTemplateRepository(db),
		nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)

	// With no iso_url, no saved rescue image and no RESCUE_ISO_URL, rescue must
	// fail clearly (before any side effect).
	t.Setenv("RESCUE_ISO_URL", "")
	_, err := svc.RescueVM(ctx, vm.ID, "", false)
	require.ErrorIs(t, err, ErrNoRescueImage)

	// The VM must not have been flipped into rescue mode.
	var stored models.VM
	require.NoError(t, db.First(&stored, "id = ?", vm.ID).Error)
	require.False(t, stored.RescueMode)
}

func TestVMServiceDeleteVMReleasesIPAMAndDeletesNetwork(t *testing.T) {
	db := setupVMIPAMTestDB(t)
	ctx := context.Background()

	user, node, tmpl := seedVMIPAMDependencies(t, db)
	pool := &models.IPPool{Name: "public-v4", NodeID: &node.ID, Family: models.IPFamilyIPv4, CIDR: "203.0.113.0/24", Bridge: "viifbr0", Gateway: "203.0.113.1"}
	require.NoError(t, db.Create(pool).Error)
	vm := &models.VM{UserID: user.ID.String(), NodeID: node.ID, Hostname: "ipam-delete.example.test", OSTemplateID: tmpl.ID, Resources: models.Resources{CPU: 1, RAM: 512, Disk: 10}, Status: models.VMStatusStopped}
	require.NoError(t, db.Create(vm).Error)
	addr := &models.IPAddress{PoolID: pool.ID, NodeID: &node.ID, Address: "203.0.113.11", Family: models.IPFamilyIPv4, Status: models.IPAddressStatusAssigned, VMID: &vm.ID}
	require.NoError(t, db.Create(addr).Error)
	require.NoError(t, db.Create(&models.Network{VMID: vm.ID, IPAddress: addr.Address}).Error)

	svc := NewVMService(
		db,
		repository.NewVMRepository(db),
		repository.NewNodeRepository(db),
		repository.NewTemplateRepository(db),
		nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)

	require.NoError(t, svc.DeleteVM(ctx, vm.ID))

	var updated models.IPAddress
	require.NoError(t, db.First(&updated, "id = ?", addr.ID).Error)
	require.Equal(t, models.IPAddressStatusAvailable, updated.Status)
	require.Nil(t, updated.VMID)

	var networkCount int64
	require.NoError(t, db.Model(&models.Network{}).Where("vm_id = ?", vm.ID).Count(&networkCount).Error)
	require.Zero(t, networkCount)

	var vmCount int64
	require.NoError(t, db.Model(&models.VM{}).Where("id = ?", vm.ID).Count(&vmCount).Error)
	require.Zero(t, vmCount)
}

func setupVMIPAMTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	// Unique in-memory DB per test to avoid shared-cache cross-test contamination.
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:vmipam-%s?mode=memory&cache=shared", t.Name())), &gorm.Config{})
	require.NoError(t, err)
	for _, stmt := range []string{
		`CREATE TABLE users (id TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', email TEXT NOT NULL, password_hash TEXT NOT NULL, role TEXT, quota_mode TEXT NOT NULL DEFAULT 'legacy', two_factor_secret TEXT, two_factor_enabled BOOLEAN NOT NULL DEFAULT 0, two_factor_backup_codes TEXT, ip_whitelist TEXT, created_at DATETIME DEFAULT CURRENT_TIMESTAMP, updated_at DATETIME DEFAULT CURRENT_TIMESTAMP, token_revoked_at DATETIME, suspended_at DATETIME, deleted_at DATETIME)`,
		`CREATE TABLE nodes (id TEXT PRIMARY KEY, name TEXT NOT NULL, ip_address TEXT NOT NULL, status TEXT, token TEXT NOT NULL, cert_fingerprint TEXT NOT NULL DEFAULT '', region_id TEXT, zone TEXT NOT NULL DEFAULT '', memory_total_bytes INTEGER NOT NULL DEFAULT 0, created_at DATETIME, updated_at DATETIME, deleted_at DATETIME)`,
		`CREATE TABLE os_templates (id TEXT PRIMARY KEY, name TEXT NOT NULL, version TEXT NOT NULL, image_path TEXT NOT NULL, size_bytes BIGINT NOT NULL DEFAULT 0, os_type TEXT NOT NULL DEFAULT 'linux', is_active BOOLEAN, description TEXT, licensed BOOLEAN NOT NULL DEFAULT 0, plan_ids TEXT, kind TEXT NOT NULL DEFAULT 'disk', checksum_sha256 TEXT NOT NULL DEFAULT '', checksum_url TEXT NOT NULL DEFAULT '', checksum_checked_at DATETIME, allow_http BOOLEAN NOT NULL DEFAULT 0, auto_refresh BOOLEAN NOT NULL DEFAULT 0, firmware TEXT NOT NULL DEFAULT 'bios', created_at DATETIME, updated_at DATETIME, deleted_at DATETIME)`,
		`CREATE TABLE vms (id TEXT PRIMARY KEY, user_id TEXT NOT NULL, node_id TEXT NOT NULL, hostname TEXT NOT NULL, os_template_id TEXT NOT NULL, resources TEXT, status TEXT, source_migration TEXT, vnc_port INTEGER, vnc_password TEXT, console_enabled BOOLEAN DEFAULT 1, rescue_mode BOOLEAN DEFAULT 0, plan_id TEXT, billing_ref TEXT, firewall_default TEXT NOT NULL DEFAULT 'drop', smtp_blocked BOOLEAN NOT NULL DEFAULT 0, guest_network_note TEXT, guest_network_pending BOOLEAN NOT NULL DEFAULT 0, limits TEXT NOT NULL DEFAULT '{}', throttle TEXT, limits_note TEXT, created_at DATETIME, updated_at DATETIME, deleted_at DATETIME)`,
		`CREATE TABLE networks (id TEXT PRIMARY KEY, vm_id TEXT NOT NULL, ip_address TEXT NOT NULL, bandwidth_limit INTEGER DEFAULT 0, bandwidth_quota_gb INTEGER DEFAULT 0, over_quota_policy TEXT DEFAULT 'throttle', throttle_speed_mbps INTEGER DEFAULT 0, throttled BOOLEAN DEFAULT 0, vlan_id INTEGER, anti_spoofing BOOLEAN DEFAULT 1, created_at DATETIME, updated_at DATETIME, deleted_at DATETIME)`,
		`CREATE TABLE port_forwards (id TEXT PRIMARY KEY, vm_id TEXT NOT NULL, network_id TEXT, node_id TEXT, external_port INTEGER, internal_port INTEGER, protocol TEXT, source_ip TEXT, created_at DATETIME, updated_at DATETIME, deleted_at DATETIME)`,
		`CREATE TABLE ip_pools (id TEXT PRIMARY KEY, name TEXT NOT NULL, node_id TEXT, family TEXT NOT NULL, cidr TEXT, gateway TEXT, bridge TEXT, range_start TEXT, range_end TEXT, description TEXT, orderable BOOLEAN NOT NULL DEFAULT 0, delegated_prefix_len INTEGER, link_prefix TEXT, nat BOOLEAN NOT NULL DEFAULT 0, nameservers TEXT NOT NULL DEFAULT '', dhcp BOOLEAN NOT NULL DEFAULT 0, created_at DATETIME, updated_at DATETIME, deleted_at DATETIME)`,
		`CREATE TABLE vm_ipv6_prefixes (id TEXT PRIMARY KEY, pool_id TEXT NOT NULL, vm_id TEXT NOT NULL UNIQUE, prefix TEXT NOT NULL UNIQUE, idx INTEGER NOT NULL, extra_addresses TEXT NOT NULL DEFAULT '', created_at DATETIME DEFAULT CURRENT_TIMESTAMP, UNIQUE (pool_id, idx))`,
		`CREATE TABLE ip_addresses (id TEXT PRIMARY KEY, pool_id TEXT NOT NULL, node_id TEXT, address TEXT NOT NULL, family TEXT NOT NULL, status TEXT NOT NULL, vm_id TEXT, delivery_mode TEXT NOT NULL DEFAULT 'direct', nat_mode TEXT NOT NULL DEFAULT '', user_id TEXT, note TEXT, rdns TEXT DEFAULT '', created_at DATETIME, updated_at DATETIME, deleted_at DATETIME)`,
		`CREATE TABLE ip_pool_nodes (pool_id TEXT NOT NULL, node_id TEXT NOT NULL, PRIMARY KEY (pool_id, node_id))`,
		`CREATE TABLE managed_networks (id TEXT PRIMARY KEY, name TEXT NOT NULL, type TEXT NOT NULL DEFAULT 'bridge', bridge TEXT, subnet TEXT, gateway TEXT, node_id TEXT, user_id TEXT, created_at DATETIME, updated_at DATETIME, deleted_at DATETIME)`,
		`CREATE TABLE user_quotas (user_id TEXT PRIMARY KEY, max_vms INTEGER DEFAULT 0, max_vcpu INTEGER DEFAULT 0, max_ram_mb INTEGER DEFAULT 0, max_disk_gb INTEGER DEFAULT 0, created_at DATETIME DEFAULT CURRENT_TIMESTAMP, updated_at DATETIME DEFAULT CURRENT_TIMESTAMP, quota_mode TEXT NOT NULL DEFAULT 'legacy', policy_id TEXT, policy_version INTEGER, policy_name TEXT, policy_assigned_at DATETIME, policy_assigned_by TEXT, cap_revision_id TEXT)`,
		`CREATE TABLE vm_disks (id TEXT PRIMARY KEY, vm_id TEXT NOT NULL, device TEXT NOT NULL, size_gb INTEGER NOT NULL, path TEXT NOT NULL, lifecycle TEXT NOT NULL DEFAULT 'attached', created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, deleted_at DATETIME)`,
		`CREATE TABLE disk_quota_reservations (id TEXT PRIMARY KEY, user_id TEXT NOT NULL, vm_id TEXT NOT NULL, size_gb INTEGER NOT NULL, status TEXT NOT NULL DEFAULT 'pending', created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, consumed_at DATETIME)`,
		`CREATE UNIQUE INDEX disk_res_one_pending_per_vm ON disk_quota_reservations(vm_id) WHERE status = 'pending'`,
		`CREATE TABLE vm_firewall_groups (vm_id TEXT NOT NULL, group_id TEXT NOT NULL, position TEXT NOT NULL DEFAULT 'after', sort_order INTEGER NOT NULL DEFAULT 0, created_at DATETIME, PRIMARY KEY (vm_id, group_id))`,
		`CREATE TABLE nat_port_blocks (id TEXT PRIMARY KEY, vm_id TEXT NOT NULL UNIQUE, node_id TEXT NOT NULL, start_port INTEGER NOT NULL, port_count INTEGER NOT NULL, created_at DATETIME, UNIQUE (node_id, start_port))`,
	} {
		require.NoError(t, db.Exec(stmt).Error)
	}
	t.Cleanup(func() {
		sqlDB, err := db.DB()
		if err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func seedVMIPAMDependencies(t *testing.T, db *gorm.DB) (*models.User, *models.Node, *models.OSTemplate) {
	t.Helper()
	user := &models.User{Email: "ipam-vm@example.test", PasswordHash: "hash", Role: models.RoleClient}
	require.NoError(t, db.Create(user).Error)
	node := &models.Node{Name: "node-1", IPAddress: "192.0.2.10", Status: models.NodeStatusActive, Token: "node-token"}
	require.NoError(t, db.Create(node).Error)
	tmpl := &models.OSTemplate{Name: "debian", Version: "12", ImagePath: "/images/debian.qcow2", IsActive: true}
	require.NoError(t, db.Create(tmpl).Error)
	return user, node, tmpl
}

// A floating IP outliving its VM is the entire point of the feature: deleting the
// VM must detach the address but keep it reserved for its owner, never return it
// to the pool where another tenant could take it.
func TestVMServiceDeleteVMKeepsFloatingIPForOwner(t *testing.T) {
	db := setupVMIPAMTestDB(t)
	ctx := context.Background()

	user, node, tmpl := seedVMIPAMDependencies(t, db)
	pool := &models.IPPool{Name: "public-v4", NodeID: &node.ID, Family: models.IPFamilyIPv4, CIDR: "203.0.113.0/24", Bridge: "viifbr0", Gateway: "203.0.113.1"}
	require.NoError(t, db.Create(pool).Error)
	vm := &models.VM{UserID: user.ID.String(), NodeID: node.ID, Hostname: "fip-delete.example.test", OSTemplateID: tmpl.ID, Resources: models.Resources{CPU: 1, RAM: 512, Disk: 10}, Status: models.VMStatusStopped}
	require.NoError(t, db.Create(vm).Error)

	ownerID := user.ID.String()
	fip := &models.IPAddress{
		PoolID: pool.ID, NodeID: &node.ID, Address: "203.0.113.50", Family: models.IPFamilyIPv4,
		Status: models.IPAddressStatusAssigned, VMID: &vm.ID,
		DeliveryMode: models.IPDeliveryFloating, NATMode: models.NATModeFull, UserID: &ownerID,
	}
	require.NoError(t, db.Create(fip).Error)
	// A plain directly-assigned address on the same VM, which SHOULD go back to the pool.
	direct := &models.IPAddress{PoolID: pool.ID, NodeID: &node.ID, Address: "203.0.113.11", Family: models.IPFamilyIPv4, Status: models.IPAddressStatusAssigned, VMID: &vm.ID}
	require.NoError(t, db.Create(direct).Error)
	require.NoError(t, db.Create(&models.Network{VMID: vm.ID, IPAddress: direct.Address}).Error)

	svc := NewVMService(
		db,
		repository.NewVMRepository(db),
		repository.NewNodeRepository(db),
		repository.NewTemplateRepository(db),
		nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)

	require.NoError(t, svc.DeleteVM(ctx, vm.ID))

	var updatedFIP models.IPAddress
	require.NoError(t, db.First(&updatedFIP, "id = ?", fip.ID).Error)
	require.Equal(t, models.IPAddressStatusReserved, updatedFIP.Status, "floating IP must stay reserved for its owner, not become allocatable")
	require.Nil(t, updatedFIP.VMID)
	require.Equal(t, models.IPDeliveryFloating, updatedFIP.DeliveryMode)
	require.Empty(t, updatedFIP.NATMode)
	require.NotNil(t, updatedFIP.UserID)
	require.Equal(t, ownerID, *updatedFIP.UserID)

	var updatedDirect models.IPAddress
	require.NoError(t, db.First(&updatedDirect, "id = ?", direct.ID).Error)
	require.Equal(t, models.IPAddressStatusAvailable, updatedDirect.Status)
	require.Nil(t, updatedDirect.VMID)
}

// An imported VM's address that IPAM never learned about (or still lists as
// 'available') must be claimed for that VM, or the allocator hands it to the
// next VM created — a live collision. An address IPAM says belongs to a
// different VM is reported, not silently rewritten.
func TestIPAMAdoptVMAddressesForNode(t *testing.T) {
	db := setupVMIPAMTestDB(t)
	ctx := context.Background()
	user, node, tmpl := seedVMIPAMDependencies(t, db)
	ipam := NewIPAMService(db, repository.NewIPAMRepository(db))

	pool := &models.IPPool{Name: "pub", Family: "ipv4", CIDR: "203.0.113.0/24", Bridge: "br0", NodeIDs: []string{node.ID}}
	require.NoError(t, db.Create(pool).Error)
	newVM := func(host string) *models.VM {
		vm := &models.VM{UserID: user.ID.String(), NodeID: node.ID, Hostname: host, OSTemplateID: tmpl.ID, Status: models.VMStatusRunning}
		require.NoError(t, db.Create(vm).Error)
		return vm
	}
	vmMissing, vmAvail, vmOther := newVM("missing"), newVM("avail"), newVM("other")
	require.NoError(t, db.Create(&models.Network{VMID: vmMissing.ID, IPAddress: "203.0.113.10"}).Error)
	require.NoError(t, db.Create(&models.Network{VMID: vmAvail.ID, IPAddress: "203.0.113.11"}).Error)
	require.NoError(t, db.Create(&models.Network{VMID: vmOther.ID, IPAddress: "203.0.113.12"}).Error)
	require.NoError(t, db.Create(&models.Network{VMID: vmOther.ID, IPAddress: "10.0.0.5"}).Error) // private: ignored
	require.NoError(t, db.Create(&models.IPAddress{PoolID: pool.ID, Address: "203.0.113.11", Family: "ipv4",
		Status: models.IPAddressStatusReserved, Note: externalIPNote}).Error)
	otherOwner := vmMissing.ID
	require.NoError(t, db.Create(&models.IPAddress{PoolID: pool.ID, Address: "203.0.113.12", Family: "ipv4",
		Status: models.IPAddressStatusAssigned, VMID: &otherOwner}).Error)

	adopted, conflicts, err := ipam.AdoptVMAddressesForNode(ctx, node.ID)
	require.NoError(t, err)
	require.Equal(t, 2, adopted)
	require.Len(t, conflicts, 1)
	require.Contains(t, conflicts[0], "203.0.113.12")

	var a, b models.IPAddress
	require.NoError(t, db.Where("address = ?", "203.0.113.10").First(&a).Error)
	require.Equal(t, models.IPAddressStatusAssigned, a.Status)
	require.Equal(t, vmMissing.ID, *a.VMID)
	require.NoError(t, db.Where("address = ?", "203.0.113.11").First(&b).Error)
	require.Equal(t, models.IPAddressStatusAssigned, b.Status)
	require.Equal(t, vmAvail.ID, *b.VMID)
	require.Empty(t, b.Note)
	var private int64
	require.NoError(t, db.Model(&models.IPAddress{}).Where("address = ?", "10.0.0.5").Count(&private).Error)
	require.Zero(t, private)

	// Idempotent: a second pass changes nothing.
	adopted, _, err = ipam.AdoptVMAddressesForNode(ctx, node.ID)
	require.NoError(t, err)
	require.Zero(t, adopted)
}
