-- Private networks (VPCs) with VMs on more than one node. Nothing spans by
-- this migration: a VPC stays on its own node until a VM of it is placed on
-- a second node that has the private network overlay enabled.

-- vni: the VPC's VXLAN network id, given the first time it spans; 0 before.
ALTER TABLE managed_networks ADD COLUMN IF NOT EXISTS vni integer NOT NULL DEFAULT 0;
CREATE UNIQUE INDEX IF NOT EXISTS idx_managed_networks_vni ON managed_networks(vni) WHERE vni > 0;

-- mtu: the MTU guests with an address from the pool are told (DHCP and the
-- first-boot network config); 0 is the usual 1500. Set on a VPC's pool when
-- the VPC first spans.
ALTER TABLE ip_pools ADD COLUMN IF NOT EXISTS mtu integer NOT NULL DEFAULT 0;

-- Nodes a VPC is built on besides the one it was created on.
CREATE TABLE IF NOT EXISTS vpc_nodes (
    -- varchar: ids are compared as text.
    network_id varchar(64) NOT NULL,
    node_id varchar(64) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT NOW(),
    PRIMARY KEY (network_id, node_id)
);
CREATE INDEX IF NOT EXISTS idx_vpc_nodes_node ON vpc_nodes(node_id);
