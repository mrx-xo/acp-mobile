package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

// fakeOccult stands in for Occult's POST /api/handoff.  Like the real one it
// answers the CORS preflight for exactly one listed origin and never sends a
// credentials header, so the browser's own CORS enforcement is exercised.
type fakeOccult struct {
	server   *httptest.Server
	allowed  string
	respond  func(w http.ResponseWriter, r *http.Request)
	release  chan struct{}
	mu       sync.Mutex
	posts    []fakeOccultPost
	preflght int
}

type fakeOccultPost struct {
	body        map[string]interface{}
	contentType string
	cookie      string
	headers     http.Header
}

func newFakeOccult(t *testing.T, allowedOrigin string) *fakeOccult {
	t.Helper()
	f := &fakeOccult{allowed: allowedOrigin, release: make(chan struct{})}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/handoff" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Origin") == f.allowed {
			w.Header().Set("Access-Control-Allow-Origin", f.allowed)
			w.Header().Add("Vary", "Origin")
		}
		if r.Method == http.MethodOptions {
			f.mu.Lock()
			f.preflght++
			f.mu.Unlock()
			w.Header().Set("Access-Control-Allow-Methods", "POST")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]interface{}
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.posts = append(f.posts, fakeOccultPost{body: body, contentType: r.Header.Get("Content-Type"), cookie: r.Header.Get("Cookie"), headers: r.Header.Clone()})
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		f.respond(w, r)
	}))
	t.Cleanup(func() { close(f.release); f.server.Close() })
	return f
}

func (f *fakeOccult) postCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.posts)
}

// Occult's real response bodies, byte for byte.  A refusal is what writeError
// in Occult's internal/server/server.go writes (json.Encoder, so a trailing
// newline); an acceptance is what handleHandoff in internal/server/pr.go
// writes through writeJSON (map keys sorted).  Occult pins the refusal shape
// in TestPRProjectNotRegisteredBodyIsPinned.
func occultError(code string) string {
	return `{"error":{"code":"` + code + `","message":"` + strings.ReplaceAll(code, "_", " ") + `"}}` + "\n"
}

func occultAccepted(notified int) string {
	return fmt.Sprintf(`{"accepted":true,"name":"widgets","notified":%d,"number":12,"project":"p"}`+"\n", notified)
}

func (f *fakeOccult) reply(status int, body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}
}

// prLinkPage serves the real page (placeholders filled, real CSP) so the
// browser enforces both the CSP and CORS exactly as in production.
func newPRLinkPage(t *testing.T, occultFor func(pageOrigin string) (*fakeOccult, string), stageMode ...bool) (*chromePage, *fakeOccult) {
	t.Helper()
	var origin string
	var stage string
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", cspHeaderFor("testnonce", origin, stage))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(renderIndexPage("testnonce", origin, stage))
	})
	mux.HandleFunc("/assets/", handleAsset)
	mux.Handle("/fonts/", http.FileServerFS(fontsFS))
	mux.HandleFunc("/api/sessions", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"machine":"local","sessions":[]}`) })
	mux.Handle("/echo", websocket.Handler(func(ws *websocket.Conn) { _, _ = io.Copy(ws, ws) }))
	server := httptest.NewUnstartedServer(mux)
	pageOrigin := "http://" + server.Listener.Addr().String()
	fake, configured := occultFor(pageOrigin)
	origin = configured
	if len(stageMode) > 0 && stageMode[0] {
		stage, origin = configured, ""
	}
	server.Start()
	t.Cleanup(server.Close)
	page := openChromePage(t, server.URL)
	page.call(t, "Emulation.setDeviceMetricsOverride", map[string]interface{}{"width": 390, "height": 844, "deviceScaleFactor": 2, "mobile": true})
	page.waitFor(t, `typeof addAgentMsg === 'function' && typeof showToast === 'function'`)
	return page, fake
}

// withOccult starts the fake and configures the page with its origin.
func withOccult(t *testing.T, respond func(f *fakeOccult) func(http.ResponseWriter, *http.Request)) (*chromePage, *fakeOccult) {
	t.Helper()
	return newPRLinkPage(t, func(pageOrigin string) (*fakeOccult, string) {
		f := newFakeOccult(t, pageOrigin)
		f.respond = respond(f)
		return f, f.server.URL
	})
}

const prLinkMarkdown = `[Pull request 12](https://github.com/o/r/pull/12)`

func showPRLink(t *testing.T, page *chromePage, markdown string) {
	t.Helper()
	page.eval(t, fmt.Sprintf(`showChat(); messagesEl.innerHTML = ''; window.__seen = []; window.__sawClicks = 0;
		addAgentMsg(%q);
		document.addEventListener('click', e => { window.__sawClicks++; window.__seen.push(e.defaultPrevented); e.preventDefault(); });
		true`, markdown))
}

func clickLink(t *testing.T, page *chromePage, selector string, modifiers int) {
	t.Helper()
	// The chat scrolls itself after a message is added; click only once the
	// link has stopped moving and is what sits under the pointer.
	probe := fmt.Sprintf(`(() => { const a = document.querySelector(%q); a.scrollIntoView({block:'center'});
		const r = a.getBoundingClientRect(); const x = r.left + r.width/2, y = r.top + r.height/2;
		return {x, y, hit: document.elementFromPoint(x, y) === a || a.contains(document.elementFromPoint(x, y))}; })()`, selector)
	var pos map[string]interface{}
	for i := 0; i < 40; i++ {
		prev := page.evalObject(t, probe)
		time.Sleep(50 * time.Millisecond)
		pos = page.evalObject(t, probe)
		if prev["x"] == pos["x"] && prev["y"] == pos["y"] && pos["hit"] == true {
			break
		}
	}
	for _, kind := range []string{"mousePressed", "mouseReleased"} {
		page.call(t, "Input.dispatchMouseEvent", map[string]interface{}{
			"type": kind, "x": pos["x"], "y": pos["y"], "button": "left", "clickCount": 1, "modifiers": modifiers,
		})
	}
}

const toastMsgJS = `(() => { const t = document.getElementById('toast'); return t && t.classList.contains('visible') && t.childNodes[0] ? t.childNodes[0].textContent : ''; })()`

func waitToast(t *testing.T, page *chromePage, msg string) {
	t.Helper()
	page.waitFor(t, fmt.Sprintf(`%s === %q`, toastMsgJS, msg))
}

func TestPRLinkMarkup(t *testing.T) {
	const legacy = `<p><a href="https://github.com/o/r/pull/12" target="_blank" rel="noopener">Pull request 12</a></p>`
	const tagged = `<p><a href="https://github.com/o/r/pull/12" target="_blank" rel="noopener" data-pr-link>Pull request 12</a></p>`
	t.Run("on", func(t *testing.T) {
		page, _ := withOccult(t, func(f *fakeOccult) func(http.ResponseWriter, *http.Request) {
			return f.reply(200, occultAccepted(1))
		})
		render := func(md string) string { return page.eval(t, fmt.Sprintf(`renderMarkdown(%q)`, md)).(string) }
		if got := render(prLinkMarkdown); got != tagged {
			t.Fatalf("pull request link markup:\n got %s\nwant %s", got, tagged)
		}
		if got := render(`[PR](https://git.example.com/o/r/pulls/3?x=1)`); !strings.Contains(got, " data-pr-link>") {
			t.Fatalf("pulls/<n> link not tagged: %s", got)
		}
		for _, md := range []string{
			`[i](https://github.com/o/r/issues/12)`,
			`[p](https://github.com/o/r/pull/abc)`,
			`[p](https://github.com/o/pull/12)`,
			`[p](http://github.com/o/r/pull/12)`,
			`[p](https://github.com/o/r/extra/pull/12)`,
		} {
			if got := render(md); strings.Contains(got, "data-pr-link") {
				t.Errorf("%s must not be tagged: %s", md, got)
			}
		}
		// Existing sanitizing is untouched: quotes stay escaped, no attribute injection.
		got := render(`[x](https://github.com/o/r/pull/1"onmouseover="alert(1))`)
		if strings.Contains(got, `"onmouseover`) || !strings.Contains(got, "&quot;") {
			t.Fatalf("URL escaping weakened: %s", got)
		}
	})
	t.Run("off", func(t *testing.T) {
		page, _ := newPRLinkPage(t, func(string) (*fakeOccult, string) { return nil, "" })
		if got := page.eval(t, fmt.Sprintf(`renderMarkdown(%q)`, prLinkMarkdown)).(string); got != legacy {
			t.Fatalf("link markup changed with the feature off:\n got %s\nwant %s", got, legacy)
		}
	})
}

// The accept and reject cases are copied from TestParse and TestParseRejects
// in Occult's internal/prlink/prlink_test.go, so the page marks exactly the
// links Occult accepts.  Closest existing case: TestPRLinkMarkup, which checks
// the rendered markup for a few links; this one tables the rule itself.
func TestPRLinkMatcherMirrorsOccult(t *testing.T) {
	page, _ := withOccult(t, func(f *fakeOccult) func(http.ResponseWriter, *http.Request) {
		return f.reply(200, occultAccepted(1))
	})
	accept := []string{
		"https://omphalos.io/mr-x/casa/pulls/12",
		"https://omphalos.io/mr-x/casa/pulls/12/files",
		"https://omphalos.io/mr-x/casa/pulls/12/commits",
		"https://omphalos.io/mr-x/casa/pulls/12#issuecomment-3",
		"https://omphalos.io/mr-x/casa/pulls/12/",
		"https://OMPHALOS.io/mr-x/casa/pulls/12",
		"https://github.com/owner/repo/pull/7",
		"https://github.com/owner/repo/pull/7/files",
		"https://GitHub.com/Owner/Repo/pull/7",
		// Not in Occult's table, but accepted by the same rule there.
		"https://git.example.com/o/r/pulls/3?x=1",
		"https://omphalos.io:3001/mr-x/casa/pulls/12",
	}
	reject := []string{
		"",
		"http://omphalos.io/mr-x/casa/pulls/12",
		"omphalos.io/mr-x/casa/pulls/12",
		"https://omphalos.io/mr-x/casa/pulls/abc",
		"https://omphalos.io/mr-x/casa/pulls/0",
		"https://omphalos.io/mr-x/casa/pulls/-3",
		"https://omphalos.io/mr-x/casa/pulls/+3",
		"https://omphalos.io/mr-x/casa/pulls/99999999999999999999",
		"https://github.com/owner/repo/issues/7",
		"https://github.com/owner/repo/pulls/7",
		"https://omphalos.io/mr-x/casa/pull/12",
		"https://omphalos.io/mr-x/casa/pulls/12/checks",
		"https://omphalos.io/mr-x/casa/pulls/12/files/more",
		"https://user@omphalos.io/mr-x/casa/pulls/12",
		"https://user:pw@omphalos.io/mr-x/casa/pulls/12",
		"https://omphalos.io/mr-x/casa/pulls/12#" + strings.Repeat("a", 2048),
		"https://omphalos.io/-mr/casa/pulls/12",
		"https://omphalos.io/mr-x/-casa/pulls/12",
		"https://omphalos.io/../casa/pulls/12",
		"https://omphalos.io/mr-x/./pulls/12",
		"https://omphalos.io/mr%20x/casa/pulls/12",
		"https://omphalos.io/mr-x/ca$a/pulls/12",
		"https://omphalos.io/mr-x%2Fcasa/pulls/12",
		"https://omphalos.io/mr-x//pulls/12",
		"https://-oops.io/mr-x/casa/pulls/12",
		"https:///mr-x/casa/pulls/12",
		// The old pattern's gaps: no end anchor, path word not tied to host.
		"https://github.com/o/r/pull/12abc",
		"https://github.com/o/r/pull/12/checks",
		"https://omphalos.io/mr-x/casa/PULLS/12",
		"https://omphalos.io/mr-x/casa/pulls/12/FILES",
	}
	check := func(url string, want bool) {
		if got := page.eval(t, fmt.Sprintf(`isOccultPrLink(%q)`, url)); got != want {
			t.Errorf("isOccultPrLink(%q) = %v, want %v", url, got, want)
		}
	}
	for _, u := range accept {
		check(u, true)
	}
	for _, u := range reject {
		check(u, false)
	}
}

func TestPRLinkHandoffToasts(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		toast      string
		wantAction bool
	}{
		{"accepted notified 1", 200, occultAccepted(1), "Sent to Occult", false},
		{"accepted notified 0", 200, occultAccepted(0), "Sent. Open Occult to view", false},
		{"project not registered", 404, occultError("pr_project_not_registered"), "Not an Occult project", true},
		{"not found", 404, occultError("pr_not_found"), "Pull request not found", true},
		{"remote unavailable", 503, occultError("pr_remote_unavailable"), "Occult unavailable", true},
		{"unsupported url", 400, occultError("unsupported_url"), "Occult unavailable", true},
		{"not authorized", 401, occultError("unauthorized"), "Occult unavailable", true},
		{"forbidden origin", 403, occultError("forbidden_origin"), "Occult unavailable", true},
		{"internal error", 500, occultError("internal_error"), "Occult unavailable", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page, fake := withOccult(t, func(f *fakeOccult) func(http.ResponseWriter, *http.Request) {
				return f.reply(tc.status, tc.body)
			})
			long := strings.Repeat("x", 200)
			showPRLink(t, page, "[Pull request "+long+"](https://github.com/o/r/pull/12)")
			page.eval(t, `document.cookie = 'sid=secret-cookie; path=/'; true`)
			clickLink(t, page, "a[data-pr-link]", 0)
			waitToast(t, page, tc.toast)

			if n := fake.postCount(); n != 1 {
				t.Fatalf("Occult received %d posts, want 1", n)
			}
			post := fake.posts[0]
			if len(post.body) != 2 || post.body["url"] != "https://github.com/o/r/pull/12" {
				t.Errorf("body = %v, want only url and label", post.body)
			}
			if label, _ := post.body["label"].(string); len([]rune(label)) != 120 || !strings.HasPrefix(label, "Pull request xxx") {
				t.Errorf("label = %q (%d runes), want 120 runes of the link text", label, len([]rune(label)))
			}
			if post.contentType != "application/json" {
				t.Errorf("Content-Type = %q", post.contentType)
			}
			if ref := post.headers.Get("Referer"); ref != "" {
				t.Errorf("Referer leaked to Occult: %q", ref)
			}
			if post.cookie != "" {
				t.Errorf("cookies leaked to Occult: %q", post.cookie)
			}
			for name := range post.headers {
				if strings.HasPrefix(strings.ToLower(name), "x-") || strings.EqualFold(name, "Authorization") {
					t.Errorf("unexpected custom header %s", name)
				}
			}
			if intercepted := page.eval(t, `window.__seen[0]`); intercepted != true {
				t.Errorf("plain tap was not intercepted by the app: defaultPrevented seen=%v", intercepted)
			}

			action := page.eval(t, `(() => { const a = document.querySelector('#toast a'); return a ? {href: a.href, target: a.target, rel: a.rel, label: a.getAttribute('aria-label') || '', pr: a.hasAttribute('data-pr-link')} : null; })()`)
			if !tc.wantAction {
				if action != nil {
					t.Fatalf("success toast has an action: %v", action)
				}
				return
			}
			a, _ := action.(map[string]interface{})
			if a == nil || a["href"] != "https://github.com/o/r/pull/12" || a["target"] != "_blank" || a["rel"] != "noopener" || a["label"] == "" || a["pr"] != false {
				t.Fatalf("toast action = %v", action)
			}
			if pe := page.eval(t, `getComputedStyle(document.getElementById('toast')).pointerEvents`); pe == "none" {
				t.Error("toast with an action must be tappable (pointer-events)")
			}
			if saveShot := os.Getenv("SYZYGY_PR_TOAST_SHOT"); saveShot != "" && tc.name == "remote unavailable" {
				savePageShot(t, page, saveShot)
			}
		})
	}
}

func savePageShot(t *testing.T, page *chromePage, path string) {
	t.Helper()
	var shot struct{ Data string }
	if err := json.Unmarshal(page.call(t, "Page.captureScreenshot", map[string]interface{}{"format": "png"}), &shot); err != nil {
		t.Fatal(err)
	}
	data, err := base64.StdEncoding.DecodeString(shot.Data)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPRLinkHandoffTimesOutAtTapBudget(t *testing.T) {
	page, fake := withOccult(t, func(f *fakeOccult) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-f.release:
			}
		}
	})
	showPRLink(t, page, prLinkMarkdown)
	start := time.Now()
	clickLink(t, page, "a[data-pr-link]", 0)
	waitToast(t, page, "Occult unavailable")
	elapsed := time.Since(start)
	if elapsed < 2400*time.Millisecond || elapsed > 4*time.Second {
		t.Fatalf("timeout toast after %v, want about 2.5s", elapsed)
	}
	if fake.postCount() != 1 {
		t.Fatalf("posts = %d, want 1", fake.postCount())
	}
}

func TestPRLinkSecondTapWhileInFlightIsIgnored(t *testing.T) {
	gate := make(chan struct{})
	page, fake := withOccult(t, func(f *fakeOccult) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, occultAccepted(1))
		}
	})
	showPRLink(t, page, prLinkMarkdown)
	clickLink(t, page, "a[data-pr-link]", 0)
	deadline := time.Now().Add(3 * time.Second)
	for fake.postCount() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	clickLink(t, page, "a[data-pr-link]", 0)
	page.waitFor(t, `window.__sawClicks === 2`)
	if pe := page.eval(t, `window.__seen[1]`); pe != true {
		t.Errorf("second tap was not default-prevented (would open the link): %v", pe)
	}
	close(gate)
	waitToast(t, page, "Sent to Occult")
	if n := fake.postCount(); n != 1 {
		t.Fatalf("posts = %d, want 1", n)
	}
}

func TestPRLinkModifiedClicksAreNotIntercepted(t *testing.T) {
	page, fake := withOccult(t, func(f *fakeOccult) func(http.ResponseWriter, *http.Request) {
		return f.reply(200, occultAccepted(1))
	})
	showPRLink(t, page, prLinkMarkdown)
	// Synthetic events: on macOS a real ctrl-click is a context-menu gesture
	// and never produces a click event.
	page.eval(t, `(() => { const a = document.querySelector('a[data-pr-link]');
		for (const m of [{altKey: true}, {ctrlKey: true}, {metaKey: true}, {shiftKey: true}, {button: 1}, {button: 2}])
			a.dispatchEvent(new MouseEvent('click', Object.assign({bubbles: true, cancelable: true, button: 0}, m)));
		return true; })()`)
	if n := page.eval(t, `window.__sawClicks`); n != float64(6) {
		t.Fatalf("saw %v clicks, want 6", n)
	}
	seen := page.eval(t, `window.__seen`).([]interface{})
	for i, v := range seen {
		if v != false {
			t.Errorf("click %d was default-prevented by the app", i)
		}
	}
	time.Sleep(300 * time.Millisecond)
	if n := fake.postCount(); n != 0 {
		t.Fatalf("modified clicks produced %d handoffs", n)
	}
	if text := page.eval(t, toastMsgJS); text != "" {
		t.Fatalf("toast shown for modified click: %v", text)
	}
}

func TestPRLinkFeatureOffLeavesClicksAlone(t *testing.T) {
	page, _ := newPRLinkPage(t, func(string) (*fakeOccult, string) { return nil, "" })
	showPRLink(t, page, prLinkMarkdown)
	if pr := page.eval(t, `document.querySelector('a[href*="/pull/12"]').hasAttribute('data-pr-link')`); pr != false {
		t.Fatal("link tagged with the feature off")
	}
	clickLink(t, page, `a[href*="/pull/12"]`, 0)
	page.waitFor(t, `window.__sawClicks === 1`)
	if seen := page.eval(t, `window.__seen[0]`); seen != false {
		t.Fatal("app intercepted a link click with the feature off")
	}
	if text := page.eval(t, toastMsgJS); text != "" {
		t.Fatalf("toast shown with the feature off: %v", text)
	}
}

func TestShowToastDurationsAndAction(t *testing.T) {
	page, _ := newPRLinkPage(t, func(string) (*fakeOccult, string) { return nil, "" })
	delays := page.eval(t, `(() => {
		const orig = window.setTimeout, out = [];
		let hide;
		window.setTimeout = (f, d) => { out.push(d); hide = f; return orig(f, d); };
		showToast('plain');
		const a = document.createElement('a'); a.textContent = 'Open';
		showToast('with action', a);
		const t = document.getElementById('toast');
		const before = {visible: t.classList.contains('visible'), pe: getComputedStyle(t).pointerEvents};
		hide();
		const after = {visible: t.classList.contains('visible'), pe: getComputedStyle(t).pointerEvents,
			links: t.querySelectorAll('a').length, hasAction: t.classList.contains('has-action')};
		showToast('plain again');
		window.setTimeout = orig;
		return {delays: out, links: document.querySelectorAll('#toast a').length, before, after};
	})()`).(map[string]interface{})
	d := delays["delays"].([]interface{})
	if len(d) != 3 || d[0] != float64(1500) || d[1].(float64) < 6000 || d[2] != float64(1500) {
		t.Fatalf("toast durations = %v, want plain 1500 and action >= 6000", d)
	}
	before, after := delays["before"].(map[string]interface{}), delays["after"].(map[string]interface{})
	if before["visible"] != true || before["pe"] != "auto" {
		t.Fatalf("visible action toast = %v, want tappable", before)
	}
	if after["visible"] != false || after["pe"] != "none" || after["links"] != float64(0) || after["hasAction"] != false {
		t.Fatalf("hidden action toast = %v, want inert with no link", after)
	}
	if delays["links"] != float64(0) {
		t.Fatal("a later plain toast kept the previous action")
	}
}

// The /echo endpoint stands in for /ws: the Content-Security-Policy treats
// every same-origin WebSocket the same, whatever its path.
// With connect-src 'self' <origin> in force, the app's own WebSocket must
// still connect: default-src no longer governs it once connect-src exists.
func TestCSPConnectSrcKeepsOwnWebSocketWorking(t *testing.T) {
	page, _ := withOccult(t, func(f *fakeOccult) func(http.ResponseWriter, *http.Request) {
		return f.reply(200, occultAccepted(1))
	})
	if csp := page.eval(t, `fetch(location.href).then(r => r.headers.get('content-security-policy'))`).(string); !strings.Contains(csp, "connect-src 'self' http://127.0.0.1:") {
		t.Fatalf("page CSP has no connect-src: %s", csp)
	}
	got := page.eval(t, `new Promise(res => { const s = new WebSocket('ws://' + location.host + '/echo');
		s.onopen = () => s.send('ping'); s.onmessage = e => { res(e.data); s.close(); }; s.onerror = () => res('error'); })`)
	if got != "ping" {
		t.Fatalf("same-origin WebSocket under connect-src: %v", got)
	}
	blocked := page.eval(t, `fetch('http://127.0.0.2:9/api/handoff', {mode:'no-cors'}).then(() => 'allowed', () => 'blocked')`)
	if blocked != "blocked" {
		t.Fatalf("an unlisted origin was reachable: %v", blocked)
	}
}

// Closest: TestPRLinkHandoffToasts. File links carry filesystem context and
// must never offer a web fallback or reinterpret another machine's paths.
func TestFileLinkHandoff(t *testing.T) {
	page, fake := withOccult(t, func(f *fakeOccult) func(http.ResponseWriter, *http.Request) {
		return f.reply(200, `{"accepted":true,"notified":1}`)
	})
	page.eval(t, `projectCwd='/work/project'; HUB_MACHINE='local'; currentSockMachine=''; true`)
	showPRLink(t, page, `[Production design](/work/project/docs/design.md:12)`)
	if page.eval(t, `document.querySelector('a[data-file-link]')?.textContent`) != "Production design" {
		t.Fatal("file link label lost or not clickable")
	}
	// Switching chats after rendering must not change the source context.
	page.eval(t, `projectCwd='/different'; currentSockMachine='other'; true`)
	clickLink(t, page, "a[data-file-link]", 0)
	waitToast(t, page, "Sent to Occult")
	if fake.postCount() != 1 {
		t.Fatal("file not sent once")
	}
	got := fake.posts[0].body
	if got["path"] != "/work/project/docs/design.md" || got["cwd"] != "/work/project" || got["machine"] != "" {
		t.Fatalf("wrong context: %v", got)
	}
	page.eval(t, `HUB_MACHINE=''; currentSockMachine='other'; true`)
	showPRLink(t, page, `[Remote file](/work/project/docs/design.md)`)
	clickLink(t, page, "a[data-file-link]", 0)
	waitToast(t, page, "This file is on another machine")
	if fake.postCount() != 1 {
		t.Fatal("remote path sent to local Occult")
	}
}

func TestFileLinkMarkupAndFailures(t *testing.T) {
	page, fake := withOccult(t, func(f *fakeOccult) func(http.ResponseWriter, *http.Request) {
		return f.reply(404, occultError("not_found"))
	})
	page.eval(t, `projectCwd='/work/project'; true`)
	for _, md := range []string{"`[example](/work/example.md)`", "```text\n[example](/work/example.md)\n```", "[bad](javascript:alert)", "[bad](//host/file.md)"} {
		got := page.eval(t, fmt.Sprintf(`renderMarkdown(%q).includes('data-file-link')`, md))
		if got != false {
			t.Errorf("unsafe or code destination made clickable: %s", md)
		}
	}
	showPRLink(t, page, "[`Plan`](docs/plan%20%26%20notes.md)")
	if page.eval(t, `document.querySelector('a[data-file-link]')?.textContent`) != "Plan" {
		t.Fatal("inline-code link label was broken")
	}
	clickLink(t, page, "a[data-file-link]", 0)
	waitToast(t, page, "File not found")
	if fake.posts[0].body["path"] != "docs/plan & notes.md" {
		t.Fatalf("encoded path changed: %v", fake.posts[0].body)
	}
	if page.eval(t, `document.querySelector('#toast a')!==null`) == true {
		t.Fatal("file error offered a broken browser fallback")
	}
}
