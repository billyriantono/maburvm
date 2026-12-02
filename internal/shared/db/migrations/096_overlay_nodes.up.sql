-- Nodes the private network overlay (an encrypted WireGuard mesh) is enabled
-- on. Nothing is enabled by this migration, and no node is touched until
-- staff enable the overlay on it. A node's private key exists only on the
-- node; public_key is its public half.
CREATE TABLE IF NOT EXISTS overlay_nodes (
    -- varchar: node ids are compared as text.
    node_id varchar(64) PRIMARY KEY,
    listen_port integer NOT NULL DEFAULT 51820,
    -- endpoint: the address the other nodes reach this one at when it is not
    -- the node's own address; '' uses that.
    endpoint varchar(64) NOT NULL DEFAULT '',
    -- address: the node's address in the overlay range.
    address varchar(45) NOT NULL,
    public_key varchar(64) NOT NULL DEFAULT '',
    -- ok, pending (settings or peers not delivered yet), needs_update (agent
    -- too old), problem.
    status varchar(16) NOT NULL DEFAULT 'pending',
    status_note text NOT NULL DEFAULT '',
    -- peers: what the node last said of each peer (handshake, bytes), as JSON.
    peers text NOT NULL DEFAULT '[]',
    reported_at timestamptz,
    configured_at timestamptz NOT NULL DEFAULT NOW(),
    created_at timestamptz NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_overlay_nodes_address ON overlay_nodes(address);
