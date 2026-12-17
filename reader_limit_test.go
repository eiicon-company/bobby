package bobby

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/stephenafamo/bob"
	"github.com/stephenafamo/bob/dialect/mysql"
	"github.com/stephenafamo/bob/dialect/mysql/sm"
	"github.com/stephenafamo/scan"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	models "github.com/eiicon-company/bobby/internal/testmodels"
)

// recordingExec records the SQL of every query it forwards.
type recordingExec struct {
	bob.Executor
	queries []string
}

func (r *recordingExec) QueryContext(ctx context.Context, query string, args ...any) (scan.Rows, error) {
	r.queries = append(r.queries, query)
	return r.Executor.QueryContext(ctx, query, args...)
}

func (r *recordingExec) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	r.queries = append(r.queries, query)
	return r.Executor.ExecContext(ctx, query, args...)
}

func TestBaseReader_FindBy_LimitsToOneRow(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)

	ctx := context.Background()
	startID := 90090
	count := 10
	defer cleanupBanners(t, db, makeIDRange(startID, count)...)

	repo := newBannerRepo(newBannerRepoIn{Env: &testEnv{}, DB: db})
	setupGeneratorTestData(t, db, bob.NewDB(db), repo, startID, count)

	reader := NewBaseReader(db, models.Banners, models.Banners.Columns.ID, scan.StructMapper[*models.Banner]())
	exec := &recordingExec{Executor: bob.NewDB(db)}

	// Every row in the range matches, so without a LIMIT the driver would read all of them.
	banner, err := reader.FindBy(ctx, exec, []SelMod{
		sm.Where(models.Banners.Columns.ID.GTE(mysql.Arg(startID))),
		sm.Where(models.Banners.Columns.ID.LT(mysql.Arg(startID + count))),
	})
	require.NoError(t, err)
	assert.NotZero(t, banner.ID)

	require.Len(t, exec.queries, 1)
	assert.True(t, strings.HasSuffix(strings.TrimSpace(exec.queries[0]), "LIMIT 1"), "query: %s", exec.queries[0])
}

func TestBaseReader_FindBy_KeepsOrderAndNoRows(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)

	ctx := context.Background()
	startID := 90100
	count := 10
	defer cleanupBanners(t, db, makeIDRange(startID, count)...)

	repo := newBannerRepo(newBannerRepoIn{Env: &testEnv{}, DB: db})
	setupGeneratorTestData(t, db, bob.NewDB(db), repo, startID, count)

	reader := NewBaseReader(db, models.Banners, models.Banners.Columns.ID, scan.StructMapper[*models.Banner]())
	inRange := []SelMod{
		sm.Where(models.Banners.Columns.ID.GTE(mysql.Arg(startID))),
		sm.Where(models.Banners.Columns.ID.LT(mysql.Arg(startID + count))),
	}

	t.Run("the caller's order picks the row", func(t *testing.T) {
		banner, err := reader.FindBy(ctx, bob.NewDB(db), inRange, sm.OrderBy(models.Banners.Columns.ID).Desc())
		require.NoError(t, err)
		assert.Equal(t, startID+count-1, int(banner.ID))
	})

	t.Run("the caller's limit is replaced by one row", func(t *testing.T) {
		exec := &recordingExec{Executor: bob.NewDB(db)}
		banner, err := reader.FindBy(ctx, exec, inRange, sm.Limit(0))
		require.NoError(t, err)
		assert.NotZero(t, banner.ID)
		require.Len(t, exec.queries, 1)
		assert.Equal(t, 1, strings.Count(exec.queries[0], "LIMIT"), "query: %s", exec.queries[0])
		assert.True(t, strings.HasSuffix(strings.TrimSpace(exec.queries[0]), "LIMIT 1"), "query: %s", exec.queries[0])
	})

	t.Run("a set operation is limited after it is combined", func(t *testing.T) {
		// The first query matches the whole range in ascending order and the
		// INTERSECT keeps only the last row; limiting the first query alone
		// would keep the first row and leave no row after the INTERSECT.
		exec := &recordingExec{Executor: bob.NewDB(db)}
		last := models.Banners.Query(sm.Where(models.Banners.Columns.ID.EQ(mysql.Arg(startID + count - 1))))
		banner, err := reader.FindBy(ctx, exec, inRange, sm.OrderBy(models.Banners.Columns.ID).Asc(), sm.Intersect(last))
		require.NoError(t, err)
		assert.Equal(t, startID+count-1, int(banner.ID))
		require.Len(t, exec.queries, 1)
		assert.True(t, strings.HasSuffix(strings.TrimSpace(exec.queries[0]), "LIMIT 1"), "query: %s", exec.queries[0])
	})

	t.Run("no matching row returns sql.ErrNoRows", func(t *testing.T) {
		_, err := reader.FindBy(ctx, bob.NewDB(db), []SelMod{
			sm.Where(models.Banners.Columns.ID.EQ(mysql.Arg(startID + count + 1000))),
		})
		require.Error(t, err)
		assert.True(t, errors.Is(err, sql.ErrNoRows), "err: %v", err)
	})
}
