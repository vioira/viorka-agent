package state

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

const trafficFile = "traffic.dat"
const trafficFileLimit = 256 << 10

var ErrTrafficFileChanged = errors.New("traffic state changed outside its owner")

type trafficFileEnvelope struct {
	Snapshot TrafficSnapshot `json:"snapshot"`
	SHA256   string          `json:"sha256"`
}

func trafficDigest(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }
func encodeTraffic(s TrafficSnapshot) (trafficFileEnvelope, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return trafficFileEnvelope{}, err
	}
	return trafficFileEnvelope{Snapshot: s, SHA256: trafficDigest(raw)}, nil
}
func (s *Store) readTrafficFile() (TrafficSnapshot, string, error) {
	var empty TrafficSnapshot
	info, err := os.Lstat(s.dir)
	if err != nil {
		return empty, "", err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return empty, "", fmt.Errorf("unsafe traffic state directory")
	}
	fd, err := syscall.Open(filepath.Join(s.dir, trafficFile), syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return empty, "", err
	}
	f := os.NewFile(uintptr(fd), trafficFile)
	defer f.Close()
	info, err = f.Stat()
	if err != nil {
		return empty, "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > trafficFileLimit {
		return empty, "", fmt.Errorf("unsafe traffic state file")
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Nlink != 1 || int(stat.Uid) != os.Geteuid() {
		return empty, "", fmt.Errorf("unsafe traffic state ownership")
	}
	raw, err := io.ReadAll(io.LimitReader(f, trafficFileLimit+1))
	if err != nil {
		return empty, "", err
	}
	if len(raw) > trafficFileLimit {
		return empty, "", fmt.Errorf("traffic state capacity exceeded")
	}
	var envelope trafficFileEnvelope
	if err = v1.DecodeTelemetry(raw, &envelope, false); err != nil {
		return empty, "", fmt.Errorf("decode traffic state: %w", err)
	}
	canonical, err := encodeTraffic(envelope.Snapshot)
	if err != nil {
		return empty, "", err
	}
	if envelope.SHA256 != canonical.SHA256 {
		return empty, "", fmt.Errorf("traffic state integrity mismatch")
	}
	// The checksum detects corruption, not malicious tampering by the owner.
	return envelope.Snapshot, trafficDigest(raw), nil
}

// OpenTrafficLedger returns a blocked ledger plus an error when an existing file
// is unsafe or corrupt. Callers keep other monitoring alive; never replace the
// blocked ledger with a fresh zero ledger or overwrite the original file.
func OpenTrafficLedger(store *Store, panel, node string) (*TrafficLedger, error) {
	ledger, err := NewTrafficLedger(panel, node)
	if err != nil {
		return nil, err
	}
	ledger.store = store
	ledger.write = store.Write
	snapshot, etag, err := store.readTrafficFile()
	if errors.Is(err, os.ErrNotExist) {
		return ledger, nil
	}
	if err == nil {
		err = ledger.Restore(snapshot)
	}
	if err != nil {
		ledger.blocked = err
		return ledger, err
	}
	ledger.etag = etag
	return ledger, nil
}

func (l *TrafficLedger) acquireWriter(ctx context.Context) error {
	select {
	case l.writer <- struct{}{}:
		if err := ctx.Err(); err != nil {
			l.releaseWriter()
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *TrafficLedger) releaseWriter() { <-l.writer }

// EnableProbeCheckpoints coalesces routine writes on flash-backed hosts.
// The first checkpoint, retry cadence and forced commits remain unchanged.
func (l *TrafficLedger) EnableProbeCheckpoints() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.probeOnly = true
}

func nextProbeCheckpoint(at time.Time, s *TrafficSnapshot) time.Time {
	// Legacy snapshots may lack explicit calendar boundaries. Keep their
	// ordinary cadence until the next observation supplies both.
	end, err := time.Parse(time.RFC3339, s.PeriodEnd)
	if err != nil || len(s.Daily) == 0 {
		return at.Add(time.Minute)
	}
	deadline := at.Add(5 * time.Minute)
	if midnight := s.Daily[len(s.Daily)-1].DayEnd; midnight.Before(deadline) {
		deadline = midnight
	}
	if end.Before(deadline) {
		deadline = end
	}
	return deadline
}

// Save serializes writers within the caller's deadline. Filesystem sync itself
// cannot be interrupted. A forced save bypasses the periodic write interval.
func (l *TrafficLedger) Save(ctx context.Context, at time.Time, force bool) error {
	if err := l.acquireWriter(ctx); err != nil {
		return err
	}
	defer l.releaseWriter()
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.saveLocked(ctx, at, force)
}

// The caller holds the writer and sampling locks. Keep the writer for the
// entire commit, but release the sampling lock while the private copy is saved.
func (l *TrafficLedger) saveLocked(ctx context.Context, at time.Time, force bool) error {
	if l.blocked != nil {
		return l.blocked
	}
	if l.writeBlocked != nil {
		return l.writeBlocked
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !l.dirty || l.snapshot == nil || (!force && at.Before(l.nextSave)) {
		return nil
	}
	original := l.snapshot
	snapshot := cloneTraffic(*original)
	snapshot.DailyReport = nil
	if l.reportEnabled {
		snapshot.DailyReport = selectDaily(l.report, at)
		if len(snapshot.DailyReport) == 0 {
			snapshot.DailyReport = selectDaily(snapshot.Daily, at)
		}
	}
	work := &TrafficLedger{
		store: l.store, write: l.write, etag: l.etag, nextSave: l.nextSave,
		dirty: true, panel: l.panel, node: l.node, persistFailed: l.persistFailed, snapshot: &snapshot,
	}
	l.mu.Unlock()
	err := work.saveSnapshot(ctx, at)
	l.mu.Lock()
	if err == nil {
		if l.probeOnly {
			work.nextSave = nextProbeCheckpoint(at, work.snapshot)
		}
		l.report = work.snapshot.DailyReport
		if len(l.report) == 0 && !l.reportEnabled {
			l.report = selectDaily(work.snapshot.Daily, at)
		}
	}
	l.etag = work.etag
	l.nextSave = work.nextSave
	l.persistFailed = work.persistFailed
	l.writeBlocked = work.writeBlocked
	// A sample received during I/O remains dirty; the old commit cannot mark it
	// durable or replace its newer counter baseline/month.
	if l.snapshot == original {
		l.snapshot = work.snapshot
		l.dirty = work.dirty
	}
	return err
}
func (l *TrafficLedger) saveSnapshot(ctx context.Context, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if l.store == nil || l.write == nil {
		return fmt.Errorf("traffic persistence is not configured")
	}
	l.nextSave = at.Add(time.Minute)
	fail := func(err error) error { l.persistFailed = true; return err }
	current, etag, err := l.store.readTrafficFile()
	if errors.Is(err, os.ErrNotExist) {
		if l.etag != "" {
			l.writeBlocked = ErrTrafficFileChanged
			return fail(l.writeBlocked)
		}
	} else if err != nil {
		var errno syscall.Errno
		if !errors.As(err, &errno) || errors.Is(err, syscall.ELOOP) {
			l.writeBlocked = err
		}
		return fail(err)
	} else {
		if err = validateTrafficSnapshot(current, l.panel, l.node); err != nil {
			l.writeBlocked = err
			return fail(err)
		}
		if etag != l.etag {
			l.writeBlocked = ErrTrafficFileChanged
			return fail(l.writeBlocked)
		}
	}
	snapshot := *l.snapshot
	// The scheduled save may have waited while a newer sample arrived.
	if at.Before(snapshot.SampledAt) {
		at = snapshot.SampledAt
	}
	snapshot.SavedAt = at.UTC()
	if err = validateTrafficSnapshot(snapshot, l.panel, l.node); err != nil {
		return fail(err)
	}
	envelope, err := encodeTraffic(snapshot)
	if err != nil {
		return fail(err)
	}
	raw, err := json.Marshal(envelope)
	if err != nil || len(raw) > trafficFileLimit {
		return fail(fmt.Errorf("traffic state capacity exceeded"))
	}
	if err = ctx.Err(); err != nil {
		return fail(err)
	}
	err = l.write(trafficFile, envelope)
	// Rename can succeed before directory sync fails. Recognize our exact bytes
	// on disk, but retain dirty/persist_failed until a later durable write succeeds.
	expected := trafficDigest(raw)
	if _, actual, readErr := l.store.readTrafficFile(); readErr == nil && actual == expected {
		l.etag = actual
	}
	if err != nil {
		return fail(err)
	}
	if l.etag != expected {
		return fail(fmt.Errorf("traffic write verification failed"))
	}
	if err = ctx.Err(); err != nil {
		return fail(err)
	}
	l.snapshot.SavedAt = snapshot.SavedAt
	l.dirty = false
	l.persistFailed = false
	return nil
}
