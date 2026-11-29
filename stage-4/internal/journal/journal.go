// Package journal is the durable log of the service: one file that starts with a
// snapshot frame and continues with one frame per state change.
//
// Appends are group committed: Append only queues a frame, a single writer
// goroutine writes every queued frame with one fdatasync, and Wait blocks until a
// given frame is on stable storage. Replace atomically substitutes the whole file
// with a new snapshot.
//
// The file is extended ahead of use in zero-filled chunks. Appends then overwrite
// blocks the filesystem has already allocated, so that syncing them needs no
// metadata commit, which on a busy filesystem can stall for seconds. A zero
// frame length marks the end of the log.
//
// A failed write or sync is fatal. The process must not keep answering requests
// when it can no longer know what is on disk; after a restart the file is replayed
// up to its last complete frame.
package journal

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const (
	headerSize = 8
	maxFrame   = 1 << 30
	fileName   = "journal.dat"
	tempName   = "journal.tmp"
	slowSync   = 100 * time.Millisecond // writes slower than this are logged
	chunk      = 32 << 20               // the file is extended to multiples of this
)

var table = crc32.MakeTable(crc32.Castagnoli)

// Journal is an open journal file. All methods are safe for concurrent use.
type Journal struct {
	dir string

	ioMu      sync.Mutex // held while the file is written, synced or replaced
	file      *os.File
	end       int64 // where the next frame goes
	allocated int64 // size of the file

	mu       sync.Mutex
	queued   *sync.Cond // signalled when frames are queued or the journal closes
	synced   *sync.Cond // broadcast when durable advances
	buf      []byte
	spare    []byte
	appended uint64 // sequence number of the last queued frame
	durable  uint64 // sequence number of the last frame on stable storage
	closed   bool
	done     chan struct{}
}

// Open reads the journal in dir and passes every complete frame, in order, to
// replay. A torn frame at the end (a crash in the middle of a write) is cut off.
// When dir holds no journal, Open returns a journal that must be initialised with
// Replace before the first Append.
func Open(dir string, replay func(payload []byte) error) (*Journal, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}
	if err := os.Remove(filepath.Join(dir, tempName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("remove stale temporary file: %w", err)
	}
	j := &Journal{dir: dir, done: make(chan struct{})}
	j.queued = sync.NewCond(&j.mu)
	j.synced = sync.NewCond(&j.mu)

	f, err := os.OpenFile(filepath.Join(dir, fileName), os.O_RDWR, 0o600)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("open journal: %w", err)
	default:
		end, err := load(f, replay)
		if err == nil {
			// Cut off whatever follows the last complete frame, so that nothing
			// left over from an interrupted write can ever be read as a frame.
			err = f.Truncate(end)
		}
		var allocated int64
		if err == nil {
			allocated, err = extend(f, end, end)
		}
		if err == nil {
			err = f.Sync()
		}
		if err != nil {
			f.Close()
			return nil, err
		}
		j.file, j.end, j.allocated = f, end, allocated
	}
	go j.writeLoop()
	return j, nil
}

// Empty reports whether the journal still needs its first snapshot.
func (j *Journal) Empty() bool {
	j.ioMu.Lock()
	defer j.ioMu.Unlock()
	return j.file == nil
}

// load replays the complete frames of a journal and returns where they end.
func load(f *os.File, replay func([]byte) error) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat journal: %w", err)
	}
	size := info.Size()
	r := bufio.NewReaderSize(f, 1<<20)
	var offset int64
	var header [headerSize]byte
	for {
		if _, err := io.ReadFull(r, header[:]); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				break
			}
			return 0, fmt.Errorf("read journal: %w", err)
		}
		n := int64(binary.LittleEndian.Uint32(header[0:4]))
		if n == 0 || n > maxFrame || n > size-offset-headerSize {
			break
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, fmt.Errorf("read journal: %w", err)
		}
		if crc32.Checksum(payload, table) != binary.LittleEndian.Uint32(header[4:8]) {
			break
		}
		if err := replay(payload); err != nil {
			return 0, fmt.Errorf("replay journal at offset %d: %w", offset, err)
		}
		offset += headerSize + n
	}
	if offset == 0 {
		// The first frame is written before the file gets its name, so a file
		// without one is damaged rather than torn.
		return 0, errors.New("journal holds no complete snapshot")
	}
	return offset, nil
}

// extend grows a file of the given size with zeros until it can hold need bytes
// and some more, and returns the new size.
func extend(f *os.File, size, need int64) (int64, error) {
	target := (need/chunk + 1) * chunk
	zeros := make([]byte, 1<<20)
	for size < target {
		n := min(int64(len(zeros)), target-size)
		if _, err := f.WriteAt(zeros[:n], size); err != nil {
			return 0, fmt.Errorf("extend journal: %w", err)
		}
		size += n
	}
	return size, nil
}

func appendFrame(dst, payload []byte) []byte {
	var header [headerSize]byte
	binary.LittleEndian.PutUint32(header[0:4], uint32(len(payload)))
	binary.LittleEndian.PutUint32(header[4:8], crc32.Checksum(payload, table))
	dst = append(dst, header[:]...)
	return append(dst, payload...)
}

// Append queues a frame and returns its sequence number. The caller orders its
// appends: frames reach the file in the order Append was called.
func (j *Journal) Append(payload []byte) uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.buf = appendFrame(j.buf, payload)
	j.appended++
	j.queued.Signal()
	return j.appended
}

// Last returns the sequence number of the most recently queued frame.
func (j *Journal) Last() uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.appended
}

// Wait blocks until the frame with the given sequence number is durable.
func (j *Journal) Wait(seq uint64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for j.durable < seq {
		j.synced.Wait()
	}
}

func (j *Journal) writeLoop() {
	defer close(j.done)
	for {
		j.mu.Lock()
		for len(j.buf) == 0 && !j.closed {
			j.queued.Wait()
		}
		closing := len(j.buf) == 0 && j.closed
		j.mu.Unlock()
		if closing {
			return
		}
		j.ioMu.Lock()
		j.flushLocked()
		j.ioMu.Unlock()
	}
}

// flushLocked writes and syncs everything queued. ioMu must be held.
func (j *Journal) flushLocked() {
	j.mu.Lock()
	data, target := j.buf, j.appended
	if len(data) == 0 {
		j.mu.Unlock()
		return
	}
	j.buf = j.spare[:0]
	j.mu.Unlock()

	start := time.Now()
	if next := j.end + int64(len(data)); next > j.allocated {
		allocated, err := extend(j.file, j.allocated, next)
		if err != nil {
			log.Fatalf("journal: %v", err)
		}
		j.allocated = allocated
	}
	if _, err := j.file.WriteAt(data, j.end); err != nil {
		log.Fatalf("journal: write failed: %v", err)
	}
	if err := syscall.Fdatasync(int(j.file.Fd())); err != nil {
		log.Fatalf("journal: sync failed: %v", err)
	}
	j.end += int64(len(data))
	if took := time.Since(start); took > slowSync {
		log.Printf("journal: slow disk: writing %d bytes took %s", len(data), took.Round(time.Millisecond))
	}

	j.mu.Lock()
	if cap(data) <= 1<<22 {
		j.spare = data[:0]
	} else {
		j.spare = nil
	}
	j.durable = target
	j.synced.Broadcast()
	j.mu.Unlock()
}

// Replace durably substitutes the journal with one that holds only the snapshot.
// It returns once the new file is on stable storage. The caller must not Append
// concurrently. On error the previous journal stays in effect.
func (j *Journal) Replace(snapshot []byte) error {
	j.ioMu.Lock()
	defer j.ioMu.Unlock()
	if j.file != nil {
		j.flushLocked()
	}

	temp := filepath.Join(j.dir, tempName)
	f, err := os.OpenFile(temp, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create journal: %w", err)
	}
	first := appendFrame(nil, snapshot)
	var allocated int64
	if _, err = f.Write(first); err == nil {
		allocated, err = extend(f, int64(len(first)), int64(len(first)))
	}
	if err == nil {
		err = f.Sync()
	}
	if err == nil {
		err = os.Rename(temp, filepath.Join(j.dir, fileName))
	}
	if err != nil {
		f.Close()
		os.Remove(temp)
		return fmt.Errorf("write snapshot: %w", err)
	}
	// From here on the new file is visible under the journal's name, so a failure
	// to make the rename durable leaves the outcome unknown.
	if err := syncDir(j.dir); err != nil {
		log.Fatalf("journal: directory sync failed: %v", err)
	}
	if j.file != nil {
		j.file.Close()
	}
	j.file, j.end, j.allocated = f, int64(len(first)), allocated
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Close flushes queued frames and closes the file.
func (j *Journal) Close() error {
	j.mu.Lock()
	j.closed = true
	j.queued.Broadcast()
	j.mu.Unlock()
	<-j.done
	j.ioMu.Lock()
	defer j.ioMu.Unlock()
	if j.file == nil {
		return nil
	}
	return j.file.Close()
}
