//go:build pg

package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 096 is forward and defensive: on top of itself, down and up again. It
// enables the overlay nowhere, and down is refused while a node carries it:
// code before 096 could not take the interface off the node.
func TestOverlayNodesMigration(t *testing.T) {
	db, raw, dsn := pgMigratedDB(t)
	require.NoError(t, runMigrations(dsn))
	up, down := migrationSQL(t, "096_overlay_nodes.up.sql"), migrationSQL(t, "096_overlay_nodes.down.sql")
	_, err := raw.Exec(up)
	require.NoError(t, err, "096 again")
	var n int64
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM overlay_nodes`).Scan(&n).Error)
	assert.Zero(t, n, "nothing is enabled by the migration")

	// A legacy node id that is not a UUID fits.
	require.NoError(t, db.Exec(`INSERT INTO overlay_nodes (node_id, address, public_key) VALUES ('node-legacy-1', '100.96.0.1', 'k')`).Error)
	assert.Error(t, db.Exec(`INSERT INTO overlay_nodes (node_id, address) VALUES ('node-legacy-2', '100.96.0.1')`).Error, "one overlay address, one node")
	_, err = raw.Exec(down)
	require.Error(t, err, "096 down while a node carries the overlay")
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM overlay_nodes`).Scan(&n).Error)
	assert.EqualValues(t, 1, n)

	require.NoError(t, db.Exec(`DELETE FROM overlay_nodes`).Error)
	_, err = raw.Exec(down)
	require.NoError(t, err, "096 down")
	_, err = raw.Exec(down)
	require.NoError(t, err, "096 down again")
	_, err = raw.Exec(up)
	require.NoError(t, err, "096 up after down")
}
