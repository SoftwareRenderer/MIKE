package store

import "database/sql"

// The list-query loop every store file would otherwise repeat. What an ad-hoc copy tends
// to lose is rows.Err(): a truncated result set is a failed query, not a short list, and
// the two look identical to the caller. That matters most for the ID lists the
// worktree/branch GC reads — a row missing from "which tasks still exist" reads as
// "nothing owns this branch", and the GC deletes it.
//
// Both helpers close rows, which also releases the read cursor before the caller's next
// statement on the single pooled connection.

// scanRows collects one value per row using scan. An empty result is an empty, non-nil
// slice, so callers marshal [] rather than null.
func scanRows[T any](rows *sql.Rows, scan func(*sql.Rows) (T, error)) ([]T, error) {
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	// Never return the partial list beside the error: a caller that checks only
	// err == nil would act on a list with rows missing.
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// rowsAffected is the row count one statement reported, for the callers that act on "did anything
// move". Only a driver that answers no count at all reports an error here, and its work reads the same
// as having moved nothing.
func rowsAffected(res sql.Result) int64 {
	n, _ := res.RowsAffected()
	return n
}

// scanInto adapts a scanX(row, *T) helper to scanRows.
func scanInto[T any](scan func(scanner, *T) error) func(*sql.Rows) (T, error) {
	return func(rows *sql.Rows) (T, error) {
		var v T
		err := scan(rows, &v)
		return v, err
	}
}

// scanColumn collects a single-column result. A row that will not scan is an error, not
// a skipped row.
func scanColumn[T any](rows *sql.Rows) ([]T, error) {
	return scanRows(rows, func(r *sql.Rows) (T, error) {
		var v T
		err := r.Scan(&v)
		return v, err
	})
}

// query reads every row matched by `WHERE <where>` (which may carry its own ORDER BY) into values
// scanned by scan. Callers must hold s.mu.
func (s *Store) query[T any](columns, table, where string, scan func(scanner, *T) error, args ...any) ([]T, error) {
	rows, err := s.db.Query(`SELECT `+columns+` FROM `+table+` WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	return scanRows(rows, scanInto(scan))
}

// queryColumn runs a single-column string query and collects its rows. These are the ID and name
// lists the worktree and branch GC asks for, and the read takes the same lock as any other.
func (s *Store) queryColumn(query string, args ...any) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	return scanColumn[string](rows)
}
