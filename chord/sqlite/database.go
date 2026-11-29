// Package sqlite ports Pi's @earendil-works/chord/sqlite: the portable SQLite database facade, the atomic migration runner
// and schema-prefix validation that durable storage and other Chord hosts share. It imports no SQLite driver;
// chord/sqlite/node and chord/sqlite/cloudflare adapt a concrete connection.
package sqlite

// Ports packages/chord/src/sqlite/database.ts

// SqliteValue is a value supported by the portable SQLite drivers: nil, int64 (or any Go integer), float64, string, or
// []byte.
type SqliteValue = any

// SqliteRow is one result row keyed by column name. INTEGER columns are int64, REAL columns float64, TEXT columns
// string, BLOB columns []byte, and NULL nil.
type SqliteRow = map[string]any

// SqliteExecutor is the SQL surface shared by a database and its transaction handles.
//
// Exec runs SQL text without bindings and may contain several statements. Run, RunCounted, Get, and All execute one
// statement with positional bindings. RunCounted runs one like Run and returns the rows it inserted, updated or
// deleted, as SQLite's changes() counts them (index writes and rows changed by triggers do not count); it may cost a
// statement more than Run, so callers that need no count use Run. Adapters may cache prepared statements by SQL text,
// so callers pass values as bindings instead of interpolating them. Get returns a nil row when the statement yields
// none.
type SqliteExecutor interface {
	Exec(sql string) error
	Run(sql string, params ...SqliteValue) error
	RunCounted(sql string, params ...SqliteValue) (int64, error)
	Get(sql string, params ...SqliteValue) (SqliteRow, error)
	All(sql string, params ...SqliteValue) ([]SqliteRow, error)
}

// SqliteDatabase is the minimal portable SQLite database facade.
//
// Every operation blocks until it settles, so adapters may execute outside the caller's goroutine.
//
// Transaction passes the callback a transaction handle. All work in the transaction must use that handle; the
// handle is invalid after the callback returns. Adapters must queue unrelated operations and other transactions
// until the transaction finishes, in call order. Transaction returns after commit or rollback. Calling the database
// itself (including Transaction or Close) from inside a callback therefore waits for that transaction and never
// returns.
//
// When the callback fails, the adapter must roll the transaction back before returning that same error. If rollback
// fails, it must return a different error that does not unwrap to the callback error, so callers cannot mistake the
// callback error for a guaranteed rollback.
type SqliteDatabase interface {
	SqliteExecutor
	Transaction(callback func(transaction SqliteExecutor) error) error
	Close() error
}

// TextReader is implemented by a database that can hand the first column of each result row to a callback as the row
// is read, without building rows. The bytes are valid until the callback returns. Readers of many rows use it to avoid
// a map and a copy per row; the callback must not call the database.
// pig additive (D104): row reading without per-row maps has no Pi counterpart.
type TextReader interface {
	EachText(sql string, params []SqliteValue, fn func(text []byte) error) error
}

// RowReader is implemented by an executor that can hand the values of each result row to a callback as the row is
// read, in column order, without building a map per row. The slice is reused for the next row, and a string or byte
// slice in it is the callback's to keep. The callback must not call the database.
// pig additive (D104): row reading without per-row maps has no Pi counterpart.
type RowReader interface {
	EachRow(sql string, params []SqliteValue, fn func(values []SqliteValue) error) error
}

// BoundLimit is a statement's limit as a parameter: `LIMIT +?`. SQLite's planner reads the value bound to a bare
// `LIMIT ?`, expiring the prepared statement on every bind; the unary plus keeps the limit a parameter the planner
// does not read, and the statement prepared once (Pi D83, ERNDL-1297).
const BoundLimit = "LIMIT +?"
