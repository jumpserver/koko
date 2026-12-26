package go_ora

import (
	"context"
	"math"

	"github.com/sijms/go-ora/v2/configurations"
)

const (
	chenFetchBytes = 128 << 10
	chenFirstRows  = 256
)

type chenFetchKey struct{}
type chenFetchHint struct{ rows, rowBytes, batchBytes int }

// WithChenPrefetch requests rows plus an EOF position for one bounded
// scalar SELECT. Oracle applies the byte budget to the initial response.
// This is a fetch hint, never a row or result memory limit.
func WithChenPrefetch(ctx context.Context, rows int) context.Context {
	if rows <= 0 {
		return ctx
	}
	return context.WithValue(ctx, chenFetchKey{}, chenFetchHint{rows: rows, batchBytes: chenFetchBytes})
}

// WithChenFetchBudget hints at the expected number of rows and upper row
// width of a bounded scalar query. Pass the derived context only to that
// QueryContext. The hint is not a result limit. Zero or unknown estimates
// leave prefetch unchanged. A fixed PREFETCH_ROWS takes precedence.
func WithChenFetchBudget(ctx context.Context, rows, rowBytes, batchBytes int) context.Context {
	if rows <= 0 || rowBytes <= 0 || batchBytes <= 0 {
		return ctx
	}
	if batchBytes > chenFetchBytes {
		batchBytes = chenFetchBytes
	}
	return context.WithValue(ctx, chenFetchKey{}, chenFetchHint{rows, rowBytes, batchBytes})
}

type chenFetchPlan struct {
	budget        int // zero for fixed-size fetches
	remaining     int // expected rows plus one to observe EOF, zero when unknown
	prefetchBytes int // initial full parse only
}

func (stmt *defaultStmt) startFetch(ctx context.Context) {
	config := stmt.connection.connOption
	stmt.chenFetch = chenFetchPlan{}
	stmt._noOfRowsToFetch = config.PrefetchRows
	if stmt.stmtType != SELECT || config.PrefetchRows != configurations.DefaultPrefetchRows {
		stmt.sizeFetch(true)
		return
	}
	stmt.chenFetch.budget = chenFetchBytes
	if ctx != nil && config.Lob == configurations.STREAM {
		if hint, ok := ctx.Value(chenFetchKey{}).(chenFetchHint); ok {
			stmt.chenFetch.budget = hint.batchBytes
			stmt.chenFetch.remaining = hint.rows
			if hint.rows < math.MaxInt {
				stmt.chenFetch.remaining++
			}
			if hint.rowBytes == 0 {
				stmt.chenFetch.prefetchBytes = hint.batchBytes
				stmt._noOfRowsToFetch = chenFirstRows
				if stmt.chenFetch.remaining < chenFirstRows {
					stmt._noOfRowsToFetch = stmt.chenFetch.remaining
				}
			} else {
				stmt._noOfRowsToFetch = stmt.chenFetch.rows(hint.rowBytes, chenFirstRows)
			}
		}
	}
	if len(stmt.columns) != 0 {
		stmt.sizeFetch(true)
	}
}

// rows bounds estimated payload and driver slots separately. Neither bound
// replaces the consumer's quota or limits a single oversized value.
func (plan chenFetchPlan) rows(width, limit int) int {
	if plan.remaining > 0 && limit > plan.remaining {
		limit = plan.remaining
	}
	if n := plan.budget / width; n < limit {
		limit = n
	}
	if limit < 1 {
		return 1
	}
	return limit
}

func (stmt *defaultStmt) sizeFetch(initial bool) {
	plan := stmt.chenFetch
	if stmt.chenJSONTextEnabled() && stmt._hasJSON {
		if stmt._noOfRowsToFetch > 4 {
			stmt._noOfRowsToFetch = 4
		}
		return
	}
	if plan.budget == 0 {
		return
	}
	limit := configurations.DefaultPrefetchRows
	// Post-fetch LOBs and LONGs can be much larger than their wire fields.
	// Keep their existing accounting only for continuation requests and
	// cap the row count independently. Never scale the initial fetch on it.
	streamTail := !initial && plan.remaining == 0 && (stmt._hasBLOB || stmt._hasLONG) && stmt.connection.connOption.Lob == configurations.STREAM
	if width := plan.rowWidth(stmt.columns, streamTail); width > 0 {
		// One []driver.Value header and two words per interface on 64-bit.
		limit = plan.rows(width, chenFetchBytes/(24+16*len(stmt.columns)))
		if streamTail && limit > chenFirstRows {
			limit = chenFirstRows
		}
	}
	if !initial || limit < stmt._noOfRowsToFetch {
		stmt._noOfRowsToFetch = limit
	}
}

func (plan chenFetchPlan) rowWidth(columns []ParameterInfo, streamTail bool) int {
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
		if size >= plan.budget-width {
			return plan.budget
		}
		width += size
	}
	return width
}
