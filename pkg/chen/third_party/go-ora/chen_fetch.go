package go_ora

import "github.com/sijms/go-ora/v2/configurations"

const (
	fetchBatchBytes = 128 << 10
	maxStreamRows   = 256
)

func (stmt *defaultStmt) startFetch() {
	stmt._noOfRowsToFetch = stmt.connection.connOption.PrefetchRows
	stmt.sizeFetch(true)
}

// Keep the configured initial fetch. After describe, bound the estimated
// wire payload and in-memory row slots independently. Neither estimate
// caps the size of a single value or replaces the caller's result quota.
func (stmt *defaultStmt) sizeFetch(initial bool) {
	if stmt.chenJSONTextEnabled() && stmt._hasJSON {
		if stmt._noOfRowsToFetch > 4 {
			stmt._noOfRowsToFetch = 4
		}
		return
	}
	config := stmt.connection.connOption
	if stmt.stmtType != SELECT || config.PrefetchRows != configurations.DefaultPrefetchRows {
		return
	}
	limit := configurations.DefaultPrefetchRows
	// STREAM returns locators before the potentially much larger values.
	streamTail := !initial && (stmt._hasBLOB || stmt._hasLONG) && config.Lob == configurations.STREAM
	if width := fetchRowWidth(stmt.columns, streamTail); width > 0 {
		limit = fetchBatchBytes / width
		// One []driver.Value header and two words per interface on 64-bit.
		if n := fetchBatchBytes / (24 + 16*len(stmt.columns)); n < limit {
			limit = n
		}
		if streamTail && limit > maxStreamRows {
			limit = maxStreamRows
		}
		if limit < 1 {
			limit = 1
		}
	}
	if !initial || limit < stmt._noOfRowsToFetch {
		stmt._noOfRowsToFetch = limit
	}
}

func fetchRowWidth(columns []ParameterInfo, streamTail bool) int {
	width := 0
	for i := range columns {
		col := &columns[i]
		size := col.MaxLen
		switch col.DataType {
		case OCIClobLocator, OCIBlobLocator, LONG, LongRaw:
			if !streamTail {
				return 0
			}
			size = 86
			if col.isLongType() {
				size = 2
			}
		case NUMBER, NCHAR, CHAR, RAW, DATE, IBFloat, IBDouble, Boolean,
			TimeStampDTY, TimeStampTZ_DTY, TimeStampLTZ_DTY, TIMESTAMP, TIMESTAMPTZ, TimeStampeLTZ:
		default:
			return 0
		}
		if size <= 0 || col.MaxNoOfArrayElements > 0 || col.cusType != nil || col.IsJson || col.chenJSONText {
			return 0
		}
		if size >= fetchBatchBytes-width {
			return fetchBatchBytes
		}
		width += size
	}
	return width
}
