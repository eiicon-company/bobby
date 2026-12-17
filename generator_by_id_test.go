package bobby

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stephenafamo/bob"
	"github.com/stephenafamo/bob/dialect/mysql"
	"github.com/stephenafamo/bob/dialect/mysql/dialect"
	"github.com/stephenafamo/bob/dialect/mysql/sm"
	"github.com/stephenafamo/scan"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	models "github.com/eiicon-company/bobby/internal/testmodels"
)

// insertBanners inserts count banners with IDs startID.. in one statement.
func insertBanners(t *testing.T, db *sql.DB, startID, count int) {
	t.Helper()
	if count == 0 {
		return
	}
	values := make([]string, count)
	for i := range values {
		values[i] = fmt.Sprintf("(%d, 'gen')", startID+i)
	}
	_, err := db.ExecContext(context.Background(), "INSERT INTO banners (id, name) VALUES "+strings.Join(values, ","))
	require.NoError(t, err)
}

func deleteBannerRange(t *testing.T, db *sql.DB, startID, count int) {
	t.Helper()
	_, err := db.ExecContext(context.Background(), "DELETE FROM banners WHERE id >= ? AND id < ?", startID, startID+count)
	require.NoError(t, err)
}

func bannerRange(startID, count int) []SelMod {
	return []SelMod{
		sm.Where(models.Banners.Columns.ID.GTE(mysql.Arg(startID))),
		sm.Where(models.Banners.Columns.ID.LT(mysql.Arg(startID + count))),
	}
}

func TestBaseReader_GeneratorByID(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)
	reader := NewBaseReader(db, models.Banners, models.Banners.Columns.ID, scan.StructMapper[*models.Banner]())

	for _, tc := range []struct {
		count   int
		batches []int
	}{
		{0, []int{0}},
		{1, []int{1}},
		{999, []int{999}},
		{1000, []int{1000, 0}},
		{1001, []int{1000, 1}},
		{2000, []int{1000, 1000, 0}},
	} {
		t.Run(fmt.Sprintf("%d rows", tc.count), func(t *testing.T) {
			startID := 200000
			insertBanners(t, db, startID, tc.count)
			defer deleteBannerRange(t, db, startID, tc.count)

			rec := &recordingExec{Executor: bob.NewDB(db)}
			var sizes []int
			var ids []int32
			for g := range reader.GeneratorByID(context.Background(), rec, bannerRange(startID, tc.count), nil) {
				require.NoError(t, g.Err)
				sizes = append(sizes, len(g.Rows))
				for _, r := range g.Rows {
					ids = append(ids, r.ID)
				}
			}

			assert.Equal(t, tc.batches, sizes, "batch sizes, an empty last batch included")
			assert.Len(t, rec.queries, len(tc.batches), "one query per batch")
			require.Len(t, ids, tc.count)
			for i, id := range ids {
				assert.Equal(t, int32(startID+i), id, "every row once, in ascending ID order")
			}
		})
	}
}

func TestBaseReader_GeneratorByID_QueryShape(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)
	reader := NewBaseReader(db, models.Banners, models.Banners.Columns.ID, scan.StructMapper[*models.Banner]())

	startID := 210000
	insertBanners(t, db, startID, 1001)
	defer deleteBannerRange(t, db, startID, 1001)

	rec := &recordingExec{Executor: bob.NewDB(db)}
	for g := range reader.GeneratorByID(context.Background(), rec, bannerRange(startID, 1001), nil) {
		require.NoError(t, g.Err)
	}

	require.Len(t, rec.queries, 2)
	first := strings.Join(strings.Fields(rec.queries[0]), " ")
	second := strings.Join(strings.Fields(rec.queries[1]), " ")
	assert.Contains(t, first, "`banners`.`id` > ?", "the first batch takes IDs above -1")
	assert.Contains(t, first, "ORDER BY `banners`.`id` ASC LIMIT 1000")
	assert.Contains(t, second, "`banners`.`id` > ?")
	assert.Contains(t, second, "ORDER BY `banners`.`id` ASC LIMIT 1000")
}

func TestBaseReader_GeneratorByID_StopEarly(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)
	reader := NewBaseReader(db, models.Banners, models.Banners.Columns.ID, scan.StructMapper[*models.Banner]())

	startID := 220000
	insertBanners(t, db, startID, 3000)
	defer deleteBannerRange(t, db, startID, 3000)

	// The hooks report each send and the goroutine's end.
	sends := make(chan struct{}, 10)
	done := make(chan struct{})
	generatorBeforeSend = func() { sends <- struct{}{} }
	generatorDone = func() { close(done) }
	t.Cleanup(func() { generatorBeforeSend, generatorDone = nil, nil })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := reader.GeneratorByID(ctx, bob.NewDB(db), bannerRange(startID, 3000), nil)

	g := <-ch
	require.NoError(t, g.Err)
	require.Len(t, g.Rows, 1000)

	// The generator has read the second batch and is about to send it; the
	// consumer stops reading and cancels, as a range loop that returns early
	// with a deferred cancel does. It never reads ch again.
	<-sends
	<-sends
	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the generator goroutine did not end although the context was canceled")
	}
	assert.Eventually(t, func() bool { return db.Stats().InUse == 0 }, 5*time.Second, 10*time.Millisecond,
		"no connection is held after the generator stops")
}

func TestBaseReader_GeneratorByID_LoadsPerBatch(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)
	reader := NewBaseReader(db, models.Banners, models.Banners.Columns.ID, scan.StructMapper[*models.Banner]())

	startID := 230000
	insertBanners(t, db, startID, 1500)
	defer deleteBannerRange(t, db, startID, 1500)

	calls := 0
	loads := func() []SelMod {
		calls++
		return nil
	}
	batches := 0
	for g := range reader.GeneratorByID(context.Background(), bob.NewDB(db), bannerRange(startID, 1500), loads) {
		require.NoError(t, g.Err)
		batches++
	}
	assert.Equal(t, 2, batches)
	assert.Equal(t, 2, calls, "loads is called once per batch")
}

func TestBaseReader_GeneratorByID_SkipsNegativeIDs(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)
	reader := NewBaseReader(db, models.Banners, models.Banners.Columns.ID, scan.StructMapper[*models.Banner]())

	_, err = db.ExecContext(context.Background(), "INSERT INTO banners (id, name) VALUES (-5, 'negative'), (240000, 'negative')")
	require.NoError(t, err)
	defer func() {
		_, err := db.ExecContext(context.Background(), "DELETE FROM banners WHERE name = 'negative'")
		require.NoError(t, err)
	}()

	var ids []int32
	base := []SelMod{sm.Where(models.Banners.Columns.Name.EQ(mysql.Arg("negative")))}
	for g := range reader.GeneratorByID(context.Background(), bob.NewDB(db), base, nil) {
		require.NoError(t, g.Err)
		for _, r := range g.Rows {
			ids = append(ids, r.ID)
		}
	}
	assert.Equal(t, []int32{240000}, ids, "IDs above -1 only, as the earlier SQLBoiler AllGenerator read them")
}

func TestBaseReader_GeneratorByID_RejectsPagingBase(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)
	reader := NewBaseReader(db, models.Banners, models.Banners.Columns.ID, scan.StructMapper[*models.Banner]())

	for name, mod := range map[string]SelMod{
		"order":          sm.OrderBy(models.Banners.Columns.ID).Desc(),
		"limit":          sm.Limit(5),
		"offset":         sm.Offset(5),
		"union":          sm.Union(models.Banners.Query()),
		"combined limit": sm.LimitCombined(5),
	} {
		t.Run(name, func(t *testing.T) {
			rec := &recordingExec{Executor: bob.NewDB(db)}
			var errs []error
			for g := range reader.GeneratorByID(context.Background(), rec, []SelMod{mod}, nil) {
				errs = append(errs, g.Err)
			}
			require.Len(t, errs, 1)
			assert.Error(t, errs[0])
			assert.Empty(t, rec.queries, "rejected before any query")
		})
	}
}

func TestBaseReader_GeneratorByID_QueryError(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)
	reader := NewBaseReader(db, models.Banners, models.Banners.Columns.ID, scan.StructMapper[*models.Banner]())

	var errs []error
	for g := range reader.GeneratorByID(context.Background(), bob.NewDB(db), []SelMod{sm.Where(mysql.Raw("no_such_column = 1"))}, nil) {
		errs = append(errs, g.Err)
	}
	require.Len(t, errs, 1)
	assert.Error(t, errs[0])
}

func TestBaseReader_GeneratorByID_RawOrCondition(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)
	reader := NewBaseReader(db, models.Banners, models.Banners.Columns.ID, scan.StructMapper[*models.Banner]())

	// ID 250000 is "a"; 250001..251000 are "b". Without parentheses the ID
	// condition would bind only to the "b" side and repeat 250000.
	_, err = db.ExecContext(context.Background(), "INSERT INTO banners (id, name) VALUES (250000, 'a')")
	require.NoError(t, err)
	values := make([]string, 1000)
	for i := range values {
		values[i] = fmt.Sprintf("(%d, 'b')", 250001+i)
	}
	_, err = db.ExecContext(context.Background(), "INSERT INTO banners (id, name) VALUES "+strings.Join(values, ","))
	require.NoError(t, err)
	defer deleteBannerRange(t, db, 250000, 1001)

	for name, base := range map[string][]SelMod{
		"raw expression": {sm.Where(mysql.Raw("name = 'a' OR name = 'b'"))},
		"string condition": {bob.ModFunc[*dialect.SelectQuery](func(q *dialect.SelectQuery) {
			q.AppendWhere("name = 'a' OR name = 'b'")
		})},
		"condition from loads": nil,
	} {
		t.Run(name, func(t *testing.T) {
			var loads func() []SelMod
			if base == nil {
				loads = func() []SelMod { return []SelMod{sm.Where(mysql.Raw("name = 'a' OR name = 'b'"))} }
			}
			seen := map[int32]int{}
			for g := range reader.GeneratorByID(context.Background(), bob.NewDB(db), base, loads) {
				require.NoError(t, g.Err)
				for _, r := range g.Rows {
					seen[r.ID]++
				}
			}
			assert.Len(t, seen, 1001)
			for id, n := range seen {
				assert.Equal(t, 1, n, "ID %d sent once", id)
			}
		})
	}
}

func TestHasIDField(t *testing.T) {
	assert.True(t, hasIDField[*models.Banner]())
	assert.True(t, hasIDField[*models.Counter]())
	assert.False(t, hasIDField[*struct{ UserID int }]())
	assert.False(t, hasIDField[*struct{ ID string }]())
}
