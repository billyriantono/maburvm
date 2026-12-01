//go:build pg

package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 097 is forward and defensive: on top of itself, down and up again. It
// makes no VPC span, and down is refused while one is built on a second
// node: code before 097 could not take it off that node.
func TestVPCSpanMigration(t *testing.T) {
	db, raw, dsn := pgMigratedDB(t)
	require.NoError(t, runMigrations(dsn))
	up, down := migrationSQL(t, "097_vpc_span.up.sql"), migrationSQL(t, "097_vpc_span.down.sql")
	_, err := raw.Exec(up)
	require.NoError(t, err, "097 again")

	var n int64
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM vpc_nodes`).Scan(&n).Error)
	assert.Zero(t, n, "nothing spans by the migration")
	// Existing rows read as "never spanned" and "no MTU set".
	require.NoError(t, db.Exec(`INSERT INTO managed_networks (id, name, type, bridge) VALUES
		(gen_random_uuid(), 'one', 'vpc', 'mvb11111111'), (gen_random_uuid(), 'two', 'vpc', 'mvb22222222')`).Error)
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM managed_networks WHERE vni <> 0`).Scan(&n).Error)
	assert.Zero(t, n, "two VPCs without a network id do not clash")
	require.NoError(t, db.Exec(`INSERT INTO ip_pools (name, cidr, gateway, bridge) VALUES ('p', '10.0.0.0/24', '10.0.0.1', 'mvb11111111')`).Error)
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM ip_pools WHERE mtu <> 0`).Scan(&n).Error)
	assert.Zero(t, n)

	// One network id, one VPC.
	require.NoError(t, db.Exec(`UPDATE managed_networks SET vni = 4096 WHERE name = 'one'`).Error)
	assert.Error(t, db.Exec(`UPDATE managed_networks SET vni = 4096 WHERE name = 'two'`).Error)

	// Legacy ids that are not UUIDs fit, and a node is recorded once.
	require.NoError(t, db.Exec(`INSERT INTO vpc_nodes (network_id, node_id) VALUES ('net-legacy-1', 'node-legacy-2')`).Error)
	require.NoError(t, db.Exec(`INSERT INTO vpc_nodes (network_id, node_id) VALUES ('net-legacy-1', 'node-legacy-2') ON CONFLICT DO NOTHING`).Error)
	_, err = raw.Exec(down)
	require.Error(t, err, "097 down while a VPC is on a second node")
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM vpc_nodes`).Scan(&n).Error)
	assert.EqualValues(t, 1, n)

	require.NoError(t, db.Exec(`DELETE FROM vpc_nodes`).Error)
	_, err = raw.Exec(down)
	require.NoError(t, err, "097 down")
	_, err = raw.Exec(down)
	require.NoError(t, err, "097 down again")
	_, err = raw.Exec(up)
	require.NoError(t, err, "097 up after down")
}
