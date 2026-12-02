"use client"

import { ActingAccountScope } from "@/lib/acting-account"
import { useState } from "react"
import { Loader2, Network, Plus, Trash2 } from "lucide-react"
import { toast } from "sonner"
import { Button } from "@/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { useCreateVPC, useDeleteVPC, useUpdateVPC, useVPCs } from "@/lib/hooks/use-vpcs"
import { useRegions } from "@/lib/hooks/use-regions"
import { CountryFlag } from "@/components/country-flag"
import type { VPC } from "@/types"
import { vpcNodeLabel, vpcSpans } from "@/lib/vpc"
import { useConfirm } from "@/components/confirm-provider"

// Customers define their own private networks and choose their own address
// range. Another customer may be using the very same range — each network gets
// its own router on the node — so the only ranges that must not overlap are the
// customer's own. That is what the error from the API says when it happens.
function ClientVPCsPageBody() {
  const confirm = useConfirm()
  const { data: vpcs, isLoading } = useVPCs()
  const { data: regions } = useRegions()
  const createVPC = useCreateVPC()
  const deleteVPC = useDeleteVPC()
  const updateVPC = useUpdateVPC()

  const [open, setOpen] = useState(false)
  const [name, setName] = useState("")
  const [subnet, setSubnet] = useState("10.0.0.0/24")
  const [region, setRegion] = useState("")
  const [nameservers, setNameservers] = useState("")
  const [editing, setEditing] = useState<VPC | null>(null)
  const [editNS, setEditNS] = useState("")

  const handleCreate = async () => {
    try {
      const vpc = await createVPC.mutateAsync({
        name: name.trim(),
        subnet: subnet.trim(),
        region,
        nameservers: nameservers.trim() || undefined,
      })
      toast.success(`Private network "${vpc.name}" created on ${vpc.subnet}`)
      setOpen(false)
      setName("")
      setSubnet("10.0.0.0/24")
      setRegion("")
      setNameservers("")
    } catch (err) {
      toast.error((err as Error).message)
    }
  }

  const handleDelete = async (vpc: VPC) => {
    const ok = await confirm({
      title: `Delete "${vpc.name}"?`,
      description:
        "The private network and its gateway are removed. Only possible while no VMs are still in it.",
      confirmLabel: "Delete network",
      destructive: true,
      details: [
        { label: "Address range", value: vpc.subnet },
        { label: "Location", value: vpc.region_name ?? "—" },
      ],
      action: () => deleteVPC.mutateAsync(vpc.id),
    })
    if (!ok) return
    toast.success(`"${vpc.name}" deleted`)
  }

  return (
    <div className="space-y-6">
      <div className="flex items-center justify-between">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">Private Networks</h1>
          <p className="text-sm text-muted-foreground mt-1">
            Your own address ranges. VMs in the same network reach each other privately and are not
            exposed to the internet until you attach a floating IP.
          </p>
        </div>
        <Button type="button" onClick={() => setOpen(true)} className="gap-1">
          <Plus className="w-4 h-4" />
          New network
        </Button>
      </div>

      {isLoading ? (
        <div className="flex items-center justify-center py-20">
          <Loader2 className="w-8 h-8 animate-spin" />
        </div>
      ) : !vpcs?.length ? (
        <div className="rounded-lg border bg-card p-12 text-center">
          <Network className="w-16 h-16 text-muted-foreground/40 mx-auto mb-4" />
          <p className="text-muted-foreground font-medium">No private networks yet</p>
          <p className="text-sm text-muted-foreground mt-1">
            Create one, then order a VM into it.
          </p>
        </div>
      ) : (
        <div className="rounded-lg border bg-card overflow-hidden">
          <div className="grid grid-cols-12 gap-3 p-4 bg-muted text-muted-foreground font-medium text-xs">
            <div className="col-span-4">Name</div>
            <div className="col-span-3">Address range</div>
            <div className="col-span-3">Location</div>
            <div className="col-span-2 text-right">Actions</div>
          </div>
          {vpcs.map((vpc) => (
            <div key={vpc.id} className="grid grid-cols-12 gap-3 items-center p-4 border-b last:border-0">
              <div className="col-span-4 font-medium truncate">{vpc.name}</div>
              <div className="col-span-3 font-mono text-sm">
                {vpc.subnet}
                {vpc.nameservers && <span className="block text-xs text-muted-foreground">DNS {vpc.nameservers.split(",").join(", ")}</span>}
                {!!vpc.mtu && <span className="block text-xs text-muted-foreground">MTU {vpc.mtu}</span>}
              </div>
              <div className="col-span-3 text-sm text-muted-foreground">
                <span className="flex items-center gap-2">
                  <CountryFlag country={vpc.region_country} />
                  {vpc.region_name ?? "—"}
                </span>
                {(vpcSpans(vpc) || (vpc.nodes ?? []).some((n) => !!n.name)) && (
                  <ul className="mt-1 space-y-0.5 text-xs">
                    {(vpc.nodes ?? []).map((n, i) => (
                      <li key={n.node_id ?? i}>{vpcNodeLabel(n)}</li>
                    ))}
                  </ul>
                )}
              </div>
              <div className="col-span-2 flex justify-end gap-1">
                <Button type="button" variant="ghost" size="sm" onClick={() => { setEditing(vpc); setEditNS((vpc.nameservers ?? "").split(",").filter(Boolean).join(", ")) }}>
                  Nameservers
                </Button>
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  className="h-8 w-8 p-0 text-muted-foreground hover:text-destructive"
                  title="Delete (only when no VMs are in it)"
                  aria-label={`Delete ${vpc.name}`}
                  disabled={deleteVPC.isPending && deleteVPC.variables === vpc.id}
                  onClick={() => handleDelete(vpc)}
                >
                  {deleteVPC.isPending && deleteVPC.variables === vpc.id ? (
                    <Loader2 className="w-4 h-4 animate-spin" aria-hidden="true" />
                  ) : (
                    <Trash2 className="w-4 h-4" aria-hidden="true" />
                  )}
                </Button>
              </div>
            </div>
          ))}
        </div>
      )}

      {(vpcs ?? []).some((v) => !!v.mtu) && (
        <p className="text-sm text-muted-foreground">
          A network that has VMs in more than one location carries packets of up to its MTU between them.
          VMs created or reinstalled since then are set up for it. A VM made earlier keeps working at 1500,
          more slowly for large transfers to another location, until you set its network card to the MTU shown.
        </p>
      )}

      <Dialog open={open} onOpenChange={setOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>New private network</DialogTitle>
            <DialogDescription>
              Pick any private range you like. It only has to avoid overlapping your own other
              networks — other customers are unaffected by your choice.
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-4">
            <div className="space-y-2">
              <Label htmlFor="vpc-name">Name</Label>
              <Input
                id="vpc-name"
                placeholder="production"
                value={name}
                onChange={(e) => setName(e.target.value)}
              />
            </div>
            <div className="space-y-2">
              <Label>Location</Label>
              <div className="grid gap-2 sm:grid-cols-2">
                {(regions ?? []).map((r) => (
                  <button
                    key={r.id}
                    type="button"
                    onClick={() => setRegion(r.slug)}
                    className={`flex items-center gap-2 rounded-md border p-3 text-left text-sm transition-colors ${
                      region === r.slug ? "border-primary bg-primary/5" : "hover:bg-muted/50"
                    }`}
                  >
                    <CountryFlag country={r.country} />
                    {r.name}
                  </button>
                ))}
              </div>
              <p className="text-xs text-muted-foreground">
                A private network is created in one location. VMs ordered there can join it, and so
                can VMs in another location when the two are linked.
              </p>
            </div>
            <div className="space-y-2">
              <Label htmlFor="vpc-subnet">Address range</Label>
              <Input
                id="vpc-subnet"
                placeholder="10.0.0.0/24"
                value={subnet}
                onChange={(e) => setSubnet(e.target.value)}
                className="font-mono"
              />
              <p className="text-xs text-muted-foreground">
                Private ranges only: 10.0.0.0/8, 172.16.0.0/12 or 192.168.0.0/16. Use /29 or larger.
                The first address becomes the gateway.
              </p>
            </div>
            <div className="space-y-2">
              <Label htmlFor="vpc-ns">Nameservers (optional)</Label>
              <Input id="vpc-ns" placeholder="1.1.1.1, 8.8.8.8" value={nameservers} onChange={(e) => setNameservers(e.target.value)} className="font-mono" />
              <p className="text-xs text-muted-foreground">
                The resolvers VMs in this network are given, up to four. Blank uses public ones.
              </p>
            </div>
          </div>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => setOpen(false)}>
              Cancel
            </Button>
            <Button
              type="button"
              onClick={handleCreate}
              disabled={!name.trim() || !subnet.trim() || !region || createVPC.isPending}
            >
              {createVPC.isPending ? <Loader2 className="w-4 h-4 animate-spin" /> : "Create"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={!!editing} onOpenChange={(o) => !o && setEditing(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Nameservers of {editing?.name}</DialogTitle>
            <DialogDescription>
              VMs get these resolvers when they are created in the network, reinstalled or given a new address. Running VMs keep theirs until then.
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-2">
            <Label htmlFor="vpc-ns-edit">Nameservers</Label>
            <Input id="vpc-ns-edit" className="font-mono" placeholder="Blank for public ones" value={editNS} onChange={(e) => setEditNS(e.target.value)} />
          </div>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => setEditing(null)}>Cancel</Button>
            <Button type="button" disabled={updateVPC.isPending} onClick={async () => {
              if (!editing) return
              try {
                await updateVPC.mutateAsync({ id: editing.id, nameservers: editNS.trim() })
                toast.success("Nameservers saved")
                setEditing(null)
              } catch (err) {
                toast.error((err as Error).message)
              }
            }}>
              {updateVPC.isPending ? <Loader2 className="w-4 h-4 animate-spin" /> : "Save"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}

// A team member picks which account's resources the page shows.
export default function ClientVPCsPage() {
  return (
    <ActingAccountScope>
      <ClientVPCsPageBody />
    </ActingAccountScope>
  )
}
