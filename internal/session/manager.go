package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"mediaplayer/internal/transcode"
)

// Tunables. Spec: 1 min of buffering is sufficient.
const (
	SegDuration = 4.0 // seconds per HLS segment
	BatchSize   = 16  // segments per ffmpeg batch (~64s ≈ 1 min ahead)
	WindowBack  = 3   // segments behind current request to keep cached
	WindowAhead = 20  // segments ahead of current batch start to keep cached
	IdleTimeout = 10 * time.Minute
	reapTick    = 30 * time.Second
	// segmentWait bounds how long one segment request may wait. The player's
	// time-to-first-byte budget (hlsConfig in web/js/player.js) sits above it.
	segmentWait = 30 * time.Second
)

var (
	ErrSegmentTimeout = errors.New("timed out waiting for segment")
	ErrSessionClosed  = errors.New("session closed")
	// ErrBatchStuck means a stopped ffmpeg outlived SIGKILL (a process stuck
	// in uninterruptible I/O on a stalled mount). Nothing new may start in
	// the session dir until it exits, or its exit cleanup would delete the
	// new batch's files; the request fails and the player's retry tries again.
	ErrBatchStuck = errors.New("previous ffmpeg batch has not exited")
)

// Session represents one stream open's transcode state. With VOD-style playlists,
// the session is mostly metadata: input path, total duration, current ffmpeg
// batch (if any), and a tmp dir of cached segments.
type Session struct {
	ID        string
	Input     string  // absolute source path
	Duration  float64 // seconds
	MaxHeight int
	AudioIdx  int // audio-stream-relative index; ffprobe picks English when present
	Dir       string

	// Origin is the source's container start time; see transcode.BatchSpec.
	// Duration, Boundaries and every playlist position are measured from it.
	Origin float64
	// Deinterlace, ToneMap and Burn apply to encode mode; see
	// transcode.BatchSpec.
	Deinterlace bool
	Rotated     bool
	ToneMap     string
	Burn        *transcode.BurnIn

	// CopyVideo enables remux mode: segments are stream-copied and split on
	// source keyframes, so Boundaries (NumSegments+1 ascending times, first 0,
	// last Duration) replaces the uniform SegDuration grid. Boundaries nil =
	// uniform grid (encode mode).
	CopyVideo  bool
	CopyAudio  bool
	Boundaries []float64

	mu sync.Mutex
	// HW is the GPU encode batches run on, nil for software. Set at
	// construction and cleared, under mu, by the first batch to fail on it.
	HW    *transcode.Hardware
	batch *transcode.Batch
	// retiring is the batch startBatchAt is stopping, from the moment it stops
	// being s.batch until its ffmpeg has exited and cleaned up. Files in its
	// range are not trustworthy meanwhile (see transcode.Batch.Stopping), and
	// without this field a request arriving in that window would see no batch
	// at all and serve whatever half-written segment it found.
	retiring   *transcode.Batch
	closed     bool
	lastAccess time.Time

	// startMu serializes batch replacement (stop → plan → evict/clear/install
	// → spawn). Without it, two concurrent EnsureSegment calls that both
	// decide "need a new batch" while mu is released around the probes can
	// end up with two live ffmpeg processes writing the same segment paths —
	// in remux mode (in-place writes) that corrupts segments and fools the
	// successor-exists completeness check.
	startMu sync.Mutex
}

// segStart returns the source time at which segment i begins. i may equal
// NumSegments(), in which case the video duration is returned.
func (s *Session) segStart(i int) float64 {
	if s.Boundaries != nil {
		return s.Boundaries[i]
	}
	if t := float64(i) * SegDuration; t < s.Duration {
		return t
	}
	return s.Duration
}

// Touch marks the session as recently used so the idle reaper skips it.
// Called for every HLS request (playlist included), which lets the player
// keep a paused session alive with periodic playlist fetches.
func (s *Session) Touch() {
	s.mu.Lock()
	s.lastAccess = time.Now()
	s.mu.Unlock()
}

// NumSegments is the total segment count for the VOD playlist.
func (s *Session) NumSegments() int {
	if s.Boundaries != nil {
		return len(s.Boundaries) - 1
	}
	if s.Duration <= 0 {
		return 0
	}
	n := int(s.Duration / SegDuration)
	if float64(n)*SegDuration < s.Duration {
		n++
	}
	return n
}

// PlaylistText renders a complete VOD m3u8 covering the entire video. The
// client immediately knows total duration and can scrub anywhere; segment
// requests trigger on-demand transcoding.
func (s *Session) PlaylistText() string {
	n := s.NumSegments()
	maxDur := 0.0
	for i := 0; i < n; i++ {
		if d := s.segStart(i+1) - s.segStart(i); d > maxDur {
			maxDur = d
		}
	}
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:3\n")
	b.WriteString(fmt.Sprintf("#EXT-X-TARGETDURATION:%d\n", int(maxDur)+1))
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "#EXTINF:%.3f,\n%s\n", s.segStart(i+1)-s.segStart(i), transcode.SegName(i))
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

// EnsureSegment returns seg_<n>.ts opened for reading, transcoding it (and the
// next ~BatchSize segments) on demand if not already cached. Blocks until the
// requested file is complete, the deadline passes, or ctx is cancelled. The
// caller must close the file.
//
// The file is opened under s.mu, in the same critical section that judged it
// complete. Another request's batch start can evict the name or (remux) clear
// it and rewrite it in place at any moment after the lock is released, and an
// open descriptor survives both; a path handed back instead left a gap in which
// the caller could open a truncated file.
//
// Players don't request segments strictly in order — hls.js backtracks to
// n-1 after seeks and may pipeline n+1 — so concurrent requests can replace
// the session's batch out from under each other (a request for n-1 stops a
// batch that just started at n). Each waiter therefore loops: whenever the
// batch it was watching exits or goes away, it re-evaluates the session state
// under the lock instead of failing, because the replacement batch usually
// covers its segment too. The completeness decision is made only there, against
// the session's current and retiring batches, never against a stale one.
//
// ctx is the client request's context. A waiter whose client has gone away
// (hls.js aborts in-flight segment loads on seeks and timeouts) must never
// spawn a batch — it would stop the batch a live request is waiting on, and
// the two would kill each other's ffmpeg until the deadline.
func (s *Session) EnsureSegment(ctx context.Context, n int) (*os.File, error) {
	if n < 0 || n >= s.NumSegments() {
		return nil, fmt.Errorf("segment %d out of range", n)
	}
	deadline := time.Now().Add(segmentWait)

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil, ErrSessionClosed
		}
		s.lastAccess = time.Now()
		b := s.batch
		// Read before the completeness check, not after: a batch finishing in
		// between would otherwise read as "exited without n" when its exit is
		// exactly what just completed n (a remux batch's last segment).
		finished := b != nil && b.Finished()
		if segmentComplete(s.Dir, n, b, s.retiring) {
			// Eviction and clearing run under s.mu too, so the file judged
			// complete is the file opened.
			f, err := os.Open(segPath(s.Dir, n))
			s.mu.Unlock()
			return f, err
		}
		if b != nil && b.Contains(n) {
			if finished {
				// The session's own batch covered n and had already exited
				// (cleanup included) when n was found missing: ffmpeg gave up
				// before reaching it, or n was the cut-short segment its exit
				// cleanup removed. One batch started exactly at n is worth a
				// try; if that one fails too, so does the request — which
				// bounds the retries to one spawn per failing segment.
				//
				// A GPU batch gets one more, in software; see dropHardware.
				if !s.dropHardware(b, n) && b.StartSeg == n {
					s.mu.Unlock()
					return nil, fmt.Errorf("ffmpeg exited without producing %s", transcode.SegName(n))
				}
				s.batch = nil // no process left to stop
				s.mu.Unlock()
				continue
			}
			s.mu.Unlock()
			// Being produced by the active batch: wait, then re-check here.
			if err := waitForSegment(ctx, s.Dir, n, b, time.Until(deadline)); err != nil {
				return nil, err
			}
			continue
		}
		s.mu.Unlock()
		if time.Now().After(deadline) {
			return nil, ErrSegmentTimeout
		}

		// No batch covers n: replace the session's batch with one that does,
		// then loop around to the wait branch above.
		if err := s.startBatchAt(ctx, n); err != nil && !errors.Is(err, errRetry) {
			return nil, err
		}
	}
}

// dropHardware moves the session to the software encoder when finished batch b,
// which should have produced segment n, was lost to the GPU: a picture size its
// encoder refuses, a codec its driver chokes on, too many encodes at once. What
// a test encode at startup can't know. It reports whether it did. Caller holds
// s.mu.
//
// For good, not for one batch: whatever it was will most likely happen again,
// and every attempt delays the segment someone is waiting for.
func (s *Session) dropHardware(b *transcode.Batch, n int) bool {
	if s.HW == nil || !b.Hardware || (!b.Failed() && b.StartSeg != n) {
		return false
	}
	log.Printf("[session %s] %s encode failed, continuing in software", s.ID, s.HW.Name())
	s.HW = nil
	return true
}

// errRetry means "nothing to do, re-evaluate": another request installed a
// batch covering the segment while this one waited for startMu. It is not a
// failure and never reaches a client.
var errRetry = errors.New("retry")

// startBatchAt makes a batch starting at segment n the session's current batch:
// stop the previous one, plan the new one, evict cache outside the new window,
// install it, spawn its ffmpeg.
//
// startMu makes that whole sequence atomic with respect to other spawners, so
// the session can never have two live ffmpegs writing the same dir — in remux
// mode (in-place writes) that would corrupt segments and fool the
// successor-exists completeness check.
func (s *Session) startBatchAt(ctx context.Context, n int) error {
	s.startMu.Lock()
	defer s.startMu.Unlock()

	// The world may have changed while we waited for startMu — another request
	// may have installed a batch that covers n, or the session may have been
	// closed. Re-evaluate before touching anything.
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrSessionClosed
	}
	prev := s.batch
	if segmentComplete(s.Dir, n, prev, s.retiring) || (prev != nil && prev.Contains(n)) {
		s.mu.Unlock()
		return errRetry
	}
	if s.retiring != nil {
		// Only possible when an earlier stop gave up on a process that
		// wouldn't die; see ErrBatchStuck.
		s.mu.Unlock()
		return ErrBatchStuck
	}
	if err := ctx.Err(); err != nil {
		// Client gone — don't spawn a batch nobody will consume. It would stop
		// the batch a live request is waiting on, and the two would kill each
		// other's ffmpeg until the deadline. Checked before prev is detached:
		// bailing out after that would orphan a live ffmpeg that nothing
		// stops, and the next spawn would run a second one into the same dir.
		s.mu.Unlock()
		return err
	}
	s.batch, s.retiring = nil, prev
	s.mu.Unlock()

	if prev != nil {
		prev.Stop()
		if !prev.Finished() {
			// Stop's grace periods ran out with ffmpeg still alive. Keep it
			// retiring — its files stay untrusted and no new batch may start
			// beside it — until it does exit.
			go func() {
				<-prev.Done()
				s.mu.Lock()
				if s.retiring == prev {
					s.retiring = nil
				}
				s.mu.Unlock()
			}()
			return ErrBatchStuck
		}
		s.mu.Lock()
		s.retiring = nil
		s.mu.Unlock()
	}
	if err := ctx.Err(); err != nil {
		// Checked again now that prev is gone: stopping it can take the best
		// part of a second, and a client that left meanwhile shouldn't start
		// a batch. Nothing is orphaned by bailing out here.
		return err
	}

	spec := s.batchSpecFor(n)
	started := time.Now()
	// Plans the seek, which probes the source: slow, so outside s.mu.
	nb, err := transcode.NewBatch(spec)
	if err != nil {
		return err
	}

	// Evict, clear and install under s.mu, before ffmpeg starts: from here on
	// the completeness check sees the new batch, so no file it writes is ever
	// judged without it. Evicting and clearing in the same critical section
	// keeps EnsureSegment, which opens segments under s.mu, from opening a
	// name that is about to be rewritten in place.
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrSessionClosed
	}
	s.evictOutsideWindow(n)
	if s.CopyVideo {
		// The segment muxer writes in place. Leftover files inside the new
		// range (from a stopped earlier batch) would defeat the
		// successor-exists completeness check, so clear them; the batch
		// regenerates them anyway.
		for i := n; i < n+spec.Count; i++ {
			_ = os.Remove(segPath(s.Dir, i))
		}
	}
	s.batch = nb
	s.lastAccess = time.Now()
	s.mu.Unlock()

	if err := nb.Start(); err != nil {
		// Start closed nb's Done, so waiters already treat it as finished.
		s.mu.Lock()
		if s.batch == nb {
			s.batch = nil
		}
		s.mu.Unlock()
		return err
	}
	log.Printf("[session %s] batch seg %d..%d from %.2fs (spawned in %s)", s.ID,
		spec.StartSeg, spec.StartSeg+spec.Count-1, spec.StartSec, time.Since(started).Round(time.Millisecond))
	return nil
}

// batchSpecFor describes the batch that should produce segment n: BatchSize
// segments forward, clamped to the end of the video, with the interior segment
// boundaries as explicit split times in remux mode.
//
// Everything it reads is fixed at session construction, except HW.
func (s *Session) batchSpecFor(n int) transcode.BatchSpec {
	count := BatchSize
	if n+count > s.NumSegments() {
		count = s.NumSegments() - n
	}
	var splits []float64
	if s.Boundaries != nil {
		for i := n + 1; i < n+count; i++ {
			splits = append(splits, s.Boundaries[i])
		}
	}
	s.mu.Lock()
	hw := s.HW
	s.mu.Unlock()
	return transcode.BatchSpec{
		HW:          hw,
		Input:       s.Input,
		Dir:         s.Dir,
		StartSeg:    n,
		Count:       count,
		StartSec:    s.segStart(n),
		DurSec:      s.segStart(n+count) - s.segStart(n),
		SegDur:      SegDuration,
		MaxHeight:   s.MaxHeight,
		AudioIdx:    s.AudioIdx,
		Origin:      s.Origin,
		Deinterlace: s.Deinterlace,
		Rotated:     s.Rotated,
		ToneMap:     s.ToneMap,
		Burn:        s.Burn,
		CopyVideo:   s.CopyVideo,
		CopyAudio:   s.CopyAudio,
		SplitTimes:  splits,
	}
}

func segPath(dir string, n int) string {
	return filepath.Join(dir, transcode.SegName(n))
}

// segmentComplete reports whether seg_<n>.ts exists and is fully written,
// given every batch that may still be writing it: the session's current batch
// and, while one is being stopped, the retiring one. Nil batches are skipped.
func segmentComplete(dir string, n int, batches ...*transcode.Batch) bool {
	st, err := os.Stat(segPath(dir, n))
	if err != nil || st.Size() == 0 {
		return false
	}
	for _, b := range batches {
		if mayBeWriting(dir, n, b) {
			return false
		}
	}
	return true
}

// mayBeWriting reports whether batch b may still be writing segment n, so a
// file present under that name can't be trusted yet.
//
// Files from encode batches appear atomically (hls muxer temp_file rename), so
// presence means complete. A sequential (remux) batch writes in place: while it
// is alive and n is in its range, the file is only complete once its successor
// has been opened. A batch being stopped is trusted for nothing in its range
// until it has exited, since both muxers can leave a cut-short final segment
// that exit cleanup then removes. Once a batch has exited, every file it left
// behind is complete.
func mayBeWriting(dir string, n int, b *transcode.Batch) bool {
	if b == nil || !b.Contains(n) || b.Finished() {
		return false
	}
	if b.Stopping() {
		return true
	}
	if !b.Sequential {
		return false
	}
	if b.Contains(n + 1) {
		// A remux batch clears its range before starting, so a successor file
		// can only have been written — sequentially, after closing n — by
		// this batch.
		_, err := os.Stat(segPath(dir, n+1))
		return err != nil
	}
	// n is the batch's last segment — only process exit guarantees a flush.
	return true
}

// evictOutsideWindow deletes cached .ts files outside [n-WindowBack, n+WindowAhead].
// Bounds tmpfs RAM usage to ~1 batch's worth of segments per session. Caller
// holds s.mu (see startBatchAt).
func (s *Session) evictOutsideWindow(n int) {
	lo := n - WindowBack
	hi := n + WindowAhead
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		idx, ok := transcode.ParseSegName(e.Name())
		if !ok {
			continue
		}
		if idx < lo || idx > hi {
			_ = os.Remove(filepath.Join(s.Dir, e.Name()))
		}
	}
}

// waitForSegment polls until segment n looks complete as far as batch b is
// concerned, or b exits. Either way it returns nil and the caller re-evaluates
// under the session lock: that is where completeness is decided, against the
// session's current state rather than a batch that may have been replaced
// meanwhile. The errors are the two that end the wait for good — the client
// going away (ctx) and the deadline.
func waitForSegment(ctx context.Context, dir string, n int, b *transcode.Batch, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for !segmentComplete(dir, n, b) {
		select {
		case <-t.C:
		case <-b.Done():
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return ErrSegmentTimeout
		}
	}
	return nil
}

// ---------- Manager ----------

type Manager struct {
	mu       sync.Mutex
	sessions map[string]*Session
	closed   bool // CloseAll has run; Add refuses
	stop     chan struct{}
	wg       sync.WaitGroup
}

// ErrManagerClosed is Add's answer once CloseAll has run: an open still in
// flight during shutdown must not register a session nothing would close.
var ErrManagerClosed = errors.New("server shutting down")

func NewManager() *Manager {
	return &Manager{
		sessions: map[string]*Session{},
		stop:     make(chan struct{}),
	}
}

// Add registers s under a fresh random ID, which it also stores in s.ID and
// returns. Every stream open is a session of its own: nothing else identifies
// it — no cookie — so the unguessable ID is also the only permission to fetch
// from or close it. (Sessions used to be keyed by one cookie per browser, and
// two tabs replaced each other's session on every open.)
func (m *Manager) Add(s *Session) (string, error) {
	var buf [16]byte
	_, _ = rand.Read(buf[:]) // never fails; see crypto/rand.Read
	s.ID = hex.EncodeToString(buf[:])
	s.lastAccess = time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return "", ErrManagerClosed
	}
	m.sessions[s.ID] = s
	return s.ID, nil
}

func (m *Manager) Get(sid string) (*Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sid]
	return s, ok
}

// Close shuts down the session under sid, reporting whether there was one.
func (m *Manager) Close(sid string) bool {
	m.mu.Lock()
	s, ok := m.sessions[sid]
	delete(m.sessions, sid)
	m.mu.Unlock()
	if ok {
		s.shutdown()
	}
	return ok
}

func (m *Manager) CloseAll() {
	close(m.stop)
	m.wg.Wait()
	m.mu.Lock()
	all := m.sessions
	m.sessions = map[string]*Session{}
	m.closed = true
	m.mu.Unlock()
	for _, s := range all {
		if s != nil {
			s.shutdown()
		}
	}
}

// StartReaper kills sessions whose last access was more than IdleTimeout ago.
// Safety net for browsers that close without firing /api/stream/close.
func (m *Manager) StartReaper() {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		t := time.NewTicker(reapTick)
		defer t.Stop()
		for {
			select {
			case <-m.stop:
				return
			case <-t.C:
				m.reapIdle()
			}
		}
	}()
}

func (m *Manager) reapIdle() {
	cutoff := time.Now().Add(-IdleTimeout)
	var stale []*Session
	m.mu.Lock()
	for sid, s := range m.sessions {
		s.mu.Lock()
		idle := s.lastAccess.Before(cutoff)
		s.mu.Unlock()
		if idle {
			delete(m.sessions, sid)
			stale = append(stale, s)
		}
	}
	m.mu.Unlock()
	for _, s := range stale {
		log.Printf("[session %s] reaped idle (>%s) dir=%s", s.ID, IdleTimeout, s.Dir)
		s.shutdown()
	}
}

// shutdown stops any active ffmpeg batch and removes the session's tmp dir.
// Taking startMu first waits out any in-flight batch spawn, so no ffmpeg can
// be started into the dir after it is removed; the closed flag makes every
// later EnsureSegment call fail fast.
func (s *Session) shutdown() {
	s.startMu.Lock()
	s.mu.Lock()
	s.closed = true
	b := s.batch
	s.batch = nil
	s.mu.Unlock()
	s.startMu.Unlock()
	if b != nil {
		b.Stop()
	}
	if s.Dir != "" {
		if err := os.RemoveAll(s.Dir); err != nil {
			log.Printf("session cleanup: %v", err)
		}
	}
}

// Temp-dir prefixes this process owns and normally removes itself. The
// creators live in internal/api, but the startup janitor below is the reason
// they have to be named at all, so the constants live with it — create the
// dirs through MkdirTemp below rather than repeating the literal, or a rename
// silently orphans the dirs instead of failing to compile.
const (
	SessTempPrefix  = "mediaplayer-sess-"  // per-session HLS segment dir
	SheetTempPrefix = "mediaplayer-sheet-" // per-/api/sheet-request frame scratch
	ThumbTempPrefix = "mediaplayer-thumb-" // one preview generation's scratch
)

// staleTempPrefixes is what CleanStaleTempDirs matches. The stable preview
// cache is deliberately absent — it is meant to survive restarts.
var staleTempPrefixes = []string{SessTempPrefix, SheetTempPrefix, ThumbTempPrefix}

// MkdirTemp creates a scratch dir under os.TempDir named
// <prefix><pid>-<random>, prefix being one of the constants above.
//
// The pid is what lets the janitor tell a crashed run's leftovers from the
// dirs of another instance that is still serving. Without it, starting a
// second server on the machine — the e2e harness, a scratch-config run to
// test a streaming change — deleted the segment dirs out from under whatever
// the first one was playing.
func MkdirTemp(prefix string) (string, error) {
	return os.MkdirTemp("", prefix+strconv.Itoa(os.Getpid())+"-")
}

// tempDirOwner reports whether name is one of this program's scratch dirs and,
// if so, the pid that created it — 0 for a name without one (made before the
// dirs carried a pid), which has nobody left to ask and counts as stale.
func tempDirOwner(name string) (pid int, ours bool) {
	for _, p := range staleTempPrefixes {
		rest, ok := strings.CutPrefix(name, p)
		if !ok {
			continue
		}
		if owner, _, found := strings.Cut(rest, "-"); found {
			if n, err := strconv.Atoi(owner); err == nil && n > 0 {
				return n, true
			}
		}
		return 0, true
	}
	return 0, false
}

// processAlive reports whether pid names a running process. EPERM counts: the
// process exists, it just isn't ours to signal.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// CleanStaleTempDirs removes leftovers matching staleTempPrefixes from previous
// runs (e.g. after a crash or kill -9 of the server itself).
// Call once at startup, before anything creates a scratch dir.
func CleanStaleTempDirs() {
	cleanStaleTempDirs(os.TempDir(), os.Getpid(), processAlive)
}

// cleanStaleTempDirs is CleanStaleTempDirs with its inputs named, so a test
// can run it against a scratch root and a fake process table.
//
// A dir is stale when the process that made it is gone — or is this one: the
// TUI's restart re-execs under the same pid, and at startup nothing of ours
// can be in use yet. A dir whose pid has since been reused by an unrelated
// process is spared until that process exits too; the cost is a few MB sitting
// in the temp dir for a while, against deleting a live server's segments.
func cleanStaleTempDirs(root string, self int, alive func(pid int) bool) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		owner, ours := tempDirOwner(e.Name())
		if !ours || (owner != 0 && owner != self && alive(owner)) {
			continue
		}
		full := filepath.Join(root, e.Name())
		if err := os.RemoveAll(full); err != nil {
			log.Printf("stale cleanup: %v", err)
		} else {
			log.Printf("removed stale temp dir: %s", full)
		}
	}
}
