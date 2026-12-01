package models

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/netip"
	"strings"
	"time"
)

// The private network overlay is an encrypted WireGuard mesh between the
// nodes staff enable it on. Nothing uses it until a private network has VMs
// on more than one node.

const (
	// DefaultOverlayRange is where nodes get their overlay addresses unless
	// staff set another range.
	DefaultOverlayRange = "100.96.0.0/24"
	DefaultOverlayPort  = 51820
	// OverlayKeepalive is the seconds between keepalives to each peer, which
	// keeps a path through NAT open and the last handshake recent.
	OverlayKeepalive = 25
	// OverlayInterface is the WireGuard interface on each node. "mv" because
	// nodes carry unrelated interfaces of other tools.
	OverlayInterface = "mvw0"
)

// Overlay node states.
const (
	OverlayOK = "ok"
	// OverlayPending: the node has not taken its current settings or peer
	// list yet; the next check sends them again.
	OverlayPending = "pending"
	// OverlayNeedsUpdate: the node's agent is too old to build the overlay.
	OverlayNeedsUpdate = "needs_update"
	// OverlayProblem: the node answered that something is wrong there.
	OverlayProblem = "problem"
)

// overlaySpace is where an overlay range must lie. Customer private networks
// are RFC 1918 only and their host links are link-local, so neither can ever
// overlap an address in this space.
var overlaySpace = netip.MustParsePrefix("100.64.0.0/10")

// ParseOverlayRange checks an overlay address range, as both the panel and
// the agent see it.
func ParseOverlayRange(s string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(strings.TrimSpace(s))
	if err != nil || !p.Addr().Is4() {
		return netip.Prefix{}, fmt.Errorf("the overlay range must be an IPv4 range such as %s", DefaultOverlayRange)
	}
	p = p.Masked()
	if p.Bits() < overlaySpace.Bits() || !overlaySpace.Contains(p.Addr()) {
		return netip.Prefix{}, fmt.Errorf("the overlay range must lie inside %s, which customer private networks can never use", overlaySpace)
	}
	if p.Bits() < 16 || p.Bits() > 28 {
		return netip.Prefix{}, fmt.Errorf("the overlay range must be between a /16 and a /28")
	}
	return p, nil
}

// NextOverlayAddress returns the lowest host address of a range that is not
// in used; ok is false when the range is full. The network and broadcast
// addresses are never handed out.
func NextOverlayAddress(p netip.Prefix, used map[string]bool) (addr string, ok bool) {
	for a := p.Addr().Next(); p.Contains(a) && p.Contains(a.Next()); a = a.Next() {
		if !used[a.String()] {
			return a.String(), true
		}
	}
	return "", false
}

// ValidWGKey reports a WireGuard key as wg prints it: base64 of 32 bytes, on
// one line (the decoder alone would let line breaks through).
func ValidWGKey(s string) bool {
	raw, err := base64.StdEncoding.DecodeString(s)
	return err == nil && len(raw) == 32 && len(s) == 44
}

// OverlayNode is a node the overlay is enabled on. Its private key exists
// only on the node.
type OverlayNode struct {
	NodeID     string `json:"node_id" gorm:"column:node_id;primaryKey"`
	ListenPort int    `json:"listen_port" gorm:"column:listen_port"`
	// Endpoint is the address the other nodes reach this one at when it is
	// not the node's own address; "" uses that.
	Endpoint  string `json:"endpoint_override" gorm:"column:endpoint"`
	Address   string `json:"address" gorm:"column:address"`
	PublicKey string `json:"public_key" gorm:"column:public_key"`
	Status    string `json:"status" gorm:"column:status"`
	// StatusNote says what is wrong, in words for staff.
	StatusNote string `json:"status_note" gorm:"column:status_note"`
	// Peers is what the node last said of each peer, as JSON (OverlayPeerReport).
	Peers      string     `json:"-" gorm:"column:peers"`
	ReportedAt *time.Time `json:"reported_at" gorm:"column:reported_at"`
	// ConfiguredAt is when the node was enabled or its settings last changed.
	ConfiguredAt time.Time `json:"configured_at" gorm:"column:configured_at"`
	CreatedAt    time.Time `json:"created_at" gorm:"column:created_at"`
}

func (OverlayNode) TableName() string { return "overlay_nodes" }

// OverlayPeerReport is what a node said of one peer.
type OverlayPeerReport struct {
	NodeID string `json:"node_id"`
	// LatestHandshake is unix seconds; 0 is never.
	LatestHandshake int64 `json:"latest_handshake"`
	RxBytes         int64 `json:"rx_bytes"`
	TxBytes         int64 `json:"tx_bytes"`
}

// A private network (VPC) with VMs on more than one node is joined by a VXLAN
// segment of its own, carried inside the overlay.

const (
	// OverlayVXLANPort is the UDP port VXLAN uses between nodes. It is only
	// ever reached through the overlay interface.
	OverlayVXLANPort = 4789
	// VPCFirstVNI is the first VXLAN network id handed to a VPC.
	VPCFirstVNI = 4096
	// VPCMaxVNI is the largest id VXLAN has.
	VPCMaxVNI = 1<<24 - 1

	// UnderlayMTU is the packet size the path between two sites carries.
	UnderlayMTU = 1500
	// WireGuard adds an outer IP header, a UDP header and 32 bytes of its own.
	WireGuardOverheadV4 = 20 + 8 + 32
	WireGuardOverheadV6 = 40 + 8 + 32
	// VXLANOverhead is what VXLAN adds to a guest's packet: the outer IPv4 and
	// UDP headers, the VXLAN header and the guest's own Ethernet header.
	VXLANOverhead = 20 + 8 + 8 + 14
	// OverlayMTU is the overlay interface's MTU unless a node lowers it:
	// WireGuard's own 1420, which leaves room for the larger outer header.
	OverlayMTU = UnderlayMTU - WireGuardOverheadV6
	// VPCSpanMTU is the MTU the guests of a VPC that spans nodes are told, so
	// a full packet of theirs fits in one packet between the nodes.
	VPCSpanMTU = OverlayMTU - VXLANOverhead
)

// VPCMTUFor is the largest guest MTU that crosses an overlay interface of the
// given MTU in one packet.
func VPCMTUFor(overlayMTU int) int { return overlayMTU - VXLANOverhead }

// VPCGatewayMAC is the MAC a VPC's gateway answers with on every node once
// the VPC spans nodes: locally administered, and worked out from the VPC id
// so each node arrives at the same one.
func VPCGatewayMAC(vpcID string) string {
	sum := sha256.Sum256([]byte("maburvm-vpc-gateway/" + vpcID))
	return fmt.Sprintf("02:4d:%02x:%02x:%02x:%02x", sum[0], sum[1], sum[2], sum[3])
}

// VPCNode is a node, other than the one a VPC was created on, that the VPC
// is also built on because VMs of it live there.
type VPCNode struct {
	NetworkID string    `json:"network_id" gorm:"column:network_id;primaryKey"`
	NodeID    string    `json:"node_id" gorm:"column:node_id;primaryKey"`
	CreatedAt time.Time `json:"created_at" gorm:"column:created_at"`
}

func (VPCNode) TableName() string { return "vpc_nodes" }

// VPCNodeView is one node of a VPC as its page shows it. A customer is not
// shown the node's name.
type VPCNodeView struct {
	NodeID string `json:"node_id"`
	Name   string `json:"name,omitempty"`
	// Region is the node's location, "" when it has none.
	Region string `json:"region,omitempty"`
	// Home is the node the VPC was created on.
	Home bool `json:"home"`
	// VMs is how many of the VPC's VMs are on the node.
	VMs int `json:"vms"`
}
