-- Code before 097 cannot take a VPC's link off a second node, so rolling back
-- is refused while any VPC is built on more than its own node: move or delete
-- its VMs on the other nodes first.
DO $$
BEGIN
    IF to_regclass('vpc_nodes') IS NOT NULL THEN
        IF EXISTS (SELECT 1 FROM vpc_nodes) THEN
            RAISE EXCEPTION 'private networks still span nodes: move or delete their VMs on the other nodes before rolling back past 097';
        END IF;
    END IF;
END $$;
DROP INDEX IF EXISTS idx_vpc_nodes_node;
DROP TABLE IF EXISTS vpc_nodes;
ALTER TABLE ip_pools DROP COLUMN IF EXISTS mtu;
DROP INDEX IF EXISTS idx_managed_networks_vni;
ALTER TABLE managed_networks DROP COLUMN IF EXISTS vni;
