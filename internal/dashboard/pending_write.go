package dashboard

import (
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// pendingWriteTTL is how long a write refused for a stale sign-in waits for the
// confirmation that lets it through.
const pendingWriteTTL = 15 * time.Minute

// pendingWrite is a form post that recent refused because the sign-in was too
// old. It is kept, for that session only, so that confirming with the password
// applies the change instead of making the person enter it all again.
type pendingWrite struct {
	uri     string // the path and query that was posted to
	referer string
	form    url.Values
	at      time.Time
}

// pendingWrites holds at most one refused write per session, in memory: a
// restart forgets them, and the person then makes the change again.
type pendingWrites struct {
	mu sync.Mutex
	m  map[string]pendingWrite
}

func (p *pendingWrites) put(sessionID string, w pendingWrite) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[string]pendingWrite{}
	}
	for id, x := range p.m {
		if w.at.Sub(x.at) > pendingWriteTTL {
			delete(p.m, id)
		}
	}
	p.m[sessionID] = w
}

// take returns the session's refused write and forgets it, so it is replayed
// at most once.
func (p *pendingWrites) take(sessionID string, now time.Time) (pendingWrite, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w, ok := p.m[sessionID]
	delete(p.m, sessionID)
	if !ok || now.Sub(w.at) > pendingWriteTTL {
		return pendingWrite{}, false
	}
	return w, true
}

// keepRefusedWrite stores a form post refused for a stale sign-in. Only plain
// form posts are kept: an upload's files are not held in memory, and that
// change has to be made again.
func (d *Dashboard) keepRefusedWrite(r *http.Request, s *session) bool {
	if r.Method != http.MethodPost || r.MultipartForm != nil ||
		!strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		return false
	}
	form := url.Values{}
	for k, v := range r.PostForm {
		form[k] = append([]string(nil), v...)
	}
	d.pending.put(s.ID, pendingWrite{uri: r.URL.RequestURI(), referer: r.Referer(), form: form, at: d.o.Now()})
	return true
}

// replayRefusedWrite applies the session's refused write, if one is waiting,
// once the person has confirmed it is them. It goes through the dashboard's
// router again, so the session, CSRF token and permission are all checked as
// for any post. It reports whether it wrote the response.
func (d *Dashboard) replayRefusedWrite(w http.ResponseWriter, r *http.Request, s *session) bool {
	p, ok := d.pending.take(s.ID, d.o.Now())
	if !ok {
		return false
	}
	u, err := url.ParseRequestURI(p.uri)
	if err != nil || !strings.HasPrefix(u.Path, prefix+"/") {
		return false
	}
	body := p.form.Encode()
	r2 := r.Clone(r.Context())
	r2.Method = http.MethodPost
	r2.URL, r2.RequestURI = u, p.uri
	r2.Body = io.NopCloser(strings.NewReader(body))
	r2.ContentLength = int64(len(body))
	r2.Form, r2.PostForm, r2.MultipartForm = nil, nil, nil
	r2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r2.Header.Set("Content-Length", strconv.Itoa(len(body)))
	r2.Header.Del("X-CSRF-Token")
	if p.referer != "" {
		r2.Header.Set("Referer", p.referer)
	} else {
		r2.Header.Del("Referer")
	}
	d.mux.ServeHTTP(w, r2)
	return true
}
