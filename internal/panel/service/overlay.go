package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	pb "github.com/maburvm/panel/internal/shared/grpc/pb/api/proto"
	"github.com/maburvm/panel/internal/shared/models"
)

// The private network overlay: an encrypted, authenticated WireGuard mesh
// between the nodes staff enable it on, because traffic between sites crosses
// the public internet. It is opt-in per node and nothing here acts on a node
// the overlay is not enabled on.
//
// Each node makes its own key pair and keeps the private half. The panel
// gives every enabled node an address in the overlay range and the list of
// the others (public key, endpoint, overlay address); a node accepts only a
// peer's own /32. The panel is where the list comes from, not a hop: a node
// keeps its mesh up from its own saved settings while the panel is away.

var (
	// ErrOverlay is an overlay change that was refused; the text says why.
	ErrOverlay = errors.New("private network overlay")
	// ErrOverlayNotEnabled is a node the overlay is not enabled on.
	ErrOverlayNotEnabled = errors.New("the overlay is not enabled on that node")
)

// OverlaySettingsSection is the system_settings row holding the overlay range.
const OverlaySettingsSection = "overlay"

const (
	// overlayStaleAfter is how long a pair may go without a handshake before
	// it counts as down. A healthy pair shakes hands every two minutes.
	overlayStaleAfter = 5 * time.Minute
	// overlayReportFresh is how old a node's report may be and still say
	// something about its peers.
	overlayReportFresh = 3 * time.Minute
	// overlayCallTimeout bounds one call to one node's agent.
	overlayCallTimeout = 30 * time.Second
)

// Pair states.
const (
	OverlayPairUp = "up"
	// OverlayPairStarting: enabled or changed too recently to judge.
	OverlayPairStarting = "starting"
	OverlayPairDown     = "down"
	// OverlayPairUnknown: neither node has reported lately.
	OverlayPairUnknown = "unknown"
)

// OverlayInUse, when set, says why the overlay cannot be disabled on a node
// ("" when it can). Private networks that span nodes set it, so a node that
// still carries one keeps its link.
var OverlayInUse func(ctx context.Context, db *gorm.DB, nodeID string) (string, error)

// errOverlayOldAgent is a node whose agent does not know the overlay.
var errOverlayOldAgent = errors.New("needs an agent update")

func refuseOverlay(format string, args ...interface{}) error {
	return fmt.Errorf("%w: %s", ErrOverlay, fmt.Sprintf(format, args...))
}

// OverlayService manages which nodes are in the mesh and what each says of
// its peers.
type OverlayService struct {
	db     *gorm.DB
	agent  func(ctx context.Context, node *models.Node) (pb.NodeAgentClient, context.Context, error)
	alerts *AlertService
	now    func() time.Time
}

// NewOverlayService builds the service on the VM service's node connections.
// alerts may be nil: nobody is told then.
func NewOverlayService(db *gorm.DB, vms *VMService, alerts *AlertService) *OverlayService {
	return &OverlayService{db: db, agent: nodeAgent(vms), alerts: alerts, now: time.Now}
}

// overlayMember is an enabled node with its row.
type overlayMember struct {
	row  models.OverlayNode
	node models.Node
}

// endpoint is where the other nodes reach this one: the override, else the
// address the panel reaches the node at.
func (m overlayMember) endpoint() (netip.AddrPort, error) {
	host := m.row.Endpoint
	if host == "" {
		host, _, _ = strings.Cut(m.node.IPAddress, "/")
	}
	a, err := netip.ParseAddr(host)
	if err != nil || !a.Is4() || !a.IsGlobalUnicast() {
		return netip.AddrPort{}, fmt.Errorf("node %s has no IPv4 address the other nodes can reach (%q); set an endpoint address", m.node.Name, host)
	}
	return netip.AddrPortFrom(a, uint16(m.row.ListenPort)), nil
}

// OverlayRange is the range nodes get their overlay addresses from.
func OverlayRange(ctx context.Context, db *gorm.DB) string {
	var raw string
	if err := db.WithContext(ctx).Raw("SELECT CAST(data AS TEXT) FROM system_settings WHERE section = ?", OverlaySettingsSection).Scan(&raw).Error; err == nil && raw != "" {
		var saved struct {
			Range string `json:"range"`
		}
		if json.Unmarshal([]byte(raw), &saved) == nil && saved.Range != "" {
			return saved.Range
		}
	}
	return models.DefaultOverlayRange
}

// CheckOverlayRangeFree refuses an IP pool range that overlaps the overlay
// range while the overlay is enabled on any node: the nodes route those
// addresses into the tunnel and drop them anywhere else.
func CheckOverlayRangeFree(ctx context.Context, db *gorm.DB, cidr string) error {
	c, err := netip.ParsePrefix(strings.TrimSpace(cidr))
	if err != nil {
		return nil // the pool's own checks say what is wrong
	}
	var n int64
	if db.WithContext(ctx).Model(&models.OverlayNode{}).Count(&n).Error != nil || n == 0 {
		return nil
	}
	if rng, err := models.ParseOverlayRange(OverlayRange(ctx, db)); err == nil && c.Overlaps(rng) {
		return fmt.Errorf("%s overlaps the private network overlay range %s, which the nodes keep for their links; pick another range", c, rng)
	}
	return nil
}

// overlayPort is the UDP port the overlay listens on at a node; 0 where it is
// not enabled. No port forward or NAT port block on that node may take it: a
// forward there would hand the other nodes' WireGuard packets to a VM.
func overlayPort(ctx context.Context, db *gorm.DB, nodeID string) int {
	var port int
	// Quiet: a schema without the table (an older test database) has none.
	db.WithContext(ctx).Session(&gorm.Session{Logger: gormlogger.Discard}).
		Raw("SELECT listen_port FROM overlay_nodes WHERE node_id = ?", nodeID).Scan(&port)
	return port
}

// members lists the enabled nodes, oldest first. A row whose node no longer
// exists is dropped, so the others stop accepting its key.
func (s *OverlayService) members(ctx context.Context) ([]overlayMember, error) {
	var rows []models.OverlayNode
	if err := s.db.WithContext(ctx).Order("created_at, node_id").Find(&rows).Error; err != nil || len(rows) == 0 {
		return nil, err
	}
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.NodeID
	}
	var nodes []models.Node
	// As text: a node id is not a UUID on every install.
	if err := s.db.WithContext(ctx).Where("CAST(id AS TEXT) IN ?", ids).Find(&nodes).Error; err != nil {
		return nil, err
	}
	byID := map[string]models.Node{}
	for _, n := range nodes {
		byID[n.ID] = n
	}
	out := make([]overlayMember, 0, len(rows))
	for _, r := range rows {
		n, ok := byID[r.NodeID]
		if !ok {
			s.db.WithContext(ctx).Where("node_id = ?", r.NodeID).Delete(&models.OverlayNode{})
			s.dropAlerts(ctx, r.NodeID, ids, "Closed: the node was removed")
			continue
		}
		out = append(out, overlayMember{row: r, node: n})
	}
	return out, nil
}

// checkRange refuses a range that overlaps an IP pool or holds a node's own
// address. Each node also refuses one that overlaps its addresses or routes.
func (s *OverlayService) checkRange(ctx context.Context, rng netip.Prefix) error {
	var pools []models.IPPool
	if err := s.db.WithContext(ctx).Find(&pools).Error; err != nil {
		return err
	}
	for _, p := range pools {
		if c, err := netip.ParsePrefix(p.CIDR); err == nil && c.Overlaps(rng) {
			return refuseOverlay("the overlay range %s overlaps IP pool %s (%s); pick a free range", rng, p.Name, p.CIDR)
		}
	}
	var nodes []models.Node
	if err := s.db.WithContext(ctx).Find(&nodes).Error; err != nil {
		return err
	}
	for _, n := range nodes {
		host, _, _ := strings.Cut(n.IPAddress, "/")
		if a, err := netip.ParseAddr(host); err == nil && rng.Contains(a) {
			return refuseOverlay("the overlay range %s holds the address of node %s (%s); pick a free range", rng, n.Name, a)
		}
	}
	return nil
}

// SetRange changes the overlay range. Every node's address comes from it, so
// it can only change while the overlay is enabled on no node.
func (s *OverlayService) SetRange(ctx context.Context, cidr string) error {
	rng, err := models.ParseOverlayRange(cidr)
	if err != nil {
		return refuseOverlay("%v", err)
	}
	defer lockMembers("overlay")()
	var n int64
	if err := s.db.WithContext(ctx).Model(&models.OverlayNode{}).Count(&n).Error; err != nil {
		return err
	}
	if n > 0 {
		return refuseOverlay("the range cannot change while the overlay is enabled on %d nodes; disable it on each first", n)
	}
	if err := s.checkRange(ctx, rng); err != nil {
		return err
	}
	raw, _ := json.Marshal(map[string]string{"range": rng.String()})
	return s.db.WithContext(ctx).Exec(
		"INSERT INTO system_settings (section, data, updated_at) VALUES (?, ?::jsonb, NOW()) "+
			"ON CONFLICT (section) DO UPDATE SET data = EXCLUDED.data, updated_at = NOW()",
		OverlaySettingsSection, string(raw)).Error
}

// request is what a node is asked to build: its own settings and every other
// member that has a key.
func overlayRequest(self overlayMember, members []overlayMember, rng string) (*pb.SetOverlayRequest, error) {
	req := &pb.SetOverlayRequest{Enabled: true, ListenPort: int32(self.row.ListenPort), Address: self.row.Address, Range: rng, KeepaliveSeconds: models.OverlayKeepalive}
	for _, m := range members {
		if m.row.NodeID == self.row.NodeID || m.row.PublicKey == "" {
			continue
		}
		ep, err := m.endpoint()
		if err != nil {
			return nil, err
		}
		req.Peers = append(req.Peers, &pb.OverlayPeer{NodeId: m.row.NodeID, PublicKey: m.row.PublicKey, Endpoint: ep.String(), Address: m.row.Address})
	}
	return req, nil
}

// set sends a node its overlay settings (or, with req.Enabled false, takes
// the overlay off it) and returns the node's public key. errNoAnswer is a
// node that could not be asked, errOverlayOldAgent one that is too old; any
// other error is the node refusing.
func (s *OverlayService) set(ctx context.Context, node *models.Node, req *pb.SetOverlayRequest) (string, error) {
	client, actx, err := s.agent(ctx, node)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errNoAnswer, err)
	}
	cctx, cancel := context.WithTimeout(actx, overlayCallTimeout)
	defer cancel()
	resp, err := client.SetOverlay(cctx, req)
	switch {
	case unimplemented(err):
		return "", fmt.Errorf("node %s %w before it can join the private network overlay", node.Name, errOverlayOldAgent)
	case err != nil:
		return "", fmt.Errorf("%w: node %s: %v", errNoAnswer, node.Name, err)
	case !resp.Success:
		return "", fmt.Errorf("node %s: %s", node.Name, agentMessage(resp.Error, "refused"))
	}
	return resp.PublicKey, nil
}

// OverlayNodeInput is what staff set when enabling the overlay on a node.
type OverlayNodeInput struct {
	// ListenPort is the UDP port; 0 uses the default.
	ListenPort int `json:"listen_port"`
	// Endpoint is the IPv4 address the other nodes reach this one at; ""
	// uses the address the panel reaches the node at.
	Endpoint string `json:"endpoint"`
}

// Enable puts a node in the mesh, or changes its port or endpoint. The node
// goes first: it makes its key and proves it can build the interface, and
// nothing is recorded if it cannot. The other nodes then learn of it, each
// on its own; one that does not answer gets the list at its next check.
func (s *OverlayService) Enable(ctx context.Context, nodeID string, in OverlayNodeInput) error {
	var node models.Node
	if err := s.db.WithContext(ctx).Where("CAST(id AS TEXT) = ?", nodeID).First(&node).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNodeNotFound
		}
		return err
	}
	if node.Status == models.NodeStatusOffline {
		return refuseOverlay("node %s is offline", node.Name)
	}
	if in.ListenPort == 0 {
		in.ListenPort = models.DefaultOverlayPort
	}
	if in.ListenPort < 1 || in.ListenPort > 65535 {
		return refuseOverlay("the port must be between 1 and 65535")
	}
	in.Endpoint = strings.TrimSpace(in.Endpoint)
	if in.Endpoint != "" {
		a, err := netip.ParseAddr(in.Endpoint)
		// Not 0.0.0.0, loopback, link-local, multicast or broadcast.
		if err != nil || !a.Is4() || !a.IsGlobalUnicast() {
			return refuseOverlay("the endpoint must be an IPv4 address the other nodes can reach, without a port")
		}
		in.Endpoint = a.String()
	}

	// A port forward or NAT port block there would take the other nodes'
	// WireGuard packets for a VM.
	var held int64
	if err := s.db.WithContext(ctx).Model(&models.PortForward{}).Where("node_id = ? AND external_port = ?", node.ID, in.ListenPort).Count(&held).Error; err != nil {
		return err
	}
	if held == 0 {
		if err := s.db.WithContext(ctx).Model(&models.NATPortBlock{}).Where("node_id = ? AND start_port <= ? AND start_port + port_count - 1 >= ?",
			node.ID, in.ListenPort, in.ListenPort).Count(&held).Error; err != nil {
			return err
		}
	}
	if held > 0 {
		return refuseOverlay("port %d on node %s is forwarded to a VM; choose another overlay port", in.ListenPort, node.Name)
	}

	defer lockMembers("overlay")()
	rng, err := models.ParseOverlayRange(OverlayRange(ctx, s.db))
	if err != nil {
		return refuseOverlay("%v", err)
	}
	// Again at every enable: pools and nodes may have been added since.
	if err := s.checkRange(ctx, rng); err != nil {
		return err
	}
	members, err := s.members(ctx)
	if err != nil {
		return err
	}
	now := s.now()
	self := overlayMember{node: node, row: models.OverlayNode{NodeID: node.ID, CreatedAt: now}}
	used := map[string]bool{}
	isNew := true
	for _, m := range members {
		used[m.row.Address] = true
		if m.row.NodeID == node.ID {
			self.row, isNew = m.row, false
		}
	}
	if isNew {
		addr, ok := models.NextOverlayAddress(rng, used)
		if !ok {
			return refuseOverlay("the overlay range %s has no free address left", rng)
		}
		self.row.Address = addr
	}
	self.row.ListenPort, self.row.Endpoint = in.ListenPort, in.Endpoint
	ep, err := self.endpoint()
	if err != nil {
		return refuseOverlay("%v", err)
	}
	if rng.Contains(ep.Addr()) {
		return refuseOverlay("the endpoint %s is inside the overlay range %s", ep.Addr(), rng)
	}
	for _, m := range members {
		if other, err := m.endpoint(); err == nil && m.row.NodeID != node.ID && other == ep {
			return refuseOverlay("node %s already uses the endpoint %s", m.node.Name, ep)
		}
	}

	req, err := overlayRequest(self, members, rng.String())
	if err != nil {
		return refuseOverlay("%v", err)
	}
	key, err := s.set(ctx, &node, req)
	if err != nil {
		return refuseOverlay("%v", err)
	}
	if !models.ValidWGKey(key) {
		return refuseOverlay("node %s answered without a usable public key", node.Name)
	}
	self.row.PublicKey, self.row.Status, self.row.StatusNote, self.row.ConfiguredAt = key, models.OverlayOK, "", now
	if self.row.Peers == "" {
		self.row.Peers = "[]"
	}
	if err := s.db.WithContext(ctx).Save(&self.row).Error; err != nil {
		if isNew { // not recorded: the node must not keep an interface the panel does not know of
			_, _ = s.set(context.WithoutCancel(ctx), &node, &pb.SetOverlayRequest{})
		}
		return err
	}
	s.syncOthers(ctx, node.ID)
	return nil
}

// Disable takes a node out of the mesh: its interface, firewall rules and
// key are removed there, and the other nodes drop it. With force the node is
// taken out even when it does not answer; it then keeps an interface no other
// node talks to, which the next enable replaces.
func (s *OverlayService) Disable(ctx context.Context, nodeID string, force bool) error {
	defer lockMembers("overlay")()
	var row models.OverlayNode
	if err := s.db.WithContext(ctx).Where("node_id = ?", nodeID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrOverlayNotEnabled
		}
		return err
	}
	if OverlayInUse != nil {
		why, err := OverlayInUse(ctx, s.db, nodeID)
		if err != nil {
			return err
		}
		if why != "" {
			return refuseOverlay("%s", why)
		}
	}
	var node models.Node
	err := s.db.WithContext(ctx).Where("CAST(id AS TEXT) = ?", nodeID).First(&node).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound): // the node is gone; only the others need to know
	case err != nil:
		return err
	default:
		// An agent too old to know the overlay has nothing to remove.
		if _, err := s.set(ctx, &node, &pb.SetOverlayRequest{}); err != nil && !errors.Is(err, errOverlayOldAgent) && !force {
			return refuseOverlay("%v. Try again when the node answers, or force it: the other nodes then drop this node and it keeps an interface nothing talks to", err)
		}
	}
	if err := s.db.WithContext(ctx).Where("node_id = ?", nodeID).Delete(&models.OverlayNode{}).Error; err != nil {
		return err
	}
	members, _ := s.members(ctx)
	ids := []string{nodeID}
	for _, m := range members {
		ids = append(ids, m.row.NodeID)
	}
	s.dropAlerts(ctx, nodeID, ids, "Closed: the overlay was disabled on a node")
	s.syncOthers(ctx, "")
	return nil
}

// syncOthers sends every member but one its current peer list, all at once
// and each bounded, so a node that is slow or away holds up nobody. A node
// that did not take it is marked pending; its next check sends it again.
func (s *OverlayService) syncOthers(ctx context.Context, except string) {
	members, err := s.members(ctx)
	if err != nil {
		return
	}
	rng := OverlayRange(ctx, s.db)
	var wg sync.WaitGroup
	for _, m := range members {
		if m.row.NodeID == except {
			continue
		}
		wg.Add(1)
		go func(m overlayMember) {
			defer wg.Done()
			s.push(ctx, m, members, rng)
		}(m)
	}
	wg.Wait()
}

// push sends one member its settings and records how that went.
func (s *OverlayService) push(ctx context.Context, m overlayMember, members []overlayMember, rng string) {
	req, err := overlayRequest(m, members, rng)
	var key string
	if err == nil {
		key, err = s.set(ctx, &m.node, req)
	}
	updates := map[string]interface{}{"status": models.OverlayOK, "status_note": ""}
	switch {
	case errors.Is(err, errOverlayOldAgent):
		updates["status"], updates["status_note"] = models.OverlayNeedsUpdate, "The node's agent is too old for the overlay. Update the agent."
	case errors.Is(err, errNoAnswer):
		updates["status"], updates["status_note"] = models.OverlayPending, "The node did not answer; it gets its settings and peers at the next check."
	case err != nil:
		updates["status"], updates["status_note"] = models.OverlayProblem, err.Error()
	case models.ValidWGKey(key) && key != m.row.PublicKey:
		// The node lost its key and made a new one; the others learn it at
		// their next check.
		updates["public_key"], updates["configured_at"] = key, s.now()
	}
	s.db.WithContext(context.WithoutCancel(ctx)).Model(&models.OverlayNode{}).Where("node_id = ?", m.row.NodeID).Updates(updates)
}

// inLine reports whether a node's own account of its overlay matches what it
// was asked to build.
func inLine(st *pb.GetOverlayStatusResponse, want *pb.SetOverlayRequest, key string) bool {
	if !st.Enabled || !st.InterfaceUp || st.PublicKey != key || st.ListenPort != want.ListenPort ||
		st.Address != want.Address || st.Range != want.Range || len(st.Peers) != len(want.Peers) {
		return false
	}
	have := map[string]string{}
	for _, p := range st.Peers {
		have[p.PublicKey] = p.Endpoint + " " + p.Address
	}
	for _, p := range want.Peers {
		if have[p.PublicKey] != p.Endpoint+" "+p.Address {
			return false
		}
	}
	return true
}

// EnabledOn reports whether the overlay is enabled on a node. The collector
// asks before it starts a check, so a fleet without it pays one small query.
func (s *OverlayService) EnabledOn(ctx context.Context, nodeID string) bool {
	var n int64
	s.db.WithContext(ctx).Model(&models.OverlayNode{}).Where("node_id = ?", nodeID).Count(&n)
	return n > 0
}

// Poll asks a node how its overlay stands, sends its settings again when
// what it has differs from what it should have, stores what it says of each
// peer, and raises or clears the alerts of its pairs. Every call is bounded.
func (s *OverlayService) Poll(ctx context.Context, node *models.Node) {
	client, actx, err := s.agent(ctx, node)
	if err != nil {
		return // not asked: its last report just grows old
	}
	cctx, cancel := context.WithTimeout(actx, overlayCallTimeout)
	st, err := client.GetOverlayStatus(cctx, &pb.GetOverlayStatusRequest{})
	cancel()
	at := s.now()
	if err != nil && !unimplemented(err) {
		return
	}

	// Under the lock from here: an answer that arrives after staff disabled
	// the overlay on the node must not bring its row back.
	unlock := lockMembers("overlay")
	members, merr := s.members(ctx)
	var self *overlayMember
	for i := range members {
		if members[i].row.NodeID == node.ID {
			self = &members[i]
		}
	}
	if merr != nil || self == nil {
		unlock()
		return
	}
	rng := OverlayRange(ctx, s.db)
	switch want, werr := overlayRequest(*self, members, rng); {
	case err != nil || werr != nil || !inLine(st, want, self.row.PublicKey):
		// Too old, or not what it should be (a lost key, a peer list it
		// missed, an interface that is gone): send it again.
		s.push(ctx, *self, members, rng)
	default:
		byKey := map[string]string{}
		for _, m := range members {
			byKey[m.row.PublicKey] = m.row.NodeID
		}
		reports := []models.OverlayPeerReport{}
		for _, p := range st.Peers {
			r := models.OverlayPeerReport{NodeID: byKey[p.PublicKey], RxBytes: p.RxBytes, TxBytes: p.TxBytes}
			if p.HandshakeAgeSeconds >= 0 && p.LatestHandshake > 0 {
				// By the node's clock, so one that is off does not matter.
				r.LatestHandshake = at.Add(-time.Duration(p.HandshakeAgeSeconds) * time.Second).Unix()
			}
			reports = append(reports, r)
		}
		raw, _ := json.Marshal(reports)
		updates := map[string]interface{}{"peers": string(raw), "reported_at": at, "status": models.OverlayOK, "status_note": ""}
		if st.Problem != "" {
			updates["status"], updates["status_note"] = models.OverlayProblem, st.Problem
		}
		s.db.WithContext(context.WithoutCancel(ctx)).Model(&models.OverlayNode{}).Where("node_id = ?", node.ID).Updates(updates)
	}
	members, merr = s.members(ctx)
	unlock()
	if merr != nil {
		return
	}
	ports := map[string]int{}
	for _, m := range members {
		ports[m.row.NodeID] = m.row.ListenPort
	}
	for _, p := range overlayPairs(members, s.now()) {
		if p.A == node.ID || p.B == node.ID {
			s.alertPair(ctx, p, ports)
		}
	}
}

// Check asks every enabled node now, each on its own, and returns the mesh
// as it then stands.
func (s *OverlayService) Check(ctx context.Context) (*OverlayView, error) {
	members, err := s.members(ctx)
	if err != nil {
		return nil, err
	}
	var wg sync.WaitGroup
	for i := range members {
		wg.Add(1)
		go func(n *models.Node) {
			defer wg.Done()
			s.Poll(ctx, n)
		}(&members[i].node)
	}
	wg.Wait()
	return s.View(ctx)
}

// OverlayNodeView is an enabled node as staff see it.
type OverlayNodeView struct {
	models.OverlayNode
	NodeName string `json:"node_name"`
	// PeerEndpoint is the address and port the other nodes reach it at.
	PeerEndpoint string `json:"endpoint"`
}

// OverlayPairView is the link between two enabled nodes.
type OverlayPairView struct {
	A     string `json:"a"`
	B     string `json:"b"`
	AName string `json:"a_name"`
	BName string `json:"b_name"`
	// State is up, starting, down or unknown.
	State         string     `json:"state"`
	LastHandshake *time.Time `json:"last_handshake"`
	// Bytes A received from and sent to B, as the two last reported.
	RxBytes int64 `json:"rx_bytes"`
	TxBytes int64 `json:"tx_bytes"`
}

// OverlayView is the whole mesh.
type OverlayView struct {
	Range        string            `json:"range"`
	DefaultRange string            `json:"default_range"`
	DefaultPort  int               `json:"default_port"`
	Interface    string            `json:"interface"`
	Nodes        []OverlayNodeView `json:"nodes"`
	Pairs        []OverlayPairView `json:"pairs"`
}

// View returns the range, the enabled nodes and the state of every pair.
func (s *OverlayService) View(ctx context.Context) (*OverlayView, error) {
	members, err := s.members(ctx)
	if err != nil {
		return nil, err
	}
	v := &OverlayView{Range: OverlayRange(ctx, s.db), DefaultRange: models.DefaultOverlayRange, DefaultPort: models.DefaultOverlayPort,
		Interface: models.OverlayInterface, Nodes: []OverlayNodeView{}, Pairs: overlayPairs(members, s.now())}
	for _, m := range members {
		nv := OverlayNodeView{OverlayNode: m.row, NodeName: m.node.Name}
		if ep, err := m.endpoint(); err == nil {
			nv.PeerEndpoint = ep.String()
		}
		v.Nodes = append(v.Nodes, nv)
	}
	return v, nil
}

// overlayPairs judges every pair of members from what each last said of the
// other. A report older than overlayReportFresh says nothing; a pair nobody
// reported on lately is unknown rather than down.
func overlayPairs(members []overlayMember, now time.Time) []OverlayPairView {
	about := map[string]map[string]models.OverlayPeerReport{} // reporter -> peer -> report
	for _, m := range members {
		if m.row.ReportedAt == nil || now.Sub(*m.row.ReportedAt) > overlayReportFresh {
			continue
		}
		var reports []models.OverlayPeerReport
		if json.Unmarshal([]byte(m.row.Peers), &reports) != nil {
			continue
		}
		about[m.row.NodeID] = map[string]models.OverlayPeerReport{}
		for _, r := range reports {
			about[m.row.NodeID][r.NodeID] = r
		}
	}
	pairs := []OverlayPairView{}
	for i := 0; i < len(members); i++ {
		for j := i + 1; j < len(members); j++ {
			a, b := members[i], members[j]
			if a.row.NodeID > b.row.NodeID {
				a, b = b, a
			}
			p := OverlayPairView{A: a.row.NodeID, B: b.row.NodeID, AName: a.node.Name, BName: b.node.Name, State: OverlayPairUnknown}
			ab, okA := about[a.row.NodeID][b.row.NodeID]
			ba, okB := about[b.row.NodeID][a.row.NodeID]
			p.RxBytes, p.TxBytes = ab.RxBytes, ab.TxBytes
			if !okA && okB { // B's count of the same traffic, seen from A
				p.RxBytes, p.TxBytes = ba.TxBytes, ba.RxBytes
			}
			if hs := max(ab.LatestHandshake, ba.LatestHandshake); hs > 0 {
				t := time.Unix(hs, 0).UTC()
				p.LastHandshake = &t
			}
			since := a.row.ConfiguredAt
			if b.row.ConfiguredAt.After(since) {
				since = b.row.ConfiguredAt
			}
			switch {
			case (okA || okB) && p.LastHandshake != nil && now.Sub(*p.LastHandshake) <= overlayStaleAfter:
				p.State = OverlayPairUp
			case now.Sub(since) < overlayStaleAfter:
				p.State = OverlayPairStarting
			case okA || okB:
				p.State = OverlayPairDown
			}
			pairs = append(pairs, p)
		}
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].AName+pairs[i].BName < pairs[j].AName+pairs[j].BName })
	return pairs
}

func overlayPairKey(a, b string) string {
	if a > b {
		a, b = b, a
	}
	return "overlay_link:" + a + ":" + b
}

// alertPair raises the alert of a pair that is down and clears it when the
// pair is up. A pair that is starting or unknown changes nothing.
func (s *OverlayService) alertPair(ctx context.Context, p OverlayPairView, ports map[string]int) {
	key := overlayPairKey(p.A, p.B)
	switch p.State {
	case OverlayPairUp:
		s.alerts.Clear(ctx, key)
	case OverlayPairDown:
		last := "They have never completed a handshake."
		if p.LastHandshake != nil {
			last = "Their last handshake was at " + p.LastHandshake.Format(time.RFC3339) + "."
		}
		s.alerts.Raise(ctx, AlertInput{
			Key: key, Kind: models.AlertKindOverlay, Severity: models.AlertSeverityWarning,
			Title: fmt.Sprintf("Nodes %s and %s have lost their private network link", p.AName, p.BName),
			Detail: fmt.Sprintf("%s Private networks that span the two nodes pass no traffic between them until it is back. "+
				"Check that each node's overlay endpoint is reachable from the other on its UDP port (%s listens on %d, %s on %d) through any outside firewall, and that both nodes are up.",
				last, p.AName, ports[p.A], p.BName, ports[p.B]),
			ResourceType: "node", ResourceID: p.A, ResourceName: p.AName + " and " + p.BName,
		})
	}
}

// dropAlerts closes the pair alerts of a node that left the mesh.
func (s *OverlayService) dropAlerts(ctx context.Context, nodeID string, others []string, why string) {
	for _, o := range others {
		if o != nodeID {
			s.alerts.Drop(ctx, overlayPairKey(nodeID, o), why)
		}
	}
}
