package bobby

import (
	"context"
	"database/sql"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stephenafamo/bob"
	"github.com/stephenafamo/bob/types"
	"github.com/stephenafamo/scan"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dbinfo "github.com/eiicon-company/bobby/internal/testdbinfo"
	models "github.com/eiicon-company/bobby/internal/testmodels"
)

func newTagRepo(db *sql.DB) BaseRepoOf[*models.Tag, models.TagSlice, *models.TagSetter, int32] {
	return NewBaseRepoOf[int32](db, models.Tags, models.Tags.Columns.ID, scan.StructMapper[*models.Tag](), dbinfo.Tags)
}

type tagRow struct {
	id          int32
	label, note string
	hits        int32
	count       int
}

func readTag(t *testing.T, db *sql.DB, code string) tagRow {
	t.Helper()
	var r tagRow
	require.NoError(t, db.QueryRowContext(context.Background(),
		"SELECT id, label, note, hits FROM tags WHERE code = ?", code).Scan(&r.id, &r.label, &r.note, &r.hits))
	require.NoError(t, db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM tags WHERE code = ?", code).Scan(&r.count))
	return r
}

func deleteTags(t *testing.T, db *sql.DB, codes ...string) {
	t.Helper()
	for _, code := range codes {
		_, err := db.ExecContext(context.Background(), "DELETE FROM tags WHERE code = ?", code)
		require.NoError(t, err)
	}
}

func TestUpsertOnDuplicateKey(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)

	ctx := context.Background()
	exec := bob.NewDB(db)
	repo := newTagRepo(db)

	t.Run("inserts a new row and reads it back", func(t *testing.T) {
		defer deleteTags(t, db, "insert")

		m := &models.Tag{Code: "insert", Label: "first", Hits: 3}
		require.NoError(t, repo.UpsertOnDuplicateKey(ctx, exec, m, "label"))

		got := readTag(t, db, "insert")
		assert.Equal(t, 1, got.count)
		assert.Equal(t, got.id, m.ID, "m carries the new ID")
		assert.Equal(t, "none", m.Note, "m carries the column default")
		assert.False(t, m.CreatedAt.IsZero())
	})

	t.Run("updates only the given columns of the colliding row", func(t *testing.T) {
		defer deleteTags(t, db, "named")
		_, err := db.ExecContext(ctx, "INSERT INTO tags (code, label, note, hits) VALUES ('named', 'old', 'kept', 7)")
		require.NoError(t, err)
		before := readTag(t, db, "named")

		m := &models.Tag{Code: "named", Label: "new", Note: "ignored", Hits: 99}
		require.NoError(t, repo.UpsertOnDuplicateKey(ctx, exec, m, "label"))

		got := readTag(t, db, "named")
		assert.Equal(t, 1, got.count)
		assert.Equal(t, before.id, got.id, "the existing row is updated, not replaced")
		assert.Equal(t, "new", got.label)
		assert.Equal(t, "kept", got.note)
		assert.Equal(t, int32(7), got.hits)
		assert.Equal(t, before.id, m.ID, "m carries the existing row's ID")
		assert.Equal(t, "kept", m.Note, "m is read back from the database")
		assert.Equal(t, int32(7), m.Hits)
	})

	t.Run("with no columns updates every writable column but the primary key", func(t *testing.T) {
		defer deleteTags(t, db, "all")
		_, err := db.ExecContext(ctx, "INSERT INTO tags (code, label, note, hits) VALUES ('all', 'old', 'custom', 7)")
		require.NoError(t, err)
		before := readTag(t, db, "all")

		// Note is left zero, so the insert leaves it out and VALUES(note) is its
		// default, as with SQLBoiler's Upsert and boil.Infer().
		m := &models.Tag{Code: "all", Label: "new", Hits: 8}
		require.NoError(t, repo.UpsertOnDuplicateKey(ctx, exec, m))

		got := readTag(t, db, "all")
		assert.Equal(t, before.id, got.id)
		assert.Equal(t, "new", got.label)
		assert.Equal(t, "none", got.note)
		assert.Equal(t, int32(8), got.hits)
		assert.Equal(t, before.id, m.ID)
	})

	t.Run("an update that changes nothing still reads the row back", func(t *testing.T) {
		defer deleteTags(t, db, "same")
		_, err := db.ExecContext(ctx, "INSERT INTO tags (code, label) VALUES ('same', 'same')")
		require.NoError(t, err)
		before := readTag(t, db, "same")

		m := &models.Tag{Code: "same", Label: "same"}
		require.NoError(t, repo.UpsertOnDuplicateKey(ctx, exec, m, "label"))
		assert.Equal(t, before.id, m.ID)
		assert.Equal(t, "same", m.Label)
	})

	t.Run("sends one statement that also reports the updated row's ID", func(t *testing.T) {
		defer deleteTags(t, db, "sql")
		rec := &recordingExec{Executor: exec}
		require.NoError(t, repo.UpsertOnDuplicateKey(ctx, rec, &models.Tag{Code: "sql", Label: "x"}, "label"))

		require.Len(t, rec.queries, 2, "the upsert, then the read back")
		assert.True(t, strings.HasSuffix(strings.TrimSpace(rec.queries[1]), "FOR UPDATE"), rec.queries[1])
		upsert := strings.Join(strings.Fields(rec.queries[0]), " ")
		assert.Contains(t, upsert, "ON DUPLICATE KEY UPDATE `label` = VALUES(`label`), `id` = LAST_INSERT_ID(`id`)")
		assert.True(t, strings.HasPrefix(strings.TrimSpace(rec.queries[1]), "SELECT"), rec.queries[1])
	})

	t.Run("concurrent upserts of one key leave one row and no error", func(t *testing.T) {
		defer deleteTags(t, db, "race")
		const workers = 16
		var wg sync.WaitGroup
		errs := make([]error, workers)
		ms := make([]*models.Tag, workers)
		for i := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ms[i] = &models.Tag{Code: "race", Label: "w"}
				errs[i] = repo.UpsertOnDuplicateKey(ctx, exec, ms[i], "label")
			}()
		}
		wg.Wait()
		row := readTag(t, db, "race")
		assert.Equal(t, 1, row.count)
		for i, err := range errs {
			assert.NoError(t, err, "worker %d", i)
			assert.Equal(t, row.id, ms[i].ID, "worker %d reads back the one row", i)
		}
	})

	t.Run("an unknown update column is an error and changes nothing", func(t *testing.T) {
		defer deleteTags(t, db, "bad")
		_, err := db.ExecContext(ctx, "INSERT INTO tags (code, label) VALUES ('bad', 'old')")
		require.NoError(t, err)

		rec := &recordingExec{Executor: exec}
		err = repo.UpsertOnDuplicateKey(ctx, rec, &models.Tag{Code: "bad", Label: "new"}, "no_such_column")
		require.Error(t, err)
		assert.Empty(t, rec.queries, "rejected before any SQL")
		err = repo.UpsertOnDuplicateKey(ctx, rec, &models.Tag{Code: "bad", Label: "new"}, "label` = 'x', `note")
		require.Error(t, err)
		assert.Empty(t, rec.queries)
		assert.Equal(t, "old", readTag(t, db, "bad").label)
	})

	t.Run("an empty column slice of the caller is not written", func(t *testing.T) {
		defer deleteTags(t, db, "spare")
		cols := []string{"keep", "these"}
		require.NoError(t, repo.UpsertOnDuplicateKey(ctx, exec, &models.Tag{Code: "spare", Label: "x"}, cols[:0]...))
		assert.Equal(t, []string{"keep", "these"}, cols)
	})

	t.Run("a zero CreatedAt in another location leaves the default", func(t *testing.T) {
		defer deleteTags(t, db, "zero-local")
		m := &models.Tag{Code: "zero-local", Label: "x", CreatedAt: time.Time{}.In(time.FixedZone("X", 9*3600))}
		require.NoError(t, repo.UpsertOnDuplicateKey(ctx, exec, m))
		assert.False(t, m.CreatedAt.IsZero(), "created_at comes from the database default")
	})

	t.Run("a nil model is an error", func(t *testing.T) {
		require.Error(t, repo.UpsertOnDuplicateKey(ctx, exec, nil))
	})

	t.Run("a CreatedAt the model has is kept", func(t *testing.T) {
		defer deleteTags(t, db, "created")
		_, err := db.ExecContext(ctx, "INSERT INTO tags (code, label, created_at) VALUES ('created', 'old', '2001-02-03 04:05:06')")
		require.NoError(t, err)
		ex := &models.Tag{}
		require.NoError(t, db.QueryRowContext(ctx, "SELECT created_at FROM tags WHERE code = 'created'").Scan(&ex.CreatedAt))

		m := &models.Tag{Code: "created", Label: "new", CreatedAt: ex.CreatedAt}
		require.NoError(t, repo.UpsertOnDuplicateKey(ctx, exec, m))
		assert.True(t, ex.CreatedAt.Equal(m.CreatedAt), "created_at %v, want %v", m.CreatedAt, ex.CreatedAt)
		assert.Equal(t, "new", m.Label)
	})
}

func TestUpsertOnDuplicateKey_KeyWithoutAutoIncrement(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)

	repo := NewBaseRepoOf[int32](db, models.Codes, models.Codes.Columns.ID, scan.StructMapper[*models.Code](), dbinfo.Codes)
	rec := &recordingExec{Executor: bob.NewDB(db)}

	err = repo.UpsertOnDuplicateKey(context.Background(), rec, &models.Code{ID: 42, Label: "a"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "AUTO_INCREMENT")
	assert.Empty(t, rec.queries, "rejected before any SQL")
}

func TestIsAutoIncrementPK(t *testing.T) {
	assert.True(t, isAutoIncrementPK[*models.Tag]("id"))
	assert.False(t, isAutoIncrementPK[*models.Tag]("code"))
	assert.False(t, isAutoIncrementPK[*models.Code]("id"))
}

func TestUpsertOnDuplicateKey_Uint64AboveMaxInt64(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)

	ctx := context.Background()
	exec := bob.NewDB(db)
	repo := newCounterRepo(db)
	id := types.Uint64(math.MaxInt64 + 40)
	_, err = db.ExecContext(ctx, "INSERT INTO counters (id, name) VALUES (?, 'old')", uint64(id))
	require.NoError(t, err)
	defer func() {
		_, err := db.ExecContext(context.Background(), "DELETE FROM counters WHERE id = ?", uint64(id))
		require.NoError(t, err)
	}()

	m := &models.Counter{ID: id, Name: "new"}
	require.NoError(t, repo.UpsertOnDuplicateKey(ctx, exec, m, "name"))
	assert.Equal(t, id, m.ID)
	assert.Equal(t, "new", m.Name)
}

func TestSetterColumns(t *testing.T) {
	assert.Equal(t,
		[]string{"id", "code", "label", "note", "hits", "created_at", "updated_at"},
		setterColumns[*models.TagSetter]())
}
