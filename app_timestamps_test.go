package bobby

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stephenafamo/bob"
	"github.com/stephenafamo/scan"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dbinfo "github.com/eiicon-company/bobby/internal/testdbinfo"
	models "github.com/eiicon-company/bobby/internal/testmodels"
)

func newTagRepoWith(db *sql.DB, opts ...Option) BaseRepoOf[*models.Tag, models.TagSlice, *models.TagSetter, int32] {
	return NewBaseRepoOf[int32](db, models.Tags, models.Tags.Columns.ID, scan.StructMapper[*models.Tag](), dbinfo.Tags, opts...)
}

func readTagTimes(t *testing.T, db *sql.DB, code string) (created, updated time.Time) {
	t.Helper()
	require.NoError(t, db.QueryRowContext(context.Background(),
		"SELECT created_at, updated_at FROM tags WHERE code = ?", code).Scan(&created, &updated))
	return created, updated
}

func TestWithAppTimestamps(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)
	ctx := context.Background()
	exec := bob.NewDB(db)
	past := time.Date(2020, 1, 2, 3, 4, 5, 123456000, time.UTC)

	t.Run("without the option a set time is left to the column default", func(t *testing.T) {
		defer deleteTags(t, db, "ts-default")
		require.NoError(t, newTagRepoWith(db).Create(ctx, exec, &models.Tag{Code: "ts-default", CreatedAt: past, UpdatedAt: past}))

		created, updated := readTagTimes(t, db, "ts-default")
		assert.NotEqual(t, past, created.UTC(), "created_at takes CURRENT_TIMESTAMP, as before this option")
		assert.NotEqual(t, past, updated.UTC())
	})

	t.Run("Create writes the times the model holds", func(t *testing.T) {
		defer deleteTags(t, db, "ts-set")
		m := &models.Tag{Code: "ts-set", CreatedAt: past, UpdatedAt: past.Add(time.Hour)}
		require.NoError(t, newTagRepoWith(db, WithAppTimestamps()).Create(ctx, exec, m))

		created, updated := readTagTimes(t, db, "ts-set")
		assert.True(t, past.Equal(created), "created_at %s", created)
		assert.True(t, past.Add(time.Hour).Equal(updated), "updated_at %s", updated)
		assert.True(t, past.Equal(m.CreatedAt), "the model is read back")
	})

	t.Run("Create fills zero times with the current time", func(t *testing.T) {
		defer deleteTags(t, db, "ts-zero")
		before := time.Now().UTC().Add(-time.Second)
		m := &models.Tag{Code: "ts-zero"}
		require.NoError(t, newTagRepoWith(db, WithAppTimestamps()).Create(ctx, exec, m))
		after := time.Now().UTC().Add(time.Second)

		created, updated := readTagTimes(t, db, "ts-zero")
		assert.True(t, created.After(before) && created.Before(after), "created_at %s", created)
		assert.True(t, created.Equal(updated), "both columns get the same time")
		assert.False(t, m.CreatedAt.IsZero())
	})
}
