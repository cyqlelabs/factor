package a2a

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
	"github.com/rogpeppe/go-internal/robustio"
)

// KeepTasks is how long a task stays on disk after it last changed. A caller
// that restarted reconciles by asking for its tasks, so they have to outlive
// a weekend with the machine off.
const KeepTasks = 7 * 24 * time.Hour

// restartReason is what a task that was running when this agent stopped says
// about itself. Resuming one is out of scope: the turn that was producing it
// lived in memory.
const restartReason = "this agent restarted while the task was running"

// Store keeps tasks on disk, one file each, and only ever shows a task to
// the agent that created it.
type Store struct {
	dir  string
	keep time.Duration
	now  func() time.Time

	mu     sync.Mutex
	closed bool
	index  map[a2a.TaskID]entry // built at the first use that needs it
}

// entry is what is known of a stored task without opening its file, which one agent's
// tasks would otherwise cost every other agent's requests.
type entry struct {
	owner   string
	updated time.Time
	done    bool
}

// keepEach is how many finished tasks of one agent are kept. Past it the oldest goes.
const keepEach = 200

// errClosed is a write to a store whose process has shut it.
var errClosed = errors.New("the task store is closed")

// Close stops all writes. The SDK finishes processing events on goroutines
// of its own, which can outlive the server that started them; a closed store
// keeps them from writing after the process has let go of the directory.
func (s *Store) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

type stored struct {
	Task    *a2a.Task `json:"task"`
	Version int64     `json:"version"`
	Owner   string    `json:"owner"`
	Updated time.Time `json:"updated"`
}

var _ taskstore.Store = (*Store)(nil)

// OpenStore opens the store in dir and removes tasks older than keep.
// Opening changes nothing else: every Factor process with the swarm on opens
// it, and only the one serving tasks may say what became of them.
func OpenStore(dir string, keep time.Duration) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, keep: keep, now: time.Now}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked()
	return s, nil
}

// FailRunning fails every task still marked as running. The process that
// serves tasks calls it as it starts: whatever was running one died with the
// last such process.
func (s *Store) FailRunning() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.tasksLocked("") {
		if Terminal(rec.Task.Status.State) || rec.Task.Status.State == a2a.TaskStateUnspecified {
			continue
		}
		if err := s.setStatusLocked(rec, a2a.TaskStateFailed, event{text: restartReason}); err != nil {
			return err
		}
	}
	return nil
}

// requester is the agent a call is made by, or "" for this process's own
// calls, which see every task.
func requester(ctx context.Context) string {
	if cc, ok := a2asrv.CallContextFrom(ctx); ok && cc.User != nil && cc.User.Authenticated {
		return cc.User.Name
	}
	return ""
}

func visible(ctx context.Context, rec *stored) bool {
	who := requester(ctx)
	return who == "" || who == rec.Owner
}

func (s *Store) path(id a2a.TaskID) (string, bool) {
	name := string(id)
	safe := func(r rune) bool {
		return r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '-' || r == '_'
	}
	if name == "" || len(name) > 64 || strings.ContainsFunc(name, func(r rune) bool { return !safe(r) }) {
		return "", false
	}
	return filepath.Join(s.dir, name+".json"), true
}

func (s *Store) readLocked(id a2a.TaskID) (*stored, error) {
	path, ok := s.path(id)
	if !ok {
		return nil, a2a.ErrTaskNotFound
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, a2a.ErrTaskNotFound
	}
	if err != nil {
		return nil, err
	}
	var rec stored
	if err := json.Unmarshal(data, &rec); err != nil || rec.Task == nil {
		return nil, fmt.Errorf("task %s is unreadable: %v", id, err)
	}
	return &rec, nil
}

func (s *Store) writeLocked(rec *stored) error {
	if s.closed {
		return errClosed
	}
	path, ok := s.path(rec.Task.ID)
	if !ok {
		return fmt.Errorf("task id %q cannot be stored", rec.Task.ID)
	}
	rec.Updated = s.now()
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := robustio.Rename(tmp, path); err != nil {
		return err
	}
	s.indexLocked()[rec.Task.ID] = entryOf(rec)
	return nil
}

func entryOf(rec *stored) entry {
	return entry{owner: rec.Owner, updated: rec.Updated, done: Terminal(rec.Task.Status.State)}
}

func (s *Store) indexLocked() map[a2a.TaskID]entry {
	if s.index != nil {
		return s.index
	}
	s.index = map[a2a.TaskID]entry{}
	entries, _ := os.ReadDir(s.dir)
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		if rec, err := s.readLocked(a2a.TaskID(id)); err == nil {
			s.index[a2a.TaskID(id)] = entryOf(rec)
		}
	}
	return s.index
}

// tasksLocked are the stored tasks of owner, or everybody's when it is blank.
func (s *Store) tasksLocked(owner string) []*stored {
	var out []*stored
	for id, e := range s.indexLocked() {
		if owner != "" && e.owner != owner {
			continue
		}
		if rec, err := s.readLocked(id); err == nil {
			out = append(out, rec)
		}
	}
	return out
}

func (s *Store) removeLocked(id a2a.TaskID) {
	if path, ok := s.path(id); ok {
		_ = os.Remove(path)
	}
	delete(s.index, id)
}

// makeRoomLocked forgets what is too old to keep, and the oldest finished task of owner
// where it has as many as are kept.
func (s *Store) makeRoomLocked(owner string) {
	cutoff := s.now().Add(-s.keep)
	var oldest a2a.TaskID
	done := 0
	for id, e := range s.indexLocked() {
		switch {
		case e.updated.Before(cutoff):
			s.removeLocked(id)
		case e.done && e.owner == owner:
			if done++; oldest == "" || e.updated.Before(s.index[oldest].updated) {
				oldest = id
			}
		}
	}
	if done >= keepEach {
		s.removeLocked(oldest)
	}
}

func (s *Store) pruneLocked() {
	cutoff := s.now().Add(-s.keep)
	entries, _ := os.ReadDir(s.dir)
	for _, e := range entries {
		info, err := e.Info()
		if err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(s.dir, e.Name()))
		}
	}
}

// Create implements taskstore.Store. The agent creating a task owns it.
func (s *Store) Create(ctx context.Context, task *a2a.Task) (taskstore.TaskVersion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.readLocked(task.ID); err == nil {
		return taskstore.TaskVersionMissing, taskstore.ErrTaskAlreadyExists
	}
	rec := &stored{Task: task, Version: 1, Owner: requester(ctx)}
	s.makeRoomLocked(rec.Owner)
	if err := s.writeLocked(rec); err != nil {
		return taskstore.TaskVersionMissing, err
	}
	return taskstore.TaskVersion(rec.Version), nil
}

// awaitEnd waits, for a moment at most, until the task is stored as over: the SDK writes
// what it ended with on a goroutine of its own.
func (s *Store) awaitEnd(id a2a.TaskID) {
	for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		s.mu.Lock()
		rec, err := s.readLocked(id)
		s.mu.Unlock()
		if err == nil && Terminal(rec.Task.Status.State) {
			return
		}
	}
}

// Update implements taskstore.Store with optimistic concurrency.
func (s *Store) Update(ctx context.Context, req *taskstore.UpdateRequest) (taskstore.TaskVersion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.readLocked(req.Task.ID)
	if err != nil {
		return taskstore.TaskVersionMissing, err
	}
	if !visible(ctx, rec) {
		return taskstore.TaskVersionMissing, a2a.ErrTaskNotFound
	}
	if req.PrevVersion != taskstore.TaskVersionMissing && taskstore.TaskVersion(rec.Version) != req.PrevVersion {
		return taskstore.TaskVersionMissing, taskstore.ErrConcurrentModification
	}
	rec.Task = req.Task
	rec.Version++
	if err := s.writeLocked(rec); err != nil {
		return taskstore.TaskVersionMissing, err
	}
	return taskstore.TaskVersion(rec.Version), nil
}

// Get implements taskstore.Store. Another agent's task is not found.
func (s *Store) Get(ctx context.Context, id a2a.TaskID) (*taskstore.StoredTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.readLocked(id)
	if err != nil {
		return nil, err
	}
	if !visible(ctx, rec) {
		return nil, a2a.ErrTaskNotFound
	}
	return &taskstore.StoredTask{Task: rec.Task, Version: taskstore.TaskVersion(rec.Version), User: rec.Owner}, nil
}

// List implements taskstore.Store over the caller's own tasks, newest first.
// It does not page: a member keeps a week of tasks, which is one page.
func (s *Store) List(ctx context.Context, req *a2a.ListTasksRequest) (*a2a.ListTasksResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var recs []*stored
	for _, rec := range s.tasksLocked(requester(ctx)) {
		if req.ContextID != "" && rec.Task.ContextID != req.ContextID {
			continue
		}
		if req.Status != a2a.TaskStateUnspecified && rec.Task.Status.State != req.Status {
			continue
		}
		recs = append(recs, rec)
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].Updated.After(recs[j].Updated) })
	resp := &a2a.ListTasksResponse{TotalSize: len(recs)}
	if req.PageSize > 0 && len(recs) > req.PageSize {
		recs = recs[:req.PageSize]
	}
	for _, rec := range recs {
		resp.Tasks = append(resp.Tasks, rec.Task)
	}
	resp.PageSize = len(resp.Tasks)
	return resp, nil
}

// setStatus writes a status straight onto a task nothing is executing — a
// question that went unanswered, a turn that ended while its caller was
// away. The next execution reads it like any other version.
func (s *Store) setStatus(id a2a.TaskID, state a2a.TaskState, ev event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.readLocked(id)
	if err != nil {
		return err
	}
	if Terminal(rec.Task.Status.State) {
		return nil
	}
	return s.setStatusLocked(rec, state, ev)
}

func (s *Store) setStatusLocked(rec *stored, state a2a.TaskState, ev event) error {
	task := *rec.Task
	now := s.now()
	status := a2a.TaskStatus{State: state, Timestamp: &now}
	if ev.text != "" {
		status.Message = ev.message(&task)
	}
	task.Status = status
	if state == a2a.TaskStateCompleted && ev.text != "" {
		task.Artifacts = append(task.Artifacts, &a2a.Artifact{ID: a2a.NewArtifactID(), Parts: a2a.ContentParts{a2a.NewTextPart(ev.text)}})
	}
	rec.Task = &task
	rec.Version++
	return s.writeLocked(rec)
}
