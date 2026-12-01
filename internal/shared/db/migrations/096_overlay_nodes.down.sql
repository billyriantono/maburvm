-- Code before 096 cannot take the overlay off a node, so rolling back is
-- refused while it is enabled anywhere: disable it on each node first.
DO $$
BEGIN
    IF to_regclass('overlay_nodes') IS NOT NULL THEN
        IF EXISTS (SELECT 1 FROM overlay_nodes) THEN
            RAISE EXCEPTION 'the private network overlay is enabled on nodes: disable it on each node before rolling back past 096';
        END IF;
    END IF;
END $$;
DROP INDEX IF EXISTS idx_overlay_nodes_address;
DROP TABLE IF EXISTS overlay_nodes;
DELETE FROM system_settings WHERE section = 'overlay';
