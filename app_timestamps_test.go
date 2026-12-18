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
		assert.False(t, past.Equal(created), "created_at takes CURRENT_TIMESTAMP, as before this option")
		assert.False(t, past.Equal(updated))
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

	t.Run("Create fills a zero time with the current time and keeps a set one", func(t *testing.T) {
		defer deleteTags(t, db, "ts-zero", "ts-zero-updated")
		repo := newTagRepoWith(db, WithAppTimestamps())
		before := time.Now().UTC().Add(-time.Second)

		// A column default would give both columns the current time: the set
		// one staying in the past tells the option's write from the default.
		require.NoError(t, repo.Create(ctx, exec, &models.Tag{Code: "ts-zero", UpdatedAt: past}))
		created, updated := readTagTimes(t, db, "ts-zero")
		assert.True(t, created.After(before) && created.Before(time.Now().UTC().Add(time.Second)), "created_at %s", created)
		assert.True(t, past.Equal(updated), "updated_at %s", updated)

		require.NoError(t, repo.Create(ctx, exec, &models.Tag{Code: "ts-zero-updated", CreatedAt: past}))
		created, updated = readTagTimes(t, db, "ts-zero-updated")
		assert.True(t, past.Equal(created), "created_at %s", created)
		assert.True(t, updated.After(before), "updated_at %s", updated)
	})

	t.Run("UpsertOnDuplicateKey and Update on the same repository are not changed", func(t *testing.T) {
		defer deleteTags(t, db, "ts-other")
		repo := newTagRepoWith(db, WithAppTimestamps())
		require.NoError(t, repo.Create(ctx, exec, &models.Tag{Code: "ts-other"}))
		// Zero times: a leaked write of them would store 0001-01-01 and fail.
		require.NoError(t, repo.UpsertOnDuplicateKey(ctx, exec, &models.Tag{Code: "ts-other", Label: "upserted"}))
		m := &models.Tag{}
		require.NoError(t, db.QueryRowContext(ctx, "SELECT id FROM tags WHERE code = ?", "ts-other").Scan(&m.ID))
		m.Code, m.Label = "ts-other", "updated"
		require.NoError(t, repo.Update(ctx, exec, m))
		created, _ := readTagTimes(t, db, "ts-other")
		assert.True(t, created.After(past), "created_at %s", created)
	})

}
