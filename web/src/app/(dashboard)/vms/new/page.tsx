"use client"

import { useState, useMemo, useEffect, Suspense } from "react"
import { useRouter, useSearchParams } from "next/navigation"
import { useForm, Controller } from "react-hook-form"
import { zodResolver } from "@hookform/resolvers/zod"
import { z } from "zod"
import { 
  ChevronRight, 
  ChevronLeft, 
  Check, 
  Server, 
  Cpu, 
  HardDrive, 
  Network, 
  Loader2,
  CheckCircle2,
  AlertCircle,
  Layers,
  ArrowRight,
  RotateCcw
} from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import { Skeleton } from "@/components/ui/skeleton"
import { UserPicker } from "@/components/user-picker"
import type { User } from "@/types"
import { useTemplates } from "@/lib/hooks/use-templates"
import { useStoragePools } from "@/lib/hooks/use-storage"
import { useNodes } from "@/lib/hooks/use-nodes"
import { useIPPools } from "@/lib/hooks/use-ipam"
import { useNetworks } from "@/lib/hooks/use-networks"
import { useVPCs } from "@/lib/hooks/use-vpcs"
import { vpcOfPool, vpcPlaceableOn } from "@/lib/vpc"
import { useSSHKeys } from "@/lib/hooks/use-ssh-keys"
import { usePlans } from "@/lib/hooks/use-plans"
import { planPrice } from "@/lib/plans"
import { useRecipes } from "@/lib/hooks/use-recipes"
import { useCreateVM, useVM } from "@/lib/hooks/use-vms"
import { useImages } from "@/lib/hooks/use-images"
import { OSIcon } from "@/components/os-icon"
import { OperationProgress, vmProvisionSteps } from "@/components/operation-progress"
import { useCopy } from "@/lib/use-feedback"
import { toast } from "sonner"
import { api } from "@/lib/api-client"
import { apiErrorMessage } from "@/lib/api-error"
import { macProblem } from "@/lib/network-input"

// Validation schemas for each step
const step1Schema = z.object({
  hostname: z.string()
    .min(1, "Hostname is required")
    .regex(/^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*$/, 
      "Invalid hostname format (e.g., vm.example.com or my-vm)"),
  userId: z.string().optional(),
})

const step2Schema = z.object({
  planId: z.string().optional(),
  cpuCores: z.number().min(1, "Minimum 1 CPU core").max(64, "Maximum 64 CPU cores"),
  ramGB: z.number().min(1, "Minimum 1 GB RAM").max(512, "Maximum 512 GB RAM"),
  diskGB: z.number().min(10, "Minimum 10 GB disk").max(2000, "Maximum 2 TB disk"),
  nodeId: z.string().optional(),
  storagePoolId: z.string().optional(),
  cpuModel: z.string().optional(),
  userData: z.string().optional(),
})

// templateId is optional at the schema level: when creating from an image
// (?source_image_id=) no template is needed. handleNext enforces the selection
// manually for the fresh-install path.
const step3Schema = z.object({
  templateId: z.string().optional(),
})

const step4Schema = z.object({
  ipPoolId: z.string().optional(),
  ipv6PoolId: z.string().optional(),
  ipAddress: z.string()
    .optional()
    .refine((val) => !val || /^(\d{1,3}\.){3}\d{1,3}$/.test(val), {
      message: "Invalid IP address format",
    })
    .refine((val) => {
      if (!val) return true
      const parts = val.split(".").map(Number)
      return parts.every((p) => p >= 0 && p <= 255)
    }, { message: "IP address octets must be 0-255" }),
  bandwidthMbps: z.number().min(1, "Minimum 1 Mbps").max(10000, "Maximum 10 Gbps"),
  // Kept as a string (number input); empty means no VLAN, otherwise 1-4094.
  vlanId: z.string().optional().refine(
    (v) => !v || (/^\d+$/.test(v) && Number(v) >= 1 && Number(v) <= 4094),
    { message: "VLAN ID must be a whole number from 1 to 4094" }
  ),
  managedNetworkId: z.string().optional(),
  macAddress: z.string().optional().refine((v) => !v || !macProblem(v), { message: "Write a unicast MAC as six pairs of hex digits, for example 52:54:00:12:34:56" }),
})

const fullSchema = step1Schema.merge(step2Schema).merge(step3Schema).merge(step4Schema)

type FormData = z.infer<typeof fullSchema>

// Steps configuration
// useSearchParams requires a Suspense boundary in Next 15 client pages.
const BANDWIDTH_PRESETS = [
  { mbps: 10, label: "10 Mbps" },
  { mbps: 100, label: "100 Mbps" },
  { mbps: 250, label: "250 Mbps" },
  { mbps: 500, label: "500 Mbps" },
  { mbps: 1000, label: "1 Gbps" },
  { mbps: 10000, label: "10 Gbps" },
]

export default function NewVMPage() {
  return (
    <Suspense fallback={null}>
      <NewVMForm />
    </Suspense>
  )
}

const steps = [
  { id: 1, title: "Basic", description: "Hostname & Node", icon: Server },
  { id: 2, title: "Resources", description: "CPU, RAM, Disk", icon: Cpu },
  { id: 3, title: "OS Template", description: "Select OS", icon: HardDrive },
  { id: 4, title: "Network", description: "IP & Config", icon: Network },
  { id: 5, title: "Review", description: "Confirm & Create", icon: CheckCircle2 },
]

function LoadError({ what, onRetry }: { what: string; onRetry: () => void }) {
  return (
    <div role="alert" className="p-4 border rounded-md bg-muted text-sm flex items-center justify-between gap-3">
      <span className="flex items-center gap-2 font-medium text-destructive">
        <AlertCircle className="w-4 h-4 shrink-0" aria-hidden="true" />
        Could not load {what}.
      </span>
      <Button type="button" variant="ghost" size="sm" onClick={onRetry} className="border gap-2">
        <RotateCcw className="w-4 h-4" aria-hidden="true" />
        Retry
      </Button>
    </div>
  )
}

function NewVMForm() {
  const router = useRouter()
  const searchParams = useSearchParams()
  // Create-from-image: skips the OS template step; the server derives the OS
  // from the image and clones its disk.
  const sourceImageId = searchParams.get("source_image_id") ?? ""
  const { data: imagesData } = useImages()
  const sourceImage = sourceImageId ? imagesData?.find((img) => img.id === sourceImageId) : undefined
  const [currentStep, setCurrentStep] = useState(1)
  // Which way the last step change went, so Previous slides content in from the left.
  const [stepDir, setStepDir] = useState<"forward" | "back">("forward")
  const slideIn = stepDir === "back" ? "slide-in-from-left-4" : "slide-in-from-right-4"
  // SSH keys are opt-out: every saved key is injected unless unchecked. These are
  // the current admin's keys (the create endpoint resolves keys against the caller).
  const { data: sshKeys } = useSSHKeys()
  const [excludedKeys, setExcludedKeys] = useState<Set<string>>(new Set())
  const selectedKeyIds = (sshKeys ?? []).filter((k) => !excludedKeys.has(k.id)).map((k) => k.id)
  // Raw keys pasted at create time (one per line), injected in addition to saved keys.
  const [pastedKeys, setPastedKeys] = useState("")
  const pastedKeyList = pastedKeys.split("\n").map((s) => s.trim()).filter(Boolean)
  const [submitError, setSubmitError] = useState<string | null>(null)
  
  // API hooks
  const [selectedUser, setSelectedUser] = useState<User | undefined>()
  const { data: templatesData, isLoading: templatesLoading, isError: templatesError, refetch: refetchTemplates } = useTemplates()
  const { data: nodesData, isLoading: nodesLoading, isError: nodesError, refetch: refetchNodes } = useNodes()
  const { data: poolsData, isLoading: poolsLoading, isError: poolsError, refetch: refetchPools } = useIPPools()
  const { data: managedNets } = useNetworks()
  const { data: plansData, isError: plansError, refetch: refetchPlans } = usePlans(true)
  const createVM = useCreateVM()
  const { data: storagePools } = useStoragePools()
  const [driversISO, setDriversISO] = useState(true)

  const templates = useMemo(() => templatesData || [], [templatesData])
  // Only templates with a real base image can provision a new VM. Imported
  // templates carry the "/imported" placeholder (their VMs already have disks),
  // so creating from them fails on the agent — hide them here.
  const installableTemplates = useMemo(
    () =>
      templates.filter((t) => {
        const path = (t.image_path || "").trim()
        return t.is_active && path !== "" && path !== "/imported"
      }),
    [templates]
  )
  const nodes = useMemo(() => nodesData || [], [nodesData])
  const activeNodes = useMemo(() => nodes.filter(n => n.status === "active"), [nodes])
  const pools = useMemo(() => poolsData || [], [poolsData])
  const plans = useMemo(() => plansData || [], [plansData])
  const { data: recipesData } = useRecipes()
  const recipes = useMemo(() => recipesData || [], [recipesData])
  const [selectedRecipeId, setSelectedRecipeId] = useState("")
  // After create we switch the page to an inline provisioning view: it shows the
  // one-time root password (if the server generated one — never retrievable
  // later) and polls the new VM's status until it's running.
  const [provisioning, setProvisioning] = useState<{ id: string; password?: string } | null>(null)
  const { copy, copied } = useCopy()
  const provisioningVM = useVM(provisioning?.id ?? "", {
    enabled: !!provisioning,
    // Poll every 3s while provisioning; stop once the VM is running/stopped.
    refetchInterval: (query) => {
      const s = query.state.data?.status
      return s === "running" || s === "stopped" || s === "error" ? false : 3000
    },
  } as Parameters<typeof useVM>[1])

  const {
    register,
    handleSubmit,
    control,
    watch,
    trigger,
    setValue,
    setError,
    formState: { errors },
  } = useForm<FormData>({
    resolver: zodResolver(fullSchema),
    defaultValues: {
      hostname: "",
      userId: "",
      planId: "",
      cpuCores: 2,
      ramGB: 4,
      diskGB: 50,
      templateId: "",
      nodeId: "",
      storagePoolId: "",
      cpuModel: "",
      userData: "",
      ipPoolId: "",
      ipv6PoolId: "",
      managedNetworkId: "",
      ipAddress: "",
      bandwidthMbps: 100,
      vlanId: "",
      macAddress: "",
    },
    mode: "onChange",
  })

  const watchedValues = watch()

  // Only pools usable on the selected node — a pool bound to a different node would
  // allocate a non-routable IP (the backend rejects it). A pool with no node
  // binding works on any node; a node-bound pool only shows once its node is
  // selected (node is picked in step 1, before this step 4).
  // A private network's pool is also usable on every node the network reaches
  // through the overlay, before it has a VM there.
  const { data: vpcs } = useVPCs()
  const nodePools = useMemo(() => {
    const nodeId = watchedValues.nodeId
    return pools.filter((p) => {
      const vpc = vpcOfPool(p, vpcs ?? [])
      if (vpc && vpc.placeable_nodes) return vpcPlaceableOn(vpc, nodeId ?? "")
      const bound = p.node_ids && p.node_ids.length > 0 ? p.node_ids : p.node_id ? [p.node_id] : []
      if (bound.length === 0) return true // unbound → usable on any node
      return !!nodeId && bound.includes(nodeId) // node-bound → only when that node is selected
    })
  }, [pools, vpcs, watchedValues.nodeId])
  // Address pools give the VM its IPv4; delegating IPv6 pools give it a routed
  // /64 on top, which rides on that IPv4 interface.
  const availablePools = useMemo(() => nodePools.filter((p) => !p.delegated_prefix_len), [nodePools])
  const availableV6Pools = useMemo(() => nodePools.filter((p) => p.family === "ipv6" && p.delegated_prefix_len), [nodePools])

  // Clear the IP pool if a node change made the current selection unavailable.
  useEffect(() => {
    if (watchedValues.ipPoolId && !availablePools.some((p) => p.id === watchedValues.ipPoolId)) {
      setValue("ipPoolId", "")
    }
    if (watchedValues.ipv6PoolId && (!watchedValues.ipPoolId || !availableV6Pools.some((p) => p.id === watchedValues.ipv6PoolId))) {
      setValue("ipv6PoolId", "")
    }
  }, [availablePools, availableV6Pools, watchedValues.ipPoolId, watchedValues.ipv6PoolId, setValue])

  const handleNext = async () => {
    let fieldsToValidate: (keyof FormData)[] = []
    
    switch (currentStep) {
      case 1:
        if (nodesError) return // node list failed to load: do not proceed on a guess
        fieldsToValidate = ["hostname"]
        break
      case 2:
        fieldsToValidate = ["cpuCores", "ramGB", "diskGB"]
        break
      case 3:
        // Schema-level templateId is optional (image path); enforce it manually
        // for fresh installs.
        if (!sourceImageId && templatesError) return
        if (!sourceImageId && !watchedValues.templateId) {
          setError("templateId", { message: "Please select an OS template" })
          return
        }
        break
      case 4:
        if (poolsError) return // pool list failed to load: do not silently fall back to DHCP
        fieldsToValidate = ["ipPoolId", "ipv6PoolId", "ipAddress", "bandwidthMbps", "vlanId", "managedNetworkId", "macAddress"]
        break
    }

    const isValid = await trigger(fieldsToValidate)
    if (isValid && currentStep < 5) {
      setStepDir("forward")
      setCurrentStep(currentStep + 1)
    }
  }

  // Fields grouped by wizard step, in step order, so a failed final submit can
  // jump to the first step that actually holds an invalid field.
  const fieldStep: Record<string, number> = {
    hostname: 1, userId: 1,
    planId: 2, cpuCores: 2, ramGB: 2, diskGB: 2, nodeId: 2, cpuModel: 2, userData: 2,
    templateId: 3,
  }
  const onInvalid = (errs: typeof errors) => {
    const bad = Object.entries(errs)
      .map(([name, e]) => ({ name, step: fieldStep[name] ?? 4, message: (e as { message?: string })?.message }))
      .sort((a, b) => a.step - b.step)[0]
    if (!bad) return
    setStepDir(bad.step < currentStep ? "back" : "forward")
    setCurrentStep(bad.step)
    toast.error(bad.message || "Some fields are invalid. Please review them.")
  }

  const handleBack = () => {
    if (currentStep > 1) {
      setStepDir("back")
      setCurrentStep(currentStep - 1)
    }
  }

  const onSubmit = async (data: FormData) => {
    // Only create from the final Review step. Guards against a stray submit —
    // e.g. the Enter key, or focus landing on the freshly-rendered submit button
    // when step 4 advances to step 5 — which would otherwise create the VM before
    // the user clicks "Create VM".
    if (currentStep !== 5) {
      return
    }
    setSubmitError(null)

    try {
      // The schema guarantees vlanId is empty or an integer 1-4094.
      const vlanId = data.vlanId ? Number(data.vlanId) : undefined

      const result = await createVM.mutateAsync({
        hostname: data.hostname,
        // From-image creates omit the template — the backend derives the OS from
        // the image and clones the image's disk.
        os_template_id: sourceImageId ? undefined : data.templateId,
        source_image_id: sourceImageId || undefined,
        node_id: data.nodeId || undefined,
        storage_pool_id: data.nodeId && data.storagePoolId ? data.storagePoolId : undefined,
        drivers_iso: installsFromISO && isWindows ? driversISO : undefined,
        // With a plan the backend overwrites resources from the plan. Moving a
        // slider clears planId, so hand-edited resources are sent as custom.
        plan_id: data.planId || undefined,
        resources: {
          cpu: data.cpuCores,
          ram: data.ramGB * 1024, // Convert GB to MB
          disk: data.diskGB,
        },
        // Network: allocate from a managed pool (a specific IP is only valid
        // alongside a pool selection).
        ip_pool_id: data.ipPoolId || undefined,
        ipv6_pool_id: data.ipPoolId && data.ipv6PoolId ? data.ipv6PoolId : undefined,
        requested_ip: data.ipPoolId && data.ipAddress ? data.ipAddress : undefined,
        managed_network_id: data.managedNetworkId || undefined,
        bandwidth_mbps: data.bandwidthMbps,
        vlan_id: vlanId,
        mac_address: data.macAddress?.trim() || undefined,
        cpu_model: data.cpuModel || undefined,
        // A router takes neither: both are delivered through Linux's cloud-init.
        user_data: notLinux ? undefined : data.userData || undefined,
        ssh_key_ids: notLinux ? [] : selectedKeyIds,
        ssh_public_keys: notLinux ? [] : pastedKeyList,
      })
      // The create endpoint always makes the caller the owner, so "Assign to
      // User" is applied as a reassignment right after. A failure here must not
      // hide the fact that the VM (and its one-time password) now exists.
      if (data.userId) {
        try {
          await api.put(`/api/v1/vms/${result.id}`, { user_id: data.userId })
        } catch (err) {
          toast.error(`VM created, but assigning it to the chosen user failed: ${(err as Error).message}. Reassign it from the VM's Settings tab.`)
        }
      }
      // Switch to the inline provisioning view (progress + one-time password)
      // instead of jumping straight to the VM detail page.
      setProvisioning({ id: result.id, password: result.root_password })
    } catch (error) {
      // Prefer the backend's message (e.g. "IP pool not assigned to this node")
      // over the generic axios "status code 4xx".
      const backendMsg = apiErrorMessage((error as { response?: { data?: unknown } }).response?.data)
      setSubmitError(backendMsg || (error as Error).message || "Failed to create VM. Please try again.")
    }
  }

  const getSelectedTemplate = () => {
    return templates.find(t => t.id === watchedValues.templateId)
  }
  // A router is reached as admin with a password and is not set up by cloud-init.
  const selectedOS = (!sourceImageId && getSelectedTemplate()?.os_type) || "linux"
  const isRouter = selectedOS === "routeros"
  const isWindows = selectedOS === "windows"
  // Neither a router nor Windows is set up through Linux's cloud-init.
  const notLinux = isRouter || isWindows
  // An ISO template installs onto an empty disk from the console.
  const installsFromISO = !sourceImageId && getSelectedTemplate()?.kind === "iso"
  const loginUser = isRouter ? "admin" : isWindows ? "Administrator" : "root"

  const getSelectedNode = () => {
    return nodes.find(n => n.id === watchedValues.nodeId)
  }

  const getSelectedPool = () => {
    return pools.find(p => p.id === watchedValues.ipPoolId)
  }

  // Inline provisioning view: shown after Create instead of jumping straight to
  // the VM detail page. Displays live progress + the one-time root password.
  if (provisioning) {
    const status = provisioningVM.data?.status ?? "creating"
    const isRunning = status === "running"
    const failed = status === "error"
    const name = provisioningVM.data?.hostname || "new virtual machine"
    const osName = getSelectedTemplate()?.name || sourceImage?.name
    const title = failed ? `Could not create ${name}` : isRunning ? `${name} is ready` : `Creating ${name}`
    return (
      <div className="max-w-2xl mx-auto">
        <OperationProgress
          className="mb-6"
          title={title}
          steps={vmProvisionSteps(status, osName)}
          startedAt={provisioningVM.data?.created_at}
        >
          {failed && (
            <p className="rounded-md border border-red-200 bg-red-50 p-3 text-sm font-medium text-red-700 dark:bg-red-950 dark:text-red-300 dark:border-red-900">
              Provisioning failed. Check the VM&apos;s events on its detail page.
            </p>
          )}
          {!isRunning && !failed && (
            <p className="text-xs font-medium text-muted-foreground">
              This can take a minute or two. The page updates automatically.
            </p>
          )}
        </OperationProgress>

        {/* One-time root password */}
        {provisioning.password && (
          <div className="rounded-lg border border-amber-200 bg-amber-50 p-6 shadow-sm mb-6 dark:bg-amber-950/40 dark:border-amber-900">
            <h2 className="mb-1 text-lg font-semibold text-foreground">
              Password for {loginUser}
            </h2>
            <p className="mb-3 text-sm text-muted-foreground">
              Shown <strong>once</strong>. Save it now.{" "}
              {isRouter
                ? <>Sign in as <code className="font-mono">admin</code> with this password, in WinBox, over SSH or on the console.</>
                : isWindows
                ? <>Sign in as <code className="font-mono">Administrator</code> with this password, over Remote Desktop or on the console, once Windows has finished setting itself up (about ten minutes).</>
                : <>Log in as <code className="font-mono">root</code> with this password, on the console or when the SSH key is not at hand.</>}
            </p>
            <div className="flex items-center gap-2 rounded-md border bg-background p-3">
              <code className="flex-1 break-all font-mono text-sm text-foreground">{provisioning.password}</code>
              <Button
                type="button"
                variant="ghost"
                size="sm"
                onClick={() => copy(provisioning.password || "", "root-password")}
                className="border gap-1"
              >
                {copied("root-password") ? (
                  <>
                    <Check className="w-3.5 h-3.5" aria-hidden="true" />
                    Copied
                  </>
                ) : (
                  "Copy"
                )}
              </Button>
            </div>
          </div>
        )}

        <Button
          type="button"
          onClick={() => router.push(`/vms/${provisioning.id}`)}
          className="w-full gap-2"
        >
          {isRunning ? "Open VM" : failed ? "View failed VM" : "Go to VM page"}
          <ArrowRight className="w-4 h-4" aria-hidden="true" />
        </Button>
      </div>
    )
  }

  // Get OS icon based on template name
  return (
    <div className="max-w-4xl mx-auto">
      {/* Header */}
      <div className="mb-8">
        <h1 className="text-2xl font-semibold text-foreground mb-2">
          Create New VM
        </h1>
        <p className="text-muted-foreground text-sm">
          Provision a new virtual machine in minutes
        </p>
      </div>

      {/* Progress Indicator */}
      <div className="mb-8">
        <div className="flex items-center justify-between">
          {steps.map((step, index) => {
            const Icon = step.icon
            const isActive = step.id === currentStep
            const isCompleted = step.id < currentStep
            
            return (
              <div key={step.id} className="flex items-center flex-1">
                <div className="flex flex-col items-center">
                  <div
                    className={`
                      w-11 h-11 flex items-center justify-center rounded-full border
                      transition-all duration-300
                      ${isCompleted ? "bg-emerald-500 text-white border-emerald-500" : ""}
                      ${isActive ? "bg-primary text-primary-foreground border-primary" : ""}
                      ${!isActive && !isCompleted ? "bg-muted text-muted-foreground" : ""}
                    `}
                  >
                    {isCompleted ? (
                      <Check className="w-5 h-5" />
                    ) : (
                      <Icon className="w-5 h-5" />
                    )}
                  </div>
                  <span className={`mt-2 text-xs font-medium ${
                    isActive ? "text-foreground" : "text-muted-foreground"
                  }`}>
                    {step.title}
                  </span>
                  <span className="text-[10px] text-muted-foreground">
                    {step.description}
                  </span>
                </div>
                
                {index < steps.length - 1 && (
                  <div className="flex-1 h-1 mx-2 rounded-full bg-muted overflow-hidden">
                    <div
                      className={`h-full bg-primary transition-all duration-300 ${
                        isCompleted ? "w-full" : "w-0"
                      }`}
                    />
                  </div>
                )}
              </div>
            )
          })}
        </div>
      </div>

      {/* Form. The VM is created ONLY by clicking "Create VM" (the button calls
          handleSubmit directly). The form itself never submits-to-create, so no
          stray Enter keypress or focus-shift on the final step can trigger it. */}
      <form
        onSubmit={(e) => e.preventDefault()}
        onKeyDown={(e) => {
          // Belt-and-suspenders: stop Enter in a text field from doing anything
          // form-level before the Review step. Dropdowns/textarea keep Enter.
          if (
            e.key === "Enter" &&
            currentStep !== 5 &&
            (e.target as HTMLElement).tagName === "INPUT"
          ) {
            e.preventDefault()
          }
        }}
      >
        <div className="bg-card text-card-foreground border rounded-lg p-8 shadow-sm">

          {/* Step 1: Basic Info */}
          {currentStep === 1 && (
            <div className={`space-y-6 animate-in fade-in ${slideIn} duration-300`}>
              <div className="flex items-center gap-3 mb-6">
                <div className="w-10 h-10 bg-muted text-foreground flex items-center justify-center rounded-md border">
                  <Server className="w-5 h-5" />
                </div>
                <div>
                  <h2 className="text-xl font-semibold">Basic Information</h2>
                  <p className="text-sm text-muted-foreground">Configure hostname and assignment</p>
                </div>
              </div>

              {/* Hostname */}
              <div className="space-y-2">
                <label htmlFor="hostname" className="text-sm font-medium">
                  Hostname <span className="text-destructive">*</span>
                </label>
                <Input
                  id="hostname"
                  {...register("hostname")}
                  placeholder="e.g., web-server-01 or vm.example.com"
                  className={`h-12 ${errors.hostname ? "border-danger ring-2 ring-danger/30" : ""}`}
                />
                {errors.hostname && (
                  <p className="text-sm font-medium text-destructive flex items-center gap-1">
                    <AlertCircle className="w-4 h-4" />
                    {errors.hostname.message}
                  </p>
                )}
                <p className="text-xs text-muted-foreground">
                  Use a valid hostname format (letters, numbers, dots, hyphens)
                </p>
              </div>

              {/* User Assignment (optional) */}
              <div className="space-y-2">
                <label htmlFor="userId" className="text-sm font-medium">
                  Assign to User <span className="text-muted-foreground">(optional)</span>
                </label>
                <Controller
                  name="userId"
                  control={control}
                  render={({ field }) => (
                    <UserPicker
                      id="userId"
                      value={field.value ?? ""}
                      onChange={(id, u) => { field.onChange(id); setSelectedUser(u) }}
                      allowNone
                      noneLabel="Me (the creator)"
                    />
                  )}
                />
              </div>

              {/* Node Selection (optional) */}
              <div className="space-y-2">
                <label htmlFor="nodeId" className="text-sm font-medium">
                  Target Node <span className="text-muted-foreground">(optional — auto-select if empty)</span>
                </label>
                {nodesLoading ? (
                  <Skeleton className="h-12 w-full" />
                ) : nodesError ? (
                  <LoadError what="nodes" onRetry={() => refetchNodes()} />
                ) : (
                  <Controller
                    name="nodeId"
                    control={control}
                    render={({ field }) => (
                      <Select onValueChange={field.onChange} value={field.value}>
                        <SelectTrigger id="nodeId" className="h-12">
                          <SelectValue placeholder="Auto-select best node" />
                        </SelectTrigger>
                        <SelectContent>
                          {activeNodes.map((node) => (
                            <SelectItem key={node.id} value={node.id}>
                              <div className="flex items-center gap-2">
                                <Server className="w-4 h-4" />
                                <span>{node.name}</span>
                                <span className="text-muted-foreground text-sm">({node.ip_address})</span>
                              </div>
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    )}
                  />
                )}
              </div>

              {/* Storage pool (optional, once a node is chosen) */}
              {watchedValues.nodeId && (
                <div className="space-y-2">
                  <label htmlFor="storagePoolId" className="text-sm font-medium">
                    Storage pool <span className="text-muted-foreground">(optional: the plan&apos;s storage tier, else the node&apos;s primary pool)</span>
                  </label>
                  <select id="storagePoolId" {...register("storagePoolId")}
                    className="h-12 w-full rounded-md border border-input bg-background px-3 text-sm focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2">
                    <option value="">Automatic</option>
                    {(storagePools ?? []).filter((p) => p.node_id === watchedValues.nodeId && p.status === "online").map((p) => (
                      <option key={p.id} value={p.id}>
                        {p.name}{p.type === "rbd" ? " (Ceph RBD)" : ""}{p.tier ? ` (${p.tier})` : ""}, {Math.floor(p.available_space / 1073741824)} GB free
                      </option>
                    ))}
                  </select>
                </div>
              )}
            </div>
          )}

          {/* Step 2: Resources */}
          {currentStep === 2 && (
            <div className={`space-y-6 animate-in fade-in ${slideIn} duration-300`}>
              <div className="flex items-center gap-3 mb-6">
                <div className="w-10 h-10 bg-muted text-foreground flex items-center justify-center rounded-md border">
                  <Cpu className="w-5 h-5" />
                </div>
                <div>
                  <h2 className="text-xl font-semibold">Resource Allocation</h2>
                  <p className="text-sm text-muted-foreground">Select CPU, RAM, and disk size</p>
                </div>
              </div>

              {/* Plan (flavor) selector — auto-fills the sliders below */}
              {plans.length > 0 && (
                <div className="space-y-2">
                  <label htmlFor="planId" className="text-sm font-medium">
                    Plan <span className="text-muted-foreground">(optional)</span>
                  </label>
                  <Select
                    value={watchedValues.planId || "custom"}
                    onValueChange={(val) => {
                      if (val === "custom") {
                        setValue("planId", "")
                        return
                      }
                      setValue("planId", val)
                      const p = plans.find((pl) => pl.id === val)
                      if (p) {
                        setValue("cpuCores", p.cpu, { shouldValidate: true })
                        setValue("ramGB", Math.max(1, Math.round(p.ram / 1024)), { shouldValidate: true })
                        setValue("diskGB", p.disk, { shouldValidate: true })
                      }
                    }}
                  >
                    <SelectTrigger id="planId" className="h-12">
                      <SelectValue placeholder="Custom (use sliders)" />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="custom">Custom (use sliders)</SelectItem>
                      {plans.map((p) => (
                        <SelectItem key={p.id} value={p.id}>
                          <span>{p.name}</span>
                          <span className="text-muted-foreground text-sm ml-2">
                            ({p.cpu} vCPU · {Math.round(p.ram / 1024)} GB · {p.disk} GB{planPrice(p) ? ` · ${planPrice(p)}` : ""})
                          </span>
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  <p className="text-xs text-muted-foreground">Pick a plan to auto-fill resources, or choose Custom. Changing a slider switches back to Custom.</p>
                </div>
              )}
              {plansError && <LoadError what="plans" onRetry={() => refetchPlans()} />}

              {/* CPU Cores */}
              <div className="space-y-3">
                <div className="flex items-center justify-between">
                  <label htmlFor="cpuCores" className="text-sm font-medium">CPU Cores</label>
                  <span className="text-2xl font-semibold">{watchedValues.cpuCores}</span>
                </div>
                <Controller
                  name="cpuCores"
                  control={control}
                  render={({ field: { onChange, value } }) => (
                    <div className="relative">
                      <input
                        id="cpuCores"
                        type="range"
                        min={1}
                        max={64}
                        value={value}
                        onChange={(e) => {
                          onChange(Number(e.target.value))
                          if (watchedValues.planId) setValue("planId", "")
                        }}
                        className="w-full h-2 appearance-none rounded-full bg-muted cursor-pointer"
                        style={{
                          background: `linear-gradient(to right, hsl(var(--primary)) 0%, hsl(var(--primary)) ${(value / 64) * 100}%, hsl(var(--muted)) ${(value / 64) * 100}%, hsl(var(--muted)) 100%)`
                        }}
                      />
                      <style jsx>{`
                        input[type="range"]::-webkit-slider-thumb {
                          -webkit-appearance: none;
                          width: 18px;
                          height: 18px;
                          border-radius: 9999px;
                          background: hsl(var(--primary));
                          border: 2px solid hsl(var(--background));
                          cursor: pointer;
                          box-shadow: 0 1px 2px 0 rgb(0 0 0 / 0.1);
                        }
                        input[type="range"]::-moz-range-thumb {
                          width: 18px;
                          height: 18px;
                          border-radius: 9999px;
                          background: hsl(var(--primary));
                          border: 2px solid hsl(var(--background));
                          cursor: pointer;
                          box-shadow: 0 1px 2px 0 rgb(0 0 0 / 0.1);
                        }
                      `}</style>
                    </div>
                  )}
                />
                <div className="flex justify-between text-xs text-muted-foreground">
                  <span>1</span>
                  <span>64</span>
                </div>
              </div>

              {/* RAM */}
              <div className="space-y-3">
                <div className="flex items-center justify-between">
                  <label htmlFor="ramGB" className="text-sm font-medium">RAM (GB)</label>
                  <span className="text-2xl font-semibold">{watchedValues.ramGB} GB</span>
                </div>
                <Controller
                  name="ramGB"
                  control={control}
                  render={({ field: { onChange, value } }) => (
                    <div className="relative">
                      <input
                        id="ramGB"
                        type="range"
                        min={1}
                        max={512}
                        value={value}
                        onChange={(e) => {
                          onChange(Number(e.target.value))
                          if (watchedValues.planId) setValue("planId", "")
                        }}
                        className="w-full h-2 appearance-none rounded-full bg-muted cursor-pointer"
                        style={{
                          background: `linear-gradient(to right, hsl(var(--primary)) 0%, hsl(var(--primary)) ${(value / 512) * 100}%, hsl(var(--muted)) ${(value / 512) * 100}%, hsl(var(--muted)) 100%)`
                        }}
                      />
                    </div>
                  )}
                />
                <div className="flex justify-between text-xs text-muted-foreground">
                  <span>1 GB</span>
                  <span>512 GB</span>
                </div>
              </div>

              {/* Disk */}
              <div className="space-y-3">
                <div className="flex items-center justify-between">
                  <label htmlFor="diskGB" className="text-sm font-medium">Disk (GB)</label>
                  <span className="text-2xl font-semibold">{watchedValues.diskGB} GB</span>
                </div>
                <Controller
                  name="diskGB"
                  control={control}
                  render={({ field: { onChange, value } }) => (
                    <div className="relative">
                      <input
                        id="diskGB"
                        type="range"
                        min={10}
                        max={2000}
                        step={10}
                        value={value}
                        onChange={(e) => {
                          onChange(Number(e.target.value))
                          if (watchedValues.planId) setValue("planId", "")
                        }}
                        className="w-full h-2 appearance-none rounded-full bg-muted cursor-pointer"
                        style={{
                          background: `linear-gradient(to right, hsl(var(--primary)) 0%, hsl(var(--primary)) ${(value / 2000) * 100}%, hsl(var(--muted)) ${(value / 2000) * 100}%, hsl(var(--muted)) 100%)`
                        }}
                      />
                    </div>
                  )}
                />
                <div className="flex justify-between text-xs text-muted-foreground">
                  <span>10 GB</span>
                  <span>2 TB</span>
                </div>
              </div>

              {/* CPU Model */}
              <div className="space-y-2">
                <label htmlFor="cpuModel" className="text-sm font-medium">CPU Model</label>
                <select
                  id="cpuModel"
                  {...register("cpuModel")}
                  className="w-full h-10 px-3 rounded-md border border-input bg-background text-sm"
                >
                  <option value="">Default — the node&apos;s own CPU (host passthrough)</option>
                  <option value="host-passthrough">Host passthrough (the node&apos;s own CPU)</option>
                  <option value="host-model">Host model (near-host features, moves live between similar CPUs)</option>
                  <option value="qemu64">qemu64 (generic)</option>
                  <option value="Haswell-noTSX">Haswell-noTSX (Intel baseline)</option>
                  <option value="EPYC">EPYC (AMD baseline)</option>
                </select>
                <p className="text-xs text-muted-foreground">
                  The node&apos;s own CPU is fastest and runs modern software; such a VM moves live only to a node with the
                  same CPU, and offline to any node. A named model moves live wherever the destination supports it.
                </p>
              </div>

              {/* Recipe selector (fills the script below from a saved recipe) */}
              {recipes.length > 0 && !notLinux && (
                <div className="space-y-2">
                  <label htmlFor="recipeId" className="text-sm font-medium">Recipe (optional)</label>
                  <select
                    id="recipeId"
                    value={selectedRecipeId}
                    onChange={(e) => {
                      const id = e.target.value
                      setSelectedRecipeId(id)
                      const r = recipes.find((x) => x.id === id)
                      if (r) setValue("userData", r.script)
                    }}
                    className="w-full h-10 px-3 rounded-md border border-input bg-background text-sm"
                  >
                    <option value="">None — write a script below</option>
                    {recipes.map((r) => (
                      <option key={r.id} value={r.id}>{r.name}</option>
                    ))}
                  </select>
                  <p className="text-xs text-muted-foreground">
                    Pick a saved recipe to fill the script below (still editable). Manage them in Settings → Recipes.
                  </p>
                </div>
              )}

              {/* Startup script / recipe */}
              <div className="space-y-2" hidden={notLinux}>
                <label htmlFor="userData" className="text-sm font-medium">Startup Script (optional)</label>
                <textarea
                  id="userData"
                  {...register("userData")}
                  rows={5}
                  placeholder={"#!/bin/bash\napt-get update && apt-get install -y nginx"}
                  className="w-full rounded-md border border-input bg-background p-3 font-mono text-xs resize-y focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2"
                />
                <p className="text-xs text-muted-foreground">
                  Runs once on first boot via cloud-init (first-boot recipe). Requires a cloud-init image. Plain shell script or cloud-config.
                </p>
              </div>

              {/* Resource Summary */}
              <div className="bg-muted border rounded-md p-4 mt-6">
                <p className="text-xs font-medium mb-2">Selected Resources</p>
                <div className="flex items-center gap-6">
                  <div className="flex items-center gap-2">
                    <Cpu className="w-5 h-5" />
                    <span className="font-medium">{watchedValues.cpuCores} vCPU</span>
                  </div>
                  <div className="flex items-center gap-2">
                    <HardDrive className="w-5 h-5" />
                    <span className="font-medium">{watchedValues.ramGB} GB RAM</span>
                  </div>
                  <div className="flex items-center gap-2">
                    <HardDrive className="w-5 h-5" />
                    <span className="font-medium">{watchedValues.diskGB} GB Disk</span>
                  </div>
                </div>
              </div>
            </div>
          )}

          {/* Step 3: OS Template */}
          {currentStep === 3 && (
            <div className={`space-y-6 animate-in fade-in ${slideIn} duration-300`}>
              <div className="flex items-center gap-3 mb-6">
                <div className="w-10 h-10 bg-muted text-foreground flex items-center justify-center rounded-md border">
                  <HardDrive className="w-5 h-5" />
                </div>
                <div>
                  <h2 className="text-xl font-semibold">{sourceImageId ? "Source Image" : "Select OS Template"}</h2>
                  <p className="text-sm text-muted-foreground">
                    {sourceImageId ? "The VM's disk will be cloned from a saved image" : "Choose an operating system for your VM"}
                  </p>
                </div>
              </div>

              {sourceImageId ? (
                <div className="flex items-center gap-3 rounded-lg border border-primary/50 bg-primary/5 p-4">
                  <Layers className="w-5 h-5 text-primary shrink-0" />
                  <div className="text-sm">
                    <p className="font-medium">
                      Creating from image: <span className="font-semibold">{sourceImage?.name ?? sourceImageId}</span>
                    </p>
                    <p className="text-xs text-muted-foreground mt-0.5">
                      No OS template needed — the OS is derived from the image.
                    </p>
                  </div>
                </div>
              ) : templatesLoading ? (
                <div className="grid grid-cols-2 md:grid-cols-3 gap-4">
                  {[1, 2, 3, 4, 5, 6].map(i => (
                    <Skeleton key={i} className="h-28 w-full" />
                  ))}
                </div>
              ) : templatesError ? (
                <LoadError what="templates" onRetry={() => refetchTemplates()} />
              ) : installableTemplates.length === 0 ? (
                <div className="p-8 text-center border">
                  <HardDrive className="w-10 h-10 mx-auto text-muted-foreground mb-3" />
                  <p className="text-muted-foreground font-medium text-sm">No installable OS templates</p>
                  <p className="text-muted-foreground text-xs mt-1">
                    {templates.length === 0
                      ? "Create an OS template first on the Templates page."
                      : "Your templates are import placeholders with no base image. Add a real template (with an image URL) on the Templates page."}
                  </p>
                </div>
              ) : (
                <div className="grid grid-cols-2 md:grid-cols-3 gap-4">
                  {installableTemplates.map((template) => {
                    const isSelected = watchedValues.templateId === template.id
                    
                    return (
                      <button
                        key={template.id}
                        type="button"
                        onClick={() => setValue("templateId", template.id, { shouldValidate: true })}
                        aria-pressed={isSelected}
                        className={`
                          relative p-4 rounded-lg border text-left transition-all duration-200 active:scale-[0.98]
                          ${isSelected
                            ? "border-primary ring-1 ring-primary bg-primary/5"
                            : "bg-card hover:bg-muted/50 hover:border-foreground/20"
                          }
                        `}
                      >
                        {isSelected && (
                          <div className="absolute top-2 right-2 w-6 h-6 rounded-full bg-primary text-primary-foreground flex items-center justify-center">
                            <Check className="w-4 h-4" aria-hidden="true" />
                          </div>
                        )}
                        
                        <div className="mb-2 flex justify-center"><OSIcon name={template.name} className="w-10 h-10" /></div>
                        <p className="font-semibold text-sm leading-tight">{template.name}</p>
                        <p className="text-xs text-muted-foreground mt-1">v{template.version}</p>
                        {template.kind === "iso" && <p className="text-xs font-medium mt-1">Install from ISO</p>}
                        {template.description && (
                          <span className="inline-block mt-2 px-2 py-0.5 rounded-md bg-muted text-muted-foreground text-xs font-medium">
                            {template.description}
                          </span>
                        )}
                      </button>
                    )
                  })}
                </div>
              )}

              {errors.templateId && (
                <p className="text-sm font-medium text-destructive flex items-center gap-1">
                  <AlertCircle className="w-4 h-4" />
                  {errors.templateId.message}
                </p>
              )}

              {installsFromISO && (
                <div className="border-t pt-5 space-y-3 text-sm text-muted-foreground">
                  <p>
                    The VM starts with an empty disk and this ISO in its first CD drive, which boots first. Open its
                    console to install the system; nothing is set up for you, so no password is generated. Unmount the
                    ISO once the install is done.
                  </p>
                  {isWindows && (
                    <label className="flex items-start gap-2 text-foreground">
                      <input type="checkbox" className="mt-1" checked={driversISO} onChange={(e) => setDriversISO(e.target.checked)} />
                      <span>Put the Windows drivers disc in the second drive (chosen on the ISOs page), so the installer finds the virtio disk.</span>
                    </label>
                  )}
                </div>
              )}
              {isWindows && !installsFromISO && (
                <p className="border-t pt-5 text-sm text-muted-foreground">
                  Windows gets its name, address and a generated Administrator password on first start, which takes
                  about ten minutes. SSH keys and start-up scripts are for Linux images and are not used. It needs at
                  least 2 GB of memory and a 32 GB disk, and comes without a licence: its owner activates it with their own key.
                </p>
              )}
              {isRouter && (
                <p className="border-t pt-5 text-sm text-muted-foreground">
                  The router gets its address, name and a generated admin password before it first starts.
                  SSH keys and start-up scripts are for Linux images and are not used. It runs on MikroTik&apos;s free
                  licence (1 Mbps of upload per interface) until its owner adds their own.
                </p>
              )}

              {/* SSH keys — injected into the new guest's root account */}
              <div className="border-t pt-5" hidden={notLinux}>
                <h3 className="font-semibold text-sm mb-1">SSH Keys</h3>
                <p className="text-xs text-muted-foreground mb-3">Injected into the new VM&apos;s root account for key-based login. Select saved keys and/or paste one below.</p>

                {!!sshKeys?.length && (
                  <div className="space-y-2 mb-4">
                    {sshKeys.map((k) => (
                      <label key={k.id} className="flex items-center gap-3 p-3 border cursor-pointer">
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
                          className="w-4 h-4"
                        />
                        <span className="font-medium">{k.name}</span>
                        <span className="text-xs font-mono text-muted-foreground truncate">{k.fingerprint}</span>
                      </label>
                    ))}
                  </div>
                )}

                <label className="block text-xs font-semibold text-muted-foreground mb-1">Paste a public key (optional)</label>
                <textarea
                  value={pastedKeys}
                  onChange={(e) => setPastedKeys(e.target.value)}
                  placeholder="ssh-ed25519 AAAA… user@host&#10;(one key per line)"
                  rows={3}
                  className="w-full px-3 py-2 rounded-md border border-input bg-background font-mono text-sm placeholder:text-muted-foreground"
                />
                {!sshKeys?.length && !pastedKeyList.length && (
                  <p className="text-xs text-muted-foreground mt-1">No key selected. The VM is reached with its root password, which is shown once after creation.</p>
                )}
              </div>
            </div>
          )}

          {/* Step 4: Network */}
          {currentStep === 4 && (
            <div className={`space-y-6 animate-in fade-in ${slideIn} duration-300`}>
              <div className="flex items-center gap-3 mb-6">
                <div className="w-10 h-10 bg-muted text-foreground flex items-center justify-center rounded-md border">
                  <Network className="w-5 h-5" />
                </div>
                <div>
                  <h2 className="text-xl font-semibold">Network Configuration</h2>
                  <p className="text-sm text-muted-foreground">IP allocation, bandwidth, and VLAN</p>
                </div>
              </div>

              <div className="bg-muted border rounded-md p-4 mb-4">
                <p className="text-xs font-medium text-muted-foreground flex items-center gap-2">
                  <AlertCircle className="w-4 h-4" />
                  Note: The IP is allocated from the pool at creation; bandwidth and VLAN apply when the VM boots
                </p>
              </div>

              {/* Private network / VPC */}
              {managedNets && managedNets.some((n) => n.type === "isolated" || n.type === "nat") && (
                <div className="space-y-2 mb-4">
                  <label htmlFor="managedNetworkId" className="text-sm font-medium">
                    Private Network / VPC <span className="text-muted-foreground">(optional)</span>
                  </label>
                  <select
                    id="managedNetworkId"
                    {...register("managedNetworkId")}
                    className="w-full h-10 px-3 rounded-md border border-input bg-background text-sm"
                  >
                    <option value="">None — public network</option>
                    {managedNets
                      .filter((n) => n.type === "isolated" || n.type === "nat")
                      .map((n) => (
                        <option key={n.id} value={n.id}>{n.name} ({n.type})</option>
                      ))}
                  </select>
                  <p className="text-xs text-muted-foreground">
                    Attach the VM&apos;s NIC to a private/isolated network instead of the public bridge.
                  </p>
                </div>
              )}

              {/* IP Pool Selection */}
              <div className="space-y-2">
                <label htmlFor="ipPoolId" className="text-sm font-medium">
                  IP Pool <span className="text-muted-foreground">(optional — DHCP if empty)</span>
                </label>
                {poolsLoading ? (
                  <Skeleton className="h-12 w-full" />
                ) : poolsError ? (
                  <LoadError what="IP pools" onRetry={() => refetchPools()} />
                ) : availablePools.length === 0 ? (
                  <div className="p-4 border rounded-md bg-muted text-sm text-muted-foreground font-medium">
                    {pools.length === 0
                      ? "No IP pools configured — the VM will use DHCP. Create pools under the IP Pools page to assign managed addresses."
                      : "No IP pools are assigned to the selected node — the VM will use DHCP. Assign a pool to this node under the IP Pools page."}
                  </div>
                ) : (
                  <Controller
                    name="ipPoolId"
                    control={control}
                    render={({ field }) => (
                      <Select onValueChange={field.onChange} value={field.value}>
                        <SelectTrigger id="ipPoolId" className="h-12">
                          <SelectValue placeholder="DHCP (no pool)" />
                        </SelectTrigger>
                        <SelectContent>
                          {availablePools.map((pool) => (
                            <SelectItem key={pool.id} value={pool.id}>
                              <div className="flex items-center gap-2">
                                <Network className="w-4 h-4" />
                                <span>{pool.name}</span>
                                {pool.cidr && (
                                  <span className="text-muted-foreground text-sm">({pool.cidr})</span>
                                )}
                                {vpcOfPool(pool, vpcs ?? []) && (
                                  <span className="text-muted-foreground text-sm">private network {vpcOfPool(pool, vpcs ?? [])?.name}</span>
                                )}
                              </div>
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    )}
                  />
                )}
                <p className="text-xs text-muted-foreground">
                  Selecting a pool assigns the next available address automatically. A private network&apos;s pool is
                  offered on its own node and on every node it reaches through the private network overlay.
                </p>
              </div>

              {/* Specific IP within the pool (optional) */}
              <div className="space-y-2">
                <label htmlFor="ipAddress" className="text-sm font-medium">
                  Specific IP <span className="text-muted-foreground">(optional)</span>
                </label>
                <Input
                  id="ipAddress"
                  {...register("ipAddress")}
                  placeholder={watchedValues.ipPoolId ? "e.g., 192.168.1.100" : "Select an IP pool first"}
                  disabled={!watchedValues.ipPoolId}
                  className={`h-12 ${errors.ipAddress ? "border-danger ring-2 ring-danger/30" : ""} ${!watchedValues.ipPoolId ? "opacity-50 cursor-not-allowed" : ""}`}
                />
                {errors.ipAddress && (
                  <p className="text-sm font-medium text-destructive flex items-center gap-1">
                    <AlertCircle className="w-4 h-4" />
                    {errors.ipAddress.message}
                  </p>
                )}
                <p className="text-xs text-muted-foreground">
                  Leave blank to auto-allocate the next free IP from the selected pool.
                </p>
              </div>

              {/* Routed IPv6 (optional): a /64 per VM from a delegating pool */}
              {availableV6Pools.length > 0 && (
                <div className="space-y-2">
                  <label htmlFor="ipv6PoolId" className="text-sm font-medium">
                    IPv6 Pool <span className="text-muted-foreground">(optional — routes a /64 to the VM)</span>
                  </label>
                  <Controller
                    name="ipv6PoolId"
                    control={control}
                    render={({ field }) => (
                      <Select onValueChange={field.onChange} value={field.value} disabled={!watchedValues.ipPoolId}>
                        <SelectTrigger id="ipv6PoolId" className="h-12">
                          <SelectValue placeholder={watchedValues.ipPoolId ? "No IPv6" : "Select an IP pool first"} />
                        </SelectTrigger>
                        <SelectContent>
                          {availableV6Pools.map((pool) => (
                            <SelectItem key={pool.id} value={pool.id}>
                              <div className="flex items-center gap-2">
                                <Network className="w-4 h-4" />
                                <span>{pool.name}</span>
                                <span className="text-muted-foreground text-sm">({pool.cidr} → /{pool.delegated_prefix_len} per VM)</span>
                              </div>
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    )}
                  />
                  <p className="text-xs text-muted-foreground">
                    The guest gets the prefix&apos;s ::1 with fe80::1 as gateway; it needs an IPv4 pool to ride on.
                  </p>
                </div>
              )}

              {/* Bandwidth */}
              <div className="space-y-3">
                <label htmlFor="bandwidthMbps" className="text-sm font-medium">Bandwidth limit</label>
                {/* Common speeds as one-click choices plus an exact box. A slider
                    over 1 to 10000 could not land on 100 or 1000 by mouse. */}
                <Controller
                  name="bandwidthMbps"
                  control={control}
                  render={({ field: { onChange, value } }) => (
                    <div className="flex flex-wrap items-center gap-2">
                      {BANDWIDTH_PRESETS.map((p) => (
                        <button
                          key={p.mbps}
                          type="button"
                          aria-pressed={value === p.mbps}
                          onClick={() => onChange(p.mbps)}
                          className={`h-10 rounded-md border px-3 text-sm font-medium transition-[color,background-color,border-color,transform] duration-150 active:scale-[0.97] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 ${
                            value === p.mbps
                              ? "border-primary bg-primary text-primary-foreground"
                              : "bg-background hover:bg-muted"
                          }`}
                        >
                          {p.label}
                        </button>
                      ))}
                      <div className="relative ml-auto w-40">
                        <Input
                          id="bandwidthMbps"
                          type="number"
                          inputMode="numeric"
                          min={1}
                          max={10000}
                          step={1}
                          value={Number.isFinite(value) ? value : ""}
                          onChange={(e) => onChange(e.target.value === "" ? NaN : Number(e.target.value))}
                          aria-invalid={!!errors.bandwidthMbps}
                          aria-describedby="bandwidthMbps-help"
                          className="h-10 pr-14"
                        />
                        <span className="pointer-events-none absolute right-3 top-1/2 -translate-y-1/2 text-sm text-muted-foreground">Mbps</span>
                      </div>
                    </div>
                  )}
                />
                {errors.bandwidthMbps ? (
                  <p id="bandwidthMbps-help" role="alert" className="text-xs font-medium text-destructive">
                    {errors.bandwidthMbps.message || "Enter a speed from 1 to 10000 Mbps"}
                  </p>
                ) : (
                  <p id="bandwidthMbps-help" className="text-xs text-muted-foreground">
                    Pick a common speed or type an exact value from 1 to 10000 Mbps.
                  </p>
                )}
              </div>

              {/* VLAN ID (optional text input) */}
              <div className="space-y-2">
                <label htmlFor="vlanId" className="text-sm font-medium">
                  VLAN ID <span className="text-muted-foreground">(optional)</span>
                </label>
                <Input
                  id="vlanId"
                  type="number"
                  min={1}
                  max={4094}
                  step={1}
                  inputMode="numeric"
                  {...register("vlanId")}
                  placeholder="1 to 4094"
                  className={`h-12 ${errors.vlanId ? "border-danger ring-2 ring-danger/30" : ""}`}
                />
                {errors.vlanId && (
                  <p className="text-sm font-medium text-destructive flex items-center gap-1">
                    <AlertCircle className="w-4 h-4" aria-hidden="true" />
                    {errors.vlanId.message}
                  </p>
                )}
                <p className="text-xs text-muted-foreground">
                  Enter a VLAN ID to assign this VM to a specific network segment
                </p>
              </div>

              <div className="space-y-2">
                <label htmlFor="macAddress" className="text-sm font-medium">
                  MAC address <span className="text-muted-foreground">(optional)</span>
                </label>
                <Input id="macAddress" {...register("macAddress")} placeholder="Worked out from the VM" className={`h-12 font-mono ${errors.macAddress ? "border-danger ring-2 ring-danger/30" : ""}`} />
                {errors.macAddress && (
                  <p className="text-sm font-medium text-destructive flex items-center gap-1">
                    <AlertCircle className="w-4 h-4" aria-hidden="true" />
                    {errors.macAddress.message}
                  </p>
                )}
                <p className="text-xs text-muted-foreground">
                  For a licence or an import tied to a MAC. Unicast and not used by another card; it stays through reinstalls and moves.
                </p>
              </div>

              {/* Network Preview */}
              <div className="bg-muted border rounded-md p-4">
                <div className="flex items-center gap-2 mb-2">
                  <Network className="w-5 h-5" />
                  <p className="text-xs font-medium">Network Settings Preview</p>
                </div>
                <div className="grid grid-cols-2 gap-4 text-sm">
                  <div>
                    <span className="text-muted-foreground">IP Pool:</span>
                    <span className="ml-2 font-medium">{getSelectedPool()?.name || "DHCP"}</span>
                  </div>
                  <div>
                    <span className="text-muted-foreground">IP Address:</span>
                    <span className="ml-2 font-medium">
                      {getSelectedPool() ? (watchedValues.ipAddress || "Auto (next free)") : "Auto (DHCP)"}
                    </span>
                  </div>
                  <div>
                    <span className="text-muted-foreground">Bandwidth:</span>
                    <span className="ml-2 font-medium">{watchedValues.bandwidthMbps} Mbps</span>
                  </div>
                  <div>
                    <span className="text-muted-foreground">VLAN:</span>
                    <span className="ml-2 font-medium">
                      {watchedValues.vlanId || "None"}
                    </span>
                  </div>
                </div>
              </div>
            </div>
          )}

          {/* Step 5: Review */}
          {currentStep === 5 && (
            <div className={`space-y-6 animate-in fade-in ${slideIn} duration-300`}>
              <div className="flex items-center gap-3 mb-6">
                <div className="w-10 h-10 bg-muted text-foreground flex items-center justify-center rounded-md border">
                  <CheckCircle2 className="w-5 h-5" />
                </div>
                <div>
                  <h2 className="text-xl font-semibold">Review & Create</h2>
                  <p className="text-sm text-muted-foreground">Confirm your VM configuration before creating</p>
                </div>
              </div>

              {/* Summary Cards */}
              <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
                {/* Basic Info */}
                <div className="bg-muted border rounded-md p-4">
                  <p className="text-xs font-medium mb-3 flex items-center gap-2">
                    <Server className="w-4 h-4" /> Basic Information
                  </p>
                  <div className="space-y-2 text-sm">
                    <div className="flex justify-between">
                      <span className="text-muted-foreground">Hostname:</span>
                      <span className="font-medium">{watchedValues.hostname}</span>
                    </div>
                    {watchedValues.userId && selectedUser && (
                      <div className="flex justify-between">
                        <span className="text-muted-foreground">Assigned To:</span>
                        <span className="font-medium">{selectedUser.email}</span>
                      </div>
                    )}
                    <div className="flex justify-between">
                      <span className="text-muted-foreground">Node:</span>
                      <span className="font-medium">{getSelectedNode()?.name || "Auto-select"}</span>
                    </div>
                  </div>
                </div>

                {/* Resources */}
                <div className="bg-muted border rounded-md p-4">
                  <p className="text-xs font-medium mb-3 flex items-center gap-2">
                    <Cpu className="w-4 h-4" /> Resources
                  </p>
                  <div className="space-y-2 text-sm">
                    <div className="flex justify-between">
                      <span className="text-muted-foreground">CPU:</span>
                      <span className="font-medium">{watchedValues.cpuCores} vCPU</span>
                    </div>
                    <div className="flex justify-between">
                      <span className="text-muted-foreground">RAM:</span>
                      <span className="font-medium">{watchedValues.ramGB} GB</span>
                    </div>
                    <div className="flex justify-between">
                      <span className="text-muted-foreground">Disk:</span>
                      <span className="font-medium">{watchedValues.diskGB} GB</span>
                    </div>
                  </div>
                </div>

                {/* OS Template */}
                <div className="bg-muted border rounded-md p-4">
                  <p className="text-xs font-medium mb-3 flex items-center gap-2">
                    <HardDrive className="w-4 h-4" /> {sourceImageId ? "Source Image" : "OS Template"}
                  </p>
                  {sourceImageId && (
                    <div className="flex items-center gap-3">
                      <Layers className="w-8 h-8 text-primary" />
                      <div>
                        <p className="font-medium">{sourceImage?.name ?? sourceImageId}</p>
                        <p className="text-sm text-muted-foreground">Disk cloned from image</p>
                      </div>
                    </div>
                  )}
                  {!sourceImageId && getSelectedTemplate() && (
                    <div className="flex items-center gap-3">
                      <OSIcon name={getSelectedTemplate()!.name} className="w-8 h-8" />
                      <div>
                        <p className="font-medium">{getSelectedTemplate()?.name}</p>
                        <p className="text-sm text-muted-foreground">v{getSelectedTemplate()?.version}</p>
                      </div>
                    </div>
                  )}
                </div>

                {/* Network */}
                <div className="bg-muted border rounded-md p-4">
                  <p className="text-xs font-medium mb-3 flex items-center gap-2">
                    <Network className="w-4 h-4" /> Network
                  </p>
                  <div className="space-y-2 text-sm">
                    <div className="flex justify-between">
                      <span className="text-muted-foreground">IP Pool:</span>
                      <span className="font-medium">{getSelectedPool()?.name || "DHCP"}</span>
                    </div>
                    <div className="flex justify-between">
                      <span className="text-muted-foreground">IP Address:</span>
                      <span className="font-medium">
                        {getSelectedPool() ? (watchedValues.ipAddress || "Auto (next free)") : "Auto (DHCP)"}
                      </span>
                    </div>
                    <div className="flex justify-between">
                      <span className="text-muted-foreground">Bandwidth:</span>
                      <span className="font-medium">{watchedValues.bandwidthMbps} Mbps</span>
                    </div>
                    <div className="flex justify-between">
                      <span className="text-muted-foreground">VLAN:</span>
                      <span className="font-medium">{watchedValues.vlanId || "None"}</span>
                    </div>
                  </div>
                  <p className="text-[10px] text-muted-foreground mt-2 italic">
                    Network settings are provisioned together with the VM
                  </p>
                </div>
              </div>

              {/* Error Message */}
              {submitError && (
                <div className="rounded-md border border-red-200 bg-red-50 p-4 flex items-center gap-2 dark:bg-red-950 dark:border-red-900">
                  <AlertCircle className="w-5 h-5 text-destructive" />
                  <p className="text-sm font-medium text-destructive">{submitError}</p>
                </div>
              )}
            </div>
          )}

          {/* Navigation Buttons */}
          <div className="flex items-center justify-between mt-8 pt-6 border-t">
            <Button
              type="button"
              variant="ghost"
              onClick={handleBack}
              disabled={currentStep === 1 || createVM.isPending}
              className="gap-2"
            >
              <ChevronLeft className="w-4 h-4" />
              Previous
            </Button>

            {currentStep < 5 ? (
              <Button
                type="button"
                onClick={handleNext}
                className="gap-2"
              >
                Next
                <ChevronRight className="w-4 h-4" />
              </Button>
            ) : (
              <Button
                type="button"
                variant="success"
                onClick={handleSubmit(onSubmit, onInvalid)}
                disabled={createVM.isPending}
                className="gap-2"
              >
                {createVM.isPending ? (
                  <>
                    <Loader2 className="w-4 h-4 animate-spin" />
                    Creating VM...
                  </>
                ) : (
                  <>
                    <CheckCircle2 className="w-4 h-4" />
                    Create VM
                  </>
                )}
              </Button>
            )}
          </div>
        </div>
      </form>
    </div>
  )
}
