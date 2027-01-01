// Package session persists conversation history as append-only JSONL files
// with a meta sidecar carrying the summary and logical truncation offset.
package session

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cyqlelabs/factor/internal/provider"
	"github.com/rogpeppe/go-internal/robustio"
)

type meta struct {
	Skip    int    `json:"skip"`
	Summary string `json:"summary,omitempty"`
	// Compacting marks a rewrite of the history file that has been decided
	// on but may not have landed. It is the commit point of compaction: see
	// Compact for why the two writes cannot simply be ordered.
	Compacting bool `json:"compacting,omitempty"`
}

// Store is safe for concurrent use; operations on different sessions do not
// block each other.
type Store struct {
	dir   string
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func NewStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Store{dir: dir, locks: map[string]*sync.Mutex{}}, nil
}

func (s *Store) lock(key string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.locks[key]
	if !ok {
		l = &sync.Mutex{}
		s.locks[key] = l
	}
	return l
}

// sanitizeKey turns a session key into a safe filename.
func sanitizeKey(key string) string {
	var b strings.Builder
	for _, r := range key {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	out := strings.TrimLeft(b.String(), "._-")
	if out == "" {
		out = "default"
	}
	return out
}

// Path is the file a session's history is in.
func (s *Store) Path(key string) string { return s.historyPath(key) }

func (s *Store) historyPath(key string) string {
	return filepath.Join(s.dir, sanitizeKey(key)+".jsonl")
}

// archiveSuffix marks the log of messages compaction has dropped from the
// live history. It ends in .jsonl so the file reads with the same tools as
// the session itself, which is why List has to know to skip it.
const archiveSuffix = ".archive.jsonl"

func (s *Store) archivePath(key string) string {
	return filepath.Join(s.dir, sanitizeKey(key)+archiveSuffix)
}

func (s *Store) metaPath(key string) string {
	return filepath.Join(s.dir, sanitizeKey(key)+".meta.json")
}

// Append adds one message to the session log.
func (s *Store) Append(key string, msg provider.Message) error {
	l := s.lock(key)
	l.Lock()
	defer l.Unlock()
	s.recoverLocked(key)
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(s.historyPath(key), os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	line := append(data, '\n')
	if endsMidLine(f) {
		line = append([]byte{'\n'}, line...)
	}
	if _, err := f.Write(line); err != nil {
		return err
	}
	return f.Sync()
}

// endsMidLine reports whether the last write to a log was cut off, by a power
// cut or a full disk. The torn line is lost either way; written straight
// behind it, the next message would be lost with it.
func endsMidLine(f *os.File) bool {
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return false
	}
	last := make([]byte, 1)
	if _, err := f.ReadAt(last, info.Size()-1); err != nil {
		return false
	}
	return last[0] != '\n'
}

func (s *Store) readMeta(key string) meta {
	var m meta
	data, err := os.ReadFile(s.metaPath(key))
	if err == nil {
		_ = json.Unmarshal(data, &m)
	}
	if m.Skip < 0 {
		m.Skip = 0 // a hand-edited or corrupt sidecar must not slice out of range
	}
	if m.Compacting {
		s.finishCompaction(key, &m)
	}
	return m
}

// recoverLocked finishes an interrupted compaction before anything reads or
// appends to the history file. Every operation that touches that file comes
// through here first: reading it while a staged rewrite is still waiting to be
// adopted answers with a history that is about to change, and appending to it
// writes a message the adoption would then throw away. Caller holds the key
// lock. Costs one small read when there is nothing to recover, which is
// always.
func (s *Store) recoverLocked(key string) { _ = s.readMeta(key) }

// compactPath is where a compaction stages the shortened history until the
// meta that describes it has landed.
func (s *Store) compactPath(key string) string {
	return s.historyPath(key) + ".compact"
}

// finishCompaction completes a compaction that was interrupted between its
// commit and its rename, and is a no-op for one that got all the way. Either
// the staged file is still there — the rename never happened, and adopting it
// now is what makes the offset in this meta true — or it is gone, and the
// rename already did. Both end with a meta that no longer says compacting.
//
// It runs on the read path because that is where the question is asked: any
// process that opens this session, however long after the crash, has to see
// the same history.
func (s *Store) finishCompaction(key string, m *meta) {
	if _, err := os.Stat(s.compactPath(key)); err == nil {
		if err := robustio.Rename(s.compactPath(key), s.historyPath(key)); err != nil {
			// The live file is then still the long one and the meta says to
			// skip nothing, which shows the summarized turns twice rather
			// than losing them. Leaving the marker set means the next read
			// tries again.
			slog.Warn("finishing an interrupted compaction", "session", key, "error", err)
			return
		}
	}
	m.Compacting = false
	if err := s.writeMeta(key, *m); err != nil {
		slog.Warn("clearing an interrupted compaction marker", "session", key, "error", err)
	}
}

func (s *Store) writeMeta(key string, m meta) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := s.metaPath(key) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return robustio.Rename(tmp, s.metaPath(key))
}

func (s *Store) readAll(key string) ([]provider.Message, error) {
	f, err := os.Open(s.historyPath(key))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []provider.Message
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var msg provider.Message
		if err := json.Unmarshal(line, &msg); err != nil {
			continue // skip torn/corrupt lines rather than losing the session
		}
		out = append(out, msg)
	}
	return out, scanner.Err()
}

// History returns the live (non-truncated) portion of the session.
func (s *Store) History(key string) ([]provider.Message, error) {
	l := s.lock(key)
	l.Lock()
	defer l.Unlock()
	s.recoverLocked(key)
	msgs, err := s.readAll(key)
	if err != nil {
		return nil, err
	}
	m := s.readMeta(key)
	if m.Skip >= len(msgs) {
		return nil, nil
	}
	return msgs[m.Skip:], nil
}

// LastActivity reports when the session was last written to, which is what
// tells a resumed turn how long the user has been away. It is the log file's
// modification time rather than a stamp on the messages: the log is
// append-only, so the file already carries the answer, and asking the
// filesystem costs nothing on a path that runs every turn.
//
// Compaction rewrites the log in place, so it restores this time deliberately
// (see Compact) — otherwise housekeeping done while nobody was there would
// report the conversation as recent.
func (s *Store) LastActivity(key string) (time.Time, bool) {
	l := s.lock(key)
	l.Lock()
	defer l.Unlock()
	s.recoverLocked(key)
	info, err := os.Stat(s.historyPath(key))
	if err != nil {
		return time.Time{}, false
	}
	return info.ModTime(), true
}

// Summary returns the rolling summary of truncated history.
func (s *Store) Summary(key string) string {
	l := s.lock(key)
	l.Lock()
	defer l.Unlock()
	return s.readMeta(key).Summary
}

// SetSummary records a summary and logically truncates all but the last
// keepLast messages (counted at call time).
func (s *Store) SetSummary(key, summary string, keepLast int) error {
	l := s.lock(key)
	l.Lock()
	defer l.Unlock()
	s.recoverLocked(key)
	msgs, err := s.readAll(key)
	if err != nil {
		return err
	}
	skip := len(msgs) - keepLast
	if skip < 0 {
		skip = 0
	}
	return s.writeMeta(key, meta{Skip: skip, Summary: summary})
}

// SetSummaryAt records a summary with an absolute physical skip offset.
// Because the log is append-only, an offset computed from an earlier
// snapshot stays valid even if messages were appended meanwhile — this is
// what compaction must use so a mid-summarize append can never shift the
// cut past the chosen turn-safe boundary.
func (s *Store) SetSummaryAt(key, summary string, skip int) error {
	l := s.lock(key)
	l.Lock()
	defer l.Unlock()
	if skip < 0 {
		skip = 0
	}
	return s.writeMeta(key, meta{Skip: skip, Summary: summary})
}

// Skip returns the current physical truncation offset.
func (s *Store) Skip(key string) int {
	l := s.lock(key)
	l.Lock()
	defer l.Unlock()
	return s.readMeta(key).Skip
}

// SetSkip logically truncates the first skip messages, keeping the summary.
func (s *Store) SetSkip(key string, skip int) error {
	l := s.lock(key)
	l.Lock()
	defer l.Unlock()
	m := s.readMeta(key)
	if skip < 0 {
		skip = 0
	}
	m.Skip = skip
	return s.writeMeta(key, m)
}

// TotalLen returns the physical message count (including truncated ones).
func (s *Store) TotalLen(key string) (int, error) {
	l := s.lock(key)
	l.Lock()
	defer l.Unlock()
	s.recoverLocked(key)
	msgs, err := s.readAll(key)
	return len(msgs), err
}

// Clear removes a session entirely.
func (s *Store) Clear(key string) error {
	l := s.lock(key)
	l.Lock()
	defer l.Unlock()
	for _, p := range []string{s.historyPath(key), s.metaPath(key), s.archivePath(key), s.compactPath(key)} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// List returns all session keys (sanitized form).
func (s *Store) List() ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, archiveSuffix) {
			continue // the archive is a session's past, not a session
		}
		if strings.HasSuffix(name, ".jsonl") {
			out = append(out, strings.TrimSuffix(name, ".jsonl"))
		}
	}
	return out, nil
}

// archive appends messages leaving the live history to the session's archive
// log, so compaction moves them rather than destroying them.
//
// What replaces them in context is a summary written by a model, and a model
// writing a summary is the one part of this system that cannot be trusted to
// be complete. Keeping the raw turns costs a few kilobytes of disk and is the
// difference between "the summary dropped it" and "it is gone": the exact
// wording, the tool result, the identifier nobody thought to preserve are all
// still readable afterwards, by the user or by the agent's own file tools.
func (s *Store) archive(key string, msgs []provider.Message) error {
	if len(msgs) == 0 {
		return nil
	}
	f, err := os.OpenFile(s.archivePath(key), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	for _, msg := range msgs {
		data, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		if _, err := f.Write(append(data, '\n')); err != nil {
			return err
		}
	}
	return f.Sync()
}

// stage writes the messages that survive compaction to the file the commit
// will adopt, carrying the time the session was last spoken into. Stamping it
// here rather than restoring it after the rename is what makes the staged
// file complete on its own: a crash between the commit and the rename leaves
// something whose adoption needs no repair beyond the rename itself.
func (s *Store) stage(key string, live []provider.Message, spokenAt time.Time) (string, error) {
	var buf strings.Builder
	for _, msg := range live {
		data, err := json.Marshal(msg)
		if err != nil {
			return "", err
		}
		buf.Write(data)
		buf.WriteByte('\n')
	}
	staged := s.compactPath(key)
	if err := os.WriteFile(staged, []byte(buf.String()), 0o600); err != nil {
		return "", err
	}
	if spokenAt.IsZero() {
		return staged, nil
	}
	if err := os.Chtimes(staged, spokenAt, spokenAt); err != nil {
		return "", fmt.Errorf("restore session mtime: %w", err)
	}
	return staged, nil
}

// Compact physically rewrites the log, moving truncated messages to the
// archive.
func (s *Store) Compact(key string) error {
	l := s.lock(key)
	l.Lock()
	defer l.Unlock()
	s.recoverLocked(key)
	msgs, err := s.readAll(key)
	if err != nil {
		return err
	}
	m := s.readMeta(key)
	if m.Skip <= 0 {
		return nil
	}
	if m.Skip > len(msgs) {
		m.Skip = len(msgs)
	}
	// Compaction is housekeeping, not conversation. It can run long after the
	// last thing anyone said — on an idle session, that is the whole point —
	// so the log keeps the time it was last spoken into, which is what
	// LastActivity answers with.
	var spokenAt time.Time
	if info, err := os.Stat(s.historyPath(key)); err == nil {
		spokenAt = info.ModTime()
	}
	if err := s.archive(key, msgs[:m.Skip]); err != nil {
		return err
	}
	staged, err := s.stage(key, msgs[m.Skip:], spokenAt)
	if err != nil {
		return err
	}
	// The commit point, and it comes first. Shortening the file and then
	// writing the meta looks like the safe order and is the opposite of it:
	// a crash between them leaves a skip counted against the long file being
	// applied to the short one, which slices the surviving turns off the
	// front of a history that is still whole on disk — visible loss with the
	// bytes still there. Marking the intent first means an interrupted
	// compaction is a state a reader can recognise and finish.
	m.Skip, m.Compacting = 0, true
	if err := s.writeMeta(key, m); err != nil {
		_ = os.Remove(staged)
		return fmt.Errorf("compact staged history but could not commit: %w", err)
	}
	if err := robustio.Rename(staged, s.historyPath(key)); err != nil {
		return fmt.Errorf("compact committed but could not adopt the shortened history: %w", err)
	}
	m.Compacting = false
	if err := s.writeMeta(key, m); err != nil {
		return fmt.Errorf("compact wrote history but not meta: %w", err)
	}
	return nil
}
