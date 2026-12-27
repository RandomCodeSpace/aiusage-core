package store

import (
	"errors"
	"fmt"
)

// ErrSchemaNewer indicates that a newer build must open the database.
var ErrSchemaNewer = errors.New("store: database schema is newer than this binary")

// SkippedRow identifies a rejected observation and its cause.
type SkippedRow struct {
	DedupKey string
	Err      error
}

// SkippedRowsError reports partial success. Other rows committed.
type SkippedRowsError struct {
	Table string
	Total int
	Rows  []SkippedRow
}

// Skipped returns the number of rejected rows.
func (e *SkippedRowsError) Skipped() int { return len(e.Rows) }

// Error summarizes the skips and the first cause.
func (e *SkippedRowsError) Error() string {
	if len(e.Rows) == 0 {
		return fmt.Sprintf("store: skipped 0 of %d %s", e.Total, rowNoun(e.Table))
	}
	return fmt.Sprintf("store: skipped %d of %d %s; first: %v",
		len(e.Rows), e.Total, rowNoun(e.Table), e.Rows[0].Err)
}

// Unwrap returns the first row error.
func (e *SkippedRowsError) Unwrap() error {
	if len(e.Rows) == 0 {
		return nil
	}
	return e.Rows[0].Err
}

func rowNoun(table string) string {
	switch table {
	case tableUsageEvents:
		return "event(s)"
	case tableActivityEvents:
		return "activity row(s)"
	case tableTurnContext:
		return "turn context row(s)"
	}
	return "row(s)"
}

const (
	tableUsageEvents    = "usage_events"
	tableActivityEvents = "activity_events"
	tableTurnContext    = "usage_turn_context"
)

func isSkippableRowError(err error) bool {
	var coded interface{ Code() int }
	return errors.As(err, &coded) && coded.Code() == 275 // SQLITE_CONSTRAINT_CHECK
}
