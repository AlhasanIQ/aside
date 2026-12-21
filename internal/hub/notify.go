package hub

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

// notifier fans file notifications out to waiters. One process uses one
// watcher however many seats wait in it, so a daemon holding thousands of
// long-polls spends one inotify instance and one watch per room.
//
// A notification is only a hint: every waiter reads the durable state again.
type notifier struct {
	once sync.Once
	err  error
	w    *fsnotify.Watcher
	mu   sync.Mutex
	dirs map[string]map[*sub]struct{}
}

// sub is one waiter's subscription to changes in some directories.
type sub struct {
	n    *notifier
	ch   chan struct{}
	keep func(base string) bool
	dirs []string
}

func (n *notifier) sub(keep func(base string) bool) (*sub, error) {
	n.once.Do(func() {
		n.dirs = map[string]map[*sub]struct{}{}
		if n.w, n.err = fsnotify.NewWatcher(); n.err == nil {
			go n.loop()
		}
	})
	if n.err != nil {
		return nil, n.err
	}
	return &sub{n: n, ch: make(chan struct{}, 1), keep: keep}, nil
}

// close releases the watcher. Waiters still subscribed stop being woken by changes.
func (n *notifier) close() error {
	n.once.Do(func() { n.err = errors.New("the hub is closed") })
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.w == nil {
		return nil
	}
	return n.w.Close()
}

func (n *notifier) loop() {
	for {
		select {
		case ev, ok := <-n.w.Events:
			if !ok {
				return
			}
			n.fan(filepath.Dir(ev.Name), filepath.Base(ev.Name))
			n.fan(ev.Name, "") // the watched directory itself changed or went away
		case _, ok := <-n.w.Errors:
			if !ok {
				return
			}
			n.fan("", "") // an overflow dropped events: everyone reads again
		}
	}
}

func (n *notifier) fan(dir, base string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	wake := func(set map[*sub]struct{}) {
		for s := range set {
			if base == "" || s.keep(base) {
				select {
				case s.ch <- struct{}{}:
				default:
				}
			}
		}
	}
	if dir != "" {
		wake(n.dirs[dir])
		return
	}
	for _, set := range n.dirs {
		wake(set)
	}
}

// add subscribes to a directory. Subscribe before reading the state it guards.
func (s *sub) add(dir string) error {
	n := s.n
	n.mu.Lock()
	defer n.mu.Unlock()
	// Add every time: the kernel drops a watch when its directory is removed, and a
	// directory created again under the same name needs a new one.
	if err := n.w.Add(dir); err != nil {
		return err
	}
	set := n.dirs[dir]
	if set == nil {
		set = map[*sub]struct{}{}
		n.dirs[dir] = set
	}
	if _, ok := set[s]; !ok {
		set[s] = struct{}{}
		s.dirs = append(s.dirs, dir)
	}
	return nil
}

func (s *sub) close() {
	n := s.n
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, dir := range s.dirs {
		set := n.dirs[dir]
		delete(set, s)
		if len(set) == 0 {
			delete(n.dirs, dir)
			_ = n.w.Remove(dir)
		}
	}
	s.dirs = nil
}

// wait returns nil after a change or at the deadline, and the context's error if it ends first.
// A zero deadline waits for a change.
func (s *sub) wait(ctx context.Context, until time.Time) error {
	var deadline <-chan time.Time
	if !until.IsZero() {
		t := time.NewTimer(time.Until(until))
		defer t.Stop()
		deadline = t.C
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-deadline:
		return nil
	case <-s.ch:
		return nil
	}
}

// journalChange matches the files whose change can alter what a seat reads.
func journalChange(base string) bool { return base == "log" || base == "room.json" }

// seatChange also matches cursor moves and new seats, which change what a host should wake.
func seatChange(base string) bool {
	return journalChange(base) || strings.HasPrefix(base, "cur.") || ValidRoom(base)
}
