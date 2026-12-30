package httpd

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"

	"github.com/pkg/sftp"

	"github.com/jumpserver/koko/pkg/proxy"
	"github.com/jumpserver/koko/pkg/srvconn"
	"github.com/jumpserver/koko/sdk-go/model"
)

const transferChunkMaxSize = 2 * 1024 * 1024
const parallelUploads = 2

func readFullAt(reader io.ReaderAt, buffer []byte, offset int64) error {
	n, err := reader.ReadAt(buffer, offset)
	if n == len(buffer) && (err == nil || err == io.EOF) {
		return nil
	}
	if err == nil || err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// transferKeepBothCommitMu 保证当前进程内所有 WebSocket 会话的后缀选取与最终重命名连续执行。
var transferKeepBothCommitMu sync.Mutex

type sftpTransferResult struct {
	TransferID     string `json:"transfer_id"`
	CommittedBytes int64  `json:"committed_bytes"`
	TotalBytes     int64  `json:"total_bytes"`
	State          string `json:"state"`
	Duplicate      bool   `json:"duplicate,omitempty"`
}

type sftpTransferWrite func() (sftpTransferResult, error)

type sftpTransferChunk struct {
	Offset int64  `json:"offset"`
	SHA256 string `json:"sha256"`
	EOF    bool   `json:"eof"`
}

func transferStagePath(targetPath, transferID string) (string, error) {
	if targetPath == "" || transferID == "" || len(transferID) > 128 {
		return "", fmt.Errorf("invalid file transfer request")
	}
	for _, char := range transferID {
		if !(char >= 'a' && char <= 'z') && !(char >= 'A' && char <= 'Z') && !(char >= '0' && char <= '9') && char != '-' && char != '_' {
			return "", fmt.Errorf("invalid file transfer id")
		}
	}
	base := path.Base(targetPath)
	if base == "." || base == "/" || base == "" {
		return "", fmt.Errorf("invalid file transfer target")
	}
	return path.Join(path.Dir(targetPath), fmt.Sprintf(".%s.jms-transfer-%s.part", base, transferID)), nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// checksumChain folds per-chunk digests instead of re-hashing every byte:
//
//	state[0] = 32 zero bytes
//	state[i] = SHA256(state[i-1] || SHA256(chunk[i]))
//
// Chunk digests are already computed to validate each write, so the whole-file
// witness costs one 64-byte hash per chunk on both ends. The browser pays the
// same, which is the point: a hand written incremental SHA256 over every byte
// was the client's CPU cost.
type checksumChain struct {
	state [sha256.Size]byte
}

func (c *checksumChain) push(chunkSum [sha256.Size]byte) {
	hash := sha256.New()
	_, _ = hash.Write(c.state[:])
	_, _ = hash.Write(chunkSum[:])
	hash.Sum(c.state[:0])
}

func (c *checksumChain) hex() string {
	return hex.EncodeToString(c.state[:])
}

// On reconnect, only the unobserved prefix needs to be read for verification.
// Reuse those bytes for the recording, then fold in acknowledged writes.
func chainReaderAt(reader io.ReaderAt, size, chunkSize int64, resumed []doneTransferChunk, record *proxy.FTPFileRecording) (string, error) {
	if size < 0 || chunkSize <= 0 || chunkSize > transferChunkMaxSize {
		return "", fmt.Errorf("invalid file transfer chunk size")
	}
	prefix := size
	for i := len(resumed) - 1; i >= 0; i-- {
		if prefix <= 0 || resumed[i].length != (prefix-1)%chunkSize+1 {
			// An interrupted transfer can leave a partial checksum block.
			prefix, resumed = size, nil
			break
		}
		prefix -= resumed[i].length
	}
	var chain checksumChain
	buffer := make([]byte, min(chunkSize, prefix))
	for offset := int64(0); offset < prefix; {
		block := buffer[:min(chunkSize, prefix-offset)]
		if err := readFullAt(reader, block, offset); err != nil {
			return "", err
		}
		chain.push(sha256.Sum256(block))
		record.RecordAt(block, offset)
		offset += int64(len(block))
	}
	for _, entry := range resumed {
		chain.push(entry.sum)
	}
	return chain.hex(), nil
}

func (u *sftpVolume) openTransferRead(path string) (transferIO, error) {
	if u.openRead != nil {
		return u.openRead(path)
	}
	return u.conn.Open(path)
}

func (u *sftpVolume) openTransferWrite(path string, create bool) (transferIO, error) {
	if u.openWrite != nil {
		return u.openWrite(path, create)
	}
	return u.conn.OpenUploadTemp(path, create)
}

func (u *sftpVolume) closeTransferReadLocked() {
	if u.transferRead == nil {
		return
	}
	c := u.transferRead
	u.transferRead = nil
	_ = c.file.Close()
	c.record.Discard()
}

func (u *sftpVolume) closeTransferWriteLocked(c *cachedTransferFile) {
	delete(u.transferWrites, c.id)
	if c.file != nil {
		_ = c.file.Close()
	}
	c.record.Discard()
}

func (u *sftpVolume) releaseWriteLocked(c *cachedTransferFile) {
	c.inUse--
	if c.closing && c.inUse == 0 {
		u.closeTransferWriteLocked(c)
	}
	u.writeIdle.Broadcast()
}

// Keep handle ownership across requests. Prepare and commit share the volume
// read lock, so independent files can wait on SFTP without blocking each other.
func (u *sftpVolume) writerLocked(id, target, stage string, total int64) (*cachedTransferFile, error) {
	target = path.Clean(target)
	if c := u.transferWrites[id]; c != nil {
		if c.busy || c.closing || c.path != stage || c.target != target || c.total != total {
			return nil, fmt.Errorf("file transfer is busy or inconsistent")
		}
		return c, nil
	}
	if len(u.transferWrites) >= parallelUploads {
		return nil, fmt.Errorf("too many concurrent file transfers")
	}
	for _, other := range u.transferWrites {
		if other.target == target || other.path == target || other.target == stage || other.path == stage {
			return nil, fmt.Errorf("file transfer target is busy")
		}
	}
	c := &cachedTransferFile{
		id: id, path: stage, target: target, total: total,
		inFlight: make(map[int64]int64), done: make(map[int64]doneTransferChunk),
	}
	u.transferWrites[id] = c
	return c, nil
}

func (u *sftpVolume) reserveWriter(id, target, stage string, total int64) (*cachedTransferFile, error) {
	u.writeMu.Lock()
	defer u.writeMu.Unlock()
	c, err := u.writerLocked(id, target, stage, total)
	if err != nil {
		return nil, err
	}
	if c.inUse != 0 {
		return nil, fmt.Errorf("file transfer write in progress")
	}
	c.busy = true
	return c, nil
}

func (u *sftpVolume) finishReservation(c *cachedTransferFile) {
	u.writeMu.Lock()
	defer u.writeMu.Unlock()
	c.busy = false
	if c.file == nil {
		delete(u.transferWrites, c.id)
	}
}

func (c *cachedTransferFile) nextAccept() int64 {
	pos := c.committed
	for {
		if n, ok := c.inFlight[pos]; ok {
			pos += n
			continue
		}
		if entry, ok := c.done[pos]; ok {
			pos += entry.length
			continue
		}
		return pos
	}
}

func (c *cachedTransferFile) drainCommitted() {
	for {
		entry, ok := c.done[c.committed]
		if !ok {
			return
		}
		delete(c.done, c.committed)
		if c.committed == c.digested {
			c.chain.push(entry.sum)
		} else {
			// Keep only a contiguous suffix, bounded even for tiny packets.
			if len(c.resumed) == 8192 {
				c.resumed = c.resumed[:0]
			}
			c.resumed = append(c.resumed, entry)
		}
		c.digested += entry.length
		c.committed += entry.length
	}
}

func isSftpNotExist(err error) bool {
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
		return true
	}
	var statusErr *sftp.StatusError
	return errors.As(err, &statusErr) && statusErr.FxCode() == sftp.ErrSSHFxNoSuchFile
}

// nextTransferTargetPath 在目标路径可用时直接返回原路径，否则按照“名称 (序号).扩展名”的规则
// 查找第一个可用的同级路径。没有独立扩展名的点文件会保留完整名称，例如“.env”会变为“.env (1)”。
func nextTransferTargetPath(targetPath string, exists func(string) (bool, error)) (string, error) {
	available, err := exists(targetPath)
	if err != nil || !available {
		return targetPath, err
	}
	filename := path.Base(targetPath)
	extension := path.Ext(filename)
	if strings.TrimSuffix(filename, extension) == "" {
		extension = ""
	}
	base := strings.TrimSuffix(filename, extension)
	directory := path.Dir(targetPath)
	for index := 1; index <= 10000; index++ {
		candidate := path.Join(directory, fmt.Sprintf("%s (%d)%s", base, index, extension))
		occupied, statErr := exists(candidate)
		if statErr != nil {
			return "", statErr
		}
		if !occupied {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("unable to find an available file transfer target")
}

// transferTargetExists 区分 SFTP 路径不存在与其他 Stat 错误，避免把权限或连接错误误判为路径可用。
func (u *sftpVolume) transferTargetExists(targetPath string) (bool, error) {
	_, err := u.conn.Stat(targetPath)
	if err == nil {
		return true, nil
	}
	if isSftpNotExist(err) {
		return false, nil
	}
	return false, err
}

// commitKeepBothTarget 在当前进程内串行执行候选路径选择和重命名。如果其他进程在 Stat 与 Rename
// 之间抢占候选路径，则识别该冲突并使用下一个可用后缀重试。
func commitKeepBothTarget(
	targetPath string,
	exists func(string) (bool, error),
	rename func(string) error,
) (string, error) {
	transferKeepBothCommitMu.Lock()
	defer transferKeepBothCommitMu.Unlock()

	for attempts := 0; attempts < 10000; attempts++ {
		candidate, err := nextTransferTargetPath(targetPath, exists)
		if err != nil {
			return "", err
		}
		if err = rename(candidate); err == nil {
			return candidate, nil
		}
		occupied, statErr := exists(candidate)
		if statErr != nil {
			return "", statErr
		}
		if !occupied {
			return "", err
		}
	}
	return "", fmt.Errorf("unable to commit an available file transfer target")
}

func validTransferPolicy(policy string) bool {
	switch policy {
	case "ask", "skip", "overwrite", "keep_both", "session":
		return true
	}
	return false
}

func (u *sftpVolume) prepareTransfer(transferID, targetPath string, totalSize int64, conflictPolicy string) (sftpTransferResult, error) {
	u.lock.RLock()
	defer u.lock.RUnlock()
	if u.closed.Load() {
		return sftpTransferResult{}, os.ErrClosed
	}
	if totalSize < 0 {
		return sftpTransferResult{}, fmt.Errorf("invalid file transfer size")
	}
	if err := u.conn.CheckUploadSize(targetPath, totalSize); err != nil {
		return sftpTransferResult{}, err
	}
	if !validTransferPolicy(conflictPolicy) {
		return sftpTransferResult{}, fmt.Errorf("invalid file transfer conflict policy")
	}
	stagePath, err := transferStagePath(targetPath, transferID)
	if err != nil {
		return sftpTransferResult{}, err
	}
	c, err := u.reserveWriter(transferID, targetPath, stagePath, totalSize)
	if err != nil {
		return sftpTransferResult{}, err
	}
	defer u.finishReservation(c)
	if c.file != nil {
		return sftpTransferResult{TransferID: transferID, CommittedBytes: c.committed, TotalBytes: totalSize, State: "ready"}, nil
	}

	// A resumable stage takes precedence over a conflict at the final path.
	targetStat := make(chan error, 1)
	go func() {
		_, err := u.conn.Stat(targetPath)
		targetStat <- err
	}()
	info, stageErr := u.conn.Stat(stagePath)
	targetErr := <-targetStat
	create := isSftpNotExist(stageErr)
	switch {
	case stageErr == nil:
		if info.Size() > totalSize {
			return sftpTransferResult{}, fmt.Errorf("file transfer stage exceeds expected size")
		}
		c.committed = info.Size()
	case !create:
		return sftpTransferResult{}, stageErr
	case targetErr != nil && !isSftpNotExist(targetErr):
		return sftpTransferResult{}, targetErr
	case targetErr == nil && conflictPolicy == "skip":
		return sftpTransferResult{TransferID: transferID, TotalBytes: totalSize, State: "skipped"}, nil
	case targetErr == nil && conflictPolicy == "ask":
		return sftpTransferResult{TransferID: transferID, TotalBytes: totalSize, State: "conflict"}, nil
	}
	file, err := u.openTransferWrite(stagePath, create)
	if err != nil {
		return sftpTransferResult{}, err
	}
	c.file = file
	c.record = u.recorder.Begin(totalSize)
	return sftpTransferResult{TransferID: transferID, CommittedBytes: c.committed, TotalBytes: totalSize, State: "ready"}, nil
}

func (u *sftpVolume) readTransferChunk(transferID, sourcePath string, offset, length int64) (data []byte, chunk sftpTransferChunk, err error) {
	if transferID == "" || offset < 0 || length <= 0 || length > transferChunkMaxSize {
		return nil, sftpTransferChunk{}, fmt.Errorf("invalid file transfer range")
	}
	u.lock.Lock()
	c, err := u.readHandleLocked(transferID, sourcePath)
	if err != nil {
		u.lock.Unlock()
		return nil, sftpTransferChunk{}, err
	}
	c.inUse++
	u.lock.Unlock()
	defer func() {
		if err != nil {
			c.record.Discard()
		}
		u.lock.Lock()
		c.inUse--
		c.readEOF = c.readEOF || chunk.EOF
		c.closing = c.closing || err != nil || c.readEOF
		finish := c.closing && c.inUse == 0 && u.transferRead == c
		if finish {
			u.transferRead = nil
		}
		u.readIdle.Broadcast()
		u.lock.Unlock()
		if finish {
			if c.readEOF && !u.closed.Load() {
				c.record.FillGaps(c.file, c.readInfo.Size())
			}
			if closeErr := c.file.Close(); closeErr == nil && c.readEOF && !u.closed.Load() {
				c.record.Finish(c.readLog, c.readInfo.Size())
			} else {
				c.record.Discard()
			}
		}
	}()

	size := c.readInfo.Size()
	length = min(length, max(0, size-offset))
	data = make([]byte, length)
	if length > 0 {
		if err = readFullAt(c.file, data, offset); err != nil {
			return nil, sftpTransferChunk{}, err
		}
	}
	eof := offset+length >= size
	// Stat once at open, then revalidate a multi-chunk file at EOF.
	if eof && offset > 0 {
		info, statErr := c.file.Stat()
		if statErr != nil {
			return nil, sftpTransferChunk{}, statErr
		}
		if info.Size() != size || !info.ModTime().Equal(c.readInfo.ModTime()) {
			return nil, sftpTransferChunk{}, fmt.Errorf("file changed during download")
		}
	}
	c.record.RecordAt(data, offset)
	return data, sftpTransferChunk{Offset: offset, SHA256: sha256Hex(data), EOF: eof}, nil
}

func (u *sftpVolume) readHandleLocked(id, path string) (*cachedTransferFile, error) {
	for {
		if u.closed.Load() {
			return nil, os.ErrClosed
		}
		c := u.transferRead
		if c == nil {
			break
		}
		if c.id == id && c.path == path && !c.closing {
			return c, nil
		}
		if c.inUse == 0 {
			u.closeTransferReadLocked()
			break
		}
		u.readIdle.Wait()
	}
	file, err := u.openTransferRead(path)
	if err != nil {
		return nil, err
	}
	c := &cachedTransferFile{id: id, path: path, file: file}
	if sf, ok := file.(*srvconn.SftpFile); ok {
		c.readInfo, err = sf.OpenInfo()
		c.readLog = sf.FTPLog
	} else {
		c.readInfo, err = file.Stat()
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if c.readLog != nil {
		c.record = u.recorder.Begin(c.readInfo.Size())
	}
	u.transferRead = c
	return c, nil
}

// Reserve the offset before dispatching remote I/O. The returned write must run
// once to release the retained file, including when the volume has been closed.
func (u *sftpVolume) prepareTransferWrite(transferID, targetPath string, totalSize, offset int64, expectedSHA256 string, data []byte) (sftpTransferWrite, error) {
	chunkSum := sha256.Sum256(data)
	if totalSize < 0 || offset < 0 || offset > totalSize || len(data) == 0 || len(data) > transferChunkMaxSize || int64(len(data)) > totalSize-offset || !strings.EqualFold(expectedSHA256, hex.EncodeToString(chunkSum[:])) {
		return nil, fmt.Errorf("invalid file transfer chunk")
	}
	stagePath, err := transferStagePath(targetPath, transferID)
	if err != nil {
		return nil, err
	}
	length := int64(len(data))

	u.lock.RLock()
	defer u.lock.RUnlock()
	u.writeMu.Lock()
	if u.closed.Load() {
		u.writeMu.Unlock()
		return nil, os.ErrClosed
	}
	if err := u.conn.CheckUploadSize(targetPath, totalSize); err != nil {
		u.writeMu.Unlock()
		return nil, err
	}
	newHandle := u.transferWrites[transferID] == nil
	c, err := u.writeHandleLocked(transferID, targetPath, stagePath, offset, totalSize)
	if err != nil {
		u.writeMu.Unlock()
		return nil, err
	}
	committedBytes := c.committed
	duplicate := offset < committedBytes
	if c.closing || c.total != totalSize || committedBytes > totalSize || (duplicate && offset+length > committedBytes) || (!duplicate && offset != c.nextAccept()) {
		if newHandle {
			u.closeTransferWriteLocked(c)
		}
		u.writeMu.Unlock()
		return nil, fmt.Errorf("file transfer chunk offset is out of order")
	}
	if !duplicate {
		if len(c.inFlight)+len(c.done) >= 2 {
			u.writeMu.Unlock()
			return nil, fmt.Errorf("file transfer write pipeline full")
		}
		c.inFlight[offset] = length
	}
	c.inUse++
	u.writeMu.Unlock()

	return func() (sftpTransferResult, error) {
		file := c.file
		if duplicate {
			defer func() {
				u.writeMu.Lock()
				defer u.writeMu.Unlock()
				u.releaseWriteLocked(c)
			}()
			reader := file
			if stage, ok := file.(*srvconn.SftpFile); ok && stage.WriteOnly {
				reader, err = u.conn.OpenUploadReader(stagePath)
				if err != nil {
					return sftpTransferResult{}, err
				}
				defer reader.Close()
			}
			existing := make([]byte, len(data))
			n, readErr := reader.ReadAt(existing, offset)
			if readErr != nil && readErr != io.EOF {
				return sftpTransferResult{}, readErr
			}
			if n != len(data) || !strings.EqualFold(sha256Hex(existing), expectedSHA256) {
				return sftpTransferResult{}, fmt.Errorf("file transfer duplicate chunk does not match")
			}
			return sftpTransferResult{TransferID: transferID, CommittedBytes: committedBytes, TotalBytes: totalSize, State: "ready", Duplicate: true}, nil
		}
		n, writeErr := file.WriteAt(data, offset)
		if writeErr == nil && n != len(data) {
			writeErr = io.ErrShortWrite
		}
		if writeErr == nil {
			c.record.RecordAt(data, offset)
		}
		committedBytes, err = u.completeWrite(c, offset, length, chunkSum, writeErr)
		if err != nil {
			return sftpTransferResult{}, err
		}
		return sftpTransferResult{TransferID: transferID, CommittedBytes: committedBytes, TotalBytes: totalSize, State: "ready"}, nil
	}, nil
}

func (u *sftpVolume) completeWrite(c *cachedTransferFile, offset, length int64, chunkSum [32]byte, writeErr error) (int64, error) {
	u.writeMu.Lock()
	defer u.writeMu.Unlock()
	defer u.releaseWriteLocked(c)
	delete(c.inFlight, offset)
	if writeErr != nil {
		c.closing = true
		return 0, writeErr
	}
	c.done[offset] = doneTransferChunk{length: length, sum: chunkSum}
	c.drainCommitted()
	end := offset + length
	for c.committed < end && !u.closed.Load() && !c.closing {
		u.writeIdle.Wait()
	}
	if c.committed < end || u.closed.Load() {
		return 0, fmt.Errorf("file transfer write aborted")
	}
	return end, nil
}

func (u *sftpVolume) writeHandleLocked(transferID, target, path string, offset, totalSize int64) (*cachedTransferFile, error) {
	c, err := u.writerLocked(transferID, target, path, totalSize)
	if err != nil || c.file != nil {
		return c, err
	}
	defer func() {
		if c.file == nil {
			delete(u.transferWrites, transferID)
		}
	}()
	file, err := u.openTransferWrite(path, false)
	var committed int64
	created := false
	// Some SFTP servers do not retain a just-created zero-byte file between
	// separate requests. The first chunk can safely recreate it; subsequent
	// chunks must keep failing so a resumable transfer never skips data.
	if err != nil && offset == 0 && isSftpNotExist(err) {
		file, err = u.openTransferWrite(path, true)
		created = err == nil
	}
	if err != nil {
		return nil, err
	}
	if !created {
		info, statErr := file.Stat()
		if statErr != nil {
			_ = file.Close()
			return nil, statErr
		}
		committed = info.Size()
	}
	c.file, c.committed = file, committed
	c.record = u.recorder.Begin(totalSize)
	return c, nil
}

func (u *sftpVolume) transferStatus(transferID, targetPath string, totalSize int64) (sftpTransferResult, error) {
	u.lock.Lock()
	defer u.lock.Unlock()
	if u.closed.Load() {
		return sftpTransferResult{}, os.ErrClosed
	}
	if totalSize < 0 {
		return sftpTransferResult{}, fmt.Errorf("invalid file transfer size")
	}
	stagePath, err := transferStagePath(targetPath, transferID)
	if err != nil {
		return sftpTransferResult{}, err
	}
	info, err := u.conn.Stat(stagePath)
	if err != nil {
		if isSftpNotExist(err) {
			return sftpTransferResult{TransferID: transferID, TotalBytes: totalSize, State: "missing"}, nil
		}
		return sftpTransferResult{}, err
	}
	if info.Size() > totalSize {
		return sftpTransferResult{}, fmt.Errorf("file transfer stage exceeds expected size")
	}
	return sftpTransferResult{TransferID: transferID, CommittedBytes: info.Size(), TotalBytes: totalSize, State: "ready"}, nil
}

func (u *sftpVolume) commitTransfer(transferID, targetPath string, totalSize, chunkSize int64, expectedSHA256, conflictPolicy string) (sftpTransferResult, error) {
	u.lock.RLock()
	defer u.lock.RUnlock()
	if u.closed.Load() {
		return sftpTransferResult{}, os.ErrClosed
	}
	if totalSize < 0 || !validTransferPolicy(conflictPolicy) {
		return sftpTransferResult{}, fmt.Errorf("invalid file transfer commit")
	}
	if err := u.conn.CheckUploadSize(targetPath, totalSize); err != nil {
		return sftpTransferResult{}, err
	}
	stagePath, err := transferStagePath(targetPath, transferID)
	if err != nil {
		return sftpTransferResult{}, err
	}
	if chunkSize <= 0 || chunkSize > transferChunkMaxSize {
		return sftpTransferResult{}, fmt.Errorf("invalid file transfer chunk size")
	}
	var record *proxy.FTPFileRecording
	var resumed []doneTransferChunk
	var sum string
	c, err := u.reserveWriter(transferID, targetPath, stagePath, totalSize)
	if err != nil {
		return sftpTransferResult{}, err
	}
	defer u.finishReservation(c)
	if c.file != nil {
		file := c.file
		c.file = nil
		record = c.record
		defer record.Discard()
		if err := file.Close(); err != nil {
			return sftpTransferResult{}, err
		}
		if c.total != totalSize || c.committed != totalSize {
			return sftpTransferResult{}, fmt.Errorf("file transfer is incomplete")
		}
		if c.digested == totalSize {
			sum = c.chain.hex()
		} else {
			resumed = c.resumed
		}
	} else {
		record = u.recorder.Begin(totalSize)
		defer record.Discard()
	}
	if sum == "" {
		file, err := u.conn.OpenUploadReader(stagePath)
		if err != nil {
			return sftpTransferResult{}, err
		}
		closed := false
		defer func() {
			if !closed {
				_ = file.Close()
			}
		}()
		info, err := file.Stat()
		if err != nil {
			return sftpTransferResult{}, err
		}
		if info.Size() != totalSize {
			return sftpTransferResult{}, fmt.Errorf("file transfer is incomplete")
		}
		sum, err = chainReaderAt(file, totalSize, chunkSize, resumed, record)
		if err != nil {
			return sftpTransferResult{}, err
		}
		if info, err = file.Stat(); err != nil {
			return sftpTransferResult{}, err
		} else if info.Size() != totalSize {
			return sftpTransferResult{}, fmt.Errorf("file transfer size changed during commit")
		}
		closed = true
		if err := file.Close(); err != nil {
			return sftpTransferResult{}, err
		}
	}
	if !strings.EqualFold(sum, expectedSHA256) {
		return sftpTransferResult{}, fmt.Errorf("file transfer checksum mismatch")
	}
	var ftpLog *model.FTPLog
	if conflictPolicy == "keep_both" {
		_, err = commitKeepBothTarget(targetPath, u.transferTargetExists, func(candidate string) error {
			var commitErr error
			ftpLog, commitErr = u.conn.CommitUploadWithPolicy(stagePath, candidate, "keep_both")
			return commitErr
		})
		if err != nil {
			return sftpTransferResult{}, err
		}
	} else {
		ftpLog, err = u.conn.CommitUploadWithPolicy(stagePath, targetPath, conflictPolicy)
	}
	if err != nil {
		return sftpTransferResult{}, err
	}
	record.Finish(ftpLog, totalSize)
	return sftpTransferResult{TransferID: transferID, CommittedBytes: totalSize, TotalBytes: totalSize, State: "completed"}, nil
}

func (u *sftpVolume) cancelTransfer(transferID, targetPath string, discard bool) (sftpTransferResult, error) {
	stagePath, err := transferStagePath(targetPath, transferID)
	if err != nil {
		return sftpTransferResult{}, err
	}
	u.lock.Lock()
	defer u.lock.Unlock()
	if u.closed.Load() {
		return sftpTransferResult{}, os.ErrClosed
	}
	u.writeMu.Lock()
	for _, other := range u.transferWrites {
		if other.id != transferID && (other.path == stagePath || other.target == stagePath) {
			u.writeMu.Unlock()
			return sftpTransferResult{}, fmt.Errorf("file transfer target is busy")
		}
	}
	if c := u.transferWrites[transferID]; c != nil {
		if c.path != stagePath || c.target != path.Clean(targetPath) {
			u.writeMu.Unlock()
			return sftpTransferResult{}, fmt.Errorf("file transfer path does not match")
		}
		for c.inUse > 0 {
			u.writeIdle.Wait()
		}
		if u.transferWrites[transferID] == c {
			u.closeTransferWriteLocked(c)
		}
	}
	u.writeMu.Unlock()
	if discard {
		if err = u.conn.DiscardUploadTemp(stagePath); err != nil && !isSftpNotExist(err) {
			return sftpTransferResult{}, err
		}
	}
	return sftpTransferResult{TransferID: transferID, State: "ready"}, nil
}
