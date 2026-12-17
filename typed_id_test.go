package bobby

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"testing"

	"github.com/spf13/cast"
	"github.com/stephenafamo/bob"
	"github.com/stephenafamo/bob/types"
	"github.com/stephenafamo/scan"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dbinfo "github.com/eiicon-company/bobby/internal/testdbinfo"
	models "github.com/eiicon-company/bobby/internal/testmodels"
)

func TestToID(t *testing.T) {
	var nilInt *int
	one := uint64(1)

	t.Run("converts values that fit", func(t *testing.T) {
		id, err := toID[uint64](int32(7))
		require.NoError(t, err)
		assert.Equal(t, uint64(7), id)

		big, err := toID[types.Uint64](uint64(math.MaxUint64))
		require.NoError(t, err)
		assert.Equal(t, types.Uint64(math.MaxUint64), big)

		fromNamed, err := toID[uint64](types.Uint64(math.MaxInt64 + 1))
		require.NoError(t, err)
		assert.Equal(t, uint64(math.MaxInt64+1), fromNamed)

		fromPtr, err := toID[int](&one)
		require.NoError(t, err)
		assert.Equal(t, 1, fromPtr)

		onePtr := &one
		fromPtrPtr, err := toID[int](&onePtr)
		require.NoError(t, err)
		assert.Equal(t, 1, fromPtrPtr)

		// Strings give what the earlier cast.ToIntE gave.
		for _, str := range []string{"42", "010", "0x10", "1.0", "1.5", "", "+7", "-3"} {
			want, err := cast.ToIntE(str)
			require.NoError(t, err, str)
			got, err := toID[int](str)
			require.NoError(t, err, str)
			assert.Equal(t, want, got, str)
		}

		fromBigString, err := toID[uint64]("18446744073709551615")
		require.NoError(t, err)
		assert.Equal(t, uint64(math.MaxUint64), fromBigString)
	})

	t.Run("no value and a nil pointer give zero", func(t *testing.T) {
		id, err := toID[int](nil)
		require.NoError(t, err)
		assert.Zero(t, id)

		id, err = toID[int](nilInt)
		require.NoError(t, err)
		assert.Zero(t, id)
	})

	t.Run("rejects values that do not fit", func(t *testing.T) {
		_, err := toID[int](uint64(math.MaxInt64 + 1))
		assert.Error(t, err, "uint64 above MaxInt64 must not wrap into a negative int")

		_, err = toID[int32](int64(math.MaxInt32 + 1))
		assert.Error(t, err)

		_, err = toID[int32](uint64(math.MaxUint32))
		assert.Error(t, err)

		_, err = toID[uint64](-1)
		assert.Error(t, err, "a negative int must not become a large uint64")

		_, err = toID[uint32](uint64(math.MaxUint32 + 1))
		assert.Error(t, err)

		_, err = toID[int]("18446744073709551615")
		assert.Error(t, err)

		_, err = toID[int]("abc")
		assert.Error(t, err)

		for _, str := range []string{"08", "09"} {
			_, err = toID[uint64](str)
			assert.Error(t, err, "cast.ToIntE rejected %q as a bad octal number", str)
		}

		_, err = toID[uint64]("++7")
		assert.Error(t, err, "cast.ToIntE rejected it, so it must not become 7")

		_, err = toID[uint64]("-1")
		assert.Error(t, err)

		_, err = toID[int](1.0)
		assert.Error(t, err)

		_, err = toID[int](true)
		assert.Error(t, err)

		_, err = toID[uint64](uintptr(1))
		assert.Error(t, err)
	})
}

func newCounterRepo(db *sql.DB) BaseRepoOf[*models.Counter, models.CounterSlice, *models.CounterSetter, types.Uint64] {
	return NewBaseRepoOf[types.Uint64](
		db,
		models.Counters,
		models.Counters.Columns.ID,
		scan.StructMapper[*models.Counter](),
		dbinfo.Counters,
	)
}

func TestBaseRepoOf_Uint64AboveMaxInt64(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)

	ctx := context.Background()
	exec := bob.NewDB(db)
	repo := newCounterRepo(db)

	// Two rows whose IDs only differ above the int64 range.
	first := types.Uint64(math.MaxInt64 + 10)
	second := types.Uint64(math.MaxUint64 - 1)
	missing := types.Uint64(math.MaxInt64 + 11)
	_, err = db.ExecContext(ctx, "INSERT INTO counters (id, name) VALUES (?, 'first'), (?, 'second')", uint64(first), uint64(second))
	require.NoError(t, err)
	defer func() {
		_, err := db.ExecContext(context.Background(), "DELETE FROM counters WHERE id IN (?, ?)", uint64(first), uint64(second))
		require.NoError(t, err)
	}()

	t.Run("Find", func(t *testing.T) {
		c, err := repo.Find(ctx, exec, second)
		require.NoError(t, err)
		assert.Equal(t, second, c.ID)
		assert.Equal(t, "second", c.Name)

		_, err = repo.Find(ctx, exec, missing)
		assert.True(t, errors.Is(err, sql.ErrNoRows), "err: %v", err)
	})

	t.Run("Exists", func(t *testing.T) {
		ok, err := repo.Exists(ctx, exec, first)
		require.NoError(t, err)
		assert.True(t, ok)

		ok, err = repo.Exists(ctx, exec, missing)
		require.NoError(t, err)
		assert.False(t, ok)

		ok, err = repo.Exists(ctx, exec, 0)
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("ListByIDs", func(t *testing.T) {
		cs, err := repo.ListByIDs(ctx, exec, []types.Uint64{second, missing, first})
		require.NoError(t, err)
		require.Len(t, cs, 2)
		// ListBy orders by ID descending.
		assert.Equal(t, second, cs[0].ID)
		assert.Equal(t, first, cs[1].ID)
	})

	t.Run("Update and UpsertLegacy write the row with that ID", func(t *testing.T) {
		require.NoError(t, repo.Update(ctx, exec, &models.Counter{ID: second, Name: "updated"}))
		require.NoError(t, repo.UpsertLegacy(ctx, exec, &models.Counter{ID: first, Name: "upserted"}))

		c, err := repo.Find(ctx, exec, second)
		require.NoError(t, err)
		assert.Equal(t, "updated", c.Name)
		c, err = repo.Find(ctx, exec, first)
		require.NoError(t, err)
		assert.Equal(t, "upserted", c.Name)
	})

	t.Run("Delete removes only that ID", func(t *testing.T) {
		require.NoError(t, repo.Delete(ctx, exec, second))

		ok, err := repo.Exists(ctx, exec, second)
		require.NoError(t, err)
		assert.False(t, ok)
		ok, err = repo.Exists(ctx, exec, first)
		require.NoError(t, err)
		assert.True(t, ok)
	})
}

func TestBaseRepo_IntIDRejectsUint64AboveMaxInt64(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)

	ctx := context.Background()
	exec := bob.NewDB(db)
	// The int repository the package always had, over the same uint64 table.
	repo := NewBaseRepo[*models.Counter, models.CounterSlice, *models.CounterSetter](
		db,
		models.Counters,
		models.Counters.Columns.ID,
		scan.StructMapper[*models.Counter](),
		dbinfo.Counters,
	)

	id := types.Uint64(math.MaxInt64 + 20)
	_, err = db.ExecContext(ctx, "INSERT INTO counters (id, name) VALUES (?, 'kept')", uint64(id))
	require.NoError(t, err)
	defer func() {
		_, err := db.ExecContext(context.Background(), "DELETE FROM counters WHERE id = ?", uint64(id))
		require.NoError(t, err)
	}()

	// Both stop at the ID conversion, before any query: a wrapped ID would
	// instead reach the database as a negative number.
	err = repo.Update(ctx, exec, &models.Counter{ID: id, Name: "changed"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Update extract ID")
	err = repo.UpsertLegacy(ctx, exec, &models.Counter{ID: id, Name: "changed"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "UpsertLegacy extract ID")

	var name string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT name FROM counters WHERE id = ?", uint64(id)).Scan(&name))
	assert.Equal(t, "kept", name)
	var n int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM counters WHERE name = 'changed'").Scan(&n))
	assert.Zero(t, n, "no row was created or changed")
}
