package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	Queued      = "queued"
	Downloading = "downloading"
	Paused      = "paused"
	Completed   = "completed"
	Failed      = "failed"
)

// Segment is one piece of a file, fetched over its own connection.
type Segment struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"` // last byte, inclusive; -1 when the size is unknown
	Done  int64 `json:"done"`
	busy  bool
}

func (s *Segment) pos() int64  { return s.Start + s.Done }
func (s *Segment) left() int64 { return s.End + 1 - s.pos() }

type Download struct {
	ID           string     `json:"id"`
	URL          string     `json:"url"`
	Name         string     `json:"name"`
	Wanted       string     `json:"wanted,omitempty"`
	Dir          string     `json:"dir"`
	Category     string     `json:"category"`
	Referrer     string     `json:"referrer,omitempty"`
	Cookie       string     `json:"cookie,omitempty"`
	UserAgent    string     `json:"userAgent,omitempty"`
	Size         int64      `json:"size"`
	Segments     []*Segment `json:"segments"`
	Status       string     `json:"status"`
	Error        string     `json:"error,omitempty"`
	ErrorKind    string     `json:"errorKind,omitempty"`
	Added        time.Time  `json:"added"`
	Finished     time.Time  `json:"finished"`
	ETag         string     `json:"etag,omitempty"`
	LastModified string     `json:"lastModified,omitempty"`
	Resumable    bool       `json:"resumable"`
	Probed       bool       `json:"probed"`
	AllowPage    bool       `json:"allowPage,omitempty"`

	running  bool
	removed  bool
	cancel   context.CancelFunc
	file     *os.File
	flushed  []*Segment // progress known to be safely on disk
	conns    int
	retrying int
	speed    float64
	lastDone int64
}

func (d *Download) done() (n int64) {
	for _, s := range d.Segments {
		n += s.Done
	}
	return
}

func (d *Download) path() string     { return filepath.Join(d.Dir, d.Name) }
func (d *Download) partPath() string { return d.path() + ".part" }

func copySegments(in []*Segment) []*Segment {
	out := make([]*Segment, len(in))
	for i, s := range in {
		out[i] = &Segment{Start: s.Start, End: s.End, Done: s.Done}
	}
	return out
}

type Settings struct {
	Folder       string `json:"folder"`
	SortFolders  bool   `json:"sortFolders"`
	MaxActive    int    `json:"maxActive"`
	Connections  int    `json:"connections"`
	LimitKB      int64  `json:"limitKB"` // 0 means no limit
	ScheduleOn   bool   `json:"scheduleOn"`
	ScheduleFrom string `json:"scheduleFrom"`
	ScheduleTo   string `json:"scheduleTo"`
}

type Manager struct {
	mu        sync.Mutex
	downloads []*Download // newest first
	settings  Settings
	statePath string
	client    *http.Client
	limiter   limiter
	wg        sync.WaitGroup
	closing   bool
	stop      chan struct{}

	// Overridden by tests.
	now         func() time.Time
	retryDelay  func(attempt int) time.Duration
	maxAttempts int
	stallAfter  time.Duration
}

func NewManager(dataDir string) (*Manager, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	home, _ := os.UserHomeDir()
	m := &Manager{
		statePath: filepath.Join(dataDir, "state.json"),
		client:    newClient(),
		stop:      make(chan struct{}),
		settings: Settings{
			Folder: filepath.Join(home, "Downloads"), SortFolders: true, MaxActive: 3, Connections: 8,
			ScheduleFrom: "00:00", ScheduleTo: "05:00",
		},
		now:         time.Now,
		maxAttempts: 20,
		stallAfter:  30 * time.Second,
		retryDelay: func(n int) time.Duration {
			return min(time.Second<<min(n, 5), 30*time.Second)
		},
	}
	if err := m.load(); err != nil {
		return nil, err
	}
	return m, nil
}

// Start begins queued downloads and the background upkeep.
func (m *Manager) Start() {
	m.schedule()
	go m.upkeep()
}

type savedState struct {
	Settings  Settings    `json:"settings"`
	Downloads []*Download `json:"downloads"`
}

func (m *Manager) load() error {
	b, err := os.ReadFile(m.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	st := savedState{Settings: m.settings}
	if err := json.Unmarshal(b, &st); err != nil {
		// Keep the damaged list for inspection rather than refusing to start.
		return os.Rename(m.statePath, m.statePath+".damaged")
	}
	if checkSettings(&st.Settings) == nil {
		m.settings = st.Settings
	}
	m.limiter.set(m.settings.LimitKB * 1024)
	for _, d := range st.Downloads {
		if d == nil {
			continue
		}
		if d.Status == Downloading {
			d.Status = Queued
		}
		m.downloads = append(m.downloads, d)
	}
	return nil
}

// save writes the list to disk. Call with m.mu held.
func (m *Manager) save() {
	st := savedState{Settings: m.settings}
	for _, d := range m.downloads {
		c := *d
		if d.file != nil {
			c.Segments = d.flushed
		}
		st.Downloads = append(st.Downloads, &c)
	}
	b, err := json.MarshalIndent(st, "", " ")
	if err != nil {
		return
	}
	tmp := m.statePath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) // holds cookies
	if err != nil {
		return
	}
	_, werr := f.Write(b)
	serr := f.Sync()
	cerr := f.Close()
	if werr == nil && serr == nil && cerr == nil {
		os.Rename(tmp, m.statePath)
	}
}

type AddRequest struct {
	URL       string `json:"url"`
	Name      string `json:"name"`
	Dir       string `json:"dir"`
	Referrer  string `json:"referrer"`
	Cookie    string `json:"cookie"`
	UserAgent string `json:"userAgent"`
}

func checkURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("That doesn't look like a web link. It should start with http:// or https://")
	}
	u.Fragment = ""
	return u.String(), nil
}

func (r AddRequest) download() (*Download, error) {
	link, err := checkURL(r.URL)
	if err != nil {
		return nil, err
	}
	if r.Dir != "" && !filepath.IsAbs(r.Dir) {
		return nil, errors.New("Write the full folder path, for example C:\\Users\\You\\Videos")
	}
	b := make([]byte, 8)
	rand.Read(b)
	d := &Download{
		ID: hex.EncodeToString(b), URL: link, Wanted: strings.TrimSpace(r.Name), Dir: r.Dir,
		Referrer: r.Referrer, Cookie: r.Cookie, UserAgent: r.UserAgent,
		Size: -1, Status: Queued, Added: time.Now(),
	}
	d.Name = nameFromURL(link)
	if d.Wanted != "" {
		d.Name = cleanName(d.Wanted)
	}
	d.Category = categoryFor(d.Name)
	return d, nil
}

func (m *Manager) Add(r AddRequest) (string, error) {
	d, err := r.download()
	if err != nil {
		return "", err
	}
	return m.insert(d, nil)
}

// AddChecked only accepts a link once the server has answered with a real
// file. The browser add-on uses it, so that it can leave the download to the
// browser when we could not have fetched it.
func (m *Manager) AddChecked(ctx context.Context, r AddRequest) (string, error) {
	d, err := r.download()
	if err != nil {
		return "", err
	}
	info, err := m.probe(ctx, d)
	if err != nil {
		return "", err
	}
	return m.insert(d, info)
}

func (m *Manager) insert(d *Download, info *probeInfo) (string, error) {
	m.mu.Lock()
	for _, o := range m.downloads {
		if o.URL == d.URL && o.Status != Completed {
			m.mu.Unlock()
			return "", fmt.Errorf("%s is already in your list", o.Name)
		}
	}
	if info != nil {
		if err := m.applyProbe(d, info); err != nil {
			m.mu.Unlock()
			return "", err
		}
	}
	m.downloads = append([]*Download{d}, m.downloads...)
	m.save()
	m.mu.Unlock()
	m.schedule()
	return d.ID, nil
}

func (m *Manager) find(id string) *Download {
	for _, d := range m.downloads {
		if d.ID == id {
			return d
		}
	}
	return nil
}

func (m *Manager) halt(d *Download, status string) {
	d.Status = status
	if d.cancel != nil {
		d.cancel()
	}
}

// Do performs one of the buttons in the list.
func (m *Manager) Do(id, action, link string) error {
	defer m.schedule()
	m.mu.Lock()
	defer m.mu.Unlock()
	defer m.save()
	d := m.find(id)
	if d == nil {
		return errors.New("That download is no longer in the list")
	}
	switch action {
	case "pause":
		if d.Status == Downloading || d.Status == Queued {
			m.halt(d, Paused)
		}
	case "resume", "allowpage":
		if d.Status == Paused || d.Status == Failed {
			d.AllowPage = d.AllowPage || action == "allowpage"
			d.Status, d.Error, d.ErrorKind = Queued, "", ""
		}
	case "restart", "relink":
		if d.running {
			return errors.New("Pause the download first")
		}
		if action == "relink" {
			u, err := checkURL(link)
			if err != nil {
				return err
			}
			if d.Status == Completed {
				return errors.New("That download has already finished")
			}
			d.URL, d.ETag, d.LastModified = u, "", ""
		} else {
			if d.Probed && d.Status != Completed {
				os.Remove(d.partPath())
			}
			d.Probed, d.Segments, d.Size = false, nil, -1
		}
		d.Status, d.Error, d.ErrorKind = Queued, "", ""
	case "remove", "delete":
		d.removed = true
		if d.running {
			d.cancel() // finish() clears the partial file
		} else if d.Probed && d.Status != Completed {
			os.Remove(d.partPath())
		}
		if action == "delete" && d.Status == Completed {
			if err := os.Remove(d.path()); err != nil && !errors.Is(err, os.ErrNotExist) {
				d.removed = false
				return fmt.Errorf("Couldn't delete the file: %v", err)
			}
		}
		for i, o := range m.downloads {
			if o == d {
				m.downloads = append(m.downloads[:i:i], m.downloads[i+1:]...)
				break
			}
		}
	default:
		return errors.New("Unknown action")
	}
	return nil
}

func (m *Manager) DoAll(action string) {
	m.mu.Lock()
	for _, d := range m.downloads {
		switch {
		case action == "pause" && (d.Status == Downloading || d.Status == Queued):
			m.halt(d, Paused)
		case action == "resume" && (d.Status == Paused || d.Status == Failed):
			d.Status, d.Error, d.ErrorKind = Queued, "", ""
		}
	}
	if action == "clear" {
		var keep []*Download
		for _, d := range m.downloads {
			if d.Status != Completed {
				keep = append(keep, d)
			}
		}
		m.downloads = keep
	}
	m.save()
	m.mu.Unlock()
	m.schedule()
}

func checkSettings(s *Settings) error {
	s.Folder = strings.TrimSpace(s.Folder)
	if !filepath.IsAbs(s.Folder) {
		return errors.New("Write the full folder path, for example C:\\Users\\You\\Downloads")
	}
	s.MaxActive = min(max(s.MaxActive, 1), 10)
	s.Connections = min(max(s.Connections, 1), 32)
	s.LimitKB = max(s.LimitKB, 0)
	for _, t := range []string{s.ScheduleFrom, s.ScheduleTo} {
		if _, err := time.Parse("15:04", t); err != nil {
			return errors.New("Choose both a start and an end time")
		}
	}
	return nil
}

func (m *Manager) SetSettings(s Settings) error {
	if err := checkSettings(&s); err != nil {
		return err
	}
	if err := os.MkdirAll(s.Folder, 0o755); err != nil {
		return fmt.Errorf("Can't use that folder: %v", err)
	}
	m.mu.Lock()
	m.settings = s
	m.limiter.set(s.LimitKB * 1024)
	m.save()
	m.mu.Unlock()
	m.schedule()
	return nil
}

// allowedNow reports whether the schedule lets downloads run.
func (m *Manager) allowedNow() bool {
	s := m.settings
	if !s.ScheduleOn || s.ScheduleFrom == s.ScheduleTo {
		return true
	}
	now := m.now().Format("15:04")
	if s.ScheduleFrom < s.ScheduleTo {
		return now >= s.ScheduleFrom && now < s.ScheduleTo
	}
	return now >= s.ScheduleFrom || now < s.ScheduleTo // passes midnight
}

// schedule starts queued downloads, oldest first, while there is room.
func (m *Manager) schedule() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closing {
		return
	}
	if !m.allowedNow() {
		for _, d := range m.downloads {
			if d.Status == Downloading {
				m.halt(d, Queued)
			}
		}
		return
	}
	active := 0
	for _, d := range m.downloads {
		if d.running {
			active++
		}
	}
	for i := len(m.downloads) - 1; i >= 0 && active < m.settings.MaxActive; i-- {
		d := m.downloads[i]
		if d.Status != Queued || d.running {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		d.Status, d.running, d.cancel, d.lastDone, d.speed = Downloading, true, cancel, d.done(), 0
		active++
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			defer cancel()
			m.finish(d, m.transfer(ctx, d))
		}()
	}
}

func (m *Manager) finish(d *Download, err error) {
	m.mu.Lock()
	d.running, d.cancel, d.conns, d.retrying, d.speed = false, nil, 0, 0, 0
	switch {
	case d.removed:
		if err == nil {
			os.Remove(d.path())
		} else if d.Probed {
			os.Remove(d.partPath())
		}
	case err == nil:
		d.Status, d.Finished, d.Cookie = Completed, m.now(), ""
	case d.Status == Downloading:
		d.Status, d.Error, d.ErrorKind = Failed, err.Error(), ""
		var k *kindError
		if errors.As(err, &k) {
			d.ErrorKind = k.kind
		}
	}
	m.save()
	m.mu.Unlock()
	m.schedule()
}

// upkeep measures speed, records progress and applies the schedule.
func (m *Manager) upkeep() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	last := time.Now()
	for n := 1; ; n++ {
		select {
		case <-m.stop:
			return
		case <-t.C:
		}
		secs := time.Since(last).Seconds()
		last = time.Now()
		active := false
		m.mu.Lock()
		for _, d := range m.downloads {
			if !d.running {
				continue
			}
			active = true
			done := d.done()
			d.speed = 0.6*d.speed + 0.4*float64(max(done-d.lastDone, 0))/secs
			d.lastDone = done
		}
		m.mu.Unlock()
		if active && n%5 == 0 {
			m.checkpoint()
		}
		if active && n%30 == 0 {
			keepAwake()
		}
		m.schedule()
	}
}

// checkpoint flushes file data before recording progress, so after a power
// cut the list never claims bytes that didn't reach the disk.
func (m *Manager) checkpoint() {
	type snap struct {
		d    *Download
		f    *os.File
		segs []*Segment
	}
	var snaps []snap
	m.mu.Lock()
	for _, d := range m.downloads {
		if d.file != nil {
			snaps = append(snaps, snap{d, d.file, copySegments(d.Segments)})
		}
	}
	m.mu.Unlock()
	for i := range snaps {
		if snaps[i].f.Sync() != nil {
			snaps[i].f = nil
		}
	}
	m.mu.Lock()
	for _, s := range snaps {
		if s.f != nil && s.d.file == s.f {
			s.d.flushed = s.segs
		}
	}
	m.save()
	m.mu.Unlock()
}

// Close stops everything; unfinished downloads continue on the next start.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return
	}
	m.closing = true
	close(m.stop)
	for _, d := range m.downloads {
		if d.Status == Downloading {
			m.halt(d, Queued)
		}
	}
	m.mu.Unlock()
	m.wg.Wait()
	m.mu.Lock()
	m.save()
	m.mu.Unlock()
}

// View is what the window shows. It leaves out cookies.
type View struct {
	ID        string     `json:"id"`
	URL       string     `json:"url"`
	Name      string     `json:"name"`
	Dir       string     `json:"dir"`
	Category  string     `json:"category"`
	Size      int64      `json:"size"`
	Done      int64      `json:"done"`
	Speed     float64    `json:"speed"`
	Conns     int        `json:"conns"`
	Status    string     `json:"status"`
	Error     string     `json:"error"`
	ErrorKind string     `json:"errorKind"`
	Resumable bool       `json:"resumable"`
	Probed    bool       `json:"probed"`
	Running   bool       `json:"running"`
	Retrying  bool       `json:"retrying"`
	Segments  [][3]int64 `json:"segments"`
	Added     time.Time  `json:"added"`
	Finished  time.Time  `json:"finished"`
}

type StateView struct {
	Downloads []View   `json:"downloads"`
	Settings  Settings `json:"settings"`
	Waiting   bool     `json:"waiting"` // held back by the schedule
}

func (m *Manager) View() StateView {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := StateView{Downloads: []View{}, Settings: m.settings, Waiting: !m.allowedNow()}
	for _, d := range m.downloads {
		v := View{
			ID: d.ID, URL: d.URL, Name: d.Name, Dir: d.Dir, Category: d.Category, Size: d.Size, Done: d.done(),
			Speed: d.speed, Conns: d.conns, Status: d.Status, Error: d.Error, ErrorKind: d.ErrorKind,
			Resumable: d.Resumable, Probed: d.Probed, Running: d.running,
			Retrying: d.retrying > 0 && d.retrying >= d.conns, Added: d.Added, Finished: d.Finished,
			Segments: [][3]int64{},
		}
		if d.Status != Completed {
			for _, s := range d.Segments {
				v.Segments = append(v.Segments, [3]int64{s.Start, s.End, s.Done})
			}
		}
		st.Downloads = append(st.Downloads, v)
	}
	return st
}

// FilePath returns where a finished file is, or an error if it's gone.
func (m *Manager) FilePath(id string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.find(id)
	if d == nil || d.Status != Completed {
		return "", errors.New("That download hasn't finished yet")
	}
	if !exists(d.path()) {
		return "", errors.New("The file has been moved or deleted")
	}
	return d.path(), nil
}
