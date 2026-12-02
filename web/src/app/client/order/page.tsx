"use client"

import { Suspense, useState } from "react"
import { useRouter, useSearchParams } from "next/navigation"
import Link from "next/link"
import { toast } from "sonner"
import { ArrowLeft, Check, Copy, Loader2, HardDrive, Gauge, Database, Layers } from "lucide-react"
import { usePlans } from "@/lib/hooks/use-plans"
import { useVPCs } from "@/lib/hooks/use-vpcs"
import { vpcReachesRegion } from "@/lib/vpc"
import { useRegions } from "@/lib/hooks/use-regions"
import { CountryFlag } from "@/components/country-flag"
import { useTemplates } from "@/lib/hooks/use-templates"
import { useImages } from "@/lib/hooks/use-images"
import { useCreateVM, type CreateVMResult } from "@/lib/hooks/use-vms"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { OSPicker } from "@/components/os-picker"
import { useCopy } from "@/lib/use-feedback"
import { useSSHKeys } from "@/lib/hooks/use-ssh-keys"
import { useSelfService } from "@/lib/hooks/use-quota"
import type { OSTemplate } from "@/types"
import { templateOfferedOn } from "@/types/template"
import type { Plan } from "@/types/plan"
import { addonPrices, planAllowances, planPrice } from "@/lib/plans"
import { usePortal } from "@/lib/hooks/use-portal"
import { useMemberships, useProjects } from "@/lib/hooks/use-team"
import { useRecipes } from "@/lib/hooks/use-recipes"
import { missingInputs } from "@/lib/recipes"
import { api } from "@/lib/api-client"

// Automatic backups chosen at order time, set up once the server exists.
const BACKUP_CHOICES = [
  { value: "", label: "No automatic backups" },
  { value: "daily", label: "Daily, keep the last 7", cron: "0 3 * * *", keep: 7 },
  { value: "weekly", label: "Weekly, keep the last 4", cron: "0 3 * * 0", keep: 4 },
] as const

// A client orders a VM by picking a plan (resource flavor) + an OS template and a
// hostname. Ownership is forced server-side to the caller, and quota is enforced,
// so this form can't be used to provision on behalf of another tenant or exceed
// the account's limits.
function OrderVMForm() {
  const router = useRouter()
  const searchParams = useSearchParams()
  // Deploy-from-image: when set, the OS template step is skipped — the server
  // derives the OS from the image and clones its disk.
  const sourceImageId = searchParams.get("source_image_id") ?? ""
  const { data: plans, isLoading: plansLoading } = usePlans(true)
  const { data: vpcs } = useVPCs()
  const { data: regions } = useRegions()

  const { data: templates, isLoading: templatesLoading } = useTemplates()
  const { data: images } = useImages()
  const sourceImage = sourceImageId ? images?.find((img) => img.id === sourceImageId) : undefined
  const { data: ownKeys } = useSSHKeys()
  const { data: selfService } = useSelfService()
  const createVM = useCreateVM()
  const { data: portal } = usePortal()
  const { data: teams } = useMemberships()
  const { data: ownRecipes } = useRecipes()
  // Team accounts the customer may order into: a role that operates, and not
  // limited to chosen servers (a new one would be out of their reach).
  const orderable = (teams?.memberships ?? []).filter((m) => m.can.includes("operate") && !m.vm_ids.length)
  const ownBlocked = !!teams?.member_only
  const [accountChoice, setAccountChoice] = useState<string | null>(null)
  const accountId = accountChoice ?? (ownBlocked && orderable.length ? orderable[0].account_id : "")
  const team = orderable.find((m) => m.account_id === accountId)
  // Ordering into a team account offers its SSH keys and recipes beside your own.
  const teamShares = !!team?.can.includes("view")
  const { data: teamKeys } = useSSHKeys(teamShares ? accountId : undefined, teamShares)
  const { data: teamRecipes } = useRecipes(teamShares ? accountId : undefined, teamShares)
  const sshKeys = mergeByID(ownKeys, teamShares ? teamKeys : undefined)
  const recipes = mergeByID(ownRecipes, teamShares ? teamRecipes : undefined)
  const { data: allProjects } = useProjects(accountId || undefined)
  // A member limited to projects orders into one of theirs.
  const projects = (allProjects ?? []).filter((p) => !team?.project_ids.length || team.project_ids.includes(p.id))
  const [projectId, setProjectId] = useState("")
  const projectNeeded = !!team?.project_ids.length
  const [recipeId, setRecipeId] = useState("")
  const [userData, setUserData] = useState("")
  const [recipeValues, setRecipeValues] = useState<Record<string, string>>({})
  const [backups, setBackups] = useState<"" | "daily" | "weekly">("")
  const [ipv6, setIPv6] = useState(false)

  const [planId, setPlanId] = useState<string>("")
  const [templateId, setTemplateId] = useState<string>("")
  const [hostname, setHostname] = useState<string>("")
  const [vpcId, setVpcId] = useState<string>("")
  const [region, setRegion] = useState<string>("")

  // Derived AFTER the state it reads: declaring these above `region` put the
  // component in the temporal dead zone and the page crashed on first render
  // with "Cannot access 'region' before initialization".
  const selectedRegion = (regions ?? []).find((r) => r.slug === region)
  // A private network takes VMs in its own region and in the regions it
  // reaches; offering one from elsewhere would fail at submit through no fault
  // of the customer.
  const regionVPCs = (vpcs ?? []).filter(
    (v) => !!selectedRegion && vpcReachesRegion(v, selectedRegion.id),
  )
  const [error, setError] = useState<string>("")
  const [created, setCreated] = useState<CreateVMResult | null>(null)
  const { copy, copied } = useCopy()
  // SSH keys are opt-out: every saved key is injected unless the user unchecks it.
  const [excludedKeys, setExcludedKeys] = useState<Set<string>>(new Set())
  const selectedKeyIds = (sshKeys ?? []).filter((k) => !excludedKeys.has(k.id)).map((k) => k.id)

  const activePlans: Plan[] = (plans ?? []).filter((p) => p.is_active)
  // Only offer installable templates: active AND backed by a real base image.
  // The "/imported" image path is a placeholder for VMs imported from another
  // system — it can't seed a fresh install, so hide those from ordering.
  // A system tied to plans is offered once one of its plans is chosen; a
  // licensed one on no plan is ordered through billing, not here.
  const activeTemplates: OSTemplate[] = (templates ?? []).filter(
    (t) => t.is_active && t.image_path !== "/imported" && templateOfferedOn(t, planId)
  )
  const selectedPlan = activePlans.find((p) => p.id === planId)
  // A router is reached as admin and Windows as Administrator, each with a
  // password; neither takes SSH keys at order time.
  const orderOS = (!sourceImageId && activeTemplates.find((t) => t.id === templateId)?.os_type) || "linux"
  const isRouter = orderOS === "routeros"
  const isWindows = orderOS === "windows"
  const takesKeys = orderOS === "linux"
  const loginUser = isRouter ? "admin" : isWindows ? "Administrator" : "root"
  const recipe = (recipes ?? []).find((r) => r.id === recipeId)
  const recipeMissing = takesKeys && recipe ? missingInputs(recipe.inputs, recipeValues) : []
  const offersIPv6 = !!selectedPlan && selectedPlan.max_extra_ipv6 !== 0
  const offersBackups = !!selectedPlan && selectedPlan.max_backups !== 0
  const extras = selectedPlan ? addonPrices(selectedPlan) : []

  const hostnameValid = /^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*$/.test(hostname)
  // Region is required: it is a physical location with real latency
  // consequences, so the platform must not choose one silently.
  const canSubmit =
    !!planId && (!!templateId || !!sourceImageId) && hostnameValid && !!region && !createVM.isPending &&
    recipeMissing.length === 0 && (!projectNeeded || !!projectId) && !(ownBlocked && !accountId)

  const handleSubmit = () => {
    setError("")
    if (!selectedPlan) {
      setError("Please select a plan.")
      return
    }
    if (!region) {
      setError("Please choose a region.")
      return
    }
    createVM.mutate(
      {
        hostname,
        // From-image deploys omit the OS template — the backend derives it from
        // the image and clones the image's disk instead of a fresh install.
        os_template_id: sourceImageId ? undefined : templateId,
        source_image_id: sourceImageId || undefined,
        plan_id: planId,
        // The server takes the size from the plan and ignores this; it is sent
        // because the request type carries it.
        resources: {
          cpu: selectedPlan.cpu,
          ram: selectedPlan.ram,
          disk: selectedPlan.disk,
        },
        // Do NOT send bandwidth_mbps/node/pool — clients may not set
        // infrastructure/network placement (server rejects it). The backend
        // derives bandwidth + placement from the plan automatically.
        ssh_key_ids: takesKeys ? selectedKeyIds : [],
        // Placing the VM in one of the customer's own private networks. Ownership
        // is verified server-side, and the network also decides which node the VM
        // lands on, since a private network lives on one host.
        vpc_id: vpcId || undefined,
        region,
        account_id: accountId || undefined,
        project_id: projectId || undefined,
        ipv6: offersIPv6 && ipv6 ? true : undefined,
        // A first-boot script runs through cloud-init, which only the Linux images carry.
        ...(takesKeys && recipeId === "custom" && userData.trim() ? { user_data: userData } : {}),
        ...(takesKeys && recipe ? { recipe_id: recipe.id, recipe_inputs: recipeValues } : {}),
      },
      {
        onSuccess: (data: CreateVMResult) => {
          const plan = BACKUP_CHOICES.find((b) => b.value === backups)
          if (offersBackups && plan && "cron" in plan) {
            api.put(`/api/v1/vms/${data.id}/backup-schedule`, { schedule: plan.cron, retention_policy: { keep_last: plan.keep } })
              .catch((e: Error) => toast.warning(`The server is being created, but automatic backups could not be set up: ${e.message}. Set them on its Backups tab.`))
          }
          // The server always generates a root password, with or without SSH
          // keys. Show it ONCE: it is the way in when the key is not at hand.
          if (data.root_password) {
            toast.success("Your VM is being created")
            setCreated(data)
          } else {
            toast.success("Your VM is being created")
            router.push("/client/vms")
          }
        },
        onError: (e: Error) => {
          const msg = e.message || "Failed to create VM"
          setError(msg)
          toast.error(msg)
        },
      }
    )
  }

  if (created) {
    return (
      <div className="space-y-6">
        <div className="flex items-center gap-3">
          <h1 className="text-2xl font-bold tracking-tight">VM created</h1>
        </div>
        <div className="border rounded-lg bg-card p-6 space-y-5">
          <div>
            <p className="text-sm text-muted-foreground">Your VM <span className="font-semibold text-foreground">{created.hostname}</span> is being provisioned.</p>
          </div>
          <div className="border rounded-md bg-amber-50 dark:bg-amber-950/40 border-amber-200 dark:border-amber-900 p-4">
            <p className="text-sm font-semibold text-amber-800 dark:text-amber-300 mb-2">Save the password for {loginUser} now. It is shown only once.</p>
            <div className="flex items-center gap-2">
              <code className="flex-1 font-mono text-sm bg-background border rounded px-3 py-2 break-all">{created.root_password}</code>
              <Button variant="outline" size="sm" aria-label="Copy the password" onClick={() => copy(created.root_password || "", "root-password")}>
                {copied("root-password") ? <Check className="w-4 h-4" aria-hidden="true" /> : <Copy className="w-4 h-4" aria-hidden="true" />}
                {copied("root-password") ? "Copied" : "Copy"}
              </Button>
            </div>
            <p className="text-xs text-muted-foreground mt-2">
              {isRouter
                ? <>Sign in as <span className="font-mono">admin</span> with this password, in WinBox, over SSH or on the console. You can change it later from inside the router.</>
                : isWindows
                ? <>Sign in as <span className="font-mono">Administrator</span> with this password, over Remote Desktop or on the console. Windows needs about ten minutes to finish setting itself up before it accepts it.</>
                : <>Log in as <span className="font-mono">root</span> with this password, on the console or over SSH when your key is not at hand. You can change it later from inside the VM.</>}
            </p>
          </div>
          <Button onClick={() => router.push("/client/vms")}>Go to My VMs</Button>
        </div>
      </div>
    )
  }

  // The operator can turn ordering off here; say so before the form is filled in.
  if (selfService && !selfService.order) {
    return (
      <div className="max-w-prose space-y-4">
        <h1 className="text-2xl font-semibold tracking-tight">Order a VM</h1>
        <p className="text-sm text-muted-foreground">
          New servers cannot be ordered from this page. Contact support to order one.
        </p>
        <Button variant="outline" onClick={() => router.push("/client/vms")}>Back to my VMs</Button>
      </div>
    )
  }

  const selectedTemplate = activeTemplates.find((t) => t.id === templateId)
  const selectedVPC = regionVPCs.find((v) => v.id === vpcId)
  const osDone = !!templateId || !!sourceImageId
  // What still stands between the customer and the button, in page order.
  const missing = [
    !region && "a location",
    !planId && "a plan",
    !osDone && "an operating system",
    !hostnameValid && "a hostname",
    projectNeeded && !projectId && "a project",
    recipeMissing.length > 0 && `the recipe's ${recipeMissing.join(", ")}`,
  ].filter(Boolean) as string[]

  return (
    <div>
      <div className="mb-8 flex items-center gap-3">
        <Link
          href="/client/vms"
          aria-label="Back to my VMs"
          className="rounded-md border bg-background p-2 transition-colors hover:bg-muted focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
        >
          <ArrowLeft className="h-5 w-5" aria-hidden="true" />
        </Link>
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">Order a VM</h1>
          <p className="text-sm text-muted-foreground">Four choices, then it builds in a few minutes.</p>
        </div>
      </div>

      <div className="lg:grid lg:grid-cols-[minmax(0,1fr)_20rem] lg:items-start lg:gap-10">
        <div>
          {(orderable.length > 0 || ownBlocked) && (
            <Step title="Account" optional={!ownBlocked} hint="Which account the server belongs to. Its quota and billing apply, and everyone in its team can see it.">
              {ownBlocked && !orderable.length ? (
                <p className="text-sm text-muted-foreground">
                  This account was made when you accepted a team invitation, so it cannot order servers of its own, and no team you work in lets you order.
                </p>
              ) : (
                <div className="grid gap-3 sm:grid-cols-2">
                  {!ownBlocked && (
                    <button type="button" aria-pressed={accountId === ""} onClick={() => { setAccountChoice(""); setProjectId("") }} className={choiceClass(accountId === "", "flex items-start gap-3 p-4")}>
                      <span className="text-sm font-semibold">Your own account</span>
                      <SelectedMark show={accountId === ""} className="ml-auto" />
                    </button>
                  )}
                  {orderable.map((m) => (
                    <button key={m.account_id} type="button" aria-pressed={accountId === m.account_id} onClick={() => { setAccountChoice(m.account_id); setProjectId("") }}
                      className={choiceClass(accountId === m.account_id, "flex items-start gap-3 p-4")}>
                      <span className="min-w-0">
                        <span className="block truncate text-sm font-semibold">{m.account_name || m.account_email}</span>
                        <span className="block text-xs text-muted-foreground">Team account</span>
                      </span>
                      <SelectedMark show={accountId === m.account_id} className="ml-auto" />
                    </button>
                  ))}
                </div>
              )}
              {projects.length > 0 && (
                <div className="mt-4 max-w-sm">
                  <label htmlFor="order-project" className="text-sm font-medium">Project{projectNeeded ? "" : " (optional)"}</label>
                  <select id="order-project" value={projectId} onChange={(e) => setProjectId(e.target.value)}
                    className="mt-1 h-10 w-full rounded-md border border-input bg-background px-3 text-sm">
                    {!projectNeeded && <option value="">No project</option>}
                    {projectNeeded && <option value="">Choose a project</option>}
                    {projects.map((p) => <option key={p.id} value={p.id}>{p.name}</option>)}
                  </select>
                </div>
              )}
            </Step>
          )}

          <Step n={1} title="Location" done={!!region} hint="Where your VM runs. Pick the one closest to your users. A VM cannot be moved to another location later.">
            <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-3">
              {(regions ?? []).map((r) => {
                const selected = region === r.slug
                return (
                  <button
                    key={r.id}
                    type="button"
                    aria-pressed={selected}
                    onClick={() => {
                      setRegion(r.slug)
                      setVpcId("")
                    }}
                    className={choiceClass(selected, "flex items-center gap-3 p-4")}
                  >
                    <CountryFlag country={r.country} className="shrink-0 rounded-sm text-2xl" />
                    <span className="min-w-0">
                      <span className="block truncate text-sm font-semibold">{r.name}</span>
                      <span className="block truncate text-xs text-muted-foreground">{r.slug}</span>
                    </span>
                    <SelectedMark show={selected} className="ml-auto" />
                  </button>
                )
              })}
            </div>
            {!regions?.length && <p className="text-sm text-muted-foreground">No location is available to order right now.</p>}
          </Step>

          <Step n={2} title="Plan" done={!!planId} hint="The size of the VM. Network speed and monthly transfer come with the plan.">
            {plansLoading ? (
              <ChoiceSkeleton />
            ) : activePlans.length === 0 ? (
              <p className="text-sm text-muted-foreground">No plans are available. Please contact support.</p>
            ) : (
              <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-3">
                {activePlans.map((p) => {
                  const selected = p.id === planId
                  return (
                    <button
                      key={p.id}
                      type="button"
                      aria-pressed={selected}
                      onClick={() => {
                        setPlanId(p.id)
                        // A system the new plan does not include is no longer chosen.
                        const chosen = (templates ?? []).find((t) => t.id === templateId)
                        if (chosen && !templateOfferedOn(chosen, p.id)) setTemplateId("")
                      }}
                      className={choiceClass(selected, "p-4")}
                    >
                      <span className="flex items-start justify-between gap-2">
                        <span className="text-sm font-semibold">{p.name}</span>
                        <SelectedMark show={selected} />
                      </span>
                      <span className="mt-3 block text-xl font-semibold tracking-tight">
                        {p.cpu} vCPU <span className="text-muted-foreground">/</span> {formatRAM(p.ram)}
                      </span>
                      {planPrice(p) && <span className="mt-1 block text-sm font-medium">{planPrice(p)}</span>}
                      <span className="mt-3 block space-y-1.5 border-t pt-3 text-xs text-muted-foreground">
                        <span className="flex items-center gap-2"><HardDrive className="h-3.5 w-3.5" aria-hidden="true" />{p.disk} GB disk</span>
                        <span className="flex items-center gap-2"><Gauge className="h-3.5 w-3.5" aria-hidden="true" />{formatSpeed(p.bandwidth_mbps)}</span>
                        <span className="flex items-center gap-2"><Database className="h-3.5 w-3.5" aria-hidden="true" />{formatTransfer(p.data_quota_gb)}</span>
                        {planAllowances(p).length > 0 && <span className="block">{planAllowances(p).join(", ")}</span>}
                      </span>
                    </button>
                  )
                })}
              </div>
            )}
          </Step>

          <Step
            n={3}
            title={sourceImageId ? "Source image" : "Operating system"}
            titleId="order-os-title"
            done={osDone}
            hint={sourceImageId ? undefined : "Installed fresh on the VM. Pick a version inside the card."}
          >
            {sourceImageId ? (
              <div className="flex items-center gap-3 rounded-lg border border-primary bg-card p-4">
                <span className="flex h-10 w-10 shrink-0 items-center justify-center rounded-lg bg-muted">
                  <Layers className="h-5 w-5" aria-hidden="true" />
                </span>
                <div className="min-w-0 text-sm">
                  <p className="truncate font-semibold">{sourceImage?.name ?? sourceImageId}</p>
                  <p className="mt-0.5 text-xs text-muted-foreground">
                    The new VM starts as a copy of this image.{" "}
                    <Link href="/client/order" className="font-medium text-foreground underline underline-offset-4">Install a fresh system instead</Link>
                  </p>
                </div>
              </div>
            ) : templatesLoading ? (
              <ChoiceSkeleton />
            ) : activeTemplates.length === 0 ? (
              <p className="text-sm text-muted-foreground">No operating systems are available. Please contact support.</p>
            ) : (
              <>
                <OSPicker templates={activeTemplates} value={templateId} onChange={setTemplateId} labelledBy="order-os-title" />
                {isRouter && (
                  <p className="mt-3 rounded-md border bg-muted/50 px-3 py-2 text-sm text-muted-foreground">
                    RouterOS starts on MikroTik&apos;s free licence, which limits each interface to 1 Mbps of upload.
                    To lift it, add your own Cloud Hosted Router licence from inside the router after it is created.
                  </p>
                )}
                {isWindows && (
                  <p className="mt-3 rounded-md border bg-muted/50 px-3 py-2 text-sm text-muted-foreground">
                    Windows Server comes without a licence. Activate it with your own product key after it is created.
                    It needs a plan with at least 2 GB of memory and a 32 GB disk.
                  </p>
                )}
              </>
            )}
          </Step>

          <Step n={4} title="Hostname" done={hostnameValid} hint="A name for the VM. You can rename it later.">
            <label htmlFor="order-hostname" className="sr-only">Hostname</label>
            <Input
              id="order-hostname"
              value={hostname}
              onChange={(e) => setHostname(e.target.value)}
              placeholder="web-01.example.com"
              autoComplete="off"
              spellCheck={false}
              aria-invalid={hostname !== "" && !hostnameValid}
              aria-describedby="order-hostname-help"
              className="h-11 max-w-md font-mono text-sm"
            />
            <p
              id="order-hostname-help"
              className={`mt-2 text-xs ${hostname !== "" && !hostnameValid ? "font-medium text-destructive" : "text-muted-foreground"}`}
            >
              Letters, digits, hyphens and dots.
            </p>
          </Step>

          {/* Only the networks in the chosen location: a private network lives in
              one place and cannot be joined from another. */}
          {!!regionVPCs.length && (
            <Step title="Network" optional hint="Leave it on a public address, or put it in one of your private networks." className="animate-in fade-in slide-in-from-top-2 duration-200">
              <div className="grid gap-3 sm:grid-cols-2">
                <button type="button" aria-pressed={vpcId === ""} onClick={() => setVpcId("")} className={choiceClass(vpcId === "", "flex items-start gap-3 p-4")}>
                  <span className="min-w-0">
                    <span className="block text-sm font-semibold">Public address</span>
                    <span className="mt-0.5 block text-xs text-muted-foreground">Reachable from the internet directly.</span>
                  </span>
                  <SelectedMark show={vpcId === ""} className="ml-auto" />
                </button>
                {regionVPCs.map((v) => (
                  <button key={v.id} type="button" aria-pressed={vpcId === v.id} onClick={() => setVpcId(v.id)} className={choiceClass(vpcId === v.id, "flex items-start gap-3 p-4")}>
                    <span className="min-w-0">
                      <span className="block truncate text-sm font-semibold">{v.name}</span>
                      <span className="mt-0.5 block font-mono text-xs text-muted-foreground">{v.subnet}</span>
                      <span className="mt-1 block text-xs text-muted-foreground">Private. Attach a floating IP to expose it.</span>
                    </span>
                    <SelectedMark show={vpcId === v.id} className="ml-auto" />
                  </button>
                ))}
              </div>
            </Step>
          )}

          {takesKeys && (
            <Step title="Apps and first-boot script" optional hint="Runs once, as root, when the server first boots. Leave it on None for a clean system.">
              <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-3">
                {[{ id: "", name: "None", description: "A clean install." },
                  ...(recipes ?? []).filter((r) => r.is_public),
                  ...(recipes ?? []).filter((r) => !r.is_public),
                  { id: "custom", name: "Your own script", description: "Paste a shell script or cloud-config." }].map((r) => (
                  <button key={r.id || "none"} type="button" aria-pressed={recipeId === r.id} onClick={() => { setRecipeId(r.id); setRecipeValues({}) }}
                    className={choiceClass(recipeId === r.id, "flex items-start gap-3 p-4")}>
                    <span className="min-w-0">
                      <span className="block truncate text-sm font-semibold">{r.name}</span>
                      {r.description && <span className="mt-0.5 block text-xs text-muted-foreground">{r.description}</span>}
                      {"is_public" in r && !r.is_public && <span className="mt-1 block text-xs text-muted-foreground">Your recipe</span>}
                    </span>
                    <SelectedMark show={recipeId === r.id} className="ml-auto" />
                  </button>
                ))}
              </div>
              {recipe && !!recipe.inputs?.length && (
                <div className="mt-4 grid max-w-2xl gap-3 sm:grid-cols-2">
                  {recipe.inputs.map((input) => (
                    <div key={input.key}>
                      <label htmlFor={`ri-${input.key}`} className="text-sm font-medium">{input.label}{input.required ? "" : " (optional)"}</label>
                      <Input id={`ri-${input.key}`} type={input.secret ? "password" : "text"} value={recipeValues[input.key] ?? ""} placeholder={input.default}
                        onChange={(e) => setRecipeValues((v) => ({ ...v, [input.key]: e.target.value }))} className="mt-1" autoComplete="off" />
                      {input.description && <p className="mt-1 text-xs text-muted-foreground">{input.description}</p>}
                    </div>
                  ))}
                </div>
              )}
              {recipeId === "custom" && (
                <div className="mt-4">
                  <label htmlFor="order-userdata" className="sr-only">Your first-boot script</label>
                  <textarea id="order-userdata" value={userData} onChange={(e) => setUserData(e.target.value)} rows={8} spellCheck={false}
                    placeholder={"#!/bin/bash\napt-get update && apt-get install -y nginx"}
                    className="w-full max-w-2xl rounded-md border border-input bg-background px-3 py-2 font-mono text-xs" />
                  <p className="mt-1 text-xs text-muted-foreground">
                    Save scripts you reuse under <Link href="/client/recipes" className="font-medium text-foreground underline underline-offset-4">Recipes</Link>.
                  </p>
                </div>
              )}
            </Step>
          )}

          {(offersIPv6 || offersBackups) && (
            <Step title="Extras" optional hint="Both can also be added later from the server's page.">
              <div className="space-y-4">
                {offersIPv6 && (
                  <label className="flex min-h-11 cursor-pointer items-start gap-3 rounded-lg border bg-card px-3 py-2">
                    <input type="checkbox" checked={ipv6} onChange={(e) => setIPv6(e.target.checked)} className="mt-1 h-4 w-4 shrink-0 accent-[hsl(var(--primary))]" />
                    <span>
                      <span className="block text-sm font-medium">IPv6</span>
                      <span className="block text-xs text-muted-foreground">A routed /64 alongside the IPv4 address. If the location has none, the order says so.</span>
                    </span>
                  </label>
                )}
                {offersBackups && (
                  <div className="max-w-sm">
                    <label htmlFor="order-backups" className="text-sm font-medium">Automatic backups</label>
                    <select id="order-backups" value={backups} onChange={(e) => setBackups(e.target.value as typeof backups)}
                      className="mt-1 h-10 w-full rounded-md border border-input bg-background px-3 text-sm">
                      {BACKUP_CHOICES.map((b) => <option key={b.value} value={b.value}>{b.label}</option>)}
                    </select>
                  </div>
                )}
              </div>
            </Step>
          )}

          <Step title="SSH keys" optional last hint={isRouter ? "Not used for a router: you sign in as admin with a password that is generated and shown once." : isWindows ? "Not used for Windows: you sign in as Administrator with a password that is generated and shown once." : "Keys ticked here are installed for root. A root password is also generated and shown once, so you can still get in without the key."}>
            {isRouter ? (
              <p className="text-sm text-muted-foreground">
                RouterOS keeps SSH keys per user inside the router. Add yours there after the first sign-in.
              </p>
            ) : isWindows ? (
              <p className="text-sm text-muted-foreground">
                Windows is reached over Remote Desktop with the Administrator password.
              </p>
            ) : !sshKeys?.length ? (
              <p className="text-sm text-muted-foreground">
                No keys saved yet. You will log in with the root password.{" "}
                <Link href="/client/settings/ssh-keys" className="font-medium text-foreground underline underline-offset-4">Add an SSH key</Link>
              </p>
            ) : (
              <div className="grid gap-2 sm:grid-cols-2">
                {sshKeys.map((k) => (
                  <label
                    key={k.id}
                    className="flex min-h-11 cursor-pointer items-center gap-3 rounded-lg border bg-card px-3 py-2 transition-colors hover:border-foreground/30"
                  >
                    <input
                      type="checkbox"
                      checked={!excludedKeys.has(k.id)}
                      onChange={(e) =>
                        setExcludedKeys((prev) => {
                          const next = new Set(prev)
                          if (e.target.checked) next.delete(k.id)
                          else next.add(k.id)
                          return next
                        })
                      }
                      className="h-4 w-4 shrink-0 accent-[hsl(var(--primary))]"
                    />
                    <span className="min-w-0">
                      <span className="block truncate text-sm font-medium">{k.name}</span>
                      <span className="block truncate font-mono text-[11px] text-muted-foreground">{k.fingerprint}</span>
                    </span>
                  </label>
                ))}
              </div>
            )}
          </Step>
        </div>

        {/* The order as it stands, beside the steps on a wide screen and after
            them on a narrow one, so nothing is committed unseen. */}
        <aside className="mt-2 lg:sticky lg:top-24 lg:mt-0" aria-label="Order summary">
          <div className="rounded-lg border bg-card shadow-sm">
            <h2 className="border-b px-5 py-4 text-sm font-semibold">Your VM</h2>
            <dl className="divide-y text-sm">
              <SummaryRow label="Location" value={selectedRegion?.name} />
              <SummaryRow
                label="Plan"
                value={selectedPlan?.name}
                detail={selectedPlan && `${selectedPlan.cpu} vCPU, ${formatRAM(selectedPlan.ram)}, ${selectedPlan.disk} GB disk`}
              />
              {(orderable.length > 0 || ownBlocked) && (
                <SummaryRow label="Account" value={team ? (team.account_name || team.account_email) : ownBlocked ? undefined : "Your own"}
                  detail={projectId ? projects.find((p) => p.id === projectId)?.name : undefined} />
              )}
              {selectedPlan && planPrice(selectedPlan) && (
                <SummaryRow label="Price" value={planPrice(selectedPlan)!} detail="Billed by your billing account" />
              )}
              {takesKeys && recipeId && (
                <SummaryRow label="First boot" value={recipeId === "custom" ? "Your own script" : recipe?.name} />
              )}
              {offersIPv6 && ipv6 && <SummaryRow label="IPv6" value="Routed /64" />}
              {offersBackups && backups && <SummaryRow label="Backups" value={BACKUP_CHOICES.find((b) => b.value === backups)?.label} />}
              <SummaryRow
                label={sourceImageId ? "Image" : "System"}
                value={sourceImageId ? (sourceImage?.name ?? "Saved image") : selectedTemplate && templateLabel(selectedTemplate.name, selectedTemplate.version)}
              />
              <SummaryRow label="Hostname" value={hostnameValid ? hostname : undefined} mono />
              {!!regionVPCs.length && <SummaryRow label="Network" value={selectedVPC ? selectedVPC.name : "Public address"} />}
              <SummaryRow
                label="Login"
                value={isRouter ? "Admin password" : isWindows ? "Administrator password" : selectedKeyIds.length ? `${selectedKeyIds.length} SSH ${selectedKeyIds.length === 1 ? "key" : "keys"} and a password` : "Root password"}
              />
            </dl>
            {(extras.length > 0 || portal?.billing_url) && (
              <div className="space-y-2 border-t px-5 py-4 text-xs text-muted-foreground">
                {extras.length > 0 && (
                  <>
                    <p className="font-medium text-foreground">Extras on this plan</p>
                    <ul className="space-y-1">
                      {extras.map((x) => (
                        <li key={x.key} className="flex justify-between gap-3"><span>{x.label}</span><span className="tabular-nums">{x.price}</span></li>
                      ))}
                    </ul>
                  </>
                )}
                {portal?.billing_url && (
                  <p>
                    Invoices and payment are handled in your{" "}
                    <a href={portal.billing_url} target="_blank" rel="noopener noreferrer" className="font-medium text-foreground underline underline-offset-4">billing account</a>.
                  </p>
                )}
              </div>
            )}
            <div className="border-t p-5">
              {error && (
                <p role="alert" className="mb-4 rounded-md border border-destructive/40 bg-destructive/10 px-3 py-2 text-sm font-medium text-destructive">
                  {error}
                </p>
              )}
              <Button size="lg" className="h-11 w-full" onClick={handleSubmit} disabled={!canSubmit}>
                {createVM.isPending && <Loader2 className="animate-spin" aria-hidden="true" />}
                {createVM.isPending ? "Creating" : "Create VM"}
              </Button>
              <p className="mt-3 text-xs text-muted-foreground" aria-live="polite">
                {missing.length
                  ? `Still needed: ${missing.join(", ")}.`
                  : `Ready. The password for ${loginUser} is shown once on the next screen.`}
              </p>
            </div>
          </div>
        </aside>
      </div>
    </div>
  )
}

// A step in the order. The marker fills in with a check once its choice is
// made, so the page shows how far along the order is without a progress bar.
function Step({
  n,
  title,
  titleId,
  hint,
  done,
  optional,
  last,
  className,
  children,
}: {
  n?: number
  title: string
  titleId?: string
  hint?: string
  done?: boolean
  optional?: boolean
  last?: boolean
  className?: string
  children: React.ReactNode
}) {
  return (
    <section className={`relative pl-11 sm:pl-14 ${last ? "pb-8" : "pb-10"} ${className ?? ""}`}>
      {!last && <span aria-hidden="true" className="absolute bottom-0 left-[15px] top-9 w-px bg-border sm:left-[19px]" />}
      <span
        aria-hidden="true"
        className={`absolute left-0 top-0 flex h-8 w-8 items-center justify-center rounded-full border text-sm font-semibold transition-colors duration-300 sm:h-10 sm:w-10 ${
          done ? "border-primary bg-primary text-primary-foreground" : "bg-background text-muted-foreground"
        }`}
      >
        {done ? <Check className="h-4 w-4 animate-in zoom-in-50 duration-200" /> : (n ?? <span className="h-1.5 w-1.5 rounded-full bg-muted-foreground/60" />)}
      </span>
      <div className="mb-4 sm:pt-1.5">
        <h2 id={titleId} className="text-base font-semibold leading-8 sm:leading-7">
          {title}
          {optional && <span className="ml-2 text-xs font-normal text-muted-foreground">Optional</span>}
        </h2>
        {hint && <p className="mt-0.5 max-w-prose text-sm text-muted-foreground">{hint}</p>}
      </div>
      {children}
    </section>
  )
}

function choiceClass(selected: boolean, extra: string) {
  return `w-full rounded-lg border bg-card text-left transition-[border-color,box-shadow,transform] duration-150 active:scale-[0.98] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 ${
    selected ? "border-primary shadow-[0_0_0_1px_hsl(var(--primary))]" : "hover:border-foreground/30"
  } ${extra}`
}

function SelectedMark({ show, className = "" }: { show: boolean; className?: string }) {
  if (!show) return null
  return (
    <span className={`flex h-5 w-5 shrink-0 items-center justify-center rounded-full bg-primary text-primary-foreground animate-in zoom-in-50 duration-200 ${className}`}>
      <Check className="h-3 w-3" aria-hidden="true" />
    </span>
  )
}

function ChoiceSkeleton() {
  return (
    <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-3" aria-busy="true">
      {[0, 1, 2].map((i) => (
        <div key={i} className="h-28 animate-pulse rounded-lg bg-muted" />
      ))}
    </div>
  )
}

function SummaryRow({ label, value, detail, mono }: { label: string; value?: string | false; detail?: string | false; mono?: boolean }) {
  return (
    <div className="flex items-baseline justify-between gap-4 px-5 py-3">
      <dt className="shrink-0 text-muted-foreground">{label}</dt>
      <dd className="min-w-0 text-right">
        {value ? (
          <>
            <span className={`block truncate font-medium ${mono ? "font-mono text-xs" : ""}`}>{value}</span>
            {detail && <span className="block text-xs text-muted-foreground">{detail}</span>}
          </>
        ) : (
          <span className="text-muted-foreground">Not chosen</span>
        )}
      </dd>
    </div>
  )
}

function formatRAM(mb: number) {
  return mb >= 1024 ? `${+(mb / 1024).toFixed(1)} GB RAM` : `${mb} MB RAM`
}
function formatSpeed(mbps: number) {
  if (!mbps) return "Unmetered speed"
  return mbps >= 1000 ? `${+(mbps / 1000).toFixed(1)} Gbps network` : `${mbps} Mbps network`
}
function formatTransfer(gb: number) {
  if (gb === 0) return "Unlimited transfer"
  return gb >= 1000 ? `${+(gb / 1000).toFixed(1)} TB transfer a month` : `${gb} GB transfer a month`
}

// useSearchParams requires a Suspense boundary in Next 15 client pages.
// Template names usually already carry the version ("Debian 12"), so appending
// it produced "Debian 12 12". Only append when the name does not already end
// with it, which keeps names that genuinely lack a version readable.
function templateLabel(name: string, version?: string): string {
  const n = (name ?? "").trim()
  const v = (version ?? "").trim()
  if (!v || n.toLowerCase().endsWith(v.toLowerCase())) return n
  return `${n} ${v}`
}

export default function OrderVMPage() {
  return (
    <Suspense fallback={<p className="p-8 text-center text-muted-foreground">Loading…</p>}>
      <OrderVMForm />
    </Suspense>
  )
}

// mergeByID joins two lists, each item once.
function mergeByID<T extends { id: string }>(a?: T[], b?: T[]): T[] | undefined {
  if (!a && !b) return undefined
  const out = [...(a ?? [])]
  for (const x of b ?? []) if (!out.some((y) => y.id === x.id)) out.push(x)
  return out
}
