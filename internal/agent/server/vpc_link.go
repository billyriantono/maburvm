package server

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/maburvm/panel/internal/agent/network"
	"github.com/maburvm/panel/internal/agent/overlay"
)

// A VPC with VMs on more than one node has, on each of them, a VXLAN link
// inside the private network overlay (overlay/vpclink.go). The panel sends
// what the link should be with the VPC itself; it is saved with the VPC, so
// a reboot and the drift check put it back without the panel.

// applyVPCLink brings a VPC's link to the other nodes in line with v: built
// or updated when v names other nodes, removed when it does not. It returns
// the network id of the link in place, 0 when there is none. A VPC that
// never spanned (no gateway MAC, no network id) is not touched at all.
func applyVPCLink(ctx context.Context, vpcID string, v savedVPC) (int, error) {
	netns, bridge, port, dev, ok := network.VPCLinkNames(vpcID)
	if !ok {
		return 0, fmt.Errorf("VPC id %q gives no usable interface names", vpcID)
	}
	l := overlay.VPCLink{Device: dev, Bridge: bridge, GatewayPort: port, Netns: netns, VNI: v.VNI,
		Gateway: v.Gateway, GatewayMAC: v.GatewayMAC, Peers: v.Peers, RemoteMACs: v.RemoteMACs}
	if v.GatewayMAC != "" {
		// The same gateway MAC on every node, before any frame crosses.
		changed, err := overlay.SetVPCGatewayMAC(ctx, l)
		if err != nil {
			return 0, fmt.Errorf("gateway MAC: %w", err)
		}
		if changed {
			log.Printf("[VPCLink] VPC %s: gateway %s now answers with %s", vpcID, v.Gateway, v.GatewayMAC)
			// Guests on this node hold the old MAC for their gateway.
			if err := sendGratuitousARP(bridge, v.Gateway, v.GatewayMAC); err != nil {
				log.Printf("[VPCLink] WARNING: VPC %s: guests were not told the gateway's MAC (they ask again by themselves): %v", vpcID, err)
			}
		}
	}
	if v.VNI == 0 || len(v.Peers) == 0 {
		return 0, overlay.RemoveVPCLink(ctx, dev)
	}
	built, err := overlay.EnsureVPCLink(ctx, l)
	if err != nil {
		return 0, err
	}
	if built {
		log.Printf("[VPCLink] VPC %s: %s (network id %d) links bridge %s to %d other nodes", vpcID, dev, v.VNI, bridge, len(v.Peers))
	}
	return v.VNI, nil
}

// restoreVPCLinks is the drift check for the links: each saved one is put
// back as it was saved. VPCs on this node only are skipped.
func restoreVPCLinks(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for id, v := range loadVPCs(vpcStatePath()).VPCs {
		if v.VNI == 0 || len(v.Peers) == 0 {
			continue
		}
		if _, err := applyVPCLink(ctx, id, v); err != nil {
			log.Printf("[NetworkReconcile] WARNING: VPC %s: its link to the other nodes is not in place: %v", id, err)
		}
	}
}
