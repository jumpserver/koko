package main

import (
	"context"
	"log"
	"os"

	_ "github.com/xo/usql/drivers/oracle"
	_ "github.com/xo/usql/drivers/sqlserver"

	"github.com/jumpserver/koko/internal/usqltls"
	_ "github.com/jumpserver/koko/tools/usql/drivers/clickhouse"
	_ "github.com/jumpserver/koko/tools/usql/drivers/dameng"
	_ "github.com/jumpserver/koko/tools/usql/drivers/db2"
	_ "github.com/jumpserver/koko/tools/usql/drivers/mysql"
	_ "github.com/jumpserver/koko/tools/usql/drivers/oceanbase"
	_ "github.com/jumpserver/koko/tools/usql/drivers/postgres"
)

func main() {
	if err := usqltls.Load(); err != nil {
		log.Fatal(err)
	}
	if err := New(os.Args).ExecuteContext(context.Background()); err != nil {
		log.Fatal(err)
	}
}
