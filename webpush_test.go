package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"
)

func isolatedHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	resetWebPushState()
	return home
}

func TestLoadOrCreateVAPIDPersistsPrivateKeypair(t *testing.T) {
	home := isolatedHome(t)
	first, err := loadOrCreateVAPID()
	if err != nil {
		t.Fatal(err)
	}
	if first.PublicKey == "" || first.PrivateKey == "" {
		t.Fatalf("empty keypair: %+v", first)
	}
	info, err := os.Stat(filepath.Join(home, ".acp-mobile", "vapid.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("vapid.json mode = %o, want 0600", info.Mode().Perm())
	}
	second, err := loadOrCreateVAPID()
	if err != nil {
		t.Fatal(err)
	}
	if second != first {
		t.Fatalf("second load regenerated keys: %+v vs %+v", second, first)
	}
}

func TestSubscriptionStoreKeyedByEndpoint(t *testing.T) {
	home := isolatedHome(t)
	a := webpush.Subscription{Endpoint: "https://push.example/a", Keys: webpush.Keys{Auth: "a1", P256dh: "p1"}}
	b := webpush.Subscription{Endpoint: "https://push.example/b", Keys: webpush.Keys{Auth: "b1", P256dh: "p2"}}
	if err := addSubscription(a); err != nil {
		t.Fatal(err)
	}
	if err := addSubscription(b); err != nil {
		t.Fatal(err)
	}
	// Re-adding the same endpoint replaces, never duplicates.
	a.Keys.Auth = "a2"
	if err := addSubscription(a); err != nil {
		t.Fatal(err)
	}
	subs := loadSubscriptions()
	if len(subs) != 2 {
		t.Fatalf("got %d subscriptions, want 2: %+v", len(subs), subs)
	}
	if subs[a.Endpoint].Keys.Auth != "a2" {
		t.Fatalf("re-add did not replace keys: %+v", subs[a.Endpoint])
	}
	info, err := os.Stat(filepath.Join(home, ".acp-mobile", "push-subscriptions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("subscriptions mode = %o, want 0600", info.Mode().Perm())
	}
	if err := removeSubscription(a.Endpoint); err != nil {
		t.Fatal(err)
	}
	subs = loadSubscriptions()
	if _, ok := subs[a.Endpoint]; ok || len(subs) != 1 {
		t.Fatalf("remove failed: %+v", subs)
	}
}

func TestLoadSubscriptionsMissingFileIsEmpty(t *testing.T) {
	isolatedHome(t)
	if subs := loadSubscriptions(); len(subs) != 0 {
		t.Fatalf("missing file should yield no subscriptions, got %+v", subs)
	}
}

func TestHandlePushKeyReturnsVAPIDPublicKey(t *testing.T) {
	isolatedHome(t)
	keys, err := loadOrCreateVAPID()
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	handlePushKey(w, httptest.NewRequest(http.MethodGet, "/api/push-key", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body)
	}
	var resp struct {
		PublicKey string `json:"publicKey"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.PublicKey != keys.PublicKey {
		t.Fatalf("publicKey = %q, want %q", resp.PublicKey, keys.PublicKey)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
}

func TestHandlePushSubscribeStoresAndUnsubscribes(t *testing.T) {
	isolatedHome(t)
	body := `{"subscription":{"endpoint":"https://push.example/x","keys":{"auth":"a","p256dh":"p"}}}`
	w := httptest.NewRecorder()
	handlePushSubscribe(w, httptest.NewRequest(http.MethodPost, "/api/push-subscribe", strings.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("subscribe status = %d: %s", w.Code, w.Body)
	}
	if subs := loadSubscriptions(); subs["https://push.example/x"].Keys.P256dh != "p" {
		t.Fatalf("subscription not stored: %+v", subs)
	}

	w = httptest.NewRecorder()
	handlePushSubscribe(w, httptest.NewRequest(http.MethodPost, "/api/push-subscribe",
		strings.NewReader(`{"unsubscribe":true,"subscription":{"endpoint":"https://push.example/x"}}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("unsubscribe status = %d: %s", w.Code, w.Body)
	}
	if subs := loadSubscriptions(); len(subs) != 0 {
		t.Fatalf("unsubscribe left %+v", subs)
	}
}

func TestHandlePushSubscribeDeleteRemoves(t *testing.T) {
	isolatedHome(t)
	if err := addSubscription(webpush.Subscription{Endpoint: "https://push.example/d", Keys: webpush.Keys{Auth: "a", P256dh: "p"}}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	handlePushSubscribe(w, httptest.NewRequest(http.MethodDelete, "/api/push-subscribe",
		strings.NewReader(`{"subscription":{"endpoint":"https://push.example/d"}}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("delete status = %d: %s", w.Code, w.Body)
	}
	if subs := loadSubscriptions(); len(subs) != 0 {
		t.Fatalf("delete left %+v", subs)
	}
}

func TestHandlePushSubscribeRejectsBadInput(t *testing.T) {
	isolatedHome(t)
	cases := map[string]string{
		"no endpoint":   `{"subscription":{"keys":{"auth":"a","p256dh":"p"}}}`,
		"no keys":       `{"subscription":{"endpoint":"https://push.example/x"}}`,
		"http endpoint": `{"subscription":{"endpoint":"http://push.example/x","keys":{"auth":"a","p256dh":"p"}}}`,
		"not json":      `nope`,
	}
	for name, body := range cases {
		w := httptest.NewRecorder()
		handlePushSubscribe(w, httptest.NewRequest(http.MethodPost, "/api/push-subscribe", strings.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", name, w.Code)
		}
	}
	w := httptest.NewRecorder()
	handlePushSubscribe(w, httptest.NewRequest(http.MethodGet, "/api/push-subscribe", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET status = %d, want 405", w.Code)
	}
}

type fakeSend struct {
	calls  []fakeSendCall
	status map[string]int // endpoint -> status, default 201
}

type fakeSendCall struct {
	endpoint string
	message  []byte
	opts     *webpush.Options
}

func (f *fakeSend) send(_ context.Context, message []byte, s *webpush.Subscription, opts *webpush.Options) (*http.Response, error) {
	f.calls = append(f.calls, fakeSendCall{s.Endpoint, message, opts})
	code := f.status[s.Endpoint]
	if code == 0 {
		code = http.StatusCreated
	}
	return &http.Response{StatusCode: code, Body: io.NopCloser(bytes.NewReader(nil))}, nil
}

func useFakeSend(t *testing.T) *fakeSend {
	t.Helper()
	f := &fakeSend{status: map[string]int{}}
	prev := webpushSend
	webpushSend = f.send
	t.Cleanup(func() { webpushSend = prev })
	return f
}

func TestHandleNotifyFansOutToEverySubscription(t *testing.T) {
	isolatedHome(t)
	if _, err := loadOrCreateVAPID(); err != nil {
		t.Fatal(err)
	}
	f := useFakeSend(t)
	for _, ep := range []string{"https://push.example/1", "https://push.example/2"} {
		if err := addSubscription(webpush.Subscription{Endpoint: ep, Keys: webpush.Keys{Auth: "a", P256dh: "p"}}); err != nil {
			t.Fatal(err)
		}
	}
	body := `{"bufferName":"Claude Agent @ home-lab","title":"home-lab","message":"Finished"}`
	w := httptest.NewRecorder()
	handleNotify(w, httptest.NewRequest(http.MethodPost, "/api/notify", strings.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if len(f.calls) != 2 {
		t.Fatalf("sent %d pushes, want 2", len(f.calls))
	}
	var payload struct {
		Title      string `json:"title"`
		Body       string `json:"body"`
		BufferName string `json:"bufferName"`
		Tag        string `json:"tag"`
	}
	if err := json.Unmarshal(f.calls[0].message, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Title != "home-lab" || payload.Body != "Finished" ||
		payload.BufferName != "Claude Agent @ home-lab" || payload.Tag != "Claude Agent @ home-lab" {
		t.Fatalf("payload = %+v", payload)
	}
	opts := f.calls[0].opts
	if opts.VAPIDPublicKey == "" || opts.VAPIDPrivateKey == "" || opts.Subscriber == "" {
		t.Fatalf("VAPID options incomplete: %+v", opts)
	}
	if opts.TTL <= 0 {
		t.Fatalf("TTL must be positive, got %d", opts.TTL)
	}
	var resp struct {
		Sent int `json:"sent"`
	}
	json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Sent != 2 {
		t.Fatalf("sent = %d, want 2: %s", resp.Sent, w.Body)
	}
}

func TestHandleNotifyDropsGoneSubscriptions(t *testing.T) {
	isolatedHome(t)
	if _, err := loadOrCreateVAPID(); err != nil {
		t.Fatal(err)
	}
	f := useFakeSend(t)
	f.status["https://push.example/gone"] = http.StatusGone
	f.status["https://push.example/missing"] = http.StatusNotFound
	for _, ep := range []string{"https://push.example/gone", "https://push.example/missing", "https://push.example/ok"} {
		if err := addSubscription(webpush.Subscription{Endpoint: ep, Keys: webpush.Keys{Auth: "a", P256dh: "p"}}); err != nil {
			t.Fatal(err)
		}
	}
	w := httptest.NewRecorder()
	handleNotify(w, httptest.NewRequest(http.MethodPost, "/api/notify",
		strings.NewReader(`{"bufferName":"b","title":"t","message":"m"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	subs := loadSubscriptions()
	if len(subs) != 1 {
		t.Fatalf("want only the live subscription left, got %+v", subs)
	}
	if _, ok := subs["https://push.example/ok"]; !ok {
		t.Fatalf("live subscription was dropped: %+v", subs)
	}
}

func TestHandleNotifyWithoutSubscriptionsIsOK(t *testing.T) {
	isolatedHome(t)
	if _, err := loadOrCreateVAPID(); err != nil {
		t.Fatal(err)
	}
	f := useFakeSend(t)
	w := httptest.NewRecorder()
	handleNotify(w, httptest.NewRequest(http.MethodPost, "/api/notify",
		strings.NewReader(`{"bufferName":"b","title":"t","message":"m"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if len(f.calls) != 0 {
		t.Fatalf("sent %d pushes with no subscriptions", len(f.calls))
	}
}

func TestHandleNotifyRejectsBadInput(t *testing.T) {
	isolatedHome(t)
	f := useFakeSend(t)
	cases := map[string]string{
		"no buffer":  `{"title":"t","message":"m"}`,
		"bad buffer": `{"bufferName":"evil\"(kill-emacs)","title":"t","message":"m"}`,
		"no message": `{"bufferName":"b","title":"t"}`,
		"not json":   `nope`,
	}
	for name, body := range cases {
		w := httptest.NewRecorder()
		handleNotify(w, httptest.NewRequest(http.MethodPost, "/api/notify", strings.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", name, w.Code)
		}
	}
	w := httptest.NewRecorder()
	handleNotify(w, httptest.NewRequest(http.MethodGet, "/api/notify", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET status = %d, want 405", w.Code)
	}
	if len(f.calls) != 0 {
		t.Fatalf("bad input still sent %d pushes", len(f.calls))
	}
}

func TestHandleNotifyTitleDefaultsToBufferName(t *testing.T) {
	isolatedHome(t)
	if _, err := loadOrCreateVAPID(); err != nil {
		t.Fatal(err)
	}
	f := useFakeSend(t)
	if err := addSubscription(webpush.Subscription{Endpoint: "https://push.example/1", Keys: webpush.Keys{Auth: "a", P256dh: "p"}}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	handleNotify(w, httptest.NewRequest(http.MethodPost, "/api/notify",
		strings.NewReader(`{"bufferName":"Codex Agent @ x","message":"m"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if !strings.Contains(string(f.calls[0].message), `"title":"Codex Agent @ x"`) {
		t.Fatalf("title did not default: %s", f.calls[0].message)
	}
}

func TestServiceWorkerRouteServesUncachedRootScoped(t *testing.T) {
	w := httptest.NewRecorder()
	handleServiceWorker(w, httptest.NewRequest(http.MethodGet, "/sw.js", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") {
		t.Fatalf("Content-Type = %q", ct)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	if swa := w.Header().Get("Service-Worker-Allowed"); swa != "/" {
		t.Fatalf("Service-Worker-Allowed = %q, want /", swa)
	}
	body := w.Body.String()
	for _, want := range []string{"addEventListener('push'", "addEventListener('notificationclick'", "showNotification", "open-session"} {
		if !strings.Contains(body, want) {
			t.Errorf("sw.js missing %q", want)
		}
	}
	if strings.Contains(body, "addEventListener('fetch'") {
		t.Error("sw.js must not install a fetch handler (no offline caching)")
	}
}

func TestManifestRouteIsStandalone(t *testing.T) {
	w := httptest.NewRecorder()
	handleManifest(w, httptest.NewRequest(http.MethodGet, "/manifest.webmanifest", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/manifest+json") {
		t.Fatalf("Content-Type = %q", ct)
	}
	var m struct {
		Display  string `json:"display"`
		StartURL string `json:"start_url"`
		Name     string `json:"name"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("manifest not JSON: %v: %s", err, w.Body)
	}
	if m.Display != "standalone" || m.StartURL != "/" || m.Name == "" {
		t.Fatalf("manifest = %+v", m)
	}
}

func TestIndexLinksManifestAndRegistersServiceWorker(t *testing.T) {
	html := string(indexHTML)
	if !strings.Contains(html, `rel="manifest"`) {
		t.Error("index.html must link the web app manifest")
	}
	if !strings.Contains(html, "serviceWorker.register(") {
		t.Error("index.html must register the service worker")
	}
}

func TestCSPAllowsSameOriginServiceWorker(t *testing.T) {
	csp := cspHeader("abc")
	if !strings.Contains(csp, "worker-src 'self'") {
		t.Fatalf("CSP must allow the service worker: %s", csp)
	}
	if !strings.Contains(csp, "script-src 'nonce-abc'") {
		t.Fatalf("CSP lost the script nonce: %s", csp)
	}
}

const serveStatusFixture = `{
  "TCP": {"443": {"HTTPS": true}},
  "Web": {
    "mrx.tail9179e0.ts.net:443": {
      "Handlers": {"/": {"Proxy": "http://127.0.0.1:8090"}}
    }
  }
}`

func TestServeURLFromStatusFindsHTTPSProxyForPort(t *testing.T) {
	if got := serveURLFromStatus([]byte(serveStatusFixture), "8090"); got != "https://mrx.tail9179e0.ts.net" {
		t.Fatalf("got %q", got)
	}
	if got := serveURLFromStatus([]byte(serveStatusFixture), "18091"); got != "" {
		t.Fatalf("other port must not match, got %q", got)
	}
	if got := serveURLFromStatus([]byte(`{}`), "8090"); got != "" {
		t.Fatalf("empty status must not match, got %q", got)
	}
	if got := serveURLFromStatus([]byte(`nope`), "8090"); got != "" {
		t.Fatalf("garbage must not match, got %q", got)
	}
}

func TestServeURLFromStatusKeepsNonDefaultHTTPSPort(t *testing.T) {
	status := `{"Web":{"mrx.tail9179e0.ts.net:8443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:8090"}}}}}`
	if got := serveURLFromStatus([]byte(status), "8090"); got != "https://mrx.tail9179e0.ts.net:8443" {
		t.Fatalf("got %q", got)
	}
}

func TestLinkURLPrefersHTTPSServe(t *testing.T) {
	if got := linkURL("https://mrx.tail9179e0.ts.net", "mrx.tail9179e0.ts.net", "8090", "K"); got != "https://mrx.tail9179e0.ts.net?authkey=K" {
		t.Fatalf("got %q", got)
	}
	if got := linkURL("", "mrx.tail9179e0.ts.net", "8090", "K"); got != "http://mrx.tail9179e0.ts.net:8090?authkey=K" {
		t.Fatalf("got %q", got)
	}
	if got := linkURL("", "", "8090", "K"); got != "http://127.0.0.1:8090?authkey=K" {
		t.Fatalf("got %q", got)
	}
}

func TestPushesSinceIsBounded(t *testing.T) {
	resetPushInbox()
	for i := 0; i < pushInboxMax+10; i++ {
		recordPush("b", "B", "m", int64(i+1))
	}
	entries := pushesSince(0)
	if len(entries) != pushInboxMax {
		t.Fatalf("got %d entries, want %d", len(entries), pushInboxMax)
	}
}

func TestHandleNotifyRecordsInboxEntryEvenWithoutSubscriptions(t *testing.T) {
	isolatedHome(t)
	resetPushInbox()
	resetPresence()
	resetParked()
	if _, err := loadOrCreateVAPID(); err != nil {
		t.Fatal(err)
	}
	useFakeSend(t)
	w := httptest.NewRecorder()
	handleNotify(w, httptest.NewRequest(http.MethodPost, "/api/notify",
		strings.NewReader(`{"bufferName":"Claude Agent @ x","title":"x","message":"Finished"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	entries := pushesSince(0)
	found := false
	for _, e := range entries {
		if e.BufferName == "Claude Agent @ x" {
			found = true
		}
	}
	if !found {
		t.Fatalf("inbox missing the notify entry: %+v", entries)
	}
}

func notifyReq(body string) *http.Request {
	return httptest.NewRequest(http.MethodPost, "/api/notify", strings.NewReader(body))
}

func TestNotifySendsApplePushWhenNoPageIsVisible(t *testing.T) {
	isolatedHome(t)
	resetPushInbox()
	resetPresence()
	resetParked()
	if _, err := loadOrCreateVAPID(); err != nil {
		t.Fatal(err)
	}
	f := useFakeSend(t)
	if err := addSubscription(webpush.Subscription{Endpoint: "https://push.example/1", Keys: webpush.Keys{Auth: "a", P256dh: "p"}}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	handleNotify(w, notifyReq(`{"bufferName":"Claude Agent @ a","title":"a","message":"Finished"}`))
	if w.Code != http.StatusOK || len(f.calls) != 1 {
		t.Fatalf("status %d, sent %d", w.Code, len(f.calls))
	}
	if len(pushesSince(0)) != 1 {
		t.Fatalf("inbox should hold the notify entry: %+v", pushesSince(0))
	}
}

func TestNotifyParksAndDeliversInAppWhenPageVisible(t *testing.T) {
	isolatedHome(t)
	resetPushInbox()
	resetPresence()
	resetParked()
	if _, err := loadOrCreateVAPID(); err != nil {
		t.Fatal(err)
	}
	f := useFakeSend(t)
	if err := addSubscription(webpush.Subscription{Endpoint: "https://push.example/1", Keys: webpush.Keys{Auth: "a", P256dh: "p"}}); err != nil {
		t.Fatal(err)
	}
	var frames []string
	defer registerPhoneSocket(func(s string) { frames = append(frames, s) })()
	setPresence(true, "Claude Agent @ other")
	w := httptest.NewRecorder()
	handleNotify(w, notifyReq(`{"bufferName":"Claude Agent @ a","title":"a","message":"Finished"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if len(f.calls) != 0 {
		t.Fatal("must not send Apple push while a page is visible")
	}
	if len(frames) != 1 || !strings.Contains(frames[0], `"acp-mobile/push"`) {
		t.Fatalf("in-app frames = %v", frames)
	}
	if !strings.Contains(w.Body.String(), `"parked":true`) {
		t.Fatalf("reply should say parked: %s", w.Body)
	}
	if !strings.Contains(w.Body.String(), `"inApp":1`) {
		t.Fatalf("reply should say inApp:1: %s", w.Body)
	}
	if len(pushesSince(0)) != 1 {
		t.Fatalf("inbox should hold the parked entry: %+v", pushesSince(0))
	}
}

func TestNotifyAboutOnScreenChatIsReadAtBirth(t *testing.T) {
	isolatedHome(t)
	resetPushInbox()
	resetPresence()
	resetParked()
	if _, err := loadOrCreateVAPID(); err != nil {
		t.Fatal(err)
	}
	f := useFakeSend(t)
	if err := addSubscription(webpush.Subscription{Endpoint: "https://push.example/1", Keys: webpush.Keys{Auth: "a", P256dh: "p"}}); err != nil {
		t.Fatal(err)
	}
	base := time.Unix(1_700_000_000, 0)
	nowFunc = func() time.Time { return base }
	t.Cleanup(func() { nowFunc = time.Now })
	setPresence(true, "Claude Agent @ a")
	w := httptest.NewRecorder()
	handleNotify(w, notifyReq(`{"bufferName":"Claude Agent @ a","title":"a","message":"Finished"}`))
	if !strings.Contains(w.Body.String(), `"onScreen":true`) {
		t.Fatalf("reply should say onScreen:true: %s", w.Body)
	}
	if len(pushesSince(0)) != 0 {
		t.Fatalf("a push about the on-screen chat must never reach the inbox: %+v", pushesSince(0))
	}
	// Page goes away right after: nothing to escalate, it was on screen.
	setPresence(false, "")
	nowFunc = func() time.Time { return base.Add(2 * time.Second) }
	escalateTick(context.Background())
	if len(f.calls) != 0 {
		t.Fatal("a push about the on-screen chat must never escalate")
	}
}

func TestParkedPushEscalatesWhenPageLeavesUnread(t *testing.T) {
	isolatedHome(t)
	resetPushInbox()
	resetPresence()
	resetParked()
	if _, err := loadOrCreateVAPID(); err != nil {
		t.Fatal(err)
	}
	f := useFakeSend(t)
	if err := addSubscription(webpush.Subscription{Endpoint: "https://push.example/1", Keys: webpush.Keys{Auth: "a", P256dh: "p"}}); err != nil {
		t.Fatal(err)
	}
	base := time.Unix(1_700_000_000, 0)
	nowFunc = func() time.Time { return base }
	t.Cleanup(func() { nowFunc = time.Now })
	setPresence(true, "")
	handleNotify(httptest.NewRecorder(), notifyReq(`{"bufferName":"Claude Agent @ a","title":"a","message":"Finished"}`))
	escalateTick(context.Background())
	if len(f.calls) != 0 {
		t.Fatal("still visible: no escalation yet")
	}
	nowFunc = func() time.Time { return base.Add(4 * time.Second) }
	setPresence(false, "")
	escalateTick(context.Background())
	if len(f.calls) != 1 {
		t.Fatalf("page left within the window and chat unread: want 1 Apple push, got %d", len(f.calls))
	}
	escalateTick(context.Background())
	if len(f.calls) != 1 {
		t.Fatal("escalation must happen once")
	}
}

func TestParkedPushIsDroppedAfterWindow(t *testing.T) {
	isolatedHome(t)
	resetPushInbox()
	resetPresence()
	resetParked()
	if _, err := loadOrCreateVAPID(); err != nil {
		t.Fatal(err)
	}
	f := useFakeSend(t)
	if err := addSubscription(webpush.Subscription{Endpoint: "https://push.example/1", Keys: webpush.Keys{Auth: "a", P256dh: "p"}}); err != nil {
		t.Fatal(err)
	}
	base := time.Unix(1_700_000_000, 0)
	nowFunc = func() time.Time { return base }
	t.Cleanup(func() { nowFunc = time.Now })
	setPresence(true, "")
	handleNotify(httptest.NewRecorder(), notifyReq(`{"bufferName":"Claude Agent @ a","title":"a","message":"Finished"}`))
	nowFunc = func() time.Time { return base.Add(escalateWindow + time.Second) }
	setPresence(false, "")
	escalateTick(context.Background())
	if len(f.calls) != 0 {
		t.Fatal("the banner had its time; a late departure must not escalate")
	}
}

func TestParkedPushReadByOpeningTheChat(t *testing.T) {
	isolatedHome(t)
	resetPushInbox()
	resetPresence()
	resetParked()
	if _, err := loadOrCreateVAPID(); err != nil {
		t.Fatal(err)
	}
	f := useFakeSend(t)
	if err := addSubscription(webpush.Subscription{Endpoint: "https://push.example/1", Keys: webpush.Keys{Auth: "a", P256dh: "p"}}); err != nil {
		t.Fatal(err)
	}
	base := time.Unix(1_700_000_000, 0)
	nowFunc = func() time.Time { return base }
	t.Cleanup(func() { nowFunc = time.Now })
	setPresence(true, "")
	handleNotify(httptest.NewRecorder(), notifyReq(`{"bufferName":"Claude Agent @ a","title":"a","message":"Finished"}`))
	setPresence(true, "Claude Agent @ a") // user tapped the banner
	nowFunc = func() time.Time { return base.Add(3 * time.Second) }
	setPresence(false, "")
	escalateTick(context.Background())
	if len(f.calls) != 0 {
		t.Fatal("read chat must not escalate")
	}
}

func TestParkedPushReadByDismissNote(t *testing.T) {
	isolatedHome(t)
	resetPushInbox()
	resetPresence()
	resetParked()
	if _, err := loadOrCreateVAPID(); err != nil {
		t.Fatal(err)
	}
	f := useFakeSend(t)
	if err := addSubscription(webpush.Subscription{Endpoint: "https://push.example/1", Keys: webpush.Keys{Auth: "a", P256dh: "p"}}); err != nil {
		t.Fatal(err)
	}
	base := time.Unix(1_700_000_000, 0)
	nowFunc = func() time.Time { return base }
	t.Cleanup(func() { nowFunc = time.Now })
	setPresence(true, "")
	handleNotify(httptest.NewRecorder(), notifyReq(`{"bufferName":"Claude Agent @ a","title":"a","message":"Finished"}`))
	handlePresence(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/presence",
		strings.NewReader(`{"visible":true,"bufferName":"","read":"Claude Agent @ a"}`)))
	nowFunc = func() time.Time { return base.Add(3 * time.Second) }
	setPresence(false, "")
	escalateTick(context.Background())
	if len(f.calls) != 0 {
		t.Fatal("dismissed banner counts as read")
	}
}

func TestPresenceNoteIsVisibleUntilStale(t *testing.T) {
	resetPresence()
	base := time.Unix(1_700_000_000, 0)
	nowFunc = func() time.Time { return base }
	t.Cleanup(func() { nowFunc = time.Now })
	setPresence(true, "Claude Agent @ a")
	if v, b := presenceFresh(); !v || b != "Claude Agent @ a" {
		t.Fatalf("fresh presence = %v %q", v, b)
	}
	nowFunc = func() time.Time { return base.Add(presenceMaxAge + time.Second) }
	if v, _ := presenceFresh(); v {
		t.Fatal("presence must go stale without a note")
	}
}

func TestPresenceHiddenNoteWins(t *testing.T) {
	resetPresence()
	setPresence(true, "x")
	setPresence(false, "")
	if v, _ := presenceFresh(); v {
		t.Fatal("hidden note must make presence not visible")
	}
}

func TestHandlePresenceAcceptsNotes(t *testing.T) {
	resetPresence()
	w := httptest.NewRecorder()
	handlePresence(w, httptest.NewRequest(http.MethodPost, "/api/presence",
		strings.NewReader(`{"visible":true,"bufferName":"Codex Agent @ b"}`)))
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if v, b := presenceFresh(); !v || b != "Codex Agent @ b" {
		t.Fatalf("presence after note = %v %q", v, b)
	}
	w = httptest.NewRecorder()
	handlePresence(w, httptest.NewRequest(http.MethodGet, "/api/presence", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d", w.Code)
	}
	w = httptest.NewRecorder()
	handlePresence(w, httptest.NewRequest(http.MethodPost, "/api/presence",
		strings.NewReader(`{"visible":true,"bufferName":"evil\"(kill-emacs)"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad buffer status = %d", w.Code)
	}
}

func TestDeliverInAppInjectsToEveryOpenSocket(t *testing.T) {
	var got []string
	unregA := registerPhoneSocket(func(s string) { got = append(got, "a:"+s) })
	unregB := registerPhoneSocket(func(s string) { got = append(got, "b:"+s) })
	defer unregB()
	n := deliverInApp(pushEntry{BufferName: "Claude Agent @ x", Title: "x", Message: "Finished", At: 42})
	if n != 2 || len(got) != 2 {
		t.Fatalf("reached %d sockets, frames %v", n, got)
	}
	for _, f := range got {
		if !strings.Contains(f, `"method":"acp-mobile/push"`) || !strings.Contains(f, `"bufferName":"Claude Agent @ x"`) || strings.Contains(f, `"id"`) {
			t.Fatalf("bad frame %s", f)
		}
	}
	unregA()
	got = nil
	if n := deliverInApp(pushEntry{BufferName: "y", Message: "m", At: 43}); n != 1 || len(got) != 1 || !strings.HasPrefix(got[0], "b:") {
		t.Fatalf("after unregister: reached %d, frames %v", n, got)
	}
}

const cspWithoutOccult = "default-src 'self'; img-src 'self' data: blob:; script-src 'nonce-abc'; worker-src 'self'; manifest-src 'self'; style-src 'unsafe-inline'; frame-ancestors 'none'"

func TestCSPConnectSrcOnlyWithOccultOrigin(t *testing.T) {
	if got := cspHeaderFor("abc", ""); got != cspWithoutOccult {
		t.Fatalf("CSP without an Occult origin changed:\n got %s\nwant %s", got, cspWithoutOccult)
	}
	want := cspWithoutOccult + "; connect-src 'self' https://occult.example.ts.net"
	if got := cspHeaderFor("abc", "https://occult.example.ts.net"); got != want {
		t.Fatalf("CSP with an Occult origin:\n got %s\nwant %s", got, want)
	}
}
