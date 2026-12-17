package bobby

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stephenafamo/bob"
	"github.com/stephenafamo/scan"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dbinfo "github.com/eiicon-company/bobby/internal/testdbinfo"
	models "github.com/eiicon-company/bobby/internal/testmodels"
)

func newFlagRepo(db *sql.DB, opts ...Option) BaseRepoOf[*models.Flag, models.FlagSlice, *models.FlagSetter, int32] {
	return NewBaseRepoOf[int32](db, models.Flags, models.Flags.Columns.ID, scan.StructMapper[*models.Flag](), dbinfo.Flags, opts...)
}

func readFlag(t *testing.T, db *sql.DB, name string) (active, hidden bool) {
	t.Helper()
	require.NoError(t, db.QueryRowContext(context.Background(),
		"SELECT is_active, is_hidden FROM flags WHERE name = ?", name).Scan(&active, &hidden))
	return active, hidden
}

func deleteFlags(t *testing.T, db *sql.DB, names ...string) {
	t.Helper()
	for _, name := range names {
		_, err := db.ExecContext(context.Background(), "DELETE FROM flags WHERE name = ?", name)
		require.NoError(t, err)
	}
}

func TestWithZeroBools(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)
	ctx := context.Background()
	exec := bob.NewDB(db)

	t.Run("without the option a false bool gets the column default", func(t *testing.T) {
		defer deleteFlags(t, db, "default")
		m := &models.Flag{Name: "default", IsActive: false}
		require.NoError(t, newFlagRepo(db).Create(ctx, exec, m))

		active, hidden := readFlag(t, db, "default")
		assert.True(t, active, "is_active DEFAULT 1 is used, as before this option")
		assert.False(t, hidden)
		assert.True(t, m.IsActive, "the model is read back from the database")
	})

	t.Run("Create writes a false bool", func(t *testing.T) {
		defer deleteFlags(t, db, "zero")
		m := &models.Flag{Name: "zero", IsActive: false}
		require.NoError(t, newFlagRepo(db, WithZeroBools()).Create(ctx, exec, m))

		active, hidden := readFlag(t, db, "zero")
		assert.False(t, active)
		assert.False(t, hidden)
		assert.False(t, m.IsActive)
	})

	t.Run("Create writes a true bool", func(t *testing.T) {
		defer deleteFlags(t, db, "true")
		require.NoError(t, newFlagRepo(db, WithZeroBools()).Create(ctx, exec, &models.Flag{Name: "true", IsActive: true, IsHidden: true}))

		active, hidden := readFlag(t, db, "true")
		assert.True(t, active)
		assert.True(t, hidden)
	})

	t.Run("UpsertOnDuplicateKey writes a false bool on insert and on update", func(t *testing.T) {
		defer deleteFlags(t, db, "upsert")
		repo := newFlagRepo(db, WithZeroBools())

		require.NoError(t, repo.UpsertOnDuplicateKey(ctx, exec, &models.Flag{Name: "upsert", IsActive: false}))
		active, _ := readFlag(t, db, "upsert")
		assert.False(t, active, "insert")

		require.NoError(t, repo.UpsertOnDuplicateKey(ctx, exec, &models.Flag{Name: "upsert", IsActive: true}))
		active, _ = readFlag(t, db, "upsert")
		assert.True(t, active, "update to true")

		require.NoError(t, repo.UpsertOnDuplicateKey(ctx, exec, &models.Flag{Name: "upsert", IsActive: false}))
		active, _ = readFlag(t, db, "upsert")
		assert.False(t, active, "update")
	})

	t.Run("NewBaseRepo and NewBaseWriter take the option too", func(t *testing.T) {
		defer deleteFlags(t, db, "int-repo", "writer")
		repo := NewBaseRepo[*models.Flag, models.FlagSlice, *models.FlagSetter](
			db, models.Flags, models.Flags.Columns.ID, scan.StructMapper[*models.Flag](), dbinfo.Flags, WithZeroBools())
		require.NoError(t, repo.Create(ctx, exec, &models.Flag{Name: "int-repo"}))
		active, _ := readFlag(t, db, "int-repo")
		assert.False(t, active)

		reader := NewBaseReader(db, models.Flags, models.Flags.Columns.ID, scan.StructMapper[*models.Flag]())
		writer := NewBaseWriter(db, models.Flags, models.Flags.Columns.ID, reader, dbinfo.Flags, WithZeroBools())
		require.NoError(t, writer.Create(ctx, exec, &models.Flag{Name: "writer"}))
		active, _ = readFlag(t, db, "writer")
		assert.False(t, active)
	})
}
