package trafficevents

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	fileSinkName     = "ndjson-file"
	exportFilePrefix = "traffic-"
	exportFileSuffix = ".ndjson"
	exportBatch      = 1000
	exportIdle       = time.Second
	exportMaxAge     = time.Hour
	logTypeTraffic   = "traffic"
)

// exportLine is one NDJSON record: the API event plus the fields a log
// platform needs to index and partition it.
type exportLine struct {
	Timestamp time.Time `json:"@timestamp"`
	LogType   string    `json:"log_type"`
	AccountID string    `json:"account_id"`
	trafficEvent
}

// fileSink writes NDJSON files that a log shipper tails. Files are named by
// the time they were opened and rotated by size or age.
type fileSink struct {
	dir     string
	maxSize int64
	now     func() time.Time

	file    *os.File
	buf     *bufio.Writer
	size    int64
	opened  time.Time
	current string
}

func newFileSink(dir string, maxMB int) (*fileSink, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create export dir: %w", err)
	}
	return &fileSink{dir: dir, maxSize: int64(maxMB) << 20, now: time.Now}, nil
}

// write appends rows and syncs them to disk before returning, so the caller
// may advance its cursor.
func (s *fileSink) write(rows []eventRow) error {
	for i := range rows {
		line, err := json.Marshal(exportLine{
			Timestamp:    rows[i].WindowEnd,
			LogType:      logTypeTraffic,
			AccountID:    rows[i].AccountID,
			trafficEvent: toTrafficEvent(&rows[i]),
		})
		if err != nil {
			return fmt.Errorf("encode traffic event: %w", err)
		}
		if err := s.rotateIfNeeded(int64(len(line)) + 1); err != nil {
			return err
		}
		n, err := s.buf.Write(append(line, '\n'))
		s.size += int64(n)
		if err != nil {
			return fmt.Errorf("write export file: %w", err)
		}
	}
	return s.sync()
}

func (s *fileSink) sync() error {
	if s.file == nil {
		return nil
	}
	if err := s.buf.Flush(); err != nil {
		return fmt.Errorf("flush export file: %w", err)
	}
	if err := s.file.Sync(); err != nil {
		return fmt.Errorf("sync export file: %w", err)
	}
	return nil
}

func (s *fileSink) rotateIfNeeded(next int64) error {
	if s.file != nil && s.size+next <= s.maxSize && s.now().Sub(s.opened) < exportMaxAge {
		return nil
	}
	if err := s.close(); err != nil {
		return err
	}
	now := s.now().UTC()
	name := filepath.Join(s.dir, exportFilePrefix+now.Format("20060102T150405.000000000")+exportFileSuffix)
	f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return fmt.Errorf("open export file: %w", err)
	}
	s.file, s.buf, s.size, s.opened, s.current = f, bufio.NewWriterSize(f, 256<<10), 0, now, name
	return nil
}

func (s *fileSink) close() error {
	if s.file == nil {
		return nil
	}
	err := s.sync()
	if cerr := s.file.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("close export file: %w", cerr)
	}
	s.file, s.buf = nil, nil
	return err
}

// removeOlderThan deletes closed export files last written before cutoff.
func (s *fileSink) removeOlderThan(cutoff time.Time) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		log.Warnf("traffic events: list export dir: %v", err)
		return
	}
	for _, e := range entries {
		name := e.Name()
		path := filepath.Join(s.dir, name)
		if e.IsDir() || path == s.current || !strings.HasPrefix(name, exportFilePrefix) || !strings.HasSuffix(name, exportFileSuffix) {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		if err := os.Remove(path); err != nil {
			log.Warnf("traffic events: remove export file %s: %v", name, err)
		}
	}
}

// runExporter ships stored rows to the sink in seq order, advancing the sink's
// cursor only after the rows are on disk. After a crash a batch may be written
// twice, never skipped.
func runExporter(ctx context.Context, store *eventStore, sink *fileSink) {
	defer func() {
		if err := sink.close(); err != nil {
			log.Warnf("traffic events: %v", err)
		}
	}()

	cursor, err := store.cursor(ctx, fileSinkName)
	if err != nil {
		log.Errorf("traffic events: export disabled: %v", err)
		return
	}
	for {
		n, next, err := exportOnce(ctx, store, sink, cursor)
		if err != nil {
			log.Errorf("traffic events: export: %v", err)
		}
		cursor = next
		if n == exportBatch && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(exportIdle):
		}
	}
}

func exportOnce(ctx context.Context, store *eventStore, sink *fileSink, cursor uint64) (int, uint64, error) {
	rows, err := store.after(ctx, cursor, exportBatch)
	if err != nil || len(rows) == 0 {
		return 0, cursor, err
	}
	if err := sink.write(rows); err != nil {
		return 0, cursor, err
	}
	last := rows[len(rows)-1].Seq
	if err := store.setCursor(ctx, fileSinkName, last); err != nil {
		return 0, cursor, err
	}
	return len(rows), last, nil
}
