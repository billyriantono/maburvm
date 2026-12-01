package service

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	pb "github.com/maburvm/panel/internal/shared/grpc/pb/api/proto"
	"github.com/maburvm/panel/internal/shared/models"
)

// A private network (VPC) is created on one node, its home. It may have VMs
// on any other node the private network overlay is enabled on, provided its
// home has the overlay too. Nothing changes for a VPC whose VMs are all on
// its home: it is sent to that node exactly as before.
//
// When VMs of a VPC are on more than one node:
//
//   - the VPC gets a VXLAN network id (once, kept for good) and its address
//     pool tells guests a smaller MTU;
//   - every node with a VM of it has the VPC built there: bridge, router
//     namespace with the same gateway address and MAC, and a VXLAN link to
//     the other such nodes, carried inside the overlay;
//   - each node is told the MACs of the VMs on the others.
//
// Where a VPC must be is worked out from where its VMs are (and where a move
// in progress is taking one), never kept as a list of its own; vpc_nodes only
// remembers where it was built, so a node the last VM left is cleaned up.

var (
	// ErrVPCNode is a node a VM of a private network cannot be on; the text
	// says why.
	ErrVPCNode = errors.New("private network")
)

// VPCPoolChanged, when set, is told that a VPC's address pool now tells its
// guests another MTU, so the leases of its VMs are sent to their nodes again.
var VPCPoolChanged func(ctx context.Context, poolID string)

// vpcNodeGrace is how long a node a VPC was just built on is left alone
// while no VM of the VPC is on it yet: the VM that is being created or
// given a card there has no record for a moment.
const vpcNodeGrace = 2 * time.Minute

// vpcCallTimeout bounds one call to one node's agent.
const vpcCallTimeout = 45 * time.Second

func refuseVPCNode(format string, args ...interface{}) error {
	return fmt.Errorf("%w %s", ErrVPCNode, fmt.Sprintf(format, args...))
}

// vpcSpanMTU is the MTU guests of a VPC that spans nodes are told.
// MABURVM_VPC_MTU overrides it, for a fleet whose overlay MTU was lowered
// (MABURVM_OVERLAY_MTU on the nodes): set it to the lowest of those less 50.
func vpcSpanMTU() int {
	if v, err := strconv.Atoi(os.Getenv("MABURVM_VPC_MTU")); err == nil && v >= 1280 && v <= models.VPCSpanMTU {
		return v
	}
	return models.VPCSpanMTU
}

// vpcState is a VPC as it stands: where its VMs are, where it is built, and
// which nodes have the overlay.
type vpcState struct {
	net  models.ManagedNetwork
	home string
	// built is where the VPC was built besides its home, with when.
	built map[string]time.Time
	// vms counts the VPC's VMs per node, one that is moving there included.
	vms map[string]int
	// macs are the MACs of those VMs' cards on the VPC's bridge, per node.
	macs map[string][]string
	// addr is the overlay address of each node the overlay is enabled on,
	// and healthy says its overlay is in order.
	addr    map[string]string
	healthy map[string]bool
	names   map[string]string
}

// loadVPCState reads a VPC's state. The queries compare ids as text.
func loadVPCState(ctx context.Context, db *gorm.DB, net models.ManagedNetwork) (*vpcState, error) {
	st := &vpcState{net: net, built: map[string]time.Time{}, vms: map[string]int{}, macs: map[string][]string{},
		addr: map[string]string{}, healthy: map[string]bool{}, names: map[string]string{}}
	if net.NodeID != nil {
		st.home = *net.NodeID
	}
	db = db.WithContext(ctx)
	var rows []models.VPCNode
	if err := db.Where("network_id = ?", net.ID).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, r := range rows {
		st.built[r.NodeID] = r.CreatedAt
	}
	var vms []struct{ VMID, NodeID string }
	if err := db.Raw(`SELECT CAST(v.id AS TEXT) AS vm_id, CAST(v.node_id AS TEXT) AS node_id FROM vms v
		WHERE v.deleted_at IS NULL AND CAST(v.id AS TEXT) IN (
			SELECT CAST(a.vm_id AS TEXT) FROM ip_addresses a JOIN ip_pools p ON CAST(p.id AS TEXT) = CAST(a.pool_id AS TEXT)
			WHERE p.bridge = ? AND p.deleted_at IS NULL AND a.vm_id IS NOT NULL AND a.deleted_at IS NULL)`, net.Bridge).Scan(&vms).Error; err != nil {
		return nil, err
	}
	nodeOf := map[string]string{}
	ids := make([]string, 0, len(vms))
	for _, v := range vms {
		nodeOf[v.VMID] = v.NodeID
		st.vms[v.NodeID]++
		ids = append(ids, v.VMID)
	}
	if len(ids) > 0 {
		var cards []struct{ VMID, MAC string }
		if err := db.Raw(`SELECT CAST(vm_id AS TEXT) AS vm_id, lower(mac_address) AS mac FROM vm_nics WHERE bridge = ? AND CAST(vm_id AS TEXT) IN ?`,
			net.Bridge, ids).Scan(&cards).Error; err != nil {
			return nil, err
		}
		for _, c := range cards {
			if n := nodeOf[c.VMID]; n != "" && c.MAC != "" {
				st.macs[n] = append(st.macs[n], c.MAC)
			}
		}
		// A VM on its way to another node: the VPC must be there before it is.
		var moving []struct{ NodeID string }
		if err := db.Raw(`SELECT CAST(dest_node_id AS TEXT) AS node_id FROM vm_migrations
			WHERE dest_node_id IS NOT NULL AND status IN ? AND CAST(vm_id AS TEXT) IN ?`,
			[]string{models.MigrationQueued, models.MigrationRunning, models.MigrationCancelling}, ids).Scan(&moving).Error; err != nil {
			return nil, err
		}
		for _, m := range moving {
			st.vms[m.NodeID]++
		}
	}
	var members []models.OverlayNode
	if err := db.Find(&members).Error; err != nil {
		return nil, err
	}
	for _, m := range members {
		if m.Address != "" && m.PublicKey != "" {
			st.addr[m.NodeID] = m.Address
			st.healthy[m.NodeID] = m.Status == models.OverlayOK
		}
	}
	var nodes []models.Node
	if err := db.Select("id", "name").Find(&nodes).Error; err != nil {
		return nil, err
	}
	for _, n := range nodes {
		st.names[n.ID] = n.Name
	}
	return st, nil
}

func (st *vpcState) name(nodeID string) string {
	if n := st.names[nodeID]; n != "" {
		return n
	}
	return nodeID
}

// hosts are the nodes with a VM of the VPC, in a fixed order.
func (st *vpcState) hosts() []string {
	var out []string
	for n, c := range st.vms {
		if c > 0 {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// wanted reports whether the VPC must be built on a node: its home always,
// any other node while a VM of it is there.
func (st *vpcState) wanted(nodeID string) bool { return nodeID == st.home || st.vms[nodeID] > 0 }

// refusal says why a VM of the VPC cannot be on nodeID; "" when it can. The
// home node alone needs nothing. As soon as another node is involved, every
// node with a VM of the VPC, its home and the node asked about need the
// overlay, and the node asked about needs it in working order.
func (st *vpcState) refusal(nodeID string) string {
	involved := map[string]bool{nodeID: true}
	for _, h := range st.hosts() {
		involved[h] = true
	}
	if len(involved) == 1 && nodeID == st.home {
		return ""
	}
	involved[st.home] = true
	ids := make([]string, 0, len(involved))
	for n := range involved {
		ids = append(ids, n)
	}
	sort.Strings(ids)
	for _, n := range ids {
		if st.addr[n] == "" {
			return fmt.Sprintf("%s would have VMs on more than one node, and the private network overlay is not enabled on node %s; enable it there first (it was created on node %s)",
				st.net.Name, st.name(n), st.name(st.home))
		}
	}
	if !st.healthy[nodeID] && st.vms[nodeID] == 0 {
		return fmt.Sprintf("%s cannot reach node %s yet: the private network overlay there is not in working order", st.net.Name, st.name(nodeID))
	}
	return ""
}

// request is what a node is asked to build for the VPC: the VPC itself and,
// when VMs of it are on other nodes too, its link to those.
func (st *vpcState) request(nodeID string) *pb.VPCRequest {
	req := &pb.VPCRequest{VpcId: st.net.ID, Subnet: st.net.Subnet, Gateway: st.net.Gateway, Create: true}
	if st.net.VNI == 0 {
		return req // never spanned: exactly what it was always sent
	}
	req.GatewayMac = models.VPCGatewayMAC(st.net.ID)
	hosts := st.hosts()
	if len(hosts) < 2 || st.vms[nodeID] == 0 || st.addr[nodeID] == "" {
		return req
	}
	req.RemoteMacs = map[string]string{}
	for _, h := range hosts {
		if h == nodeID || st.addr[h] == "" {
			continue
		}
		req.Peers = append(req.Peers, st.addr[h])
		for _, mac := range st.macs[h] {
			req.RemoteMacs[mac] = st.addr[h]
		}
	}
	if len(req.Peers) > 0 {
		req.Vni = int32(st.net.VNI)
	}
	return req
}

// lockVNI serialises network id allocation across the panel.
func lockVNI(tx *gorm.DB) error {
	h := fnv.New64a()
	_, _ = h.Write([]byte("maburvm-vpc-vni"))
	return tx.Exec("SELECT pg_advisory_xact_lock(?)", int64(h.Sum64())).Error
}

// allocateVNI gives a VPC its VXLAN network id the first time it spans, and
// sets the MTU its pool tells guests. An id is never used twice, deleted
// VPCs included.
func allocateVNI(ctx context.Context, db *gorm.DB, net *models.ManagedNetwork) error {
	var pools []string
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockVNI(tx); err != nil {
			return err
		}
		var have, highest int
		if err := tx.Raw("SELECT vni FROM managed_networks WHERE CAST(id AS TEXT) = ?", net.ID).Scan(&have).Error; err != nil {
			return err
		}
		if have > 0 {
			net.VNI = have
			return nil
		}
		if err := tx.Raw("SELECT COALESCE(MAX(vni), 0) FROM managed_networks").Scan(&highest).Error; err != nil {
			return err
		}
		vni := max(highest+1, models.VPCFirstVNI)
		if vni > models.VPCMaxVNI {
			return fmt.Errorf("no VXLAN network id is left")
		}
		if err := tx.Exec("UPDATE managed_networks SET vni = ? WHERE CAST(id AS TEXT) = ?", vni, net.ID).Error; err != nil {
			return err
		}
		if err := tx.Raw("UPDATE ip_pools SET mtu = ? WHERE bridge = ? AND mtu = 0 AND deleted_at IS NULL RETURNING CAST(id AS TEXT)",
			vpcSpanMTU(), net.Bridge).Scan(&pools).Error; err != nil {
			return err
		}
		net.VNI = vni
		return nil
	})
	if err == nil && VPCPoolChanged != nil {
		for _, id := range pools {
			VPCPoolChanged(ctx, id)
		}
	}
	return err
}

// client reaches a node's agent: the seam tests replace, else a connection
// of its own.
func (s *ManagedNetworkService) client(ctx context.Context, nodeID string) (pb.NodeAgentClient, context.Context, func(), error) {
	if s.agent != nil {
		return s.agent(ctx, nodeID)
	}
	return s.agentClient(ctx, nodeID)
}

// configureVPC sends one VPC request to one node. An agent that built no
// link although one was asked for is too old.
func (s *ManagedNetworkService) configureVPC(ctx context.Context, nodeID string, req *pb.VPCRequest) (*pb.VPCResponse, error) {
	client, actx, closeConn, err := s.client(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	defer closeConn()
	return configureVPCOn(actx, client, req)
}

// configureVPCOn is configureVPC on a connection the caller holds.
func configureVPCOn(actx context.Context, client pb.NodeAgentClient, req *pb.VPCRequest) (*pb.VPCResponse, error) {
	cctx, cancel := context.WithTimeout(actx, vpcCallTimeout)
	defer cancel()
	resp, err := client.ConfigureVPC(cctx, req)
	if err != nil {
		return nil, err
	}
	if !resp.GetSuccess() {
		return nil, fmt.Errorf("%s", agentErrorMessage(resp.GetError()))
	}
	if req.Create && req.Vni > 0 && resp.GetVni() != req.Vni {
		return nil, fmt.Errorf("the node's agent is too old to link a private network to other nodes; update it")
	}
	return resp, nil
}

// vpcBridges are the bridges of customers' private networks. Their pools are
// listed for every node a network is built on, yet only a VM placed in the
// network, or a card added to it, may take an address from one: anything
// that picks a pool by itself for a node skips them.
func vpcBridges(ctx context.Context, db *gorm.DB) (map[string]bool, error) {
	var bridges []string
	if err := db.WithContext(ctx).Raw("SELECT bridge FROM managed_networks WHERE type = ? AND bridge <> ''", NetworkTypeVPC).
		Scan(&bridges).Error; err != nil {
		return nil, fmt.Errorf("failed to list private networks: %w", err)
	}
	out := make(map[string]bool, len(bridges))
	for _, b := range bridges {
		out[b] = true
	}
	return out, nil
}

// vpcPoolIDs are the address pools on a VPC's bridge.
func vpcPoolIDs(ctx context.Context, db *gorm.DB, bridge string) []string {
	var ids []string
	if bridge != "" {
		db.WithContext(ctx).Raw("SELECT CAST(id AS TEXT) FROM ip_pools WHERE bridge = ? AND deleted_at IS NULL", bridge).Scan(&ids)
	}
	return ids
}

// recordBuilt notes that a VPC is built on a node besides its home, and lets
// the VPC's pool give addresses there.
func recordBuilt(ctx context.Context, db *gorm.DB, net *models.ManagedNetwork, nodeID string) error {
	if err := db.WithContext(ctx).Exec("INSERT INTO vpc_nodes (network_id, node_id) VALUES (?, ?) ON CONFLICT DO NOTHING", net.ID, nodeID).Error; err != nil {
		return err
	}
	for _, pool := range vpcPoolIDs(ctx, db, net.Bridge) {
		if err := db.WithContext(ctx).Exec("INSERT INTO ip_pool_nodes (pool_id, node_id) VALUES (?, ?) ON CONFLICT DO NOTHING", pool, nodeID).Error; err != nil {
			return err
		}
	}
	return nil
}

// forgetBuilt is the reverse of recordBuilt.
func forgetBuilt(ctx context.Context, db *gorm.DB, net *models.ManagedNetwork, nodeID string) {
	db = db.WithContext(ctx)
	db.Exec("DELETE FROM vpc_nodes WHERE network_id = ? AND node_id = ?", net.ID, nodeID)
	for _, pool := range vpcPoolIDs(ctx, db, net.Bridge) {
		db.Exec("DELETE FROM ip_pool_nodes WHERE CAST(pool_id AS TEXT) = ? AND CAST(node_id AS TEXT) = ?", pool, nodeID)
	}
}

func (s *ManagedNetworkService) vpcByID(ctx context.Context, id string) (*models.ManagedNetwork, error) {
	var net models.ManagedNetwork
	if err := s.db.WithContext(ctx).Where("id = ? AND type = ?", id, NetworkTypeVPC).First(&net).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrVPCNotFound
		}
		return nil, err
	}
	return &net, nil
}

// JoinNode makes a node ready for a VM of the VPC that is about to be put
// there: it checks the node may carry the VPC and builds the VPC on it. sync
// says the VPC is, or now may be, on more than its home node, so SyncVPC
// must follow once the VM is on record. The home node of a VPC that never
// left it needs nothing: no query beyond the first, and no call to the node.
func (s *ManagedNetworkService) JoinNode(ctx context.Context, vpcID, nodeID string) (sync bool, err error) {
	net, err := s.vpcByID(ctx, vpcID)
	if err != nil {
		return false, err
	}
	if net.VNI == 0 && (net.NodeID == nil || *net.NodeID == "" || *net.NodeID == nodeID) {
		// Its VMs may all be on another node by now; then it is checked.
		var n int64
		if err := s.db.WithContext(ctx).Model(&models.VPCNode{}).Where("network_id = ?", net.ID).Count(&n).Error; err != nil || n == 0 {
			return false, nil
		}
	}
	defer lockMembers("vpc:" + net.ID)()
	st, err := loadVPCState(ctx, s.db, *net)
	if err != nil {
		return false, err
	}
	if why := st.refusal(nodeID); why != "" {
		return false, refuseVPCNode("%s", why)
	}
	if nodeID == st.home {
		return true, nil
	}
	if err := recordBuilt(ctx, s.db, net, nodeID); err != nil {
		return false, err
	}
	if _, err := s.configureVPC(ctx, nodeID, st.request(nodeID)); err != nil {
		return false, refuseVPCNode("%s could not be built on node %s: %v", net.Name, st.name(nodeID), err)
	}
	return true, nil
}

// JoinPoolNode is JoinNode for the VPC an address pool belongs to, by the
// pool's bridge. It returns that VPC's id when SyncVPC must follow; "" for a
// pool of no VPC, and for a VPC on its home node only.
func (s *ManagedNetworkService) JoinPoolNode(ctx context.Context, bridge, nodeID string) (string, error) {
	var net models.ManagedNetwork
	if bridge == "" || s.db.WithContext(ctx).Where("bridge = ? AND type = ?", bridge, NetworkTypeVPC).Take(&net).Error != nil {
		return "", nil
	}
	sync, err := s.JoinNode(ctx, net.ID, nodeID)
	if err != nil || !sync {
		return "", err
	}
	return net.ID, nil
}

// SyncVPCFor is SyncVPC for a caller that depends on one node (where a VM is
// being created, given a card, or moved to): what failed there is its error.
func (s *ManagedNetworkService) SyncVPCFor(ctx context.Context, vpcID, nodeID string) error {
	failed, err := s.SyncVPC(ctx, vpcID, nil)
	if err != nil {
		return err
	}
	if ferr := failed[nodeID]; ferr != nil {
		return refuseVPCNode("could not be linked: %v", ferr)
	}
	return nil
}

// SyncVPC brings every node in line with where the VPC's VMs are now: the
// VPC is built where a VM of it is, each node's link names the others and
// their VMs' MACs, and a node the last VM left is cleaned up. only, when not
// nil, limits it to those nodes (the ones that answer). It returns what
// failed, by node.
func (s *ManagedNetworkService) SyncVPC(ctx context.Context, vpcID string, only map[string]bool) (map[string]error, error) {
	net, err := s.vpcByID(ctx, vpcID)
	if err != nil {
		return nil, err
	}
	defer lockMembers("vpc:" + net.ID)()
	st, err := loadVPCState(ctx, s.db, *net)
	if err != nil {
		return nil, err
	}
	hosts := st.hosts()
	if st.net.VNI == 0 && len(hosts) > 1 {
		if err := allocateVNI(ctx, s.db, &st.net); err != nil {
			return nil, err
		}
	}
	nodes := map[string]bool{st.home: true}
	for n := range st.built {
		nodes[n] = true
	}
	for _, h := range hosts {
		if h != st.home {
			if _, ok := st.built[h]; !ok {
				// A VM is there (moved, or recovered): the VPC must be too.
				if err := recordBuilt(ctx, s.db, &st.net, h); err != nil {
					return nil, err
				}
			}
			nodes[h] = true
		}
	}
	ids := make([]string, 0, len(nodes))
	for n := range nodes {
		if n != "" && (only == nil || only[n]) {
			ids = append(ids, n)
		}
	}
	sort.Strings(ids)
	failed := map[string]error{}
	for _, n := range ids {
		if st.wanted(n) {
			if _, err := s.configureVPC(ctx, n, st.request(n)); err != nil {
				failed[n] = fmt.Errorf("node %s: %w", st.name(n), err)
			}
			continue
		}
		if since, ok := st.built[n]; ok && time.Since(since) < vpcNodeGrace {
			continue
		}
		// The last VM left: bridge, namespace, link and leases' network go.
		if _, err := s.configureVPC(ctx, n, &pb.VPCRequest{VpcId: st.net.ID, Create: false}); err != nil {
			failed[n] = fmt.Errorf("node %s: %w", st.name(n), err)
			continue
		}
		forgetBuilt(ctx, s.db, &st.net, n)
	}
	return failed, nil
}

// SyncSpanningVPCs runs SyncVPC for every VPC that is built on more than its
// home node. online are the nodes that answered their last check.
//
// ponytail: every such VPC is sent to its nodes on each pass. Remember the
// last request per node and skip the unchanged ones if that gets heavy.
func (s *ManagedNetworkService) SyncSpanningVPCs(ctx context.Context, online map[string]bool) error {
	var ids []string
	if err := s.db.WithContext(ctx).Model(&models.VPCNode{}).Distinct().Pluck("network_id", &ids).Error; err != nil {
		return err
	}
	var problems []string
	for _, id := range ids {
		failed, err := s.SyncVPC(ctx, id, online)
		if errors.Is(err, ErrVPCNotFound) {
			// The VPC is gone: off the nodes it is still built on.
			s.removeFromBuiltNodes(ctx, id, online)
			continue
		}
		if err != nil {
			problems = append(problems, id+": "+err.Error())
		}
		for _, ferr := range failed {
			problems = append(problems, id+": "+ferr.Error())
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return fmt.Errorf("private networks not in line on every node: %s", strings.Join(problems, "; "))
	}
	return nil
}

// removeFromBuiltNodes takes a deleted VPC off the nodes besides its home it
// is built on. A node's record goes only once its agent took it off, so a
// node that was down when the VPC was deleted is cleaned up when it is back.
// online, when not nil, limits it to the nodes that answer.
func (s *ManagedNetworkService) removeFromBuiltNodes(ctx context.Context, vpcID string, online map[string]bool) {
	var built []models.VPCNode
	if s.db.WithContext(ctx).Where("network_id = ?", vpcID).Find(&built).Error != nil {
		return
	}
	for _, b := range built {
		if online != nil && !online[b.NodeID] {
			continue
		}
		if _, err := s.configureVPC(ctx, b.NodeID, &pb.VPCRequest{VpcId: vpcID, Create: false}); err != nil {
			continue
		}
		s.db.WithContext(ctx).Where("network_id = ? AND node_id = ?", vpcID, b.NodeID).Delete(&models.VPCNode{})
	}
}

// vmVPCs are the VPCs a VM has an address in.
func vmVPCs(ctx context.Context, db *gorm.DB, vmID string) []models.ManagedNetwork {
	var nets []models.ManagedNetwork
	db.WithContext(ctx).Raw(`SELECT m.* FROM managed_networks m WHERE m.type = ? AND m.deleted_at IS NULL AND m.bridge <> '' AND m.bridge IN (
		SELECT p.bridge FROM ip_addresses a JOIN ip_pools p ON CAST(p.id AS TEXT) = CAST(a.pool_id AS TEXT)
		WHERE CAST(a.vm_id AS TEXT) = ? AND a.deleted_at IS NULL)`, NetworkTypeVPC, vmID).Scan(&nets)
	return nets
}

// SyncVMNetworks runs SyncVPC for each VPC a VM is in, around a move.
// mustNode, when set, is the node the VM moves to: what failed there is
// returned as an error.
func (s *ManagedNetworkService) SyncVMNetworks(ctx context.Context, vmID, mustNode string) error {
	for _, net := range vmVPCs(ctx, s.db, vmID) {
		failed, err := s.SyncVPC(ctx, net.ID, nil)
		if err != nil {
			return err
		}
		if ferr := failed[mustNode]; ferr != nil {
			return fmt.Errorf("private network %s: %w", net.Name, ferr)
		}
	}
	return nil
}

// VPCMoveBlockers says why a VM cannot move to a node because of the VPCs it
// is in; nil when nothing stops it.
func VPCMoveBlockers(ctx context.Context, db *gorm.DB, vmID, dstNodeID string) []string {
	var out []string
	for _, net := range vmVPCs(ctx, db, vmID) {
		st, err := loadVPCState(ctx, db, net)
		if err != nil {
			out = append(out, fmt.Sprintf("private network %s could not be checked: %v", net.Name, err))
			continue
		}
		if why := st.refusal(dstNodeID); why != "" {
			out = append(out, "private network "+why)
		}
	}
	return out
}

// VPCOverlayInUse says why the overlay cannot be disabled on a node: a
// private network with VMs on more than one node uses the node. It is the
// OverlayInUse hook.
func VPCOverlayInUse(ctx context.Context, db *gorm.DB, nodeID string) (string, error) {
	var names []string
	err := db.WithContext(ctx).Raw(`SELECT DISTINCT m.name FROM managed_networks m
		JOIN vpc_nodes x ON x.network_id = CAST(m.id AS TEXT)
		WHERE m.deleted_at IS NULL AND (x.node_id = ? OR CAST(m.node_id AS TEXT) = ?) ORDER BY m.name`, nodeID, nodeID).Scan(&names).Error
	if err != nil || len(names) == 0 {
		return "", err
	}
	return fmt.Sprintf("private networks on this node reach other nodes through the overlay (%s); move or delete their VMs on the other nodes first, then try again in a few minutes",
		strings.Join(names, ", ")), nil
}

// fillNodes shows, per VPC, the nodes it is on with its VMs there, where a
// new VM of it may go, and the MTU its guests are told. forCustomer leaves
// node names out: a customer sees locations (and node ids, as on their VMs).
func (s *VPCService) fillNodes(ctx context.Context, nets []models.ManagedNetwork, forCustomer bool) {
	if len(nets) == 0 {
		return
	}
	regions := RegionsByNode(ctx, s.db)
	var active []models.Node
	s.db.WithContext(ctx).Select("id", "name").Where("status = ?", models.NodeStatusActive).Order("name").Find(&active)
	for i := range nets {
		st, err := loadVPCState(ctx, s.db, nets[i])
		if err != nil {
			continue
		}
		view := func(n string) models.VPCNodeView {
			v := models.VPCNodeView{NodeID: n, Name: st.name(n), Region: regions[n].Name, Home: n == st.home, VMs: st.vms[n]}
			if forCustomer {
				v.Name = ""
			}
			return v
		}
		seen := map[string]bool{}
		for _, n := range append([]string{st.home}, st.hosts()...) {
			if n != "" && !seen[n] {
				seen[n] = true
				nets[i].Nodes = append(nets[i].Nodes, view(n))
			}
		}
		inRegion := map[string]bool{}
		for _, n := range active {
			if st.refusal(n.ID) != "" {
				continue
			}
			nets[i].PlaceableNodes = append(nets[i].PlaceableNodes, view(n.ID))
			if r := regions[n.ID].ID; r != "" && !inRegion[r] {
				inRegion[r] = true
				nets[i].PlaceableRegions = append(nets[i].PlaceableRegions, r)
			}
		}
		if nets[i].VNI > 0 {
			s.db.WithContext(ctx).Raw("SELECT COALESCE(MAX(mtu), 0) FROM ip_pools WHERE bridge = ? AND deleted_at IS NULL", nets[i].Bridge).Scan(&nets[i].MTU)
		}
	}
}

// PlaceVM picks the node for a new VM of a VPC. want is a node staff chose,
// regionID the location ordered; with neither the VM goes to the VPC's home
// node, as it always did. among picks one of several nodes that would do.
func (s *VPCService) PlaceVM(ctx context.Context, vpc *models.ManagedNetwork, want, regionID string, among func([]models.Node) (string, error)) (string, error) {
	home := ""
	if vpc.NodeID != nil {
		home = *vpc.NodeID
	}
	if want == "" {
		want = home
		if regionID != "" {
			homeRegion := RegionsByNode(ctx, s.db)[home].ID
			if homeRegion != "" && homeRegion != regionID {
				want = ""
			}
		}
	}
	if want == home && vpc.VNI == 0 {
		return home, nil // checked in full, like any other node, by JoinNode
	}
	st, err := loadVPCState(ctx, s.db, *vpc)
	if err != nil {
		return "", err
	}
	if want != "" {
		if why := st.refusal(want); why != "" {
			return "", refuseVPCNode("%s", why)
		}
		return want, nil
	}
	// Another location than the VPC's own: a node there that it can reach.
	var nodes, ok []models.Node
	if err := s.db.WithContext(ctx).Where("status = ? AND region_id = ?", models.NodeStatusActive, regionID).Find(&nodes).Error; err != nil {
		return "", err
	}
	for _, n := range nodes {
		if st.refusal(n.ID) == "" {
			ok = append(ok, n)
		}
	}
	if len(ok) == 0 {
		return "", ErrVPCWrongRegion
	}
	return among(ok)
}
