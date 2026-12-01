package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	panelclient "github.com/maburvm/panel/internal/panel/client"
	"github.com/maburvm/panel/internal/panel/repository"
	pb "github.com/maburvm/panel/internal/shared/grpc/pb/api/proto"
	"github.com/maburvm/panel/internal/shared/models"
	"github.com/maburvm/panel/internal/shared/queue"
	"github.com/riverqueue/river"
	"gorm.io/gorm"
)

// Common errors for network operations
var (
	ErrNetworkNotFound      = fmt.Errorf("network not found")
	ErrNetworkAlreadyExists = fmt.Errorf("network already exists for this VM")
	ErrIPAlreadyInUse       = fmt.Errorf("IP address already in use")
	ErrFirewallRuleNotFound = fmt.Errorf("firewall rule not found")
	ErrPortForwardNotFound  = fmt.Errorf("port forward not found")
	ErrPortAlreadyInUse     = fmt.Errorf("external port already in use")
	ErrPortForwardLimit     = fmt.Errorf("port forward limit reached")
	ErrFirewallRuleLimit    = fmt.Errorf("firewall rule limit reached")
	ErrInvalidVLANID        = fmt.Errorf("invalid VLAN ID (must be 1-4094)")
	ErrInvalidBandwidth     = fmt.Errorf("invalid bandwidth limit")
	ErrInvalidPortRange     = fmt.Errorf("invalid port range")
	ErrInvalidFirewallRule  = fmt.Errorf("invalid firewall rule")
	ErrInvalidPolicy        = fmt.Errorf("invalid policy")
)

// NetworkService handles network-related operations
type NetworkService struct {
	db           *gorm.DB
	networkRepo  *repository.NetworkRepository
	firewallRepo *repository.FirewallRepository
	vmRepo       *repository.VMRepository
	nodeRepo     *repository.NodeRepository
	riverClient  *river.Client[pgx.Tx]
	// ipamService is optional: without it the service still manages interfaces
	// that already exist, it just cannot allocate new addresses.
	ipamService *IPAMService
	// agent reaches node agents, for changing a VM's network cards.
	agent AgentDialer
}

// NewNetworkService creates a new NetworkService instance
func NewNetworkService(
	db *gorm.DB,
	networkRepo *repository.NetworkRepository,
	firewallRepo *repository.FirewallRepository,
	vmRepo *repository.VMRepository,
	nodeRepo *repository.NodeRepository,
	riverClient *river.Client[pgx.Tx],
) *NetworkService {
	return &NetworkService{
		db:           db,
		networkRepo:  networkRepo,
		firewallRepo: firewallRepo,
		vmRepo:       vmRepo,
		nodeRepo:     nodeRepo,
		riverClient:  riverClient,
	}
}

// AddNetworkRequest contains data for adding a network interface to a VM
type AddNetworkRequest struct {
	IPAddress      string `json:"ip_address" validate:"required,ip"`
	BandwidthLimit int64  `json:"bandwidth_limit,omitempty" validate:"omitempty,min=0"`
	VLANID         *int   `json:"vlan_id,omitempty" validate:"omitempty,min=1,max=4094"`
}

// AddNetworkResponse contains the created network data
type AddNetworkResponse struct {
	Network *models.Network `json:"network"`
}

// AddNetworkInterface adds a network interface to a VM
func (s *NetworkService) AddNetworkInterface(ctx context.Context, vmID string, req *AddNetworkRequest) (*AddNetworkResponse, error) {
	// Verify VM exists
	vm, err := s.vmRepo.GetByID(ctx, vmID)
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("VM not found")
		}
		return nil, fmt.Errorf("failed to get VM: %w", err)
	}

	// Validate IP address format
	if net.ParseIP(req.IPAddress) == nil {
		return nil, ErrInvalidIPAddress
	}

	// Check if IP is already in use
	exists, err := s.networkRepo.IPAddressExists(ctx, req.IPAddress)
	if err != nil {
		return nil, fmt.Errorf("failed to check IP existence: %w", err)
	}
	if exists {
		return nil, ErrIPAlreadyInUse
	}

	// Create network
	network := &models.Network{
		VMID:           vmID,
		IPAddress:      req.IPAddress,
		BandwidthLimit: req.BandwidthLimit,
		VLANID:         req.VLANID,
	}

	// Validate network struct
	if errs := network.Validate(); len(errs) > 0 {
		return nil, fmt.Errorf("validation failed: %v", errs)
	}

	// Save to database
	if err := s.networkRepo.Create(ctx, network); err != nil {
		return nil, fmt.Errorf("failed to create network: %w", err)
	}

	// Enqueue network config job to agent
	if err := s.enqueueNetworkConfigJob(ctx, vm, network); err != nil {
		// Log error but don't fail the request
		slog.Default().Warn("failed to enqueue network config job", "error", err)
	}

	return &AddNetworkResponse{Network: network}, nil
}

// SetBandwidthRequest contains data for setting bandwidth limit.
// BandwidthLimit is in Mbps; 0 means unlimited and 10000 (10 Gbps) is the
// ceiling, matching the VM-creation bandwidth bound.
type SetBandwidthRequest struct {
	BandwidthLimit int64 `json:"bandwidth_limit" validate:"min=0,max=10000"`
}

// SetBandwidthLimit sets the bandwidth limit for a network interface
func (s *NetworkService) SetBandwidthLimit(ctx context.Context, vmID string, networkID string, req *SetBandwidthRequest) error {
	// Verify VM exists
	vm, err := s.vmRepo.GetByID(ctx, vmID)
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return fmt.Errorf("VM not found")
		}
		return fmt.Errorf("failed to get VM: %w", err)
	}

	// Get network
	network, err := s.networkRepo.GetByID(ctx, networkID)
	if err != nil {
		return ErrNetworkNotFound
	}

	// Verify network belongs to VM
	if network.VMID != vmID {
		return ErrNetworkNotFound
	}

	// Update bandwidth limit
	if err := s.networkRepo.UpdateBandwidthLimit(ctx, networkID, req.BandwidthLimit); err != nil {
		return fmt.Errorf("failed to update bandwidth limit: %w", err)
	}

	// Enqueue bandwidth config job to agent
	network.BandwidthLimit = req.BandwidthLimit
	if err := s.enqueueNetworkConfigJob(ctx, vm, network); err != nil {
		slog.Default().Warn("failed to enqueue bandwidth config job", "error", err)
	}

	return nil
}

// ApplyLiveBandwidth pushes a live interface speed (Mbps) to a VM's primary
// network WITHOUT changing the stored BandwidthLimit. Bandwidth quota
// enforcement uses this to throttle a VM (and later restore it) while keeping
// the VM's normal provisioned speed on record. 0 = unlimited. Firewall rules
// and VLAN are preserved (the same full network-config job the admin path uses).
func (s *NetworkService) ApplyLiveBandwidth(ctx context.Context, vmID string, mbps int64) error {
	vm, err := s.vmRepo.GetByID(ctx, vmID)
	if err != nil {
		return fmt.Errorf("failed to get VM: %w", err)
	}
	network, err := s.networkRepo.GetByVMID(ctx, vmID)
	if err != nil {
		return ErrNetworkNotFound
	}
	netCopy := *network
	netCopy.BandwidthLimit = mbps
	// enqueueNetworkConfigJob loads the full firewall set at the chokepoint, so a
	// live bandwidth change no longer risks wiping the firewall.
	return s.enqueueNetworkConfigJob(ctx, vm, &netCopy)
}

// AddPortForwardRequest contains data for adding a port forward rule
type AddPortForwardRequest struct {
	ExternalPort int    `json:"external_port" validate:"required,min=1,max=65535"`
	InternalPort int    `json:"internal_port" validate:"required,min=1,max=65535"`
	Protocol     string `json:"protocol,omitempty" validate:"omitempty,oneof=tcp udp"`
	SourceIP     string `json:"source_ip,omitempty" validate:"omitempty,ip_or_cidr"`
}

// AddPortForwardResponse contains the created port forward data
type AddPortForwardResponse struct {
	PortForward *models.PortForward `json:"port_forward"`
}

// AddPortForward adds a port forwarding (NAT) rule to a VM
func (s *NetworkService) AddPortForward(ctx context.Context, vmID string, networkID string, req *AddPortForwardRequest) (*AddPortForwardResponse, error) {
	// Verify VM exists
	vm, err := s.vmRepo.GetByID(ctx, vmID)
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("VM not found")
		}
		return nil, fmt.Errorf("failed to get VM: %w", err)
	}

	// Get network
	network, err := s.networkRepo.GetByID(ctx, networkID)
	if err != nil {
		return nil, ErrNetworkNotFound
	}

	// Verify network belongs to VM
	if network.VMID != vmID {
		return nil, ErrNetworkNotFound
	}

	// Set defaults
	if req.Protocol == "" {
		req.Protocol = "tcp"
	}
	if req.SourceIP == "" {
		req.SourceIP = "0.0.0.0/0"
	}

	var portForward *models.PortForward
	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		portForward, err = addPortForwardTx(ctx, tx, vm, networkID, req)
		return err
	}); err != nil {
		return nil, err
	}

	// Enqueue full network resync (ReplaceAll) so the new DNAT is applied on the host.
	if err := s.enqueueNetworkResync(ctx, vm); err != nil {
		slog.Default().Warn("failed to enqueue network resync", "error", err)
	}

	return &AddPortForwardResponse{PortForward: portForward}, nil
}

// addPortForwardTx checks and records a forward under the node's port lock,
// so a NAT VM's new block and a forward never take the same port.
func addPortForwardTx(ctx context.Context, tx *gorm.DB, vm *models.VM, networkID string, req *AddPortForwardRequest) (*models.PortForward, error) {
	if err := lockNodePorts(ctx, tx, vm.NodeID); err != nil {
		return nil, err
	}
	db := tx.WithContext(ctx)

	// A NAT VM forwards only ports of its own block, and nobody takes a port
	// inside another VM's block.
	block, err := natBlock(ctx, tx, vm.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to read the VM's ports: %w", err)
	}
	if block != nil && !block.Contains(req.ExternalPort) {
		return nil, fmt.Errorf("%w: choose one from %d to %d", ErrPortOutsideBlock, block.StartPort, block.EndPort())
	}
	var inBlock int64
	if err := db.Model(&models.NATPortBlock{}).
		Where("node_id = ? AND vm_id <> ? AND start_port <= ? AND start_port + port_count - 1 >= ?", vm.NodeID, vm.ID, req.ExternalPort, req.ExternalPort).
		Count(&inBlock).Error; err != nil {
		return nil, fmt.Errorf("failed to check port: %w", err)
	}
	if inBlock > 0 {
		return nil, ErrPortAlreadyInUse
	}
	// The node's private network overlay listens on its own port.
	if p := overlayPort(ctx, tx, vm.NodeID); p > 0 && p == req.ExternalPort {
		return nil, ErrPortAlreadyInUse
	}
	// The node's hostname router listens on 80 and 443.
	if req.ExternalPort == 80 || req.ExternalPort == 443 {
		var routed int64
		if err := db.Table("vm_hostnames h").Joins("JOIN vms m ON m.id = h.vm_id AND m.deleted_at IS NULL").
			Where("m.node_id = ? AND h.verified_at IS NOT NULL", vm.NodeID).Count(&routed).Error; err != nil {
			return nil, fmt.Errorf("failed to check port: %w", err)
		}
		if routed > 0 {
			return nil, ErrPortAlreadyInUse
		}
	}

	// Every forward takes a port on the node's one public address away from the
	// other VMs there, so a VM may only hold so many; a NAT VM its whole block.
	var held int64
	if err := db.Model(&models.PortForward{}).Where("vm_id = ?", vm.ID).Count(&held).Error; err != nil {
		return nil, fmt.Errorf("failed to count port forwards: %w", err)
	}
	limit := PortForwardsPerVM(ctx, tx)
	if block != nil {
		limit = max(limit, 2*block.PortCount) // each port once per protocol
	}
	if held >= int64(limit) {
		return nil, fmt.Errorf("%w: a VM may have at most %d", ErrPortForwardLimit, limit)
	}

	// One VM per (port, protocol) on a node, whatever the source restriction:
	// two forwards on the same port would shadow each other on the node.
	var taken int64
	if err := db.Model(&models.PortForward{}).
		Where("node_id = ? AND external_port = ? AND protocol = ?", vm.NodeID, req.ExternalPort, req.Protocol).
		Count(&taken).Error; err != nil {
		return nil, fmt.Errorf("failed to check port: %w", err)
	}
	if taken > 0 {
		return nil, ErrPortAlreadyInUse
	}

	portForward := &models.PortForward{
		VMID:         vm.ID,
		NetworkID:    networkID,
		NodeID:       vm.NodeID,
		ExternalPort: req.ExternalPort,
		InternalPort: req.InternalPort,
		Protocol:     req.Protocol,
		SourceIP:     req.SourceIP,
	}

	// Validate
	if errs := portForward.Validate(); len(errs) > 0 {
		return nil, fmt.Errorf("validation failed: %v", errs)
	}

	if err := db.Create(portForward).Error; err != nil {
		// Two requests for the same port at once: the unique index decides.
		if strings.Contains(err.Error(), "idx_port_forwards_node_port") {
			return nil, ErrPortAlreadyInUse
		}
		return nil, fmt.Errorf("failed to create port forward: %w", err)
	}
	return portForward, nil
}

// lockNodePorts serialises changes to a node's public ports until the
// transaction ends (Postgres; a test database has one writer anyway).
func lockNodePorts(ctx context.Context, tx *gorm.DB, nodeID string) error {
	if tx.Dialector.Name() != "postgres" {
		return nil
	}
	if err := tx.WithContext(ctx).Exec("SELECT pg_advisory_xact_lock(hashtext(?))", "maburvm-nat-ports:"+nodeID).Error; err != nil {
		return fmt.Errorf("failed to lock the node's ports: %w", err)
	}
	return nil
}

// RemovePortForward removes a port forwarding rule
func (s *NetworkService) RemovePortForward(ctx context.Context, vmID string, networkID string, forwardID string) error {
	// Verify VM exists
	vm, err := s.vmRepo.GetByID(ctx, vmID)
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return fmt.Errorf("VM not found")
		}
		return fmt.Errorf("failed to get VM: %w", err)
	}

	// Get port forward
	var portForward models.PortForward
	if err := s.db.WithContext(ctx).Where("id = ? AND vm_id = ? AND network_id = ?", forwardID, vmID, networkID).First(&portForward).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return ErrPortForwardNotFound
		}
		return fmt.Errorf("failed to get port forward: %w", err)
	}

	// Delete from database
	if err := s.db.WithContext(ctx).Delete(&portForward).Error; err != nil {
		return fmt.Errorf("failed to delete port forward: %w", err)
	}

	// Enqueue full network resync (ReplaceAll) so the removed DNAT is dropped on the host.
	if err := s.enqueueNetworkResync(ctx, vm); err != nil {
		slog.Default().Warn("failed to enqueue network resync", "error", err)
	}

	return nil
}

// primaryNetworkID returns the VM's primary (first) network interface ID, used
// as the default target for VM-level port forwarding.
func (s *NetworkService) primaryNetworkID(ctx context.Context, vmID string) (string, error) {
	netIface, err := s.networkRepo.GetByVMID(ctx, vmID)
	if err != nil {
		return "", ErrNetworkNotFound
	}
	return netIface.ID, nil
}

// AddPortForwardForVM adds a port forward to the VM's primary network interface.
// It backs the VM-level /vms/:id/port-forwards endpoint, which addresses port
// forwards by VM rather than by a specific interface.
func (s *NetworkService) AddPortForwardForVM(ctx context.Context, vmID string, req *AddPortForwardRequest) (*AddPortForwardResponse, error) {
	networkID, err := s.primaryNetworkID(ctx, vmID)
	if err != nil {
		return nil, err
	}
	return s.AddPortForward(ctx, vmID, networkID, req)
}

// GetPortForwardsForVM returns all of a VM's port forwards across its interfaces.
func (s *NetworkService) GetPortForwardsForVM(ctx context.Context, vmID string) ([]models.PortForward, error) {
	var forwards []models.PortForward
	if err := s.db.WithContext(ctx).Where("vm_id = ?", vmID).Order("created_at DESC").Find(&forwards).Error; err != nil {
		return nil, fmt.Errorf("failed to list port forwards: %w", err)
	}
	return forwards, nil
}

// RemovePortForwardForVM removes a VM's port forward by ID, resolving the owning
// network interface from the record so callers needn't supply it.
func (s *NetworkService) RemovePortForwardForVM(ctx context.Context, vmID, forwardID string) error {
	var forward models.PortForward
	if err := s.db.WithContext(ctx).Where("id = ? AND vm_id = ?", forwardID, vmID).First(&forward).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return ErrPortForwardNotFound
		}
		return fmt.Errorf("failed to get port forward: %w", err)
	}
	return s.RemovePortForward(ctx, vmID, forward.NetworkID, forwardID)
}

// FirewallEnforcement says whether the VM's node applies firewall rules to
// bridged guest traffic, as the node last reported: models.FirewallEnforced,
// FirewallOff or FirewallUnknown. Anything unreadable is unknown, so a VM's
// rules are never shown as working on a guess.
func (s *NetworkService) FirewallEnforcement(ctx context.Context, vmID string) string {
	var state string
	if err := s.db.WithContext(ctx).
		Raw("SELECT n.firewall_enforcement FROM nodes n JOIN vms v ON v.node_id = n.id WHERE v.id = ?", vmID).
		Scan(&state).Error; err != nil {
		return models.FirewallUnknown
	}
	switch state {
	case models.FirewallEnforced, models.FirewallOff:
		return state
	}
	return models.FirewallUnknown
}

// AddFirewallRuleRequest contains data for adding a firewall rule
type AddFirewallRuleRequest struct {
	Protocol  string `json:"protocol" validate:"required,oneof=tcp udp icmp all"`
	PortRange string `json:"port_range,omitempty" validate:"omitempty,port_range"`
	Action    string `json:"action" validate:"required,oneof=allow deny reject"`
	Direction string `json:"direction" validate:"required,oneof=inbound outbound"`
	SourceIP  string `json:"source_ip,omitempty" validate:"omitempty,ip_or_cidr"`
	Priority  int    `json:"priority" validate:"required,min=1,max=1000"`
	ICMPType  string `json:"icmp_type,omitempty"`
	Log       bool   `json:"log,omitempty"`
	Family    string `json:"family,omitempty"`
}

// AddFirewallRuleResponse contains the created firewall rule data
type AddFirewallRuleResponse struct {
	FirewallRule *models.FirewallRule `json:"firewall_rule"`
}

// AddFirewallRule adds a firewall rule to a VM
func (s *NetworkService) AddFirewallRule(ctx context.Context, vmID string, req *AddFirewallRuleRequest) (*AddFirewallRuleResponse, error) {
	// Verify VM exists
	vm, err := s.vmRepo.GetByID(ctx, vmID)
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("VM not found")
		}
		return nil, fmt.Errorf("failed to get VM: %w", err)
	}

	// Set defaults
	if req.SourceIP == "" {
		req.SourceIP = "0.0.0.0/0"
	}

	held, err := s.firewallRepo.CountEffectiveByVMID(ctx, vmID)
	if err != nil {
		return nil, fmt.Errorf("failed to count firewall rules: %w", err)
	}
	if limit := FirewallRulesPerVM(ctx, s.db); held >= int64(limit) {
		return nil, fmt.Errorf("%w: a VM may have at most %d", ErrFirewallRuleLimit, limit)
	}

	// Create firewall rule
	rule := &models.FirewallRule{
		VMID:      vmID,
		Protocol:  req.Protocol,
		PortRange: req.PortRange,
		Action:    req.Action,
		Direction: req.Direction,
		SourceIP:  req.SourceIP,
		Priority:  req.Priority,
		ICMPType:  strings.TrimSpace(req.ICMPType),
		Log:       req.Log,
		Family:    req.Family,
	}

	// Validate
	if errs := rule.Validate(); len(errs) > 0 {
		return nil, fmt.Errorf("%w: %v", ErrInvalidFirewallRule, errs)
	}

	// Save to database
	if err := s.firewallRepo.Create(ctx, rule); err != nil {
		return nil, fmt.Errorf("failed to create firewall rule: %w", err)
	}

	// Enqueue full network resync (ReplaceAll) so the firewall rule is enforced on the host.
	if err := s.enqueueNetworkResync(ctx, vm); err != nil {
		slog.Default().Warn("failed to enqueue network resync", "error", err)
	}

	return &AddFirewallRuleResponse{FirewallRule: rule}, nil
}

// RemoveFirewallRule removes a firewall rule from a VM
func (s *NetworkService) RemoveFirewallRule(ctx context.Context, vmID string, ruleID string) error {
	// Verify VM exists
	vm, err := s.vmRepo.GetByID(ctx, vmID)
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return fmt.Errorf("VM not found")
		}
		return fmt.Errorf("failed to get VM: %w", err)
	}

	// Get firewall rule
	rule, err := s.firewallRepo.GetByID(ctx, ruleID)
	if err != nil {
		return ErrFirewallRuleNotFound
	}

	// Verify rule belongs to VM
	if rule.VMID != vmID {
		return ErrFirewallRuleNotFound
	}

	// Delete from database
	if err := s.firewallRepo.Delete(ctx, ruleID); err != nil {
		return fmt.Errorf("failed to delete firewall rule: %w", err)
	}

	// Enqueue full network resync (ReplaceAll) so the remaining rules are re-applied on the host.
	if err := s.enqueueNetworkResync(ctx, vm); err != nil {
		slog.Default().Warn("failed to enqueue network resync", "error", err)
	}

	return nil
}

// SetVLANRequest contains data for setting VLAN ID
type SetVLANRequest struct {
	VLANID int `json:"vlan_id" validate:"required,min=1,max=4094"`
}

// SetVLAN sets the VLAN ID for a network interface
func (s *NetworkService) SetVLAN(ctx context.Context, vmID string, networkID string, req *SetVLANRequest) error {
	// Verify VM exists
	vm, err := s.vmRepo.GetByID(ctx, vmID)
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return fmt.Errorf("VM not found")
		}
		return fmt.Errorf("failed to get VM: %w", err)
	}

	// Get network
	network, err := s.networkRepo.GetByID(ctx, networkID)
	if err != nil {
		return ErrNetworkNotFound
	}

	// Verify network belongs to VM
	if network.VMID != vmID {
		return ErrNetworkNotFound
	}

	if req.VLANID < 0 || req.VLANID > 4094 {
		return fmt.Errorf("VLAN ID must be between 1 and 4094, or 0 for none")
	}
	// Update VLAN ID. 0 clears it: the VM goes back to the untagged network.
	var vlan *int
	if req.VLANID > 0 {
		v := req.VLANID
		vlan = &v
	}
	if err := s.networkRepo.UpdateVLANID(ctx, networkID, vlan); err != nil {
		return fmt.Errorf("failed to update VLAN ID: %w", err)
	}

	// Enqueue VLAN config job to agent
	network.VLANID = vlan
	if err := s.enqueueNetworkConfigJob(ctx, vm, network); err != nil {
		slog.Default().Warn("failed to enqueue VLAN config job", "error", err)
	}

	return nil
}

// GetNetworkInterfaces returns all network interfaces for a VM
func (s *NetworkService) GetNetworkInterfaces(ctx context.Context, vmID string) ([]models.Network, error) {
	// Verify VM exists
	if _, err := s.vmRepo.GetByID(ctx, vmID); err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fmt.Errorf("VM not found")
		}
		return nil, fmt.Errorf("failed to get VM: %w", err)
	}

	return s.networkRepo.ListByVMID(ctx, vmID)
}

// NetworkInterfaceDetail enriches a VM interface with the gateway, netmask,
// bridge and rDNS resolved from the owning IPAM pool/address, so the VM detail
// page can show full per-IP networking.
type NetworkInterfaceDetail struct {
	models.Network
	Gateway string `json:"gateway,omitempty"`
	Netmask string `json:"netmask,omitempty"`
	Bridge  string `json:"bridge,omitempty"`
	RDNS    string `json:"rdns,omitempty"`
	PoolID  string `json:"pool_id,omitempty"`
}

// GetNetworkInterfaceDetails returns a VM's interfaces enriched with gateway,
// netmask, bridge and rDNS looked up from the IPAM tables by matching each
// interface IP to a managed address and its pool. Enrichment is best-effort:
// interfaces whose IP isn't tracked in IPAM still return with the base fields.
func (s *NetworkService) GetNetworkInterfaceDetails(ctx context.Context, vmID string) ([]NetworkInterfaceDetail, error) {
	nets, err := s.GetNetworkInterfaces(ctx, vmID)
	if err != nil {
		return nil, err
	}

	// Fall back to the agent's live view when no interface is recorded in the DB
	// (e.g. DHCP VMs created without a pool, imports, or pre-existing VMs) so the
	// UI reflects the addresses the VM actually has rather than showing nothing.
	if len(nets) == 0 {
		nets = s.liveVMInterfaces(ctx, vmID)
	}

	// Load IPAM addresses assigned to this VM, indexed by host address.
	var addrs []models.IPAddress
	if err := s.db.WithContext(ctx).Where("vm_id = ?", vmID).Find(&addrs).Error; err != nil {
		return nil, fmt.Errorf("failed to load IPAM addresses: %w", err)
	}
	addrByIP := make(map[string]models.IPAddress, len(addrs))
	poolIDs := make([]string, 0, len(addrs))
	seenPool := make(map[string]bool)
	for _, a := range addrs {
		addrByIP[hostOnlyIP(a.Address)] = a
		if a.PoolID != "" && !seenPool[a.PoolID] {
			seenPool[a.PoolID] = true
			poolIDs = append(poolIDs, a.PoolID)
		}
	}

	pools := make(map[string]models.IPPool)
	if len(poolIDs) > 0 {
		var ps []models.IPPool
		if err := s.db.WithContext(ctx).Where("id IN ?", poolIDs).Find(&ps).Error; err != nil {
			return nil, fmt.Errorf("failed to load IP pools: %w", err)
		}
		for _, p := range ps {
			pools[p.ID] = p
		}
	}

	// Per-pool: load all CIDR-matching pools so interfaces whose IP
	// isn't explicitly assigned (e.g. pre-existing networks or imports) still
	// get gateway, netmask and bridge from the owning pool.
	var allPools []models.IPPool
	// NOTE: `cidr` is a Postgres cidr-typed column. Comparing it to '' (e.g.
	// `cidr != ''`) makes Postgres cast '' to cidr and fail with "invalid input
	// syntax for type inet", which 500'd this whole endpoint (SQLite in tests
	// tolerates it, Postgres in prod does not). An unset cidr is NULL, so
	// IS NOT NULL alone is the correct and sufficient filter.
	if err := s.db.WithContext(ctx).Where("cidr IS NOT NULL AND deleted_at IS NULL").Find(&allPools).Error; err != nil {
		return nil, fmt.Errorf("failed to load all IP pools: %w", err)
	}

	out := make([]NetworkInterfaceDetail, len(nets))
	for i, n := range nets {
		d := NetworkInterfaceDetail{Network: n}
		ip := hostOnlyIP(n.IPAddress)
		if a, ok := addrByIP[ip]; ok {
			d.RDNS = a.RDNS
			d.PoolID = a.PoolID
			if p, ok := pools[a.PoolID]; ok {
				d.Gateway = p.Gateway
				d.Bridge = p.Bridge
				d.Netmask = netmaskFromCIDR(p.CIDR)
			}
		} else {
			// Lazy CIDR match: find the first pool whose CIDR contains this IP.
			parsedIP := net.ParseIP(ip)
			if parsedIP != nil {
				for _, p := range allPools {
					_, ipnet, err := net.ParseCIDR(p.CIDR)
					if err != nil {
						continue
					}
					if ipnet.Contains(parsedIP) {
						d.Gateway = p.Gateway
						d.Bridge = p.Bridge
						d.Netmask = netmaskFromCIDR(p.CIDR)
						d.PoolID = p.ID
						break
					}
				}
			}
		}
		// Last-resort per-IP display fallback: when an imported/pre-existing
		// interface has no IPAM pool yet, infer common IPv4 /24 details so the VM page
		// still shows usable network information instead of blank columns. Operators
		// can later attach the IP to a real IP pool to override these values.
		if d.Gateway == "" && d.Netmask == "" {
			d.Gateway, d.Netmask = inferIPv4NetworkDefaults(ip)
		}

		out[i] = d
	}
	return out, nil
}

// liveVMInterfaces queries the agent for the VM's current addresses and returns
// synthesized interface records. Best-effort: returns nil when the VM isn't
// running, the node is unreachable, or no usable address is reported.
func (s *NetworkService) liveVMInterfaces(ctx context.Context, vmID string) []models.Network {
	vm, err := s.vmRepo.GetByID(ctx, vmID)
	if err != nil || vm.Status != models.VMStatusRunning {
		return nil
	}
	node, err := s.nodeRepo.GetByID(ctx, vm.NodeID)
	if err != nil {
		return nil
	}
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := grpc.DialContext(dialCtx, fmt.Sprintf("%s:50051", node.IPAddress),
		grpc.WithTransportCredentials(panelclient.NodeTLSCredentials(node.ID, node.IPAddress)),
		grpc.WithBlock(),
	)
	if err != nil {
		return nil
	}
	defer conn.Close()
	authCtx := metadata.NewOutgoingContext(ctx, metadata.New(map[string]string{"authorization": "Bearer " + node.Token}))
	resp, err := pb.NewNodeAgentClient(conn).GetVMStatus(authCtx, &pb.VMStatusRequest{VmId: vmID})
	if err != nil || resp == nil {
		return nil
	}
	var out []models.Network
	for _, ip := range resp.IpAddresses {
		ip = strings.TrimSpace(ip)
		if ip == "" || strings.HasPrefix(ip, "127.") || ip == "::1" {
			continue
		}
		out = append(out, models.Network{VMID: vmID, IPAddress: ip})
	}
	return out
}

// hostOnlyIP strips any /prefix from an inet string
// ("203.0.113.10/24" -> "203.0.113.10").
func hostOnlyIP(ip string) string {
	if i := strings.IndexByte(ip, '/'); i >= 0 {
		return ip[:i]
	}
	return ip
}

// prefixFromCIDR returns the CIDR prefix length (e.g. 24) for a pool CIDR, or 0
// when it can't be parsed.
func prefixFromCIDR(cidr string) int {
	if cidr == "" {
		return 0
	}
	_, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return 0
	}
	ones, _ := ipnet.Mask.Size()
	return ones
}

// netmaskFromCIDR returns the dotted-decimal netmask for an IPv4 CIDR, or the
// "/prefix" length for IPv6. Empty string when cidr can't be parsed.
func netmaskFromCIDR(cidr string) string {
	if cidr == "" {
		return ""
	}
	_, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return ""
	}
	if len(ipnet.Mask) == net.IPv4len {
		return fmt.Sprintf("%d.%d.%d.%d", ipnet.Mask[0], ipnet.Mask[1], ipnet.Mask[2], ipnet.Mask[3])
	}
	ones, _ := ipnet.Mask.Size()
	return fmt.Sprintf("/%d", ones)
}

func inferIPv4NetworkDefaults(ip string) (gateway string, netmask string) {
	parsed := net.ParseIP(ip).To4()
	if parsed == nil {
		return "", ""
	}
	return fmt.Sprintf("%d.%d.%d.1", parsed[0], parsed[1], parsed[2]), "255.255.255.0"
}

// GetPortForwards returns all port forwards for a VM's network
func (s *NetworkService) GetPortForwards(ctx context.Context, vmID string, networkID string) ([]models.PortForward, error) {
	var portForwards []models.PortForward
	if err := s.db.WithContext(ctx).Where("vm_id = ? AND network_id = ?", vmID, networkID).Find(&portForwards).Error; err != nil {
		return nil, fmt.Errorf("failed to get port forwards: %w", err)
	}
	return portForwards, nil
}

// GetFirewallRules returns all firewall rules for a VM
func (s *NetworkService) GetFirewallRules(ctx context.Context, vmID string) ([]models.FirewallRule, error) {
	return s.firewallRepo.ListByVMID(ctx, vmID, 0, 0)
}

// ResyncNodeVMs pushes the full network config of every VM on a node again.
// The collector calls it when a node comes back after being offline: changes
// made meanwhile never reached it, since their jobs gave up on a dead node.
func (s *NetworkService) ResyncNodeVMs(ctx context.Context, nodeID string) int {
	var vms []models.VM
	if err := s.db.WithContext(ctx).Where("node_id = ?", nodeID).Find(&vms).Error; err != nil {
		return 0
	}
	n := 0
	for i := range vms {
		if err := s.enqueueNetworkResync(ctx, &vms[i]); err == nil {
			n++
		}
	}
	return n
}

// PoolVMs are the VMs holding an address of a pool.
func (s *NetworkService) PoolVMs(ctx context.Context, poolID string) []string {
	var ids []string
	_ = s.db.WithContext(ctx).Model(&models.IPAddress{}).Distinct("vm_id").
		Where("pool_id = ? AND vm_id IS NOT NULL", poolID).Pluck("vm_id", &ids).Error
	return ids
}

// ResyncPool sends the node config of every VM holding an address of a pool
// again, as a pool's DHCP switch needs. Errors are logged: the switch is saved.
func (s *NetworkService) ResyncPool(ctx context.Context, poolID string) {
	if _, err := s.ResyncVMs(ctx, s.PoolVMs(ctx, poolID)); err != nil {
		slog.WarnContext(ctx, "pool change not sent to every node yet", "pool_id", poolID, "error", err)
	}
}

// ResyncPoolSettled is ResyncPool for the VMs that are on their node
// already. One that is still being created is left out: there is nothing on
// the node to configure yet, and it is built with the pool's current settings.
func (s *NetworkService) ResyncPoolSettled(ctx context.Context, poolID string) {
	var ids []string
	if all := s.PoolVMs(ctx, poolID); len(all) > 0 {
		s.db.WithContext(ctx).Model(&models.VM{}).
			Where("id IN ? AND status NOT IN ?", all, []models.VMStatus{models.VMStatusCreating, models.VMStatusDeleting}).Pluck("id", &ids)
	}
	if _, err := s.ResyncVMs(ctx, ids); err != nil {
		slog.WarnContext(ctx, "pool change not sent to every node yet", "pool_id", poolID, "error", err)
	}
}

// resyncBatch is how many network-config jobs go to the queue in one insert.
const resyncBatch = 200

// ResyncVMs pushes the full network config of each VM again, queued in
// batches: a group edit reaches every VM it is attached to. VMs without an
// address are skipped (their rules apply when they get one). Returns how many
// jobs were queued.
func (s *NetworkService) ResyncVMs(ctx context.Context, vmIDs []string) (int, error) {
	if len(vmIDs) == 0 {
		return 0, nil
	}
	if s.riverClient == nil {
		return 0, fmt.Errorf("river client not initialized")
	}
	var vms []models.VM
	if err := s.db.WithContext(ctx).Where("id IN ?", vmIDs).Find(&vms).Error; err != nil {
		return 0, err
	}
	queued := 0
	var batch []river.InsertManyParams
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if _, err := s.riverClient.InsertMany(ctx, batch); err != nil {
			return err
		}
		queued += len(batch)
		batch = batch[:0]
		return nil
	}
	for i := range vms {
		params, ok, err := s.NetworkConfigParams(ctx, &vms[i])
		if err != nil {
			return queued, fmt.Errorf("VM %s: %w", vms[i].Hostname, err)
		}
		if !ok {
			continue
		}
		batch = append(batch, river.InsertManyParams{Args: queue.VMOperationJob{
			VMID: vms[i].ID, NodeID: vms[i].NodeID, Operation: queue.VMOpConfigureNetwork, Params: params,
		}})
		if len(batch) == resyncBatch {
			if err := flush(); err != nil {
				return queued, err
			}
		}
	}
	return queued, flush()
}

// SetFirewallDefault sets what the VM's firewall does with inbound traffic no
// rule matched (models.FirewallDefault*) and sends it to the node.
func (s *NetworkService) SetFirewallDefault(ctx context.Context, vmID, policy string) error {
	if policy != models.FirewallDefaultDrop && policy != models.FirewallDefaultAccept {
		return fmt.Errorf("%w: the default must be drop or accept", ErrInvalidPolicy)
	}
	return s.setVMNetworkColumn(ctx, vmID, "firewall_default", policy)
}

// SetSMTPBlocked blocks or allows the VM's outbound mail on port 25.
func (s *NetworkService) SetSMTPBlocked(ctx context.Context, vmID string, blocked bool) error {
	return s.setVMNetworkColumn(ctx, vmID, "smtp_blocked", blocked)
}

// setVMNetworkColumn writes one network policy column of a VM and pushes the
// VM's config. By table name: the model fields are read-only.
func (s *NetworkService) setVMNetworkColumn(ctx context.Context, vmID, column string, value interface{}) error {
	vm, err := s.vmRepo.GetByID(ctx, vmID)
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return fmt.Errorf("VM not found")
		}
		return fmt.Errorf("failed to get VM: %w", err)
	}
	if err := s.db.WithContext(ctx).Table("vms").Where("id = ?", vmID).Update(column, value).Error; err != nil {
		return fmt.Errorf("failed to save the VM's network policy: %w", err)
	}
	if err := s.enqueueNetworkResync(ctx, vm); err != nil {
		return fmt.Errorf("saved, but the node could not be told: %w", err)
	}
	return nil
}

// DismissGuestNetworkNote clears the note about an address change the guest
// did not take, once someone has dealt with it by hand.
func (s *NetworkService) DismissGuestNetworkNote(ctx context.Context, vmID string) error {
	return s.db.WithContext(ctx).Table("vms").Where("id = ?", vmID).
		Updates(map[string]interface{}{"guest_network_note": nil, "guest_network_pending": false}).Error
}

// vmNetworkPolicy reads the VM's firewall default and mail block.
func (s *NetworkService) vmNetworkPolicy(ctx context.Context, vmID string) (string, bool) {
	var row struct {
		FirewallDefault string
		SMTPBlocked     bool `gorm:"column:smtp_blocked"`
	}
	if err := s.db.WithContext(ctx).Table("vms").Select("firewall_default, smtp_blocked").Where("id = ?", vmID).Scan(&row).Error; err != nil {
		return models.FirewallDefaultDrop, false
	}
	if row.FirewallDefault == "" {
		row.FirewallDefault = models.FirewallDefaultDrop
	}
	return row.FirewallDefault, row.SMTPBlocked
}

// vmIPPrefixes maps each IPAM address of a VM to its pool's prefix length, so
// the guest can be given every address it holds.
func (s *NetworkService) vmIPPrefixes(ctx context.Context, vmID string) map[string]int {
	var rows []struct {
		Address string
		CIDR    string `gorm:"column:cidr"`
	}
	if err := s.db.WithContext(ctx).Table("ip_addresses a").Select("a.address, p.cidr").
		Joins("JOIN ip_pools p ON p.id = a.pool_id").Where("a.vm_id = ?", vmID).Scan(&rows).Error; err != nil {
		return nil
	}
	out := map[string]int{}
	for _, r := range rows {
		if n := prefixFromCIDR(r.CIDR); n > 0 {
			out[hostOnlyIP(r.Address)] = n
		}
	}
	return out
}

// enqueueNetworkConfigJob enqueues a job to configure network on the agent.
//
// The agent applies this with ReplaceAll semantics: it replaces the VM's
// entire network config (firewall, anti-spoof, VLAN, bandwidth, NAT) with
// exactly what this job carries. So this MUST always send the VM's FULL
// current firewall rule set — an attribute-only change (bandwidth/VLAN/anti-
// spoof) that omitted the rules would silently wipe the firewall and reopen
// blocked ports. Rules are loaded here, at the single chokepoint, so no caller
// can reintroduce that footgun by forgetting to pass them.
func (s *NetworkService) enqueueNetworkConfigJob(ctx context.Context, vm *models.VM, network *models.Network) error {
	return s.enqueueNetworkConfig(ctx, vm, network, nil)
}

// enqueueNetworkConfig is enqueueNetworkConfigJob plus, when pool is given, the
// gateway/prefix the guest itself must be reconfigured with.
func (s *NetworkService) enqueueNetworkConfig(ctx context.Context, vm *models.VM, network *models.Network, pool *models.IPPool) error {
	if s.riverClient == nil {
		return fmt.Errorf("river client not initialized")
	}
	paramsJSON, err := s.networkConfigParams(ctx, vm, network, pool)
	if err != nil {
		return err
	}

	job := queue.VMOperationJob{
		VMID:      vm.ID,
		NodeID:    vm.NodeID,
		Operation: queue.VMOpConfigureNetwork,
		Params:    paramsJSON,
	}

	_, err = s.riverClient.Insert(ctx, job, nil)
	return err
}

// NetworkConfigParams returns the VM's full network config as a configure
// network job carries it; false when the VM has no address to configure.
func (s *NetworkService) NetworkConfigParams(ctx context.Context, vm *models.VM) ([]byte, bool, error) {
	network, err := s.networkRepo.GetByVMID(ctx, vm.ID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	params, err := s.networkConfigParams(ctx, vm, network, nil)
	return params, err == nil, err
}

// networkConfigParams builds the job parameters of enqueueNetworkConfig.
func (s *NetworkService) networkConfigParams(ctx context.Context, vm *models.VM, network *models.Network, pool *models.IPPool) ([]byte, error) {
	// Always send the complete rule set; ReplaceAll drops anything not present.
	// On load failure do NOT enqueue: a partial config would wipe the firewall.
	// The DB change is already persisted; the full state goes out again when
	// the node next comes back from offline (ResyncNodeVMs) or the VM changes.
	rules, err := s.firewallRepo.ListEffectiveByVMID(ctx, vm.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to load firewall rules for network config: %w", err)
	}

	params := NetworkConfigParams{
		IPAddress:      network.IPAddress,
		BandwidthLimit: network.BandwidthLimit,
		VLANID:         network.VLANID,
		AntiSpoofing:   network.AntiSpoofing,
		FirewallRules:  rules,
	}
	params.FirewallDefault, params.BlockSMTP = s.vmNetworkPolicy(ctx, vm.ID)
	// An abuse rate limit in force holds the speed down in every job, so an
	// unrelated change (a firewall rule, a resync) cannot lift it.
	if limit := abuseSpeedCap(ctx, s.db, vm.ID); limit > 0 && (params.BandwidthLimit == 0 || params.BandwidthLimit > limit) {
		params.BandwidthLimit = limit
	}
	// So does an over-quota throttle until its period resets: the collector
	// applies it once, when the VM crosses its quota.
	if network.Throttled {
		limit := int64(network.ThrottleSpeedMbps)
		if limit <= 0 {
			limit = defaultThrottleMbps
		}
		if params.BandwidthLimit == 0 || params.BandwidthLimit > limit {
			params.BandwidthLimit = limit
		}
	}
	params.IPPrefixes = s.vmIPPrefixes(ctx, vm.ID)
	if pool != nil {
		params.Gateway = pool.Gateway
		params.Netmask = prefixFromCIDR(pool.CIDR)
		params.ConfigureGuest = true
	}
	// The VM's routed IPv6 prefix rides on the primary interface in the same
	// job: the agent applies one interface set per job, so a separate v6 job
	// would clobber the v4 one (and vice versa).
	if v6, err := vmIPv6(ctx, s.db, vm.ID); err == nil && v6 != nil {
		// A routed prefix has a Prefix; an address on a shared subnet has none
		// and comes with that subnet's real gateway.
		params.IPv6Prefix = v6.Prefix
		params.IPv6Address = v6.Address
		params.IPv6Gateway = v6.Gateway
	}
	if others, err := s.networkRepo.ListByVMID(ctx, vm.ID); err == nil {
		for _, o := range others {
			if o.IPAddress != "" && o.IPAddress != network.IPAddress {
				params.ExtraIPs = append(params.ExtraIPs, o.IPAddress)
			}
			// The agent enforces anti-spoofing per VM, over all of its
			// addresses, so it is on when any of the VM's networks has it.
			// Taking only this network's flag made the last job sent win.
			params.AntiSpoofing = params.AntiSpoofing || o.AntiSpoofing
		}
	}
	params.IPBridges = s.vmIPBridges(ctx, vm.ID)

	// Ship the VM's port forwards as part of the desired state so a full
	// ReplaceAll re-apply (which wipes MABURVM-NAT) re-creates them instead of
	// dropping them.
	var pfs []models.PortForward
	if err := s.db.WithContext(ctx).Where("vm_id = ?", vm.ID).Find(&pfs).Error; err == nil {
		for _, pf := range pfs {
			params.PortForwards = append(params.PortForwards, PortForwardParam{
				ExternalPort: pf.ExternalPort,
				InternalPort: pf.InternalPort,
				Protocol:     pf.Protocol,
				SourceIP:     pf.SourceIP,
			})
		}
	}

	return json.Marshal(params)
}

// enqueueNetworkResync pushes the VM's FULL desired network state (IP, bandwidth,
// anti-spoofing, firewall rules, port forwards) to the agent via ApplyNetworkConfig
// (ReplaceAll). enqueueNetworkConfigJob loads the complete firewall + port-forward
// set at its chokepoint, so every firewall / port-forward mutation converges host
// iptables idempotently. No interface yet → nothing enforceable, so the rules
// persist in the DB and are applied on IP assignment.
func (s *NetworkService) enqueueNetworkResync(ctx context.Context, vm *models.VM) error {
	network, err := s.networkRepo.GetByVMID(ctx, vm.ID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.enqueueNetworkConfigJob(ctx, vm, network)
}

// enqueueNetworkClear sends a VM that just lost its last address a config with
// no address, which makes the node remove every host rule it had for the VM:
// that address may already belong to someone else.
func (s *NetworkService) enqueueNetworkClear(ctx context.Context, vm *models.VM) error {
	return s.enqueueNetworkConfigJob(ctx, vm, &models.Network{VMID: vm.ID})
}

// vmIPBridges maps each IPAM address of a VM to its pool's bridge.
func (s *NetworkService) vmIPBridges(ctx context.Context, vmID string) map[string]string {
	var addrs []models.IPAddress
	if err := s.db.WithContext(ctx).Where("vm_id = ?", vmID).Find(&addrs).Error; err != nil {
		return nil
	}
	out := map[string]string{}
	for _, a := range addrs {
		var pool models.IPPool
		if err := s.db.WithContext(ctx).Where("id = ?", a.PoolID).First(&pool).Error; err == nil && pool.Bridge != "" {
			out[hostOnlyIP(a.Address)] = pool.Bridge
		}
	}
	return out
}

// NetworkConfigParams contains network configuration parameters
type NetworkConfigParams struct {
	IPAddress      string                `json:"ip_address"`
	BandwidthLimit int64                 `json:"bandwidth_limit"`
	VLANID         *int                  `json:"vlan_id,omitempty"`
	AntiSpoofing   bool                  `json:"anti_spoofing"`
	FirewallRules  []models.FirewallRule `json:"firewall_rules,omitempty"`
	PortForwards   []PortForwardParam    `json:"port_forwards,omitempty"`
	// ExtraIPs are the VM's other interface addresses; the agent applies the
	// same firewall policy to each of them.
	ExtraIPs []string `json:"extra_ips,omitempty"`
	// IPBridges maps each address to its pool's bridge, so the agent pins it
	// to the NIC on that bridge rather than to the VM's first NIC.
	IPBridges map[string]string `json:"ip_bridges,omitempty"`
	// Set only when the addresses changed: the agent then also rewrites the
	// guest's network config, never restarting it; what the guest could not
	// take is noted on the VM. Rule/bandwidth syncs leave these empty.
	Gateway        string `json:"gateway,omitempty"`
	Netmask        int    `json:"netmask,omitempty"`
	ConfigureGuest bool   `json:"configure_guest,omitempty"`
	// Routed IPv6 delegated to the VM (prefix, the guest's ::1 address in CIDR
	// form, and the link-local gateway). All empty when the VM has none.
	IPv6Prefix  string `json:"ipv6_prefix,omitempty"`
	IPv6Address string `json:"ipv6_address,omitempty"`
	IPv6Gateway string `json:"ipv6_gateway,omitempty"`
	// FirewallDefault and BlockSMTP are the VM's network policy; the worker
	// reads both again when it runs, this copy is the fallback.
	FirewallDefault string `json:"firewall_default,omitempty"`
	BlockSMTP       bool   `json:"block_smtp,omitempty"`
	// IPPrefixes maps each address to its prefix length, so a guest being
	// reconfigured keeps every address it holds.
	IPPrefixes map[string]int `json:"ip_prefixes,omitempty"`
}

// PortForwardParam is a DNAT rule carried in a network-config job.
type PortForwardParam struct {
	ExternalPort int    `json:"external_port"`
	InternalPort int    `json:"internal_port"`
	Protocol     string `json:"protocol"`
	SourceIP     string `json:"source_ip"`
}

// SetAntiSpoofingRequest contains data for toggling anti-spoofing
type SetAntiSpoofingRequest struct {
	Enabled bool `json:"enabled"`
}

// SetAntiSpoofing enables or disables anti-spoofing for a network interface
func (s *NetworkService) SetAntiSpoofing(ctx context.Context, vmID string, networkID string, req *SetAntiSpoofingRequest) error {
	// Verify VM exists
	vm, err := s.vmRepo.GetByID(ctx, vmID)
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return fmt.Errorf("VM not found")
		}
		return fmt.Errorf("failed to get VM: %w", err)
	}

	// Get network
	network, err := s.networkRepo.GetByID(ctx, networkID)
	if err != nil {
		return ErrNetworkNotFound
	}

	// Verify network belongs to VM
	if network.VMID != vmID {
		return ErrNetworkNotFound
	}

	// Update anti_spoofing flag
	if err := s.networkRepo.UpdateAntiSpoofing(ctx, networkID, req.Enabled); err != nil {
		return fmt.Errorf("failed to update anti-spoofing: %w", err)
	}

	// Enqueue network config job to agent (anti-spoofing is part of network setup)
	network.AntiSpoofing = req.Enabled
	if err := s.enqueueNetworkConfigJob(ctx, vm, network); err != nil {
		slog.Default().Warn("failed to enqueue anti-spoofing config job", "error", err)
	}

	return nil
}

// IPHistory lists who held an address when: every holding of the address, or
// of an IPv6 prefix containing it, newest first. With at, only the holdings in
// force at that moment.
func (s *NetworkService) IPHistory(ctx context.Context, address string, at *time.Time) ([]models.IPAssignment, error) {
	ip := net.ParseIP(strings.TrimSpace(address))
	if ip == nil {
		return nil, ErrInvalidIPAddress
	}
	q := s.db.WithContext(ctx).Where("address >>= ?::inet", ip.String())
	if at != nil {
		q = q.Where("assigned_at <= ? AND (released_at IS NULL OR released_at > ?)", *at, *at)
	}
	var rows []models.IPAssignment
	if err := q.Order("assigned_at DESC").Limit(500).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to read the address history: %w", err)
	}
	return rows, nil
}
