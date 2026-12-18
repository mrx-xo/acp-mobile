package main

// Closest cases are the PR link tests. Reuse their browser/CORS harness;
// Stage's exact fragment routes and browser fallback have a distinct contract.
import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func stageLinkPage(t *testing.T, status int, body string) (*chromePage, *fakeOccult) {
	return newPRLinkPage(t, func(origin string) (*fakeOccult, string) {
		fake := newFakeOccult(t, origin)
		fake.respond = fake.reply(status, body)
		return fake, fake.server.URL
	}, true)
}

func TestStageLinkHandoff(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body, toast string
		fallback    bool
	}{
		{"notified", 200, `{"accepted":true,"notified":1}`, "Sent to Stage", false},
		{"manual launch", 200, `{"accepted":true,"notified":0}`, "Sent. Open Stage to view", false},
		{"retired", 404, `{"error":{"code":"not_found"}}`, "Stage preview is no longer available", true},
		{"down", 503, `{}`, "Stage unavailable", true},
		{"malformed success", 200, `{"notified":1}`, "Stage unavailable", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page, fake := stageLinkPage(t, tc.status, tc.body)
			showPRLink(t, page, `[Amber Cobra](http://127.0.0.1:8795/#show=preview&view=phone)`)
			page.eval(t, `document.cookie='example=private; path=/'; true`)
			clickLink(t, page, "a[data-stage-link]", 0)
			waitToast(t, page, tc.toast)
			fake.mu.Lock()
			defer fake.mu.Unlock()
			if len(fake.posts) != 1 {
				t.Fatalf("got %d handoffs", len(fake.posts))
			}
			post := fake.posts[0]
			want := fake.server.URL + "/#show=preview&view=phone"
			if len(post.body) != 1 || post.body["url"] != want || post.cookie != "" || post.headers.Get("Referer") != "" {
				t.Fatalf("unexpected handoff: %+v", post)
			}
			if fake.preflght == 0 {
				t.Fatal("CORS preflight not exercised")
			}
			if tc.fallback {
				got := page.eval(t, `document.querySelector('#toast a').href`)
				if got != want {
					t.Fatalf("fallback = %v; want phone-reachable %s", got, want)
				}
			}
		})
	}
}

func TestStageLinkRoutingBoundaries(t *testing.T) {
	page, fake := stageLinkPage(t, 200, `{"accepted":true,"notified":1}`)
	if got := page.eval(t, `renderMarkdown('http://127.0.0.1:8795/#show=preview&view=phone')`).(string); !strings.Contains(got, "data-stage-link") {
		t.Fatal("standalone Stage URL is not tappable")
	}
	for _, route := range []string{fake.server.URL + "/#show=preview", "http://localhost:8795/#show=preview&view=phone", fake.server.URL + "/#show=preview&view=screen%2Fone"} {
		if page.eval(t, fmt.Sprintf(`isStageLink(%q)`, route)) != true {
			t.Errorf("valid route rejected: %s", route)
		}
	}
	for _, route := range []string{"https://example.com/#show=x", fake.server.URL + "/", fake.server.URL + "/s/x", fake.server.URL + "/?authkey=x#show=x", fake.server.URL + "/#show=x&show=y", fake.server.URL + "/#show=x&view=", fake.server.URL + "/#show=x&other=y", fake.server.URL + "/#show=x&view=a%0Ab", fake.server.URL + "/#show=../x"} {
		if page.eval(t, fmt.Sprintf(`isStageLink(%q)`, route)) != false {
			t.Errorf("invalid route accepted: %s", route)
		}
	}
	for _, md := range []string{"`[Preview](http://127.0.0.1:8795/#show=x)`", "```\n[Preview](http://127.0.0.1:8795/#show=x)\n```"} {
		if got := page.eval(t, fmt.Sprintf(`renderMarkdown(%q)`, md)).(string); strings.Contains(got, "data-stage-link") {
			t.Errorf("code example became a handoff: %s", got)
		}
	}
	showPRLink(t, page, `[Preview](http://127.0.0.1:8795/#show=x)`)
	clickLink(t, page, "a[data-stage-link]", 2) // Control-click stays a browser gesture.
	if fake.postCount() != 0 {
		t.Fatal("modified click handed off")
	}
	off, _ := newPRLinkPage(t, func(string) (*fakeOccult, string) { return nil, "" }, true)
	if got := off.eval(t, `renderMarkdown('[Preview](http://127.0.0.1:8795/#show=x)')`).(string); strings.Contains(got, "data-stage-link") {
		t.Fatal("disabled feature intercepted links")
	}
}

func TestStageLinkBusyTimeoutAndRetry(t *testing.T) {
	page, fake := newPRLinkPage(t, func(origin string) (*fakeOccult, string) {
		f := newFakeOccult(t, origin)
		f.respond = func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-f.release:
			}
		}
		return f, f.server.URL
	}, true)
	showPRLink(t, page, `[Preview](http://127.0.0.1:8795/#show=x&view=phone)`)
	page.eval(t, `document.querySelector('[data-stage-link]').click(); document.querySelector('[data-stage-link]').click(); true`)
	waitToast(t, page, "Still sending to Stage…")
	waitToast(t, page, "Stage unavailable")
	if fake.postCount() != 1 {
		t.Fatalf("duplicate sends: %d", fake.postCount())
	}
	page.eval(t, `document.querySelector('[data-stage-link]').click(); true`)
	waitToast(t, page, "Sending to Stage…")
	waitToast(t, page, "Stage unavailable")
	if fake.postCount() != 2 {
		t.Fatal("retry not sent")
	}
}

func TestStageOriginConfiguration(t *testing.T) {
	previous := stageOrigin
	t.Cleanup(func() { stageOrigin = previous })
	for _, tc := range []struct{ input, want string }{
		{"https://stage.example/", "https://stage.example"}, {"", ""}, {"https://stage.example/path", ""}, {"https://stage.example; script-src *", ""},
	} {
		t.Setenv("SYZYGY_STAGE_ORIGIN", tc.input)
		initStageOrigin()
		if stageOrigin != tc.want {
			t.Errorf("origin %q = %q", tc.input, stageOrigin)
		}
	}
	page := string(renderIndexPage("test", "https://occult.example", "https://stage.example"))
	if strings.Contains(page, "__STAGE_ORIGIN__") || !strings.Contains(page, `("https://stage.example")`) {
		t.Fatal("Stage origin missing from page")
	}
	got := cspHeaderFor("test", "https://occult.example", "https://stage.example")
	if !strings.HasSuffix(got, "connect-src 'self' https://occult.example https://stage.example") {
		t.Fatal(got)
	}
}
