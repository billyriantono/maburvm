package service

import (
	"context"
	"errors"
	"fmt"
	"net"

	pb "github.com/maburvm/panel/internal/shared/grpc/pb/api/proto"
	"github.com/maburvm/panel/internal/shared/models"
	"gorm.io/gorm"
)

var (
	// ErrNotAFloatingIP is returned when a floating-IP operation targets an
	// address that is delivered directly (bound in the guest) instead.
	ErrNotAFloatingIP = errors.New("address is not a floating IP")
	// ErrFloatingIPInUse is returned when releasing a floating IP that is still
	// attached to a VM.
	ErrFloatingIPInUse = errors.New("floating IP is still attached to a VM")
	// ErrFloatingIPWrongNode is returned when attaching a floating IP to a VM on
	// a different node. Phase 1 keeps floating IPs within one node's own address
	// block, because the nodes sit on different L2 segments and an address is
	// not routable to a node outside its allocated block.
	ErrFloatingIPWrongNode = errors.New("floating IP and VM are on different nodes")
	// ErrFloatingIPNoPoolBridge is returned when the floating IP's pool has no
	// bridge configured, so the agent has nothing to bind the address to.
	ErrFloatingIPNoPoolBridge = errors.New("floating IP pool has no bridge configured")
	// ErrVMHasNoAddress is returned when the target VM has no address recorded,
	// so there is nothing to NAT the floating IP to.
	ErrVMHasNoAddress = errors.New("VM has no IP address recorded")
	// ErrFullNATNeedsPrivateVM rejects full 1:1 NAT on a VM that holds its own
	// public address. Such a VM is bridged straight to the upstream gateway, so
	// its outbound traffic never passes through the host and the egress SNAT
	// would never match — the VM would keep egressing under its own address
	// while the panel claimed otherwise. Verified on a live node.
	ErrFullNATNeedsPrivateVM = errors.New(
		"full 1:1 NAT requires a VM on a private address routed through the node; " +
			"a VM with its own public IP cannot egress as a floating IP, use inbound mode")
)

// AllocateFloatingIP takes an address out of a pool and marks it floating: it is
// reserved to the owning tenant and, unlike a directly-assigned address, it is
// NOT released when the VM it is attached to is deleted. requestedIP may be
// empty to take the next free address in the pool.
func (s *VMService) AllocateFloatingIP(ctx context.Context, poolID, nodeID, userID, requestedIP string) (*models.IPAddress, error) {
	if requestedIP != "" && net.ParseIP(requestedIP) == nil {
		return nil, ErrInvalidIPAddress
	}
	var allocated *models.IPAddress
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		req := &AllocateIPAddressRequest{PoolID: poolID, RequestedIP: requestedIP}
		if nodeID != "" {
			req.NodeID = &nodeID
		}
		addr, err := s.ipamService.AllocateAddressInTx(ctx, tx, req)
		if err != nil {
			return err
		}
		// AllocateAddress marks it 'assigned'; a floating IP starts life attached
		// to nothing, so hold it as 'reserved' — reserved addresses are never
		// handed out by the allocator, which is what "owned but unattached" means.
		addr.Status = models.IPAddressStatusReserved
		addr.DeliveryMode = models.IPDeliveryFloating
		addr.NATMode = ""
		addr.VMID = nil
		if userID != "" {
			addr.UserID = &userID
		}
		if err := tx.Save(addr).Error; err != nil {
			return err
		}
		allocated = addr
		return nil
	})
	if err != nil {
		return nil, err
	}
	return allocated, nil
}

// ListFloatingIPs returns floating IPs, scoped to one owner when userID is set
// (empty means admin/all).
func (s *VMService) ListFloatingIPs(ctx context.Context, userID string) ([]models.IPAddress, error) {
	var addrs []models.IPAddress
	q := s.db.WithContext(ctx).Where("delivery_mode = ?", models.IPDeliveryFloating)
	if userID != "" {
		q = q.Where("user_id = ?", userID)
	}
	if err := q.Order("address ASC").Find(&addrs).Error; err != nil {
		return nil, err
	}
	s.fillAddressRegions(ctx, addrs)
	return addrs, nil
}

// fillAddressRegions annotates addresses with the region of the node they are on.
func (s *VMService) fillAddressRegions(ctx context.Context, addrs []models.IPAddress) {
	byNode := RegionsByNode(ctx, s.db)
	for i := range addrs {
		if addrs[i].NodeID == nil {
			continue
		}
		if reg, ok := byNode[*addrs[i].NodeID]; ok {
			addrs[i].RegionID, addrs[i].RegionName, addrs[i].RegionCountry = reg.ID, reg.Name, reg.Country
		}
	}
}

// GetFloatingIP loads a single floating IP by address ID.
func (s *VMService) GetFloatingIP(ctx context.Context, addressID string) (*models.IPAddress, error) {
	var addr models.IPAddress
	if err := s.db.WithContext(ctx).Where("id = ?", addressID).First(&addr).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrIPAddressNotFound
		}
		return nil, err
	}
	if addr.DeliveryMode != models.IPDeliveryFloating {
		return nil, ErrNotAFloatingIP
	}
	return &addr, nil
}

// AttachFloatingIP points a floating IP at a VM. natMode may be empty, in which
// case it defaults to "inbound" for a VM that already holds a public address
// (leaving its existing egress identity alone) and "full" otherwise, so a VM on
// a private address egresses as its floating IP.
//
// Attaching an already-attached floating IP moves it: the agent call is
// idempotent and keyed on the address, so the old VM's rules are replaced.
func (s *VMService) AttachFloatingIP(ctx context.Context, addressID, vmID, natMode string) (*models.IPAddress, error) {
	addr, err := s.GetFloatingIP(ctx, addressID)
	if err != nil {
		return nil, err
	}
	vm, err := s.vmRepo.GetByID(ctx, vmID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrVMNotFound
		}
		return nil, err
	}
	if addr.NodeID != nil && *addr.NodeID != "" && *addr.NodeID != vm.NodeID {
		return nil, ErrFloatingIPWrongNode
	}
	// A floating IP's range is routed to the nodes of its pool only. A VM
	// elsewhere (one of a private network that spans nodes, say) cannot hold
	// it: the address would never arrive there.
	if on, err := poolReachesNode(ctx, s.db, addr.PoolID, vm.NodeID); err != nil {
		return nil, err
	} else if !on {
		return nil, fmt.Errorf("%w: the floating IP's range is not routed to the VM's node", ErrFloatingIPWrongNode)
	}

	bridge, err := s.floatingPoolBridge(ctx, addr)
	if err != nil {
		return nil, err
	}
	internalIP, err := s.vmInternalIP(ctx, vmID)
	if err != nil {
		return nil, err
	}
	if natMode == "" {
		natMode = defaultNATMode(internalIP)
	}
	// A VPC guest holds no public address of its own, so inbound-only is
	// meaningless there — it egresses as the floating IP either way.
	if s.vpcForVM(ctx, vmID) != "" {
		natMode = models.NATModeFull
	}
	if natMode != models.NATModeInbound && natMode != models.NATModeFull {
		return nil, fmt.Errorf("invalid nat_mode %q (want %q or %q)", natMode, models.NATModeInbound, models.NATModeFull)
	}
	// Refuse rather than store a mode the data path cannot honour.
	if natMode == models.NATModeFull && !isHostRoutedAddress(internalIP) {
		return nil, ErrFullNATNeedsPrivateVM
	}

	if err := s.applyFloatingIP(ctx, vm.NodeID, addr.Address, vmID, internalIP, bridge, natMode, true); err != nil {
		return nil, err
	}

	addr.VMID = &vmID
	addr.NATMode = natMode
	addr.Status = models.IPAddressStatusAssigned
	addr.NodeID = &vm.NodeID
	if err := s.db.WithContext(ctx).Save(addr).Error; err != nil {
		return nil, err
	}
	if addr.UserID != nil {
		s.notifyFloatingIPBilling(ctx, *addr.UserID, addr.Address, "attached")
	}
	return addr, nil
}

// DetachFloatingIP removes a floating IP from its VM. It tears down only the
// floating IP's own rules; the VM keeps the baseline masquerade and therefore
// keeps outbound internet on its own address.
func (s *VMService) DetachFloatingIP(ctx context.Context, addressID string) (*models.IPAddress, error) {
	addr, err := s.GetFloatingIP(ctx, addressID)
	if err != nil {
		return nil, err
	}
	if addr.VMID == nil {
		return addr, nil // already detached
	}
	bridge, err := s.floatingPoolBridge(ctx, addr)
	if err != nil {
		return nil, err
	}
	nodeID := ""
	if addr.NodeID != nil {
		nodeID = *addr.NodeID
	}
	if nodeID == "" {
		if vm, verr := s.vmRepo.GetByID(ctx, *addr.VMID); verr == nil {
			nodeID = vm.NodeID
		}
	}
	if err := s.applyFloatingIP(ctx, nodeID, addr.Address, *addr.VMID, "", bridge, "", false); err != nil {
		return nil, err
	}

	addr.VMID = nil
	addr.NATMode = ""
	addr.Status = models.IPAddressStatusReserved
	if err := s.db.WithContext(ctx).Save(addr).Error; err != nil {
		return nil, err
	}
	// Detaching makes a previously free address chargeable, so billing must hear
	// about it as promptly as an order does.
	if addr.UserID != nil {
		s.notifyFloatingIPBilling(ctx, *addr.UserID, addr.Address, "detached")
	}
	return addr, nil
}

// ReleaseFloatingIP returns a floating IP to its pool as an ordinary allocatable
// address. It refuses while the address is still attached, so a release can't
// silently pull an address out from under a running VM.
// ReleaseFloatingIP returns an address to its pool. userID scopes it to the
// caller's own addresses; empty means an administrator acting on any.
func (s *VMService) ReleaseFloatingIP(ctx context.Context, userID, addressID string) error {
	addr, err := s.GetFloatingIP(ctx, addressID)
	if err != nil {
		return err
	}
	if userID != "" && (addr.UserID == nil || *addr.UserID != userID) {
		return ErrIPAddressNotFound
	}
	if addr.VMID != nil {
		return ErrFloatingIPInUse
	}
	owner := ""
	if addr.UserID != nil {
		owner = *addr.UserID
	}
	if err := s.db.WithContext(ctx).Model(addr).Updates(map[string]interface{}{
		"status":        models.IPAddressStatusAvailable,
		"delivery_mode": models.IPDeliveryDirect,
		"nat_mode":      "",
		"user_id":       nil,
	}).Error; err != nil {
		return err
	}
	s.notifyFloatingIPBilling(ctx, owner, addr.Address, "released")
	return nil
}

// ReconcileFloatingIPs re-applies every attached floating IP on a node.
//
// This is not an optimisation: iptables rules and host addresses are runtime
// state, so a node reboot silently drops every floating IP. Attach is
// idempotent, so replaying the desired set restores them. Without this the
// feature works right up until the first reboot and then quietly stops.
func (s *VMService) ReconcileFloatingIPs(ctx context.Context, nodeID string) {
	var addrs []models.IPAddress
	if err := s.db.WithContext(ctx).
		Where("delivery_mode = ? AND vm_id IS NOT NULL AND node_id = ?", models.IPDeliveryFloating, nodeID).
		Find(&addrs).Error; err != nil {
		s.logger.WarnContext(ctx, "floating IP reconcile: list failed", "node_id", nodeID, "error", err)
		return
	}
	for i := range addrs {
		addr := &addrs[i]
		bridge, err := s.floatingPoolBridge(ctx, addr)
		if err != nil {
			s.logger.WarnContext(ctx, "floating IP reconcile: pool bridge", "address", addr.Address, "error", err)
			continue
		}
		internalIP, err := s.vmInternalIP(ctx, *addr.VMID)
		if err != nil {
			s.logger.WarnContext(ctx, "floating IP reconcile: vm address", "address", addr.Address, "error", err)
			continue
		}
		natMode := addr.NATMode
		if natMode == "" {
			natMode = models.NATModeInbound
		}
		if err := s.applyFloatingIP(ctx, nodeID, addr.Address, *addr.VMID, internalIP, bridge, natMode, true); err != nil {
			s.logger.WarnContext(ctx, "floating IP reconcile: reapply failed", "address", addr.Address, "error", err)
		}
	}
}

// detachFloatingIPsOnAgentForVM tears down the host-side rules of every floating
// IP attached to a VM that is about to be deleted. The DB side (clearing vm_id
// while keeping the address for its owner) happens in the deletion transaction;
// this is the node-side half, which can't run inside that transaction. It is
// best-effort — an unreachable node leaves rules pointing at a dead VM's
// address, which the next attach or reconcile pass overwrites.
func (s *VMService) detachFloatingIPsOnAgentForVM(ctx context.Context, vmID, nodeID string) {
	var addrs []models.IPAddress
	if err := s.db.WithContext(ctx).
		Where("vm_id = ? AND delivery_mode = ?", vmID, models.IPDeliveryFloating).
		Find(&addrs).Error; err != nil || len(addrs) == 0 {
		return
	}
	for i := range addrs {
		bridge, err := s.floatingPoolBridge(ctx, &addrs[i])
		if err != nil {
			continue
		}
		if err := s.applyFloatingIP(ctx, nodeID, addrs[i].Address, vmID, "", bridge, "", false); err != nil {
			s.logger.WarnContext(ctx, "floating IP detach on VM delete failed",
				"vm_id", vmID, "address", addrs[i].Address, "error", err)
		}
	}
}

// vpcForVM resolves which tenant VPC a VM sits in, or "" when it is an ordinary
// bridged VM.
//
// It deliberately keys on the BRIDGE of the pool the VM's address came from, not
// on the address itself: two tenants may both run 10.0.0.10, so an address
// lookup would be ambiguous, while VPC bridge names are unique per VPC.
func (s *VMService) vpcForVM(ctx context.Context, vmID string) string {
	var addr models.IPAddress
	if err := s.db.WithContext(ctx).
		Where("vm_id = ? AND delivery_mode = ?", vmID, models.IPDeliveryDirect).
		First(&addr).Error; err != nil {
		return ""
	}
	pool, err := s.ipamService.GetPool(ctx, addr.PoolID)
	if err != nil || pool == nil || pool.Bridge == "" {
		return ""
	}
	var vpc models.ManagedNetwork
	if err := s.db.WithContext(ctx).
		Where("bridge = ? AND type = ?", pool.Bridge, "vpc").
		First(&vpc).Error; err != nil {
		return ""
	}
	return vpc.ID
}

// applyFloatingIP issues the attach/detach RPC to the node agent.
func (s *VMService) applyFloatingIP(ctx context.Context, nodeID, floatingIP, vmID, internalIP, bridge, natMode string, attach bool) error {
	// A VPC guest is unreachable from the host, so its floating IP has to be
	// configured inside the VPC's router namespace instead. The upstream gateway
	// goes with it: the namespace has no other way to learn it.
	vpcID := s.vpcForVM(ctx, vmID)
	gateway := ""
	if vpcID != "" {
		gateway = s.floatingPoolGateway(ctx, floatingIP)
	}
	if nodeID == "" {
		return ErrNodeNotFound
	}
	client, err := s.getAgentClient(ctx, nodeID)
	if err != nil {
		return err
	}
	authCtx, err := s.agentAuthContext(ctx, nodeID)
	if err != nil {
		return err
	}
	_, err = client.ConfigureFloatingIP(authCtx, &pb.FloatingIPRequest{
		FloatingIp: floatingIP,
		VmId:       vmID,
		InternalIp: internalIP,
		Bridge:     bridge,
		Attach:     attach,
		NatMode:    natMode,
		VpcId:      vpcID,
		Gateway:    gateway,
	})
	return err
}

// floatingPoolGateway returns the upstream gateway of the pool a floating IP
// belongs to, which a VPC router namespace needs to reach the internet.
func (s *VMService) floatingPoolGateway(ctx context.Context, address string) string {
	var addr models.IPAddress
	if err := s.db.WithContext(ctx).Where("address = ?", address).First(&addr).Error; err != nil {
		return ""
	}
	pool, err := s.ipamService.GetPool(ctx, addr.PoolID)
	if err != nil || pool == nil {
		return ""
	}
	return pool.Gateway
}

// floatingPoolBridge resolves the uplink bridge the address must be bound to.
func (s *VMService) floatingPoolBridge(ctx context.Context, addr *models.IPAddress) (string, error) {
	pool, err := s.ipamService.GetPool(ctx, addr.PoolID)
	if err != nil {
		return "", err
	}
	if pool.Bridge == "" {
		return "", ErrFloatingIPNoPoolBridge
	}
	return pool.Bridge, nil
}

// vmInternalIP returns the address traffic for a floating IP must be NATed to.
func (s *VMService) vmInternalIP(ctx context.Context, vmID string) (string, error) {
	network, err := s.networkRepo.GetByVMID(ctx, vmID)
	if err != nil || network == nil || network.IPAddress == "" {
		return "", ErrVMHasNoAddress
	}
	return network.IPAddress, nil
}

// isHostRoutedAddress reports whether a VM's traffic actually transits this node.
// A private address means the node is the VM's gateway, so host NAT applies in
// both directions. Any other address is bridged straight to the upstream gateway
// and the node only ever sees inbound traffic it has DNATed.
func isHostRoutedAddress(internalIP string) bool {
	ip := net.ParseIP(internalIP)
	return ip != nil && ip.IsPrivate()
}

// defaultNATMode picks the safe default for a VM's existing egress identity: a
// VM routed through the node should egress as its floating IP ("full"), but a VM
// bridged with its own public address keeps that identity and only gains inbound
// reachability ("inbound") — full mode cannot be honoured for it at all.
func defaultNATMode(internalIP string) string {
	if isHostRoutedAddress(internalIP) {
		return models.NATModeFull
	}
	return models.NATModeInbound
}

// ErrFloatingIPQuotaExceeded caps how many floating IPs one tenant may hold.
var ErrFloatingIPQuotaExceeded = errors.New("floating IP limit reached for this account")

// ErrNoOrderablePool is returned when no pool has been opened for self-service.
var ErrNoOrderablePool = errors.New("no floating IP is available to order right now")

// OrderFloatingIP lets a customer take a floating IP for themselves, from a pool
// an administrator has opted into self-service. Node placement is ours to pick:
// a floating IP is only attachable to VMs on its own node, so the sensible
// default is a node where the customer already runs something.
// region names the location to take the address from. A floating IP can only be
// attached to a VM on its own node, so an address ordered in the wrong place is
// useless — the customer must say where they want it.
func (s *VMService) OrderFloatingIP(ctx context.Context, userID, region string) (*models.IPAddress, error) {
	if userID == "" {
		return nil, fmt.Errorf("user is required")
	}
	var regionID string
	if s.regionService != nil {
		reg, rerr := s.regionService.ResolveOrderRegion(ctx, region, region == "")
		if rerr != nil {
			return nil, rerr
		}
		if reg != nil {
			regionID = reg.ID
		}
	}
	var held int64
	if err := s.db.WithContext(ctx).Model(&models.IPAddress{}).
		Where("user_id = ? AND delivery_mode = ?", userID, models.IPDeliveryFloating).
		Count(&held).Error; err != nil {
		return nil, err
	}
	if held >= int64(FloatingIPsPerUser(ctx, s.db)) {
		return nil, ErrFloatingIPQuotaExceeded
	}
	if err := checkFloatingIPAllowance(ctx, s.db, userID, held); err != nil {
		return nil, err
	}
	if IsMemberOnlyAccount(ctx, s.db, userID) {
		return nil, ErrMemberOnlyAccount
	}

	// Prefer a node the customer already has a VM on, so the address is usable
	// immediately rather than stranded on a node with nothing to attach it to.
	var pools []models.IPPool
	q := s.db.WithContext(ctx).Table("ip_pools AS p").Select("p.*")
	if regionID != "" {
		// Only pools on a node in the chosen region: an address from elsewhere
		// could never be attached to a VM the customer ordered there.
		q = q.Joins("JOIN ip_pool_nodes pn ON pn.pool_id = p.id").
			Joins("JOIN nodes n ON n.id = pn.node_id").
			Where("n.region_id = ?", regionID)
	}
	if err := q.Where("p.orderable = ? AND p.deleted_at IS NULL", true).Scan(&pools).Error; err != nil {
		return nil, err
	}
	if len(pools) == 0 {
		return nil, ErrNoOrderablePool
	}
	ordered := pools

	var lastErr error
	for i := range ordered {
		addr, err := s.AllocateFloatingIP(ctx, ordered[i].ID, "", userID, "")
		if err == nil {
			s.notifyFloatingIPBilling(ctx, userID, addr.Address, "ordered")
			return addr, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, ErrNoAvailableIPAddress
}

// nodesWithVMsFor lists the nodes a customer already runs VMs on.
func (s *VMService) nodesWithVMsFor(ctx context.Context, userID string) []string {
	var nodes []string
	_ = s.db.WithContext(ctx).Model(&models.VM{}).
		Where("user_id = ?", userID).Distinct().Pluck("node_id", &nodes).Error
	return nodes
}

// BillableFloatingIPs reports how many of a tenant's floating IPs are chargeable.
//
// One ATTACHED address is free — the common "your first public IP is included"
// offer. Everything else counts, including addresses sitting detached, which is
// deliberate: charging for an idle address is what makes a customer hand it back
// instead of hoarding a scarce public resource.
func (s *VMService) BillableFloatingIPs(ctx context.Context, userID string) (total int64, free int64, billable int64, err error) {
	var addrs []models.IPAddress
	if err = s.db.WithContext(ctx).
		Where("user_id = ? AND delivery_mode = ?", userID, models.IPDeliveryFloating).
		Find(&addrs).Error; err != nil {
		return 0, 0, 0, err
	}
	total = int64(len(addrs))
	for i := range addrs {
		if addrs[i].VMID != nil {
			free = 1
			break
		}
	}
	billable = total - free
	return total, free, billable, nil
}
