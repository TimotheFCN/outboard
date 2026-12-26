package mac

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// SafariRequest is one page to open in the Mac's real Safari.
type SafariRequest struct {
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Wait   string `json:"wait,omitempty"` // CSS selector
	JS     string `json:"js,omitempty"`   // function body, run in the page
}

type SafariPage struct {
	URL        string `json:"url"`
	Title      string `json:"title"`
	Safari     string `json:"safari"` // version
	Result     any    `json:"result,omitempty"`
	Error      string `json:"error,omitempty"`
	Screenshot []byte `json:"screenshot,omitempty"` // PNG of the viewport
}

// Safari opens a page through WebDriver, Safari's own automation interface.
// Safari allows one automated session per user, so callers take turns.
func (r Root) Safari(q SafariRequest) (*SafariPage, error) {
	unlock, err := Lock(r.Path("run", "safari.lock"), true)
	if err != nil {
		return nil, err
	}
	defer unlock()

	w, err := r.safariDriver()
	if err != nil {
		return nil, err
	}
	defer quitSafari()
	quitSafari() // a Safari that WebDriver didn't start refuses automation
	var session struct{ SessionID string }
	caps := map[string]any{"capabilities": map[string]any{"alwaysMatch": map[string]any{"browserName": "safari"}}}
	err = w.call("POST", "/session", caps, &session)
	if err != nil && (strings.Contains(err.Error(), "timed out while connecting") || strings.Contains(err.Error(), "never became ready")) {
		// Safari sometimes stops starting for WebDriver until it was opened normally once.
		quitSafari()
		output(10*time.Second, "/usr/bin/open", "-g", "-a", "Safari")
		time.Sleep(3 * time.Second)
		quitSafari()
		err = w.call("POST", "/session", caps, &session)
	}
	if err != nil {
		if strings.Contains(err.Error(), "Remote Automation") {
			err = fmt.Errorf("%w\n  `outboard setup` allows it", err)
		}
		return nil, err
	}
	s := "/session/" + session.SessionID
	defer w.call("DELETE", s, nil, nil)

	// The size asked for is the page's; the window has a frame around it.
	var frame []int
	for range 2 {
		rect := map[string]int{"x": 0, "y": 0, "width": q.Width, "height": q.Height}
		if len(frame) == 2 {
			rect["width"], rect["height"] = q.Width+frame[0], q.Height+frame[1]
		}
		if err := w.call("POST", s+"/window/rect", rect, nil); err != nil {
			return nil, err
		}
		if err := w.script(s, "return [outerWidth-innerWidth, outerHeight-innerHeight]", &frame); err != nil {
			return nil, err
		}
	}
	if err := w.call("POST", s+"/url", map[string]string{"url": q.URL}, nil); err != nil {
		return nil, err
	}
	p := &SafariPage{}
	info := func() error {
		var v []string
		if err := w.script(s, "return [location.href, document.title, navigator.userAgent]", &v); err != nil || len(v) != 3 {
			return fmt.Errorf("reading the page: %v", err)
		}
		p.URL, p.Title = v[0], v[1]
		if _, after, ok := strings.Cut(v[2], "Version/"); ok {
			p.Safari, _, _ = strings.Cut(after, " ")
		}
		return nil
	}
	if err := info(); err != nil {
		return nil, err
	}
	if strings.HasPrefix(p.URL, "safari-resource:") {
		p.URL, p.Error = q.URL, "Safari could not load the page"
	} else if q.Wait != "" {
		find := map[string]string{"using": "css selector", "value": q.Wait}
		for end := time.Now().Add(15 * time.Second); w.call("POST", s+"/element", find, nil) != nil; time.Sleep(200 * time.Millisecond) {
			if time.Now().After(end) {
				p.Error = "nothing matched " + q.Wait + " in 15 seconds"
				break
			}
		}
		if err := info(); err != nil {
			return nil, err
		}
	}
	if p.Error == "" && q.JS != "" {
		if err := w.script(s, q.JS, &p.Result); err != nil {
			p.Error = err.Error()
		}
	}
	return p, w.call("GET", s+"/screenshot", nil, &p.Screenshot)
}

// safariDriver starts Safari's WebDriver server and leaves it running for ten
// minutes, or until the next call has its own. macOS's web inspector service
// ends with the last driver and then takes ten seconds to come back, so this
// is what makes a series of pages quick.
func (r Root) safariDriver() (webdriver, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return webdriver{}, err
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	const life = 10 * time.Minute
	c := exec.Command("/bin/sh", "-c", fmt.Sprintf("/usr/bin/safaridriver -p %d & sleep %.0f; kill $!", port, life.Seconds()))
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // it outlives this job
	if err := c.Start(); err != nil {
		return webdriver{}, err
	}
	w := webdriver{base: fmt.Sprintf("http://127.0.0.1:%d", port)}
	for i := 0; w.call("GET", "/status", nil, nil) != nil; i++ {
		if i == 100 {
			syscall.Kill(-c.Process.Pid, syscall.SIGTERM)
			return webdriver{}, errors.New("safaridriver did not start")
		}
		time.Sleep(100 * time.Millisecond)
	}
	file := r.Path("run", "safaridriver.pid")
	if st, err := os.Stat(file); err == nil && time.Since(st.ModTime()) < life {
		b, _ := os.ReadFile(file)
		if old, _ := strconv.Atoi(string(b)); old > 1 {
			syscall.Kill(-old, syscall.SIGTERM)
		}
	}
	return w, os.WriteFile(file, []byte(strconv.Itoa(c.Process.Pid)), 0o644)
}

// quitSafari quits this user's Safari and waits until it is gone.
func quitSafari() {
	out, _ := output(5*time.Second, "/usr/bin/pgrep", "-x", "-U", strconv.Itoa(os.Getuid()), "Safari")
	for _, f := range strings.Fields(out) {
		pid, _ := strconv.Atoi(f)
		if pid <= 1 {
			continue
		}
		syscall.Kill(pid, syscall.SIGTERM)
		for i := 0; i < 50 && syscall.Kill(pid, 0) == nil; i++ {
			time.Sleep(100 * time.Millisecond)
		}
		if syscall.Kill(pid, 0) == nil {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

type webdriver struct{ base string }

func (w webdriver) script(session, js string, v any) error {
	return w.call("POST", session+"/execute/sync", map[string]any{"script": js, "args": []any{}}, v)
}

func (w webdriver) call(method, path string, body, v any) error {
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	req, err := http.NewRequest(method, w.base+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := (&http.Client{Timeout: time.Minute}).Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var a struct{ Value json.RawMessage }
	if err := json.NewDecoder(res.Body).Decode(&a); err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		var e struct{ Error, Message string }
		json.Unmarshal(a.Value, &e)
		return fmt.Errorf("Safari: %s: %s", e.Error, e.Message)
	}
	if v == nil {
		return nil
	}
	return json.Unmarshal(a.Value, v)
}

// SafariMain is `outboard mac safari`: a job, so that it runs in the logged-in
// user's session, with the request on stdin and the page on stdout.
func SafariMain() int {
	r, err := Open()
	var q SafariRequest
	if err == nil {
		err = json.NewDecoder(os.Stdin).Decode(&q)
	}
	var p *SafariPage
	if err == nil {
		p, err = r.Safari(q)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	json.NewEncoder(os.Stdout).Encode(p)
	return 0
}
