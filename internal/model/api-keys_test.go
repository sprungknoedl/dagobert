package model

import (
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/sqlite"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKeyCrypto(t *testing.T) {
	plaintext, hash, hint := GenerateAPIKey()

	t.Run("a freshly generated key has a valid format", func(t *testing.T) {
		assert.True(t, ValidAPIKeyFormat(plaintext))
	})

	t.Run("a single-char mutation is rejected", func(t *testing.T) {
		mutated := []byte(plaintext)
		mutated[len(mutated)-1] ^= 1 // flip a bit in the checksum's last char
		assert.False(t, ValidAPIKeyFormat(string(mutated)))
	})

	t.Run("wrong prefix is rejected", func(t *testing.T) {
		assert.False(t, ValidAPIKeyFormat("xyz_"+plaintext[len(APIKeyPrefix):]))
	})

	t.Run("HashAPIKey is deterministic and matches the generated hash", func(t *testing.T) {
		assert.Equal(t, hash, HashAPIKey(plaintext))
		assert.NotEqual(t, plaintext, hash)
	})

	t.Run("the hint is non-secret and shows the plaintext's first 6 and last 6", func(t *testing.T) {
		assert.Equal(t, plaintext[:6]+strings.Repeat("•", len(plaintext)-12)+plaintext[len(plaintext)-6:], hint)
	})
}

// TestMCPKeyMigration checks that migration 051 removes the unbound MCP keys
// and the shared MCP principal.
func TestMCPKeyMigration(t *testing.T) {
	db, err := Connect(":memory:")
	require.NoError(t, err)
	defer db.RawConn.Close()

	source, err := iofs.New(Migrations, "migrations")
	require.NoError(t, err)
	driver, err := sqlite.WithInstance(db.RawConn, &sqlite.Config{})
	require.NoError(t, err)
	m, err := migrate.NewWithInstance("iofs", source, "sqlite", driver)
	require.NoError(t, err)

	require.NoError(t, m.Migrate(50))
	require.NoError(t, db.DB.Exec("INSERT INTO api_keys (key, name, type, hint) VALUES ('k1', 'old', 'MCP', ''), ('k2', 'ci', 'API', '')").Error)
	require.NoError(t, m.Up())

	keys, err := db.ListAPIKeys()
	require.NoError(t, err)
	require.Len(t, keys, 1)
	assert.Equal(t, "ci", keys[0].Name)

	var n int64
	require.NoError(t, db.DB.Raw("SELECT count(*) FROM users WHERE id = '<mcp>'").Scan(&n).Error)
	assert.Zero(t, n)
	require.NoError(t, db.DB.Raw("SELECT count(*) FROM policies WHERE v0 IN ('<mcp>', 'role::MCP') OR v1 = 'role::MCP'").Scan(&n).Error)
	assert.Zero(t, n)

	require.NoError(t, m.Migrate(50)) // and back
}
