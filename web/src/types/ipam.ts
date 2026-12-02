export type IPFamily = 'ipv4' | 'ipv6'

export type IPAddressStatus = 'available' | 'reserved' | 'assigned' | 'disabled'

export interface IPPool {
  id: string
  name: string
  node_id?: string
  node_ids?: string[]
  family: IPFamily
  cidr?: string
  gateway?: string
  bridge?: string
  range_start?: string
  range_end?: string
  description?: string
  /** Customers may order a floating IP from this pool. Off unless an operator opens it. */
  orderable?: boolean
  /** IPv6 only: the pool hands out one routed /<n> per VM (64) instead of
   *  single addresses; the gateway is then the node's fe80::1. */
  delegated_prefix_len?: number
  /** Router<->node link /<n> inside a delegating pool; never handed to a VM. */
  link_prefix?: string
  /** How many prefixes a delegated pool has handed out (detail view only). */
  delegated_count?: number
  /** Private addresses for VMs on NAT plans, masqueraded behind the node. */
  nat?: boolean
  /** Where the pool's PTR records go when not the standard zone (an RFC 2317
   *  classless zone, or a delegated parent zone); "" for the standard one. */
  rdns_zone?: string
  /** Resolvers the pool's guests are given, comma separated; "" keeps the
   *  built-in ones. Reaches guests at their next setup (create, reinstall,
   *  address change). */
  nameservers?: string
  /** The node answers DHCP for the pool's assigned addresses, each to its
   *  own VM's card only. */
  dhcp?: boolean
  created_at: string
  updated_at: string
}

export interface IPAddress {
  id: string
  pool_id: string
  node_id?: string
  address: string
  family: IPFamily
  status: IPAddressStatus
  vm_id?: string
  /** 'floating' = lives on the host and is 1:1-NATed to the VM, so it can be
   *  moved between VMs and survives deletion of the VM it was attached to. */
  delivery_mode?: IPDeliveryMode
  /** 'inbound' = DNAT only (VM keeps its own egress identity);
   *  'full' = DNAT + SNAT (VM egresses as the floating IP). */
  nat_mode?: NATMode
  /** Tenant owning a floating IP while it is attached to no VM. */
  user_id?: string
  /** Where the address lives. A floating IP only attaches to VMs on its own
   *  node, so its region decides which VMs it can serve. */
  region_id?: string
  region_name?: string
  region_country?: string
  note?: string
  rdns?: string
  created_at: string
  updated_at: string
}

export type IPDeliveryMode = 'direct' | 'floating'
export type NATMode = 'inbound' | 'full'

export interface AllocateFloatingIPRequest {
  pool_id: string
  node_id?: string
  user_id?: string
  requested_ip?: string
}

export interface CreateIPPoolRequest {
  name: string
  node_ids?: string[]
  family: IPFamily
  cidr?: string
  gateway?: string
  bridge?: string
  range_start?: string
  range_end?: string
  description?: string
  delegated_prefix_len?: number
  link_prefix?: string
  nat?: boolean
  nameservers?: string
  dhcp?: boolean
}

// UpdateIPPoolRequest patches an existing pool's editable metadata. Omitted
// fields are left unchanged; the bridge is the field that lets a stuck VM boot
// (the VM re-reads it on its next start).
export interface UpdateIPPoolRequest {
  name?: string
  gateway?: string
  bridge?: string
  description?: string
  node_ids?: string[]
  delegated_prefix_len?: number
  /** "" clears it. */
  link_prefix?: string
  /** Changes only while none of the pool's addresses is in use. */
  nat?: boolean
  /** "" for the standard reverse zone. */
  rdns_zone?: string
  /** "" for the built-in resolvers. */
  nameservers?: string
  dhcp?: boolean
}

export interface CreateIPAddressRequest {
  node_id?: string
  address: string
  family?: IPFamily
  status?: IPAddressStatus
  note?: string
}

export interface AllocateIPAddressRequest {
  pool_id?: string
  node_id?: string
  vm_id?: string
}

// A VPC is a customer-defined private network. Two customers may hold the SAME
// subnet — each one's gateway lives in its own router namespace on the node — so
// only a customer's own VPCs are checked against each other for overlap.
export interface VPC {
  id: string
  name: string
  type: string
  subnet: string
  gateway: string
  bridge?: string
  node_id?: string
  user_id?: string
  /** The region of the node the VPC was created on. Its VMs may also be in
   *  the regions of placeable_region_ids. Filled by the API. */
  region_id?: string
  region_name?: string
  region_country?: string
  /** Resolvers the VPC's VMs are given; "" for the built-in ones. */
  nameservers?: string
  /** Where the VPC is now: its own node first, then every node with a VM of
   *  it. Customers get no node names. */
  nodes?: VPCNode[]
  /** MTU its guests are told once it has had VMs on more than one node. */
  mtu?: number
  /** Nodes a new VM of it may be put on. */
  placeable_nodes?: VPCNode[]
  /** Regions a new VM of it may be ordered in. */
  placeable_region_ids?: string[]
  created_at: string
}

export interface VPCNode {
  node_id?: string
  name?: string
  region?: string
  /** The node the VPC was created on. */
  home: boolean
  vms: number
}

export interface CreateVPCRequest {
  name: string
  subnet: string
  gateway?: string
  /** The location the network is created in. */
  region?: string
  nameservers?: string
}

export interface FloatingIPBilling {
  user_id: string
  total: number
  free: number
  billable: number
}

// A region is the location a customer picks when ordering: a city holding one or
// more nodes. The flag is rendered client-side from `country` with flag-icons —
// the API sends no glyph, because emoji flags do not render on Windows.
export interface Region {
  id: string
  slug: string
  name: string
  country: string
  enabled: boolean
  node_count: number
}

export interface CreateRegionRequest {
  slug: string
  name: string
  country: string
  enabled?: boolean
}

/** A VM's network card. Position 0 is the one it was created with. */
export interface VMNIC {
  id: string
  vm_id: string
  position: number
  bridge: string
  mac_address: string
  /** The VM's addresses on the card's bridge. */
  addresses: string[]
  /** The pool or private network the bridge belongs to. */
  network?: string
}

/** A VM's routed IPv6 and the further addresses its guest holds in it. */
export interface VMIPv6Addresses {
  prefix: string
  address: string
  gateway: string
  extra_addresses: string[]
  max: number
}

/** A node bridge that carries per-VM VLANs, with its tagged uplink. */
export interface VLANBridge {
  bridge: string
  uplink: string
  problem?: string
  filtering?: boolean
}

export interface NodeVLANBridges {
  /** True while the agent's own environment decides. */
  use_environment: boolean
  bridges: VLANBridge[]
}

/** A node the private network overlay is enabled on. */
export interface OverlayNode {
  node_id: string
  node_name: string
  listen_port: number
  /** Address and port the other nodes reach it at. */
  endpoint: string
  /** Set when the endpoint is not the node's own address. */
  endpoint_override: string
  address: string
  public_key: string
  status: 'ok' | 'pending' | 'needs_update' | 'problem'
  status_note: string
  reported_at: string | null
  configured_at: string
}

/** The encrypted link between two enabled nodes. */
export interface OverlayPair {
  a: string
  b: string
  a_name: string
  b_name: string
  state: 'up' | 'starting' | 'down' | 'unknown'
  last_handshake: string | null
  rx_bytes: number
  tx_bytes: number
}

export interface Overlay {
  range: string
  default_range: string
  default_port: number
  interface: string
  nodes: OverlayNode[]
  pairs: OverlayPair[]
}
