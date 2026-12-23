package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	p "clivm/internal/protocol"
)

// lease ends a session after a time that extend can move back. It has its own
// lock, because an operation can hold those of the session for minutes.
type lease struct {
	mu    sync.Mutex
	end   time.Time
	ttl   time.Duration
	timer *time.Timer
}

// errLeaseOver is the cause of s.ctx when the lease ran out.
var errLeaseOver = errors.New("lease over")

// remindBefore is when commands start to say that the session ends soon. A
// short lease reminds only in its last quarter.
const remindBefore = 15 * time.Minute

func (s *session) startLease(parent context.Context, ttl time.Duration) {
	ctx, cancel := context.WithCancelCause(parent)
	s.ctx, s.cancel = ctx, func() { cancel(nil) }
	s.lease.mu.Lock()
	defer s.lease.mu.Unlock()
	s.lease.end, s.lease.ttl = time.Now().Add(ttl), ttl
	s.lease.timer = time.AfterFunc(ttl, func() { cancel(errLeaseOver) })
}

// extend makes the session last at least ttl from now, or as long again as it
// was granted if ttl is 0. It never shortens the lease.
func (s *session) extend(ttl time.Duration) error {
	l := &s.lease
	l.mu.Lock()
	defer l.mu.Unlock()
	if s.ctx.Err() != nil || !l.timer.Stop() {
		return missing
	}
	ttl = cmp.Or(ttl, l.ttl)
	if end := time.Now().Add(ttl); end.After(l.end) {
		l.end, l.ttl = end, ttl
	}
	l.timer.Reset(time.Until(l.end))
	return nil
}

// Extend answers with the session as it was last listed.
func (d *Daemon) Extend(id, workspace string, req p.ExtendRequest) (p.SessionInfo, error) {
	var duration time.Duration
	if req.TTLSeconds != 0 {
		var err error
		if duration, err = ttl(req.TTLSeconds); err != nil {
			return p.SessionInfo{}, err
		}
	}
	s, err := d.find(id, workspace)
	if err != nil {
		return p.SessionInfo{}, err
	}
	if err := s.extend(duration); err != nil {
		return p.SessionInfo{}, err
	}
	info := *s.published.Load()
	info.ExpiresAt, _ = s.lease.expires()
	return info, nil
}

func (l *lease) stop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.timer != nil {
		l.timer.Stop()
	}
}

func (l *lease) expires() (end time.Time, soon bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.end, !l.end.IsZero() && time.Until(l.end) < min(remindBefore, l.ttl/4)
}

// showLeaseLocked copies the end of the lease, which extend moves without s.mu.
func (s *session) showLeaseLocked() {
	if end, _ := s.lease.expires(); !end.IsZero() {
		s.info.ExpiresAt = end
	}
}

// endedSession is what is left to say about a session that is gone.
type endedSession struct {
	id             string
	name           sessionName
	at             time.Time
	expired        bool
	savedRecording string
}

const maxEnded = 64

// rememberLocked needs d.mu.
func (d *Daemon) rememberLocked(e endedSession) {
	d.ended = append(d.ended, e)
	if n := len(d.ended) - maxEnded; n > 0 {
		d.ended = d.ended[n:]
	}
}

// gone answers a request for a session that does not exist, or no longer.
func (d *Daemon) gone(ref, workspace string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, e := range slices.Backward(d.ended) {
		if e.id != ref && (ref == "" || e.name != sessionName{workspace, ref}) {
			continue
		}
		msg := fmt.Sprintf("session %s ended at %s", ref, e.at.Format("15:04:05"))
		if e.expired {
			msg += ", when its lease ran out. clivm extend keeps a session longer, clivm up --ttl starts one with more time"
		}
		if e.savedRecording != "" {
			msg += ". Its recording was still running and is saved as " + e.savedRecording
		}
		return &apiError{missing.status, missing.code, msg}
	}
	return missing
}

// recordingsDir is where recordings go that nobody stopped.
func recordingsDir() (string, error) {
	if dir := os.Getenv("CLIVM_RECORDINGS_DIR"); dir != "" {
		return filepath.Abs(dir)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".clivm", "recordings"), nil
}

// keepRecording saves a recording that a reset or the end of the session cuts
// off. It may be the only evidence of what happened.
func (s *session) keepRecording() {
	if s.recorder == nil {
		return
	}
	var out p.RecordStopRequest
	dir, err := recordingsDir()
	if err == nil {
		err = os.MkdirAll(dir, 0700)
	}
	if err == nil {
		name := fmt.Sprintf("%s-%s-%.8s.mp4", s.info.Target, time.Now().Format("20060102-150405"), s.info.Identity.SessionID)
		out.MP4Path = filepath.Join(dir, name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	report, stopErr := s.stopRecording(ctx, out)
	if err = errors.Join(err, stopErr); err != nil {
		log.Printf("The recording of session %s is lost: %v", s.info.Identity.SessionID, err)
		return
	}
	s.info.SavedRecording = cmp.Or(report.MP4Path, report.StripPath)
}
