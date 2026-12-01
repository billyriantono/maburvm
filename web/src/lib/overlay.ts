import type { Overlay, OverlayNode, OverlayPair } from "@/types"

const ok = "text-emerald-700 dark:text-emerald-400"
const warn = "text-amber-700 dark:text-amber-400"
const bad = "text-red-700 dark:text-red-400"
const idle = "text-muted-foreground"

// overlayNodeState words a node's place in the mesh.
export function overlayNodeState(n: Pick<OverlayNode, "status">) {
  switch (n.status) {
    case "ok": return { word: "In the mesh", cls: ok }
    case "pending": return { word: "Waiting for the node", cls: warn }
    case "needs_update": return { word: "Needs an agent update", cls: warn }
    default: return { word: "Needs attention", cls: bad }
  }
}

// overlayPairState words the link between two nodes. Starting and unknown are
// not failures: the first has had no time to shake hands, the second has no
// recent report to judge by.
export function overlayPairState(p: Pick<OverlayPair, "state">) {
  switch (p.state) {
    case "up": return { word: "Up", cls: ok }
    case "starting": return { word: "Starting", cls: idle }
    case "down": return { word: "Down", cls: bad }
    default: return { word: "No recent report", cls: idle }
  }
}

// overlayLinksOf lists a node's links, each from that node's side.
export function overlayLinksOf(o: Pick<Overlay, "pairs">, nodeId: string) {
  return o.pairs
    .filter((p) => p.a === nodeId || p.b === nodeId)
    .map((p) => ({ pair: p, peerId: p.a === nodeId ? p.b : p.a, peerName: p.a === nodeId ? p.b_name : p.a_name }))
}

// overlayRangeProblem says why a range cannot be saved, "" when it can. The
// server checks again, and against IP pools and node addresses.
export function overlayRangeProblem(range: string): string {
  const m = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})\/(\d{1,2})$/.exec(range.trim())
  if (!m) return "Enter an IPv4 range such as 100.96.0.0/24."
  const [a, b, c, d, bits] = m.slice(1).map(Number)
  if ([a, b, c, d].some((x) => x > 255)) return "Enter an IPv4 range such as 100.96.0.0/24."
  if (a !== 100 || b < 64 || b > 127) return "The range must lie inside 100.64.0.0/10, which customer private networks can never use."
  if (bits < 16 || bits > 28) return "The range must be between a /16 and a /28."
  return ""
}
