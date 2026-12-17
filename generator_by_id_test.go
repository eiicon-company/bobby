package bobby

import (
	"context"
	"database/sql"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stephenafamo/bob"
	"github.com/stephenafamo/bob/dialect/mysql"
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
			for g := range reader.GeneratorByID(context.Background(), rec, bannerRange(startID, tc.count)) {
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
	for g := range reader.GeneratorByID(context.Background(), rec, bannerRange(startID, 1001)) {
		require.NoError(t, g.Err)
	}

	require.Len(t, rec.queries, 2)
	first := strings.Join(strings.Fields(rec.queries[0]), " ")
	second := strings.Join(strings.Fields(rec.queries[1]), " ")
	assert.Contains(t, first, "ORDER BY `banners`.`id` ASC LIMIT 1000")
	assert.NotContains(t, first, "`banners`.`id` > ")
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

	ctx, cancel := context.WithCancel(context.Background())
	ch := reader.GeneratorByID(ctx, bob.NewDB(db), bannerRange(startID, 3000))

	g := <-ch
	require.NoError(t, g.Err)
	require.Len(t, g.Rows, 1000)

	// Wait until the generator has read the second batch and is waiting to
	// send it, then the consumer stops reading and cancels, as a range loop
	// that returns early with a deferred cancel does. It never reads ch again.
	require.Eventually(t, generatorSending, 5*time.Second, time.Millisecond)
	cancel()

	assert.Eventually(t, func() bool { return !generatorRunning() }, 5*time.Second, 10*time.Millisecond,
		"the generator goroutine ends although nobody reads the channel")
	assert.Eventually(t, func() bool { return db.Stats().InUse == 0 }, 5*time.Second, 10*time.Millisecond,
		"no connection is held after the generator stops")
}

// generatorRunning reports whether a GeneratorByID goroutine is alive.
func generatorRunning() bool {
	return len(generatorStacks()) > 0
}

// generatorSending reports whether a GeneratorByID goroutine is blocked
// sending on its channel.
func generatorSending() bool {
	for _, st := range generatorStacks() {
		if strings.Contains(st, "[select]") || strings.Contains(st, "[chan send]") {
			return true
		}
	}
	return false
}

func generatorStacks() []string {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	var found []string
	for _, st := range strings.Split(string(buf[:n]), "\n\n") {
		if strings.Contains(st, ").GeneratorByID.func") {
			found = append(found, st)
		}
	}
	return found
}

func TestBaseReader_GeneratorByID_QueryError(t *testing.T) {
	db, err := dbMain.Conn()
	require.NoError(t, err)
	reader := NewBaseReader(db, models.Banners, models.Banners.Columns.ID, scan.StructMapper[*models.Banner]())

	var errs []error
	for g := range reader.GeneratorByID(context.Background(), bob.NewDB(db), []SelMod{sm.Where(mysql.Raw("no_such_column = 1"))}) {
		errs = append(errs, g.Err)
	}
	require.Len(t, errs, 1)
	assert.Error(t, errs[0])
}
