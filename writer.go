// Package bobby base writer implementation
package bobby

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gigawattio/metaflector"
	"github.com/spf13/cast"
	"github.com/stephenafamo/bob"
	"github.com/stephenafamo/bob/dialect/mysql"
	"github.com/stephenafamo/bob/dialect/mysql/dm"
	"github.com/stephenafamo/bob/dialect/mysql/im"
	"github.com/stephenafamo/bob/dialect/mysql/sm"
	"github.com/volatiletech/strmangle"
	"golang.org/x/xerrors"

	"github.com/eiicon-company/go-core/util/structs"
)

// Use TableWrapper to wrap Bob ORM tables and provide generic operations without reflection

// BaseWriterOf provides common write operations for Bob ORM repositories whose
// primary key has the Go type ID.
type BaseWriterOf[T BaseModel[TSet], S ~[]T, TSet BaseSetter[T], ID IDType] interface {
	// Create inserts a new record
	Create(context.Context, bob.Executor, T) error
	// Update updates an existing record
	Update(context.Context, bob.Executor, T) error
	// Upsert inserts or updates a record
	Upsert(context.Context, bob.Executor, T) error
	// UpsertLegacy uses Create or Update based on ID
	UpsertLegacy(context.Context, bob.Executor, T) error
	// UpsertOnDuplicateKey inserts the record, or updates the row whose
	// primary or unique key it collides with, in one statement
	UpsertOnDuplicateKey(ctx context.Context, exec bob.Executor, m T, updateColumns ...string) error
	// Delete removes a record by ID
	Delete(context.Context, bob.Executor, ID) error
}

// BaseWriter is BaseWriterOf with int IDs.
type BaseWriter[T BaseModel[TSet], S ~[]T, TSet BaseSetter[T]] = BaseWriterOf[T, S, TSet, int]

// baseWriter implements write operations using Bob ORM tables
// T must be a Bob ORM model (implements BaseModel[TSet])
// With generics constraints T BaseModel[TSet] and TSet BaseSetter[T],
// we can directly call T.Update(ctx, exec, TSet) without type assertion!
type baseWriter[T BaseModel[TSet], S ~[]T, TSet BaseSetter[T], C bob.Expression, ID IDType] struct {
	db       *sql.DB
	table    *mysql.Table[T, S, TSet, C] // Bob ORM table with proper Setter constraint
	idColumn IDColumn
	reader   BaseReaderOf[T, S, T, ID] // For finding records before update/delete
	infos    any                       // dbinfo table info for accessing column defaults
	opts     options
}

// NewBaseWriter creates a new base writer
func NewBaseWriter[T BaseModel[TSet], S ~[]T, TSet BaseSetter[T], C bob.Expression](
	db *sql.DB,
	table *mysql.Table[T, S, TSet, C], // Bob ORM table
	idColumn IDColumn,
	reader BaseReader[T, S, T],
	infos any, // dbinfo table info (e.g., dbinfo.Users)
	opts ...Option,
) BaseWriter[T, S, TSet] {
	return NewBaseWriterOf[int](db, table, idColumn, reader, infos, opts...)
}

// NewBaseWriterOf is NewBaseWriter for a primary key of the Go type ID.
func NewBaseWriterOf[ID IDType, T BaseModel[TSet], S ~[]T, TSet BaseSetter[T], C bob.Expression](
	db *sql.DB,
	table *mysql.Table[T, S, TSet, C],
	idColumn IDColumn,
	reader BaseReaderOf[T, S, T, ID],
	infos any,
	opts ...Option,
) BaseWriterOf[T, S, TSet, ID] {
	return &baseWriter[T, S, TSet, C, ID]{
		db:       db,
		table:    table,
		idColumn: idColumn,
		reader:   reader,
		infos:    infos,
		opts:     buildOptions(opts),
	}
}

// extractID reads the model's ID field and converts it to ID. It returns an
// error when the field holds no integer or a value that ID cannot represent
// (a negative number for an unsigned ID, or a number out of its range), so a
// large uint64 is never wrapped into another row's ID.
func extractID[ID IDType, T any](m T) (ID, error) {
	return toID[ID](metaflector.Get(m, "ID"))
}

// toID converts the value of a model's ID field to ID, rejecting values that
// ID cannot represent. It accepts integers of the kinds IDType allows (not
// uintptr), strings parsed as cast.ToIntE parsed them, and pointers to these.
// Floats and bools, which cast.ToIntE also converted, are errors. No value
// (the model has no ID field) and a nil pointer give 0, which UpsertLegacy
// reads as a new record, as before.
func toID[ID IDType](v any) (ID, error) {
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return 0, nil
		}
		rv = rv.Elem()
	}
	if !rv.IsValid() {
		return 0, nil
	}

	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return signedToID[ID](rv.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return unsignedToID[ID](rv.Uint())
	case reflect.String:
		// Parse as cast did (base prefixes, a decimal part), then check the range.
		str := rv.String()
		if x, err := cast.ToInt64E(str); err == nil {
			return signedToID[ID](x)
		}
		// A plain decimal above math.MaxInt64, which only an unsigned ID holds.
		// Smaller values keep cast's verdict ("08" is a bad octal number).
		if x, err := strconv.ParseUint(str, 10, 64); err == nil && x > math.MaxInt64 {
			return unsignedToID[ID](x)
		}
		return 0, xerrors.Errorf("ID %q is not an integer", str)
	default:
		return 0, xerrors.Errorf("ID has the non-integer type %T", v)
	}
}

func signedToID[ID IDType](x int64) (ID, error) {
	id := ID(x)
	if int64(id) != x || (x < 0) != (id < 0) {
		return 0, xerrors.Errorf("ID %d does not fit in %T", x, id)
	}
	return id, nil
}

func unsignedToID[ID IDType](x uint64) (ID, error) {
	id := ID(x)
	if id < 0 || uint64(id) != x {
		return 0, xerrors.Errorf("ID %d does not fit in %T", x, id)
	}
	return id, nil
}

// copyWithPreservedR copies all fields from src to dst while preserving dst's R field
func copyWithPreservedR[T any](dst, src T) {
	savedR := metaflector.Get(dst, "R")

	dstVal := reflect.ValueOf(dst).Elem()
	srcVal := reflect.ValueOf(src).Elem()
	dstVal.Set(srcVal)

	if savedR != nil {
		if dstRField := dstVal.FieldByName("R"); dstRField.IsValid() && dstRField.CanSet() {
			dstRField.Set(reflect.ValueOf(savedR))
		}
	}
}

// isOptionalSet checks if an optional type (null.Val, omit.Val, omitnull.Val) is set
func isOptionalSet(val reflect.Value) bool {
	isValueMethod := val.MethodByName("IsValue")
	if !isValueMethod.IsValid() {
		return true // Not an optional type, consider it set
	}

	results := isValueMethod.Call([]reflect.Value{})
	if len(results) > 0 && results[0].Kind() == reflect.Bool {
		return results[0].Bool()
	}
	return true
}

// unwrapOptional recursively unwraps optional types to get the base value
func unwrapOptional(val reflect.Value) reflect.Value {
	for {
		getOrZeroMethod := val.MethodByName("GetOrZero")
		if !getOrZeroMethod.IsValid() {
			break
		}

		results := getOrZeroMethod.Call([]reflect.Value{})
		if len(results) == 0 {
			break
		}
		val = results[0]
	}
	return val
}

// callSetterMethod calls the Set method on a setter field with the appropriate value
func callSetterMethod(setterField, modelFieldVal reflect.Value) bool {
	if !setterField.IsValid() || !setterField.CanAddr() {
		return false
	}

	// Check if modelFieldVal is null.Val with IsNull()=true
	// If so, call Null() method on the setter instead of Set()
	if isNull := modelFieldVal.MethodByName("IsNull"); isNull.IsValid() {
		results := isNull.Call([]reflect.Value{})
		if len(results) > 0 && results[0].Kind() == reflect.Bool && results[0].Bool() {
			// This is a NULL value, call Null() method on the setter
			if m := setterField.Addr().MethodByName("Null"); m.IsValid() {
				m.Call([]reflect.Value{})
				return true
			}
		}
	}

	setMethod := setterField.Addr().MethodByName("Set")
	if !setMethod.IsValid() {
		return false
	}

	// Check if we need to unwrap the value for omitnull.Val setters
	valueToPass := modelFieldVal
	if setMethod.Type().NumIn() > 0 {
		expectedType := setMethod.Type().In(0)
		if expectedType != modelFieldVal.Type() {
			valueToPass = unwrapOptional(modelFieldVal)
		}
	}

	setMethod.Call([]reflect.Value{valueToPass})
	return true
}

// shouldSkipFieldForCreate determines if a field should be skipped during Create
func shouldSkipFieldForCreate(field reflect.StructField, modelFieldVal reflect.Value, infos any) bool {
	fieldName := field.Name

	// Skip CreatedAt/UpdatedAt
	//nolint:goconst
	if fieldName == "CreatedAt" || fieldName == "UpdatedAt" {
		return true
	}

	// Skip unexported fields
	if !field.IsExported() {
		return true
	}

	// Check if optional value is not set
	if !isOptionalSet(modelFieldVal) {
		return true
	}

	// Unwrap for condition checking
	unwrappedVal := unwrapOptional(modelFieldVal)

	// Skip time.Time zero values
	if unwrappedVal.Type() == reflect.TypeOf(time.Time{}) && unwrappedVal.Interface().(time.Time).IsZero() {
		return true
	}

	// Check DB defaults using metaflector
	defaultValue, err := cast.ToStringE(metaflector.Get(infos, fmt.Sprintf("Columns.%s.Default", strmangle.TitleCase(fieldName))))
	if err == nil && defaultValue != "" && unwrappedVal.IsZero() {
		return true
	}

	// Skip empty ENUM values
	isNamedString := unwrappedVal.Type().Kind() == reflect.String && (unwrappedVal.Type() != reflect.TypeOf(""))
	if isNamedString && unwrappedVal.String() == "" {
		return true
	}

	return false
}

// shouldSkipFieldForUpdate determines if a field should be skipped during Update
func shouldSkipFieldForUpdate(field reflect.StructField, modelFieldVal reflect.Value) bool {
	fieldName := field.Name

	// Skip CreatedAt
	if fieldName == "CreatedAt" {
		return true
	}

	// Skip unexported fields
	if !field.IsExported() {
		return true
	}

	// UpdatedAt is handled specially, not skipped
	if fieldName == "UpdatedAt" {
		return false
	}

	// Check if optional value is not set
	// Exception: For UPDATE, if IsNull()=true, we want to update to NULL, so don't skip
	if !isOptionalSet(modelFieldVal) {
		// Check if this is a null.Val with IsNull()=true (explicitly NULL)
		if isNull := modelFieldVal.MethodByName("IsNull"); isNull.IsValid() {
			results := isNull.Call([]reflect.Value{})
			if len(results) > 0 && results[0].Kind() == reflect.Bool && results[0].Bool() {
				return false // This is explicitly NULL, include it in UPDATE (don't skip)
			}
		}
		return true
	}

	// Unwrap for condition checking
	unwrappedVal := unwrapOptional(modelFieldVal)

	// Skip time.Time zero values
	if unwrappedVal.Type() == reflect.TypeOf(time.Time{}) && unwrappedVal.Interface().(time.Time).IsZero() {
		return true
	}

	// Skip empty ENUM values
	isNamedString := unwrappedVal.Type().Kind() == reflect.String && (unwrappedVal.Type() != reflect.TypeOf(""))
	if isNamedString && unwrappedVal.String() == "" {
		return true
	}

	return false
}

// buildSetterForCreate creates a Setter for Create operation:
//   - Include non-zero fields
//   - Exclude CreatedAt/UpdatedAt (use DB defaults)
//   - Skip zero-value fields that have DB defaults, a false bool included
//     (buildSetterForCreateWith with WithZeroBools writes plain bools always)
func buildSetterForCreate[T BaseModel[TSet], TSet BaseSetter[T]](model T, infos any) TSet {
	return buildSetterForCreateWith[T, TSet](model, infos, options{})
}

// buildSetterForCreateWith is buildSetterForCreate with the repository's options.
func buildSetterForCreateWith[T BaseModel[TSet], TSet BaseSetter[T]](model T, infos any, opts options) TSet {
	modelVal := reflect.ValueOf(model).Elem()
	var zeroSetter TSet
	setterVal := reflect.New(reflect.TypeOf(zeroSetter).Elem()).Elem()

	for i := 0; i < modelVal.NumField(); i++ {
		field := modelVal.Type().Field(i)
		forced := opts.writeZeroBools && field.IsExported() && field.Type.Kind() == reflect.Bool
		if opts.writeTimestamps && isTimestampField(field) {
			forced = true
		}
		if !forced && shouldSkipFieldForCreate(field, modelVal.Field(i), infos) {
			continue
		}
		callSetterMethod(setterVal.FieldByName(field.Name), modelVal.Field(i))
	}

	return setterVal.Addr().Interface().(TSet)
}

// buildSetterForUpdate creates a Setter for Update operation
// Following apirepo/base.go logic (boil.Blacklist("updated_at", "created_at")):
// - Include ALL fields except CreatedAt (even if zero)
// - Set UpdatedAt to current UTC time
func buildSetterForUpdate[T BaseModel[TSet], TSet BaseSetter[T]](model T) TSet {
	modelVal := reflect.ValueOf(model).Elem()
	var zeroSetter TSet
	setterVal := reflect.New(reflect.TypeOf(zeroSetter).Elem()).Elem()

	for i := 0; i < modelVal.NumField(); i++ {
		field := modelVal.Type().Field(i)
		if field.Name == "UpdatedAt" {
			if setMethod := setterVal.FieldByName("UpdatedAt").Addr().MethodByName("Set"); setMethod.IsValid() {
				setMethod.Call([]reflect.Value{reflect.ValueOf(time.Now().UTC())})
			}
			continue
		}
		if shouldSkipFieldForUpdate(field, modelVal.Field(i)) {
			continue
		}
		callSetterMethod(setterVal.FieldByName(field.Name), modelVal.Field(i))
	}

	return setterVal.Addr().Interface().(TSet)
}

// Create inserts a new record using generics without reflection or type assertions
func (b *baseWriter[T, S, TSet, C, ID]) Create(ctx context.Context, tx bob.Executor, m T) error {
	// Use generic setter builder following apirepo/base.go logic
	opts := b.opts
	if opts.appTimestamps {
		stampTimestamps(m, time.Now().UTC())
		opts.writeTimestamps = true
	}
	setter := buildSetterForCreateWith[T, TSet](m, b.infos, opts)

	// Use the table's Insert method directly (no reflection, no type assertion)
	insertQuery := b.table.Insert(setter)

	// Call One to execute and get the created record
	created, err := insertQuery.One(ctx, tx)
	if err != nil {
		return xerrors.Errorf("Create: %w", err)
	}

	// Copy created record back to m while preserving R field
	copyWithPreservedR(m, created)

	return nil
}

// Update updates an existing record using generics without reflection or type assertions
func (b *baseWriter[T, S, TSet, C, ID]) Update(ctx context.Context, tx bob.Executor, m T) error {
	id, err := extractID[ID](m)
	if err != nil {
		return xerrors.Errorf("Update extract ID: %w", err)
	}

	// Find existing record with preload
	ex, err := b.reader.Find(ctx, tx, id)
	if err != nil {
		return xerrors.Errorf("Update find existing id=%d: %w", id, err)
	}

	// Merge new values into existing using structs.OverwriteMerge
	// T is already a pointer type (*models.Banner), so don't take address again
	if err := structs.OverwriteMerge(ex, m); err != nil {
		return xerrors.Errorf("Update merge failed id=%d: %w", id, err)
	}

	// Use generic setter builder following apirepo/base.go logic
	setter := buildSetterForUpdate[T, TSet](ex)

	// Call Update method directly - no type assertion needed!
	// T has BaseModel[TSet] constraint, so ex.Update is guaranteed to exist
	// Note: ex.Update() will call s.Overwrite(o) which only overwrites fields in the setter,
	// but does NOT include DB-generated fields like UpdatedAt (MySQL ON UPDATE CURRENT_TIMESTAMP)
	if err := ex.Update(ctx, tx, setter); err != nil {
		return xerrors.Errorf("Update execute id=%d: %w", id, err)
	}

	// Reload from DB to get all DB-generated values (UpdatedAt, etc.)
	// This is necessary because Bob ORM's Update() only overwrites setter fields
	if err := ex.Reload(ctx, tx); err != nil {
		return xerrors.Errorf("Update reload after update id=%d: %w", id, err)
	}

	// Finalize: Copy updated ex back to m to reflect all DB-generated values
	// BUT preserve the R field (relations) from m if it exists
	copyWithPreservedR(m, ex)
	return nil
}

// Upsert inserts or updates a record
func (b *baseWriter[T, S, TSet, C, ID]) Upsert(ctx context.Context, tx bob.Executor, m T) error {
	return b.UpsertLegacy(ctx, tx, m)
}

// UpsertLegacy uses Create or Update based on ID
func (b *baseWriter[T, S, TSet, C, ID]) UpsertLegacy(ctx context.Context, tx bob.Executor, m T) error {
	id, err := extractID[ID](m)
	if err != nil {
		return xerrors.Errorf("UpsertLegacy extract ID: %w", err)
	}
	if id == 0 {
		return b.Create(ctx, tx, m)
	}

	// Check if record exists
	exists, err := b.reader.Exists(ctx, tx, id)
	if err != nil {
		return xerrors.Errorf("UpsertLegacy check exists id=%d: %w", id, err)
	}

	if exists {
		return b.Update(ctx, tx, m)
	}

	return b.Create(ctx, tx, m)
}

// UpsertOnDuplicateKey runs INSERT ... ON DUPLICATE KEY UPDATE, so a
// concurrent insert of the same unique key updates the existing row instead
// of failing, which UpsertLegacy's read-then-write cannot promise. The write
// is one statement; reading the row back is a second one.
//
// It inserts the columns Create would without WithAppTimestamps, plus
// CreatedAt when m has one, so a
// re-saved model keeps it as with SQLBoiler. When the insert collides with
// the primary key or a unique key, it sets each of updateColumns to the value
// the insert would have written (VALUES(col); a column the insert left out
// gets its default). With no updateColumns it sets every column the setter
// can write except the primary key, as SQLBoiler's Upsert does with
// boil.Infer(). updateColumns must be columns the setter can write.
//
// It then reads the inserted or updated row back into m with a locking read,
// so a transaction sees the latest row, preserving m's R field.
//
// The table needs a single-column AUTO_INCREMENT primary key with positive
// IDs, which is checked from the model's db tags before any SQL: the
// statement also sets pk = LAST_INSERT_ID(pk), so the driver reports the ID
// of an updated row as well as of an inserted one, and MySQL allows no other
// AUTO_INCREMENT column that could report a different number.
func (b *baseWriter[T, S, TSet, C, ID]) UpsertOnDuplicateKey(ctx context.Context, tx bob.Executor, m T, updateColumns ...string) error {
	if reflect.ValueOf(m).IsNil() {
		return xerrors.New("UpsertOnDuplicateKey: nil model")
	}
	pks := b.table.PrimaryKey().Names()
	if len(pks) != 1 {
		return xerrors.Errorf("UpsertOnDuplicateKey needs a single-column primary key, got %v", pks)
	}
	pk := pks[0]
	if !isAutoIncrementPK[T](pk) {
		return xerrors.Errorf("UpsertOnDuplicateKey needs an AUTO_INCREMENT primary key, %q is not one", pk)
	}

	writable := setterColumns[TSet]()
	if len(updateColumns) == 0 {
		// A new slice, so an empty caller slice with spare capacity is not written.
		updateColumns = make([]string, 0, len(writable))
		for _, col := range writable {
			if col != pk {
				updateColumns = append(updateColumns, col)
			}
		}
	}
	if len(updateColumns) == 0 {
		return xerrors.New("UpsertOnDuplicateKey: no column to update")
	}
	for _, col := range updateColumns {
		if !slices.Contains(writable, col) {
			return xerrors.Errorf("UpsertOnDuplicateKey: %q is not a column the setter writes", col)
		}
	}

	setter := buildSetterForCreateWith[T, TSet](m, b.infos, b.opts)
	keepCreatedAt(m, setter)

	quotedPK := "`" + strings.ReplaceAll(pk, "`", "``") + "`"
	res, err := bob.Exec(ctx, tx, b.table.Insert(setter, im.OnDuplicateKeyUpdate(
		im.UpdateWithValues(updateColumns...),
		im.UpdateCol(pk).To(mysql.Raw("LAST_INSERT_ID("+quotedPK+")")),
	)))
	if err != nil {
		return xerrors.Errorf("UpsertOnDuplicateKey execute: %w", err)
	}

	id, err := upsertedID[ID](res)
	if err != nil {
		return xerrors.Errorf("UpsertOnDuplicateKey: %w", err)
	}

	saved, err := b.reader.Find(ctx, tx, id, sm.ForUpdate())
	if err != nil {
		return xerrors.Errorf("UpsertOnDuplicateKey reload id=%d: %w", id, err)
	}
	copyWithPreservedR(m, saved)
	return nil
}

// upsertedID returns the ID of the row an upsert wrote, from the driver's
// last insert ID. The driver returns an int64, so an unsigned ID above
// math.MaxInt64 comes back negative and is turned back.
func upsertedID[ID IDType](res sql.Result) (ID, error) {
	lastID, err := res.LastInsertId()
	if err != nil {
		return 0, xerrors.Errorf("last insert id: %w", err)
	}
	switch {
	case lastID < 0:
		return unsignedToID[ID](uint64(lastID))
	case lastID > 0:
		return signedToID[ID](lastID)
	default:
		return 0, xerrors.New("the database reported no ID")
	}
}

// isAutoIncrementPK reports whether the model has a field whose db tag names
// col as an AUTO_INCREMENT primary key, as bob generates (db:"id,pk,autoincr").
func isAutoIncrementPK[T any](col string) bool {
	t := reflect.TypeFor[T]()
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	for i := 0; i < t.NumField(); i++ {
		parts := strings.Split(t.Field(i).Tag.Get("db"), ",")
		if parts[0] == col && slices.Contains(parts[1:], "pk") && slices.Contains(parts[1:], "autoincr") {
			return true
		}
	}
	return false
}

// keepCreatedAt sets the setter's CreatedAt from the model when the model has
// a non-zero one, of any type; Create without WithAppTimestamps leaves
// CreatedAt to the database default.
func keepCreatedAt[T any, TSet any](m T, setter TSet) {
	modelField := reflect.ValueOf(m).Elem().FieldByName("CreatedAt")
	setterField := reflect.ValueOf(setter).Elem().FieldByName("CreatedAt")
	if !modelField.IsValid() || !setterField.IsValid() {
		return
	}
	if !isOptionalSet(modelField) {
		return
	}
	v := unwrapOptional(modelField)
	if t, ok := v.Interface().(time.Time); ok {
		// time.Time's own IsZero also covers a zero time in another location.
		if t.IsZero() {
			return
		}
	} else if v.IsZero() {
		return
	}
	callSetterMethod(setterField, modelField)
}

// setterColumns returns the columns a bob setter can write, from its db tags.
// bob leaves generated columns out of the setter.
func setterColumns[TSet any]() []string {
	t := reflect.TypeFor[TSet]()
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	cols := make([]string, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("db"), ",")
		if name != "" && name != "-" {
			cols = append(cols, name)
		}
	}
	return cols
}

// Delete removes a record by ID using generics without reflection or type assertions
func (b *baseWriter[T, S, TSet, C, ID]) Delete(ctx context.Context, tx bob.Executor, id ID) error {
	// Use the table's Delete method directly (no reflection, no type assertion)
	_, err := b.table.Delete(dm.Where(b.idColumn.EQ(mysql.Arg(id)))).Exec(ctx, tx)
	if err != nil {
		return xerrors.Errorf("Delete execute id=%d: %w", id, err)
	}

	return nil
}

// isTimestampField reports whether field is a plain time.Time CreatedAt or
// UpdatedAt.
func isTimestampField(field reflect.StructField) bool {
	return (field.Name == "CreatedAt" || field.Name == "UpdatedAt") && field.Type == reflect.TypeOf(time.Time{})
}

// stampTimestamps sets the model's zero CreatedAt and UpdatedAt to now.
func stampTimestamps(model any, now time.Time) {
	v := reflect.ValueOf(model).Elem()
	for _, name := range []string{"CreatedAt", "UpdatedAt"} {
		f := v.FieldByName(name)
		if f.IsValid() && f.CanSet() && f.Type() == reflect.TypeOf(time.Time{}) && f.Interface().(time.Time).IsZero() {
			f.Set(reflect.ValueOf(now))
		}
	}
}
