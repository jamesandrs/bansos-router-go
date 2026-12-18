package cli

import (
	"errors"
	"strings"
)

// SQLiteValue is one cell read by SQLiteTableRows. Kind is "null",
// "int", "float", "text" or "blob"; only the matching field is set.
type SQLiteValue struct {
	Kind  string
	Int   int64
	Float float64
	Text  string
}

// SQLiteRow is one table row: its rowid plus cells by column name
// (lower-cased). An INTEGER PRIMARY KEY column reads as the rowid.
type SQLiteRow struct {
	RowID   int64
	Columns map[string]SQLiteValue
}

// SQLiteTableRows reads every row of a table from a SQLite database
// file (plus its -wal overlay) with the pure-Go reader above — no
// sqlite3 CLI needed. It errors when the file is not a database or the
// table does not exist, mirroring a failed SELECT.
func SQLiteTableRows(dbPath, table string) ([]SQLiteRow, error) {
	if !validTableName(table) {
		return nil, errors.New("no such table: " + table)
	}
	db, err := openSQLite(dbPath)
	if err != nil {
		return nil, err
	}
	schema, err := db.tableRecords(1)
	if err != nil {
		return nil, err
	}
	rootPage := 0
	createSQL := ""
	for _, rec := range schema {
		if len(rec.values) < 5 {
			continue
		}
		typ, name := rec.values[0], rec.values[1]
		if typ.kind == "text" && typ.s == "table" &&
			name.kind == "text" && strings.EqualFold(name.s, table) {
			if rec.values[3].kind == "int" {
				rootPage = int(rec.values[3].i)
			}
			if rec.values[4].kind == "text" {
				createSQL = rec.values[4].s
			}
			break
		}
	}
	if rootPage == 0 {
		return nil, errors.New("no such table: " + table)
	}
	cols := sqliteColumns(createSQL)
	records, err := db.tableRecords(rootPage)
	if err != nil {
		return nil, err
	}
	rows := make([]SQLiteRow, 0, len(records))
	for _, rec := range records {
		row := SQLiteRow{RowID: rec.rowid, Columns: map[string]SQLiteValue{}}
		for i, col := range cols {
			if col.rowidAlias {
				row.Columns[strings.ToLower(col.name)] =
					SQLiteValue{Kind: "int", Int: rec.rowid}
				continue
			}
			if i >= len(rec.values) {
				row.Columns[strings.ToLower(col.name)] = SQLiteValue{Kind: "null"}
				continue
			}
			v := rec.values[i]
			row.Columns[strings.ToLower(col.name)] = SQLiteValue{
				Kind: v.kind, Int: v.i, Float: v.f, Text: v.s}
		}
		rows = append(rows, row)
	}
	return rows, nil
}
