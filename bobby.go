// Package bobby base type definitions and interfaces
package bobby

import (
	"context"
	"database/sql"

	"github.com/stephenafamo/bob"
	"github.com/stephenafamo/bob/dialect/mysql"
	"github.com/stephenafamo/bob/dialect/mysql/dialect"
	"github.com/stephenafamo/bob/orm"
	"github.com/stephenafamo/scan"
)

// Type aliases for cleaner code
type (
	// SelMod is a type alias for SELECT query modifier
	SelMod = bob.Mod[*dialect.SelectQuery]
	// InsMod is a type alias for INSERT query modifier
	InsMod = bob.Mod[*dialect.InsertQuery]
	// UpdMod is a type alias for UPDATE query modifier
	UpdMod = bob.Mod[*dialect.UpdateQuery]
	// DelMod is a type alias for DELETE query modifier
	DelMod = bob.Mod[*dialect.DeleteQuery]
)

// IDColumn is the primary key column a repository filters and orders by.
// mysql.Expression satisfies it, and so does the typed column struct that bob
// generates for each table (e.g. models.Banners.Columns.ID), which embeds
// mysql.Expression.
type IDColumn interface {
	EQ(bob.Expression) mysql.Expression
	GT(bob.Expression) mysql.Expression
	In(...bob.Expression) mysql.Expression
	String() string
}

// IDType is the Go type of a primary key column. bob generates types.Uint64
// (based on uint64) for BIGINT UNSIGNED, int32 for INT, and so on.
type IDType interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 | ~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64
}

// Option configures a repository or writer built by a constructor.
type Option func(*options)

type options struct {
	writeZeroBools bool
	appTimestamps  bool
	// writeTimestamps is set by Create when appTimestamps is on: the setter
	// then writes CreatedAt and UpdatedAt.
	writeTimestamps bool
}

// WithZeroBools makes Create and UpsertOnDuplicateKey write every writable
// plain bool field of the model, false included. Without it a false bool whose column
// has a database default is left out, so the column gets its default, which
// for DEFAULT 1 is true. SQLBoiler models written with boil.Greylist of their
// bool columns behave as with this option.
func WithZeroBools() Option {
	return func(o *options) { o.writeZeroBools = true }
}

// WithAppTimestamps makes Create write the model's CreatedAt and UpdatedAt
// (plain time.Time fields) instead of leaving them to the column defaults. A
// zero one is first set to the current time in UTC; a set one is written as it
// is. SQLBoiler's Insert behaves this way. Upsert and UpsertLegacy, which call
// Create to insert, get it too; UpsertOnDuplicateKey and Update are not changed.
// The written time is read in the connection's loc, so it is stored as the
// same instant only when loc matches the session's time_zone (as with
// SQLBoiler, and as Update's updated_at).
func WithAppTimestamps() Option {
	return func(o *options) { o.appTimestamps = true }
}

func buildOptions(opts []Option) options {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// BaseSetter is a type alias for Bob ORM Setter with generic type constraints
type BaseSetter[T any] = orm.Setter[T, *dialect.InsertQuery, *dialect.UpdateQuery]

// BaseModel represents a Bob ORM generated model with Update, Delete, and Reload methods
// All Bob ORM models implement this interface
type BaseModel[TSet any] interface {
	Update(context.Context, bob.Executor, TSet) error
	Delete(context.Context, bob.Executor) error
	Reload(context.Context, bob.Executor) error
}

// BaseGenerator is used as channel result for streaming large datasets
// This matches the apirepo.BaseGenerator pattern but uses Bob ORM's Cursor for efficient streaming
type BaseGenerator[S any] struct {
	Rows S     // Batch of rows (typically 1000 rows per batch)
	Err  error // Error if any occurred during generation
}

// BaseRepoOf combines read and write operations for Bob ORM repositories whose
// primary key has the Go type ID.
type BaseRepoOf[T BaseModel[TSet], S ~[]T, TSet BaseSetter[T], ID IDType] interface {
	BaseReaderOf[T, S, T, ID]
	BaseWriterOf[T, S, TSet, ID]
}

// BaseRepo is BaseRepoOf with int IDs.
type BaseRepo[T BaseModel[TSet], S ~[]T, TSet BaseSetter[T]] = BaseRepoOf[T, S, TSet, int]

// baseRepo is the concrete implementation combining reader and writer
type baseRepo[T BaseModel[TSet], S ~[]T, TSet BaseSetter[T], C bob.Expression, ID IDType] struct {
	*baseReader[T, S, ID]
	*baseWriter[T, S, TSet, C, ID]
}

// NewBaseRepo creates a new base repository with both read and write capabilities
// table should be a Bob ORM generated table (e.g., models.Banners)
// mapper should be the Bob ORM generated mapper function (e.g., models.BannerMapper())
func NewBaseRepo[T BaseModel[TSet], S ~[]T, TSet BaseSetter[T], C bob.Expression](
	db *sql.DB,
	table *mysql.Table[T, S, TSet, C], // Bob ORM generated table (e.g., models.Banners)
	idColumn IDColumn,
	mapper scan.Mapper[T], // Bob ORM generated mapper (e.g., models.BannerMapper())
	infos any, // dbinfo table info (e.g., dbinfo.Banners)
	opts ...Option,
) BaseRepo[T, S, TSet] {
	return NewBaseRepoOf[int](db, table, idColumn, mapper, infos, opts...)
}

// NewBaseRepoOf is NewBaseRepo for a primary key of the Go type ID, e.g.
// NewBaseRepoOf[uint64](db, models.Users, models.Users.Columns.ID, mapper, dbinfo.Users).
func NewBaseRepoOf[ID IDType, T BaseModel[TSet], S ~[]T, TSet BaseSetter[T], C bob.Expression](
	db *sql.DB,
	table *mysql.Table[T, S, TSet, C],
	idColumn IDColumn,
	mapper scan.Mapper[T],
	infos any,
	opts ...Option,
) BaseRepoOf[T, S, TSet, ID] {
	// Create reader first
	tableQuerier, ok := any(table).(TableQuerier[T, S])
	if !ok {
		panic("table does not implement TableQuerier interface")
	}

	reader := &baseReader[T, S, ID]{
		db:       db,
		table:    tableQuerier,
		idColumn: idColumn,
		mapper:   mapper,
	}

	// Create writer with reader reference
	writer := &baseWriter[T, S, TSet, C, ID]{
		db:       db,
		table:    table,
		idColumn: idColumn,
		reader:   reader,
		infos:    infos,
		opts:     buildOptions(opts),
	}

	return &baseRepo[T, S, TSet, C, ID]{
		baseReader: reader,
		baseWriter: writer,
	}
}
