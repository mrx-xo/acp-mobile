package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// An idle gap in a large replay must not expose a partial bottom. Once the
// explicit boundary arrives, readers keep their position and can jump/follow.
func TestHistoryLoadingWaitsForCompleteMarker(t *testing.T) {
	page := openComposerTestPage(t, 844, 844)
	page.eval(t, `
		showChat();
		for (let i = 0; i < 40; i++) addAgentMsg('old ' + i);
		messagesEl.scrollTop = 0;
		messagesEl.dispatchEvent(new Event('scroll'));
	`)
	page.waitFor(t, `scrollBtn.classList.contains('visible')`)
	page.eval(t, `
		window.WebSocket = class {
			static OPEN = 1; static CLOSING = 2; static CLOSED = 3;
			constructor() { this.readyState = 1; } close() {} send() {}
		};
		window.deliver = msg => ws.onmessage({data: JSON.stringify(msg)});
		window.startReplay = () => {
			connect('fixture'); ws.onopen();
			deliver({jsonrpc:'2.0', method:'acp-multiplex/replay_start'});
		};
		window.endReplay = () => deliver({jsonrpc:'2.0', method:'acp-multiplex/replay_complete'});
		window.replayMessage = text => deliver({jsonrpc:'2.0', method:'session/update',
			params:{sessionId:'fixture', update:{sessionUpdate:'user_message_chunk', content:{type:'text',text}}}});
		startReplay();
		for (let i = 0; i < 40; i++) replayMessage('history ' + i);
	`)
	state := page.evalObject(t, `(async () => {
		await new Promise(r => setTimeout(r, 400));
		return {buffering: replayMode, button: scrollBtn.classList.contains('visible'),
			loading: !!document.querySelector('#history-loading:not([hidden])'),
			oldVisible: messagesEl.textContent.includes('old 0')};
	})()`)
	if state["buffering"] != true || state["button"] != false || state["loading"] != true || state["oldVisible"] != true {
		t.Fatalf("incomplete history must retain the transcript and show loading without a jump button: %v", state)
	}
	page.eval(t, `endReplay()`)
	page.waitFor(t, `!messagesEl.hasAttribute('aria-busy') && scrollBtn.classList.contains('visible')`)
	state = page.evalObject(t, `(() => {
		const preserved = messagesEl.scrollTop < 10;
		scrollBtn.click();
		replayMessage('new live message');
		return {preserved, gap: messagesEl.scrollHeight - messagesEl.clientHeight - messagesEl.scrollTop,
			button: scrollBtn.classList.contains('visible'), latest: messagesEl.textContent.includes('new live message')};
	})()`)
	if state["preserved"] != true || state["gap"].(float64) > 1 || state["button"] != false || state["latest"] != true {
		t.Fatalf("ready history must preserve reading position, then jump and follow live content: %v", state)
	}
	// Even an empty replay has an explicit completion; it must not hang.
	page.eval(t, `startReplay(); endReplay();`)
	page.waitFor(t, `!messagesEl.hasAttribute('aria-busy') && !replayMode`)
	if page.eval(t, `scrollBtn.classList.contains('visible') || !document.getElementById('history-loading').hidden`) != false {
		t.Fatal("empty completed history should have neither loading nor jump controls")
	}
}

// A completed replay can still have an image with unknown dimensions. Waiting
// for that actual load (including lazy images) must survive cancellation safely.
func TestHistoryLoadingWaitsForImagesAndCancelsStaleLayout(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	imageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "image/svg+xml")
		fmt.Fprint(w, `<svg xmlns="http://www.w3.org/2000/svg" width="300" height="1200"><rect width="300" height="1200" fill="gray"/></svg>`)
	}))
	t.Cleanup(imageServer.Close)
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	page := openComposerTestPage(t, 844, 844)
	page.eval(t, fmt.Sprintf(`
		showChat();
		for (let i = 0; i < 40; i++) addAgentMsg('history ' + i);
		beginHistoryLoad();
		const img = document.createElement('img');
		img.loading = 'lazy'; img.src = %q;
		messagesEl.lastElementChild.appendChild(img);
		void finishHistoryLayout(historyLoad);
	`, imageServer.URL))
	state := page.evalObject(t, `(async () => {
		await new Promise(r => setTimeout(r, 400));
		return {busy: messagesEl.getAttribute('aria-busy'), loading: !historyLoadingEl.hidden,
			button: scrollBtn.classList.contains('visible'), complete: messagesEl.querySelector('img').complete};
	})()`)
	if state["busy"] != "true" || state["loading"] != true || state["button"] != false || state["complete"] != false {
		t.Fatalf("button must wait for pending image dimensions: %v", state)
	}
	state = page.evalObject(t, `(async () => {
		messagesEl.dispatchEvent(new WheelEvent('wheel', {deltaY: -100}));
		messagesEl.scrollTop = 0;
		messagesEl.dispatchEvent(new Event('scroll'));
		await new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)));
		return {top: messagesEl.scrollTop, following: historyLoad.follow};
	})()`)
	if state["top"].(float64) > 1 || state["following"] != false {
		t.Fatalf("upward scrolling while assets load must interrupt automatic following: %v", state)
	}
	// Replace the connection while the old image is still loading. Completing
	// that old layout must not unlock the new connection's partial transcript.
	page.eval(t, `beginHistoryLoad()`)
	once.Do(func() { close(release) })
	page.waitFor(t, `messagesEl.querySelector('img').complete`)
	state = page.evalObject(t, `(async () => {
		await new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)));
		return {ready: historyReady, button: scrollBtn.classList.contains('visible')};
	})()`)
	if state["ready"] != false || state["button"] != false {
		t.Fatalf("stale asset completion unlocked a newer history load: %v", state)
	}
	page.eval(t, `finishHistoryLayout(historyLoad)`)
	page.waitFor(t, `historyReady`)
	if gap := page.eval(t, `messagesEl.scrollHeight - messagesEl.clientHeight - messagesEl.scrollTop`).(float64); gap > 1 {
		t.Fatalf("completed image layout left the latest message below the viewport by %v px", gap)
	}
	page.eval(t, `beginHistoryLoad(); cancelHistoryLoad();`)
	state = page.evalObject(t, `(async () => {
		await new Promise(r => setTimeout(r, 400));
		return {busy: messagesEl.hasAttribute('aria-busy'), loading: !historyLoadingEl.hidden,
			button: scrollBtn.classList.contains('visible')};
	})()`)
	if state["busy"] != false || state["loading"] != false || state["button"] != false {
		t.Fatalf("cancelled loading must not revive its indicator or button: %v", state)
	}
}

// The history loading indicator is a thin progress line along the bottom
// edge of the header, not a pill over the chat: it must never cover text,
// and it keeps an accessible label for the status region.
func TestHistoryLoadingIsHeaderProgressLine(t *testing.T) {
	page := openComposerTestPage(t, 844, 844)
	page.call(t, "Emulation.setEmulatedMedia", map[string]interface{}{
		"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "no-preference"}},
	})
	state := page.evalObject(t, `(async () => {
		showChat();
		for (let i = 0; i < 5; i++) addAgentMsg('old ' + i);
		beginHistoryLoad();
		await new Promise(r => setTimeout(r, 400));
		const el = historyLoadingEl;
		const bar = el.getBoundingClientRect();
		const header = document.getElementById('header').getBoundingClientRect();
		const styles = getComputedStyle(el, '::before');
		return {
			shown: !el.hidden,
			height: Math.round(bar.height),
			fullWidth: Math.abs(bar.width - header.width) < 1,
			atHeaderEdge: Math.abs(bar.bottom - header.bottom) < 2,
			animated: styles.animationName !== 'none' && styles.animationName !== '',
			label: el.textContent.trim(),
			labelHidden: Math.round(el.querySelector('span').getBoundingClientRect().width) === 0,
		};
	})()`)
	if state["shown"] != true || state["height"] != float64(2) || state["fullWidth"] != true || state["atHeaderEdge"] != true {
		t.Fatalf("loading indicator must be a 2px line along the header's bottom edge: %v", state)
	}
	if state["animated"] != true {
		t.Fatalf("loading line must animate when motion is allowed: %v", state)
	}
	if state["label"] != "Loading chat…" || state["labelHidden"] != true {
		t.Fatalf("loading line must keep a visually hidden status label: %v", state)
	}
}

// Same-session reconnect coverage does not protect switching away and back:
// the preview must already be visible before the new socket speaks.
func TestConversationPreviewIsImmediateAndInertUntilSynced(t *testing.T) {
	page := openComposerTestPage(t, 844, 844)
	page.eval(t, `
  window.WebSocket=class {static OPEN=1;static CLOSING=2;static CLOSED=3;constructor(){this.readyState=1;}close(){}send(){}};
  window.deliver=m=>ws.onmessage({data:JSON.stringify(m)});
  window.a={pid:111,sessionId:'cache-a',bufferName:'A'};
  window.b={pid:222,sessionId:'cache-b',bufferName:'B'};
  selectSession(a);ws.onopen();
  deliver({method:'acp-multiplex/replay_start'});
  deliver({id:0,result:{sessionId:'cache-a'}});
  deliver({method:'session/update',params:{sessionId:'cache-a',update:{sessionUpdate:'agent_message_chunk',content:{type:'text',text:'Remember this conversation'}}}});
  deliver({method:'acp-multiplex/replay_complete'});
 `)
	page.waitFor(t, `historyReady`)
	page.eval(t, `const tool=document.createElement('div');tool.className='msg tool';tool.innerHTML='<div class="tool-header">Large tool result</div><div class="tool-body">'+ 'x'.repeat(2*1024*1024)+'</div>';messagesEl.appendChild(tool);`)
	state := page.evalObject(t, `(()=>{selectSession(b);const isolated=!messagesEl.textContent.includes('Remember');selectSession(a);ws.onopen();return {isolated,visible:messagesEl.textContent.includes('Remember'),inert:messagesEl.inert,disabled:sendBtn.disabled,syncing:statusText.textContent.includes('Syncing') && statusText.getBoundingClientRect().width > 20};})()`)
	for _, k := range []string{"isolated", "visible", "inert", "disabled", "syncing"} {
		if state[k] != true {
			t.Fatalf("preview %s: %v", k, state)
		}
	}
	saveUIShot(t, page, "cached-conversation")
	page.eval(t, `deliver({method:'acp-multiplex/replay_start'});deliver({id:0,result:{sessionId:'cache-a'}});deliver({method:'session/update',params:{update:{sessionUpdate:'agent_message_chunk',text:'Authoritative replacement'}}});deliver({method:'acp-multiplex/replay_complete'});`)
	page.waitFor(t, `historyReady`)
	if page.eval(t, `messagesEl.inert || messagesEl.textContent.includes('Remember') || !messagesEl.textContent.includes('Authoritative replacement')`) != false {
		t.Fatal("preview not replaced by current replay")
	}
	// A restarted agent with the same label must not inherit the old preview.
	if page.eval(t, `selectSession({...a,sessionId:'different',pid:333});messagesEl.textContent.includes('Authoritative')`) != false {
		t.Fatal("cache crossed session identity")
	}
}

func TestOlderHistoryDoesNotDisturbLiveTurnOrPermissions(t *testing.T) {
	page := openComposerTestPage(t, 844, 844)
	page.eval(t, `
  window.WebSocket=class {static OPEN=1;static CLOSING=2;static CLOSED=3;constructor(){this.readyState=1;this.sent=[];}close(){}send(m){this.sent.push(JSON.parse(m));}};
  window.deliver=m=>ws.onmessage({data:JSON.stringify(m)});
  window.record=(kind,text)=>({method:'session/update',params:{sessionId:'live',update:{sessionUpdate:kind,content:{type:'text',text}}}});
  selectSession({pid:111,sessionId:'live',bufferName:'Live'});ws.onopen();
  deliver({method:'acp-multiplex/replay_start'});deliver({id:0,result:{sessionId:'live'}});
  deliver(record('user_message_chunk','current question'));deliver(record('agent_message_chunk','current answer'));
  deliver({method:'acp-mobile/history_state',params:{more:true}});deliver({method:'acp-multiplex/replay_complete'});
 `)
	page.waitFor(t, `historyReady`)
	state := page.evalObject(t, `(()=>{const hint=document.getElementById('load-more-hint');if(hint){hint.click();hint.click();}return {hint:!!hint,requests:ws.sent.filter(m=>m.method==='acp-mobile/history').length};})()`)
	if state["hint"] != true || state["requests"] != float64(1) {
		t.Fatalf("history paging control: %v", state)
	}
	page.eval(t, `
  deliver({method:'acp-mobile/history_record',params:{message:{id:0,result:{sessionId:'old-identity',modes:{currentModeId:'dangerous'}}}}});
  deliver({method:'acp-mobile/history_record',params:{message:record('user_message_chunk','older question')}});
  deliver({method:'acp-mobile/history_record',params:{message:{method:'session/request_permission',id:77,params:{toolCall:{title:'Old permission'},options:[{optionId:'yes',name:'Allow',kind:'allow_once'}]}}}});
  deliver({method:'acp-mobile/history_record',params:{message:record('agent_message_chunk','older answer')}});
  deliver(record('agent_message_chunk',' arriving live'));
  deliver({method:'acp-mobile/history_end',params:{more:false}});
 `)
	state = page.evalObject(t, `(()=>{const text=messagesEl.textContent;return {identity:sessionId,busy:processing,permissions:pendingPermissions.length,buttons:messagesEl.querySelectorAll('.perm-btn').length,ordered:text.indexOf('older question')<text.indexOf('Old permission')&&text.indexOf('Old permission')<text.indexOf('older answer')&&text.indexOf('older answer')<text.indexOf('current question'),live:text.includes('arriving live')};})()`)
	if state["identity"] != "live" || state["busy"] != true || state["permissions"] != float64(0) || state["buttons"] != float64(0) || state["ordered"] != true || state["live"] != true {
		t.Fatalf("history changed live state: %v", state)
	}
}

func TestHistoryAnchorSurvivesCachedSync(t *testing.T) {
	page := openComposerTestPage(t, 844, 844)
	page.eval(t, `
 window.WebSocket=class{static OPEN=1;static CLOSING=2;static CLOSED=3;constructor(){this.readyState=1;this.sent=[];}close(){}send(m){this.sent.push(JSON.parse(m));}};
 window.deliver=m=>ws.onmessage({data:JSON.stringify(m)});
 window.record=(kind,text)=>({method:'session/update',params:{sessionId:'anchor',update:{sessionUpdate:kind,text}}});
 window.start=()=>{ws.onopen();deliver({method:'acp-multiplex/replay_start'});deliver({id:0,result:{sessionId:'anchor'}});};
 window.exchange=i=>[record('user_message_chunk','Question '+i),record('agent_message_chunk','Answer '+i+'\n\nDetailed explanation.'),record('turn_complete','')];
 window.a={pid:1,sessionId:'anchor',bufferName:'History'};
 selectSession(a);start();for(let i=0;i<30;i++)exchange(i).forEach(deliver);deliver({method:'acp-multiplex/replay_complete'});
 `)
	page.waitFor(t, `historyReady`)
	page.eval(t, `while(renderedTurnStart>0)loadMoreHistory();messagesEl.scrollTop=0;isAtBottom=false;selectSession({pid:2,sessionId:'other'});selectSession(a);start();for(let i=26;i<30;i++)exchange(i).forEach(deliver);deliver({method:'acp-mobile/history_state',params:{more:true}});deliver({method:'acp-multiplex/replay_complete'});`)
	state := page.evalObject(t, `({kept:messagesEl.textContent.includes('Question 0'),requested:ws.sent.some(m=>m.method==='acp-mobile/history')})`)
	if state["kept"] != true || state["requested"] != true {
		t.Fatalf("sync lost reader anchor before recovering history: %v", state)
	}
	// A reconnect retains the session ID while replaying; keyboard sending must
	// still keep the draft intact until synchronization finishes.
	page.eval(t, `sessionId='anchor';promptEl.value='Keep this draft';sendPrompt();`)
	if page.eval(t, `promptEl.value==='Keep this draft' && !ws.sent.some(m=>m.method==='session/prompt')`) != true {
		t.Fatal("sent a prompt during history synchronization")
	}

	page.eval(t, `for(let i=0;i<26;i++)for(const message of exchange(i))deliver({method:'acp-mobile/history_record',params:{message}});deliver({method:'acp-mobile/history_end',params:{more:false}});`)
	page.waitFor(t, `historyReady&&!replayMode`)
	state = page.evalObject(t, `({kept:messagesEl.textContent.includes('Question 0'),top:messagesEl.scrollTop})`)
	if state["kept"] != true || state["top"].(float64) > 40 {
		t.Fatalf("sync did not restore reader anchor: %v", state)
	}
}

func TestHistoricalImagesShareOneMemoryBudget(t *testing.T) {
	page := openComposerTestPage(t, 844, 844)
	state := page.evalObject(t, `(()=>{
  allReplayTurns=[{type:'user',blocks:[{type:'image',data:'a'.repeat(MAX_REPLAY_IMAGE_BASE64_CHARS),mimeType:'image/png'}]}];
  renderedTurnStart=0;replayMode=false;
  const img={method:'session/update',params:{update:{sessionUpdate:'user_message_chunk',content:{type:'image',data:'b'.repeat(MAX_INLINE_IMAGE_BASE64_CHARS),mimeType:'image/png'}}}};
  olderHistoryLoading=true;
  for(let i=0;i<4;i++)handleHistoryFrame({method:'acp-mobile/history_record',params:{message:structuredClone(img)}});
  const buffered=olderHistoryBuffer.reduce((n,m)=>n+(m.params?.update?.content?.data?.length||0),0);
  handleHistoryFrame({method:'acp-mobile/history_end',params:{more:false}});
  const retained=allReplayTurns.reduce((n,t)=>n+(t.blocks||[]).reduce((n,b)=>n+(b.data?.length||0),0),0);
  return {boundedBuffer:buffered<=MAX_REPLAY_IMAGE_BASE64_CHARS,boundedHistory:retained<=MAX_REPLAY_IMAGE_BASE64_CHARS};
 })()`)
	if state["boundedBuffer"] != true || state["boundedHistory"] != true {
		t.Fatalf("historical images exceeded aggregate memory budget: %v", state)
	}
}
