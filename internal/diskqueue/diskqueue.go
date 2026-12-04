// Package diskqueue implements a single-process, disk-backed FIFO.
package diskqueue

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type LogLevel int

const (
	DEBUG LogLevel = iota + 1
	INFO
	WARN
	ERROR
	FATAL
)

func (l LogLevel) String() string {
	if l < DEBUG || l > FATAL {
		panic("invalid LogLevel")
	}
	return [...]string{"DEBUG", "INFO", "WARNING", "ERROR", "FATAL"}[l-DEBUG]
}

type AppLogFunc func(LogLevel, string, ...any)

type Interface interface {
	Put([]byte) error
	ReadChan() <-chan []byte
	Depth() int64
	Close() error
	Empty() error
	Delete() error
}

type position struct {
	segment, offset int64
}

type checkpoint struct {
	read, write position
	depth       int64
}

type operation uint8

const (
	put operation = iota
	empty
	closeQueue
	deleteQueue
)

type request struct {
	op   operation
	data []byte
	resp chan error
}

type queue struct {
	name, dir        string
	limit            int64
	minSize, maxSize int32
	syncEvery        int64
	syncTimeout      time.Duration
	log              AppLogFunc

	out      chan []byte
	depth    chan int64
	requests chan request
	done     chan struct{}
	openErr  error

	// Only the owner goroutine accesses these fields while the queue is open.
	state       checkpoint
	initialized bool
	changes     int64
	fatal       error
	reader      *os.File
	writer      *os.File
	pending     []byte
	pendingEnd  int64
}

var errClosed = errors.New("exiting")

// New opens a FIFO. If opening fails, the returned queue reports that error
// from its mutating methods. Open can be used to check the error immediately.
func New(name, dataPath string, maxBytesPerFile int64, minMsgSize, maxMsgSize int32,
	syncEvery int64, syncTimeout time.Duration, logf AppLogFunc) Interface {
	q, err := Open(name, dataPath, maxBytesPerFile, minMsgSize, maxMsgSize, syncEvery, syncTimeout, logf)
	if err != nil {
		done := make(chan struct{})
		close(done)
		return &queue{out: make(chan []byte), done: done, openErr: err}
	}
	return q
}

// Open verifies saved frame boundaries and counts readable frames from the
// read cursor. Open requires exclusive use of the queue name within dataPath.
func Open(name, dataPath string, maxBytesPerFile int64, minMsgSize, maxMsgSize int32,
	syncEvery int64, syncTimeout time.Duration, logf AppLogFunc) (Interface, error) {
	if logf == nil {
		logf = func(LogLevel, string, ...any) {}
	}
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name ||
		minMsgSize < 0 || minMsgSize > maxMsgSize {
		return nil, errors.New("invalid disk queue configuration")
	}
	q := &queue{
		name: name, dir: filepath.Clean(dataPath), limit: maxBytesPerFile, minSize: minMsgSize, maxSize: maxMsgSize,
		syncEvery: syncEvery, syncTimeout: syncTimeout, log: logf,
		out: make(chan []byte), depth: make(chan int64), requests: make(chan request), done: make(chan struct{}),
	}
	if err := q.restore(); err != nil {
		q.log(ERROR, "DISKQUEUE(%s) failed to retrieveMetaData - %s", name, err)
		return nil, fmt.Errorf("open disk queue %q: %w", name, err)
	}
	go q.run()
	return q, nil
}

func (q *queue) Put(data []byte) error   { return q.call(put, data) }
func (q *queue) Empty() error            { return q.call(empty, nil) }
func (q *queue) Close() error            { return q.call(closeQueue, nil) }
func (q *queue) Delete() error           { return q.call(deleteQueue, nil) }
func (q *queue) ReadChan() <-chan []byte { return q.out }

func (q *queue) Depth() int64 {
	select {
	case n := <-q.depth:
		return n
	case <-q.done:
		return q.state.depth
	}
}

func (q *queue) call(op operation, data []byte) error {
	if q.openErr != nil {
		return q.openErr
	}
	resp := make(chan error, 1)
	select {
	case q.requests <- request{op, data, resp}:
		return <-resp
	case <-q.done:
		return errClosed
	}
}

func (q *queue) segment(n int64) string {
	return filepath.Join(q.dir, fmt.Sprintf("%s.diskqueue.%06d.dat", q.name, n))
}

func (q *queue) metadata() string {
	return filepath.Join(q.dir, q.name+".diskqueue.meta.dat")
}

// segments lists only canonical data names belonging to this queue.
func (q *queue) segments() (map[int64]os.DirEntry, error) {
	entries, err := os.ReadDir(q.dir)
	if err != nil {
		return nil, err
	}
	files := make(map[int64]os.DirEntry)
	prefix := q.name + ".diskqueue."
	for _, entry := range entries {
		suffix, ok := strings.CutPrefix(entry.Name(), prefix)
		if !ok {
			continue
		}
		number, ok := strings.CutSuffix(suffix, ".dat")
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(number, 10, 64)
		if err == nil && n >= 0 && entry.Name() == filepath.Base(q.segment(n)) {
			files[n] = entry
		}
	}
	return files, nil
}

func parseCheckpoint(data []byte) (checkpoint, error) {
	var c checkpoint
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 3 {
		return c, errors.New("expected three checkpoint lines")
	}
	r := strings.Split(lines[1], ",")
	w := strings.Split(lines[2], ",")
	if len(r) != 2 || len(w) != 2 {
		return c, errors.New("invalid checkpoint cursor")
	}
	fields := []string{lines[0], r[0], r[1], w[0], w[1]}
	values := []*int64{&c.depth, &c.read.segment, &c.read.offset, &c.write.segment, &c.write.offset}
	for i, field := range fields {
		n, err := strconv.ParseInt(field, 10, 64)
		if err != nil || (i != 0 && n < 0) {
			return c, fmt.Errorf("invalid checkpoint integer %q", field)
		}
		*values[i] = n
	}
	if c.read.segment > c.write.segment ||
		(c.read.segment == c.write.segment && c.read.offset > c.write.offset) {
		return c, errors.New("checkpoint read cursor is ahead of write cursor")
	}
	return c, nil
}

func (q *queue) restore() error {
	files, err := q.segments()
	if err != nil {
		return err
	}
	info, err := os.Lstat(q.metadata())
	if errors.Is(err, os.ErrNotExist) {
		if len(files) != 0 {
			return errors.New("data segments exist without a checkpoint")
		}
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > 256 {
		return errors.New("invalid checkpoint file")
	}
	data, err := os.ReadFile(q.metadata())
	if err != nil {
		return err
	}
	c, err := parseCheckpoint(data)
	if err != nil {
		return err
	}
	if err := q.verifyCursor(files[c.read.segment], c.read, 0); err != nil {
		return fmt.Errorf("invalid checkpoint read cursor: %w", err)
	}
	writeStart := int64(0)
	if c.read.segment == c.write.segment {
		writeStart = c.read.offset
	}
	// Recovery can advance the tail, so verify the recorded write cursor first.
	if err := q.verifyCursor(files[c.write.segment], c.write, writeStart); err != nil {
		return fmt.Errorf("invalid checkpoint write cursor: %w", err)
	}
	for n := range files {
		if n > c.write.segment {
			c.write = position{segment: n}
		}
	}
	if c.write.segment-c.read.segment > int64(len(files)) {
		return errors.New("missing queue segments")
	}
	for n := c.read.segment; ; n++ {
		entry := files[n]
		start := int64(0)
		if n == c.read.segment {
			start = c.read.offset
		}
		if entry == nil {
			if n != c.write.segment || c.write.offset != 0 || start != 0 {
				return fmt.Errorf("missing queue segment %s", q.segment(n))
			}
			break
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || start > info.Size() {
			return fmt.Errorf("invalid segment or read offset at %s", q.segment(n))
		}
		if n == c.write.segment {
			if info.Size() > c.write.offset {
				if n == math.MaxInt64 {
					return errors.New("segment number exhausted")
				}
				q.log(WARN, "DISKQUEUE(%s) %s metadata writePos %d < file size of %d, skipping to new file",
					q.name, q.segment(n), c.write.offset, info.Size())
				c.write = position{segment: n + 1}
			}
			break
		}
	}
	c.depth, err = q.countFrames(c, true)
	if err != nil {
		return err
	}
	q.state, q.initialized = c, true
	return nil
}

// verifyCursor walks frame headers from an already proven boundary in p's segment.
func (q *queue) verifyCursor(entry os.DirEntry, p position, start int64) error {
	if p.offset == start {
		return nil
	}
	if entry == nil {
		return errors.New("cursor segment is missing")
	}
	info, err := entry.Info()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("cursor segment is not a regular file")
	}
	if p.offset > info.Size() {
		return fmt.Errorf("offset %d is beyond EOF at %d; cannot verify cursor in a possibly truncated segment", p.offset, info.Size())
	}
	f, err := os.Open(q.segment(p.segment))
	if err != nil {
		return err
	}
	defer f.Close()
	for start < p.offset {
		end, err := q.frameEnd(f, start, p.offset)
		if err != nil {
			return fmt.Errorf("cannot reach frame boundary at offset %d from frame at offset %d: %w", p.offset, start, err)
		}
		start = end
	}
	return nil
}

var errFrame = errors.New("invalid or truncated frame")

// frameEnd validates a frame against the known extent before allocating a payload.
func (q *queue) frameEnd(f *os.File, offset, extent int64) (int64, error) {
	if extent-offset < 4 {
		return 0, errFrame
	}
	var header [4]byte
	if _, err := f.ReadAt(header[:], offset); err != nil {
		if errors.Is(err, io.EOF) {
			return 0, errFrame
		}
		return 0, err
	}
	size := int32(binary.BigEndian.Uint32(header[:]))
	if size < 0 || size < q.minSize || size > q.maxSize || int64(size) > extent-offset-4 {
		return 0, errFrame
	}
	return offset + 4 + int64(size), nil
}

func (q *queue) countFrames(c checkpoint, restoring bool) (int64, error) {
	var count int64
	for n := c.read.segment; ; n++ {
		offset := int64(0)
		if n == c.read.segment {
			offset = c.read.offset
		}
		found, err := q.countSegment(n, offset, c.write, restoring)
		if err != nil {
			return 0, err
		}
		count += found
		if n == c.write.segment {
			return count, nil
		}
	}
}

func (q *queue) countSegment(n, offset int64, tail position, restoring bool) (int64, error) {
	f, err := os.Open(q.segment(n))
	if errors.Is(err, os.ErrNotExist) && n == tail.segment && tail.offset == 0 && offset == 0 {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	extent := info.Size()
	if !info.Mode().IsRegular() || offset > extent {
		return 0, fmt.Errorf("invalid read cursor in %s", f.Name())
	}
	if restoring {
		// A legacy process may have left recovered files in the page cache.
		if err := f.Sync(); err != nil {
			return 0, err
		}
	}
	if n == tail.segment {
		extent = min(extent, tail.offset)
	}
	var count int64
	for offset < extent {
		end, err := q.frameEnd(f, offset, extent)
		if errors.Is(err, errFrame) {
			break
		}
		if err != nil {
			return 0, err
		}
		count++
		offset = end
	}
	return count, nil
}

func (q *queue) syncDir() error {
	dir, err := os.Open(q.dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (q *queue) syncTail() error {
	if q.writer != nil {
		return q.writer.Sync()
	}
	if q.state.write.offset == 0 {
		return nil
	}
	f, err := os.Open(q.segment(q.state.write.segment))
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func (q *queue) save(c checkpoint) (err error) {
	defer func() {
		if err != nil {
			q.log(ERROR, "DISKQUEUE(%s) failed to sync - %s", q.name, err)
		}
	}()
	if err := q.syncTail(); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(q.dir, filepath.Base(q.metadata())+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = fmt.Fprintf(tmp, "%d\n%d,%d\n%d,%d\n",
		c.depth, c.read.segment, c.read.offset, c.write.segment, c.write.offset)
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	// Publish any new segment names before the checkpoint can reference them.
	if err := q.syncDir(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), q.metadata()); err != nil {
		return err
	}
	if err := q.syncDir(); err != nil {
		// The new checkpoint may survive. Stop rather than modifying data
		// referenced by either version of the checkpoint.
		q.fatal = fmt.Errorf("checkpoint durability uncertain: %w", err)
		return q.fatal
	}
	q.state, q.initialized, q.changes = c, true, 0
	return nil
}

func (q *queue) append(data []byte) error {
	size := int64(len(data))
	if size < int64(q.minSize) || size > int64(q.maxSize) {
		return fmt.Errorf("invalid message write size (%d) minMsgSize=%d maxMsgSize=%d", size, q.minSize, q.maxSize)
	}
	p := q.state.write
	frameSize := size + 4
	// Compare against remaining space before adding to the existing offset.
	rotate := p.offset > 0 && (p.offset > q.limit || frameSize > q.limit-p.offset)
	if rotate && p.segment == math.MaxInt64 {
		return errors.New("segment number exhausted")
	}
	if rotate || !q.initialized {
		if err := q.save(q.state); err != nil {
			return err
		}
	}
	if rotate {
		if err := closeFile(&q.writer); err != nil {
			return err
		}
		p = position{segment: p.segment + 1}
	}
	if q.writer == nil {
		flags := os.O_RDWR
		if p.offset == 0 {
			flags |= os.O_CREATE
		}
		f, err := os.OpenFile(q.segment(p.segment), flags, 0600)
		if err != nil {
			return err
		}
		info, err := f.Stat()
		if err == nil && (!info.Mode().IsRegular() || info.Size() != p.offset) {
			err = fmt.Errorf("unexpected write extent in %s", f.Name())
		}
		if err != nil {
			return errors.Join(err, f.Close())
		}
		q.writer = f
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(size))
	_, err := q.writer.WriteAt(header[:], p.offset)
	if err == nil {
		_, err = q.writer.WriteAt(data, p.offset+4)
	}
	if err != nil {
		if rollback := q.writer.Truncate(p.offset); rollback != nil {
			q.fatal = errors.Join(err, rollback)
		}
		_ = closeFile(&q.writer)
		return err
	}
	p.offset += frameSize
	q.state.write = p
	q.state.depth++
	q.changes++
	return nil
}

func closeFile(slot **os.File) error {
	if *slot == nil {
		return nil
	}
	f := *slot
	*slot = nil
	return f.Close()
}

func (q *queue) removeSegment(n int64) error {
	path := q.segment(n)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		q.log(ERROR, "DISKQUEUE(%s) failed to Remove(%s) - %s", q.name, path, err)
		return err
	}
	return nil
}

func (q *queue) clear() error {
	files, err := q.segments()
	if err != nil {
		return err
	}
	next := q.state.write.segment
	for n, entry := range files {
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("invalid queue segment %s", entry.Name())
		}
		next = max(next, n)
	}
	if next == math.MaxInt64 {
		return errors.New("segment number exhausted")
	}
	p := position{segment: next + 1}
	if err := q.save(checkpoint{read: p, write: p}); err != nil {
		return err
	}
	q.pending = nil
	err = errors.Join(closeFile(&q.reader), closeFile(&q.writer))
	for n := range files {
		err = errors.Join(err, q.removeSegment(n))
	}
	if err := errors.Join(err, q.syncDir()); err != nil {
		return err
	}
	if err := os.Remove(q.metadata()); err != nil && !errors.Is(err, os.ErrNotExist) {
		q.log(ERROR, "DISKQUEUE(%s) failed to remove metadata file - %s", q.name, err)
		return err
	}
	q.initialized = false
	return q.syncDir()
}

func (q *queue) quarantine() error {
	c := q.state
	n := c.read.segment
	if n == math.MaxInt64 {
		return errors.New("segment number exhausted")
	}
	path := q.segment(n)
	bad := path + ".bad"
	for suffix := 1; ; suffix++ {
		_, err := os.Lstat(bad)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return err
		}
		bad = path + ".bad." + strconv.Itoa(suffix)
	}
	c.read = position{segment: n + 1}
	active := n == c.write.segment
	if active {
		c.write = c.read
	}
	depth, err := q.countFrames(c, false)
	if err != nil {
		return err
	}
	c.depth = depth
	if err := q.save(c); err != nil {
		return err
	}
	_ = closeFile(&q.reader)
	if active {
		_ = closeFile(&q.writer)
	}
	q.log(WARN, "DISKQUEUE(%s) jump to next file and saving bad file as %s", q.name, bad)
	if err := os.Rename(path, bad); err != nil {
		q.log(ERROR, "DISKQUEUE(%s) failed to rename bad diskqueue file %s to %s", q.name, path, bad)
		return err
	}
	return q.syncDir()
}

// prepare walks across sealed boundaries and stops with at most one frame ready.
func (q *queue) prepare() error {
	for q.pending == nil && q.state.read != q.state.write {
		p := q.state.read
		atBoundary, err := q.prefetch(p)
		if atBoundary {
			c := q.state
			c.read = position{segment: p.segment + 1}
			if err := q.save(c); err != nil {
				return err
			}
			_ = closeFile(&q.reader)
			if err := q.removeSegment(p.segment); err == nil {
				if err := q.syncDir(); err != nil {
					q.log(ERROR, "DISKQUEUE(%s) failed to sync - %s", q.name, err)
					return err
				}
			}
			continue
		}
		if err == nil {
			continue
		}
		q.log(ERROR, "DISKQUEUE(%s) reading at %d of %s - %s", q.name, p.offset, q.segment(p.segment), err)
		if !errors.Is(err, errFrame) {
			_ = closeFile(&q.reader)
			return err
		}
		if err := q.quarantine(); err != nil {
			return err
		}
	}
	return nil
}

func (q *queue) prefetch(p position) (bool, error) {
	if q.reader == nil {
		f, err := os.Open(q.segment(p.segment))
		if err != nil {
			return false, err
		}
		q.reader = f
	}
	extent := q.state.write.offset
	if p.segment < q.state.write.segment {
		info, err := q.reader.Stat()
		if err != nil {
			return false, err
		}
		extent = info.Size()
		if p.offset == extent {
			return true, nil
		}
		if p.offset > extent {
			return false, errors.New("read cursor is past sealed segment end")
		}
	}
	end, err := q.frameEnd(q.reader, p.offset, extent)
	if err != nil {
		return false, err
	}
	payload := make([]byte, end-p.offset-4)
	if _, err := q.reader.ReadAt(payload, p.offset+4); err != nil {
		if errors.Is(err, io.EOF) {
			return false, errFrame
		}
		return false, err
	}
	q.pending, q.pendingEnd = payload, end
	return false, nil
}

func (q *queue) run() {
	var ticks <-chan time.Time
	if q.syncTimeout > 0 {
		ticker := time.NewTicker(q.syncTimeout)
		defer ticker.Stop()
		ticks = ticker.C
	}
	var retry <-chan time.Time
	var readErr error
	for {
		if retry == nil && q.fatal == nil {
			readErr = q.prepare()
			if readErr != nil {
				retry = time.After(100 * time.Millisecond)
			}
		}
		var deliver chan []byte
		if q.pending != nil && q.fatal == nil {
			deliver = q.out
		}
		select {
		case deliver <- q.pending:
			q.state.read.offset = q.pendingEnd
			if q.state.depth > 0 {
				q.state.depth--
			}
			q.pending = nil
			q.changes++
			q.syncCount()
		case q.depth <- q.state.depth:
		case <-retry:
			retry = nil
		case <-ticks:
			if q.changes != 0 && q.fatal == nil {
				_ = q.save(q.state)
			}
		case req := <-q.requests:
			err := q.fatal
			switch req.op {
			case closeQueue, deleteQueue:
				if req.op == closeQueue && err == nil {
					err = q.save(q.state)
				}
				err = errors.Join(err, closeFile(&q.reader), closeFile(&q.writer))
				close(q.done)
				req.resp <- err
				return
			case empty:
				if err == nil {
					err = q.clear()
					retry, readErr = nil, nil
				}
			case put:
				if err == nil {
					err = readErr
				}
				if err == nil {
					err = q.append(req.data)
					if err == nil {
						q.syncCount()
					}
				}
			}
			req.resp <- err
		}
	}
}

func (q *queue) syncCount() {
	if q.syncEvery > 0 && q.changes >= q.syncEvery {
		_ = q.save(q.state)
	}
}
