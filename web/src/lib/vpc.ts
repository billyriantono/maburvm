import type { IPPool, VPC, VPCNode } from "@/types"

// A private network (VPC) is created on one node and may have VMs on other
// nodes it reaches through the private network overlay.

// vpcReachesRegion says whether a VM ordered in a region can join the VPC:
// its own region, or one with a node it reaches.
export function vpcReachesRegion(vpc: Pick<VPC, "region_id" | "placeable_region_ids">, regionId: string): boolean {
  return !!regionId && (vpc.region_id === regionId || (vpc.placeable_region_ids ?? []).includes(regionId))
}

// vpcNodeLabel words one place a VPC is: the node for staff, the location
// for a customer, with how many of its VMs are there.
export function vpcNodeLabel(n: VPCNode): string {
  const where = n.name ? (n.region ? `${n.name} (${n.region})` : n.name) : n.region || "Unnamed location"
  return `${where}: ${n.vms} ${n.vms === 1 ? "VM" : "VMs"}`
}

// vpcSpans says whether the VPC has VMs in more than one place now.
export function vpcSpans(vpc: Pick<VPC, "nodes">): boolean {
  return (vpc.nodes ?? []).filter((n) => n.vms > 0).length > 1
}

// vpcOfPool finds the VPC an address pool belongs to (they share a bridge).
export function vpcOfPool<T extends Pick<VPC, "bridge">>(pool: Pick<IPPool, "bridge">, vpcs: T[]): T | undefined {
  return pool.bridge ? vpcs.find((v) => v.bridge === pool.bridge) : undefined
}

// vpcPlaceableOn says whether a new VM of the VPC may be put on a node.
export function vpcPlaceableOn(vpc: Pick<VPC, "placeable_nodes">, nodeId: string): boolean {
  return !!nodeId && (vpc.placeable_nodes ?? []).some((n) => n.node_id === nodeId)
}
