// Execute the shipped JavaScript with a minimal DOM and controlled network/timers.
// This regression test is not a browser screenshot or end-user UX acceptance.
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import vm from 'node:vm';

const go = readFileSync(new URL('./assets.go', import.meta.url), 'utf8');
const source = go.split('const appJavaScript = `')[1].split('\n`')[0];
const themeSource = readFileSync(new URL('../appearance/browser.js', import.meta.url), 'utf8');
assert.ok(source, 'embedded script found');
let document, replacements = 0, focusCalls = 0, disconnected = 0;
class Element {
  constructor(tag) {
    this.tagName = tag.toUpperCase(); this.children = []; this.className = '';
    this.dataset = {}; this.style = {}; this.attributes = {}; this.listeners = {};
    this.classList = {toggle: (name, on) => {
      const values = new Set(this.className.split(' ').filter(Boolean));
      on ? values.add(name) : values.delete(name); this.className = [...values].join(' ');
    }};
  }
  set textContent(value) { this.children = [String(value)]; }
  get textContent() { return this.children.map(c => typeof c === 'string' ? c : c.textContent).join(''); }
  append(...children) { this.children.push(...children); }
  replaceChildren(...children) { if (this === app) replacements++; this.children = children; }
  setAttribute(key, value) { this.attributes[key] = value; }
  getAttribute(key) { return key === 'href' ? this.href ?? null : this.attributes[key] ?? null; }
  addEventListener(name, fn) { this.listeners[name] = fn; }
  removeEventListener(name) { delete this.listeners[name]; }
  focus() { document.activeElement = this; focusCalls++; }
  querySelectorAll(selector) {
    const selectors = selector.split(','); const found = [];
    const matches = n => selectors.some(s => s.startsWith('.') ? n.className.split(' ').includes(s.slice(1)) : n.tagName === s.toUpperCase());
    const visit = n => { for (const c of n.children) if (c instanceof Element) { if (matches(c)) found.push(c); visit(c); } };
    visit(this); return found;
  }
  querySelector(selector) { return this.querySelectorAll(selector)[0] ?? null; }
  contains(element) { return this === element || this.children.some(child => child instanceof Element && child.contains(element)); }
  getContext() { return new Proxy({}, {get: () => () => {}}); }
  getBoundingClientRect() { return {top: 0}; }
  get clientWidth() { return 500; }
  get clientHeight() { return 220; }
  get scrollWidth() { return 1440; }
}
const app = new Element('main'), freshness = new Element('div');
const ids = {'#app': app, '#freshness': freshness, '#overview-link': new Element('a'), '#alerts-link': new Element('a'), '#routes-link': new Element('a'), '#enroll-link': new Element('a'), '#appearance-link': new Element('a'), '#theme-toggle': new Element('button'), '.brand strong': new Element('strong'), 'meta[name="color-scheme"]': new Element('meta')};
document = Object.assign(new EventTarget(), {
  documentElement: new Element('html'), querySelector: id => ids[id], createElement: tag => new Element(tag), activeElement: null,
});
let siteAppearance={site_name:'',theme:'warm'}, appearanceSaves=0;
const node = {node_id: 'one', display_name: 'Node One', online: true, active_alerts: 0, targets: [{target_id: 'cq', current_rtt_ms: 170}]};
const generated_at = '2026-09-09T03:00:00Z';
const registrations=[];let postRequests=0;
let overviewNodes=[node],activeEvents=[],recentEvents=[];
const requests=[];
let comparisonFixture;
const fixture = url => url==='/api/admin/v1/nodes'?{nodes:registrations,static_count:3,max_active:8,install_command:'trusted-install-command',rejoin_command:'trusted-rejoin-command'}:url.includes('/compare?') ? {series: overviewNodes.map(n=>{const target=new URLSearchParams(url.split('?')[1]).get('target');return {node_id:n.node_id,target_id:target,online:n.online,target_available:(n.known_targets||n.targets?.map(t=>t.target_id)||[]).includes(target),points:[]};})} : url.includes('/alerts?') ? {events: recentEvents, generated_at} : url.includes('/nodes/') ? {node, history: [], route: node.targets===null?{visibility:'visible',hops:[{number:1,address:'1.1.1.1'}]}:null, generated_at, primary_target_id: new URLSearchParams(url.split('?')[1]).get('target')||'cq', resolution_seconds: 60} : {nodes: overviewNodes, active_alert_events:activeEvents, generated_at};
let hold = false, holdDetails = false, holdCompare = false, holdAlerts = false, respectAbort = false, failDetails = false, failCompare = false, failAlerts = false, compareStatus = 0, pending = [];
const timers = new Map(); let timerID = 0;
let overviewViewport;
const sandbox = {document, Event, URLSearchParams, AbortController, AbortSignal, location: {hash: '#/'},
  window: {devicePixelRatio: 1, listeners: {}, addEventListener(name, fn) { this.listeners[name] = fn; },
    matchMedia(query) {assert.equal(query,'(max-width: 900px)');return overviewViewport;}},
  getComputedStyle: () => ({getPropertyValue: token => {
    assert.match(token,/^--(?:muted|line-soft|warn-bg|warn-line|series-[1-5])$/);
    return '#254cda';
  }}),
  ResizeObserver: class {observe() {} disconnect() {disconnected++;}},
  setTimeout: (fn, ms) => { timers.set(++timerID, {fn, ms}); return timerID; },
  clearTimeout: id => timers.delete(id),
  fetch: (url,options={}) => {
    requests.push(url);
    const resolve = () => {
      if(url==='/api/admin/v1/appearance'){
        if(options.method==='PUT'){appearanceSaves++;siteAppearance=JSON.parse(options.body);}
        return {ok:true,json:async()=>({...siteAppearance})};
      }
      if(options.method==='POST'){
        postRequests++;
        const body=JSON.parse(options.body);
        if(url.endsWith('/invites'))return {ok:true,json:async()=>({agent_id:'self-test',code:'a'.repeat(64),expires_at:'2099-01-01T00:00:00Z'})};
        if(url.endsWith('/revoke')){registrations.find(r=>r.agent_id===body.agent_id).revoked=true;return {ok:true,json:async()=>({revoked:true})};}
        throw new Error('unexpected POST');
      }
      if (failCompare && url.includes('/compare?')) throw new Error('network failure');
      if (failAlerts && url.includes('/alerts?')) throw new Error('alert failure');
      if (compareStatus && url.includes('/compare?')) return {ok:false,status:compareStatus,json:async()=>({error:'access denied'})};
      if (comparisonFixture && url.includes('/compare?')) return {ok:true,json:async()=>comparisonFixture(url)};
      if (failDetails && url.includes('/nodes/')) throw new Error('detail failure');
      return {ok: true, json: async () => structuredClone(fixture(url))};
    };
    return hold || (holdDetails && url.includes('/nodes/')) || (holdCompare && url.includes('/compare?')) || (holdAlerts && url.includes('/alerts?')) ? new Promise((yes, no) => {
      if(respectAbort)options.signal?.addEventListener('abort',()=>no(new Error('request aborted')),{once:true});
      pending.push(() => { try {yes(resolve());} catch (e) {no(e);} });
    }) : Promise.resolve().then(resolve);
  }
};
const loadApp=()=>{
  overviewViewport=Object.assign(new EventTarget(),{matches:false});
  document.documentElement.dataset.theme=siteAppearance.theme;
  const target=vm.createContext({...sandbox});
  vm.runInContext(themeSource,target);
  vm.runInContext(source,target);
  return target;
};
let context = loadApp();
const run = expression => vm.runInContext(expression, context);
const flush = async () => { for (let i = 0; i < 30; i++) await Promise.resolve(); };
const release = async () => { const waiting = pending; pending = []; waiting.forEach(resolve => resolve()); await flush(); };
const poll = () => { const entry = [...timers.entries()].find(([, t]) => t.ms === 10000 || t.ms === 1000); assert.ok(entry, 'poll scheduled'); timers.delete(entry[0]); return entry[1].fn(); };
await flush();
assert.ok(app.textContent.includes('节点总览'));
assert.ok(app.querySelectorAll('a').some(link=>link.textContent==='节点详情 →'&&link.href==='#/nodes/one?range=24h&target=cq'),'overview carries the displayed target');
assert.equal(replacements, 2, 'initial loading then one complete snapshot');

hold = true;
const initial = app.children[0], priorFocus = focusCalls, priorDisconnect = disconnected;
const refresh = poll();
await flush();
assert.equal(app.children[0], initial, 'retain existing DOM during periodic fetch');
assert.equal(disconnected, priorDisconnect, 'keep chart observers during fetch');
assert.equal(focusCalls, priorFocus, 'poll does not focus main');
await release(); await refresh;
assert.equal(replacements, 3, 'poll commits once, without loading screen');
assert.ok(!app.textContent.includes('正在读取'));
assert.equal(focusCalls, priorFocus);

const densityChoice = value => app.querySelectorAll('.overview-density-choice').find(button=>button.dataset.overviewDensity===value);
const cardGrid = () => app.querySelector('.node-grid');
const disclosure = () => app.querySelector('.node-compact-toggle');
const resizeOverview = narrow => {
  overviewViewport.matches = narrow;
  overviewViewport.dispatchEvent(new Event('change'));
};
assert.equal(densityChoice('auto').getAttribute('aria-pressed'),'true');
assert.equal(cardGrid().dataset.layout,'standard');
const beforeResize = cardGrid();
resizeOverview(true);
assert.equal(cardGrid(),beforeResize,'automatic resize leaves card and link DOM in place');
assert.equal(cardGrid().dataset.layout,'compact');

hold = false; holdCompare = true;
const densityRefresh = poll();
await flush(); // New summary can render while its comparison request is still pending.
const beforeLayoutClick = requests.length;
densityChoice('compact').listeners.click();
resizeOverview(false);
disclosure().listeners.click();
disclosure().focus();
assert.equal(requests.length,beforeLayoutClick,'density and disclosure never trigger a request');
await release(); await densityRefresh;
assert.notEqual(cardGrid(),beforeResize,'periodic response still commits');
assert.equal(densityChoice('compact').getAttribute('aria-pressed'),'true','in-flight poll preserves choice');
assert.equal(cardGrid().dataset.layout,'compact','manual compact wins on wide screens');
assert.equal(disclosure().getAttribute('aria-expanded'),'true','in-flight poll preserves disclosure');
assert.equal(document.activeElement,disclosure(),'poll restores focus to the same node disclosure');
assert.equal(app.querySelector('.node-compact-link').href,'#/nodes/one?range=24h&target=cq','compact detail carries the same target');
disclosure().listeners.click();
assert.equal(disclosure().getAttribute('aria-expanded'),'false');
densityChoice('auto').listeners.click();
assert.equal(cardGrid().dataset.layout,'standard');
document.activeElement=null;
hold = true; holdCompare = false;

const stable = app.children[0]; failCompare = true;
const failed = poll(); await release(); await failed;
assert.equal(app.children[0], stable, 'partial fetch failure retains complete previous snapshot');
assert.ok(freshness.textContent.includes('更新失败'));
failCompare = false;
const recovered = poll(); await release(); await recovered;
assert.ok(freshness.textContent.includes('更新于'));

hold = false;
await run("overviewMetric='loss';route(true)");
assert.ok(app.querySelectorAll('button').find(b => b.dataset.metric === 'loss').className.includes('active'));
await poll();
assert.ok(app.querySelectorAll('button').find(b => b.dataset.metric === 'loss').className.includes('active'), 'metric preserved across polls');

hold = true;
const outdated = poll();
const oldRequests = pending; pending = [];
sandbox.location.hash = '#/nodes/one?range=1h';
const navigation = run('route()');
await release(); await navigation;
assert.ok(app.textContent.includes('NODE DETAIL'));
assert.equal(app.querySelector('.route-panel'),null,'node detail does not duplicate hop details');
assert.equal(ids['#routes-link'].href,'#/routes?node=one&target=cq','top navigation carries current node and resolved target');
assert.ok(ids['#overview-link'].className.includes('active'),'node detail belongs to overview');
assert.ok(app.querySelectorAll('a').filter(link=>link.className.includes('range-button')).every(link=>link.href.includes('&target=cq')),'range changes retain resolved target');
assert.equal(app.querySelector('.diagnostic-panel'),null,'removed diagnostic summary is not rendered');
oldRequests.forEach(resolve => resolve()); await outdated;
assert.ok(app.textContent.includes('NODE DETAIL'), 'late overview cannot overwrite navigation');
assert.equal([...timers.values()].filter(t => t.ms === 10000).length, 1, 'no duplicate poll chains');
const detail = app.children[0]; const detailRefresh = poll();
assert.equal(app.children[0], detail); await release(); await detailRefresh;
assert.ok(app.textContent.includes('NODE DETAIL'));

sandbox.location.hash = '#/alerts?state=all&range=24h';
const alerts = run('route()'); await release(); await alerts;
const alertContent = app.children[0], select = app.querySelector('select'); select.focus();
const alertRefresh = poll(); assert.equal(app.children[0], alertContent); await release(); await alertRefresh;
assert.equal(document.activeElement.tagName, 'SELECT', 'focused filter restored after commit');
assert.equal(document.activeElement.textContent, select.textContent);
hold = false;
node.targets.push({target_id:'chongqing-unicom',current_rtt_ms:181.2,loss_percent:0});
run('navigationData.clear()'); // 模拟新的服务端快照，以下仍验证首次读取。
sandbox.location.hash = '#/routes?node=one&target=chongqing-unicom';
await run('route()');
assert.ok(app.textContent.includes('地区线路参考') && app.textContent.includes('181.2 ms'));
assert.ok(app.textContent.includes('不代表你家网络') && app.textContent.includes('ICMP 未响应'));
assert.ok(app.querySelectorAll('a').some(link => link.href === '#/local-test?node=one'));
assert.ok(app.textContent.includes('未接入'));
assert.ok(app.querySelector('.reference-comparison').textContent.includes('221.7.92.98'));
node.targets.push({target_id:'chongqing-unicom-alt',current_rtt_ms:167.1,p95_ms:174,loss_percent:0},{target_id:'chongqing-unicom-v5',current_rtt_ms:158,p95_ms:166,loss_percent:0});
run('navigationData.clear()');await run('route()');
assert.ok(app.querySelector('.reference-comparison').textContent.includes('167.1 ms') && app.querySelector('.reference-comparison').textContent.includes('158.0 ms'),'compare live targets separately');
const primaryTargets=node.targets;
node.targets=[{target_id:'chongqing-unicom-v5',current_rtt_ms:158,p95_ms:166,loss_percent:0}];
sandbox.location.hash='#/nodes/other-vps?range=24h&target=chongqing-unicom-v5';run('navigationData.clear()');await run('route()');
assert.equal(ids['#routes-link'].href,'#/routes?node=other-vps&target=chongqing-unicom-v5','navigation does not fall back to the first VPS');
const referenceLink=app.querySelectorAll('a').find(link=>link.textContent==='查看该目标线路 →');
assert.equal(referenceLink.href,ids['#routes-link'].href);
assert.equal(app.querySelector('.route-panel'),null);
node.targets=primaryTargets;sandbox.location.hash='#/routes?node=one&target=chongqing-unicom-v5';run('navigationData.clear()');await run('route()');
assert.ok(app.querySelector('.route-panel'),'route page owns the full hop panel');
assert.ok(app.querySelectorAll('a').some(link=>link.href==='#/nodes/one?range=24h&target=chongqing-unicom-v5'),'return to history keeps target');
const comparison=run("renderReferenceComparison({node_id:'one',online:false,targets:[],known_targets:['chongqing-unicom-alt']},['chongqing-unicom-alt'],'chongqing-unicom-alt')");
assert.ok(comparison.textContent.includes('暂无近期采样') && comparison.textContent.includes('未接入') && !comparison.textContent.includes('0.0'),'missing samples are not zero or another target value');
assert.equal(app.querySelectorAll('.region-lane').length,12);
assert.equal(app.querySelectorAll('.region-tile').length,12);
assert.equal(app.querySelectorAll('.region-lane')[1].href,run("routeURL('one','chongqing-unicom-v5')"));
const hops=app.querySelector('.region-hops');hops.open=true;hops.querySelector('summary').focus();
const matrixDOM = app.children[0];
hold = true; const matrixRefresh = poll();
assert.equal(app.children[0],matrixDOM,'route polling retains full matrix');
await release(); await release(); await matrixRefresh;
assert.equal(app.querySelector('.region-hops').open,true,'polling preserves expanded hop details');
assert.equal(document.activeElement,app.querySelector('.region-hops').querySelector('summary'),'polling preserves hop disclosure keyboard focus');
hold = false;
sandbox.location.hash = '#/routes?node=one&target=beijing-unicom';
await run('route()');
assert.ok(app.textContent.includes('没有真实线路数据'));
assert.equal(app.querySelector('.route-stats'),null,'unconnected target clears prior detail');
assert.equal(app.querySelector('.route-panel'),null);
const rendered = run("renderRoute({visibility:'visible',observed_at:'2026-09-09T03:00:00Z',method:'udp',resolved_address:'1.1.1.1',reached:false,hops:[{number:1,address:'1.1.1.1',rtt_ms:12.3},{number:2,address:''},{number:3,address:'1.1.1.1',rtt_ms:13}]},{'1.1.1.1':{asn:13335,status:'ready',network:'<img src=x onerror=bad()>',source:'ipwho.is'}})");
assert.equal(rendered.querySelectorAll('.asn-chip').length,3,'unknown hop interrupts ASN continuity');
assert.ok(rendered.textContent.includes('未确认到达目标') && rendered.textContent.includes('12.3 ms'));
assert.equal(rendered.querySelectorAll('img').length,0,'provider strings rendered as text, not HTML');
assert.ok(rendered.textContent.includes('<img src=x onerror=bad()>'));
node.targets = null; node.known_targets = ['chongqing-unicom']; node.online = false;
run('navigationData.clear()');
sandbox.location.hash = '#/routes?node=one&target=chongqing-unicom';
await run('route()');
assert.ok(app.querySelector('.route-panel')?.textContent.includes('1.1.1.1'),'offline historical route remains accessible');
assert.ok(app.querySelector('.route-stats').textContent.includes('—'),'missing recent metrics not shown as zero');
assert.ok(app.querySelector('.route-data-state').textContent.includes('数据已过期'),'offline metrics are explicitly historical');
run('navigationData.clear()');holdDetails=true;
const slowDetails=run('route()');await flush();
assert.ok(app.querySelector('.region-heat'),'matrix appears while details are pending');
assert.ok(app.textContent.includes('正在读取该目标的线路详情'));
failDetails=true;await release();await slowDetails;
assert.ok(app.querySelector('.region-heat'),'detail failure retains matrix');
assert.ok(app.textContent.includes('线路详情读取失败'));
holdDetails=false;failDetails=false;
sandbox.location.hash = '#/enroll';await run('route()');
const nameInput=app.querySelector('input');nameInput.value='新 VPS';nameInput.listeners.input();
await poll();assert.equal(app.querySelector('input').value,'新 VPS','poll retains entered name');
await run("enrollmentAction('invites',{name:enrollmentState.name})");await flush();
assert.ok(app.textContent.includes('a'.repeat(64)),'one-time code shown');
assert.ok(app.textContent.includes('trusted-rejoin-command'),'rejoin command shown');
await poll();assert.ok(app.textContent.includes('a'.repeat(64)),'poll does not discard code');
assert.equal(postRequests,1,'poll never issues invitations');
registrations.push({agent_id:'self-test',display_name:'新 VPS',last_seen_at:null,revoked:false});await poll();
app.querySelectorAll('button').find(b=>b.textContent==='撤销接入').listeners.click();await flush();
assert.equal(postRequests,1,'first revoke click only asks for confirmation');
assert.ok(app.textContent.includes('确认撤销'));
await run("enrollmentAction('revoke',{agent_id:'self-test'})");await flush();
assert.ok(app.textContent.includes('已撤销'));assert.equal(postRequests,2);
await run("requestJSON('/api/ui/v1/summary');requestJSON('/api/ui/v1/alerts?state=all&range=24h')");await flush();
hold=true;sandbox.location.hash='#/alerts?state=all&range=24h';
const cachedNavigation=run('route()');await flush();
assert.ok(app.textContent.includes('告警记录'),'cached navigation renders before delayed network');
assert.equal(pending.length,0,'cached navigation does not wait for another GET');
assert.ok(freshness.textContent.includes('最近读取的数据'),'cached data is not labelled realtime');
await cachedNavigation;
const freshNavigation=poll();assert.ok(pending.length>0,'cached page still refreshes from Hub');
await release();await freshNavigation;
// 首页比较与持久选择，使用不同目标顺序和未接入节点。
hold=false;
const stored=new Map();sandbox.localStorage={getItem:key=>stored.get(key)||null,setItem:(key,value)=>stored.set(key,value)};
overviewNodes=[
  {node_id:'one',display_name:'节点一',online:true,active_alerts:0,targets:[{target_id:'public-dns',current_rtt_ms:11},{target_id:'chongqing-unicom',current_rtt_ms:277,p95_ms:300,loss_percent:8}],system:{cpu_percent:4,memory_used_bytes:1,memory_total_bytes:4,disk_used_bytes:1,disk_total_bytes:5}},
  {node_id:'two',display_name:'节点二',online:true,active_alerts:1,targets:[{target_id:'public-dns',current_rtt_ms:22}]}
];
activeEvents=[{id:9,node_id:'two',state:'active',rule_type:'p95',target_id:'public-dns',trigger_value:180,threshold:170,started_at:new Date(Date.now()-48*3600000).toISOString()}];
const reload=async()=>{timers.clear();context?.clearCharts();context=loadApp();await flush();};
sandbox.location.hash='#/';await reload();
let cards=app.querySelectorAll('.node-card');
assert.ok(cards[0].textContent.includes('277.0')&&!cards[0].textContent.includes('11.0'),'card uses chosen target, not first');
assert.ok(cards[0].querySelector('.state-label').textContent==='在线','high raw metrics alone do not create alerts');
assert.ok(cards[1].textContent.includes('未接入')&&!cards[1].textContent.includes('22.0'),'missing target does not substitute');
assert.ok(cards[1].querySelector('.card-alert-reasons').textContent.includes('P95 延迟'),'actual alert reason remains visible even for another target');
assert.ok(cards[1].querySelector('.card-alert-reasons').querySelectorAll('a').some(a=>a.href==='#/nodes/two?range=7d&alert=9'),'older active alert opens a history window containing its start');
assert.ok(!cards[0].textContent.includes('Swap')&&!cards[0].textContent.includes('RX 累计')&&!cards[0].textContent.includes('TX 累计'));
assert.ok(app.querySelector('.series-legend').textContent.includes('未接入'));
assert.ok(requests.some(url=>url.includes('/compare?')&&url.includes('target=chongqing-unicom')),'compare request carries the same target');
let targetSelect=app.querySelector('.overview-selection').querySelector('select');targetSelect.value='public-dns';targetSelect.listeners.change();await flush();
cards=app.querySelectorAll('.node-card');assert.ok(cards[0].textContent.includes('11.0')&&cards[1].textContent.includes('22.0'));
assert.ok(cards.every(card=>card.querySelectorAll('a').some(a=>a.href?.includes('target=public-dns'))),'detail links use selected target');
await poll();assert.equal(app.querySelector('.overview-selection').querySelector('select').value,'public-dns','poll retains selection');
assert.equal(stored.get('tinyprobe.overview.target'),'public-dns');
await reload();assert.equal(app.querySelector('.overview-selection').querySelector('select').value,'public-dns','reload restores selection');
stored.set('tinyprobe.overview.target','retired');await reload();assert.ok(app.textContent.includes('此前选择的目标已不可用'));assert.equal(app.querySelector('select').value,'chongqing-unicom');
stored.set('tinyprobe.overview.target','bad/id');await reload();assert.ok(app.textContent.includes('此前保存的目标无效'));assert.ok(!requests.some(url=>url.includes('target=bad%2Fid')));
sandbox.localStorage={getItem(){throw new Error('blocked');},setItem(){throw new Error('blocked');}};await reload();assert.equal(app.querySelector('select').value,'chongqing-unicom','storage denial does not block dashboard');
overviewNodes[0].online=false;overviewNodes[0].known_targets=['chongqing-unicom','public-dns'];overviewNodes[0].targets=[];run('navigationData.clear()');await poll();
cards=app.querySelectorAll('.node-card');assert.ok(cards[0].textContent.includes('数据已过期')&&cards[0].textContent.includes('暂无近期采样'));
assert.ok(cards[0].querySelectorAll('a').some(a=>a.href?.includes('target=chongqing-unicom')),'offline known target retains history link');
overviewNodes=[];run('navigationData.clear()');await poll();assert.ok(app.textContent.includes('尚无 Agent 上报'));
assert.equal(postRequests,2,'overview interactions never issue mutations');

// 同名重新接入后，已撤销身份退出日常视图，暂时离线节点仍可查看。
overviewNodes=[
  {node_id:'retired',display_name:'同名节点',revoked:true,online:false,known_targets:['retired-only'],targets:[]},
  {node_id:'replacement',display_name:'同名节点',online:true,targets:[{target_id:'chongqing-unicom',current_rtt_ms:80}]},
  {node_id:'offline',display_name:'暂时离线',online:false,known_targets:['chongqing-unicom'],targets:[]}
];
recentEvents=[{id:90,node_id:'retired',display_name:'旧身份告警',state:'active',rule_type:'node_offline',trigger_value:3,threshold:3,started_at:generated_at}];
run('navigationData.clear()');await run('route()');
assert.equal(app.querySelectorAll('.node-card').length,2,'revoked identity is absent from overview');
assert.equal(app.querySelector('.summary-pill').textContent,'1 / 2 节点在线','offline active identities still count');
assert.equal(app.querySelectorAll('.series-key').length,2,'comparison uses the same visible nodes');
assert.ok(!app.querySelector('select').textContent.includes('retired-only'),'retired-only targets do not remain selectable');
assert.ok(!app.querySelector('.recent-alerts').textContent.includes('旧身份告警'),'retired events do not distract from current overview');
await poll();assert.equal(app.querySelectorAll('.node-card').length,2,'refresh keeps revoked nodes hidden');
sandbox.location.hash='#/routes';run('navigationData.clear()');await run('route()');
assert.equal(app.querySelector('select').children.length,2,'regional source list excludes revoked identities');
assert.ok(app.querySelector('select').children.some(n=>n.textContent.includes('暂时离线')));
sandbox.location.hash='#/routes?node=retired&target=retired-only';await run('route()');
assert.ok(app.textContent.includes('节点已撤销'),'old route links explain why the node is unavailable');
assert.equal(app.querySelectorAll('select').length,0);
assert.equal(overviewNodes.length,3,'view filtering does not change source records');
overviewNodes=[overviewNodes[0]];sandbox.location.hash='#/';run('navigationData.clear()');await run('route()');
assert.ok(app.textContent.includes('暂无在用节点'));
assert.equal(app.querySelector('.summary-pill').textContent,'0 / 0 节点在线');
assert.equal(postRequests,2,'hiding revoked nodes never deletes records');
recentEvents=[];

// 首次进入首页时，慢曲线或告警不能阻塞已经返回的真实节点卡片。
overviewNodes=[{node_id:'one',display_name:'Node One',online:true,active_alerts:0,targets:[{target_id:'chongqing-unicom',current_rtt_ms:277}]}];
activeEvents=[];run('navigationData.clear()');holdCompare=true;
const slowComparison=run('route()');await flush();
assert.equal(app.querySelectorAll('.node-card').length,1,'summary cards appear before a slow comparison completes');
assert.ok(!app.textContent.includes('正在载入最新状态'));
assert.ok(app.querySelector('.compare-section').textContent.includes('正在读取比较曲线'));
assert.ok(app.querySelector('.recent-alerts').textContent.includes('没有告警事件'),'alerts finish independently of comparison');
const firstTarget=app.querySelector('select');firstTarget.focus();const focusBeforeCurve=focusCalls;
holdCompare=false;await release();await slowComparison;
assert.equal(document.activeElement,firstTarget,'late curve does not steal focus from target selection');
assert.equal(focusCalls,focusBeforeCurve);

run('navigationData.clear()');holdAlerts=true;
const slowAlerts=run('route()');await flush();
assert.equal(app.querySelectorAll('.node-card').length,1,'summary cards appear before slow alerts');
assert.ok(app.querySelector('.series-legend'),'comparison finishes independently of alerts');
assert.ok(app.querySelector('.recent-alerts').textContent.includes('正在读取最近告警'));
holdAlerts=false;await release();await slowAlerts;

run('navigationData.clear()');failCompare=true;await run('route()');
assert.equal(app.querySelectorAll('.node-card').length,1,'cold comparison failure retains real summary');
assert.ok(app.querySelector('.compare-section').textContent.includes('比较曲线读取失败'));
assert.ok(freshness.textContent.includes('部分数据读取失败'),'partial failure is not labelled fully updated');
await run('route()');assert.ok(freshness.textContent.includes('部分数据读取失败'),'cached summary does not hide partial failure');
failCompare=false;failAlerts=true;run('navigationData.clear()');await run('route()');
assert.equal(app.querySelectorAll('.node-card').length,1,'cold alert failure retains real summary');
assert.ok(app.querySelector('.recent-alerts').textContent.includes('最近告警读取失败'));
assert.ok(app.querySelector('.series-legend'),'alert failure does not remove comparison');
failAlerts=false;

run('navigationData.clear()');holdCompare=true;respectAbort=true;
const timedOutCurve=run('route()');await flush();
const deadlineTimer=[...timers.entries()].find(([,timer])=>timer.ms===15000);assert.ok(deadlineTimer);
timers.delete(deadlineTimer[0]);deadlineTimer[1].fn();await timedOutCurve;
assert.equal(app.querySelectorAll('.node-card').length,1,'comparison timeout retains returned summary');
assert.ok(app.querySelector('.compare-section').textContent.includes('比较曲线读取失败'));
holdCompare=false;respectAbort=false;await release();

run('navigationData.clear()');holdCompare=true;
const abandonedOverview=run('route()');await flush();
sandbox.location.hash='#/nodes/one?range=1h&target=chongqing-unicom';await run('route()');
const navigated=app.children[0];holdCompare=false;await release();await abandonedOverview;
assert.equal(app.children[0],navigated,'late section cannot overwrite a newer route');
assert.ok(app.textContent.includes('NODE DETAIL'));

sandbox.location.hash='#/';overviewNodes[0].targets.push({target_id:'public-dns',current_rtt_ms:4});run('navigationData.clear()');holdCompare=true;
const oldTargetLoad=run('route()');await flush();const oldTargetResponses=pending;pending=[];
const changedTarget=app.querySelector('select');changedTarget.value='public-dns';changedTarget.listeners.change();await flush();
const newTargetContent=app.children[0];assert.ok(app.querySelector('.node-card').textContent.includes('4.0'),'switching a target during cold loading does not wait for the new curve');
holdCompare=false;await release();
oldTargetResponses.forEach(resolve=>resolve());await oldTargetLoad;
assert.equal(app.children[0],newTargetContent,'late curve cannot replace another target on the same route');
assert.equal(app.querySelector('select').value,'public-dns');
const authenticatedNodes=overviewNodes;
for(const status of [401,403])for(const nodes of [authenticatedNodes,[]]){
  overviewNodes=nodes;compareStatus=status;run('navigationData.clear()');await run('route()');
  assert.ok(app.textContent.includes('无法读取 Dashboard'),'authentication denial remains fatal, not a partial section error');
  assert.equal(app.querySelectorAll('.node-card').length,0);
}
compareStatus=0;
assert.equal(postRequests,2,'progressive overview never issues mutations');
// The shipped traffic renderer uses the same DOM harness; missing bytes and failed refreshes stay distinct.
vm.runInContext(readFileSync(new URL('./traffic/traffic.js',import.meta.url),'utf8'),context);
const trafficUI=sandbox.window.TinyProbeTraffic;
const currentDay=new Intl.DateTimeFormat('en-CA',{timeZone:'Asia/Shanghai',year:'numeric',month:'2-digit',day:'2-digit'}).format(new Date());
const day={date:currentDay,rx_bytes:300,tx_bytes:600,state:'collecting',reasons:[]};
const trafficReport={node_id:'one',status:'ok',interface:'eth0',timezone:'Asia/Shanghai',updated_at:new Date().toISOString(),days:[day]};
const trafficContent=new Element('section');
trafficContent.append(trafficUI.card(node,'not-connected'));
assert.ok(!trafficContent.querySelector('a').href.includes('target='),'traffic remains accessible when selected public target is absent');
let trafficAlive=true,trafficFailure=false,trafficCalls=0;
const trafficContext={current:()=>trafficAlive,preserve:false,request:async url=>{trafficCalls++;if(trafficFailure)throw new Error('traffic unavailable');return url.includes('/nodes/')?structuredClone(trafficReport):{nodes:[structuredClone(trafficReport)]};}};
await trafficUI.loadOverview(trafficContent,trafficContext);
assert.ok(trafficContent.textContent.includes('今天流量')&&trafficContent.textContent.includes('900 B'));
assert.equal(trafficCalls,1,'all cards share one traffic request');
trafficFailure=true;await trafficUI.loadOverview(trafficContent,trafficContext);
assert.ok(trafficContent.textContent.includes('900 B')&&trafficContent.textContent.includes('更新失败'),'failed traffic refresh retains timestamped known bytes');
trafficFailure=false;trafficReport.days[0]={...day,rx_bytes:0,tx_bytes:0};await trafficUI.loadOverview(trafficContent,trafficContext);
assert.ok(trafficContent.textContent.includes('0 B'),'observed zero is displayed');
trafficReport.days[0]={...day,rx_bytes:null,tx_bytes:null,state:'not_started'};await trafficUI.loadOverview(trafficContent,trafficContext);
assert.ok(!trafficContent.textContent.includes('0 B')&&trafficContent.textContent.includes('未开始统计'),'missing values are not zero');
trafficReport.days[0]={...day,date:'2000-01-01',state:'collecting',reasons:['pending_late_samples']};await trafficUI.loadOverview(trafficContent,trafficContext);
assert.ok(trafficContent.textContent.includes('今天暂无有效采样')&&!trafficContent.textContent.includes('900 B'),'yesterday is not reused after midnight');
const pendingDetail=trafficUI.detail('one',7,trafficContext);await pendingDetail.load();pendingDetail.host.querySelector('.traffic-day').listeners.focus();
assert.ok(pendingDetail.host.querySelector('.traffic-inspection').textContent.includes('等待补传确认')&&!pendingDetail.host.querySelector('.traffic-inspection').textContent.includes('今日更新中'),'yesterday pending late samples is not called today');
trafficReport.days[0]=day;
sandbox.location.hash='#/nodes/one?range=1h&target=cq';
let trafficDetail=trafficUI.detail('one',7,trafficContext);await trafficDetail.load();
assert.ok(trafficDetail.host.querySelectorAll('a').some(link=>link.href.includes('traffic=30')&&link.href.includes('range=1h')&&link.href.includes('target=cq')),'traffic range is independent of quality range');
for (const [height,preserve,expected] of [[162.4,false,'171px'],[65,false,'73px'],[162.4,true,null]]) {
  ids['.topbar']={getBoundingClientRect:()=>({height})};
  const anchored=trafficUI.detail('one',7,{...trafficContext,preserve},{focus:true});
  let landing=null;
  anchored.host.scrollIntoView=({block})=>{landing=[block,anchored.host.style.scrollMarginTop];};
  await anchored.load();
  assert.deepEqual(landing,expected===null?null:['start',expected],'traffic landing uses the current topbar height and skips polling');
}
delete ids['.topbar'];
trafficDetail.host.querySelector('.traffic-day').listeners.focus();
assert.ok(trafficDetail.host.querySelector('.traffic-inspection').textContent.includes('300 字节'),'keyboard focus exposes exact byte count');
const tableDetails=trafficDetail.host.querySelector('details');tableDetails.open=true;tableDetails.listeners.toggle();
trafficDetail=trafficUI.detail('one',7,trafficContext);assert.equal(trafficDetail.host.querySelector('details').open,true,'refresh preserves expanded daily table');
const longTraffic=trafficUI.detail('one',30,trafficContext);await longTraffic.load();
const trafficChart=longTraffic.host.querySelector('.traffic-chart-scroll');assert.equal(trafficChart.scrollLeft,1440,'daily chart initially shows the newest days');
trafficChart.scrollLeft=120;trafficChart.listeners.scroll();await longTraffic.load();assert.equal(longTraffic.host.querySelector('.traffic-chart-scroll').scrollLeft,120,'refresh retains manual chart position');
trafficReport.status='interface_required';trafficReport.reason='ambiguous_route';trafficReport.days=[];
await trafficDetail.load();assert.ok(trafficDetail.host.textContent.includes('存在多个出口')&&!trafficDetail.host.textContent.includes('待升级 Agent'),'new-agent source failure is not mislabeled as legacy');
trafficAlive=false;const staleContent=new Element('section');staleContent.append(trafficUI.card(node,'cq'));
const beforeLate=staleContent.textContent;await trafficUI.loadOverview(staleContent,trafficContext);assert.equal(staleContent.textContent,beforeLate,'late traffic does not mutate abandoned navigation');
trafficAlive=true;trafficContext.request=async()=>{throw Object.assign(new Error('auth'),{status:401});};await assert.rejects(trafficUI.loadOverview(trafficContent,trafficContext),error=>error.status===401,'traffic authentication denial is never swallowed as a section error');
overviewNodes=[{...node,node_id:'one',revoked:false,known_targets:['chongqing-unicom'],targets:[{target_id:'chongqing-unicom',current_rtt_ms:170}]}];
sandbox.location.hash='#/';run("overviewTarget='chongqing-unicom';navigationData.clear()");
const usualFetch=context.fetch;let finishTraffic;
context.fetch=(url,options)=>url==='/api/ui/v1/traffic?days=1'?new Promise(resolve=>{finishTraffic=()=>resolve({ok:true,json:async()=>({nodes:[{...trafficReport,status:'ok',reason:'',days:[{...day,rx_bytes:400,tx_bytes:800}]}]})});}):usualFetch(url,options);
const slowTrafficOverview=run('route()');await flush();
assert.equal(app.querySelectorAll('.node-card').length,1,'slow traffic does not block first node cards');
assert.ok(app.querySelector('.series-legend'),'slow traffic does not block quality curves');
assert.match(app.querySelector('.node-cycle').textContent,/正在读取/,'an unresolved plan does not offer setup');
finishTraffic();await slowTrafficOverview;
assert.ok(app.querySelector('.node-traffic').textContent.includes('1.17 KiB'),'traffic fills its own region after cards');
assert.match(app.querySelector('.node-cycle').textContent,/读取失败/,'missing cycle batch does not hide the daily total or imply an unset plan');
context.fetch=(url,options)=>url==='/api/ui/v1/traffic?days=1'?Promise.reject(new Error('traffic unavailable')):usualFetch(url,options);
run('navigationData.clear()');await run('route()');
assert.equal(app.querySelectorAll('.node-card').length,1,'traffic failure retains first node cards');
assert.ok(app.querySelector('.series-legend')&&app.querySelector('.recent-alerts'),'traffic failure keeps curves and alerts');
assert.ok(app.querySelector('.node-traffic').textContent.includes('1.17 KiB')&&app.querySelector('.node-traffic').textContent.includes('更新失败'),'app retains timestamped traffic values on section failure');
context.fetch=(url,options)=>url==='/api/ui/v1/traffic?days=1'?Promise.resolve({ok:false,status:401,json:async()=>({error:'denied'})}):usualFetch(url,options);
run('navigationData.clear()');await run('route()');
assert.equal(app.querySelectorAll('.node-card').length,0);assert.ok(app.textContent.includes('无法读取 Dashboard'),'traffic 401 reaches the app authentication boundary');
context.fetch=usualFetch;
await run('route()');
const pressedTrafficLink = app.querySelector('.node-traffic');
const pointer = {target:{closest:()=>pressedTrafficLink}, pointerId:1, button:0};
app.listeners.pointerdown?.(pointer);
const beforePoll = requests.length;
await run('route(true)');
assert.ok(requests.length > beforePoll, 'overview keeps fetching while a link is held');
assert.equal(app.querySelector('.node-traffic') === pressedTrafficLink, true, 'held traffic link must survive a background refresh');
sandbox.window.listeners.pointercancel(pointer);
await run('route(true)');
assert.notEqual(app.querySelector('.node-traffic'), pressedTrafficLink, 'redraw resumes after cancellation');

const cycleBatch = {
  full: {state:'complete', settings:{direction:'both',quota:{value:'1.5',unit:'GB'}}, used_bytes:1e9, remaining_bytes:5e8},
  part: {state:'partial', settings:{direction:'both',quota:{value:'0.02',unit:'GB'}}, used_bytes:5e6},
  uncapped: {state:'complete', settings:{direction:'rx',quota:null}, used_bytes:512*2**20},
  unset: {state:'unconfigured', settings:null},
  waiting: {state:'waiting', settings:{direction:'tx',quota:{value:'1.5',unit:'GB'}}, used_bytes:null},
  zero: {state:'complete', settings:{direction:'tx',quota:{value:'1',unit:'GiB'}}, used_bytes:0},
  over: {state:'complete', settings:{direction:'tx',quota:{value:'1',unit:'GiB'}}, used_bytes:2**31},
  lower: {state:'partial', settings:{direction:'both',quota:{value:'0.02',unit:'GB'}}, used_bytes:5999999},
};
const batchCards = new Element('section');
for (const nodeID of Object.keys(cycleBatch)) {
  const model = {...node, node_id:nodeID, known_targets:['cq']};
  batchCards.append(trafficUI.card(model,'cq'), trafficUI.cycleCard(model,'cq'));
  cycleBatch[nodeID].reset_at='2099-12-31T17:30:00+08:00';
}
let batchFetches=0;
await trafficUI.loadOverview(batchCards, {...trafficContext, request:async url=>{
  batchFetches++; assert.equal(url,'/api/ui/v1/traffic?days=1');
  return {nodes:[], cycles:cycleBatch};
}});
assert.equal(batchFetches,1,'plans share the daily overview request');
const cycleCards = batchCards.querySelectorAll('.node-cycle');
const [full,partial,uncapped,unset,waiting,zero,over] = cycleCards;
assert.deepEqual(cycleCards.map(card=>card.querySelector('.resource-number').textContent),
  ['1 GB','至少 5 MB','512 MiB','设置套餐 →','暂无有效用量','0 B','2 GiB','至少 5.99 MB']);
for (const card of cycleCards) assert.doesNotMatch(card.textContent,/下次重置|估算剩余|入站＋出站|只计出站/);
assert.ok(Math.abs(parseFloat(full.querySelector('.bar-fill').style.width)-100/1.5)<0.001);
assert.equal(partial.querySelector('.bar-fill').style.width,'25%');
assert.equal(zero.querySelector('.bar-fill').style.width,'0%');
assert.equal(over.querySelector('.bar-fill').style.width,'100%');
for (const card of [uncapped,unset,waiting]) assert.equal(card.querySelector('.bar-track'),null);
assert.equal(partial.querySelector('a').href,'#/nodes/part?range=24h&section=traffic&target=cq');
assert.equal(unset.querySelector('a').href,'#/nodes/unset?range=24h&section=traffic&target=cq&plan=edit');

const themeStore=new Map();
sandbox.localStorage={getItem:key=>themeStore.get(key)??null,setItem:(key,value)=>themeStore.set(key,value)};
const toggle=()=>ids['#theme-toggle'].listeners.click();
const displayedTheme=()=>document.documentElement.dataset.theme;
siteAppearance={site_name:'海岸站',theme:'sea'};
sandbox.location.hash='#/';
await reload();
const requestCount=requests.length;
let redraws=0;
document.addEventListener('tinymonitor-theme-change',()=>{redraws++;},{once:true});
toggle();
assert.equal(displayedTheme(),'night');
assert.equal(ids['#theme-toggle'].getAttribute('aria-pressed'),'true');
assert.equal(redraws,1,'theme-dependent charts can repaint immediately');
assert.equal(requests.length,requestCount,'shortcut issues no network request');
await poll();
assert.equal(displayedTheme(),'night','background refresh preserves reader mode');
await reload();
toggle();
assert.equal(displayedTheme(),'sea','reloading in dark mode restores the previous light theme');

toggle();
sandbox.location.hash='#/appearance';
await run('route()');
let form=app.querySelector('form');
const editTheme=value=>{form.querySelector('select').value=value;form.listeners.input();};
editTheme('berry');
assert.equal(displayedTheme(),'berry','draft theme previews over the personal mode');
toggle();
assert.equal(displayedTheme(),'night','shortcut can pause the preview without discarding the draft');
assert.equal(form.querySelector('select').value,'berry');
assert.match(form.querySelector('.appearance-status').textContent,/已暂停配色预览/);
assert.equal(appearanceSaves,0);
sandbox.location.hash='#/';
await run('route()');
assert.equal(displayedTheme(),'night','leaving the form returns to the personal mode');
assert.equal(siteAppearance.theme,'sea','leaving only discards the draft');
sandbox.location.hash='#/appearance';
await run('route()');
form=app.querySelector('form');editTheme('berry');
await form.listeners.submit({preventDefault(){}});
assert.equal(appearanceSaves,1);
assert.equal(siteAppearance.theme,'berry');
assert.equal(displayedTheme(),'night','saving site defaults preserves the personal mode');
themeStore.clear();
await reload();
assert.equal(displayedTheme(),'berry','new browsers use the saved site theme');

siteAppearance={site_name:'',theme:'night'};
themeStore.clear();
sandbox.location.hash='#/';
await reload();
assert.equal(displayedTheme(),'night');
toggle();
assert.equal(displayedTheme(),'warm','a new browser can turn off the site default night theme');
await reload();
assert.equal(displayedTheme(),'warm','turning off a dark site persists across reloads');

const comparisonStore=new Map();
sandbox.sessionStorage={getItem:key=>comparisonStore.get(key)??null,setItem:(key,value)=>comparisonStore.set(key,value)};
const originalTarget='chongqing-unicom',v5Target='chongqing-unicom-v5';
overviewNodes=['alpha','bravo','charlie'].map(id=>({
  node_id:id,display_name:id,online:true,targets:[{target_id:v5Target,current_rtt_ms:45}],
  known_targets:id==='alpha'?[v5Target,originalTarget,'custom-point']:[v5Target],
}));
run("overviewTarget='chongqing-unicom-v5';saveOverviewTarget()");
comparisonFixture=url=>{
  const query=new URLSearchParams(url.split('?')[1]),selected=query.getAll('node'),end=Date.parse(generated_at);
  const target=query.get('target'),loss=query.get('metric')==='loss',at=new Date(end-60000).toISOString();
  return {
    start_at:new Date(end-(query.get('range')==='24h'?24:1)*3600000).toISOString(),end_at:generated_at,
    series:overviewNodes.filter(node=>!selected.length||selected.includes(node.node_id)).map(node=>{
      const available=node.known_targets.includes(target);
      const points=!available?[]:target===originalTarget?[{at,value:loss?0:9,sent:2,received:2}]:
        node.node_id==='alpha'?[]:[{at,value:loss?100:null,sent:2,received:0}];
      return {node_id:node.node_id,display_name:node.display_name,target_id:target,target_available:available,points};
    }),
  };
};
const compareCalls=()=>requests.filter(url=>url.includes('/compare?'));
const queryOf=url=>new URLSearchParams(url.split('?')[1]);
await reload();
assert.equal(queryOf(compareCalls().at(-1)).get('range'),'1h','a fresh tab uses the original hour');
assert.deepEqual(queryOf(compareCalls().at(-1)).getAll('node'),[],'initial comparison includes all visible nodes');
const dismiss=app.querySelectorAll('input').find(input=>input.dataset.compareNode==='charlie');
dismiss.checked=false;dismiss.listeners.change();await flush();
assert.deepEqual(queryOf(compareCalls().at(-1)).getAll('node'),['alpha','bravo']);

holdCompare=true;
const hours=app.querySelectorAll('button').find(button=>button.dataset.compareRange==='24h');
hours.listeners.click();await flush();
assert.ok(!app.querySelector('.series-legend'),'new range hides the previous curves while loading');
assert.equal(queryOf(compareCalls().at(-1)).get('range'),'24h');
const stale=pending;pending=[];
const lossButton=app.querySelectorAll('button').find(button=>button.dataset.metric==='loss');
lossButton.listeners.click();await flush();
holdCompare=false;await release();
const updated=app.querySelector('.compare-section');
assert.match(updated.querySelector('.compare-minute-rows').textContent,/alpha缺采样bravo无回包 · 回包 0 \/ 2 · 未响应 100%/);
assert.doesNotMatch(updated.querySelector('.series-legend').textContent,/charlie/);
stale.forEach(resolve=>resolve());await flush();
assert.equal(app.querySelector('.compare-section'),updated,'a late range response never replaces the newer metric');
await reload();
assert.equal(queryOf(compareCalls().at(-1)).get('range'),'24h');
assert.deepEqual(queryOf(compareCalls().at(-1)).getAll('node'),['alpha','bravo'],'a browser reload retains explicit comparison options');

const targetControl=placement=>app.querySelectorAll('select').find(select=>select.dataset.overviewTargetPicker===placement);
const options=select=>select.querySelectorAll('option').map(option=>option.value);
const switchTarget=(select,target)=>{select.value=target;select.listeners.change();};
const panelTarget=targetControl('compare'),topTarget=targetControl('overview');
assert.deepEqual(options(panelTarget),options(topTarget),'both controls use the same available inventory');
assert.ok(options(panelTarget).includes('custom-point'),'catalog keeps custom observed targets');
panelTarget.focus();
const beforePickerPoll=requests.length;
await poll();
assert.ok(requests.length>beforePickerPoll,'overview continues to fetch while interacting with the picker');
assert.equal(targetControl('compare'),panelTarget,'poll does not replace the focused target picker');
assert.equal(document.activeElement,panelTarget);

holdCompare=true;
switchTarget(panelTarget,originalTarget);
assert.equal(topTarget.value,originalTarget,'lower picker sets the upper picker before the response');
assert.ok(!app.querySelector('.series-legend'),'target change clears the previous chart immediately');
await flush();
const priorTargetQuery=queryOf(compareCalls().at(-1));
assert.equal(priorTargetQuery.get('target'),originalTarget);
assert.equal(priorTargetQuery.get('range'),'24h');
assert.equal(priorTargetQuery.get('metric'),'loss');
assert.deepEqual(priorTargetQuery.getAll('node'),['alpha','bravo']);
const staleTarget=pending;pending=[];holdCompare=false;
switchTarget(targetControl('overview'),v5Target);await flush();
assert.equal(targetControl('compare').value,v5Target,'upper picker also sets the lower picker');
staleTarget.forEach(resolve=>resolve());await flush();
assert.match(app.querySelector('.compare-minute-rows').textContent,/alpha缺采样bravo无回包/,'a delayed previous target cannot repaint the current target');

switchTarget(targetControl('compare'),originalTarget);await flush();
assert.match(app.querySelector('.compare-minute-rows').textContent,/alpha回包 2 \/ 2 · 未响应 0.0 %bravo未接入此目标/);
await reload();
assert.equal(targetControl('compare').value,originalTarget);
assert.equal(targetControl('overview').value,originalTarget,'reload reads the one shared target');
const countBeforeClear=compareCalls().length;
app.querySelectorAll('button').find(button=>button.textContent==='清空').listeners.click();await flush();
assert.equal(compareCalls().length,countBeforeClear,'empty selection requests no history');
assert.ok(app.querySelector('.compare-section').textContent.includes('请选择要比较的节点'));
overviewNodes=[{...overviewNodes[0],known_targets:[v5Target],targets:[]}];
await run('route(true)');
assert.deepEqual(options(targetControl('compare')),[v5Target]);
overviewNodes[0].known_targets=[];
await run('route(true)');
assert.equal(targetControl('compare').disabled,true,'an empty target directory cannot select a different point');
console.log('PASS: polling/navigation regression; same-target overview, progressive cold loading, section failure, late responses, focus and authentication boundaries');
console.log('PASS: reader theme, refresh, no network writes, draft, save and dark defaults');
console.log('PASS: opt-in 24-hour comparison, identity filters, same-minute labels, stale responses and reload');
console.log('PASS: shared target inventory, two-way selection, focused picker during polling, and distinct target series');
console.log('PASS: overview density resize, manual choice, disclosure and focus across polling');
