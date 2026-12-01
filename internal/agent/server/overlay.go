package server

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/maburvm/panel/internal/agent/overlay"
	pb "github.com/maburvm/panel/internal/shared/grpc/pb/api/proto"
)

func init() {
	overlay.Dir = filepath.Join(agentDataDir(), "overlay")
	// The path between two sites may carry less than 1500 bytes; this lowers
	// the interface's MTU from WireGuard's 1420 to match.
	if v, err := strconv.Atoi(os.Getenv("MABURVM_OVERLAY_MTU")); err == nil && v >= 1280 && v <= 9000 {
		overlay.MTU = v
	}
	// The same on every node; changed only where something else on a node
	// already receives VXLAN on the usual port.
	if v, err := strconv.Atoi(os.Getenv("MABURVM_VXLAN_PORT")); err == nil && v >= 1 && v <= 65535 {
		overlay.VXLANPort = v
	}
}

// SetOverlay builds, updates or removes this node's end of the private
// network overlay. Only the panel calls it, when staff enable or disable the
// overlay on a node or the list of nodes changes.
func (s *NodeAgentService) SetOverlay(ctx context.Context, req *pb.SetOverlayRequest) (*pb.SetOverlayResponse, error) {
	if err := requireAuth(ctx); err != nil {
		return nil, err
	}
	fail := func(code pb.ErrorCode, err error) (*pb.SetOverlayResponse, error) {
		return &pb.SetOverlayResponse{Error: migErr(code, err)}, nil
	}
	if !req.Enabled {
		if err := overlay.Remove(ctx); err != nil {
			return fail(pb.ErrorCode_ERROR_CODE_CONFLICT, err)
		}
		log.Printf("[Overlay] removed from this node: interface %s, its firewall rules and its key", overlay.Interface)
		return &pb.SetOverlayResponse{Success: true}, nil
	}
	c := overlay.Config{ListenPort: int(req.ListenPort), Address: req.Address, Range: req.Range, Keepalive: int(req.KeepaliveSeconds)}
	for _, p := range req.Peers {
		c.Peers = append(c.Peers, overlay.Peer{NodeID: p.GetNodeId(), PublicKey: p.GetPublicKey(), Endpoint: p.GetEndpoint(), Address: p.GetAddress()})
	}
	public, err := overlay.Apply(ctx, c)
	if err != nil {
		return fail(pb.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, err)
	}
	log.Printf("[Overlay] %s is %s in %s on UDP %d with %d peers", overlay.Interface, c.Address, c.Range, c.ListenPort, len(c.Peers))
	return &pb.SetOverlayResponse{Success: true, PublicKey: public}, nil
}

// GetOverlayStatus reports the overlay as configured here and each peer's
// last handshake. Read-only.
func (s *NodeAgentService) GetOverlayStatus(ctx context.Context, _ *pb.GetOverlayStatusRequest) (*pb.GetOverlayStatusResponse, error) {
	if err := requireAuth(ctx); err != nil {
		return nil, err
	}
	st := overlay.GetStatus(ctx)
	resp := &pb.GetOverlayStatusResponse{
		Success: true, Enabled: st.Enabled, PublicKey: st.PublicKey, ListenPort: int32(st.ListenPort),
		Address: st.Address, Range: st.Range, InterfaceUp: st.Up, Problem: st.Problem,
	}
	for _, p := range st.Peers {
		resp.Peers = append(resp.Peers, &pb.OverlayPeer{
			NodeId: p.NodeID, PublicKey: p.PublicKey, Endpoint: p.Endpoint, Address: p.Address,
			LatestHandshake: p.LatestHandshake, HandshakeAgeSeconds: p.HandshakeAge, RxBytes: p.RxBytes, TxBytes: p.TxBytes,
		})
	}
	return resp, nil
}

// restoreOverlay puts the overlay back from the node's own saved settings.
// At start-up it runs before the agent serves and without the panel, so the
// mesh is back after a reboot even while the panel is away. count says
// whether what it had to put back is reported as a repair (the drift check);
// after a start everything being gone is expected.
func restoreOverlay(ctx context.Context, count bool) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	repaired, enabled, err := overlay.Restore(ctx)
	if !enabled {
		return
	}
	if err != nil {
		log.Printf("[Overlay] WARNING: not in place: %v", err)
	}
	if len(repaired) == 0 {
		return
	}
	text := "private network overlay: put back " + strings.Join(repaired, ", ")
	if !count {
		log.Printf("[Overlay] in place at start: %s", text)
		return
	}
	networkRepairs.Add(1)
	networkRepairLast.Store(time.Now().UTC().Format(time.RFC3339) + " " + text)
	log.Printf("[NetworkReconcile] %s", text)
}
