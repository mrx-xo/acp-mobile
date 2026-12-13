package main

import (
	"strings"
	"testing"
)

// Closest: TestToolMCPResultsReadableAndSafe protects output completeness.
// These cases separately protect language selection without guessing at logs.
func TestToolOutputSyntaxHighlighting(t *testing.T) {
	page := openComposerTestPage(t, 844, 844)
	state := page.evalObject(t, "(() => {\n"+`
  clearMessages(); showChat();
  const source = 'const greeting = format("hello");\n// <script>unsafe()</script>\n';
  const fence = String.fromCharCode(96).repeat(3);
  const cases = [
    {name:'Read source', kind:'read', rawInput:{file_path:'/workspace/example.ts'}, rawOutput:source, colored:true},
    {name:'Located read', kind:'read', locations:[{path:'/workspace/example.js'}], rawOutput:source, colored:true},
    {name:'Structured code', rawOutput:{language:'typescript',output:source}, colored:true},
    {name:'Formatted code', rawOutput:{language:'typescript',formatted_output:source}, colored:true},
    {name:'Code with readable duplicate', rawOutput:{language:'typescript',output:source}, content:[{type:'content',content:{type:'text',text:source}}], colored:true},
    {name:'MCP code', rawOutput:{result:{content:[{type:'text',language:'javascript',text:source}]}}, content:[{type:'content',content:{type:'text',text:source}}], colored:true},
    {name:'Readable code metadata',rawOutput:source,content:[{type:'content',content:{type:'text',language:'javascript',text:source}}],colored:true,copyIncludesContent:true},
    {name:'Fenced output', kind:'execute', rawOutput:'Result:\n'+fence+'js\n'+source+fence+'\nDone.', colored:true},
    {name:'Ordinary logs', kind:'execute', rawInput:{command:'cat example.ts',path:'example.ts'}, rawOutput:source, colored:false},
    {name:'Unknown file', kind:'read',rawInput:{path:'example.unknown'},rawOutput:source,colored:false},
    {name:'Unknown language',rawOutput:{language:'__proto__',output:source},colored:false},
    {name:'Prototype extension',kind:'read',rawInput:{path:'example.constructor'},rawOutput:source,colored:false},
  ];
  const results = cases.map((c,i)=>{
    const card=addToolMsg(mergeToolUpdate(null,{sessionUpdate:'tool_call',toolCallId:'syntax'+i,title:c.name,status:'completed',...c}));
    card.querySelector('.tool-header').click();
    const output=card.querySelector('.tool-output');
    const expected=c.copyIncludesContent ? JSON.stringify({rawOutput:c.rawOutput,content:c.content},null,2)
      : typeof c.rawOutput==='string'?c.rawOutput:JSON.stringify(c.rawOutput,null,2);
    return {name:c.name,colored:!!output.querySelector('.tok-kw'),expected:c.colored,
      copied:decodeCodeSource(output)===expected,safe:!output.querySelector('script'),plain:c.colored || !output.querySelector('[class^="tok-"]'),
      intact:output.textContent.includes(source), once:output.textContent.split(source).length===2};
  });
  headerTitle.textContent='Syntax highlighting'; statusText.textContent='Connected'; messagesEl.scrollTop=0;
  const code=messagesEl.querySelector('.tool-output pre');
  const colors=Object.fromEntries(['kw','fn','str','var','cm'].map(kind=>{
    const token=code.querySelector('.tok-'+kind); return [kind,token?getComputedStyle(token).color:null];
  }));
  return {results,colors,background:getComputedStyle(code).backgroundColor,overflow:document.documentElement.scrollWidth>innerWidth};
})()`)
	for _, raw := range state["results"].([]interface{}) {
		result := raw.(map[string]interface{})
		if result["colored"] != result["expected"] || result["copied"] != true || result["safe"] != true || result["intact"] != true || result["once"] != true || result["plain"] != true {
			t.Errorf("output highlighting: %v", result)
		}
	}
	if state["overflow"] != false {
		t.Error("highlighted output overflows phone")
	}
	colors := state["colors"].(map[string]interface{})
	for kind, want := range map[string]string{"kw": "rgb(251, 73, 52)", "fn": "rgb(142, 192, 124)", "str": "rgb(184, 187, 38)", "var": "rgb(131, 165, 152)", "cm": "rgb(146, 131, 116)"} {
		if colors[kind] != want {
			t.Errorf("Emacs %s color: got %v, want %s", kind, colors[kind], want)
		}
	}
	if state["background"] != "rgb(20, 22, 23)" {
		t.Errorf("code background: %v", state["background"])
	}
	saveUIShot(t, page, "tool-syntax-phone")
	page.call(t, "Emulation.setDeviceMetricsOverride", map[string]interface{}{"width": 1200, "height": 844, "deviceScaleFactor": 1, "mobile": false})
	saveUIShot(t, page, "tool-syntax-desktop")
}

// Closest: TestToolTerminalOutputAndDisclosure protects streamed text. This
// checks that coloring adds no tokenizer work while closed or streaming and
// that completed, unchanged code is reused when reopening a card.
func TestToolHighlightingWorkIsBounded(t *testing.T) {
	page := openComposerTestPage(t, 844, 844)
	state := page.evalObject(t, `(() => {
  clearMessages(); showChat();
  const original=highlightCode; let calls=0;
  highlightCode=(...args)=>{calls++;return original(...args);};
  try {
    const card=addToolMsg(mergeToolUpdate(null,{sessionUpdate:'tool_call',toolCallId:'bounded',kind:'read',rawInput:{path:'test.js'},status:'in_progress',rawOutput:'const first = 1;\n'}));
    const closed=calls;
    card.querySelector('.tool-header').click();
    updateToolMsg(card,{sessionUpdate:'tool_call_update',rawOutput:'const first = 1;\nconst second = 2;\n'});
    const streaming=calls;
    updateToolMsg(card,{sessionUpdate:'tool_call_update',status:'completed'});
    const completed=calls, colored=!!card.querySelector('.tool-output .tok-kw');
    card.querySelector('.tool-header').click();card.querySelector('.tool-header').click();
    updateToolMsg(card,{sessionUpdate:'tool_call_update',status:'completed'});
    const cached=calls;
    const huge='const value = "large";\n'.repeat(10000);
    updateToolMsg(card,{sessionUpdate:'tool_call_update',rawOutput:huge});
    const bounded=calls===cached && !card.querySelector('.tool-output .tok-kw') && card.querySelector('.tool-output pre').textContent===huge;
    const beforeInput=calls;
    const inputSafe=toolValueHtml({path:'large.js',content:huge}).includes('large') && calls===beforeInput;
    const longLine='const value = "x"; '+ 'x'.repeat(20000), beforeLine=calls;
    updateToolMsg(card,{sessionUpdate:'tool_call_update',rawOutput:longLine});
    const lineSafe=calls===beforeLine && !card.querySelector('.tool-output .tok-kw') && card.querySelector('.tool-output pre').textContent===longLine;
    return {closed,streaming,completed,cached,colored,bounded,inputSafe,lineSafe};
  } finally {highlightCode=original;}
 })()`)
	if state["closed"] != float64(0) || state["streaming"] != float64(0) || state["completed"] == float64(0) || state["cached"] != state["completed"] || state["colored"] != true || state["bounded"] != true || state["inputSafe"] != true || state["lineSafe"] != true {
		t.Fatalf("highlighting work is not bounded: %v", state)
	}
}

// Unlike TestToolReplayMessageFormat / TestToolOutputTextExtraction (Go-only
// payload checks), these exercise the actual page with current adapter shapes.
func TestToolTerminalOutputAndDisclosure(t *testing.T) {
	page := openComposerTestPage(t, 844, 844)
	for _, provider := range []string{"claude", "codex"} {
		t.Run(provider, func(t *testing.T) {
			state := page.evalObject(t, `(() => {
    clearMessages(); showChat(); replayMode = false;
    const provider = "`+provider+`";
    const records = [];
    const send = update => { const msg = {method:'session/update', params:{update}}; records.push(msg); handleMessage(msg); };
    const meta = provider === 'claude' ? {claudeCode:{toolName:'Bash'}} : {};
    send({sessionUpdate:'tool_call',toolCallId:provider,kind:'execute',title:'Run tests',status:'in_progress',rawInput:{command:'go test ./...'},content:[{type:'terminal',terminalId:provider}],_meta:{...meta,terminal_info:{terminal_id:provider,cwd:'/workspace'}}});
    send({sessionUpdate:'tool_call_update',toolCallId:provider,_meta:{terminal_output:{terminal_id:provider,data:'PASS first\n'}}});
    send({sessionUpdate:'tool_call_update',toolCallId:provider,status:'completed',_meta:{...meta,terminal_output:{terminal_id:provider,data:'PASS second\n'},terminal_exit:{terminal_id:provider,exit_code:0,signal:null}}});
    const card = messagesEl.querySelector('.tool'), header = card.querySelector('.tool-header'), body = card.querySelector('.tool-body');
    const streamed = body.textContent.includes('PASS first\nPASS second');
    send({sessionUpdate:'tool_call_update',toolCallId:provider,rawOutput:{exit_code:0},content:[{type:'content',content:{type:'text',text:'PASS first\nPASS second\n'}}]});
    send({sessionUpdate:'tool_call_update',toolCallId:provider,rawOutput:{exit_code:0}});
    window.__toolRecords = records;
    const before = card.querySelector('.tool-expand').textContent;
    header.click();
    const after = card.querySelector('.tool-expand').textContent;
    body.click();
    const snapshotThenStream = mergeToolUpdate(null,{sessionUpdate:'tool_call',kind:'execute'});
    mergeToolUpdate(snapshotThenStream,{sessionUpdate:'tool_call_update',rawOutput:'earlier\n'});
    mergeToolUpdate(snapshotThenStream,{sessionUpdate:'tool_call_update',_meta:{terminal_output:{data:'later\n'}}});
    return {mixed:snapshotThenStream.outputText, streamed, text:body.textContent, title:card.querySelector('.tool-name').textContent,
      open:card.classList.contains('expanded'), button:header.tagName, aria:header.getAttribute('aria-expanded'),
      target:header.getAttribute('aria-controls') === body.id && !!body.id, arrowChanged:before !== after,
      selectable:getComputedStyle(body).userSelect, overflow:document.documentElement.scrollWidth > innerWidth};
   })()`)
			if state["streamed"] != true || strings.Count(state["text"].(string), "PASS first\nPASS second") != 1 || !strings.Contains(state["text"].(string), "Exit code: 0") {
				t.Errorf("terminal output missing: %v", state)
			}
			if state["mixed"] != "earlier\nlater\n" {
				t.Errorf("snapshot then chunk lost output: %v", state["mixed"])
			}
			if state["title"] != "Run tests" {
				t.Errorf("metadata reset title: %v", state)
			}
			if state["open"] != true || state["button"] != "BUTTON" || state["aria"] != "true" || state["target"] != true || state["arrowChanged"] != true || state["selectable"] != "text" || state["overflow"] != false {
				t.Errorf("broken disclosure: %v", state)
			}
			page.eval(t, `messagesEl.querySelector('.tool-header').focus()`)
			page.call(t, "Input.dispatchKeyEvent", map[string]interface{}{"type": "keyDown", "text": "\r", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13})
			page.call(t, "Input.dispatchKeyEvent", map[string]interface{}{"type": "keyUp", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13})
			if page.eval(t, `messagesEl.querySelector('.tool').classList.contains('expanded')`) != false {
				t.Error("Enter did not collapse tool")
			}
			replay := page.eval(t, `(() => {
              resetReplayBuffer(); window.__toolRecords.forEach(r => bufferReplayMessage(r)); flushReplay();
              const card = messagesEl.querySelector('.tool'); card.querySelector('.tool-header').click();
              headerTitle.textContent = 'Tool rendering fixture'; statusText.textContent = 'Connected';
              return card.querySelector('.tool-body').textContent;
            })()`)
			if replay != state["text"] {
				t.Errorf("replay changed terminal output: %v", replay)
			}
			saveUIShot(t, page, "tool-"+provider+"-phone")
			if provider == "codex" {
				page.call(t, "Emulation.setDeviceMetricsOverride", map[string]interface{}{"width": 1200, "height": 844, "deviceScaleFactor": 1, "mobile": false})
				saveUIShot(t, page, "tool-codex-desktop")
			}
		})
	}
}

// Closest: TestReplayAnsweredPermissionDoesNotLookBusy covers permission lifecycle;
// this independently checks tool identity across replay, pagination and live frames.
func TestToolReplayRoutesUpdatesByID(t *testing.T) {
	page := openComposerTestPage(t, 844, 844)
	state := page.evalObject(t, `(() => {
  clearMessages(); showChat(); resetReplayBuffer();
  const msg = update => ({method:'session/update',params:{update}});
  const call = id => ({sessionUpdate:'tool_call',toolCallId:id,kind:'execute',title:id,status:'in_progress'});
  const done = id => ({sessionUpdate:'tool_call_update',toolCallId:id,status:'completed',content:[{type:'content',content:{type:'text',text:id+' result'}}]});
  const records = [msg(call('old')), ...Array.from({length:22},(_,i)=>[msg({sessionUpdate:'user_message_chunk',content:{type:'text',text:'turn '+i}}),msg({sessionUpdate:'agent_message_chunk',content:{type:'text',text:'reply '+i}})]).flat(),msg(call('recent'))];
  records.forEach(r=>bufferReplayMessage(r)); flushReplay();
  const recent = messagesEl.querySelector('.tool'); recent.querySelector('.tool-header').click();
  handleMessage(msg(call('live'))); handleMessage(msg(done('recent'))); handleMessage(msg(done('old')));
  const live = messagesEl.lastElementChild;
  const routed = recent._toolState.status === 'completed' && recent.textContent.includes('recent result') && live._toolState.status === 'in_progress';
  const before = messagesEl.querySelectorAll('.tool').length;
  while (renderedTurnStart > 0) loadMoreHistory();
  const old = Array.from(messagesEl.querySelectorAll('.tool')).find(el=>el._toolState.id === 'old');
  const paged = !!old && old.textContent.includes('old result') && before === 2;
  handleMessage(msg(done('unknown')));
  const isolated = live._toolState.status === 'in_progress' && !live.textContent.includes('unknown result');
  handleMessage(msg(call('unknown')));
  const unknown = Array.from(messagesEl.querySelectorAll('.tool')).filter(el=>el._toolState.id === 'unknown');
  const retained = unknown.length === 1 && unknown[0].textContent.includes('unknown result');
  resetReplayBuffer(); records.forEach(r=>bufferReplayMessage(r)); bufferReplayMessage(msg(done('recent'))); flushReplay();
  const restored = Array.from(messagesEl.querySelectorAll('.tool')).find(el=>el._toolState.id === 'recent');
  return {routed,paged,isolated,retained,reconnected:restored.classList.contains('expanded') && restored.querySelector('.tool-header').getAttribute('aria-expanded') === 'true'};
 })()`)
	for key, value := range state {
		if value != true {
			t.Errorf("%s failed: %v", key, state)
		}
	}
}

// Extends the replay identity coverage to server history pages, where a tool
// may straddle user exchanges. Local pagination above has one assembled model.
func TestToolAcrossHistoryPagesKeepsLatestOutput(t *testing.T) {
	page := openComposerTestPage(t, 844, 844)
	state := page.evalObject(t, `(() => {
  clearMessages(); showChat(); resetReplayBuffer();
  const msg = update => ({method:'session/update',params:{update}});
  bufferReplayMessage(msg({sessionUpdate:'tool_call_update',toolCallId:'across',status:'in_progress',_meta:{terminal_output:{data:'recent\n'}}})); flushReplay();
  const card = messagesEl.querySelector('.tool'); card.querySelector('.tool-header').click();
  olderHistoryLoading = true;
  handleHistoryFrame({method:'acp-mobile/history_record',params:{message:msg({sessionUpdate:'tool_call',toolCallId:'across',title:'Long-running command',kind:'execute',rawInput:{command:'run'},_meta:{terminal_output:{data:'earlier\n'}}})}});
  handleHistoryFrame({method:'acp-mobile/history_end',params:{more:false}});
  handleMessage(msg({sessionUpdate:'tool_call_update',toolCallId:'across',status:'completed',_meta:{terminal_output:{data:'live\n'}}}));
  const result = {count:messagesEl.querySelectorAll('.tool').length, text:card._toolState.outputText, status:card._toolState.status, title:card._toolState.title, open:card.classList.contains('expanded')};
  clearMessages(); resetReplayBuffer();
  bufferReplayMessage(msg({sessionUpdate:'tool_call_update',toolCallId:'object',status:'completed'})); flushReplay();
  const raw = {output:'one\ntwo',metadata:{full:'value'}};
  olderHistoryLoading = true;
  handleHistoryFrame({method:'acp-mobile/history_record',params:{message:msg({sessionUpdate:'tool_call',toolCallId:'object',rawOutput:raw})}});
  handleHistoryFrame({method:'acp-mobile/history_end',params:{more:false}});
  result.originalCopy = decodeCodeSource(messagesEl.querySelector('.tool-output')) === JSON.stringify(raw,null,2);
  return result;
 })()`)
	if state["originalCopy"] != true || state["count"] != float64(1) || state["text"] != "earlier\nrecent\nlive\n" || state["status"] != "completed" || state["title"] != "Long-running command" || state["open"] != true {
		t.Fatalf("history page split tool state: %v", state)
	}
}

func TestToolMCPResultsReadableAndSafe(t *testing.T) {
	page := openComposerTestPage(t, 844, 844)
	state := page.evalObject(t, `(() => {
  clearMessages(); showChat();
  const tool = mergeToolUpdate(null,{sessionUpdate:'tool_call',toolCallId:'mcp',title:'Read project notes',kind:'read'});
  mergeToolUpdate(tool,{sessionUpdate:'tool_call_update',status:'completed',rawOutput:{error:null,result:{content:[{type:'text',text:'Notes <script>unsafe()</script>'},{type:'resource',resource:{uri:'file:///notes',text:'Resource text'}}]}}});
  const card = addToolMsg(tool); card.querySelector('.tool-header').click();
  const text = card.querySelector('.tool-output .tool-section-body').textContent;
  const error = toolOutputText({rawOutput:{error:{code:42,message:'Permission denied'},result:null}});
  const fallback = toolOutputText({rawOutput:{result:{unrecognized:'keep me'},error:null}});
  const structured = toolOutputText({rawOutput:{result:{content:[{type:'text',text:'Found record'}],structuredContent:{id:17,value:'detail'}}}});
  const payload = JSON.stringify({stdout:'first\nsecond\n',literal:'C:\\new\\tools',values:[false,0,null],note:'<img src=x onerror=unsafe()>'});
  const formatted = addToolMsg(mergeToolUpdate(null,{sessionUpdate:'tool_call',toolCallId:'json',title:'Read build result',kind:'read',status:'completed',rawOutput:payload}));
  formatted.querySelector('.tool-header').click();
  const output = formatted.querySelector('.tool-output');
  const multiline = !!output && Array.from(output.querySelectorAll('pre')).some(el=>el.textContent==='first\nsecond\n');
  const literal = !!output && output.textContent.includes('C:\\new\\tools');
  const copied = output ? decodeCodeSource(output) : '';
  const edgeSources = ['{"duplicate":1,"duplicate":2}', '{"id":9007199254740993}', 'printf "\\n"', '{"not":"complete"'];
  const unchanged = edgeSources.every((source,i)=>{
    const c=addToolMsg(mergeToolUpdate(null,{sessionUpdate:'tool_call',toolCallId:'edge'+i,rawOutput:source}));
    return Array.from(c.querySelectorAll('pre')).some(el=>el.textContent===source);
  });
  const extra = toolOutputText({rawOutput:{output:'Message',duration:0,metadata:{notes:'first\nsecond'}}});
  const multi = addToolMsg(mergeToolUpdate(null,{sessionUpdate:'tool_call',toolCallId:'multi',rawOutput:{result:{content:[{type:'text',text:JSON.stringify({output:'one\ntwo'})},{type:'text',text:JSON.stringify({output:'three\nfour'})}]}}}));
  const multiValues = Array.from(multi.querySelectorAll('pre')).map(el=>el.textContent);
  const separateBlocks = multiValues.includes('one\ntwo') && multiValues.includes('three\nfour');
  const dual = {sessionUpdate:'tool_call_update',rawOutput:{output:0},content:[{type:'content',content:{type:'text',text:'Additional result detail'}}]};
  const dualCard = addToolMsg(mergeToolUpdate(null,dual));
  const dualComplete = dualCard.textContent.includes('Additional result detail') && dualCard.textContent.includes('0');
  const rawObject = {output:'source\ntext',metadata:{full:'value'}};
  const sourceCard = addToolMsg(mergeToolUpdate(null,{sessionUpdate:'tool_call_update',rawOutput:rawObject}));
  const objectCopy = decodeCodeSource(sourceCard.querySelector('.tool-output')) === JSON.stringify(rawObject,null,2);
  const resourceCard = addToolMsg(mergeToolUpdate(null,{sessionUpdate:'tool_call_update',rawOutput:{count:1},content:[{type:'content',content:{type:'resource_link',uri:'file:///report.txt',name:'Report'}}]}));
  const resourceKept = resourceCard.textContent.includes('file:///report.txt') && decodeCodeSource(resourceCard.querySelector('.tool-output')).includes('file:///report.txt');
  const safe = !messagesEl.querySelector('script,img');
  for (const el of Array.from(messagesEl.children)) if (el !== formatted) el.remove();
  headerTitle.textContent='Readable tool output'; statusText.textContent='Connected'; messagesEl.scrollTop=0;
  return {text,safe,error,fallback,structured,multiline,literal,copied,payload,unchanged,extra,separateBlocks,dualComplete,objectCopy,resourceKept};
 })()`)
	if state["resourceKept"] != true {
		t.Error("resource content dropped alongside raw output")
	}
	if state["dualComplete"] != true || state["objectCopy"] != true {
		t.Errorf("raw/structured output completeness failed: %v", state)
	}
	if state["separateBlocks"] != true {
		t.Error("MCP text blocks were joined before decoding")
	}
	if !strings.Contains(state["extra"].(string), "metadata") || !strings.Contains(state["extra"].(string), "duration") {
		t.Errorf("lost output fields: %v", state["extra"])
	}
	if state["multiline"] != true || state["literal"] != true || state["copied"] != state["payload"] || state["unchanged"] != true {
		t.Errorf("output formatting changed or flattened data: %v", state)
	}
	if !strings.Contains(state["structured"].(string), "Found record") || !strings.Contains(state["structured"].(string), "detail") {
		t.Errorf("lost structured MCP result: %v", state["structured"])
	}
	if !strings.HasPrefix(state["text"].(string), "Notes <script>unsafe()</script>\nResource text") || !strings.Contains(state["text"].(string), "file:///notes") || state["safe"] != true {
		t.Errorf("MCP result not readable/safe: %v", state)
	}
	if !strings.Contains(state["error"].(string), "Permission denied") || !strings.Contains(state["fallback"].(string), "keep me") {
		t.Errorf("MCP lost detail: %v", state)
	}
	saveUIShot(t, page, "tool-output-phone")
}

// Closest: TestToolTerminalOutputAndDisclosure tests terminal lifecycle. This
// covers complete structured inputs, multiline code and the old Write cutoff.
func TestToolInputsRemainCompleteReadable(t *testing.T) {
	page := openComposerTestPage(t, 844, 844)
	state := page.evalObject(t, `(() => {
  clearMessages(); showChat();
  const command = 'if true; then\n  printf "%s\\n" "first"\nfi';
  const input = {server:'local',tool:'exec_command',arguments:{command,cwd:'/workspace/project',options:{enabled:false,count:0,empty:'',nothing:null}},description:'Run a check'};
  const card = addToolMsg(mergeToolUpdate(null,{sessionUpdate:'tool_call',toolCallId:'input',kind:'execute',title:'Run a check',rawInput:input,content:[{type:'content',content:{type:'text',text:'Operation details'}}]}));
  card.querySelector('.tool-header').click();
  const body = card.querySelector('.tool-body');
  const code = Array.from(body.querySelectorAll('pre')).find(el=>el.textContent===command);
  const copy = body.querySelector('.tool-input.code-block');
  const originalCopy = copyText; let clipboard = null;
  copyText = text => { clipboard = text; return Promise.resolve(true); };
  copy?.querySelector('.code-copy').click(); copyText = originalCopy;
  const unknownLanguage = toolValueHtml({language:'__proto__',code:'do not execute <script>'});
  const longContent = 'const greeting = "hello";\n'.repeat(150)+'// LAST LINE\n';
  const write = addToolMsg(mergeToolUpdate(null,{sessionUpdate:'tool_call',toolCallId:'write',kind:'edit',title:'Write file',_meta:{claudeCode:{toolName:'Write'}},rawInput:{file_path:'/workspace/full.js',content:longContent,create:true}}));
  write.querySelector('.tool-header').click();
  const writeBody = write.querySelector('.tool-body');
  const full = Array.from(writeBody.querySelectorAll('pre')).some(el=>el.textContent===longContent);
  const result = {unknownLanguage:unknownLanguage.includes('do not execute &lt;script&gt;'),multiline:!!code, colored:!!code?.querySelector('.tok-kw'), complete:full,
    allFields:['server','local','tool','exec_command','arguments','cwd','/workspace/project','options','enabled','false','count','0','empty','nothing','null','description','Run a check','Operation details'].every(s=>body.textContent.includes(s)),
    copied:clipboard,stillOpen:card.classList.contains('expanded'),wholeCopy:toolCopyText(card).includes(JSON.stringify(input,null,2)),expectedCopy:JSON.stringify(input,null,2),overflow:document.documentElement.scrollWidth>innerWidth};
  write.remove(); headerTitle.textContent='Readable tool inputs'; statusText.textContent='Connected';
  return result;
 })()`)
	if state["unknownLanguage"] != true || state["multiline"] != true || state["colored"] != true || state["complete"] != true || state["allFields"] != true || state["copied"] != state["expectedCopy"] || state["stillOpen"] != true || state["wholeCopy"] != true || state["overflow"] != false {
		t.Fatalf("input formatting lost readability/data: %v", state)
	}
	saveUIShot(t, page, "tool-inputs-phone")
	page.call(t, "Emulation.setDeviceMetricsOverride", map[string]interface{}{"width": 1200, "height": 844, "deviceScaleFactor": 1, "mobile": false})
	saveUIShot(t, page, "tool-inputs-desktop")
	label := page.eval(t, `(async () => {
   const b=messagesEl.querySelector('.tool-input .code-copy'), original=copyText;
   copyText=async()=>true;
   b.click(); await Promise.resolve(); b.click(); await Promise.resolve(); copyText=original;
   await new Promise(r=>setTimeout(r,1000)); return b.getAttribute('aria-label');
 })()`)
	if label != "Copy input" {
		t.Errorf("copy feedback did not reset: %v", label)
	}
}
