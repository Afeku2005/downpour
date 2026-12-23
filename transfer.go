package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	bufSize = 64 << 10
	// A piece is only split when both halves are at least this big. It must
	// stay larger than bufSize: a write in progress never reaches the split.
	minSplit = 512 << 10

	defaultUserAgent = "Mozilla/5.0 (compatible; Downpour/1.0)"
)

// kindError carries a label the window uses to offer the right fix.
type kindError struct{ kind, msg string }

func (e *kindError) Error() string { return e.msg }

type statusError int

func (e statusError) Error() string { return friendlyStatus(int(e)) }

func (e statusError) temporary() bool {
	return e >= 500 || e == http.StatusTooManyRequests || e == http.StatusRequestTimeout
}

func friendlyStatus(code int) string {
	switch code {
	case 401, 403:
		return fmt.Sprintf("The website refused this link (error %d). It may have expired or need you to be signed in.", code)
	case 404, 410:
		return fmt.Sprintf("The file isn't there any more (error %d).", code)
	case 429:
		return "The website says there are too many downloads from you right now (error 429)."
	}
	return fmt.Sprintf("The website answered with error %d.", code)
}

var (
	errChanged  = &kindError{"changed", "The file on the website has changed since this download started, so it can't be continued. Start it again from the beginning."}
	errWebPage  = &kindError{"webpage", "This link opens a web page, not a file. Open it in your browser and click the page's own download button, and the browser add-on will catch the file."}
	errNoRanges = errors.New("the website stopped supporting resume")
)

type diskError struct{ err error }

func (e *diskError) Error() string { return "Couldn't save to disk: " + e.err.Error() }

func newClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 20 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   20 * time.Second,
		ResponseHeaderTimeout: 45 * time.Second,
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConnsPerHost:   32,
		// HTTP/2 would put every piece on one connection, which defeats the
		// point of splitting. Compression would break byte positions.
		TLSNextProto:       map[string]func(string, *tls.Conn) http.RoundTripper{},
		DisableCompression: true,
	}}
}

func (m *Manager) get(ctx context.Context, d *Download, rng string) (*http.Response, error) {
	m.mu.Lock()
	link, ua, ref, cookie := d.URL, d.UserAgent, d.Referrer, d.Cookie
	m.mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	if ua == "" {
		ua = defaultUserAgent
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "identity")
	if ref != "" {
		req.Header.Set("Referer", ref)
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	return m.client.Do(req)
}

type probeInfo struct {
	name, etag, lastModified string
	size                     int64
	resumable                bool
}

// parseContentRange reads "bytes 0-99/1234"; total is -1 when unknown.
func parseContentRange(s string) (start, total int64, ok bool) {
	rest, found := strings.CutPrefix(strings.TrimSpace(s), "bytes ")
	span, tot, found2 := strings.Cut(rest, "/")
	first, _, found3 := strings.Cut(span, "-")
	if !found || !found2 || !found3 {
		return 0, 0, false
	}
	start, err := strconv.ParseInt(strings.TrimSpace(first), 10, 64)
	if err != nil {
		return 0, 0, false
	}
	total, err = strconv.ParseInt(strings.TrimSpace(tot), 10, 64)
	if err != nil {
		total = -1
	}
	return start, total, true
}

// probe asks for one byte to learn the name, size and whether the server can
// send the file in pieces.
func (m *Manager) probe(ctx context.Context, d *Download) (*probeInfo, error) {
	resp, err := m.get(ctx, d, "bytes=0-0")
	if err != nil {
		return nil, err
	}
	resp.Body.Close()
	if resp.StatusCode >= 400 {
		// Some servers reject ranges outright, and an empty file has none.
		if resp, err = m.get(ctx, d, ""); err != nil {
			return nil, err
		}
		resp.Body.Close()
	}
	info := &probeInfo{size: -1, etag: resp.Header.Get("ETag"), lastModified: resp.Header.Get("Last-Modified")}
	switch resp.StatusCode {
	case http.StatusPartialContent:
		if _, total, ok := parseContentRange(resp.Header.Get("Content-Range")); ok && total > 0 {
			info.size, info.resumable = total, true
		}
	case http.StatusOK:
		info.size = resp.ContentLength
	default:
		return nil, statusError(resp.StatusCode)
	}
	final := resp.Request.URL.String()
	if mediaType(resp.Header) == "text/html" && !d.AllowPage && dispositionName(resp.Header) == "" {
		if e := strings.ToLower(filepath.Ext(nameFromURL(final))); e != ".html" && e != ".htm" {
			return nil, errWebPage
		}
	}
	info.name = pickName(d.Wanted, resp.Header, final)
	return info, nil
}

// applyProbe settles the name and folder and claims them on disk. Call with
// m.mu held.
func (m *Manager) applyProbe(d *Download, info *probeInfo) error {
	cat := categoryFor(info.name)
	dir := d.Dir
	if dir == "" {
		dir = m.settings.Folder
		if m.settings.SortFolders {
			dir = filepath.Join(dir, cat)
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return &diskError{err}
	}
	name := freeName(dir, info.name)
	f, err := os.OpenFile(filepath.Join(dir, name+".part"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return &diskError{err}
	}
	f.Close()
	d.Name, d.Dir, d.Category = name, dir, cat
	d.Size, d.Resumable, d.ETag, d.LastModified = info.size, info.resumable, info.etag, info.lastModified
	d.Segments = []*Segment{{Start: 0, End: info.size - 1}}
	if info.size < 0 {
		d.Segments[0].End = -1
	}
	d.Probed = true
	return nil
}

// pauseFor waits before another try and reports whether to go on.
func (m *Manager) pauseFor(ctx context.Context, d *Download, attempt int) bool {
	m.mu.Lock()
	d.retrying++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		d.retrying--
		m.mu.Unlock()
	}()
	select {
	case <-ctx.Done():
		return false
	case <-time.After(m.retryDelay(attempt)):
		return true
	}
}

// final reports whether trying again can't help.
func final(err error) bool {
	var s statusError
	var k *kindError
	var disk *diskError
	return errors.As(err, &s) && !s.temporary() || errors.As(err, &k) || errors.As(err, &disk)
}

func describe(err error) error {
	var s statusError
	var k *kindError
	var disk *diskError
	switch {
	case errors.As(err, &s):
		return &kindError{"link", s.Error()}
	case errors.As(err, &k), errors.As(err, &disk):
		return err
	}
	return &kindError{"network", "Lost the connection and couldn't get it back. Check your internet, then resume."}
}

func (m *Manager) transfer(ctx context.Context, d *Download) error {
	for attempt := 0; !d.Probed; attempt++ {
		info, err := m.probe(ctx, d)
		if err == nil {
			m.mu.Lock()
			if ctx.Err() != nil {
				err = ctx.Err()
			} else {
				err = m.applyProbe(d, info)
			}
			m.mu.Unlock()
			if err != nil {
				return err
			}
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if final(err) || attempt+1 >= m.maxAttempts || !m.pauseFor(ctx, d, attempt) {
			return describe(err)
		}
	}

	if err := os.MkdirAll(d.Dir, 0o755); err != nil {
		return &diskError{err}
	}
	f, err := os.OpenFile(d.partPath(), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return &diskError{err}
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return &diskError{err}
	}
	m.mu.Lock()
	if !d.Resumable || st.Size() != d.Size {
		// Nothing usable on disk, or the partial file was deleted or replaced.
		d.Segments = []*Segment{{Start: 0, End: max(d.Size-1, -1)}}
	}
	for _, s := range d.Segments {
		s.busy = false
	}
	d.file, d.flushed, d.lastDone = f, copySegments(d.Segments), d.done()
	m.mu.Unlock()

	if d.Resumable {
		if st.Size() != d.Size {
			makeSparse(f)
			if err = f.Truncate(d.Size); err != nil {
				err = &diskError{err}
			}
		}
		if err == nil {
			err = m.fetchPieces(ctx, d, f)
		}
		if errors.Is(err, errNoRanges) {
			m.mu.Lock()
			d.Resumable = false
			m.mu.Unlock()
			err = m.fetchWhole(ctx, d, f)
		}
	} else {
		err = m.fetchWhole(ctx, d, f)
	}

	serr := f.Sync()
	m.mu.Lock()
	if serr != nil {
		d.Segments = d.flushed
	}
	d.file = nil
	m.mu.Unlock()
	cerr := f.Close()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return describe(err)
	}
	if e := errors.Join(serr, cerr); e != nil {
		return &diskError{e}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	part, name := d.partPath(), d.Name
	if exists(d.path()) {
		// Something with this name turned up while we were downloading.
		name = freeName(d.Dir, d.Name)
	}
	if err := os.Rename(part, filepath.Join(d.Dir, name)); err != nil {
		return &diskError{err}
	}
	d.Name = name
	d.Size = d.done()
	d.Segments = []*Segment{{End: d.Size - 1, Done: d.Size}}
	return nil
}

// fetchPieces downloads over several connections. Whenever one runs out of
// work it takes half of the largest piece still going, so a slow connection
// never holds up the end of the file.
func (m *Manager) fetchPieces(parent context.Context, d *Download, f *os.File) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	m.mu.Lock()
	n := m.settings.Connections
	d.conns = n
	m.mu.Unlock()
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if errs[i] = m.worker(ctx, d, f); errs[i] != nil {
				cancel()
			}
		}()
	}
	wg.Wait()
	if parent.Err() != nil {
		return parent.Err()
	}
	for _, err := range errs {
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range d.Segments {
		if s.left() != 0 {
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

// take hands out a piece, or signs the connection off when none is left.
func (m *Manager) take(d *Download) *Segment {
	m.mu.Lock()
	defer m.mu.Unlock()
	big := -1
	for i, s := range d.Segments {
		if s.left() <= 0 {
			continue
		}
		if !s.busy {
			s.busy = true
			return s
		}
		if big < 0 || s.left() > d.Segments[big].left() {
			big = i
		}
	}
	if big < 0 || d.Segments[big].left() < 2*minSplit {
		d.conns--
		return nil
	}
	s := d.Segments[big]
	mid := s.pos() + s.left()/2
	half := &Segment{Start: mid, End: s.End, busy: true}
	s.End = mid - 1
	d.Segments = append(d.Segments[:big+1:big+1], append([]*Segment{half}, d.Segments[big+1:]...)...)
	return half
}

func (m *Manager) worker(ctx context.Context, d *Download, f *os.File) error {
	attempt := 0
	for {
		seg := m.take(d)
		if seg == nil {
			return nil
		}
		for {
			got, err := m.fetchSegment(ctx, d, f, seg)
			if err == nil {
				attempt = 0
				break
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var disk *diskError
			if errors.As(err, &disk) || errors.Is(err, errChanged) {
				return err
			}
			if got > 0 {
				attempt = 0
			}
			attempt++
			var status statusError
			if errors.As(err, &status) || errors.Is(err, errNoRanges) || attempt >= m.maxAttempts {
				// Usually a limit on connections per person. As long as
				// another connection works, leave the piece to it.
				m.mu.Lock()
				if d.conns > 1 {
					d.conns--
					seg.busy = false
					m.mu.Unlock()
					return nil
				}
				m.mu.Unlock()
				if final(err) || errors.Is(err, errNoRanges) || attempt >= m.maxAttempts {
					return err
				}
			}
			if !m.pauseFor(ctx, d, attempt-1) {
				return ctx.Err()
			}
		}
	}
}

func (d *Download) changed(h http.Header) bool {
	etag, mod := h.Get("ETag"), h.Get("Last-Modified")
	bothTags, bothMods := etag != "" && d.ETag != "", mod != "" && d.LastModified != ""
	if bothMods {
		// Mirrors of one file often disagree on ETag but share the date.
		return mod != d.LastModified
	}
	return bothTags && etag != d.ETag
}

func (m *Manager) fetchSegment(parent context.Context, d *Download, f *os.File, seg *Segment) (got int64, err error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	m.mu.Lock()
	start, end := seg.pos(), seg.End
	m.mu.Unlock()
	resp, err := m.get(ctx, d, fmt.Sprintf("bytes=%d-%d", start, end))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusPartialContent:
	case http.StatusOK:
		return 0, errNoRanges
	case http.StatusRequestedRangeNotSatisfiable:
		return 0, errChanged
	default:
		return 0, statusError(resp.StatusCode)
	}
	from, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
	if !ok || from != start {
		return 0, errNoRanges
	}
	m.mu.Lock()
	changed := total >= 0 && total != d.Size || d.changed(resp.Header)
	m.mu.Unlock()
	if changed {
		return 0, errChanged
	}
	return m.copyBody(ctx, cancel, d, f, seg, resp.Body)
}

// copyBody writes the response into its place in the file until the piece is
// full. The piece may shrink meanwhile if another connection takes half.
func (m *Manager) copyBody(ctx context.Context, cancel func(), d *Download, f *os.File, seg *Segment, body io.Reader) (got int64, err error) {
	buf := make([]byte, bufSize)
	stall := time.AfterFunc(m.stallAfter, cancel)
	defer stall.Stop()
	for {
		stall.Reset(m.stallAfter)
		n, rerr := body.Read(buf)
		stall.Stop()
		if n > 0 {
			m.mu.Lock()
			pos, known := seg.pos(), seg.End >= 0
			if known {
				n = int(min(int64(n), seg.left()))
			}
			m.mu.Unlock()
			if _, err := f.WriteAt(buf[:n], pos); err != nil {
				return got, &diskError{err}
			}
			got += int64(n)
			m.mu.Lock()
			seg.Done += int64(n)
			full := known && seg.left() <= 0
			m.mu.Unlock()
			if full {
				return got, nil
			}
			if err := m.limiter.wait(ctx, n); err != nil {
				return got, err
			}
		}
		if rerr == io.EOF {
			m.mu.Lock()
			short := seg.End >= 0 && seg.left() > 0
			m.mu.Unlock()
			if short {
				return got, io.ErrUnexpectedEOF
			}
			return got, nil
		}
		if rerr != nil {
			return got, rerr
		}
	}
}

// fetchWhole is for servers that can only send a file from the beginning.
func (m *Manager) fetchWhole(parent context.Context, d *Download, f *os.File) error {
	m.mu.Lock()
	d.conns = 1
	m.mu.Unlock()
	for attempt := 0; ; attempt++ {
		err := func() error {
			ctx, cancel := context.WithCancel(parent)
			defer cancel()
			if err := f.Truncate(0); err != nil {
				return &diskError{err}
			}
			resp, err := m.get(ctx, d, "")
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return statusError(resp.StatusCode)
			}
			seg := &Segment{End: -1}
			m.mu.Lock()
			d.Size = resp.ContentLength
			if d.Size > 0 {
				seg.End = d.Size - 1
			}
			d.Segments, d.lastDone = []*Segment{seg}, 0
			m.mu.Unlock()
			_, err = m.copyBody(ctx, cancel, d, f, seg, resp.Body)
			return err
		}()
		if err == nil {
			return nil
		}
		if parent.Err() != nil {
			return parent.Err()
		}
		if final(err) || attempt+1 >= m.maxAttempts || !m.pauseFor(parent, d, attempt) {
			return err
		}
	}
}

// limiter shares one speed limit between all connections.
type limiter struct {
	mu   sync.Mutex
	rate int64 // bytes per second, 0 for no limit
	next time.Time
}

func (l *limiter) set(rate int64) {
	l.mu.Lock()
	l.rate, l.next = rate, time.Time{}
	l.mu.Unlock()
}

func (l *limiter) wait(ctx context.Context, n int) error {
	l.mu.Lock()
	if l.rate <= 0 {
		l.mu.Unlock()
		return nil
	}
	now := time.Now()
	if l.next.Before(now) {
		l.next = now
	}
	l.next = l.next.Add(time.Duration(float64(n) / float64(l.rate) * float64(time.Second)))
	delay := l.next.Sub(now)
	l.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}
