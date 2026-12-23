package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// site is a pretend website whose bad habits can be switched on.
type site struct {
	*httptest.Server
	mu       sync.Mutex
	data     []byte
	etag     string
	noRange  bool
	noSize   bool
	maxConns int32         // more than this get a 503
	dropAt   int           // cut each response after this many bytes
	delay    time.Duration // per 32 KB
	status   int
	headers  map[string]string
	open     atomic.Int32
	peak     atomic.Int32
	served   atomic.Int64
}

func newSite(t *testing.T, size int) *site {
	s := &site{data: make([]byte, size), etag: `"v1"`, headers: map[string]string{}}
	rand.New(rand.NewSource(1)).Read(s.data)
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *site) set(fn func()) { s.mu.Lock(); fn(); s.mu.Unlock() }

func (s *site) serve(w http.ResponseWriter, r *http.Request) {
	n := s.open.Add(1)
	defer s.open.Add(-1)
	for p := s.peak.Load(); n > p && !s.peak.CompareAndSwap(p, n); p = s.peak.Load() {
	}
	s.mu.Lock()
	data, etag, noRange, noSize, maxConns, dropAt, delay, status := s.data, s.etag, s.noRange, s.noSize, s.maxConns, s.dropAt, s.delay, s.status
	for k, v := range s.headers {
		w.Header().Set(k, v)
	}
	s.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	if maxConns > 0 && n > maxConns {
		w.WriteHeader(503)
		return
	}
	w.Header().Set("ETag", etag)
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	body, code := data, 200
	if rng := r.Header.Get("Range"); rng != "" && !noRange {
		var a, b int
		fmt.Sscanf(rng, "bytes=%d-%d", &a, &b)
		if a >= len(data) {
			w.WriteHeader(416)
			return
		}
		b = min(b, len(data)-1)
		body, code = data[a:b+1], 206
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, b, len(data)))
	}
	if !noSize {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	}
	w.WriteHeader(code)
	sent := 0
	for len(body) > 0 {
		c := min(32<<10, len(body))
		if dropAt > 0 && sent+c > dropAt {
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		if _, err := w.Write(body[:c]); err != nil {
			return
		}
		w.(http.Flusher).Flush()
		s.served.Add(int64(c))
		sent += c
		body = body[c:]
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
	}
}

func newTestManager(t *testing.T, data, folder string) *Manager {
	t.Helper()
	m, err := NewManager(data)
	if err != nil {
		t.Fatal(err)
	}
	m.settings.Folder = folder
	m.retryDelay = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(m.Close)
	return m
}

func add(t *testing.T, m *Manager, r AddRequest) string {
	t.Helper()
	id, err := m.Add(r)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func view(m *Manager, id string) View {
	for _, v := range m.View().Downloads {
		if v.ID == id {
			return v
		}
	}
	return View{}
}

func until(t *testing.T, what string, fn func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if fn() {
			return
		}
	}
	t.Fatalf("timed out waiting for: %s", what)
}

func waitStatus(t *testing.T, m *Manager, id, status string) View {
	t.Helper()
	until(t, status, func() bool {
		v := view(m, id)
		if status != Failed && v.Status == Failed {
			t.Fatalf("failed: %s", v.Error)
		}
		return v.Status == status && !v.Running
	})
	return view(m, id)
}

func checkFile(t *testing.T, v View, want []byte) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(v.Dir, v.Name))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("file differs from the original (%d bytes, want %d)", len(got), len(want))
	}
	if exists(filepath.Join(v.Dir, v.Name+".part")) {
		t.Fatal(".part file left behind")
	}
}

func TestUsesSeveralConnections(t *testing.T) {
	s := newSite(t, 12<<20)
	s.delay = 2 * time.Millisecond
	m := newTestManager(t, t.TempDir(), t.TempDir())
	id := add(t, m, AddRequest{URL: s.URL + "/movie.mkv"})
	v := waitStatus(t, m, id, Completed)
	checkFile(t, v, s.data)
	if filepath.Base(v.Dir) != "Video" {
		t.Errorf("went to %s, want the Video folder", v.Dir)
	}
	if p := s.peak.Load(); p < 6 {
		t.Errorf("only %d connections at once", p)
	}
}

func TestSizesAroundTheEdges(t *testing.T) {
	for _, n := range []int{0, 1, bufSize, 2*minSplit - 1, 2 * minSplit, 2*minSplit + 1} {
		s := newSite(t, n)
		m := newTestManager(t, t.TempDir(), t.TempDir())
		checkFile(t, waitStatus(t, m, add(t, m, AddRequest{URL: s.URL + "/a.bin"}), Completed), s.data)
	}
}

func TestSurvivesDroppedConnections(t *testing.T) {
	s := newSite(t, 6<<20)
	s.dropAt = 200 << 10
	m := newTestManager(t, t.TempDir(), t.TempDir())
	checkFile(t, waitStatus(t, m, add(t, m, AddRequest{URL: s.URL + "/a.zip"}), Completed), s.data)
}

func TestStalledConnectionIsReplaced(t *testing.T) {
	data := bytes.Repeat([]byte("abcdefgh"), 32<<10)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 2 { // the first real piece hangs halfway
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(data)-1, len(data)))
			w.WriteHeader(206)
			w.Write(data[:1000])
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		http.ServeContent(w, r, "a.bin", time.Time{}, bytes.NewReader(data))
	}))
	defer srv.Close()
	m := newTestManager(t, t.TempDir(), t.TempDir())
	m.stallAfter = 100 * time.Millisecond
	checkFile(t, waitStatus(t, m, add(t, m, AddRequest{URL: srv.URL + "/a.bin"}), Completed), data)
}

func TestPauseAndResumeKeepsProgress(t *testing.T) {
	s := newSite(t, 8<<20)
	s.delay = 5 * time.Millisecond
	m := newTestManager(t, t.TempDir(), t.TempDir())
	id := add(t, m, AddRequest{URL: s.URL + "/a.mp4"})
	for range 3 {
		before := view(m, id).Done
		until(t, "progress", func() bool { return view(m, id).Done > before+(1<<20) })
		m.Do(id, "pause", "")
		m.Do(id, "resume", "") // straight away, while the old run is stopping
	}
	s.set(func() { s.delay = 0 })
	checkFile(t, waitStatus(t, m, id, Completed), s.data)
	if extra := s.served.Load() - int64(len(s.data)); extra > 6<<20 {
		t.Errorf("downloaded %d bytes twice", extra)
	}
}

func TestContinuesAfterClosing(t *testing.T) {
	s := newSite(t, 8<<20)
	s.delay = 5 * time.Millisecond
	data, folder := t.TempDir(), t.TempDir()
	m := newTestManager(t, data, folder)
	id := add(t, m, AddRequest{URL: s.URL + "/a.mp4", Cookie: "k=v"})
	until(t, "progress", func() bool { return view(m, id).Done > 3<<20 })
	m.Close()
	s.set(func() { s.delay = 0 })
	s.served.Store(0)
	m = newTestManager(t, data, folder)
	m.Start()
	checkFile(t, waitStatus(t, m, id, Completed), s.data)
	if s.served.Load() > 6<<20 {
		t.Errorf("started again instead of continuing: %d bytes", s.served.Load())
	}
	if b, _ := os.ReadFile(filepath.Join(data, "state.json")); strings.Contains(string(b), "k=v") {
		t.Error("cookie kept after finishing")
	}
}

// After a power cut the saved list is older than the file. Bytes written
// since the last checkpoint must be fetched again, not trusted.
func TestContinuesAfterPowerCut(t *testing.T) {
	s := newSite(t, 8<<20)
	s.delay = 5 * time.Millisecond
	data, folder := t.TempDir(), t.TempDir()
	m := newTestManager(t, data, folder)
	id := add(t, m, AddRequest{URL: s.URL + "/a.mp4"})
	until(t, "progress", func() bool { return view(m, id).Done > 2<<20 })
	m.checkpoint()
	saved, _ := os.ReadFile(filepath.Join(data, "state.json"))
	until(t, "more progress", func() bool { return view(m, id).Done > 4<<20 })
	m.Close()

	var st savedState
	if err := json.Unmarshal(saved, &st); err != nil {
		t.Fatal(err)
	}
	d := st.Downloads[0]
	f, _ := os.OpenFile(d.partPath(), os.O_RDWR, 0)
	for _, seg := range d.Segments { // wreck everything not vouched for
		f.WriteAt(make([]byte, seg.left()), seg.pos())
	}
	f.Close()
	data2 := t.TempDir()
	os.WriteFile(filepath.Join(data2, "state.json"), saved, 0o600)
	s.set(func() { s.delay = 0 })
	m = newTestManager(t, data2, folder)
	m.Start()
	checkFile(t, waitStatus(t, m, id, Completed), s.data)
}

func TestServerThatLimitsConnections(t *testing.T) {
	s := newSite(t, 6<<20)
	s.maxConns, s.delay = 2, time.Millisecond
	m := newTestManager(t, t.TempDir(), t.TempDir())
	checkFile(t, waitStatus(t, m, add(t, m, AddRequest{URL: s.URL + "/a.iso"}), Completed), s.data)
}

func TestServerWithoutResume(t *testing.T) {
	for _, noSize := range []bool{false, true} {
		s := newSite(t, 3<<20)
		s.noRange, s.noSize = true, noSize
		m := newTestManager(t, t.TempDir(), t.TempDir())
		v := waitStatus(t, m, add(t, m, AddRequest{URL: s.URL + "/a.pdf"}), Completed)
		checkFile(t, v, s.data)
		if v.Resumable || v.Size != int64(len(s.data)) {
			t.Errorf("resumable=%v size=%d", v.Resumable, v.Size)
		}
	}
}

func TestCutShortWithoutResumeIsNotCalledFinished(t *testing.T) {
	s := newSite(t, 3<<20)
	s.noRange, s.dropAt = true, 1<<20
	m := newTestManager(t, t.TempDir(), t.TempDir())
	m.maxAttempts = 3
	if v := waitStatus(t, m, add(t, m, AddRequest{URL: s.URL + "/a.pdf"}), Failed); v.ErrorKind != "network" {
		t.Errorf("kind %q", v.ErrorKind)
	}
}

func TestExpiredLinkThenNewLink(t *testing.T) {
	s := newSite(t, 8<<20)
	s.delay = 5 * time.Millisecond
	m := newTestManager(t, t.TempDir(), t.TempDir())
	id := add(t, m, AddRequest{URL: s.URL + "/old/a.mp4"})
	until(t, "progress", func() bool { return view(m, id).Done > 3<<20 })
	m.Do(id, "pause", "")
	waitStatus(t, m, id, Paused)
	s.set(func() { s.status = 403 })
	m.Do(id, "resume", "")
	if v := waitStatus(t, m, id, Failed); v.ErrorKind != "link" {
		t.Fatalf("kind %q", v.ErrorKind)
	}
	s.set(func() { s.status, s.delay = 0, 0 })
	s.served.Store(0)
	if err := m.Do(id, "relink", s.URL+"/new/a.mp4"); err != nil {
		t.Fatal(err)
	}
	checkFile(t, waitStatus(t, m, id, Completed), s.data)
	if s.served.Load() > 6<<20 {
		t.Error("new link started from zero")
	}
}

func TestChangedFileIsNotStitchedTogether(t *testing.T) {
	s := newSite(t, 8<<20)
	s.delay = 5 * time.Millisecond
	m := newTestManager(t, t.TempDir(), t.TempDir())
	id := add(t, m, AddRequest{URL: s.URL + "/a.mp4"})
	until(t, "progress", func() bool { return view(m, id).Done > 2<<20 })
	m.Do(id, "pause", "")
	waitStatus(t, m, id, Paused)
	s.set(func() { s.data = bytes.Repeat([]byte{7}, 8<<20); s.etag = `"v2"`; s.delay = 0 })
	m.Do(id, "resume", "")
	if v := waitStatus(t, m, id, Failed); v.ErrorKind != "changed" {
		t.Fatalf("kind %q", v.ErrorKind)
	}
	m.Do(id, "restart", "")
	checkFile(t, waitStatus(t, m, id, Completed), s.data)
}

func TestWebPageIsNotSavedAsAMovie(t *testing.T) {
	s := newSite(t, 5000)
	s.headers["Content-Type"] = "text/html; charset=utf-8"
	m := newTestManager(t, t.TempDir(), t.TempDir())
	id := add(t, m, AddRequest{URL: s.URL + "/watch/movie"})
	if v := waitStatus(t, m, id, Failed); v.ErrorKind != "webpage" {
		t.Fatalf("kind %q", v.ErrorKind)
	}
	if _, err := m.AddChecked(context.Background(), AddRequest{URL: s.URL + "/watch/other"}); err == nil {
		t.Error("add-on hand-over accepted a web page")
	}
	m.Do(id, "allowpage", "")
	if v := waitStatus(t, m, id, Completed); v.Name != "movie.html" {
		t.Errorf("name %q", v.Name)
	}
}

func TestRemoveClearsPartialFile(t *testing.T) {
	s := newSite(t, 8<<20)
	s.delay = 5 * time.Millisecond
	folder := t.TempDir()
	m := newTestManager(t, t.TempDir(), folder)
	id := add(t, m, AddRequest{URL: s.URL + "/a.mp4"})
	until(t, "progress", func() bool { return view(m, id).Done > 0 })
	part := filepath.Join(folder, "Video", "a.mp4.part")
	if !exists(part) {
		t.Fatal("no partial file")
	}
	m.Do(id, "remove", "")
	until(t, "partial file gone", func() bool { return !exists(part) })
}

func TestQueueAndSameNames(t *testing.T) {
	s := newSite(t, 1<<20)
	s.delay = time.Millisecond
	m := newTestManager(t, t.TempDir(), t.TempDir())
	m.settings.MaxActive = 2
	var ids []string
	for i := range 5 {
		ids = append(ids, add(t, m, AddRequest{URL: fmt.Sprintf("%s/%d/a.mp3", s.URL, i)}))
	}
	if _, err := m.Add(AddRequest{URL: s.URL + "/4/a.mp3"}); err == nil {
		t.Error("same link accepted twice")
	}
	names := map[string]bool{}
	until(t, "all finished", func() bool {
		running, done := 0, 0
		for _, v := range m.View().Downloads {
			if v.Running {
				running++
			}
			if v.Status == Completed {
				done++
			}
		}
		if running > 2 {
			t.Fatalf("%d at once", running)
		}
		return done == 5
	})
	for _, id := range ids {
		v := view(m, id)
		checkFile(t, v, s.data)
		names[v.Name] = true
	}
	if len(names) != 5 {
		t.Errorf("names clash: %v", names)
	}
}

func TestSpeedLimit(t *testing.T) {
	s := newSite(t, 1<<20)
	m := newTestManager(t, t.TempDir(), t.TempDir())
	m.limiter.set(1 << 20)
	began := time.Now()
	waitStatus(t, m, add(t, m, AddRequest{URL: s.URL + "/a.bin"}), Completed)
	if took := time.Since(began); took < 800*time.Millisecond || took > 3*time.Second {
		t.Errorf("1 MB at 1 MB/s took %v", took)
	}
}

func TestSchedule(t *testing.T) {
	m := newTestManager(t, t.TempDir(), t.TempDir())
	at := func(s string) { m.now = func() time.Time { v, _ := time.Parse("15:04", s); return v } }
	m.settings.ScheduleOn = true
	for _, c := range []struct {
		from, to, now string
		want          bool
	}{
		{"00:00", "05:00", "00:00", true}, {"00:00", "05:00", "04:59", true}, {"00:00", "05:00", "05:00", false},
		{"23:00", "05:00", "23:30", true}, {"23:00", "05:00", "03:00", true}, {"23:00", "05:00", "12:00", false},
	} {
		m.settings.ScheduleFrom, m.settings.ScheduleTo = c.from, c.to
		at(c.now)
		if m.allowedNow() != c.want {
			t.Errorf("%s-%s at %s: want %v", c.from, c.to, c.now, c.want)
		}
	}
	s := newSite(t, 1000)
	id := add(t, m, AddRequest{URL: s.URL + "/a.bin"})
	time.Sleep(50 * time.Millisecond)
	if v := view(m, id); v.Status != Queued {
		t.Fatalf("%s outside the schedule", v.Status)
	}
	at("02:00")
	m.schedule()
	waitStatus(t, m, id, Completed)
}

func TestNames(t *testing.T) {
	h := func(kv ...string) http.Header {
		out := http.Header{}
		for i := 0; i < len(kv); i += 2 {
			out.Set(kv[i], kv[i+1])
		}
		return out
	}
	for _, c := range []struct {
		wanted string
		h      http.Header
		url    string
		want   string
	}{
		{"", h(), "http://x/My%20Film.mkv?t=1", "My Film.mkv"},
		{"", h("Content-Disposition", `attachment; filename="a b.zip"`), "http://x/dl.php", "a b.zip"},
		{"", h("Content-Disposition", `attachment; filename*=UTF-8''%C3%A9t%C3%A9.mp4`), "http://x/dl", "été.mp4"},
		{"", h("Content-Disposition", `attachment; filename="../../evil.exe"`), "http://x/dl", "_.._evil.exe"},
		{"", h("Content-Disposition", `attachment; filename="..\..\evil.exe"`), "http://x/dl", "_.._evil.exe"},
		{"", h("Content-Type", "video/mp4"), "http://x/get.php?id=3", "get.mp4"},
		{"", h("Content-Type", "video/mp4"), "http://x/", "download.mp4"},
		{"Holiday", h("Content-Type", "video/mp4"), "http://x/9f3a", "Holiday.mp4"},
		{"Holiday", h("Content-Type", "application/octet-stream"), "http://x/a.mkv", "Holiday.mkv"},
		{"Dr. Strange 2.0", h("Content-Type", "video/mp4"), "http://x/a", "Dr. Strange 2.0.mp4"},
		{"", h(), "http://x/CON.txt", "_CON.txt"},
		{"", h(), "http://x/%2e%2e", "download"},
		{"", h(), "http://x/photo%E2%80%AEgpj.exe", "photogpj.exe"},
	} {
		if got := pickName(c.wanted, c.h, c.url); got != c.want {
			t.Errorf("%q %v %s: got %q, want %q", c.wanted, c.h, c.url, got, c.want)
		}
	}
	if n := cleanName(strings.Repeat("é", 300) + ".mp4"); len(n) > 180 || !strings.HasSuffix(n, "é.mp4") {
		t.Errorf("long name: %d %q", len(n), n)
	}
}

func TestOtherWebsitesCantControlIt(t *testing.T) {
	m := newTestManager(t, t.TempDir(), t.TempDir())
	h := newServer(m, "127.0.0.1:1234", func() {})
	call := func(path, host string, hdr map[string]string) int {
		r := httptest.NewRequest("POST", path, strings.NewReader(`{"url":"ftp://x"}`))
		r.Host = host
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for _, c := range []struct {
		path, host string
		hdr        map[string]string
		want       int
	}{
		{"/api/all", "127.0.0.1:1234", nil, 403},
		{"/api/all", "127.0.0.1:1234", map[string]string{"X-Token": "guess"}, 403},
		{"/ext/add", "127.0.0.1:1234", map[string]string{"Origin": "https://evil.example"}, 403},
		{"/ext/ping", "evil.example:1234", map[string]string{"Origin": "chrome-extension://abc"}, 403},
		{"/ext/ping", "127.0.0.1:1234", map[string]string{"Origin": "chrome-extension://abc"}, 200},
	} {
		if got := call(c.path, c.host, c.hdr); got != c.want {
			t.Errorf("%s %s %v: got %d, want %d", c.path, c.host, c.hdr, got, c.want)
		}
	}
}
