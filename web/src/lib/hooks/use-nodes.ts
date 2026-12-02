import {
  useQuery,
  useMutation,
  useQueryClient,
  UseQueryOptions,
} from '@tanstack/react-query'
import { api } from '@/lib/api-client'
import type {
  Node,
  NodeMetrics,
  NodeMetricSample,
  CreateNodeRequest,
  UpdateNodeRequest,
  NodePreflight,
  NodeInstallCommand,
  NodeVLANBridges,
  Overlay,
} from '@/types'

export function useNodes(enabled = true) {
  return useQuery<Node[]>({
    queryKey: ['nodes', 'list'],
    queryFn: async () => {
      const response = await api.get<Node[]>('/api/v1/nodes')
      return response.data.data
    },
    enabled,
  })
}

export function useNode(id: string, options?: UseQueryOptions<Node>) {
  return useQuery<Node>({
    queryKey: ['nodes', 'detail', id],
    queryFn: async () => {
      const response = await api.get<Node>(`/api/v1/nodes/${id}`)
      return response.data.data
    },
    enabled: !!id,
    ...options,
  })
}

export function useNodeMetrics(id: string) {
  return useQuery<NodeMetrics>({
    queryKey: ['nodes', 'metrics', id],
    queryFn: async () => {
      const response = await api.get<NodeMetrics>(`/api/v1/nodes/${id}/metrics`)
      return response.data.data
    },
    enabled: !!id,
    refetchInterval: 10000,
  })
}

// useNodeMetricsHistory returns persisted samples for the trailing `minutes` window.
export function useNodeMetricsHistory(id: string, minutes = 60) {
  return useQuery<NodeMetricSample[]>({
    queryKey: ['nodes', 'metrics-history', id, minutes],
    queryFn: async () => {
      // 360 points fills a chart at any width; the server averages longer windows down to it.
      const response = await api.get<NodeMetricSample[]>(`/api/v1/nodes/${id}/metrics/history`, {
        params: { minutes, limit: 360 },
      })
      return response.data.data
    },
    enabled: !!id,
    refetchInterval: 30000,
  })
}

export function useCreateNode() {
  const queryClient = useQueryClient()

  return useMutation<Node, Error, CreateNodeRequest>({
    mutationFn: async (data) => {
      const response = await api.post<Node>('/api/v1/nodes', data)
      return response.data.data
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['nodes', 'list'] })
    },
  })
}

export function useUpdateNode(id: string) {
  const queryClient = useQueryClient()

  return useMutation<Node, Error, UpdateNodeRequest>({
    mutationFn: async (data) => {
      const response = await api.put<Node>(`/api/v1/nodes/${id}`, data)
      return response.data.data
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['nodes', 'detail', id] })
      queryClient.invalidateQueries({ queryKey: ['nodes', 'list'] })
    },
  })
}

export function useDeleteNode() {
  const queryClient = useQueryClient()

  return useMutation<void, Error, string>({
    mutationFn: async (id) => {
      await api.delete(`/api/v1/nodes/${id}`)
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['nodes', 'list'] })
    },
  })
}

export function useNodePreflight(id: string) {
  return useQuery<NodePreflight>({
    queryKey: ['nodes', 'preflight', id],
    queryFn: async () => {
      const response = await api.get<NodePreflight>(`/api/v1/nodes/${id}/preflight`)
      return response.data.data
    },
    enabled: !!id,
  })
}

// Asks the node to check its host now; the answer replaces the stored report.
export function useRunNodePreflight(id: string) {
  const queryClient = useQueryClient()
  return useMutation<NodePreflight, Error>({
    mutationFn: async () => {
      const response = await api.post<NodePreflight>(`/api/v1/nodes/${id}/preflight`)
      return response.data.data
    },
    onSuccess: (data) => {
      queryClient.setQueryData(['nodes', 'preflight', id], data)
    },
  })
}

// Creates a node's single-use install command. Any earlier one stops working.
export function useCreateInstallCommand() {
  return useMutation<NodeInstallCommand, Error, string>({
    mutationFn: async (nodeId) => {
      const response = await api.post<NodeInstallCommand>(`/api/v1/nodes/${nodeId}/install-command`)
      return response.data.data
    },
  })
}

export function useNodeToken(id: string) {
  return useQuery<{ token: string }>({
    queryKey: ['nodes', 'token', id],
    queryFn: async () => {
      const response = await api.get<{ token: string }>(`/api/v1/nodes/${id}/token`)
      return response.data.data
    },
    enabled: false, // Only fetch on demand
  })
}

export function useRegenerateNodeToken(id: string) {
  const queryClient = useQueryClient()

  return useMutation<{ token: string }, Error>({
    mutationFn: async () => {
      const response = await api.post<{ token: string }>(`/api/v1/nodes/${id}/regenerate-token`)
      return response.data.data
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['nodes', 'token', id] })
    },
  })
}

export interface ScannedVM {
  name: string
  uuid: string
  hostname: string
  cpu: number
  memory_mb: number
  vnc_port: number
  status: string
  disks: { source_file: string; format: string; device: string }[]
  networks: { mac_address: string; bridge: string; model: string; ip_address: string }[]
  xml_path: string
  conflicts?: boolean
  conflict_reason?: string
}

export function useScanVMs(nodeId: string) {
  return useQuery<{ node_id: string; total_found: number; vms: ScannedVM[] }>({
    queryKey: ['nodes', 'scan-vms', nodeId],
    queryFn: async () => {
      const response = await api.get<{ node_id: string; total_found: number; vms: ScannedVM[] }>(`/api/v1/nodes/${nodeId}/import/virtualizor/preview`)
      return response.data.data
    },
    enabled: false, // Only fetch on demand
  })
}

export function useSyncNodeVMs(nodeId: string) {
  return useMutation<{ message: string; data: { total: number; updated: number; unchanged: number; skipped: number; errors: number; results: Array<{ uuid: string; name: string; hostname: string; status: string; message?: string }> } }>({
    mutationFn: async () => {
      const response = await api.post<{ total: number; updated: number; unchanged: number; skipped: number; errors: number; results: Array<{ uuid: string; name: string; hostname: string; status: string; message?: string }> }>(`/api/v1/nodes/${nodeId}/import/sync`)
      return { message: response.data.message || 'Sync completed', data: response.data.data }
    },
  })
}

export function useImportVMs(nodeId: string) {
  return useMutation<{ message: string; success_count: number; skipped_count: number; error_count: number }, Error, { vm_uuids: string[]; user_id: string; os_template_id: string }>({
    mutationFn: async (data) => {
      const response = await api.post<{ message: string; success_count: number; skipped_count: number; error_count: number }>(`/api/v1/nodes/${nodeId}/import/virtualizor`, data)
      return response.data.data
    },
  })
}

/** A node's pool of host cores for dedicated-CPU VMs, and who holds them. */
export interface NodeCPUPool {
  pool: string
  size: number
  used: number
  vms: { id: string; hostname: string; cpus: string }[]
}

const cpuPoolKey = (nodeId: string) => ['nodes', 'dedicated-cpus', nodeId]

export function useNodeCPUPool(nodeId: string) {
  return useQuery<NodeCPUPool>({
    queryKey: cpuPoolKey(nodeId),
    queryFn: async () => (await api.get<NodeCPUPool>(`/api/v1/nodes/${nodeId}/dedicated-cpus`)).data.data,
    enabled: !!nodeId,
  })
}

export function useSetNodeCPUPool(nodeId: string) {
  const queryClient = useQueryClient()
  return useMutation<NodeCPUPool, Error, string>({
    mutationFn: async (pool) => (await api.put<NodeCPUPool>(`/api/v1/nodes/${nodeId}/dedicated-cpus`, { pool })).data.data,
    onSuccess: (data) => queryClient.setQueryData(cpuPoolKey(nodeId), data),
  })
}

// Bridges of a node that carry per-VM VLANs, set here or left to the agent's
// environment.
const vlanKey = (nodeId: string) => ['nodes', 'vlan-bridges', nodeId]

export function useNodeVLANBridges(nodeId: string) {
  return useQuery<NodeVLANBridges>({
    queryKey: vlanKey(nodeId),
    queryFn: async () => (await api.get<NodeVLANBridges>(`/api/v1/nodes/${nodeId}/vlan-bridges`)).data.data,
    enabled: !!nodeId,
  })
}

export function useSetNodeVLANBridges(nodeId: string) {
  const queryClient = useQueryClient()
  return useMutation<NodeVLANBridges, Error, NodeVLANBridges>({
    mutationFn: async (body) => (await api.put<NodeVLANBridges>(`/api/v1/nodes/${nodeId}/vlan-bridges`, body)).data.data,
    onSuccess: (data) => queryClient.setQueryData(vlanKey(nodeId), data),
  })
}

// The private network overlay: the WireGuard mesh between the nodes staff
// enable it on. Every change answers with the whole mesh.
const overlayKey = ['nodes', 'overlay']
// These calls wait on nodes; 180 s is the web proxy's own limit.
const askNodes = { timeout: 180_000 }

export function useOverlay() {
  return useQuery<Overlay>({
    queryKey: overlayKey,
    queryFn: async () => (await api.get<Overlay>('/api/v1/overlay')).data.data,
    refetchInterval: 60_000,
  })
}

export type OverlayChange =
  | { op: 'enable'; nodeId: string; listen_port: number; endpoint: string }
  | { op: 'disable'; nodeId: string; force?: boolean }
  | { op: 'range'; range: string }
  | { op: 'check' }

export function useChangeOverlay() {
  const queryClient = useQueryClient()
  return useMutation<Overlay, Error, OverlayChange>({
    mutationFn: async (c) => {
      const base = '/api/v1/overlay'
      if (c.op === 'enable') return (await api.put<Overlay>(`${base}/nodes/${c.nodeId}`, { listen_port: c.listen_port, endpoint: c.endpoint }, askNodes)).data.data
      if (c.op === 'disable') return (await api.delete<Overlay>(`${base}/nodes/${c.nodeId}${c.force ? '?force=true' : ''}`, askNodes)).data.data
      if (c.op === 'range') return (await api.put<Overlay>(`${base}/settings`, { range: c.range })).data.data
      return (await api.post<Overlay>(`${base}/check`, undefined, askNodes)).data.data
    },
    onSuccess: (data) => queryClient.setQueryData(overlayKey, data),
  })
}
