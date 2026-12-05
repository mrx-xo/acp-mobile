package main

import (
	"testing"
)

func TestOrreryCyclesThroughMachineGroups(t *testing.T) {
	page := openComposerTestPage(t, 844, 844)
	page.waitFor(t, `navSpinCount === 0`)
	page.eval(t, `(() => {
 HUB_MACHINE = 'hub'; MACHINES = [{id:'hub',name:'Local machine'},{id:'peer',name:'Remote machine'}];
 sortMode = 'project';
 orreryPins = new Set(['peer/pinned']);
 renderSessions([
 {pid:1,bufferName:'local',project:'shared'},
 {pid:2,machine:'hub',bufferName:'explicit local',project:'other'},
 {pid:3,machine:'peer',bufferName:'remote',project:'shared'},
 {pid:4,machine:'peer',bufferName:'pinned',project:'other'},
 {pid:5,machine:'unknown',bufferName:'unregistered',project:'shared'}]);
 document.getElementById('nav-title').click();
 })()`)
	if got := page.eval(t, `document.getElementById('nav-mode-text').textContent`); got != "Sessions" {
		t.Fatalf("first tap = %v", got)
	}
	page.eval(t, `document.getElementById('nav-title').click()`)
	state := page.evalObject(t, `({mode: document.getElementById('nav-mode-text').textContent,
 groups: [...navListEl.querySelectorAll('.project-header > span')].map(e=>e.textContent).join('|'),
 cards: [...navListEl.querySelectorAll('.project-group')].map(g=>[...g.querySelectorAll('.sc-name')].map(e=>e.textContent).join(',')).join('|'),
 adds: navListEl.querySelectorAll('.ph-add').length,
 overflow: document.documentElement.scrollWidth > innerWidth})`)
	if state["mode"] != "Machines" || state["groups"] != "Local machine|Remote machine|UNKNOWN" || state["cards"] != "local,explicit local|pinned,remote|unregistered" || state["adds"] != float64(0) || state["overflow"] != false {
		t.Fatalf("machine view = %#v", state)
	}
	page.eval(t, `window.__beforeReload = true`)
	page.call(t, "Page.reload", map[string]interface{}{})
	page.waitFor(t, `!window.__beforeReload && typeof renderSessions === 'function' && navSpinCount === 0`)
	if got := page.eval(t, `document.getElementById('nav-mode-text').textContent`); got != "Machines" {
		t.Fatalf("reloaded mode = %v", got)
	}
	page.eval(t, `document.getElementById('nav-title').click()`)
	if got := page.eval(t, `document.getElementById('nav-mode-text').textContent`); got != "Projects" {
		t.Fatalf("cycle back = %v", got)
	}
	page.eval(t, `HUB_MACHINE = ''; MACHINES = []; sortMode = 'machine'; renderSessions([{pid:1,bufferName:'standalone'}])`)
	if got := page.eval(t, `navListEl.querySelector('.project-header > span').textContent`); got != "This machine" {
		t.Fatalf("standalone label = %v", got)
	}
}
