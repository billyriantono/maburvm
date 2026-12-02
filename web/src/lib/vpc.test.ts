import { describe, expect, it } from "vitest"
import { vpcNodeLabel, vpcOfPool, vpcPlaceableOn, vpcReachesRegion, vpcSpans } from "./vpc"

describe("private networks across nodes", () => {
  const vpc = {
    bridge: "mvb1234abcd",
    region_id: "east",
    placeable_region_ids: ["east", "west"],
    nodes: [
      { node_id: "a", name: "alpha", region: "East", home: true, vms: 1 },
      { node_id: "b", name: "beta", region: "West", home: false, vms: 2 },
    ],
    placeable_nodes: [
      { node_id: "a", name: "alpha", home: true, vms: 1 },
      { node_id: "b", name: "beta", home: false, vms: 2 },
    ],
  }

  it("offers a VPC in its own region and in the ones it reaches", () => {
    expect(vpcReachesRegion(vpc, "east")).toBe(true)
    expect(vpcReachesRegion(vpc, "west")).toBe(true)
    expect(vpcReachesRegion(vpc, "north")).toBe(false)
    expect(vpcReachesRegion(vpc, "")).toBe(false)
    // A VPC the API says nothing more about stays in its own region.
    expect(vpcReachesRegion({ region_id: "east" }, "west")).toBe(false)
  })

  it("words where a VPC is, with node names only when the API gave them", () => {
    expect(vpcNodeLabel(vpc.nodes[0])).toBe("alpha (East): 1 VM")
    expect(vpcNodeLabel({ region: "West", home: false, vms: 2 })).toBe("West: 2 VMs")
    expect(vpcNodeLabel({ home: true, vms: 0 })).toBe("Unnamed location: 0 VMs")
  })

  it("knows when a VPC has VMs in more than one place", () => {
    expect(vpcSpans(vpc)).toBe(true)
    expect(vpcSpans({ nodes: [vpc.nodes[0], { ...vpc.nodes[1], vms: 0 }] })).toBe(false)
    expect(vpcSpans({})).toBe(false)
  })

  it("matches a pool to its VPC and offers it on the nodes the VPC reaches", () => {
    expect(vpcOfPool({ bridge: "mvb1234abcd" }, [vpc])).toBe(vpc)
    expect(vpcOfPool({ bridge: "br0" }, [vpc])).toBeUndefined()
    expect(vpcOfPool({ bridge: "" }, [{ bridge: "" }])).toBeUndefined()
    expect(vpcPlaceableOn(vpc, "b")).toBe(true)
    expect(vpcPlaceableOn(vpc, "c")).toBe(false)
    expect(vpcPlaceableOn(vpc, "")).toBe(false)
  })
})
