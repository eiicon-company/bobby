package bobby

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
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

type (
	bannerReader = BaseReader[*models.Banner, models.BannerSlice, *models.Banner]
	planReader   = BaseReader[*models.OrganizationPlan, models.OrganizationPlanSlice, *models.OrganizationPlan]
)

func newBannerReader(db *sql.DB) bannerReader {
	return NewBaseReader(db, models.Banners, models.Banners.Columns.ID, scan.StructMapper[*models.Banner]())
}

func newPlanReader(db *sql.DB) planReader {
	return NewBaseReader(db, models.OrganizationPlans, models.OrganizationPlans.Columns.ID, scan.StructMapper[*models.OrganizationPlan]())
}

// The two generators with the same parameters.
var bannerGenerators = map[string]func(bannerReader, context.Context, bob.Executor, []SelMod, ...SelMod) chan *BaseGenerator[models.BannerSlice]{
	"Generator":          bannerReader.Generator,
	"StreamingGenerator": bannerReader.StreamingGenerator,
}

var planGenerators = map[string]func(planReader, context.Context, bob.Executor, []SelMod, ...SelMod) chan *BaseGenerator[models.OrganizationPlanSlice]{
	"Generator":          planReader.Generator,
	"StreamingGenerator": planReader.StreamingGenerator,
}

// insertPlans inserts count plans with IDs startID.. that all belong to
// organization 500 and to buyer startID, and removes them after the test.
func insertPlans(t *testing.T, db *sql.DB, startID, count int) {
	t.Helper()
	ctx := context.Background()
	t.Cleanup(func() {
		_, err := db.ExecContext(ctx, "DELETE FROM organization_plans WHERE id >= ? AND id < ?", startID, startID+count)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, "DELETE FROM organization_plan_buyers WHERE id = ?", startID)
		require.NoError(t, err)
	})
	_, err := db.ExecContext(ctx, `INSERT INTO organization_plan_buyers
		(id, company_name, phone_number, email, representative, user_name, postcode, address1, address2)
		VALUES (?, 'c', '', '', '', '', '', '', '')`, startID)
	require.NoError(t, err)
	values := make([]string, count)
	for i := range values {
		values[i] = fmt.Sprintf("(%d, 500, %d, 1, 1, '2030-01-01')", startID+i, startID)
	}
	_, err = db.ExecContext(ctx, `INSERT INTO organization_plans
		(id, organization_id, organization_plan_buyer_id, contract_version, contract_period, contract_expired_at)
		VALUES `+strings.Join(values, ","))
	require.NoError(t, err)
}

func planRange(startID, count int) []SelMod {
	return []SelMod{
		sm.Where(models.OrganizationPlans.Columns.ID.GTE(mysql.Arg(startID))),
		sm.Where(models.OrganizationPlans.Columns.ID.LT(mysql.Arg(startID + count))),
	}
}

func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// hookExec calls before with the number of each query, starting at 1.
type hookExec struct {
	bob.Executor
	n      int
	before func(n int) error
}

func (h *hookExec) QueryContext(ctx context.Context, query string, args ...any) (scan.Rows, error) {
	h.n++
	if err := h.before(h.n); err != nil {
		return nil, err
	}
	return h.Executor.QueryContext(ctx, query, args...)
}

func TestGenerators_Batches(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)

	const startID = 260000
	for _, tc := range []struct {
		count, keysetQueries int
		batches              []int
	}{
		{0, 1, nil},
		{1, 1, []int{1}},
		{999, 1, []int{999}},
		{1000, 2, []int{1000}},
		{1001, 2, []int{1000, 1}},
		{2000, 3, []int{1000, 1000}},
	} {
		t.Run(fmt.Sprintf("%d rows", tc.count), func(t *testing.T) {
			insertBanners(t, db, startID, tc.count)
			defer deleteBannerRange(t, db, startID, tc.count)

			for name, generate := range bannerGenerators {
				t.Run(name, func(t *testing.T) {
					rec := &recordingExec{Executor: bob.NewDB(db)}
					base := bannerRange(startID, tc.count)
					if name == "StreamingGenerator" {
						base = append(base, sm.OrderBy(models.Banners.Columns.ID).Asc())
					}
					var sizes []int
					var ids []int32
					for g := range generate(newBannerReader(db), context.Background(), rec, base) {
						require.NoError(t, g.Err)
						sizes = append(sizes, len(g.Rows))
						for _, r := range g.Rows {
							ids = append(ids, r.ID)
							r.ID = 0 // the consumer owns the rows it got
						}
					}

					assert.Equal(t, tc.batches, sizes, "no empty batch")
					queries := 1
					if name == "Generator" {
						queries = tc.keysetQueries
					}
					assert.Len(t, rec.queries, queries)
					require.Len(t, ids, tc.count)
					for i, id := range ids {
						require.Equal(t, int32(startID+i), id, "every row once, in ascending ID order")
					}
				})
			}
		})
	}
}

func TestGenerator_ZeroAndNegativeIDs(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)
	ctx := context.Background()

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback() //nolint:errcheck // removes the rows
	_, err = tx.ExecContext(ctx, "INSERT INTO banners (id, name) VALUES (-5, 'signed'), (270000, 'signed'), (270001, 'signed')")
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "UPDATE banners SET id = 0 WHERE id = 270001") // an inserted 0 would be numbered
	require.NoError(t, err)

	var ids []int32
	base := []SelMod{sm.Where(models.Banners.Columns.Name.EQ(mysql.Arg("signed")))}
	for g := range newBannerReader(db).Generator(ctx, bob.NewTx(tx), base) {
		require.NoError(t, g.Err)
		for _, r := range g.Rows {
			ids = append(ids, r.ID)
		}
	}
	assert.Equal(t, []int32{-5, 0, 270000}, ids)
}

func TestGenerator_Uint64IDsAboveMaxInt64(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)
	ctx := context.Background()

	const count = 1500
	start := uint64(math.MaxInt64) - 500 // the first batch ends above MaxInt64
	values := make([]string, count)
	for i := range values {
		values[i] = fmt.Sprintf("(%d, 'gen-uint64')", start+uint64(i))
	}
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback() //nolint:errcheck // removes the rows
	_, err = tx.ExecContext(ctx, "INSERT INTO counters (id, name) VALUES "+strings.Join(values, ","))
	require.NoError(t, err)

	reader := NewBaseReaderOf[uint64](db, models.Counters, models.Counters.Columns.ID, scan.StructMapper[*models.Counter]())
	next := start
	for g := range reader.Generator(ctx, bob.NewTx(tx), []SelMod{sm.Where(models.Counters.Columns.Name.EQ(mysql.Arg("gen-uint64")))}) {
		require.NoError(t, g.Err)
		for _, r := range g.Rows {
			require.Equal(t, next, uint64(r.ID))
			next++
		}
	}
	assert.Equal(t, start+count, next)
}

func TestGenerators_LoadsPerBatch(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)

	const startID, count = 100000, 2500
	insertPlans(t, db, startID, count)

	for _, tc := range []struct {
		generator, name string
		load            SelMod
		queries         int
	}{
		{"Generator", "Preload", models.Preload.OrganizationPlan.Organization(), 3},
		{"Generator", "ThenLoad", models.SelectThenLoad.OrganizationPlan.Organization(), 6},
		{"StreamingGenerator", "Preload", models.Preload.OrganizationPlan.Organization(), 1},
		{"StreamingGenerator", "ThenLoad", models.SelectThenLoad.OrganizationPlan.Organization(), 4},
	} {
		t.Run(tc.generator+" "+tc.name, func(t *testing.T) {
			rec := &recordingExec{Executor: bob.NewDB(db)}
			var batches []models.OrganizationPlanSlice
			for g := range planGenerators[tc.generator](newPlanReader(db), context.Background(), rec, planRange(startID, count), tc.load) {
				require.NoError(t, g.Err)
				// Every plan has the same organization. With -race this fails if
				// the generator still writes to one it has sent.
				for _, p := range g.Rows {
					require.Len(t, p.R.Organization.R.OrganizationPlans, len(g.Rows))
				}
				batches = append(batches, g.Rows)
			}

			assert.Len(t, rec.queries, tc.queries)
			require.Len(t, batches, 3)
			total := 0
			for _, rows := range batches {
				total += len(rows)
				assert.Equal(t, int32(500), rows[0].R.Organization.ID)
				assert.Len(t, rows[0].R.Organization.R.OrganizationPlans, len(rows),
					"a sent organization refers to the plans of its batch only")
			}
			assert.Equal(t, count, total)
		})
	}
}

func TestGenerators_NestedThenLoad(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)

	const startID, count = 110000, 1500
	insertPlans(t, db, startID, count)
	loads := func() []SelMod {
		return []SelMod{models.Preload.OrganizationPlan.OrganizationPlanBuyer(
			models.SelectThenLoad.OrganizationPlanBuyer.OrganizationPlans(sm.Limit(3)),
		)}
	}

	for name, generate := range planGenerators {
		t.Run(name+" rejects it", func(t *testing.T) {
			rec := &recordingExec{Executor: bob.NewDB(db)}
			var errs []error
			for g := range generate(newPlanReader(db), context.Background(), rec, planRange(startID, count), loads()...) {
				errs = append(errs, g.Err)
			}
			require.Len(t, errs, 1)
			assert.ErrorContains(t, errs[0], "use GeneratorByID")
			assert.Empty(t, rec.queries, "rejected before any query")
		})
	}

	t.Run("GeneratorByID loads it per batch", func(t *testing.T) {
		rec := &recordingExec{Executor: bob.NewDB(db)}
		total := 0
		for g := range newPlanReader(db).GeneratorByID(context.Background(), rec, planRange(startID, count), loads) {
			require.NoError(t, g.Err)
			total += len(g.Rows)
			assert.Len(t, g.Rows[0].R.OrganizationPlanBuyer.R.OrganizationPlans, 3)
		}
		assert.Equal(t, count, total)
		assert.Len(t, rec.queries, 4, "two batches, each one query and one load")
	})
}

func TestGenerator_RejectsPagingMods(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)

	for name, mod := range map[string]SelMod{
		"order":  sm.OrderBy(models.Banners.Columns.ID).Desc(),
		"limit":  sm.Limit(5),
		"offset": sm.Offset(5),
		"union":  sm.Union(models.Banners.Query()),
	} {
		for where, mods := range map[string][2][]SelMod{"base": {{mod}, nil}, "loads": {nil, {mod}}} {
			t.Run(name+" in "+where, func(t *testing.T) {
				rec := &recordingExec{Executor: bob.NewDB(db)}
				var errs []error
				for g := range newBannerReader(db).Generator(context.Background(), rec, mods[0], mods[1]...) {
					errs = append(errs, g.Err)
				}
				require.Len(t, errs, 1)
				assert.Error(t, errs[0])
				assert.Empty(t, rec.queries, "rejected before any query")
			})
		}
	}
}

func TestGenerators_QueryError(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)

	for name, generate := range bannerGenerators {
		t.Run(name, func(t *testing.T) {
			var errs []error
			for g := range generate(newBannerReader(db), context.Background(), bob.NewDB(db), []SelMod{sm.Where(mysql.Raw("no_such_column = 1"))}) {
				errs = append(errs, g.Err)
			}
			require.Len(t, errs, 1)
			assert.ErrorContains(t, errs[0], name)
			assert.Equal(t, 0, db.Stats().InUse)
		})
	}
}

func TestGenerator_ErrorInLaterBatch(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)

	const startID, count = 280000, 1500
	insertBanners(t, db, startID, count)
	defer deleteBannerRange(t, db, startID, count)

	boom := errors.New("boom")
	exec := &hookExec{Executor: bob.NewDB(db), before: func(n int) error {
		if n == 2 {
			return boom
		}
		return nil
	}}
	var got []*BaseGenerator[models.BannerSlice]
	for g := range newBannerReader(db).Generator(context.Background(), exec, bannerRange(startID, count)) {
		got = append(got, g)
	}
	require.Len(t, got, 2)
	assert.Len(t, got[0].Rows, 1000)
	assert.ErrorIs(t, got[1].Err, boom)
}

func TestStreamingGenerator_ConnectionLost(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)
	ctx := context.Background()

	const startID, count = 290000, 1000
	insertBanners(t, db, startID, count)
	defer deleteBannerRange(t, db, startID, count)

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback() //nolint:errcheck // the connection is killed
	var connID int
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&connID))

	// 1000 x 1000 rows: more than the socket buffers hold, so the server is
	// still sending when its connection is killed.
	base := append(bannerRange(startID, count),
		sm.CrossJoin(models.Banners.NameExpr()).As("other"),
		sm.Where(mysql.Raw("other.id >= ? AND other.id < ?", startID, startID+count)))
	ch := newBannerReader(db).StreamingGenerator(ctx, bob.NewTx(tx), base)

	first := <-ch
	require.NoError(t, first.Err)
	require.Len(t, first.Rows, 1000)
	_, err = db.ExecContext(ctx, fmt.Sprintf("KILL %d", connID))
	require.NoError(t, err)

	rows := len(first.Rows)
	var errs []error
	for g := range ch {
		if g.Err != nil {
			errs = append(errs, g.Err)
			continue
		}
		require.Empty(t, errs, "no batch after the error")
		rows += len(g.Rows)
	}
	require.Len(t, errs, 1, "a lost connection is an error, not the end of the rows")
	assert.Less(t, rows, count*count)
}

func TestGenerators_StopEarly(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)

	const startID, count = 300000, 5000
	insertBanners(t, db, startID, count)
	defer deleteBannerRange(t, db, startID, count)

	for _, tc := range []struct {
		name  string
		held  int
		reads bool
	}{
		{"Generator", 0, false},
		{"Generator", 0, true},
		{"StreamingGenerator", 1, false},
		{"StreamingGenerator", 1, true},
	} {
		t.Run(fmt.Sprintf("%s, consumer reads on: %v", tc.name, tc.reads), func(t *testing.T) {
			sends, done := make(chan struct{}, 10), make(chan struct{})
			generatorBeforeSend = func() { sends <- struct{}{} }
			generatorDone = func() { close(done) }
			t.Cleanup(func() { generatorBeforeSend, generatorDone = nil, nil })

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ch := bannerGenerators[tc.name](newBannerReader(db), ctx, bob.NewDB(db), bannerRange(startID, count))

			require.Len(t, (<-ch).Rows, 1000)
			// The second batch is in the buffer, the third waits for room.
			for range 3 {
				waitFor(t, sends, "a send")
			}
			assert.Equal(t, tc.held, db.Stats().InUse, "connections held while the consumer works")

			cancel()
			waitFor(t, done, "the goroutine to end")
			assert.Eventually(t, func() bool { return db.Stats().InUse == 0 }, 5*time.Second, 10*time.Millisecond,
				"no connection is held after the generator stops")

			if tc.reads {
				var last *BaseGenerator[models.BannerSlice]
				for g := range ch {
					last = g
				}
				require.NotNil(t, last)
				assert.ErrorIs(t, last.Err, context.Canceled, "a stop differs from the end of the rows")
			}
		})
	}
}

func TestGenerator_RowsChangeBetweenBatches(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)
	ctx := context.Background()

	const startID, count = 310000, 2000
	insertBanners(t, db, startID, count)
	defer deleteBannerRange(t, db, startID, count+1)

	exec := &hookExec{Executor: bob.NewDB(db), before: func(n int) error {
		if n != 2 {
			return nil
		}
		// Remove two rows already read, the last one included, and one not read
		// yet, and add one at the end. An OFFSET would now skip rows.
		_, err := db.ExecContext(ctx, "DELETE FROM banners WHERE id IN (?, ?, ?)", startID, startID+999, startID+1500)
		if err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, "INSERT INTO banners (id, name) VALUES (?, 'gen')", startID+count)
		return err
	}}
	seen := map[int32]int{}
	for g := range newBannerReader(db).Generator(ctx, exec, bannerRange(startID, count+1)) {
		require.NoError(t, g.Err)
		for _, r := range g.Rows {
			seen[r.ID]++
		}
	}
	assert.Len(t, seen, count, "all but the removed unread row, and the added one")
	assert.NotContains(t, seen, int32(startID+1500))
	assert.Contains(t, seen, int32(startID+count))
	for id, n := range seen {
		require.Equal(t, 1, n, "ID %d sent once", id)
	}
}

func TestGenerators_ThenLoadInTransaction(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)
	ctx := context.Background()

	const startID, count = 120000, 1500
	insertPlans(t, db, startID, count)

	run := func(t *testing.T, name string, count int) (rows int, last error) {
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer tx.Rollback() //nolint:errcheck // read only
		load := models.SelectThenLoad.OrganizationPlan.Organization()
		for g := range planGenerators[name](newPlanReader(db), ctx, bob.NewTx(tx), planRange(startID, count), load) {
			rows += len(g.Rows)
			last = g.Err
		}
		return rows, last
	}

	t.Run("Generator", func(t *testing.T) {
		rows, err := run(t, "Generator", count)
		require.NoError(t, err)
		assert.Equal(t, count, rows)
	})
	t.Run("StreamingGenerator", func(t *testing.T) {
		rows, err := run(t, "StreamingGenerator", count)
		assert.Error(t, err, "the cursor holds the transaction's only connection")
		assert.Zero(t, rows)
	})
	t.Run("StreamingGenerator, exactly one batch", func(t *testing.T) {
		rows, err := run(t, "StreamingGenerator", GeneratorBatchSize)
		require.NoError(t, err, "the cursor is closed before the last batch loads")
		assert.Equal(t, GeneratorBatchSize, rows)
	})
}

// hookedBanner has a hook on the row; its plain slice type has none.
type hookedBanner struct {
	ID     int32 `db:"id"`
	Hooked int   `db:"-"`
}

func (b *hookedBanner) AfterQueryHook(context.Context, bob.Executor, bob.QueryType) error {
	b.Hooked++
	return nil
}

func TestStreamingGenerator_RowHook(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)

	const startID, count = 320000, 1001
	insertBanners(t, db, startID, count)
	defer deleteBannerRange(t, db, startID, count)

	view := mysql.NewView[*hookedBanner]("banners", models.Banners.Columns)
	reader := NewBaseReader[*hookedBanner, []*hookedBanner](db, view, models.Banners.Columns.ID, scan.StructMapper[*hookedBanner]())
	total := 0
	for g := range reader.StreamingGenerator(context.Background(), bob.NewDB(db), bannerRange(startID, count)) {
		require.NoError(t, g.Err)
		for _, r := range g.Rows {
			require.Equal(t, 1, r.Hooked, "the hook runs once per row")
			total++
		}
	}
	assert.Equal(t, count, total)
}

// brokenRowsExec returns rows that fail after the first n.
type brokenRowsExec struct {
	bob.Executor
	n   int
	err error
}

type brokenRows struct {
	scan.Rows
	left int
	err  error
}

func (e brokenRowsExec) QueryContext(ctx context.Context, query string, args ...any) (scan.Rows, error) {
	rows, err := e.Executor.QueryContext(ctx, query, args...)
	return &brokenRows{Rows: rows, left: e.n, err: e.err}, err
}

func (r *brokenRows) Next() bool {
	r.left--
	return r.left >= 0 && r.Rows.Next()
}

func (r *brokenRows) Err() error { return r.err }

func TestStreamingGenerator_ErrorAfterFullBatch(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)

	const startID, count = 330000, 1500
	insertBanners(t, db, startID, count)
	defer deleteBannerRange(t, db, startID, count)

	exec := brokenRowsExec{Executor: bob.NewDB(db), n: 1000, err: errors.New("lost")}
	var got []*BaseGenerator[models.BannerSlice]
	for g := range newBannerReader(db).StreamingGenerator(context.Background(), exec, bannerRange(startID, count)) {
		got = append(got, g)
	}
	require.Len(t, got, 2)
	assert.Len(t, got[0].Rows, 1000, "a full batch is sent although reading past it failed")
	assert.ErrorIs(t, got[1].Err, exec.err)
}

func TestBaseReader_GeneratorByID_StartsAfterLoads(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)

	rec := &recordingExec{Executor: bob.NewDB(db)}
	replaceWhere := func() []SelMod {
		return []SelMod{bob.ModFunc[*dialect.SelectQuery](func(q *dialect.SelectQuery) { q.Where.Conditions = nil })}
	}
	for g := range newBannerReader(db).GeneratorByID(context.Background(), rec, bannerRange(340000, 1), replaceWhere) {
		require.NoError(t, g.Err)
	}
	require.NotEmpty(t, rec.queries)
	assert.Contains(t, rec.queries[0], "`banners`.`id` > ?", "loads cannot drop the first batch's lower bound")
}
