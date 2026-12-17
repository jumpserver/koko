package main

import (
	"errors"
	"net"
	"strings"
	"syscall"

	dm "gitee.com/chunanyong/dm"
	"github.com/ClickHouse/clickhouse-go/v2"
	db2 "github.com/go-db2/go-db2"
	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
	mssql "github.com/microsoft/go-mssqldb"
	oceanbase "github.com/oceanbase/go-oceanbase-driver"
	"github.com/sijms/go-ora/v2/network"
	"github.com/xo/usql/drivers"

	"github.com/jumpserver/koko/internal/dbconn"
	"github.com/jumpserver/koko/internal/usqltls"
	"github.com/jumpserver/koko/pkg/commandcontrol"
	"github.com/jumpserver/koko/tools/usql/internal/nosql"
)

func databaseConnectionResult(err error) commandcontrol.DatabaseConnectionResult {
	if err == nil {
		return commandcontrol.DatabaseConnected
	}
	var driverName string
	var driverErr *drivers.Error
	if errors.As(err, &driverErr) {
		driverName, err = driverErr.Driver, driverErr.Err
	}
	err = usqltls.MongoServerErrors(err)
	if result := commandcontrol.DatabaseTLSResult(dbconn.DriverTLSCause(driverName, err)); result != "" {
		return result
	}
	var network net.Error
	switch {
	case isDatabaseAuthenticationError(err):
		return commandcontrol.DatabaseAuthenticationFailed
	case errors.Is(err, syscall.ECONNREFUSED):
		return commandcontrol.DatabaseConnectionRefused
	case errors.As(err, &network) && network.Timeout(), driverHandshakeTimedOut(driverName, err):
		return commandcontrol.DatabaseConnectionTimedOut
	default:
		return commandcontrol.DatabaseConnectionFailed
	}
}

func driverHandshakeTimedOut(name string, err error) bool {
	if name != "sqlserver" {
		return false
	}
	// TDS 7 formats tls.Conn.Handshake errors with %v, including socket deadlines.
	const prefix = "TLS Handshake failed: "
	for ; err != nil; err = errors.Unwrap(err) {
		if cause, ok := strings.CutPrefix(err.Error(), prefix); ok {
			cause = strings.TrimPrefix(cause, "cannot read handshake packet: ")
			cause = strings.TrimPrefix(cause, "cannot send handshake packet: ")
			return cause == "context deadline exceeded" ||
				strings.HasPrefix(cause, "read tcp ") && strings.HasSuffix(cause, ": i/o timeout") ||
				strings.HasPrefix(cause, "write tcp ") && strings.HasSuffix(cause, ": i/o timeout")
		}
	}
	return false
}

func isDatabaseAuthenticationError(err error) bool {
	var ch *clickhouse.Exception
	var my *mysql.MySQLError
	var ob *oceanbase.MySQLError
	var pg *pq.Error
	var ibm *db2.Error
	var ms mssql.Error
	var ora *network.OracleError
	var dameng *dm.DmError
	switch {
	case errors.As(err, &ch):
		return ch.Code == 516
	case errors.As(err, &my):
		return my.Number == 1045
	case errors.As(err, &ob):
		return ob.Number == 1045
	case errors.As(err, &pg):
		return pg.Code == "28P01" || pg.Code == "28000"
	case errors.Is(err, db2.ErrAuthenticationFailed):
		return true
	case errors.As(err, &ibm):
		return ibm.SQLState == "28000"
	case errors.As(err, &ms):
		return ms.Number == 18456
	case errors.As(err, &ora):
		return ora.ErrCode == 1017
	case errors.As(err, &dameng):
		return dameng.ErrCode == -2501
	default:
		return nosql.IsAuthenticationError(err)
	}
}
