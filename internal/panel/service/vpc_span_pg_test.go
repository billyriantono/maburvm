//go:build pg

package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"

	"github.com/maburvm/panel/internal/panel/repository"
	pb "github.com/maburvm/panel/internal/shared/grpc/pb/api/proto"
	"github.com/maburvm/panel/internal/shared/models"
)

const (
	spAlpha = "aaaaaaaa-0000-0000-0000-00000000000a" // where the VPCs are created
	spBeta  = "aaaaaaaa-0000-0000-0000-00000000000b" // overlay, another region
	spGamma = "aaaaaaaa-0000-0000-0000-00000000000c" // no overlay
	spEast  = "aaaaaaaa-0000-0000-0000-0000000000e1"
	spWest  = "aaaaaaaa-0000-0000-0000-0000000000e2"
	spAnn   = "aaaaaaaa-0000-0000-0000-0000000000a1"
	spBob   = "aaaaaaaa-0000-0000-0000-0000000000b1"
	spTmpl  = "aaaaaaaa-0000-0000-0000-0000000000f1"
	addrA   = "100.96.0.1"
	addrB   = "100.96.0.2"
)

// fakeVPCNode is a node's agent as far as private networks go.
type fakeVPCNode struct {
	pb.NodeAgentClient
	// vpcs is what the node last built, by VPC id; reqs every request.
	vpcs map[string]*pb.VPCRequest
	reqs []*pb.VPCRequest
	// down: it does not answer. old: it builds no link to other nodes.
	// refuse: why its link cannot be built.
	down, old bool
	refuse    string
}

func (n *fakeVPCNode) ConfigureVPC(_ context.Context, req *pb.VPCRequest, _ ...grpc.CallOption) (*pb.VPCResponse, error) {
	if n.down {
		return nil, errors.New("connection refused")
	}
	n.reqs = append(n.reqs, req)
	if !req.Create {
		delete(n.vpcs, req.VpcId)
		return &pb.VPCResponse{Success: true}, nil
	}
	n.vpcs[req.VpcId] = req
	resp := &pb.VPCResponse{Success: true, Bridge: "mvb" + req.VpcId[:8]}
	switch {
	case n.old:
	case req.Vni > 0 && n.refuse != "":
		return &pb.VPCResponse{Bridge: resp.Bridge, Error: &pb.ErrorResponse{Message: n.refuse}}, nil
	default:
		resp.Vni = req.Vni
	}
	return resp, nil
}

type spanFixture struct {
	db    *gorm.DB
	mn    *ManagedNetworkService
	vpcs  *VPCService
	nodes map[string]*fakeVPCNode
	// resynced are the pools whose guests were sent their leases again.
	resynced []string
}

func newSpanFixture(t *testing.T) *spanFixture {
	db := migrationDB(t)
	exec := func(q string, args ...interface{}) {
		t.Helper()
		require.NoError(t, db.Exec(q, args...).Error, q)
	}
	exec(`INSERT INTO regions (id, slug, name, country) VALUES (?, 'east', 'East', 'ID'), (?, 'west', 'West', 'SG')`, spEast, spWest)
	exec(`INSERT INTO nodes (id, name, ip_address, token, status, region_id, cpu_count, memory_total_bytes) VALUES
		(?, 'alpha', '192.0.2.10', 'ta', 'active', ?, 16, 68719476736),
		(?, 'beta', '198.51.100.20', 'tb', 'active', ?, 16, 68719476736),
		(?, 'gamma', '203.0.113.30', 'tc', 'active', ?, 16, 68719476736)`, spAlpha, spEast, spBeta, spWest, spGamma, spWest)
	exec(`INSERT INTO users (id, email, password_hash) VALUES (?, 'ann@example.test', 'x'), (?, 'bob@example.test', 'x')`, spAnn, spBob)
	exec(`INSERT INTO os_templates (id, name, version, image_path, checksum) VALUES (?, 'debian', '12', '/x', 'c')`, spTmpl)
	exec(`INSERT INTO overlay_nodes (node_id, address, public_key, status) VALUES (?, ?, 'ka', 'ok'), (?, ?, 'kb', 'ok')`, spAlpha, addrA, spBeta, addrB)

	f := &spanFixture{db: db, nodes: map[string]*fakeVPCNode{}}
	for _, id := range []string{spAlpha, spBeta, spGamma} {
		f.nodes[id] = &fakeVPCNode{vpcs: map[string]*pb.VPCRequest{}}
	}
	f.mn = NewManagedNetworkService(db)
	f.mn.agent = func(ctx context.Context, nodeID string) (pb.NodeAgentClient, context.Context, func(), error) {
		return f.nodes[nodeID], ctx, func() {}, nil
	}
	f.vpcs = &VPCService{db: db, mn: f.mn}
	VPCPoolChanged = func(_ context.Context, poolID string) { f.resynced = append(f.resynced, poolID) }
	t.Cleanup(func() { VPCPoolChanged = nil })
	return f
}

// addVPC puts a VPC with its address pool on alpha, as VPCService.Create
// leaves one. Both tenants use the very same subnet.
func (f *spanFixture) addVPC(t *testing.T, name, user string) models.ManagedNetwork {
	id := uuid.NewString()
	bridge := "mvb" + strings.ReplaceAll(id, "-", "")[:8]
	require.NoError(t, f.db.Exec(`INSERT INTO managed_networks (id, name, type, bridge, subnet, gateway, node_id, user_id)
		VALUES (?, ?, 'vpc', ?, '10.0.0.0/24', '10.0.0.1', ?, ?)`, id, name, bridge, spAlpha, user).Error)
	var pool string
	require.NoError(t, f.db.Raw(`INSERT INTO ip_pools (name, cidr, gateway, bridge) VALUES (?, '10.0.0.0/24', '10.0.0.1', ?) RETURNING id`, "vpc-"+id[:8], bridge).Scan(&pool).Error)
	require.NoError(t, f.db.Exec(`INSERT INTO ip_pool_nodes (pool_id, node_id) VALUES (?, ?)`, pool, spAlpha).Error)
	return f.vpc(t, id)
}

func (f *spanFixture) vpc(t *testing.T, id string) models.ManagedNetwork {
	var net models.ManagedNetwork
	require.NoError(t, f.db.Where("id = ?", id).First(&net).Error)
	return net
}

func (f *spanFixture) pool(t *testing.T, net models.ManagedNetwork) (id string, mtu int) {
	var row struct {
		ID  string
		MTU int `gorm:"column:mtu"`
	}
	require.NoError(t, f.db.Raw(`SELECT CAST(id AS TEXT) AS id, mtu FROM ip_pools WHERE bridge = ?`, net.Bridge).Scan(&row).Error)
	return row.ID, row.MTU
}

// addVM puts a VM of a VPC on a node, with an address from the VPC's pool
// and a card on its bridge, and returns its id and MAC.
func (f *spanFixture) addVM(t *testing.T, net models.ManagedNetwork, node, ip string) (string, string) {
	id := uuid.NewString()
	pool, _ := f.pool(t, net)
	owner := *net.UserID
	require.NoError(t, f.db.Exec(`INSERT INTO vms (id, user_id, node_id, hostname, os_template_id, resources, status) VALUES (?, ?, ?, ?, ?, '{"cpu":1,"ram":512,"disk":10}', 'running')`,
		id, owner, node, "vm-"+id[:8], spTmpl).Error)
	require.NoError(t, f.db.Exec(`INSERT INTO ip_addresses (pool_id, node_id, address, status, vm_id) VALUES (?, ?, ?, 'assigned', ?)`, pool, node, ip, id).Error)
	mac := models.DerivedMAC(id, 0)
	require.NoError(t, f.db.Exec(`INSERT INTO vm_nics (id, vm_id, position, bridge, mac_address) VALUES (?, ?, 0, ?, ?)`, uuid.NewString(), id, net.Bridge, mac).Error)
	return id, mac
}

func (f *spanFixture) built(t *testing.T, net models.ManagedNetwork) []string {
	var ids []string
	require.NoError(t, f.db.Model(&models.VPCNode{}).Where("network_id = ?", net.ID).Order("node_id").Pluck("node_id", &ids).Error)
	return ids
}

// age makes a VPC's presence on its other nodes old enough to be cleaned up.
func (f *spanFixture) age(t *testing.T) {
	require.NoError(t, f.db.Exec(`UPDATE vpc_nodes SET created_at = NOW() - INTERVAL '1 hour'`).Error)
}

func (f *spanFixture) calls() int {
	n := 0
	for _, node := range f.nodes {
		n += len(node.reqs)
	}
	return n
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// A VPC whose VMs are all on its own node is sent to that node exactly as it
// always was: no network id, no gateway MAC, no MTU, no extra call.
func TestVPCOnItsOwnNodeIsUntouched(t *testing.T) {
	f := newSpanFixture(t)
	ctx := context.Background()
	net := f.addVPC(t, "web", spAnn)
	f.addVM(t, net, spAlpha, "10.0.0.5")

	sync, err := f.mn.JoinNode(ctx, net.ID, spAlpha)
	require.NoError(t, err)
	assert.False(t, sync)
	vpcID, err := f.mn.JoinPoolNode(ctx, net.Bridge, spAlpha)
	require.NoError(t, err)
	assert.Empty(t, vpcID)
	require.NoError(t, f.mn.SyncSpanningVPCs(ctx, nil))
	assert.Zero(t, f.calls(), "no node is called for a VPC that stays on its own node")

	require.NoError(t, f.mn.ReconcileNodeVPCs(ctx, spAlpha))
	require.Len(t, f.nodes[spAlpha].reqs, 1)
	want := &pb.VPCRequest{VpcId: net.ID, Subnet: "10.0.0.0/24", Gateway: "10.0.0.1", Create: true}
	assert.True(t, proto.Equal(want, f.nodes[spAlpha].reqs[0]), "the request changed: %v", f.nodes[spAlpha].reqs[0])
	assert.Empty(t, f.nodes[spBeta].reqs)

	assert.Zero(t, f.vpc(t, net.ID).VNI)
	_, mtu := f.pool(t, net)
	assert.Zero(t, mtu)
	assert.Empty(t, f.built(t, net))
	assert.Empty(t, f.resynced)
}

// The first VM on a second overlay node makes the VPC span: it gets a network
// id and an MTU, and each node is told the other and the other's VM.
func TestVPCSpansWhenAVMJoinsOnASecondOverlayNode(t *testing.T) {
	f := newSpanFixture(t)
	ctx := context.Background()
	net := f.addVPC(t, "web", spAnn)
	_, macA := f.addVM(t, net, spAlpha, "10.0.0.5")

	// Before the VM exists, the VPC is built on beta and its pool reaches it.
	vpcID, err := f.mn.JoinPoolNode(ctx, net.Bridge, spBeta)
	require.NoError(t, err)
	require.Equal(t, net.ID, vpcID)
	require.Len(t, f.nodes[spBeta].reqs, 1)
	assert.Zero(t, f.nodes[spBeta].reqs[0].Vni, "no link before a VM is there")
	assert.Equal(t, []string{spBeta}, f.built(t, net))
	pool, _ := f.pool(t, net)
	on, err := poolReachesNode(ctx, f.db, pool, spBeta)
	require.NoError(t, err)
	assert.True(t, on, "the VPC's pool gives addresses on the new node")
	assert.Empty(t, f.nodes[spAlpha].reqs, "the VPC's own node is not called before anything spans")

	_, macB := f.addVM(t, net, spBeta, "10.0.0.6")
	require.NoError(t, f.mn.SyncVPCFor(ctx, net.ID, spBeta))

	got := f.vpc(t, net.ID)
	assert.Equal(t, models.VPCFirstVNI, got.VNI)
	_, mtu := f.pool(t, net)
	assert.Equal(t, models.VPCSpanMTU, mtu)
	assert.Equal(t, []string{pool}, f.resynced, "its guests are sent their leases again, now with the MTU")

	gw := models.VPCGatewayMAC(net.ID)
	a, b := f.nodes[spAlpha].vpcs[net.ID], f.nodes[spBeta].vpcs[net.ID]
	require.NotNil(t, a)
	require.NotNil(t, b)
	assert.True(t, proto.Equal(&pb.VPCRequest{VpcId: net.ID, Subnet: "10.0.0.0/24", Gateway: "10.0.0.1", Create: true,
		Vni: int32(models.VPCFirstVNI), GatewayMac: gw, Peers: []string{addrB}, RemoteMacs: map[string]string{macB: addrB}}, a), "alpha: %v", a)
	assert.True(t, proto.Equal(&pb.VPCRequest{VpcId: net.ID, Subnet: "10.0.0.0/24", Gateway: "10.0.0.1", Create: true,
		Vni: int32(models.VPCFirstVNI), GatewayMac: gw, Peers: []string{addrA}, RemoteMacs: map[string]string{macA: addrA}}, b), "beta: %v", b)

	// A second VM on beta: alpha learns its MAC; the id and MTU stay.
	_, macB2 := f.addVM(t, net, spBeta, "10.0.0.7")
	require.NoError(t, f.mn.SyncSpanningVPCs(ctx, nil))
	want := []string{macB, macB2}
	sort.Strings(want)
	assert.Equal(t, want, sortedKeys(f.nodes[spAlpha].vpcs[net.ID].RemoteMacs))
	assert.Equal(t, models.VPCFirstVNI, f.vpc(t, net.ID).VNI)
	assert.Len(t, f.resynced, 1)

	// Staff see where it is and where it may go; its owner sees locations.
	all, err := f.vpcs.List(ctx, "")
	require.NoError(t, err)
	require.Len(t, all, 1)
	require.Len(t, all[0].Nodes, 2)
	assert.Equal(t, models.VPCNodeView{NodeID: spAlpha, Name: "alpha", Region: "East", Home: true, VMs: 1}, all[0].Nodes[0])
	assert.Equal(t, models.VPCNodeView{NodeID: spBeta, Name: "beta", Region: "West", VMs: 2}, all[0].Nodes[1])
	assert.Equal(t, models.VPCSpanMTU, all[0].MTU)
	require.Len(t, all[0].PlaceableNodes, 2, "gamma has no overlay")
	assert.ElementsMatch(t, []string{spEast, spWest}, all[0].PlaceableRegions)
	mine, err := f.vpcs.List(ctx, spAnn)
	require.NoError(t, err)
	require.Len(t, mine[0].Nodes, 2)
	assert.Equal(t, models.VPCNodeView{NodeID: spBeta, Region: "West", VMs: 2}, mine[0].Nodes[1], "a customer is not shown node names")
	require.Len(t, mine[0].PlaceableNodes, 2)
	assert.Empty(t, mine[0].PlaceableNodes[0].Name+mine[0].PlaceableNodes[1].Name)
	assert.ElementsMatch(t, []string{spEast, spWest}, mine[0].PlaceableRegions)
}

// Two customers with the same subnet on the same two nodes: separate network
// ids and gateway MACs, and neither is ever told of the other's VMs.
func TestTwoTenantsSpanningTheSameNodesStayApart(t *testing.T) {
	f := newSpanFixture(t)
	ctx := context.Background()
	ann, bob := f.addVPC(t, "ann-net", spAnn), f.addVPC(t, "bob-net", spBob)
	require.Equal(t, ann.Subnet, bob.Subnet)
	macs := map[string][]string{}
	for _, net := range []models.ManagedNetwork{ann, bob} {
		_, m1 := f.addVM(t, net, spAlpha, "10.0.0.5")
		_, err := f.mn.JoinPoolNode(ctx, net.Bridge, spBeta)
		require.NoError(t, err)
		_, m2 := f.addVM(t, net, spBeta, "10.0.0.6") // the same addresses in both
		require.NoError(t, f.mn.SyncVPCFor(ctx, net.ID, spBeta))
		macs[net.ID] = []string{m1, m2}
	}
	va, vb := f.vpc(t, ann.ID).VNI, f.vpc(t, bob.ID).VNI
	assert.NotZero(t, va)
	assert.NotEqual(t, va, vb, "one network id per VPC")
	assert.NotEqual(t, models.VPCGatewayMAC(ann.ID), models.VPCGatewayMAC(bob.ID))
	for _, pair := range [][2]models.ManagedNetwork{{ann, bob}, {bob, ann}} {
		own, other := pair[0], pair[1]
		for node, agent := range f.nodes {
			req := agent.vpcs[own.ID]
			if req == nil {
				continue
			}
			assert.EqualValues(t, f.vpc(t, own.ID).VNI, req.Vni)
			for _, mac := range macs[other.ID] {
				assert.NotContains(t, req.RemoteMacs, mac, "%s on node %s was told of a VM of %s", own.Name, node, other.Name)
			}
			for mac := range req.RemoteMacs {
				assert.Contains(t, macs[own.ID], mac)
			}
		}
	}
	// An id is never handed out twice, not even after its VPC is deleted.
	require.NoError(t, f.db.Exec(`UPDATE managed_networks SET deleted_at = NOW() WHERE id = ?`, bob.ID).Error)
	third := f.addVPC(t, "third", spBob)
	require.NoError(t, allocateVNI(ctx, f.db, &third))
	assert.Equal(t, vb+1, third.VNI)
	assert.Error(t, f.db.Exec(`UPDATE managed_networks SET vni = ? WHERE id = ?`, va, third.ID).Error, "two VPCs with one network id")
}

func TestVPCRefusesANodeItCannotReach(t *testing.T) {
	f := newSpanFixture(t)
	ctx := context.Background()
	net := f.addVPC(t, "web", spAnn)
	vm, _ := f.addVM(t, net, spAlpha, "10.0.0.5")

	// No overlay on the node asked for.
	_, err := f.mn.JoinNode(ctx, net.ID, spGamma)
	require.ErrorIs(t, err, ErrVPCNode)
	assert.Contains(t, err.Error(), "not enabled on node gamma")
	assert.Empty(t, f.built(t, net))
	assert.Zero(t, f.calls(), "a refused node is not touched")
	blockers := VPCMoveBlockers(ctx, f.db, vm, spGamma)
	require.Len(t, blockers, 1)
	assert.Contains(t, blockers[0], "private network web")
	assert.Empty(t, VPCMoveBlockers(ctx, f.db, vm, spBeta))

	// The overlay there is not in working order.
	require.NoError(t, f.db.Exec(`UPDATE overlay_nodes SET status = 'problem' WHERE node_id = ?`, spBeta).Error)
	_, err = f.mn.JoinNode(ctx, net.ID, spBeta)
	require.ErrorIs(t, err, ErrVPCNode)
	assert.Contains(t, err.Error(), "not in working order")
	require.NoError(t, f.db.Exec(`UPDATE overlay_nodes SET status = 'ok' WHERE node_id = ?`, spBeta).Error)

	// No overlay on the VPC's own node.
	require.NoError(t, f.db.Exec(`DELETE FROM overlay_nodes WHERE node_id = ?`, spAlpha).Error)
	_, err = f.mn.JoinNode(ctx, net.ID, spBeta)
	require.ErrorIs(t, err, ErrVPCNode)
	assert.Contains(t, err.Error(), "not enabled on node alpha")
	// Its own node alone is still fine.
	sync, err := f.mn.JoinNode(ctx, net.ID, spAlpha)
	require.NoError(t, err)
	assert.False(t, sync)

	// The node cannot build the VPC: nothing is promised.
	require.NoError(t, f.db.Exec(`INSERT INTO overlay_nodes (node_id, address, public_key, status) VALUES (?, ?, 'ka', 'ok')`, spAlpha, addrA).Error)
	f.nodes[spBeta].down = true
	_, err = f.mn.JoinNode(ctx, net.ID, spBeta)
	require.ErrorIs(t, err, ErrVPCNode)
	assert.Contains(t, err.Error(), "could not be built on node beta")
}

// A node whose agent builds no link, or refuses it, fails the VM that
// depends on it rather than leaving it cut off from the rest of the VPC.
func TestVPCLinkThatANodeCannotBuildIsAnError(t *testing.T) {
	f := newSpanFixture(t)
	ctx := context.Background()
	net := f.addVPC(t, "web", spAnn)
	f.addVM(t, net, spAlpha, "10.0.0.5")
	_, err := f.mn.JoinPoolNode(ctx, net.Bridge, spBeta)
	require.NoError(t, err)
	f.addVM(t, net, spBeta, "10.0.0.6")

	f.nodes[spBeta].old = true
	err = f.mn.SyncVPCFor(ctx, net.ID, spBeta)
	require.ErrorIs(t, err, ErrVPCNode)
	assert.Contains(t, err.Error(), "too old")

	f.nodes[spBeta].old, f.nodes[spBeta].refuse = false, "the private network overlay is not enabled on this node"
	err = f.mn.SyncVPCFor(ctx, net.ID, spBeta)
	require.ErrorIs(t, err, ErrVPCNode)
	assert.Contains(t, err.Error(), "not enabled on this node")
	// What failed on beta does not fail a caller that depends on alpha.
	require.NoError(t, f.mn.SyncVPCFor(ctx, net.ID, spAlpha))

	f.nodes[spBeta].refuse = ""
	require.NoError(t, f.mn.SyncVPCFor(ctx, net.ID, spBeta))
}

// When the last VM of a VPC leaves a node, the VPC is taken off that node
// and the others drop it; the VPC's own node keeps the VPC, without a link.
func TestVPCLeavesANodeWithItsLastVM(t *testing.T) {
	f := newSpanFixture(t)
	ctx := context.Background()
	net := f.addVPC(t, "web", spAnn)
	f.addVM(t, net, spAlpha, "10.0.0.5")
	_, err := f.mn.JoinPoolNode(ctx, net.Bridge, spBeta)
	require.NoError(t, err)
	vmB, _ := f.addVM(t, net, spBeta, "10.0.0.6")
	require.NoError(t, f.mn.SyncVPCFor(ctx, net.ID, spBeta))
	require.EqualValues(t, models.VPCFirstVNI, f.nodes[spAlpha].vpcs[net.ID].Vni)

	why, err := VPCOverlayInUse(ctx, f.db, spBeta)
	require.NoError(t, err)
	assert.Contains(t, why, "web")
	why, _ = VPCOverlayInUse(ctx, f.db, spAlpha)
	assert.Contains(t, why, "web", "the VPC's own node carries the link too")
	why, _ = VPCOverlayInUse(ctx, f.db, spGamma)
	assert.Empty(t, why)

	// The VM on beta is deleted.
	require.NoError(t, f.db.Exec(`UPDATE ip_addresses SET vm_id = NULL, status = 'available' WHERE vm_id = ?`, vmB).Error)
	require.NoError(t, f.db.Exec(`DELETE FROM vm_nics WHERE vm_id = ?`, vmB).Error)
	require.NoError(t, f.db.Exec(`UPDATE vms SET deleted_at = NOW() WHERE id = ?`, vmB).Error)

	// Just built there: left alone for a moment (a VM being created has no
	// record yet). The link is dropped at once on both.
	require.NoError(t, f.mn.SyncSpanningVPCs(ctx, nil))
	assert.Equal(t, []string{spBeta}, f.built(t, net))
	assert.Zero(t, f.nodes[spAlpha].vpcs[net.ID].Vni)
	assert.Empty(t, f.nodes[spAlpha].vpcs[net.ID].Peers)

	f.age(t)
	// A node that does not answer keeps its record until it does.
	f.nodes[spBeta].down = true
	require.Error(t, f.mn.SyncSpanningVPCs(ctx, nil))
	assert.Equal(t, []string{spBeta}, f.built(t, net))
	require.NoError(t, f.mn.SyncSpanningVPCs(ctx, map[string]bool{spAlpha: true}), "an offline node is skipped, not waited for")
	f.nodes[spBeta].down = false

	require.NoError(t, f.mn.SyncSpanningVPCs(ctx, nil))
	assert.Empty(t, f.built(t, net))
	assert.NotContains(t, f.nodes[spBeta].vpcs, net.ID, "the VPC is taken off the node")
	last := f.nodes[spBeta].reqs[len(f.nodes[spBeta].reqs)-1]
	assert.False(t, last.Create)
	pool, _ := f.pool(t, net)
	on, _ := poolReachesNode(ctx, f.db, pool, spBeta)
	assert.False(t, on, "the pool no longer gives addresses there")
	why, _ = VPCOverlayInUse(ctx, f.db, spBeta)
	assert.Empty(t, why)

	// Back on its own node: the gateway keeps the MAC its guests know, and
	// the network id is kept for the next time.
	require.NoError(t, f.mn.ReconcileNodeVPCs(ctx, spAlpha))
	a := f.nodes[spAlpha].vpcs[net.ID]
	assert.True(t, proto.Equal(&pb.VPCRequest{VpcId: net.ID, Subnet: "10.0.0.0/24", Gateway: "10.0.0.1", Create: true,
		GatewayMac: models.VPCGatewayMAC(net.ID)}, a), "alpha: %v", a)
	assert.Equal(t, models.VPCFirstVNI, f.vpc(t, net.ID).VNI)
}

// A VPC deleted while a node it was built on does not answer comes off that
// node once it does: its namespace, bridge and link are not left there for
// good (the node's agent would rebuild them at every boot).
func TestDeletedVPCComesOffANodeThatWasDown(t *testing.T) {
	f := newSpanFixture(t)
	ctx := context.Background()
	net := f.addVPC(t, "web", spAnn)
	vmA, _ := f.addVM(t, net, spAlpha, "10.0.0.5")
	_, err := f.mn.JoinPoolNode(ctx, net.Bridge, spBeta)
	require.NoError(t, err)
	vmB, _ := f.addVM(t, net, spBeta, "10.0.0.6")
	require.NoError(t, f.mn.SyncVPCFor(ctx, net.ID, spBeta))
	for _, vm := range []string{vmA, vmB} {
		require.NoError(t, f.db.Exec(`UPDATE ip_addresses SET vm_id = NULL, status = 'available' WHERE vm_id = ?`, vm).Error)
		require.NoError(t, f.db.Exec(`UPDATE vms SET deleted_at = NOW() WHERE id = ?`, vm).Error)
	}

	f.nodes[spBeta].down = true
	svc := &VPCService{db: f.db, mn: f.mn, ipam: NewIPAMService(f.db, repository.NewIPAMRepository(f.db))}
	require.NoError(t, svc.Delete(ctx, "", net.ID))
	assert.Equal(t, []string{spBeta}, f.built(t, net), "kept while beta does not answer")
	assert.Contains(t, f.nodes[spBeta].vpcs, net.ID)

	require.NoError(t, f.mn.SyncSpanningVPCs(ctx, map[string]bool{spAlpha: true}), "an offline node is skipped")
	f.nodes[spBeta].down = false
	require.NoError(t, f.mn.SyncSpanningVPCs(ctx, nil))
	assert.NotContains(t, f.nodes[spBeta].vpcs, net.ID, "taken off beta once it answers")
	assert.Empty(t, f.built(t, net))
}

// A VPC's pool is listed for every node it is built on. An imported VM of
// another customer holding the same private address must not be booked into
// it: that would count the VM as one of the VPC's and take the address.
func TestImportedAddressIsNeverBookedIntoAVPC(t *testing.T) {
	f := newSpanFixture(t)
	ctx := context.Background()
	net := f.addVPC(t, "web", spAnn)
	_, err := f.mn.JoinPoolNode(ctx, net.Bridge, spBeta)
	require.NoError(t, err)
	pool, _ := f.pool(t, net)
	require.NoError(t, f.db.Exec(`INSERT INTO ip_addresses (pool_id, address, status) VALUES (?, '10.0.0.5', 'available')`, pool).Error)
	vm := uuid.NewString()
	require.NoError(t, f.db.Exec(`INSERT INTO vms (id, user_id, node_id, hostname, os_template_id, resources, status) VALUES (?, ?, ?, 'imported', ?, '{"cpu":1,"ram":512,"disk":10}', 'running')`,
		vm, spBob, spBeta, spTmpl).Error)

	ipam := NewIPAMService(f.db, repository.NewIPAMRepository(f.db))
	for _, node := range []string{spAlpha, spBeta} {
		require.NoError(t, f.db.Transaction(func(tx *gorm.DB) error {
			return ipam.AssignImportedAddressInTx(ctx, tx, vm, node, "10.0.0.5")
		}))
	}
	var n int64
	require.NoError(t, f.db.Raw(`SELECT COUNT(*) FROM ip_addresses WHERE CAST(pool_id AS TEXT) = ? AND vm_id IS NOT NULL`, pool).Scan(&n).Error)
	assert.Zero(t, n)
}

// A move to another overlay node: the VPC and its link are on the
// destination before the VM is, and follow the VM when the move ends.
func TestVPCFollowsAVMThatMoves(t *testing.T) {
	f := newSpanFixture(t)
	ctx := context.Background()
	net := f.addVPC(t, "web", spAnn)
	_, macStay := f.addVM(t, net, spAlpha, "10.0.0.5")
	mover, macMover := f.addVM(t, net, spAlpha, "10.0.0.6")

	// A VPC pool never stops a move by itself; the VPC's reach decides.
	missing, err := vmPoolsNotOn(ctx, f.db, mover, spBeta, false)
	require.NoError(t, err)
	assert.Empty(t, missing)
	assert.Empty(t, vmPrivateNetworks(ctx, f.db, mover, false))
	assert.Equal(t, []string{"web"}, vmPrivateNetworks(ctx, f.db, mover, true))
	assert.Empty(t, VPCMoveBlockers(ctx, f.db, mover, spBeta))
	assert.NotEmpty(t, VPCMoveBlockers(ctx, f.db, mover, spGamma))

	var mig string
	require.NoError(t, f.db.Raw(`INSERT INTO vm_migrations (vm_id, source_node_id, dest_node_id, mode, status) VALUES (?, ?, ?, 'live', 'running') RETURNING id`,
		mover, spAlpha, spBeta).Scan(&mig).Error)
	require.NoError(t, f.mn.SyncVMNetworks(ctx, mover, spBeta))
	assert.Equal(t, []string{spBeta}, f.built(t, net))
	a, b := f.nodes[spAlpha].vpcs[net.ID], f.nodes[spBeta].vpcs[net.ID]
	require.NotNil(t, b, "the VPC is on the destination before the VM")
	assert.EqualValues(t, models.VPCFirstVNI, b.Vni)
	assert.Equal(t, []string{addrA}, b.Peers)
	assert.ElementsMatch(t, []string{macMover, macStay}, sortedKeys(b.RemoteMacs), "until it has moved, the VM is on its old node")
	assert.Equal(t, []string{addrB}, a.Peers)
	assert.Empty(t, a.RemoteMacs)

	// The destination cannot build it: the move does not start.
	f.nodes[spBeta].refuse = "no VXLAN here"
	require.Error(t, f.mn.SyncVMNetworks(ctx, mover, spBeta))
	f.nodes[spBeta].refuse = ""

	// Moved.
	require.NoError(t, f.db.Exec(`UPDATE vms SET node_id = ? WHERE id = ?`, spBeta, mover).Error)
	require.NoError(t, f.db.Exec(`UPDATE vm_migrations SET status = 'completed' WHERE id = ?`, mig).Error)
	require.NoError(t, f.mn.SyncVMNetworks(ctx, mover, ""))
	a, b = f.nodes[spAlpha].vpcs[net.ID], f.nodes[spBeta].vpcs[net.ID]
	assert.Equal(t, map[string]string{macMover: addrB}, a.RemoteMacs)
	assert.Equal(t, map[string]string{macStay: addrA}, b.RemoteMacs)

	// A failed move leaves the destination to be cleaned up.
	back := f.addVPC(t, "other", spAnn)
	vm2, _ := f.addVM(t, back, spAlpha, "10.0.0.5")
	require.NoError(t, f.db.Raw(`INSERT INTO vm_migrations (vm_id, source_node_id, dest_node_id, mode, status) VALUES (?, ?, ?, 'offline', 'running') RETURNING id`,
		vm2, spAlpha, spBeta).Scan(&mig).Error)
	require.NoError(t, f.mn.SyncVMNetworks(ctx, vm2, spBeta))
	require.Contains(t, f.nodes[spBeta].vpcs, back.ID)
	require.NoError(t, f.db.Exec(`UPDATE vm_migrations SET status = 'failed' WHERE id = ?`, mig).Error)
	f.age(t)
	require.NoError(t, f.mn.SyncVMNetworks(ctx, vm2, ""))
	assert.NotContains(t, f.nodes[spBeta].vpcs, back.ID)
	assert.Empty(t, f.built(t, back))
	assert.Equal(t, []string{spBeta}, f.built(t, net), "the other VPC is untouched")
}

// Placement: the VPC's own node unless a node or another region is asked
// for, and then only a node the VPC can reach.
func TestPlaceVPCVM(t *testing.T) {
	f := newSpanFixture(t)
	ctx := context.Background()
	net := f.addVPC(t, "web", spAnn)
	var offered []string
	among := func(nodes []models.Node) (string, error) {
		offered = nil
		for _, n := range nodes {
			offered = append(offered, n.Name)
		}
		return nodes[0].ID, nil
	}

	got, err := f.vpcs.PlaceVM(ctx, &net, "", "", among)
	require.NoError(t, err)
	assert.Equal(t, spAlpha, got, "no node, no region: where it always went")
	got, err = f.vpcs.PlaceVM(ctx, &net, "", spEast, among)
	require.NoError(t, err)
	assert.Equal(t, spAlpha, got, "its own region")
	assert.Nil(t, offered)

	got, err = f.vpcs.PlaceVM(ctx, &net, "", spWest, among)
	require.NoError(t, err)
	assert.Equal(t, spBeta, got)
	assert.Equal(t, []string{"beta"}, offered, "gamma is in the region but has no overlay")

	got, err = f.vpcs.PlaceVM(ctx, &net, spBeta, "", among)
	require.NoError(t, err)
	assert.Equal(t, spBeta, got, "a node staff chose")
	_, err = f.vpcs.PlaceVM(ctx, &net, spGamma, "", among)
	require.ErrorIs(t, err, ErrVPCNode)

	// The region has no node the VPC reaches.
	require.NoError(t, f.db.Exec(`DELETE FROM overlay_nodes WHERE node_id = ?`, spBeta).Error)
	_, err = f.vpcs.PlaceVM(ctx, &net, "", spWest, among)
	require.ErrorIs(t, err, ErrVPCWrongRegion)
}

// A floating IP's range is routed to the nodes of its pool only.
func TestPoolReachesNode(t *testing.T) {
	f := newSpanFixture(t)
	ctx := context.Background()
	var bound, anywhere string
	require.NoError(t, f.db.Raw(`INSERT INTO ip_pools (name, cidr, gateway, bridge) VALUES ('alpha-public', '198.51.100.0/24', '198.51.100.1', 'br0') RETURNING id`).Scan(&bound).Error)
	require.NoError(t, f.db.Exec(`INSERT INTO ip_pool_nodes (pool_id, node_id) VALUES (?, ?)`, bound, spAlpha).Error)
	require.NoError(t, f.db.Raw(`INSERT INTO ip_pools (name, cidr, gateway, bridge) VALUES ('anywhere', '203.0.113.0/24', '203.0.113.1', 'br0') RETURNING id`).Scan(&anywhere).Error)
	for _, tc := range []struct {
		pool, node string
		want       bool
	}{{bound, spAlpha, true}, {bound, spBeta, false}, {anywhere, spBeta, true}} {
		got, err := poolReachesNode(ctx, f.db, tc.pool, tc.node)
		require.NoError(t, err)
		assert.Equal(t, tc.want, got, fmt.Sprintf("pool %s on node %s", tc.pool, tc.node))
	}
}
