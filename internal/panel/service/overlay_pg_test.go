//go:build pg

package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"

	pb "github.com/maburvm/panel/internal/shared/grpc/pb/api/proto"
	"github.com/maburvm/panel/internal/shared/models"
)

const (
	ovAlpha = "bbbbbbbb-0000-0000-0000-00000000000a"
	ovBeta  = "bbbbbbbb-0000-0000-0000-00000000000b"
	ovGamma = "bbbbbbbb-0000-0000-0000-00000000000c"
)

// fakeOverlayNode is a node's agent as far as the overlay goes.
type fakeOverlayNode struct {
	pb.NodeAgentClient
	key string
	// down: the agent does not answer. old: it does not know the overlay.
	// refuse: why it will not build what it is asked.
	down, old bool
	refuse    string
	// cfg is what the node last built; nil when the overlay is off there.
	cfg *pb.SetOverlayRequest
	// age is the seconds since the last handshake per peer node; a peer
	// missing here never shook hands.
	age  map[string]int64
	sets int
}

func ovKey(seed string) string {
	return base64.StdEncoding.EncodeToString([]byte((seed + strings.Repeat("-", 32))[:32]))
}

func (n *fakeOverlayNode) SetOverlay(_ context.Context, req *pb.SetOverlayRequest, _ ...grpc.CallOption) (*pb.SetOverlayResponse, error) {
	switch {
	case n.down:
		return nil, errors.New("connection refused")
	case n.old:
		return nil, status.Error(codes.Unimplemented, "unknown method SetOverlay")
	case !req.Enabled:
		n.cfg = nil
		return &pb.SetOverlayResponse{Success: true}, nil
	case n.refuse != "":
		return &pb.SetOverlayResponse{Error: &pb.ErrorResponse{Message: n.refuse}}, nil
	}
	n.cfg = req
	n.sets++
	return &pb.SetOverlayResponse{Success: true, PublicKey: n.key}, nil
}

func (n *fakeOverlayNode) GetOverlayStatus(_ context.Context, _ *pb.GetOverlayStatusRequest, _ ...grpc.CallOption) (*pb.GetOverlayStatusResponse, error) {
	switch {
	case n.down:
		return nil, errors.New("connection refused")
	case n.old:
		return nil, status.Error(codes.Unimplemented, "unknown method GetOverlayStatus")
	case n.cfg == nil:
		return &pb.GetOverlayStatusResponse{Success: true}, nil
	}
	resp := &pb.GetOverlayStatusResponse{Success: true, Enabled: true, InterfaceUp: true, PublicKey: n.key,
		ListenPort: n.cfg.ListenPort, Address: n.cfg.Address, Range: n.cfg.Range}
	for _, p := range n.cfg.Peers {
		sp := &pb.OverlayPeer{NodeId: p.NodeId, PublicKey: p.PublicKey, Endpoint: p.Endpoint, Address: p.Address, HandshakeAgeSeconds: -1}
		if age, ok := n.age[p.NodeId]; ok {
			// A clock that is an hour off: only the age counts.
			sp.HandshakeAgeSeconds, sp.LatestHandshake, sp.RxBytes, sp.TxBytes = age, time.Now().Add(time.Hour).Unix(), 10, 20
		}
		resp.Peers = append(resp.Peers, sp)
	}
	return resp, nil
}

// peers lists what the node was last told of its peers, sorted.
func (n *fakeOverlayNode) peers() []string {
	var out []string
	if n.cfg != nil {
		for _, p := range n.cfg.Peers {
			out = append(out, p.NodeId+" "+p.PublicKey+" "+p.Endpoint+" "+p.Address)
		}
	}
	sort.Strings(out)
	return out
}

type overlayFixture struct {
	db    *gorm.DB
	svc   *OverlayService
	nodes map[string]*fakeOverlayNode
	now   time.Time
}

func newOverlayFixture(t *testing.T) *overlayFixture {
	db := migrationDB(t)
	require.NoError(t, db.Exec(`INSERT INTO nodes (id, name, ip_address, token, status) VALUES
		(?, 'alpha', '192.0.2.10', 'oa', 'active'), (?, 'beta', '198.51.100.20', 'ob', 'active'), (?, 'gamma', '203.0.113.30', 'oc', 'active')`,
		ovAlpha, ovBeta, ovGamma).Error)
	f := &overlayFixture{db: db, now: time.Now(), nodes: map[string]*fakeOverlayNode{
		ovAlpha: {key: ovKey("alpha"), age: map[string]int64{}},
		ovBeta:  {key: ovKey("beta"), age: map[string]int64{}},
		ovGamma: {key: ovKey("gamma"), age: map[string]int64{}},
	}}
	f.svc = &OverlayService{db: db, alerts: NewAlertService(db, nil, alertTestKey), now: func() time.Time { return f.now },
		agent: func(ctx context.Context, n *models.Node) (pb.NodeAgentClient, context.Context, error) {
			return f.nodes[n.ID], ctx, nil
		}}
	t.Cleanup(func() { OverlayInUse = nil })
	return f
}

func (f *overlayFixture) row(t *testing.T, id string) models.OverlayNode {
	var r models.OverlayNode
	require.NoError(t, f.db.Where("node_id = ?", id).First(&r).Error)
	return r
}

func (f *overlayFixture) poll(ids ...string) {
	for _, id := range ids {
		var n models.Node
		f.db.Where("id = ?", id).First(&n)
		f.svc.Poll(context.Background(), &n)
	}
}

func (f *overlayFixture) firing(t *testing.T, a, b string) bool {
	var n int64
	require.NoError(t, f.db.Model(&models.Alert{}).Where("alert_key = ? AND state = ? AND clear_since IS NULL", overlayPairKey(a, b), models.AlertStateFiring).Count(&n).Error)
	return n > 0
}

func (f *overlayFixture) pair(t *testing.T, a, b string) OverlayPairView {
	v, err := f.svc.View(context.Background())
	require.NoError(t, err)
	for _, p := range v.Pairs {
		if (p.A == a && p.B == b) || (p.A == b && p.B == a) {
			return p
		}
	}
	t.Fatalf("no pair %s %s in %+v", a, b, v.Pairs)
	return OverlayPairView{}
}

func TestOverlayEnableGivesEveryNodeTheWholeMesh(t *testing.T) {
	f := newOverlayFixture(t)
	ctx := context.Background()
	alpha, beta, gamma := f.nodes[ovAlpha], f.nodes[ovBeta], f.nodes[ovGamma]

	require.NoError(t, f.svc.Enable(ctx, ovAlpha, OverlayNodeInput{}))
	a := f.row(t, ovAlpha)
	assert.Equal(t, "100.96.0.1", a.Address)
	assert.Equal(t, 51820, a.ListenPort)
	assert.Equal(t, alpha.key, a.PublicKey)
	assert.Empty(t, alpha.peers(), "the first node has nobody to talk to")
	assert.Equal(t, "100.96.0.0/24", alpha.cfg.Range)
	assert.Nil(t, beta.cfg, "enabling one node touches no other")
	assert.Nil(t, gamma.cfg)

	require.NoError(t, f.svc.Enable(ctx, ovBeta, OverlayNodeInput{ListenPort: 51900, Endpoint: "198.51.100.99"}))
	require.NoError(t, f.svc.Enable(ctx, ovGamma, OverlayNodeInput{}))
	assert.Equal(t, "100.96.0.2", f.row(t, ovBeta).Address)
	assert.Equal(t, "100.96.0.3", f.row(t, ovGamma).Address)

	// Every node knows every other: key, endpoint (the override where set,
	// else the address the panel uses) and the peer's own overlay address.
	wantA := ovAlpha + " " + alpha.key + " 192.0.2.10:51820 100.96.0.1"
	wantB := ovBeta + " " + beta.key + " 198.51.100.99:51900 100.96.0.2"
	wantG := ovGamma + " " + gamma.key + " 203.0.113.30:51820 100.96.0.3"
	assert.Equal(t, []string{wantB, wantG}, alpha.peers())
	assert.Equal(t, []string{wantA, wantG}, beta.peers())
	assert.Equal(t, []string{wantA, wantB}, gamma.peers())
	assert.Equal(t, int32(25), alpha.cfg.KeepaliveSeconds)

	v, err := f.svc.View(ctx)
	require.NoError(t, err)
	assert.Len(t, v.Nodes, 3)
	assert.Len(t, v.Pairs, 3)
	for _, p := range v.Pairs {
		assert.Equal(t, OverlayPairStarting, p.State, "just enabled is not down")
	}
	raw, _ := json.Marshal(v)
	assert.NotContains(t, strings.ToLower(string(raw)), "private", "no answer has a private key field")

	// Changing a node's port keeps its address and key, and the others follow.
	require.NoError(t, f.svc.Enable(ctx, ovAlpha, OverlayNodeInput{ListenPort: 51821}))
	assert.Equal(t, "100.96.0.1", f.row(t, ovAlpha).Address)
	assert.Contains(t, beta.peers()[0], "192.0.2.10:51821")
}

func TestOverlayRangeIsValidated(t *testing.T) {
	f := newOverlayFixture(t)
	ctx := context.Background()
	require.NoError(t, f.db.Exec(`INSERT INTO ip_pools (name, family, cidr) VALUES ('cgnat', 'ipv4', '100.70.0.0/16')`).Error)
	require.NoError(t, f.db.Exec(`UPDATE nodes SET ip_address = '100.80.0.5' WHERE id = ?`, ovGamma).Error)

	for name, cidr := range map[string]string{
		"a customer range":        "10.0.0.0/24",
		"a public range":          "203.0.113.0/24",
		"the VPC link range":      "169.254.128.0/24",
		"IPv6":                    "fd00::/64",
		"too large":               "100.64.0.0/10",
		"too small":               "100.96.0.0/30",
		"over an IP pool":         "100.70.1.0/24",
		"around a node's address": "100.80.0.0/24",
		"not a range":             "overlay",
	} {
		err := f.svc.SetRange(ctx, cidr)
		assert.ErrorIs(t, err, ErrOverlay, name)
	}
	assert.Equal(t, models.DefaultOverlayRange, OverlayRange(ctx, f.db))

	require.NoError(t, f.svc.SetRange(ctx, "100.100.7.9/28"))
	assert.Equal(t, "100.100.7.0/28", OverlayRange(ctx, f.db))
	require.NoError(t, f.svc.Enable(ctx, ovAlpha, OverlayNodeInput{}))
	assert.Equal(t, "100.100.7.1", f.row(t, ovAlpha).Address)
	assert.ErrorIs(t, f.svc.SetRange(ctx, "100.101.0.0/24"), ErrOverlay, "addresses in use come from the range")
	// While enabled, a new pool over the saved range is refused at creation.
	assert.ErrorContains(t, CheckOverlayRangeFree(ctx, f.db, "100.100.7.8/29"), "overlay range 100.100.7.0/28")
	assert.NoError(t, CheckOverlayRangeFree(ctx, f.db, "100.100.8.0/29"))

	// A pool added over the range later stops the next enable.
	require.NoError(t, f.db.Exec(`INSERT INTO ip_pools (name, family, cidr) VALUES ('late', 'ipv4', '100.100.0.0/16')`).Error)
	err := f.svc.Enable(ctx, ovBeta, OverlayNodeInput{})
	require.ErrorIs(t, err, ErrOverlay)
	assert.Contains(t, err.Error(), "late")
	assert.Nil(t, f.nodes[ovBeta].cfg)
}

func TestOverlayEnableRecordsNothingWhenTheNodeCannot(t *testing.T) {
	f := newOverlayFixture(t)
	ctx := context.Background()
	require.NoError(t, f.svc.Enable(ctx, ovAlpha, OverlayNodeInput{}))
	sets := f.nodes[ovAlpha].sets

	f.nodes[ovBeta].old = true
	err := f.svc.Enable(ctx, ovBeta, OverlayNodeInput{})
	require.ErrorIs(t, err, ErrOverlay)
	assert.Contains(t, err.Error(), "node beta needs an agent update")

	f.nodes[ovGamma].refuse = "this node's route 100.64.0.0/10 dev eth9 overlaps the overlay range 100.96.0.0/24"
	err = f.svc.Enable(ctx, ovGamma, OverlayNodeInput{})
	require.ErrorIs(t, err, ErrOverlay)
	assert.Contains(t, err.Error(), "overlaps the overlay range")

	for name, in := range map[string]OverlayNodeInput{
		"a port out of range":      {ListenPort: 70000},
		"an endpoint with a port":  {Endpoint: "198.51.100.1:51820"},
		"an endpoint by name":      {Endpoint: "node.example"},
		"an endpoint in the range": {Endpoint: "100.96.0.77"},
		"another node's endpoint":  {Endpoint: "192.0.2.10"},
	} {
		assert.ErrorIs(t, f.svc.Enable(ctx, ovGamma, in), ErrOverlay, name)
	}
	// A NAT VM's block on gamma holds the port: WireGuard would lose its
	// packets to that VM.
	require.NoError(t, f.db.Create(&models.NATPortBlock{VMID: "cccccccc-0000-0000-0000-000000000001", NodeID: ovGamma, StartPort: 51800, PortCount: 50}).Error)
	f.nodes[ovGamma].refuse = ""
	err = f.svc.Enable(ctx, ovGamma, OverlayNodeInput{})
	require.ErrorIs(t, err, ErrOverlay)
	assert.Contains(t, err.Error(), "port 51820 on node gamma is forwarded to a VM")
	assert.ErrorIs(t, f.svc.Enable(ctx, "bbbbbbbb-0000-0000-0000-0000000000ff", OverlayNodeInput{}), ErrNodeNotFound)
	assert.ErrorIs(t, f.svc.Enable(ctx, "not-a-uuid", OverlayNodeInput{}), ErrNodeNotFound)

	var n int64
	require.NoError(t, f.db.Model(&models.OverlayNode{}).Count(&n).Error)
	assert.EqualValues(t, 1, n, "only alpha is in the mesh")
	assert.Equal(t, sets, f.nodes[ovAlpha].sets, "a refused enable sends the others nothing")
}

// A node that is away when the mesh changes gets the new list at its next
// check, and holds nobody up meanwhile.
func TestOverlayNodeThatMissedAChangeCatchesUp(t *testing.T) {
	f := newOverlayFixture(t)
	ctx := context.Background()
	alpha, beta := f.nodes[ovAlpha], f.nodes[ovBeta]
	require.NoError(t, f.svc.Enable(ctx, ovAlpha, OverlayNodeInput{}))
	require.NoError(t, f.svc.Enable(ctx, ovBeta, OverlayNodeInput{}))

	beta.down = true
	require.NoError(t, f.svc.Enable(ctx, ovGamma, OverlayNodeInput{}))
	assert.Len(t, alpha.peers(), 2)
	assert.Len(t, beta.peers(), 1, "beta did not hear of gamma")
	assert.Equal(t, models.OverlayPending, f.row(t, ovBeta).Status)

	f.poll(ovBeta) // still away: nothing changes
	assert.Equal(t, models.OverlayPending, f.row(t, ovBeta).Status)

	beta.down = false
	f.poll(ovBeta)
	assert.Len(t, beta.peers(), 2)
	assert.Equal(t, models.OverlayOK, f.row(t, ovBeta).Status)

	// In line: a check sends nothing.
	sets := beta.sets
	f.poll(ovBeta)
	assert.Equal(t, sets, beta.sets)
}

// A node that lost its overlay (wiped data directory) is rebuilt with a new
// key, and the others learn the key.
func TestOverlayNodeThatLostItsKeyIsRebuilt(t *testing.T) {
	f := newOverlayFixture(t)
	ctx := context.Background()
	alpha, beta := f.nodes[ovAlpha], f.nodes[ovBeta]
	require.NoError(t, f.svc.Enable(ctx, ovAlpha, OverlayNodeInput{}))
	require.NoError(t, f.svc.Enable(ctx, ovBeta, OverlayNodeInput{}))

	beta.cfg, beta.key = nil, ovKey("beta-2")
	f.poll(ovBeta)
	require.NotNil(t, beta.cfg, "the node was given its settings again")
	assert.Equal(t, beta.key, f.row(t, ovBeta).PublicKey)
	assert.Contains(t, alpha.peers()[0], ovKey("beta"), "alpha has the old key until its check")
	f.poll(ovAlpha)
	assert.Contains(t, alpha.peers()[0], beta.key)
}

func TestOverlayAlertsWhenAPairStopsShakingHands(t *testing.T) {
	f := newOverlayFixture(t)
	ctx := context.Background()
	alpha, beta := f.nodes[ovAlpha], f.nodes[ovBeta]
	require.NoError(t, f.svc.Enable(ctx, ovAlpha, OverlayNodeInput{}))
	require.NoError(t, f.svc.Enable(ctx, ovBeta, OverlayNodeInput{}))

	// Never a handshake, but only just enabled.
	f.poll(ovAlpha, ovBeta)
	assert.Equal(t, OverlayPairStarting, f.pair(t, ovAlpha, ovBeta).State)
	assert.False(t, f.firing(t, ovAlpha, ovBeta))

	// Still none once the grace is over: down, and operators are told.
	f.now = f.now.Add(6 * time.Minute)
	f.poll(ovAlpha, ovBeta)
	assert.Equal(t, OverlayPairDown, f.pair(t, ovAlpha, ovBeta).State)
	assert.True(t, f.firing(t, ovAlpha, ovBeta))
	var a models.Alert
	require.NoError(t, f.db.Where("alert_key = ?", overlayPairKey(ovAlpha, ovBeta)).First(&a).Error)
	assert.Equal(t, models.AlertKindOverlay, a.Kind)
	assert.Contains(t, a.Title, "alpha and beta")
	assert.Contains(t, a.Detail, "51820")

	// The link comes up: judged by the age each node reports, whatever its clock says.
	alpha.age[ovBeta], beta.age[ovAlpha] = 30, 31
	f.poll(ovAlpha, ovBeta)
	p := f.pair(t, ovAlpha, ovBeta)
	assert.Equal(t, OverlayPairUp, p.State)
	require.NotNil(t, p.LastHandshake)
	assert.WithinDuration(t, f.now.Add(-30*time.Second), *p.LastHandshake, 2*time.Second)
	assert.EqualValues(t, 10, p.RxBytes)
	assert.False(t, f.firing(t, ovAlpha, ovBeta), "cleared on recovery")

	// It goes quiet again.
	alpha.age[ovBeta], beta.age[ovAlpha] = 900, 900
	f.poll(ovAlpha, ovBeta)
	assert.Equal(t, OverlayPairDown, f.pair(t, ovAlpha, ovBeta).State)
	assert.True(t, f.firing(t, ovAlpha, ovBeta))

	// One side stops answering: the other's report still decides.
	beta.down = true
	f.now = f.now.Add(4 * time.Minute)
	f.poll(ovAlpha, ovBeta)
	assert.Equal(t, OverlayPairDown, f.pair(t, ovAlpha, ovBeta).State)
	// Nobody has reported lately: unknown, and the alert is left as it is.
	alpha.down = true
	f.now = f.now.Add(10 * time.Minute)
	f.poll(ovAlpha, ovBeta)
	assert.Equal(t, OverlayPairUnknown, f.pair(t, ovAlpha, ovBeta).State)
	assert.True(t, f.firing(t, ovAlpha, ovBeta))
}

func TestOverlayDisable(t *testing.T) {
	f := newOverlayFixture(t)
	ctx := context.Background()
	alpha, beta, gamma := f.nodes[ovAlpha], f.nodes[ovBeta], f.nodes[ovGamma]
	for _, id := range []string{ovAlpha, ovBeta, ovGamma} {
		require.NoError(t, f.svc.Enable(ctx, id, OverlayNodeInput{}))
	}
	f.now = f.now.Add(6 * time.Minute)
	f.poll(ovAlpha, ovBeta, ovGamma)
	require.True(t, f.firing(t, ovBeta, ovGamma))

	assert.ErrorIs(t, f.svc.Disable(ctx, "bbbbbbbb-0000-0000-0000-0000000000ff", false), ErrOverlayNotEnabled)

	// A private network that spans nodes keeps the node's link.
	OverlayInUse = func(_ context.Context, _ *gorm.DB, nodeID string) (string, error) {
		return "private network web still has VMs on this node and on another", nil
	}
	err := f.svc.Disable(ctx, ovGamma, true)
	require.ErrorIs(t, err, ErrOverlay)
	assert.Contains(t, err.Error(), "private network web")
	assert.NotNil(t, gamma.cfg)
	OverlayInUse = nil

	// A node that does not answer stays in, unless forced.
	gamma.down = true
	require.ErrorIs(t, f.svc.Disable(ctx, ovGamma, false), ErrOverlay)
	assert.Len(t, alpha.peers(), 2)
	require.NoError(t, f.svc.Disable(ctx, ovGamma, true))
	assert.Len(t, alpha.peers(), 1, "the others drop the node's key")
	assert.Len(t, beta.peers(), 1)
	assert.False(t, f.firing(t, ovBeta, ovGamma), "its alerts are closed")

	// An ordinary disable removes it on the node.
	require.NoError(t, f.svc.Disable(ctx, ovBeta, false))
	assert.Nil(t, beta.cfg)
	assert.Empty(t, alpha.peers())
	v, err := f.svc.View(ctx)
	require.NoError(t, err)
	assert.Len(t, v.Nodes, 1)
	assert.Empty(t, v.Pairs)

	// The freed address is handed out again.
	gamma.down = false
	require.NoError(t, f.svc.Enable(ctx, ovGamma, OverlayNodeInput{}))
	assert.Equal(t, "100.96.0.2", f.row(t, ovGamma).Address)
}

// A node removed from the panel leaves the mesh: the others drop its key.
func TestOverlayForgetsARemovedNode(t *testing.T) {
	f := newOverlayFixture(t)
	ctx := context.Background()
	require.NoError(t, f.svc.Enable(ctx, ovAlpha, OverlayNodeInput{}))
	require.NoError(t, f.svc.Enable(ctx, ovBeta, OverlayNodeInput{}))
	require.NoError(t, f.db.Exec(`UPDATE nodes SET deleted_at = NOW() WHERE id = ?`, ovBeta).Error)
	f.poll(ovAlpha)
	assert.Empty(t, f.nodes[ovAlpha].peers())
	assert.False(t, f.svc.EnabledOn(ctx, ovBeta))
}

func TestOverlayOldAgentIsShownAsNeedingAnUpdate(t *testing.T) {
	f := newOverlayFixture(t)
	ctx := context.Background()
	require.NoError(t, f.svc.Enable(ctx, ovAlpha, OverlayNodeInput{}))
	require.NoError(t, f.svc.Enable(ctx, ovBeta, OverlayNodeInput{}))
	f.nodes[ovBeta].old = true // rolled back to an agent without the overlay
	f.poll(ovBeta)
	r := f.row(t, ovBeta)
	assert.Equal(t, models.OverlayNeedsUpdate, r.Status)
	assert.Contains(t, r.StatusNote, "Update the agent")
}
