// Package bobby base reader implementation
package bobby

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"slices"

	"github.com/getsentry/sentry-go"
	"github.com/stephenafamo/bob"
	"github.com/stephenafamo/bob/dialect/mysql"
	"github.com/stephenafamo/bob/dialect/mysql/dialect"
	sm "github.com/stephenafamo/bob/dialect/mysql/sm"
	"github.com/stephenafamo/bob/orm"
	"github.com/stephenafamo/scan"
	"golang.org/x/xerrors"
)

// TableQuerier represents the Query method that Bob ORM tables have
// This is what models.Banners and other tables implement
type TableQuerier[T any, S ~[]T] interface {
	Query(...SelMod) *mysql.ViewQuery[T, S]
}

// BaseReaderOf provides common read operations for Bob ORM repositories whose
// primary key has the Go type ID.
type BaseReaderOf[M any, S ~[]T, T any, ID IDType] interface {
	// Connection
	Conn() *sql.DB

	// Find retrieves a single record by ID
	Find(context.Context, bob.Executor, ID, ...SelMod) (T, error)
	// FindBy retrieves a single record by conditions
	FindBy(context.Context, bob.Executor, []SelMod, ...SelMod) (T, error)
	// FindPreload retrieves a single record with eager loading [DEPRECATED] use Find instead.
	FindPreload(context.Context, bob.Executor, ID, ...SelMod) (T, error)
	// FirstBy picks the first row up
	FirstBy(context.Context, bob.Executor, []SelMod, ...SelMod) (T, error)
	// LastBy picks the last row up
	LastBy(context.Context, bob.Executor, []SelMod, ...SelMod) (T, error)

	// All returns all records with ordering
	All(context.Context, bob.Executor, ...SelMod) (S, error)
	// AllPreload returns all records with eager loading
	AllPreload(context.Context, bob.Executor, ...SelMod) (S, error)
	// ListBy retrieves records by conditions with ordering
	ListBy(context.Context, bob.Executor, []SelMod, ...SelMod) (S, error)
	// SliceBy retrieves records by conditions without default ordering
	SliceBy(context.Context, bob.Executor, []SelMod, ...SelMod) (S, error)
	// ListByIDs retrieves records by IDs
	ListByIDs(context.Context, bob.Executor, []ID, ...SelMod) (S, error)
	// ListPagerBy is pagination retriever with eager preloading
	ListPagerBy(context.Context, bob.Executor, []SelMod, int, int, ...SelMod) (S, int, error)
	// SlicePagerBy is pagination retriever without default ordering
	SlicePagerBy(context.Context, bob.Executor, []SelMod, int, int, ...SelMod) (S, int, error)

	// Exists checks if a record exists
	Exists(context.Context, bob.Executor, ID) (bool, error)

	// Generator returns an iterator channel that iterates large datasets using ID-based pagination
	// This is more reliable for long-running operations as it uses separate queries per batch,
	// avoiding connection timeout issues that can occur with cursor-based streaming.
	// base: base query modifiers (WHERE, etc.)
	// loads: additional modifiers for eager loading
	Generator(context.Context, bob.Executor, []SelMod, ...SelMod) chan *BaseGenerator[S]

	// StreamingGenerator returns an iterator channel that streams large datasets using a cursor
	// Uses a single SQL query with cursor-based streaming (memory efficient but requires long-lived connection)
	// WARNING: May cause "invalid connection" errors for very large datasets due to connection timeout
	// Prefer Generator() for long-running batch operations
	// base: base query modifiers (WHERE, etc.)
	// loads: additional modifiers for eager loading
	StreamingGenerator(context.Context, bob.Executor, []SelMod, ...SelMod) chan *BaseGenerator[S]

	// GeneratorByID is Generator with loads built anew for each batch, which a
	// Preload with a nested ThenLoad needs
	GeneratorByID(ctx context.Context, exec bob.Executor, base []SelMod, loads func() []SelMod) chan *BaseGenerator[S]
}

// GeneratorBatchSize is the number of rows the generators send per batch.
const GeneratorBatchSize = 1000

// BaseReader is BaseReaderOf with int IDs.
type BaseReader[M any, S ~[]T, T any] = BaseReaderOf[M, S, T, int]

// baseReader implements read operations using Bob ORM tables
type baseReader[T any, S ~[]T, ID IDType] struct {
	db       *sql.DB
	table    TableQuerier[T, S]
	idColumn IDColumn
	mapper   scan.Mapper[T] // Mapper function for cursor operations
}

// NewBaseReader creates a new base reader
func NewBaseReader[T any, S ~[]T](
	db *sql.DB,
	table TableQuerier[T, S],
	idColumn IDColumn,
	mapper scan.Mapper[T],
) BaseReader[T, S, T] {
	return NewBaseReaderOf[int](db, table, idColumn, mapper)
}

// NewBaseReaderOf is NewBaseReader for a primary key of the Go type ID.
func NewBaseReaderOf[ID IDType, T any, S ~[]T](
	db *sql.DB,
	table TableQuerier[T, S],
	idColumn IDColumn,
	mapper scan.Mapper[T],
) BaseReaderOf[T, S, T, ID] {
	return &baseReader[T, S, ID]{
		db:       db,
		table:    table,
		idColumn: idColumn,
		mapper:   mapper,
	}
}

// Conn returns the database connection
func (b *baseReader[T, S, ID]) Conn() *sql.DB {
	return b.db
}

// Find retrieves a single record by ID
func (b *baseReader[T, S, ID]) Find(ctx context.Context, tx bob.Executor, id ID, loads ...SelMod) (T, error) {
	var zero T
	span := sentry.StartSpan(ctx, fmt.Sprintf("db.repo.base.%T.Find", zero))
	ctx = span.Context()
	defer span.Finish()

	mods := []SelMod{sm.Where(b.idColumn.EQ(mysql.Arg(id)))}
	mods = append(mods, loads...)

	r, err := b.table.Query(mods...).One(ctx, tx)
	if err != nil {
		return zero, xerrors.Errorf("Find id=%d: %w", id, err)
	}
	return r, nil
}

// limitOne asks the database for one row. One() adds no LIMIT, and the driver
// reads every remaining matching row when the rows are closed. Applied last,
// it replaces any limit the caller passed, as SQLBoiler's One() does. With
// UNION, INTERSECT or EXCEPT it limits the combined result, not the first
// query, so the set operation still sees every row of each side.
var limitOne = bob.ModFunc[*dialect.SelectQuery](func(q *dialect.SelectQuery) {
	if len(q.Combines.Queries) > 0 {
		q.CombinedLimit.SetLimit(1)
		return
	}
	q.Limit.SetLimit(1)
})

// FindBy retrieves a single record by conditions
func (b *baseReader[T, S, ID]) FindBy(ctx context.Context, tx bob.Executor, where []SelMod, loads ...SelMod) (T, error) {
	var zero T
	span := sentry.StartSpan(ctx, fmt.Sprintf("db.repo.base.%T.FindBy", zero))
	ctx = span.Context()
	defer span.Finish()

	mods := append([]SelMod{}, where...)
	mods = append(mods, loads...)
	mods = append(mods, limitOne)

	r, err := b.table.Query(mods...).One(ctx, tx)
	if err != nil {
		return zero, xerrors.Errorf("FindBy: %w", err)
	}
	return r, nil
}

// FindPreload retrieves a single record with eager loading. [DEPRECATED] use Find instead.
func (b *baseReader[T, S, ID]) FindPreload(ctx context.Context, tx bob.Executor, id ID, loads ...SelMod) (T, error) {
	var zero T
	span := sentry.StartSpan(ctx, fmt.Sprintf("db.repo.base.%T.FindPreload", zero))
	ctx = span.Context()
	defer span.Finish()

	return b.Find(ctx, tx, id, loads...)
}

// FirstBy picks the first row up
func (b *baseReader[T, S, ID]) FirstBy(ctx context.Context, tx bob.Executor, where []SelMod, loads ...SelMod) (T, error) {
	var zero T
	span := sentry.StartSpan(ctx, fmt.Sprintf("db.repo.base.%T.FirstBy", zero))
	ctx = span.Context()
	defer span.Finish()

	mods := []SelMod{sm.OrderBy(b.idColumn.String()).Asc(), sm.Limit(1)}
	mods = append(mods, where...)
	return b.FindBy(ctx, tx, mods, loads...)
}

// LastBy picks the last row up
func (b *baseReader[T, S, ID]) LastBy(ctx context.Context, tx bob.Executor, where []SelMod, loads ...SelMod) (T, error) {
	var zero T
	span := sentry.StartSpan(ctx, fmt.Sprintf("db.repo.base.%T.LastBy", zero))
	ctx = span.Context()
	defer span.Finish()

	mods := []SelMod{sm.OrderBy(b.idColumn.String()).Desc(), sm.Limit(1)}
	mods = append(mods, where...)
	return b.FindBy(ctx, tx, mods, loads...)
}

// All returns all records with ordering
func (b *baseReader[T, S, ID]) All(ctx context.Context, tx bob.Executor, loads ...SelMod) (S, error) {
	var zero S
	span := sentry.StartSpan(ctx, fmt.Sprintf("db.repo.base.%T.All", zero))
	ctx = span.Context()
	defer span.Finish()

	// Create new slice to avoid modifying caller's underlying array
	mods := append([]SelMod{}, loads...)
	mods = append(mods, sm.OrderBy(b.idColumn.String()).Desc())
	r, err := b.table.Query(mods...).All(ctx, tx)
	if err != nil {
		return zero, xerrors.Errorf("All: %w", err)
	}
	return r, nil
}

// AllPreload returns all records with eager loading
func (b *baseReader[T, S, ID]) AllPreload(ctx context.Context, tx bob.Executor, loads ...SelMod) (S, error) {
	return b.All(ctx, tx, loads...)
}

// ListBy retrieves records by conditions with ordering
func (b *baseReader[T, S, ID]) ListBy(ctx context.Context, tx bob.Executor, where []SelMod, loads ...SelMod) (S, error) {
	var zero S
	span := sentry.StartSpan(ctx, fmt.Sprintf("db.repo.base.%T.ListBy", zero))
	ctx = span.Context()
	defer span.Finish()

	mods := append([]SelMod{}, where...)
	mods = append(mods, loads...)
	mods = append(mods, sm.OrderBy(b.idColumn.String()).Desc())

	r, err := b.table.Query(mods...).All(ctx, tx)
	if err != nil {
		return zero, xerrors.Errorf("ListBy: %w", err)
	}
	return r, nil
}

// SliceBy retrieves records by conditions without default ordering
func (b *baseReader[T, S, ID]) SliceBy(ctx context.Context, tx bob.Executor, where []SelMod, loads ...SelMod) (S, error) {
	var zero S
	span := sentry.StartSpan(ctx, fmt.Sprintf("db.repo.base.%T.SliceBy", zero))
	ctx = span.Context()
	defer span.Finish()

	mods := append([]SelMod{}, where...)
	mods = append(mods, loads...)

	r, err := b.table.Query(mods...).All(ctx, tx)
	if err != nil {
		return zero, xerrors.Errorf("SliceBy: %w", err)
	}
	return r, nil
}

// ListByIDs retrieves records by IDs
func (b *baseReader[T, S, ID]) ListByIDs(ctx context.Context, tx bob.Executor, ids []ID, loads ...SelMod) (S, error) {
	var zero S
	if len(ids) == 0 {
		// Return empty slice for empty IDs, not an error
		return zero, nil
	}
	span := sentry.StartSpan(ctx, fmt.Sprintf("db.repo.base.%T.ListByIDs", zero))
	ctx = span.Context()
	defer span.Finish()

	// Convert the IDs to expressions for Bob ORM
	idExprs := make([]bob.Expression, len(ids))
	for i, id := range ids {
		idExprs[i] = mysql.Arg(id)
	}

	mods := []SelMod{
		sm.Where(b.idColumn.In(idExprs...)),
	}
	return b.ListBy(ctx, tx, mods, loads...)
}

// ListPagerBy is pagination retriever with eager preloading
func (b *baseReader[T, S, ID]) ListPagerBy(ctx context.Context, tx bob.Executor, where []SelMod, limit, offset int, loads ...SelMod) (S, int, error) {
	var zero S
	span := sentry.StartSpan(ctx, fmt.Sprintf("db.repo.base.%T.ListPagerBy", zero))
	ctx = span.Context()
	defer span.Finish()

	// Count total records
	total, err := b.table.Query(where...).Count(ctx, tx)
	if err != nil {
		return zero, 0, xerrors.Errorf("ListPagerBy count: %w", err)
	}

	// Get paginated records
	mods := append([]SelMod{}, where...)
	mods = append(mods, sm.Limit(int64(limit)), sm.Offset(int64(offset)))

	rr, err := b.ListBy(ctx, tx, mods, loads...)
	if err != nil {
		return zero, 0, xerrors.Errorf("ListPagerBy list: %w", err)
	}

	return rr, int(total), nil
}

// SlicePagerBy is pagination retriever without default ordering
func (b *baseReader[T, S, ID]) SlicePagerBy(ctx context.Context, tx bob.Executor, where []SelMod, limit, offset int, loads ...SelMod) (S, int, error) {
	var zero S
	span := sentry.StartSpan(ctx, fmt.Sprintf("db.repo.base.%T.SlicePagerBy", zero))
	ctx = span.Context()
	defer span.Finish()

	// Count total records
	total, err := b.table.Query(where...).Count(ctx, tx)
	if err != nil {
		return zero, 0, xerrors.Errorf("SlicePagerBy count: %w", err)
	}

	// Get paginated records
	mods := append([]SelMod{}, where...)
	mods = append(mods, sm.Limit(int64(limit)), sm.Offset(int64(offset)))

	rr, err := b.SliceBy(ctx, tx, mods, loads...)
	if err != nil {
		return zero, 0, xerrors.Errorf("SlicePagerBy slice: %w", err)
	}

	return rr, int(total), nil
}

// Exists checks if a record exists
func (b *baseReader[T, S, ID]) Exists(ctx context.Context, tx bob.Executor, id ID) (bool, error) {
	ex, err := b.table.Query(sm.Where(b.idColumn.EQ(mysql.Arg(id)))).Exists(ctx, tx)
	if err != nil {
		return false, xerrors.Errorf("Exists id=%d: %w", id, err)
	}
	return ex, nil
}

// Generator returns an iterator channel that iterates large datasets using ID-based pagination
// This approach is more reliable for long-running operations as it:
// 1. Executes separate queries per batch (avoids connection timeout)
// 2. Uses "id > ?" pagination for efficient batch retrieval
// 3. Processes GeneratorBatchSize rows per batch
// 4. Respects context cancellation
//
// The rows come in ascending ID order. No connection of the pool is held
// between batches; a transaction passed as tx holds its own. Eager loads add
// their own queries per batch. A row inserted or deleted during the iteration
// is sent or not depending on whether its batch has been read.
//
// base must only filter, and loads only load: an ORDER BY, LIMIT, OFFSET or
// set operation in them would break the paging and is an error. They are
// checked as applied to the query; a contextual mod or a query hook that
// changes the query when it is built is not checked and must not page it or
// add a raw "a OR b". Each WHERE condition base and loads add is put in
// parentheses, so theirs stays one condition. The model's ID field must
// hold the id column. A join that returns one ID on several rows can lose that
// ID's rows past a batch boundary, since the next batch starts after that ID.
//
// loads are reused for every batch. A Preload with a nested ThenLoad keeps the
// models it loaded, so it is an error here; use GeneratorByID for it. One in the
// mods of a ThenLoad is not detected.
//
// No empty batch is sent. An error, ctx's included, is the last item before
// the channel closes; when ctx ends, it may replace a batch not yet received. A
// consumer that stops reading must cancel ctx.
func (b *baseReader[T, S, ID]) Generator(ctx context.Context, tx bob.Executor, base []SelMod, loads ...SelMod) chan *BaseGenerator[S] {
	ch := make(chan *BaseGenerator[S], 1)

	go func() {
		defer close(ch)
		if generatorDone != nil {
			defer generatorDone()
		}

		err := b.eachBatchByID(ctx, tx, base, func() []SelMod { return loads }, false, nil, func(rows S) bool {
			return len(rows) == 0 || sendBatch(ctx, ch, rows)
		})
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			sendLastError(ctx, ch, xerrors.Errorf("Generator: %w", err))
		}
	}()

	return ch
}

// GeneratorByID is Generator, except that:
//   - loads, which may be nil, is called for each batch, so it can hold a bob
//     Preload with a nested ThenLoad, which must not be reused across queries;
//   - it reads only IDs above -1;
//   - every batch is sent, including an empty last one when the row count is 0
//     or a multiple of GeneratorBatchSize;
//   - when ctx ends, the channel closes without an error: check ctx.Err() after
//     the loop to tell that from the end of the rows.
func (b *baseReader[T, S, ID]) GeneratorByID(ctx context.Context, tx bob.Executor, base []SelMod, loads func() []SelMod) chan *BaseGenerator[S] {
	ch := make(chan *BaseGenerator[S])

	go func() {
		defer close(ch)
		if generatorDone != nil {
			defer generatorDone()
		}

		err := b.eachBatchByID(ctx, tx, base, loads, true, mysql.Arg(-1), func(rows S) bool {
			return sendBatch(ctx, ch, rows)
		})
		if err != nil && ctx.Err() == nil {
			select {
			case ch <- &BaseGenerator[S]{Err: xerrors.Errorf("GeneratorByID: %w", err)}:
			case <-ctx.Done():
			}
		}
	}()

	return ch
}

// eachBatchByID calls yield with each batch of rows in ascending ID order,
// until yield returns false. The next ID is read before yield, so the consumer
// may change the rows. freshLoads tells that loads builds new mods per call.
// after, unless nil, is the ID the first batch starts after.
func (b *baseReader[T, S, ID]) eachBatchByID(ctx context.Context, tx bob.Executor, base []SelMod, loads func() []SelMod, freshLoads bool, after bob.Expression, yield func(S) bool) error {
	if !hasIDField[T]() {
		var zero T
		return xerrors.Errorf("%T has no integer ID field to page by", zero)
	}

	// guard runs after base and loads, on the real query: it records whether
	// they page the rows and puts each WHERE condition in parentheses.
	var guardErr error
	guard := bob.ModFunc[*dialect.SelectQuery](func(q *dialect.SelectQuery) {
		guardErr = checkPagingFree(q)
		if guardErr == nil && !freshLoads && hasNestedLoad(q.GetLoaders()) {
			guardErr = xerrors.New("a Preload with a nested ThenLoad cannot be reused across batches; use GeneratorByID")
		}
		for i, c := range q.Where.Conditions {
			switch c := c.(type) {
			case bob.Expression:
				q.Where.Conditions[i] = mysql.Group(c)
			case string:
				q.Where.Conditions[i] = mysql.Group(mysql.Raw(c))
			case []byte:
				q.Where.Conditions[i] = mysql.Group(mysql.Raw(string(c)))
			}
		}
	})

	var last ID
	for first := true; ; first = false {
		if err := ctx.Err(); err != nil {
			return err
		}

		mods := append([]SelMod{}, base...)
		if loads != nil {
			mods = append(mods, loads()...)
		}
		mods = append(mods, guard)
		if after != nil {
			mods = append(mods, sm.Where(b.idColumn.GT(after)))
		}
		mods = append(mods, sm.OrderBy(b.idColumn.String()).Asc(), sm.Limit(GeneratorBatchSize))

		query := b.table.Query(mods...) // applies the mods, guard included
		if guardErr != nil {
			return xerrors.Errorf("base or loads: %w", guardErr)
		}
		rows, err := query.All(ctx, tx)
		if err != nil {
			return err
		}

		// Send no batch whose ID does not advance: it would repeat rows
		// already sent.
		full := len(rows) >= GeneratorBatchSize
		if full {
			next, err := extractID[ID](rows[len(rows)-1])
			if err == nil && !first && next <= last {
				err = xerrors.Errorf("ID %d of the last row does not advance past %d; is the model's ID field the id column?", next, last)
			}
			if err != nil {
				return xerrors.Errorf("last ID: %w", err)
			}
			last, after = next, mysql.Arg(next)
		}

		if !yield(rows) || !full {
			return nil
		}
	}
}

// StreamingGenerator returns an iterator channel that streams large datasets using a cursor
// Uses a single SQL query with cursor-based streaming (memory efficient but requires long-lived connection)
//
// WARNING: May cause "invalid connection" errors for very large datasets due to connection timeout:
// the server ends the query when a slow consumer blocks its writes longer than net_write_timeout.
// Prefer Generator() for long-running batch operations.
//
// This implementation:
// 1. Executes a single SQL query, in the order base gives
// 2. Streams the rows, holding one connection until the last one is read
// 3. Sends them in batches of GeneratorBatchSize; no empty batch is sent
// 4. Respects context cancellation
//
// A loader gets the batch's slice, as with All, not each row. A ThenLoad thus
// runs one query per batch, on a second connection while the cursor is open. In
// a transaction, which has only one, it fails for more than one batch; in a
// pool it waits for a free connection, until ctx ends if open cursors hold all. Use
// Generator there. A Preload shares its related models within a batch only. A
// Preload with a nested ThenLoad is an error; use GeneratorByID for it. One in
// the mods of a ThenLoad is not detected.
//
// An error, ctx's included, is the last item before the channel closes; rows
// read since the last full batch are then not sent, and when ctx ends the error
// may replace a batch not yet received. A consumer that stops
// reading must cancel ctx, or the connection stays held.
func (b *baseReader[T, S, ID]) StreamingGenerator(ctx context.Context, tx bob.Executor, base []SelMod, loads ...SelMod) chan *BaseGenerator[S] {
	ch := make(chan *BaseGenerator[S], 1)

	go func() {
		defer close(ch)
		if generatorDone != nil {
			defer generatorDone()
		}

		err := b.eachBatchByCursor(ctx, tx, append(append([]SelMod{}, base...), loads...), func(rows S) bool {
			return sendBatch(ctx, ch, rows)
		})
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		if err != nil {
			sendLastError(ctx, ch, xerrors.Errorf("StreamingGenerator: %w", err))
		}
	}()

	return ch
}

// eachBatchByCursor runs one query and calls yield with each batch of its rows,
// until yield returns false. It does what bob.Cursor does, but per batch: the
// loaders run once for the batch instead of once per row, and the mapper starts
// anew. bob's Preload mapper shares a related model between rows and appends to
// it, so one kept for the whole cursor would change models already sent.
func (b *baseReader[T, S, ID]) eachBatchByCursor(ctx context.Context, tx bob.Executor, mods []SelMod, yield func(S) bool) error {
	query := b.table.Query(mods...)
	if hasNestedLoad(query.GetLoaders()) {
		return xerrors.New("a Preload with a nested ThenLoad cannot be used with a cursor; use GeneratorByID")
	}

	ctx, err := query.RunHooks(ctx, tx)
	if err != nil {
		return err
	}
	stmt, args, err := query.Build(ctx)
	if err != nil {
		return err
	}

	mapper := scan.Mod(b.mapper, query.GetMapperMods()...)
	var restart func()
	cursor, err := scan.Cursor(ctx, tx, func(ctx context.Context, cols []string) (scan.BeforeFunc, func(any) (T, error)) {
		var before scan.BeforeFunc
		var after func(any) (T, error)
		restart = func() { before, after = mapper(ctx, slices.Clone(cols)) }
		restart()
		return func(r *scan.Row) (any, error) { return before(r) }, func(link any) (T, error) { return after(link) }
	}, stmt, args...)
	if err != nil {
		return err
	}
	defer cursor.Close()

	send := func(rows S) (bool, error) {
		for _, loader := range query.GetLoaders() {
			if err := loader.Load(ctx, tx, rows); err != nil {
				return false, err
			}
		}
		if h, ok := any(rows).(bob.HookableType); ok {
			if err := h.AfterQueryHook(ctx, tx, query.Type()); err != nil {
				return false, err
			}
			return yield(rows), nil
		}
		for _, row := range rows {
			if h, ok := any(row).(bob.HookableType); ok {
				if err := h.AfterQueryHook(ctx, tx, query.Type()); err != nil {
					return false, err
				}
			}
		}
		return yield(rows), nil
	}

	rows := make(S, 0, GeneratorBatchSize)
	for cursor.Next() {
		if len(rows) == GeneratorBatchSize {
			if ok, err := send(rows); !ok || err != nil {
				return err
			}
			rows = make(S, 0, GeneratorBatchSize)
			restart()
		}
		row, err := cursor.Get()
		if err != nil {
			return err
		}
		rows = append(rows, row)
	}
	// Free the connection before the last batch loads. A full batch is sent even
	// if reading past it failed.
	readErr := cursor.Err()
	if err := cursor.Close(); readErr == nil {
		readErr = err
	}
	if len(rows) == 0 || (readErr != nil && len(rows) < GeneratorBatchSize) {
		return readErr
	}
	if ok, err := send(rows); !ok || err != nil {
		return err
	}
	return readErr
}

// sendBatch sends rows and reports whether it did before ctx ended.
func sendBatch[S any](ctx context.Context, ch chan<- *BaseGenerator[S], rows S) bool {
	if generatorBeforeSend != nil {
		generatorBeforeSend()
	}
	select {
	case ch <- &BaseGenerator[S]{Rows: rows}:
		return true
	case <-ctx.Done():
		return false
	}
}

// sendLastError sends err on ch, whose buffer holds one item and which has no
// other sender. Once ctx has ended the consumer may be gone, so err then takes
// the place of a batch still in the buffer instead of waiting.
func sendLastError[S any](ctx context.Context, ch chan *BaseGenerator[S], err error) {
	g := &BaseGenerator[S]{Err: err}
	select {
	case ch <- g:
		return
	case <-ctx.Done():
	}
	select {
	case <-ch:
	default:
	}
	ch <- g
}

// hasNestedLoad reports whether loaders hold a Preload's nested ThenLoad. It
// collects every model the Preload has scanned and loads for all of them again
// each time it runs, so its mod serves one query only.
func hasNestedLoad(loaders []bob.Loader) bool {
	for _, loader := range loaders {
		if nested, ok := loader.(*orm.AfterPreloader); ok {
			// Every Preload has one; only its unexported funcs tell if it loads.
			if funcs := reflect.ValueOf(nested).Elem().FieldByName("funcs"); !funcs.IsValid() || funcs.Len() > 0 {
				return true
			}
			continue
		}
		// A Preload's own loader is a pointer to an unexported []bob.Loader.
		v := reflect.ValueOf(loader)
		if v.Kind() != reflect.Pointer || v.IsNil() || !v.Elem().CanConvert(reflect.TypeFor[[]bob.Loader]()) {
			continue
		}
		if hasNestedLoad(v.Elem().Convert(reflect.TypeFor[[]bob.Loader]()).Interface().([]bob.Loader)) {
			return true
		}
	}
	return false
}

// hasIDField reports whether the model has an integer ID field, which
// the ID pagination reads to start the next batch.
func hasIDField[T any]() bool {
	t := reflect.TypeFor[T]()
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return false
	}
	f, ok := t.FieldByName("ID")
	if !ok {
		return false
	}
	ft := f.Type
	for ft.Kind() == reflect.Pointer {
		ft = ft.Elem()
	}
	switch ft.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	}
	return false
}

// checkPagingFree returns an error when the query orders, limits or offsets
// its rows, or combines it with another query.
func checkPagingFree(q *dialect.SelectQuery) error {
	switch {
	case len(q.OrderBy.Expressions) > 0:
		return xerrors.New("it has an ORDER BY")
	case q.Limit.Count != nil:
		return xerrors.New("it has a LIMIT")
	case q.Offset.Count != nil:
		return xerrors.New("it has an OFFSET")
	case len(q.Combines.Queries) > 0, len(q.CombinedOrder.Expressions) > 0,
		q.CombinedLimit.Count != nil, q.CombinedOffset.Count != nil:
		return xerrors.New("it has a set operation")
	}
	return nil
}

// Test hooks: called before each send and when the generator goroutine ends.
var (
	generatorBeforeSend func()
	generatorDone       func()
)
