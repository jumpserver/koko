# Native MongoDB and Redis clients in usql

MongoDB and Redis terminal sessions start `usql` and use its native session
modes. Passwords use the existing PTY password exchange and are excluded from
process arguments. The password reader does not echo characters, so KoKo
preserves the first usql prompt instead of draining legacy password-mask bytes.
Session history is disabled in these child processes; KoKo retains its existing
command control and recording paths. MongoDB HTTP gateways, connection options,
authentication source and TLS parameters are retained. Redis supports its
database, ACL username and Cluster routing flag through the usql URL.
KoKo runs each database terminal as `nobody` and passes its configured CA,
client certificate and key to the bundled usql in memory through a private pipe.
Each interactive session gets a separate `0700` working directory, also used
as `TMPDIR`. KoKo runs the system `mktemp -d` as `nobody` and runs `rm`
as the same user if startup fails or when the child process exits.
If KoKo itself is killed before cleanup runs, the directory can remain under
`/tmp/koko-usql-session-*`. Sessions share the same OS identity, so filesystem
permissions for `nobody` still apply to absolute paths.

The usql implementation uses gomongo, Go drivers and an embedded pure-Go Goja
JavaScript engine. MongoDB includes scripts, BSON/EJSON, streaming cursors, bulk
writes, transactions, change streams, user/role and replica-set/sharding helpers.
Node.js modules and client-side field encryption are not included; this is not
complete mongosh compatibility. Redis includes persistent SELECT/WATCH/transactions,
binary arguments, subscriptions, MONITOR and Cluster routing. Stateful Cluster
commands require a direct node connection. See the matching usql README for
the full supported scope.

## Packaging

The application image builds the client from `tools/usql`, checks that this
binary advertises both `mongodb` and `redis`, and installs it on PATH.
The base image only caches the Go dependencies for this module; no separate
client tag, mongosh, or redis-tools installation is needed.

## Verification

`pkg/srvconn/conn_nosql_test.go` checks credential-free command arguments,
IPv6 endpoints, TLS/proxy/Cluster options, and the first interactive prompt.
The opt-in `TestLiveNativeNoSQLPTY` uses `USQL_NOSQL_TEST_BINARY` and private
`USQL_MONGODB_TEST_DSN_FILE` / `USQL_REDIS_TEST_DSN_FILE` test URLs to exercise
the actual usql subprocess through KoKo's password exchange. This is a local
connection test, not a full Core/Web-terminal audit or a deployed image test.
