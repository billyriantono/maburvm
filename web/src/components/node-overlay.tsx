"use client"

import { useState } from "react"
import { Loader2 } from "lucide-react"
import { toast } from "sonner"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { useConfirm } from "@/components/confirm-provider"
import { useCan } from "@/lib/hooks/use-auth"
import { formatBytes } from "@/lib/hooks/use-bandwidth"
import { useChangeOverlay, useOverlay } from "@/lib/hooks/use-nodes"
import { overlayLinksOf, overlayNodeState, overlayPairState, overlayRangeProblem } from "@/lib/overlay"

// NodeOverlay puts a node in, or takes it out of, the private network
// overlay: an encrypted WireGuard mesh between the nodes staff enable it on.
// It is opt-in per node; a node that is not enabled is not touched.
export function NodeOverlay({ nodeId, nodeName }: { nodeId: string; nodeName: string }) {
  const can = useCan()
  const confirm = useConfirm()
  const { data, isLoading, error, refetch } = useOverlay()
  const change = useChangeOverlay()
  const [port, setPort] = useState<string | null>(null)
  const [endpoint, setEndpoint] = useState<string | null>(null)
  const [range, setRange] = useState<string | null>(null)
  const [editing, setEditing] = useState(false)
  // Offered after a disable the node did not answer.
  const [canForce, setCanForce] = useState(false)

  const me = data?.nodes.find((n) => n.node_id === nodeId)
  const portValue = port ?? String(me?.listen_port ?? data?.default_port ?? 51820)
  const endpointValue = endpoint ?? me?.endpoint_override ?? ""
  const portNumber = Number(portValue)
  const portProblem = !Number.isInteger(portNumber) || portNumber < 1 || portNumber > 65535 ? "The port must be between 1 and 65535." : ""
  const endpointProblem = endpointValue.trim() && !/^\d{1,3}(\.\d{1,3}){3}$/.test(endpointValue.trim()) ? "Enter an IPv4 address without a port, or leave it empty." : ""
  const rangeValue = range ?? data?.range ?? ""
  const rangeProblem = range === null ? "" : overlayRangeProblem(rangeValue)
  const busy = change.isPending
  const doing = (op: string) => busy && change.variables?.op === op

  const enable = () => change.mutate({ op: "enable", nodeId, listen_port: portNumber, endpoint: endpointValue.trim() }, {
    onSuccess: (o) => {
      setPort(null); setEndpoint(null); setEditing(false)
      const waiting = o.nodes.filter((n) => n.node_id !== nodeId && n.status !== "ok")
      if (waiting.length) toast.warning(`${nodeName} is in the mesh, but ${waiting.map((n) => n.node_name).join(", ")} did not take the new list yet`, { description: waiting[0].status_note })
      else toast.success(me ? `Overlay settings of ${nodeName} saved` : `${nodeName} is in the private network overlay`)
    },
    onError: (err) => toast.error(`The overlay was not ${me ? "changed" : "enabled"} on ${nodeName}`, { description: err.message }),
  })

  const disable = async (force: boolean) => {
    const ok = await confirm({
      title: force ? `Take ${nodeName} out of the overlay without it?` : `Disable the overlay on ${nodeName}?`,
      description: force
        ? "The other nodes drop this node's key now. The node keeps its interface and key until it is back and the overlay is enabled or disabled on it again; nothing talks to that interface meanwhile."
        : "The node removes its WireGuard interface, its firewall rules and its key, and the other nodes drop it. Private networks can no longer reach this node from other nodes.",
      confirmLabel: force ? "Take it out" : "Disable on node",
      destructive: true,
      action: () => change.mutateAsync({ op: "disable", nodeId, force }).catch((err) => { if (!force) setCanForce(true); throw err }),
    })
    if (ok) { setCanForce(false); toast.success(`${nodeName} is out of the private network overlay`) }
  }

  const check = () => change.mutate({ op: "check" }, {
    onSuccess: (o) => {
      const down = overlayLinksOf(o, nodeId).filter((l) => l.pair.state === "down")
      if (down.length) toast.error(`No handshake with ${down.map((l) => l.peerName).join(", ")}`)
      else toast.success("Checked")
    },
    onError: (err) => toast.error(err.message),
  })

  const saveRange = () => change.mutate({ op: "range", range: rangeValue.trim() }, {
    onSuccess: () => { setRange(null); toast.success("Overlay range saved") },
    onError: (err) => toast.error("The range was not saved", { description: err.message }),
  })

  const settings = (
    <div className="flex flex-wrap items-start gap-3">
      <div>
        <label htmlFor="overlay-port" className="mb-1 block text-xs font-medium text-muted-foreground">UDP port</label>
        <Input id="overlay-port" inputMode="numeric" className="w-28 tabular-nums" value={portValue} onChange={(e) => setPort(e.target.value)}
          aria-invalid={!!portProblem} aria-describedby="overlay-settings-help" />
      </div>
      <div>
        <label htmlFor="overlay-endpoint" className="mb-1 block text-xs font-medium text-muted-foreground">Endpoint address (optional)</label>
        <Input id="overlay-endpoint" className="w-48 font-mono" placeholder="The node's own address" value={endpointValue}
          onChange={(e) => setEndpoint(e.target.value)} aria-invalid={!!endpointProblem} aria-describedby="overlay-settings-help" />
      </div>
      <div className="flex gap-2 self-end">
        <Button type="button" size="sm" disabled={busy || !!portProblem || !!endpointProblem} onClick={enable}>
          {doing("enable") && <Loader2 className="mr-2 h-4 w-4 animate-spin" aria-hidden="true" />}
          {me ? "Save" : "Enable on this node"}
        </Button>
        {me && <Button type="button" size="sm" variant="outline" disabled={busy} onClick={() => { setEditing(false); setPort(null); setEndpoint(null) }}>Cancel</Button>}
      </div>
      <p id="overlay-settings-help" className={`w-full text-xs ${portProblem || endpointProblem ? "text-destructive" : "text-muted-foreground"}`}>
        {portProblem || endpointProblem ||
          "The other nodes reach this node on that UDP port, at the endpoint address or, when empty, the address the panel uses. A firewall outside the node must let the port through from the other nodes."}
      </p>
    </div>
  )

  return (
    <div className="mb-6 rounded-lg border bg-card p-6 text-card-foreground shadow-sm">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h2 className="text-lg font-semibold text-foreground">Private network overlay</h2>
        {me && can("node:update") && (
          <Button variant="outline" size="sm" onClick={check} disabled={busy}>
            {doing("check") && <Loader2 className="mr-2 h-4 w-4 animate-spin" aria-hidden="true" />}
            {doing("check") ? "Checking…" : "Check now"}
          </Button>
        )}
      </div>
      <p className="mb-4 mt-1 text-sm text-muted-foreground">
        An encrypted WireGuard link from this node to every other node it is enabled on, for private networks that have VMs on
        more than one node. Enabling it creates one interface on this node with its own key, a route to each other node&apos;s
        overlay address and the firewall rules for it; no other interface, address or route is changed, and other nodes are only
        told of this one.
      </p>
      {isLoading ? (
        <p className="text-sm text-muted-foreground">Loading…</p>
      ) : error || !data ? (
        <div>
          <p role="alert" className="text-sm text-destructive">{(error as Error)?.message ?? "Could not load the overlay."}</p>
          <Button size="sm" variant="outline" className="mt-2" onClick={() => refetch()}>Try again</Button>
        </div>
      ) : !me ? (
        <div className="space-y-4">
          <p className="text-sm">
            Not enabled on this node.{" "}
            <span className="text-muted-foreground">
              {data.nodes.length ? `Enabled on ${data.nodes.map((n) => n.node_name).join(", ")}.` : "Enabled on no node yet."}
            </span>
          </p>
          {can("node:update") ? settings : <p className="text-sm text-muted-foreground">Staff who can edit nodes can enable it.</p>}
          <div className="border-t pt-4">
            <p className="text-sm">
              Overlay addresses come from <span className="font-mono">{data.range}</span>.
              {data.nodes.length > 0 && <span className="text-muted-foreground"> The range can change only while the overlay is enabled on no node.</span>}
            </p>
            {data.nodes.length === 0 && can("node:update") && (
              <div className="mt-2 flex flex-wrap items-start gap-2">
                <div>
                  <label htmlFor="overlay-range" className="sr-only">Overlay address range</label>
                  <Input id="overlay-range" className="w-48 font-mono" value={rangeValue} onChange={(e) => setRange(e.target.value)}
                    aria-invalid={!!rangeProblem} aria-describedby="overlay-range-help" />
                </div>
                <Button type="button" size="sm" variant="outline" disabled={busy || range === null || !!rangeProblem || rangeValue.trim() === data.range} onClick={saveRange}>
                  {doing("range") && <Loader2 className="mr-2 h-4 w-4 animate-spin" aria-hidden="true" />}Save range
                </Button>
                <p id="overlay-range-help" className={`w-full text-xs ${rangeProblem ? "text-destructive" : "text-muted-foreground"}`}>
                  {rangeProblem || "One address per node, shared by all nodes. It must not be used anywhere on your network: each node checks its own addresses and routes when it is enabled."}
                </p>
              </div>
            )}
          </div>
        </div>
      ) : (
        <div className="space-y-4">
          <p className="text-sm">
            <span className={`font-medium ${overlayNodeState(me).cls}`}>{overlayNodeState(me).word}</span>
            {me.reported_at && <span className="text-muted-foreground"> · last report {new Date(me.reported_at).toLocaleString()}</span>}
          </p>
          {me.status !== "ok" && me.status_note && <p role="alert" className="text-sm text-destructive">{me.status_note}</p>}
          <dl className="grid gap-4 text-sm sm:grid-cols-2 lg:grid-cols-4">
            <div>
              <dt className="text-xs text-muted-foreground">Overlay address</dt>
              <dd className="mt-1 font-mono">{me.address}</dd>
            </div>
            <div>
              <dt className="text-xs text-muted-foreground">Endpoint (UDP)</dt>
              <dd className="mt-1 font-mono">{me.endpoint || "No reachable address"}</dd>
            </div>
            <div>
              <dt className="text-xs text-muted-foreground">Interface</dt>
              <dd className="mt-1 font-mono">{data.interface}</dd>
            </div>
            <div className="min-w-0">
              <dt className="text-xs text-muted-foreground">Public key</dt>
              <dd className="mt-1 break-all font-mono text-xs">{me.public_key}</dd>
            </div>
          </dl>

          {overlayLinksOf(data, nodeId).length === 0 ? (
            <p className="text-sm text-muted-foreground">No other node is enabled yet, so there is no link to show. Enable the overlay on a second node.</p>
          ) : (
            <div className="overflow-x-auto">
              <table className="w-full text-sm">
                <caption className="sr-only">Links from {nodeName} to the other nodes of the overlay</caption>
                <thead>
                  <tr className="border-b text-left text-xs text-muted-foreground">
                    <th scope="col" className="py-2 pr-4 font-medium">Node</th>
                    <th scope="col" className="py-2 pr-4 font-medium">Link</th>
                    <th scope="col" className="py-2 pr-4 font-medium">Last handshake</th>
                    <th scope="col" className="py-2 font-medium">Received / sent</th>
                  </tr>
                </thead>
                <tbody className="divide-y">
                  {overlayLinksOf(data, nodeId).map(({ pair, peerId, peerName }) => {
                    const s = overlayPairState(pair)
                    return (
                      <tr key={peerId}>
                        <td className="py-2 pr-4">{peerName}</td>
                        <td className={`py-2 pr-4 font-medium ${s.cls}`}>{s.word}</td>
                        <td className="py-2 pr-4 tabular-nums">{pair.last_handshake ? new Date(pair.last_handshake).toLocaleString() : "Never"}</td>
                        <td className="py-2 tabular-nums">
                          {pair.a === nodeId ? `${formatBytes(pair.rx_bytes)} / ${formatBytes(pair.tx_bytes)}` : `${formatBytes(pair.tx_bytes)} / ${formatBytes(pair.rx_bytes)}`}
                        </td>
                      </tr>
                    )
                  })}
                </tbody>
              </table>
            </div>
          )}

          {can("node:update") && (editing ? settings : (
            <div className="flex flex-wrap gap-2">
              <Button type="button" size="sm" variant="outline" disabled={busy} onClick={() => setEditing(true)}>Change port or endpoint</Button>
              <Button type="button" size="sm" variant="outline" disabled={busy} onClick={() => disable(false)}>Disable on this node</Button>
              {canForce && <Button type="button" size="sm" variant="outline" disabled={busy} onClick={() => disable(true)}>Take it out without the node</Button>}
            </div>
          ))}
        </div>
      )}
    </div>
  )
}
