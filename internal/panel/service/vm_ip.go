package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/maburvm/panel/internal/shared/models"
	"gorm.io/gorm"
)

// ErrVMHasNoSuchInterface is returned when releasing an interface that does not
// belong to the VM named in the request.
var ErrVMHasNoSuchInterface = errors.New("that interface does not belong to this VM")

// ErrIPv6NeedsIPv4 refuses to release the IPv4 address a VM's IPv6 rides on.
var ErrIPv6NeedsIPv4 = errors.New("this is the VM's last IPv4 address and its IPv6 is carried on it: release the IPv6 first")

// SetIPAMService wires address allocation into the network service.
func (s *NetworkService) SetIPAMService(ipam *IPAMService) { s.ipamService = ipam }

// AssignIPAddress gives a running VM an address from a pool.
//
// Until now an address could only be attached while creating a VM: a machine
// imported without one, or one whose address was released, had no route back to
// having a public IP short of a rebuild. The allocation itself is the same
// transaction the create path uses, so an address can never be handed to two
// machines.
//
// poolID may be empty, in which case any pool available on the VM's node is
// tried in turn — an exhausted pool is a reason to try the next one, not to
// fail. requestedIP pins a specific address and requires poolID, because "give
// me 1.2.3.4" is only answerable against the pool that owns it.
//
// The guest is given the new address beside the ones it has, live through its
// guest agent; a running guest that does not answer is never restarted for it
// (see the agent's applyGuestNetwork), and the VM's page says what is left.
func (s *NetworkService) AssignIPAddress(ctx context.Context, vmID, poolID, requestedIP string) (*models.Network, error) {
	if s.ipamService == nil {
		return nil, fmt.Errorf("address allocation is not configured")
	}
	if requestedIP != "" && poolID == "" {
		return nil, fmt.Errorf("pool_id is required when requesting a specific address")
	}

	vm, err := s.vmRepo.GetByID(ctx, vmID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("VM not found")
		}
		return nil, fmt.Errorf("failed to get VM: %w", err)
	}

	have, extra, err := vmIPv4Counts(ctx, s.db, vm.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to count the VM's addresses: %w", err)
	}
	if have > 0 { // the VM's first address is not an extra one
		if err := checkVMAllowance(ctx, s.db, vm, extra, func(p *models.Plan) *int { return p.MaxExtraIPv4 },
			"extra IPv4 address", "extra IPv4 addresses", "Move the VM to a plan with more, or raise the plan's allowance."); err != nil {
			return nil, err
		}
	}

	candidates := []string{poolID}
	if poolID == "" {
		pools, perr := s.ipamService.ListPoolsForNode(ctx, vm.NodeID)
		if perr != nil {
			return nil, fmt.Errorf("failed to list pools for node: %w", perr)
		}
		// A customer's private network is never an automatic choice: the VM
		// would join that customer's bridge.
		private, perr := vpcBridges(ctx, s.db)
		if perr != nil {
			return nil, perr
		}
		candidates = candidates[:0]
		for i := range pools {
			// This creates an IPv4 interface. An IPv6 pool is assigned through
			// the IPv6 action instead; picking one here used to be possible.
			if pools[i].Family == models.IPFamilyIPv6 || pools[i].NAT || private[pools[i].Bridge] {
				continue
			}
			candidates = append(candidates, pools[i].ID)
		}
		if len(candidates) == 0 {
			return nil, fmt.Errorf("no IP pool is available on this VM's node")
		}
	}

	var created *models.Network
	var allocated *models.IPAddress
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		nodeID := vm.NodeID
		var lastErr error
		for _, pid := range candidates {
			a, aerr := s.ipamService.AllocateAddressInTx(ctx, tx, &AllocateIPAddressRequest{
				PoolID:      pid,
				NodeID:      &nodeID,
				VMID:        &vm.ID,
				RequestedIP: requestedIP,
			})
			if aerr == nil {
				allocated = a
				break
			}
			lastErr = aerr
			// In auto mode an exhausted or ineligible pool just means "try the
			// next"; with an explicit pool the caller asked for that one, so its
			// error is the answer.
			if poolID == "" && (errors.Is(aerr, ErrNoAvailableIPAddress) || errors.Is(aerr, ErrPoolNotAvailableOnNode)) {
				continue
			}
			return aerr
		}
		if allocated == nil {
			if poolID == "" {
				return fmt.Errorf("no address available in any pool on this VM's node")
			}
			return lastErr
		}

		network := &models.Network{VMID: vm.ID, IPAddress: allocated.Address}
		if err := s.networkRepo.WithDB(tx).Create(ctx, network); err != nil {
			return fmt.Errorf("failed to record the interface: %w", err)
		}
		created = network
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Push the host-side configuration. Failing here leaves the allocation in
	// place on purpose: the address is genuinely reserved, and the full desired
	// state goes out again on the next change, so the right recovery is to
	// retry rather than to hand the address back.
	var pool models.IPPool
	if err := s.db.WithContext(ctx).Where("id = ?", allocated.PoolID).First(&pool).Error; err != nil {
		return created, fmt.Errorf("address assigned but its pool could not be loaded: %w", err)
	}
	// The address is added beside the ones the VM has: the job carries the
	// VM's first address as the primary, with its own prefix and gateway, and
	// every other address with its prefix, and the guest is given all of them.
	primary, primaryPool, perr := s.primaryNetworkWithPool(ctx, vm.ID)
	if perr != nil {
		// The current primary is not managed by IPAM (an imported VM), so its
		// prefix and gateway are unknown and the guest cannot be rewritten
		// without losing it. The host is set up; the owner adds the address.
		first, ferr := s.networkRepo.GetByVMID(ctx, vm.ID)
		if ferr != nil {
			return created, fmt.Errorf("address assigned but node configuration could not be queued: %w", ferr)
		}
		note := fmt.Sprintf("%s/%d is reserved and routed to this VM, but the guest was not changed because its current address is not managed by the panel. Add %s/%d inside the guest.",
			hostOnlyIP(created.IPAddress), prefixFromCIDR(pool.CIDR), hostOnlyIP(created.IPAddress), prefixFromCIDR(pool.CIDR))
		_ = s.db.WithContext(ctx).Table("vms").Where("id = ?", vm.ID).
			Updates(map[string]interface{}{"guest_network_note": note, "guest_network_pending": false}).Error
		if cerr := s.enqueueNetworkConfigJob(ctx, vm, first); cerr != nil {
			return created, fmt.Errorf("address assigned but node configuration could not be queued: %w", cerr)
		}
		return created, nil
	}
	if cerr := s.enqueueNetworkConfig(ctx, vm, primary, primaryPool); cerr != nil {
		return created, fmt.Errorf("address assigned but node configuration could not be queued: %w", cerr)
	}
	return created, nil
}

// AssignIPv6Prefix delegates the next free prefix of pool poolID to the VM and
// pushes it to the node and into the guest. The VM must already have an IPv4
// interface: the prefix travels on that interface's network-config job, and
// the guest reconfigure that writes the address is the same one that writes
// the IPv4 config.
func (s *NetworkService) AssignIPv6Prefix(ctx context.Context, vmID, poolID string) (*VMIPv6, error) {
	if s.ipamService == nil {
		return nil, fmt.Errorf("address allocation is not configured")
	}
	vm, err := s.vmRepo.GetByID(ctx, vmID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("VM not found")
		}
		return nil, fmt.Errorf("failed to get VM: %w", err)
	}
	network, v4Pool, err := s.primaryNetworkWithPool(ctx, vm.ID)
	if err != nil {
		return nil, err
	}

	// One IPv6 per VM, of either kind: the guest and the node are set up for
	// a routed prefix or for an address on a shared subnet, not both.
	if have, herr := vmIPv6(ctx, s.db, vm.ID); herr != nil {
		return nil, herr
	} else if have != nil {
		return nil, ErrVMAlreadyHasIPv6Prefix
	}
	if err := checkVMAllowance(ctx, s.db, vm, 0, func(p *models.Plan) *int { return p.MaxExtraIPv6 }, "IPv6", "IPv6", ""); err != nil {
		return nil, err
	}
	var pool models.IPPool
	if err := s.db.WithContext(ctx).First(&pool, "id = ?", poolID).Error; err != nil {
		return nil, ErrIPPoolNotFound
	}
	if pool.Family != models.IPFamilyIPv6 {
		return nil, fmt.Errorf("that pool is not an IPv6 pool")
	}

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if pool.IsDelegated() {
			_, aerr := s.ipamService.AllocateIPv6PrefixInTx(ctx, tx, poolID, vm.ID, vm.NodeID)
			return aerr
		}
		// A shared subnet: take one address from it, as an IPv4 pool would.
		if strings.TrimSpace(pool.Gateway) == "" || pool.Gateway == models.IPv6LinkLocalGateway {
			return fmt.Errorf("pool %s needs its router's address as the gateway before single addresses can be assigned from it", pool.Name)
		}
		_, aerr := s.ipamService.AllocateAddressInTx(ctx, tx, &AllocateIPAddressRequest{PoolID: poolID, NodeID: &vm.NodeID, VMID: &vm.ID})
		return aerr
	})
	if err != nil {
		return nil, err
	}
	created, err := vmIPv6(ctx, s.db, vm.ID)
	if err != nil || created == nil {
		return nil, fmt.Errorf("IPv6 was assigned but could not be read back: %v", err)
	}
	if cerr := s.enqueueNetworkConfig(ctx, vm, network, v4Pool); cerr != nil {
		return created, fmt.Errorf("IPv6 assigned but node configuration could not be queued: %w", cerr)
	}
	return created, nil
}

// ReleaseIPv6Prefix returns the VM's delegated prefix to its pool and re-pushes
// the remaining config so the host route and guest address go away.
func (s *NetworkService) ReleaseIPv6Prefix(ctx context.Context, vmID string) error {
	if s.ipamService == nil {
		return fmt.Errorf("address allocation is not configured")
	}
	vm, err := s.vmRepo.GetByID(ctx, vmID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("VM not found")
		}
		return fmt.Errorf("failed to get VM: %w", err)
	}
	if err := s.ipamService.ReleaseIPv6PrefixByVMInTx(ctx, s.db, vm.ID); err != nil {
		return err
	}
	// And an address taken from a shared subnet, which is an ordinary IPAM row.
	if err := s.db.WithContext(ctx).Exec(
		"UPDATE ip_addresses SET status = 'available', vm_id = NULL WHERE vm_id = ? AND family = ? AND delivery_mode = 'direct' AND pool_id IN (SELECT id FROM ip_pools WHERE delegated_prefix_len IS NULL)",
		vm.ID, models.IPFamilyIPv6).Error; err != nil {
		return fmt.Errorf("failed to release the IPv6 address: %w", err)
	}
	network, v4Pool, err := s.primaryNetworkWithPool(ctx, vm.ID)
	if err != nil {
		// Nothing left to configure on the host; the row is gone, which is the
		// release itself.
		return nil
	}
	if cerr := s.enqueueNetworkConfig(ctx, vm, network, v4Pool); cerr != nil {
		return fmt.Errorf("prefix released but node configuration could not be queued: %w", cerr)
	}
	return nil
}

// primaryNetworkWithPool returns the VM's first interface and the IPAM pool
// its address came from — what a guest reconfigure needs (prefix + gateway).
func (s *NetworkService) primaryNetworkWithPool(ctx context.Context, vmID string) (*models.Network, *models.IPPool, error) {
	network, err := s.networkRepo.GetByVMID(ctx, vmID)
	if err != nil {
		return nil, nil, fmt.Errorf("VM has no IPv4 interface to carry the IPv6 prefix on")
	}
	var addr models.IPAddress
	if err := s.db.WithContext(ctx).Where("vm_id = ? AND address = ?", vmID, hostOnlyIP(network.IPAddress)).First(&addr).Error; err != nil {
		return nil, nil, fmt.Errorf("the VM's address %s is not tracked by IPAM", network.IPAddress)
	}
	var pool models.IPPool
	if err := s.db.WithContext(ctx).Where("id = ?", addr.PoolID).First(&pool).Error; err != nil {
		return nil, nil, fmt.Errorf("pool of %s could not be loaded: %w", network.IPAddress, err)
	}
	return network, &pool, nil
}

// ReleaseIPAddress takes an address off a VM and returns it to its pool.
//
// The interface must belong to the VM named in the request — checked rather than
// assumed, because the id comes from the caller and releasing another tenant's
// address would be both a leak and an outage.
func (s *NetworkService) ReleaseIPAddress(ctx context.Context, vmID, networkID string) error {
	if s.ipamService == nil {
		return fmt.Errorf("address allocation is not configured")
	}

	vm, err := s.vmRepo.GetByID(ctx, vmID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("VM not found")
		}
		return fmt.Errorf("failed to get VM: %w", err)
	}

	var network models.Network
	if err := s.db.WithContext(ctx).
		Where("id = ? AND vm_id = ?", networkID, vmID).
		First(&network).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrVMHasNoSuchInterface
		}
		return err
	}
	if s.strandsIPv6(ctx, vmID, networkID) {
		return ErrIPv6NeedsIPv4
	}

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if derr := tx.Delete(&models.Network{}, "id = ?", networkID).Error; derr != nil {
			return derr
		}
		// Free the address itself, not just the interface record. Leaving it
		// marked as assigned is how a pool silently runs out while showing free
		// space.
		return tx.Model(&models.IPAddress{}).
			Where("address = ? AND vm_id = ?", network.IPAddress, vmID).
			Updates(map[string]any{
				"status": models.IPAddressStatusAvailable,
				"vm_id":  nil,
			}).Error
	})
	if err != nil {
		return err
	}

	// Re-push whatever the VM has left, so the host stops routing and allowing
	// the address it no longer owns; with nothing left, every host rule goes.
	// When the rest is managed here the guest drops the address too, so it
	// does not answer for it once someone else holds it.
	var rerr error
	if primary, pool, perr := s.primaryNetworkWithPool(ctx, vm.ID); perr == nil {
		rerr = s.enqueueNetworkConfig(ctx, vm, primary, pool)
	} else if _, gerr := s.networkRepo.GetByVMID(ctx, vm.ID); errors.Is(gerr, gorm.ErrRecordNotFound) {
		rerr = s.enqueueNetworkClear(ctx, vm)
	} else {
		rerr = s.enqueueNetworkResync(ctx, vm)
	}
	if rerr != nil {
		return fmt.Errorf("address released but node configuration could not be queued: %w", rerr)
	}
	return nil
}

// strandsIPv6 reports that releasing networkID would leave the VM with IPv6 and
// no IPv4 interface. The node configures IPv6 only alongside an IPv4 address,
// so the release would stop routing an IPv6 the VM is still assigned.
func (s *NetworkService) strandsIPv6(ctx context.Context, vmID, networkID string) bool {
	var others int64
	if err := s.db.WithContext(ctx).Model(&models.Network{}).
		Where("vm_id = ? AND id <> ?", vmID, networkID).Count(&others).Error; err != nil || others > 0 {
		return false
	}
	v6, err := vmIPv6(ctx, s.db, vmID)
	return err == nil && v6 != nil
}
