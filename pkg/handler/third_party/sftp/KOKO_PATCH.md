# KoKo SFTP dependency

This directory contains the build sources, module metadata and license from
[`github.com/pkg/sftp` v1.13.11](https://github.com/pkg/sftp/tree/v1.13.11)
(`h1:0N92SLTB8JqASJB14ZLHHzFnBV8mG9zw4K7jghEFWuE=`).

The only source change sets `SftpServerWorkerCount` in `server.go` to 32.
The upstream request server has no option for the read/write worker count.
Its reply ordering and wait for outstanding I/O before CLOSE are unchanged.

When upgrading, update the versioned replacement in the root `go.mod` and
run `go test ./pkg/handler -run TestSFTPServerWorkerCount`.
