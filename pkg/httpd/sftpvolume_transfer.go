package httpd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/pkg/sftp"

	"github.com/jumpserver-dev/sdk-go/model"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/pkg/srvconn"
)

const transferChunkMaxSize = 2 * 1024 * 1024

// Audit recording keeps its original 64KB chunk sequence.
const transferRecordChunkSize = 64 * 1024

func readFullAt(reader io.ReaderAt, buffer []byte, offset int64) error {
	n, err := reader.ReadAt(buffer, offset)
	if n == len(buffer) {
		return nil
	}
	if err == nil || err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// readsPastSize reports whether the file still has data after size.
func readsPastSize(reader io.ReaderAt, size int64) (bool, error) {
	var extra [1]byte
	n, err := reader.ReadAt(extra[:], size)
	if n > 0 {
		return true, nil
	}
	if err == nil || err == io.EOF {
		return false, nil
	}
	return false, err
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

// chainReaderAt rebuilds the chain from stored bytes, used when the running
// chain does not cover the whole file (resume) and for audit recording.
func chainReaderAt(reader io.ReaderAt, size, chunkSize int64) (string, error) {
	if chunkSize <= 0 || chunkSize > transferChunkMaxSize {
		return "", fmt.Errorf("invalid file transfer chunk size")
	}
	var chain checksumChain
	buffer := make([]byte, min(chunkSize, max(size, 1)))
	for offset := int64(0); offset < size; {
		block := buffer[:min(chunkSize, size-offset)]
		if err := readFullAt(reader, block, offset); err != nil {
			return "", err
		}
		chain.push(sha256.Sum256(block))
		offset += int64(len(block))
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
	_ = u.transferRead.file.Close()
	u.transferRead.readRecord.discard()
	u.transferRead = nil
}

func (u *sftpVolume) closeTransferWriteLocked() error {
	if u.transferWrite == nil {
		return nil
	}
	err := u.transferWrite.file.Close()
	u.transferWrite = nil
	u.writeIdle.Broadcast()
	if u.azureWrite.Swap(false) {
		return err
	}
	return nil
}

// Azure requires an exclusive writer. Wait for pending chunks before
// switching files or opening the stage for verification.
func (u *sftpVolume) flushTransferWriteLocked(path string) (*cachedTransferFile, error) {
	for !u.closed.Load() {
		writer := u.transferWrite
		if writer == nil || (path != "" && path != writer.path) {
			return nil, nil
		}
		if !u.azureWrite.Load() || writer.inUse == 0 {
			return writer, u.closeTransferWriteLocked()
		}
		u.writeIdle.Wait()
	}
	return nil, os.ErrClosed
}

func (u *sftpVolume) retainReadLocked() {
	if u.transferRead != nil {
		u.transferRead.inUse++
	}
}

func (u *sftpVolume) retainWriteLocked() {
	if u.transferWrite != nil {
		u.transferWrite.inUse++
	}
}

func (u *sftpVolume) releaseReadLocked(closeAfter bool) {
	if u.transferRead == nil {
		return
	}
	if u.transferRead.inUse > 0 {
		u.transferRead.inUse--
	}
	if closeAfter {
		u.transferRead.closing = true
	}
	if u.transferRead.closing && u.transferRead.inUse == 0 {
		u.closeTransferReadLocked()
	}
	u.writeIdle.Broadcast()
}

func (u *sftpVolume) releaseWriteLocked(closeAfter bool, committed *int64) {
	if u.transferWrite == nil {
		return
	}
	if committed != nil {
		u.transferWrite.committed = *committed
	}
	if u.transferWrite.inUse > 0 {
		u.transferWrite.inUse--
	}
	if closeAfter {
		u.transferWrite.closing = true
	}
	if u.transferWrite.closing && u.transferWrite.inUse == 0 {
		u.closeTransferWriteLocked()
	}
}

func (u *sftpVolume) finishRead(cached, closeAfter bool) {
	if !cached {
		return
	}
	u.lock.Lock()
	defer u.lock.Unlock()
	u.releaseReadLocked(closeAfter)
}

func (u *sftpVolume) finishWrite(writer *cachedTransferFile) {
	u.lock.Lock()
	defer u.lock.Unlock()
	if u.transferWrite == writer {
		u.releaseWriteLocked(false, nil)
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
		c.chain.push(entry.sum)
		c.digested += entry.length
		c.committed += entry.length
	}
}

func newCachedTransferFile(id, path string, file transferIO, committed int64) *cachedTransferFile {
	return &cachedTransferFile{
		id: id, path: path, file: file, committed: committed,
		inFlight: make(map[int64]int64),
		done:     make(map[int64]doneTransferChunk),
	}
}

func (u *sftpVolume) cacheWriteLocked(transferID, path string, file transferIO, committed int64) {
	u.closeTransferWriteLocked()
	if transferID == "" {
		return
	}
	u.transferWrite = newCachedTransferFile(transferID, path, file, committed)
	if f, ok := file.(*srvconn.SftpFile); ok {
		u.azureWrite.Store(f.AzureBlob)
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

func (u *sftpVolume) prepareTransfer(transferID, targetPath string, totalSize int64, conflictPolicy string) (sftpTransferResult, error) {
	u.lock.Lock()
	defer u.lock.Unlock()
	if u.closed.Load() {
		return sftpTransferResult{}, os.ErrClosed
	}
	if totalSize < 0 {
		return sftpTransferResult{}, fmt.Errorf("invalid file transfer size")
	}
	if err := u.conn.CheckUploadSize(targetPath, totalSize); err != nil {
		return sftpTransferResult{}, err
	}
	if conflictPolicy != "ask" && conflictPolicy != "overwrite" && conflictPolicy != "skip" && conflictPolicy != "keep_both" {
		return sftpTransferResult{}, fmt.Errorf("invalid file transfer conflict policy")
	}
	stagePath, err := transferStagePath(targetPath, transferID)
	if err != nil {
		return sftpTransferResult{}, err
	}
	if u.azureWrite.Load() {
		if _, err := u.flushTransferWriteLocked(""); err != nil {
			return sftpTransferResult{}, err
		}
	}
	if info, statErr := u.conn.Stat(stagePath); statErr == nil {
		if info.Size() > totalSize {
			return sftpTransferResult{}, fmt.Errorf("file transfer stage exceeds expected size")
		}
		file, openErr := u.openTransferWrite(stagePath, false)
		if openErr != nil {
			return sftpTransferResult{}, openErr
		}
		u.cacheWriteLocked(transferID, stagePath, file, info.Size())
		return sftpTransferResult{TransferID: transferID, CommittedBytes: info.Size(), TotalBytes: totalSize, State: "ready"}, nil
	} else if !isSftpNotExist(statErr) {
		return sftpTransferResult{}, statErr
	}

	if _, statErr := u.conn.Stat(targetPath); statErr == nil {
		if conflictPolicy == "skip" {
			return sftpTransferResult{TransferID: transferID, TotalBytes: totalSize, State: "skipped"}, nil
		}
		if conflictPolicy == "ask" {
			return sftpTransferResult{TransferID: transferID, TotalBytes: totalSize, State: "conflict"}, nil
		}
		if conflictPolicy != "overwrite" && conflictPolicy != "keep_both" {
			return sftpTransferResult{}, fmt.Errorf("target file already exists")
		}
	} else if !isSftpNotExist(statErr) {
		return sftpTransferResult{}, statErr
	}

	file, err := u.openTransferWrite(stagePath, true)
	if err != nil {
		return sftpTransferResult{}, err
	}
	u.cacheWriteLocked(transferID, stagePath, file, 0)
	return sftpTransferResult{TransferID: transferID, TotalBytes: totalSize, State: "ready"}, nil
}

func (u *sftpVolume) readTransferChunk(transferID, sourcePath string, offset, length int64) (data []byte, chunk sftpTransferChunk, err error) {
	if offset < 0 || length <= 0 || length > transferChunkMaxSize {
		return nil, sftpTransferChunk{}, fmt.Errorf("invalid file transfer range")
	}
	u.lock.Lock()
	if u.closed.Load() {
		u.lock.Unlock()
		return nil, sftpTransferChunk{}, os.ErrClosed
	}
	file, cached, recording, err := u.readHandleLocked(transferID, sourcePath)
	if err != nil {
		u.lock.Unlock()
		return nil, sftpTransferChunk{}, err
	}
	if cached {
		u.retainReadLocked()
	}
	if recording != nil {
		recording.inUse.Add(1)
	}
	u.lock.Unlock()

	var size int64
	defer func() {
		// Record before releasing the file; uncached handles cannot retain state.
		recording.record(offset, data, size, chunk.EOF || !cached, err)
		u.finishRead(cached, err != nil || chunk.EOF)
		if !cached {
			_ = file.Close()
		}
	}()

	info, err := file.Stat()
	if err != nil {
		return nil, sftpTransferChunk{}, err
	}
	size = info.Size()
	if offset >= info.Size() {
		return nil, sftpTransferChunk{Offset: offset, SHA256: sha256Hex(nil), EOF: true}, nil
	}
	remaining := info.Size() - offset
	if length > remaining {
		length = remaining
	}
	data = make([]byte, length)
	n, readErr := file.ReadAt(data, offset)
	if readErr != nil && readErr != io.EOF {
		return nil, sftpTransferChunk{}, readErr
	}
	data = data[:n]
	eof := offset+int64(n) == info.Size()
	return data, sftpTransferChunk{
		Offset: offset,
		SHA256: sha256Hex(data),
		EOF:    eof,
	}, nil
}

func (u *sftpVolume) readHandleLocked(transferID, path string) (file transferIO, cached bool, recording *transferReadRecord, err error) {
	if transferID != "" && u.transferRead != nil && u.transferRead.id == transferID && u.transferRead.path == path {
		return u.transferRead.file, true, u.transferRead.readRecord, nil
	}
	for u.transferRead != nil && u.transferRead.inUse > 0 {
		u.writeIdle.Wait()
	}
	u.closeTransferReadLocked()
	file, err = u.openTransferRead(path)
	if err != nil {
		return nil, false, nil, err
	}
	if sf, ok := file.(*srvconn.SftpFile); ok && sf.FTPLog != nil && u.recorder != nil && u.recorder.MaxFileSize > 0 {
		recording = &transferReadRecord{volume: u, file: sf, size: -1}
	}
	if transferID == "" {
		return file, false, recording, nil
	}
	u.transferRead = &cachedTransferFile{id: transferID, path: path, file: file, readRecord: recording}
	return file, true, recording, nil
}

type transferReadRange struct{ start, end int64 }

// Only recording for the same file is serialized; remote reads and other
// operations on the volume do not wait for this lock.
type transferReadRecord struct {
	lock   sync.Mutex
	inUse  atomic.Int64
	volume *sftpVolume
	file   *srvconn.SftpFile
	size   int64
	ranges []transferReadRange
	eof    bool
	done   bool
}

func (r *transferReadRecord) record(offset int64, data []byte, size int64, eof bool, readErr error) {
	if r == nil {
		return
	}
	r.lock.Lock()
	defer r.lock.Unlock()
	defer r.releaseLocked()
	if r.done {
		return
	}
	if readErr != nil || size < 0 || size >= r.volume.recorder.MaxFileSize || (r.size >= 0 && r.size != size) {
		r.discardLocked()
		return
	}
	r.size = size
	r.eof = r.eof || eof
	if len(data) == 0 {
		return
	}
	start, end := offset, offset+int64(len(data))
	i := 0
	for i < len(r.ranges) && r.ranges[i].end < start {
		i++
	}
	j := i
	for j < len(r.ranges) && r.ranges[j].start <= end {
		start, end = min(start, r.ranges[j].start), max(end, r.ranges[j].end)
		j++
	}
	// Bound memory for unusually fragmented requests without failing downloads.
	if i == j && len(r.ranges) >= 1024 {
		logger.Errorf("Download audit %s has too many disjoint ranges", r.file.FTPLog.ID)
		r.discardLocked()
		return
	}
	if r.write(bytes.NewReader(data), offset, int64(len(data))) {
		r.ranges = slices.Replace(r.ranges, i, j, transferReadRange{start, end})
	}
}

func (r *transferReadRecord) write(reader io.ReaderAt, offset, size int64) bool {
	if err := r.volume.recorder.ChunkedRecord(r.file.FTPLog, reader, offset, size); err != nil {
		logger.Errorf("Record download file err: %s", err)
		r.discardLocked()
		return false
	}
	return true
}

func (r *transferReadRecord) releaseLocked() {
	if r.inUse.Add(-1) != 0 || r.done || !r.eof {
		return
	}
	// Wait for all requested chunks before backfilling only the gaps left by
	// a resumed download. Ordinary downloads never reread the remote file.
	cursor := int64(0)
	for _, span := range r.ranges {
		if !r.fillGap(cursor, span.start) {
			return
		}
		cursor = span.end
	}
	if !r.fillGap(cursor, r.size) {
		return
	}
	if r.size == 0 && !r.write(bytes.NewReader(nil), 0, 0) {
		return
	}
	r.done = true
	r.ranges = nil
	r.volume.finishFileRecord(r.file)
}

func (r *transferReadRecord) fillGap(start, end int64) bool {
	for start < end {
		size := min(int64(transferChunkMaxSize), end-start)
		reader := io.NewSectionReader(r, start, size)
		if !r.write(reader, start, size) {
			return false
		}
		start += size
	}
	return true
}

// Gap reads run under the recording lock and must not accept short reads.
func (r *transferReadRecord) ReadAt(p []byte, offset int64) (int, error) {
	if err := readFullAt(r.file, p, offset); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (r *transferReadRecord) discard() {
	if r == nil {
		return
	}
	r.lock.Lock()
	defer r.lock.Unlock()
	r.discardLocked()
}

func (r *transferReadRecord) discardLocked() {
	if !r.done {
		r.done = true
		r.ranges = nil
		r.volume.discardFileRecord(r.file)
	}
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

	u.lock.Lock()
	if u.closed.Load() {
		u.lock.Unlock()
		return nil, os.ErrClosed
	}
	if err := u.conn.CheckUploadSize(targetPath, totalSize); err != nil {
		u.lock.Unlock()
		return nil, err
	}
	file, committedBytes, cached, err := u.writeHandleLocked(transferID, stagePath, offset)
	if err != nil {
		u.lock.Unlock()
		return nil, err
	}
	if committedBytes > totalSize {
		u.lock.Unlock()
		return nil, fmt.Errorf("file transfer chunk offset is out of order")
	}
	duplicate := offset < committedBytes
	writer := u.transferWrite
	if u.azureWrite.Load() && (duplicate ||
		writer.inFlight[offset] == length || writer.done[offset].length == length) {
		// A retry must not hold a writer reference while waiting for itself.
		u.lock.Unlock()
		return func() (sftpTransferResult, error) {
			return u.verifyAzureChunk(writer, totalSize, offset, data)
		}, nil
	}
	if !duplicate {
		next := committedBytes
		if cached && u.transferWrite != nil {
			next = u.transferWrite.nextAccept()
			if len(u.transferWrite.inFlight) >= 2 {
				u.lock.Unlock()
				return nil, fmt.Errorf("file transfer write pipeline full")
			}
		}
		if offset != next {
			u.lock.Unlock()
			return nil, fmt.Errorf("file transfer chunk offset is out of order")
		}
		if cached && u.transferWrite != nil {
			u.transferWrite.inFlight[offset] = length
		}
	}
	if cached {
		u.retainWriteLocked()
	}
	u.lock.Unlock()

	return func() (result sftpTransferResult, err error) {
		closeUncached := !cached
		defer func() {
			if closeUncached {
				if closeErr := file.Close(); err == nil && closeErr != nil {
					result, err = sftpTransferResult{}, closeErr
				}
			}
		}()

		if duplicate {
			defer u.finishWrite(writer)
			existing := make([]byte, len(data))
			n, readErr := file.ReadAt(existing, offset)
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
		committedBytes, err = u.completeWrite(writer, offset, length, chunkSum, writeErr)
		if err != nil {
			return sftpTransferResult{}, err
		}
		return sftpTransferResult{TransferID: transferID, CommittedBytes: committedBytes, TotalBytes: totalSize, State: "ready"}, nil
	}, nil
}

func (u *sftpVolume) verifyAzureChunk(writer *cachedTransferFile, totalSize, offset int64, data []byte) (sftpTransferResult, error) {
	u.lock.Lock()
	defer u.lock.Unlock()
	if _, err := u.flushTransferWriteLocked(writer.path); err != nil {
		return sftpTransferResult{}, err
	}
	if u.closed.Load() || writer.closing || offset+int64(len(data)) > writer.committed {
		return sftpTransferResult{}, fmt.Errorf("file transfer write aborted")
	}
	reader, err := u.conn.OpenUploadReader(writer.path)
	if err != nil {
		return sftpTransferResult{}, err
	}
	defer reader.Close()
	existing := make([]byte, len(data))
	if err := readFullAt(reader, existing, offset); err != nil {
		return sftpTransferResult{}, err
	}
	if !bytes.Equal(existing, data) {
		return sftpTransferResult{}, fmt.Errorf("file transfer duplicate chunk does not match")
	}
	return sftpTransferResult{TransferID: writer.id, CommittedBytes: writer.committed, TotalBytes: totalSize, State: "ready", Duplicate: true}, nil
}

func (u *sftpVolume) completeWrite(writer *cachedTransferFile, offset, length int64, chunkSum [32]byte, writeErr error) (int64, error) {
	if writer == nil {
		if writeErr != nil {
			return 0, writeErr
		}
		return offset + length, nil
	}
	u.lock.Lock()
	defer u.lock.Unlock()
	// A late completion from another asset must not release the new writer.
	if u.transferWrite != writer {
		return 0, fmt.Errorf("file transfer write aborted")
	}
	delete(writer.inFlight, offset)
	if writeErr != nil {
		u.releaseWriteLocked(true, nil)
		u.writeIdle.Broadcast()
		return 0, writeErr
	}
	writer.done[offset] = doneTransferChunk{length: length, sum: chunkSum}
	writer.drainCommitted()
	end := offset + length
	for writer.committed < end && !u.closed.Load() && !writer.closing {
		u.writeIdle.Wait()
		if u.transferWrite != writer {
			return 0, fmt.Errorf("file transfer write aborted")
		}
	}
	if writer.committed < end {
		u.releaseWriteLocked(true, nil)
		u.writeIdle.Broadcast()
		return 0, fmt.Errorf("file transfer write aborted")
	}
	u.releaseWriteLocked(false, nil)
	u.writeIdle.Broadcast()
	return end, nil
}

func (u *sftpVolume) writeHandleLocked(transferID, path string, offset int64) (file transferIO, committed int64, cached bool, err error) {
	if transferID != "" && u.transferWrite != nil && u.transferWrite.id == transferID && u.transferWrite.path == path {
		return u.transferWrite.file, u.transferWrite.committed, true, nil
	}
	if _, err = u.flushTransferWriteLocked(""); err != nil {
		return nil, 0, false, err
	}
	file, err = u.openTransferWrite(path, false)
	created := false
	// Some SFTP servers do not retain a just-created zero-byte file between
	// separate requests. The first chunk can safely recreate it; subsequent
	// chunks must keep failing so a resumable transfer never skips data.
	if err != nil && offset == 0 && isSftpNotExist(err) {
		file, err = u.openTransferWrite(path, true)
		created = err == nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	if !created {
		info, statErr := file.Stat()
		if statErr != nil {
			_ = file.Close()
			return nil, 0, false, statErr
		}
		committed = info.Size()
	}
	if transferID == "" {
		return file, committed, false, nil
	}
	u.cacheWriteLocked(transferID, path, file, committed)
	return file, committed, true, nil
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
	if current := u.transferWrite; u.azureWrite.Load() && current.path == stagePath {
		if current.committed > totalSize {
			return sftpTransferResult{}, fmt.Errorf("file transfer stage exceeds expected size")
		}
		return sftpTransferResult{TransferID: transferID, CommittedBytes: current.committed, TotalBytes: totalSize, State: "ready"}, nil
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
	u.lock.Lock()
	defer u.lock.Unlock()
	if u.closed.Load() {
		return sftpTransferResult{}, os.ErrClosed
	}
	if totalSize < 0 || (conflictPolicy != "ask" && conflictPolicy != "overwrite" && conflictPolicy != "skip" && conflictPolicy != "keep_both") {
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
	writer, err := u.flushTransferWriteLocked(stagePath)
	if err != nil {
		return sftpTransferResult{}, err
	}
	if writer != nil && writer.digested == totalSize {
		if !strings.EqualFold(writer.chain.hex(), expectedSHA256) {
			return sftpTransferResult{}, fmt.Errorf("file transfer checksum mismatch")
		}
	} else {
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
		sum, hashErr := chainReaderAt(file, totalSize, chunkSize)
		if hashErr != nil {
			return sftpTransferResult{}, hashErr
		}
		if info, err = file.Stat(); err != nil {
			return sftpTransferResult{}, err
		} else if info.Size() != totalSize {
			return sftpTransferResult{}, fmt.Errorf("file transfer size changed during commit")
		}
		if !strings.EqualFold(sum, expectedSHA256) {
			return sftpTransferResult{}, fmt.Errorf("file transfer checksum mismatch")
		}
		closed = true
		if err := file.Close(); err != nil {
			return sftpTransferResult{}, err
		}
	}
	var ftpLog *model.FTPLog
	if conflictPolicy == "keep_both" {
		targetPath, err = commitKeepBothTarget(targetPath, u.transferTargetExists, func(candidate string) error {
			var commitErr error
			ftpLog, commitErr = u.conn.CommitUploadTemp(stagePath, candidate, false)
			return commitErr
		})
		if err != nil {
			return sftpTransferResult{}, err
		}
	} else {
		ftpLog, err = u.conn.CommitUploadTemp(stagePath, targetPath, conflictPolicy == "overwrite")
	}
	if err != nil {
		return sftpTransferResult{}, err
	}
	u.recordUploadedFile(targetPath, totalSize, chunkSize, expectedSHA256, ftpLog)
	return sftpTransferResult{TransferID: transferID, CommittedBytes: totalSize, TotalBytes: totalSize, State: "completed"}, nil
}

func (u *sftpVolume) recordUploadedFile(path string, size, chunkSize int64, expectedSHA256 string, ftpLog *model.FTPLog) {
	if u.recorder == nil || ftpLog == nil || size >= u.recorder.MaxFileSize {
		return
	}
	file, err := u.conn.OpenUploadReader(path)
	if err != nil {
		logger.Errorf("Open completed upload for recording: %s", err)
		return
	}
	if err := u.recordUploadContents(ftpLog, file, size, chunkSize, expectedSHA256); err != nil {
		logger.Errorf("Record completed upload: %s", err)
	}
	if err := file.Close(); err != nil {
		logger.Errorf("Close completed upload recording: %s", err)
	}
}

// Hash exactly the bytes saved to the recording. A target replaced or modified
// after commit must never associate different contents with this upload's log.
func (u *sftpVolume) recordUploadContents(ftpLog *model.FTPLog, reader io.ReaderAt, size, chunkSize int64, expectedSHA256 string) (err error) {
	if u.recorder == nil || ftpLog == nil || size >= u.recorder.MaxFileSize {
		return nil
	}
	defer func() {
		if err != nil {
			u.recorder.DiscardFTPFile(ftpLog.ID)
		}
	}()
	if size < 0 {
		return fmt.Errorf("invalid upload recording size")
	}
	if chunkSize <= 0 || chunkSize > transferChunkMaxSize {
		return fmt.Errorf("invalid upload recording chunk size")
	}
	// Read one transfer chunk at a time so the transport can overlap packets and
	// the chain matches what the client verified, but keep the recorded chunk
	// sequence at its original size.
	buffer := make([]byte, min(chunkSize, max(size, 1)))
	var chain checksumChain
	for offset := int64(0); ; {
		block := buffer[:min(chunkSize, size-offset)]
		if len(block) > 0 {
			if readErr := readFullAt(reader, block, offset); readErr != nil {
				return fmt.Errorf("read upload recording: %w", readErr)
			}
			chain.push(sha256.Sum256(block))
		}
		for cursor := int64(0); ; {
			length := min(int64(transferRecordChunkSize), int64(len(block))-cursor)
			chunk := block[cursor : cursor+length]
			if err := u.recorder.ChunkedRecord(ftpLog, bytes.NewReader(chunk), offset+cursor, length); err != nil {
				return err
			}
			cursor += length
			if cursor >= int64(len(block)) {
				break
			}
		}
		offset += int64(len(block))
		if offset == size {
			break
		}
	}
	if extra, readErr := readsPastSize(reader, size); readErr != nil {
		return fmt.Errorf("read upload recording end: %w", readErr)
	} else if extra {
		return fmt.Errorf("upload recording exceeds expected size")
	}
	if !strings.EqualFold(chain.hex(), expectedSHA256) {
		return fmt.Errorf("upload recording checksum mismatch")
	}
	u.recorder.FinishFTPFile(ftpLog.ID)
	return nil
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
	for u.transferWrite != nil && u.transferWrite.id == transferID && u.transferWrite.inUse > 0 {
		u.writeIdle.Wait()
	}
	if u.transferWrite != nil && u.transferWrite.id == transferID {
		if err := u.closeTransferWriteLocked(); err != nil {
			return sftpTransferResult{}, err
		}
	}
	u.writeIdle.Broadcast()
	if discard {
		if err = u.conn.DiscardUploadTemp(stagePath); err != nil && !isSftpNotExist(err) {
			return sftpTransferResult{}, err
		}
	}
	return sftpTransferResult{TransferID: transferID, State: "ready"}, nil
}
