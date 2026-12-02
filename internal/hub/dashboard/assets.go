package dashboard

const indexHTML = `<!doctype html>
<html lang="zh-CN" data-theme="{{.Theme}}">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width,initial-scale=1">
  <meta name="color-scheme" content="{{.ColorScheme}}">
  <meta name="description" content="{{.Name}} · VPS 与地区线路参考">
  <title>{{.Name}}</title>
  <script src="/assets/appearance.js"></script>
  <link rel="stylesheet" href="/assets/style.css">
  <link rel="stylesheet" href="/assets/traffic.css">
</head>
<body>
  <header class="topbar">
    <div class="topbar-inner">
      <a class="brand" href="#/" aria-label="返回总览"><span class="brand-mark" aria-hidden="true"></span><span><strong>{{.Name}}</strong><small>PRIVATE OBSERVATORY</small></span></a>
      <nav class="topnav" aria-label="主导航"><a id="overview-link" class="nav-link active" href="#/">节点总览</a><a id="routes-link" class="nav-link" href="#/routes">地区线路参考</a><a id="local-test-link" class="nav-link" href="#/local-test">本机实测</a><a id="enroll-link" class="nav-link" href="#/enroll">节点接入</a><a id="alerts-link" class="nav-link" href="#/alerts?state=all&amp;range=24h">告警记录</a>{{if .Editable}}<a id="appearance-link" class="nav-link" href="#/appearance">外观</a>{{end}}</nav>
      <div class="account-area">
        <div id="freshness" class="freshness"><span class="sync-dot"></span>等待第一份数据</div>
        <button id="theme-toggle" class="theme-toggle" type="button" aria-label="深色模式" aria-pressed="false">
          <svg class="theme-moon" viewBox="0 0 24 24" aria-hidden="true" focusable="false"><path d="M20.8 15A9 9 0 0 1 9 3.2 9 9 0 1 0 20.8 15Z"/></svg>
          <svg class="theme-sun" viewBox="0 0 24 24" aria-hidden="true" focusable="false"><circle cx="12" cy="12" r="4"/><path d="M12 2v2m0 16v2M2 12h2m16 0h2M5 5l1.4 1.4m11.2 11.2L19 19M5 19l1.4-1.4M17.6 6.4 19 5"/></svg>
        </button>
      </div>
    </div>
  </header>
  <main id="app" tabindex="-1"><div class="page-state">正在读取节点…</div></main>
  <script src="/assets/session.js" defer></script>
  <script src="/assets/traffic.js" defer></script>
  <script src="/assets/app.js" defer></script>
</body>
</html>`

const appJavaScript = `
const app = document.querySelector('#app');
const freshness = document.querySelector('#freshness');
if(location.pathname==='/local-test'){
  const params=new URLSearchParams(location.search),task=new URLSearchParams(location.hash.slice(1)).get('task');
  if(task)params.set('task',task);
  history.replaceState(null,'','/#/local-test'+(params.size?'?'+params:''));
}
let localTestCleanup=null,localTestAssets=null;
async function renderLocalTest(params,context){
  if(!localTestAssets)localTestAssets=Promise.all([
    import('/assets/online-test.mjs'),
    fetch('/assets/online-test.html').then(r=>{if(!r.ok)throw new Error('无法载入本机实测');return r.text();})
  ]).catch(error=>{localTestAssets=null;throw error;});
  const [module,html]=await localTestAssets;
  if(!context.current())return;
  const host=el('section','local-test-host'),root=host.attachShadow({mode:'open'});
  const stylesheet=document.createElement('link');stylesheet.rel='stylesheet';stylesheet.href='/assets/online-test.css';
  root.append(stylesheet,document.importNode(new DOMParser().parseFromString(html,'text/html').querySelector('main'),true));
  context.commit(host);
  localTestCleanup=module.mountSpeedtest(root,params);
  freshness.replaceChildren(el('span','sync-dot'),'按需实测 · 不自动启动');
}
const colors = ['--series-1','--series-2','--series-3','--series-4','--series-5'];
const metricMeta = {
  latency: {label: '当前延迟', key: 'current_rtt_ms', unit: 'ms'},
  p95: {label: 'P95', key: 'p95_ms', unit: 'ms'},
  jitter: {label: 'Jitter', key: 'jitter_ms', unit: 'ms'},
  loss: {label: '丢包', key: 'loss_percent', unit: '%'}
};
const alertMeta = {
  cpu: {label:'CPU 滚动平均', unit:'%', severity:'高'},
  p95: {label:'P95 延迟', unit:'ms', severity:'高'},
  loss: {label:'丢包率', unit:'%', severity:'高'},
  offline: {label:'节点离线', unit:'min', severity:'严重'},
  route_change: {label:'路径变化', unit:'', severity:'提示'}
};
let refreshTimer;
let refreshController;
let routeGeneration = 0;
let renderedHash = null;
const compareRanges={'1h':'1 小时','24h':'24 小时'};
const compareKey='tinyprobe.overview.compare';
let overviewMetric = 'latency';
let compareRange='1h',compareNodes=null,compareMinute=null,comparePickerOpen=false;
try{
  const saved=JSON.parse(sessionStorage.getItem(compareKey));
  if(Object.hasOwn(compareRanges,saved?.range))compareRange=saved.range;
  if(Object.hasOwn(metricMeta,saved?.metric))overviewMetric=saved.metric;
  if(Array.isArray(saved?.nodes)&&saved.nodes.length<=128){
    compareNodes=new Set(saved.nodes.filter(id=>typeof id==='string'&&/^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$/.test(id)));
  }
}catch{}
const overviewTargetKey='tinyprobe.overview.target';
let overviewTarget='chongqing-unicom',overviewTargetNotice='';
try{overviewTarget=localStorage.getItem(overviewTargetKey)||overviewTarget;}catch{}
if(!/^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$/.test(overviewTarget)){overviewTarget='chongqing-unicom';overviewTargetNotice='此前保存的目标无效，已恢复默认目标。';}
const overviewDensityLabels = {auto:'自动',standard:'标准',compact:'紧凑'};
const overviewNarrow = window.matchMedia('(max-width: 900px)');
let overviewDensity = 'auto';
const expandedOverviewNodes = new Set();
let chartCleanups = [];
const chartObservers = new WeakMap();
const el = (tag, className, text) => { const node = document.createElement(tag); if (className) node.className = className; if (text != null) node.textContent = text; return node; };
const formatMetric = (value, unit = '') => value == null ? '—' : Number(value).toFixed(1) + (unit ? ' ' + unit : '');
const formatBytes = value => value == null ? '—' : value >= 1073741824 ? (value / 1073741824).toFixed(2) + ' GiB' : (value / 1048576).toFixed(0) + ' MiB';
const percent = (used, total) => !total ? 0 : Math.max(0, Math.min(100, used / total * 100));
const localTime = value => value ? new Date(value).toLocaleString([], {month:'2-digit',day:'2-digit',hour:'2-digit',minute:'2-digit'}) : '—';
const durationText = (start,end) => { const seconds=Math.max(0,(new Date(end||Date.now())-new Date(start))/1000); if(seconds<60)return Math.round(seconds)+' 秒'; if(seconds<3600)return Math.round(seconds/60)+' 分钟'; if(seconds<86400)return (seconds/3600).toFixed(1)+' 小时'; return (seconds/86400).toFixed(1)+' 天'; };
const nodeTargets = node => [...new Set([...(node.known_targets||[]),...(node.targets||[]).map(t=>t.target_id)])];
function saveOverviewTarget(){try{localStorage.setItem(overviewTargetKey,overviewTarget);}catch{}}
function clearCharts() { chartCleanups.forEach(cleanup => cleanup()); chartCleanups = []; }
const navigationData = new Map();
let navigationEpoch=0;
function invalidateNavigation(){navigationEpoch++;navigationData.clear();}
async function requestJSON(url, signal, reuse=false) {
  const epoch=navigationEpoch;
  const cached=navigationData.get(url);
  if(reuse&&cached&&Date.now()-cached.at<15000)return cached.data;
  const response=await fetch(url,{cache:'no-store',signal});
  if(!response.ok){if(response.status===401||response.status===403)invalidateNavigation();const body=await response.json().catch(()=>({}));throw Object.assign(new Error(body.error||'数据读取失败'),{status:response.status});}
  const data=await response.json();
  if(epoch===navigationEpoch&&!signal?.aborted){if(navigationData.size>=32)navigationData.delete(navigationData.keys().next().value);navigationData.set(url,{at:Date.now(),data});}
  return data;
}
async function warmNavigation(){
  try{
    await requestJSON('/api/admin/v1/nodes',AbortSignal.timeout(15000),true);
    const summary=navigationData.get('/api/ui/v1/summary')?.data,node=summary?.nodes.find(n=>n.node_id.startsWith('hub-'))||summary?.nodes[0];
    const known=node?(node.known_targets||node.targets?.map(t=>t.target_id)||[]):[],target=known.includes('chongqing-unicom')?'chongqing-unicom':known[0];
    if(node&&target)await requestJSON('/api/ui/v1/nodes/'+encodeURIComponent(node.node_id)+'?range=1h&target='+encodeURIComponent(target),AbortSignal.timeout(15000),true);
  }catch{}
}
function stateView(title, copy, action) {
  const box = el('section', 'page-state'); box.append(el('strong', '', title), el('p', '', copy));
  if (action) { const button = el('button', 'button', '重新加载'); button.addEventListener('click', route); box.append(button); }
  app.replaceChildren(box);
}
function pageHead(eyebrow, title, note, aside) {
  const head = el('header', 'page-head'); const text = el('div'); text.append(el('p','eyebrow',eyebrow), el('h1','',title), el('p','page-note',note)); head.append(text); if (aside) head.append(aside); return head;
}
function statusInfo(node) {
  if(node.revoked)return {label:'已撤销',className:'offline'};
  if (!node.online) return {label:'离线', className:'offline'};
  if (node.active_alerts > 0) return {label:node.active_alerts+' 条活动告警', className:'warning'};
  return {label:'在线', className:'online'};
}
function metricCell(label, value, warning) { const cell = el('div','metric-cell'); cell.append(el('span','metric-label',label), el('strong','metric-value' + (warning ? ' warning':''),value)); return cell; }
function resource(label, used, total) {
  const row = el('div','resource-row'); const value = percent(used,total); const track = el('span','bar-track'); const fill = el('span','bar-fill'); fill.style.width = value + '%'; track.append(fill);
  row.append(el('span','',label),track,el('span','resource-number',total ? value.toFixed(0)+'%' : '—')); return row;
}
function updateOverviewDensity(content) {
  const grid = content.querySelector('.node-grid');
  if (!grid) return;
  const layout = overviewDensity==='auto' ? (overviewNarrow.matches?'compact':'standard') : overviewDensity;
  grid.dataset.layout = layout;
  content.querySelector('.overview-density-current').textContent = '当前'+overviewDensityLabels[layout];
  for (const button of content.querySelectorAll('.overview-density-choice')) {
    button.setAttribute('aria-pressed',String(button.dataset.overviewDensity===overviewDensity));
  }
}
overviewNarrow.addEventListener('change',()=>updateOverviewDensity(app));
function overviewDensityControls() {
  const toolbar = el('div','overview-density');
  const group = el('div','overview-density-options');
  group.setAttribute('role','group');
  group.setAttribute('aria-label','节点显示密度');
  for (const [value,label] of Object.entries(overviewDensityLabels)) {
    const button = el('button','overview-density-choice',label);
    button.type = 'button';
    button.dataset.overviewDensity = value;
    button.addEventListener('click',()=>{overviewDensity=value;updateOverviewDensity(app);});
    group.append(button);
  }
  const current = el('span','overview-density-current');
  current.setAttribute('aria-live','polite');
  toolbar.append(group,current);
  return toolbar;
}
function updateOverviewDisclosure(card,button) {
  const expanded = expandedOverviewNodes.has(button.dataset.overviewDisclosure);
  const label = expanded ? '收起' : '展开';
  card.classList.toggle('node-expanded',expanded);
  button.setAttribute('aria-expanded',String(expanded));
  button.setAttribute('aria-label',label+' '+button.dataset.nodeName);
  button.textContent = label;
}
function renderNodeCard(node, targetID, activeEvents=[]) {
  const target = node.targets?.find(t=>t.target_id===targetID),available=nodeTargets(node).includes(targetID);
  const state = statusInfo(node), name = node.display_name || node.node_id;
  const card = el('article','node-card '+state.className);
  const detailURL = '#/nodes/' + encodeURIComponent(node.node_id) + '?range=24h&target='+encodeURIComponent(targetID);
  const lastReport = '最后上报 '+localTime(node.last_seen_at)+(node.online?'':' · 数据已过期');
  const head = el('div','card-head'), title = el('div','node-title-wrap'), line = el('div','node-title');
  const heading = el('h2','node-name');
  heading.append(el('span',available?'node-standard-name':'',name));
  if (available) {
    const link = el('a','node-compact-link',name);
    link.href = detailURL;
    link.dataset.overviewNodeLink = 'name:'+node.node_id;
    heading.append(link);
  }
  line.append(el('span','status-dot '+state.className),heading);
  title.append(line,el('p','node-meta',[node.region_label,node.node_id].filter(Boolean).join(' · ')));
  head.append(title,el('span','state-label '+state.className,state.label));
  if (!node.online) head.append(el('span','node-compact-report',lastReport));
  card.append(head);

  const hero = el('div','hero-metric'), heroValue = el('div');
  heroValue.append(el('span','metric-label',node.online?'当前延迟':'上次延迟'),el('div','metric-big',target?.current_rtt_ms == null ? '—' : Number(target.current_rtt_ms).toFixed(1)));
  if (target?.current_rtt_ms != null) heroValue.querySelector('.metric-big').append(el('span','','ms'));
  const quality = el('div','quality-note'+(available&&target?'':' missing'));
  quality.append(el('span','','目标 ' + routeTargetLabel(targetID)),document.createElement('br'),el('strong','',!available?'未接入':target?'5 分钟质量窗口':'暂无近期采样'));
  hero.append(heroValue,quality);
  card.append(hero);

  const grid = el('div','metric-grid');
  const loss = metricCell('ICMP 未响应',formatMetric(target?.loss_percent,'%'));
  loss.className += ' node-loss';
  loss.title = 'ICMP 未响应 · 5 分钟';
  loss.querySelector('.metric-label').append(el('span','node-loss-window',' · 5 分钟'));
  grid.append(metricCell('P95 · 5 分钟',formatMetric(target?.p95_ms,'ms')),metricCell('Jitter',formatMetric(target?.jitter_ms,'ms')),loss,metricCell('CPU',formatMetric(node.system?.cpu_percent,'%')));
  card.append(grid);
  const resources = el('div','resource-list');
  resources.append(resource('内存',node.system?.memory_used_bytes,node.system?.memory_total_bytes),resource('磁盘',node.system?.disk_used_bytes,node.system?.disk_total_bytes));
  if(window.TinyProbeTraffic && document.querySelector('#appearance-link')){
    resources.className += ' cycle-resources';
    resources.append(window.TinyProbeTraffic.cycleCard(node,targetID));
  }
  card.append(resources);
  if(window.TinyProbeTraffic)card.append(window.TinyProbeTraffic.card(node,targetID));

  const toggle = el('button','node-compact-toggle');
  toggle.type = 'button';
  toggle.dataset.overviewDisclosure = node.node_id;
  toggle.dataset.nodeName = name;
  toggle.addEventListener('click',()=>{
    if (!expandedOverviewNodes.delete(node.node_id)) expandedOverviewNodes.add(node.node_id);
    updateOverviewDisclosure(card,toggle);
  });
  card.append(toggle);
  if(node.active_alerts>0){const reasons=el('div','card-alert-reasons');activeEvents.filter(e=>e.node_id===node.node_id&&e.state==='active').slice(0,2).forEach(event=>{const link=el('a','text-button',(alertMeta[event.rule_type]?.label||event.rule_type)+' · '+(event.target_id?routeTargetLabel(event.target_id):'节点资源／状态')+' · 触发值 '+formatMetric(event.trigger_value,alertMeta[event.rule_type]?.unit));link.href='#/nodes/'+encodeURIComponent(node.node_id)+'?range='+alertRange(event)+'&alert='+event.id;reasons.append(link);});const all=el('a','text-button','查看 '+node.active_alerts+' 条活动告警 →');all.href='#/alerts?state=active&range=30d&node='+encodeURIComponent(node.node_id);reasons.append(all);card.append(reasons);}
  const foot = el('footer','card-foot');
  const detail = el(available?'a':'span','text-button',available?'节点详情 →':'此目标未接入');
  if (available) {
    detail.href = detailURL;
    detail.dataset.overviewNodeLink = 'detail:'+node.node_id;
  }
  foot.append(el('span','last-seen',lastReport),detail);
  card.append(foot);
  return card;
}
function sectionHead(title, meta) { const head = el('div','section-head'); head.append(el('h2','section-title',title),el('span','section-meta',meta)); return head; }
function chartPanel(title, meta, className='') { const panel = el('section','panel '+className); panel.append(sectionHead(title,meta)); const wrap=el('div','chart-wrap'); const canvas=el('canvas','chart'); canvas.setAttribute('role','img'); canvas.setAttribute('aria-label',title+'图'); wrap.append(canvas,el('div','chart-caption','空白区间表示未收到采样，不补零')); panel.append(wrap); return {panel,canvas}; }
const chartInset={l:46,r:16,t:18,b:26};
function mountChart(canvas, datasets, unit, domain, highlight) {
  chartObservers.get(canvas)?.();
  const redraw=()=>drawChart(canvas,datasets,unit,highlight,domain);
  redraw();
  const observer=new ResizeObserver(redraw);
  observer.observe(canvas);
  document.addEventListener('tinymonitor-theme-change',redraw);
  const cleanup=()=>{
    observer.disconnect();
    document.removeEventListener('tinymonitor-theme-change',redraw);
  };
  chartObservers.set(canvas,cleanup);chartCleanups.push(cleanup);
}
function drawChart(canvas,datasets,unit,highlight,domain) {
  const width = Math.max(280,canvas.clientWidth); const height=Math.max(190,canvas.clientHeight); const ratio=Math.min(2,window.devicePixelRatio||1); canvas.width=width*ratio; canvas.height=height*ratio; const ctx=canvas.getContext('2d'); ctx.scale(ratio,ratio); ctx.clearRect(0,0,width,height);
  const style=getComputedStyle(canvas);
  const color=token=>style.getPropertyValue(token).trim();
  let minT=domain?.[0]??Infinity,maxT=domain?.[1]??-Infinity,maximum=-Infinity;
  for(const dataset of datasets)for(const point of dataset.points){
    if(!domain){const at=Date.parse(point.at);if(Number.isFinite(at)){minT=Math.min(minT,at);maxT=Math.max(maxT,at);}}
    if(point.value!=null)maximum=Math.max(maximum,Number(point.value));
  }
  const pad=chartInset,plotW=width-pad.l-pad.r,plotH=height-pad.t-pad.b;
  if(!Number.isFinite(maximum)||!Number.isFinite(minT)){ctx.fillStyle=color('--muted');ctx.font='13px system-ui';ctx.textAlign='center';ctx.fillText('此区间暂无可绘制数据',width/2,height/2);return;}
  if(minT===maxT)maxT=minT+60000;
  const scale=Math.max(maximum,unit==='%'?1:0);
  const maxV=domain&&unit==='%'?100:scale<=0?1:scale*1.15;
  ctx.font='10px ui-monospace,monospace'; ctx.textAlign='right'; ctx.textBaseline='middle'; for(let i=0;i<=4;i++){const y=pad.t+plotH*i/4;ctx.strokeStyle=color('--line-soft');ctx.lineWidth=1;ctx.beginPath();ctx.moveTo(pad.l,y);ctx.lineTo(width-pad.r,y);ctx.stroke();ctx.fillStyle=color('--muted');ctx.fillText((maxV*(4-i)/4).toFixed(maxV<10?1:0)+(i===0?' '+unit:''),pad.l-8,y);}
  if(highlight){const start=new Date(highlight.start).getTime(),end=new Date(highlight.end||Date.now()).getTime(),x1=pad.l+(Math.max(minT,start)-minT)/(maxT-minT)*plotW,x2=pad.l+(Math.min(maxT,end)-minT)/(maxT-minT)*plotW;if(x2>=pad.l&&x1<=width-pad.r&&x2>=x1){ctx.fillStyle=color('--warn-bg');ctx.fillRect(Math.max(pad.l,x1),pad.t,Math.max(2,Math.min(width-pad.r,x2)-Math.max(pad.l,x1)),plotH);ctx.strokeStyle=color('--warn-line');ctx.beginPath();ctx.moveTo(Math.max(pad.l,x1),pad.t);ctx.lineTo(Math.max(pad.l,x1),pad.t+plotH);ctx.stroke();}}
  datasets.forEach((dataset,index)=>{
    const ink=color(dataset.color||colors[index%colors.length]),isolated=[];
    ctx.strokeStyle=ink;ctx.lineWidth=1.8;ctx.lineJoin='round';ctx.lineCap='round';ctx.beginPath();
    dataset.points.forEach((point,i)=>{
      if(point.value==null)return;
      const x=pad.l+(Date.parse(point.at)-minT)/(maxT-minT)*plotW,y=pad.t+(1-Number(point.value)/maxV)*plotH;
      const starts=dataset.points[i-1]?.value==null||point.gap_before,next=dataset.points[i+1];
      if(starts)ctx.moveTo(x,y);else ctx.lineTo(x,y);
      if(starts&&(next?.value==null||next.gap_before))isolated.push([x,y]);
    });
    ctx.stroke();
    ctx.fillStyle=ink;ctx.beginPath();
    for(const [x,y] of isolated){ctx.moveTo(x+2.6,y);ctx.arc(x,y,2.6,0,2*Math.PI);}
    ctx.fill();
  });
  const timeLabel=at=>maxT-minT>6*3600000?localTime(at):new Date(at).toLocaleTimeString([],{hour:'2-digit',minute:'2-digit'});
  ctx.fillStyle=color('--muted');ctx.textBaseline='bottom';ctx.textAlign='left';ctx.fillText(timeLabel(minT),pad.l,height-2);ctx.textAlign='right';ctx.fillText(timeLabel(maxT),width-pad.r,height-2);
}
function legend(series,metric) { const row=el('div','series-legend'); series.forEach(item=>{const key=el('div','series-key'); const swatch=el('span','series-line'); swatch.style.background='var('+item.color+')'; key.append(swatch,el('span','',item.display_name||item.node_id),el('strong','series-value',item.target_available===false?'未接入':!item.points.length?'区间无采样':formatMetric(item.points.at(-1).value,metricMeta[metric].unit)+(item.online===false?' · 已过期':''))); row.append(key);}); return row; }

function overviewTargetField(label,name,placement,options,target,onChange){
  const field=filterSelect(label,target,options.length?options:[['','暂无测试点']],onChange);
  const select=field.querySelector('select');
  select.setAttribute('aria-label',name);
  select.dataset.overviewTargetPicker=placement;
  select.value=target;select.disabled=!options.length;
  select.addEventListener('blur',()=>{heldOverviewPointer=null;});
  return field;
}

function comparePanel(nodes, picked, range, metric, targetField){
  const section=el('section','compare-section');
  const heading=el('div','section-head');
  heading.append(el('h2','section-title','同目标 · 同指标比较'));section.append(heading);
  const panel=el('div','compare-panel'),controls=el('div','compare-controls');
  const toolbar=el('div','compare-toolbar'),tabs=el('div','metric-tabs'),ranges=el('div','range-tabs');
  const legends=el('div','legend-host'),wrap=el('div','compare-chart-wrap');
  const loading=()=>{legends.replaceChildren();wrap.replaceChildren(el('p','compare-empty','正在读取比较曲线…'));panel.setAttribute('aria-busy','true');};
  const change=()=>{
    try{sessionStorage.setItem(compareKey,JSON.stringify({range:compareRange,metric:overviewMetric,nodes:compareNodes===null?null:[...compareNodes]}));}catch{}
    loading();route(true);
  };
  tabs.setAttribute('role','group');tabs.setAttribute('aria-label','比较指标');
  ranges.setAttribute('role','group');ranges.setAttribute('aria-label','比较时长');
  for(const [key,meta] of Object.entries(metricMeta)){
    const button=el('button','metric-tab'+(key===metric?' active':''),meta.label);
    button.type='button';button.dataset.metric=key;button.setAttribute('aria-pressed',String(key===metric));
    button.addEventListener('click',()=>{if(key!==overviewMetric){overviewMetric=key;change();}});tabs.append(button);
  }
  for(const [key,text] of Object.entries(compareRanges)){
    const button=el('button','range-button'+(key===range?' active':''),text);
    button.type='button';button.dataset.compareRange=key;button.setAttribute('aria-pressed',String(key===range));
    button.addEventListener('click',()=>{if(key!==compareRange){compareRange=key;change();}});ranges.append(button);
  }
  targetField.className='filter-field compare-target-field';
  toolbar.append(targetField,ranges,tabs);
  const picker=el('details','compare-node-filter');picker.open=comparePickerOpen;
  if(comparePickerOpen)picker.setAttribute('open','');
  picker.addEventListener('toggle',()=>{if(app.contains(picker))comparePickerOpen=picker.open;});
  const label=el('summary','','选择节点 · '+picked.size+' / '+nodes.length);
  label.dataset.comparePicker='true';
  const list=el('div','compare-node-list'),names=new Map();
  nodes.forEach(node=>names.set(node.display_name,(names.get(node.display_name)||0)+1));
  nodes.forEach(node=>{
    const item=el('label','compare-node-option'),box=el('input');
    const name=node.display_name||node.node_id;box.type='checkbox';box.checked=picked.has(node.node_id);box.dataset.compareNode=node.node_id;
    item.append(box,el('span','',name+(names.get(name)>1?' · '+node.node_id:'')));list.append(item);
    box.addEventListener('change',()=>{
      const next=new Set(compareNodes??nodes.map(item=>item.node_id));
      if(box.checked)next.add(node.node_id);else next.delete(node.node_id);
      compareNodes=next;change();
    });
  });
  const all=el('button','button','全选');all.type='button';all.addEventListener('click',()=>{compareNodes=null;change();});
  const none=el('button','button','清空');none.type='button';none.addEventListener('click',()=>{compareNodes=new Set();change();});
  const actions=el('div','compare-node-actions');actions.append(all,none);
  picker.append(label,list,actions);controls.append(toolbar,picker);
  panel.append(controls,legends,wrap);section.append(panel);loading();
  return {section,panel,legends,wrap,loading};
}

function minuteText(point,available,meta){
  if(!available)return '未接入此目标';
  if(!point)return '缺采样';
  if(point.sent===0)return '有采样 · 无法确认发包';
  const value=point.value==null?meta.label+'不可用':formatMetric(point.value,meta.unit);
  if(point.sent==null)return value+' · 发包数不可用';
  const counts='回包 '+point.received+' / '+point.sent;
  if(point.received===0)return '无回包 · '+counts+' · 未响应 100%'+(meta.unit==='%'?'':' · '+value);
  const missed=100*(point.sent-point.received)/point.sent;
  return counts+' · '+(meta.unit==='%'?'未响应 '+value:value+' · 未响应 '+formatMetric(missed,'%'));
}

function renderCompareChart(wrap,comparison,metric){
  const unit=metricMeta[metric].unit,minute=60000;
  const first=Date.parse(comparison.start_at),last=Date.parse(comparison.end_at)-minute;
  const plot=el('div','compare-plot'),canvas=el('canvas','chart compare-chart'),marker=el('span','compare-guide');
  canvas.setAttribute('role','img');canvas.setAttribute('aria-label','节点同目标同指标比较趋势图');
  marker.setAttribute('aria-hidden','true');plot.append(canvas,marker);
  const info=el('div','compare-minute'),controls=el('div','compare-time-controls');
  const slider=el('input','compare-time-slider'),text=el('strong','compare-minute-time'),rows=el('ul','compare-minute-rows');
  const prev=el('button','button','‹'),next=el('button','button','›');
  slider.type='range';slider.min='0';slider.max=String((last-first)/minute);slider.step='1';slider.setAttribute('aria-label','对照分钟');slider.dataset.compareTime='slider';
  prev.type=next.type='button';prev.setAttribute('aria-label','前一分钟');next.setAttribute('aria-label','后一分钟');
  prev.dataset.compareTime='prev';next.dataset.compareTime='next';
  controls.append(prev,slider,next);info.append(text,controls,rows);
  wrap.replaceChildren(plot,el('p','chart-caption','每点 1 分钟。点图或拖动滑块对照，缺采样处断开。'),info);
  const byMinute=comparison.series.map(item=>new Map(item.points.map(point=>[Date.parse(point.at),point])));
  const lastObserved=Math.max(first,...comparison.series.map(item=>Date.parse(item.points.at(-1)?.at)||first));
  let visibleStep;
  const show=index=>{
    const max=Math.max(0,Number(slider.max));
    const step=Math.max(0,Math.min(max,Math.round(index)));
    if(step===visibleStep)return;
    visibleStep=step;
    compareMinute=first+step*minute;
    const stamp=new Date(compareMinute).toLocaleString([],{month:'2-digit',day:'2-digit',hour:'2-digit',minute:'2-digit',timeZoneName:'short'});
    const fraction=max?step/max:0;
    slider.value=String(step);slider.setAttribute('aria-valuetext',stamp);
    text.textContent='对照分钟 '+stamp;prev.disabled=step===0;next.disabled=step===max;
    marker.style.left='calc('+(fraction*100)+'% + '+(chartInset.l-fraction*(chartInset.l+chartInset.r))+'px)';
    rows.replaceChildren(...comparison.series.map((item,i)=>{
      const row=el('li'),name=el('span','',item.display_name||item.node_id),swatch=el('span','series-line');
      swatch.style.background='var('+item.color+')';
      row.append(swatch,name,el('strong','',minuteText(byMinute[i].get(compareMinute),item.target_available!==false,metricMeta[metric])));return row;
    }));
  };
  if(!Number.isFinite(first)||!Number.isFinite(last)){marker.hidden=info.hidden=true;return ()=>mountChart(canvas,comparison.series,unit);}
  const fromPointer=event=>{
    const box=canvas.getBoundingClientRect(),width=box.width-chartInset.l-chartInset.r;
    if(width>0)show((event.clientX-box.left-chartInset.l)/width*Number(slider.max));
  };
  canvas.addEventListener('pointermove',event=>{if(event.pointerType==='mouse')fromPointer(event);});
  canvas.addEventListener('click',fromPointer);
  slider.addEventListener('input',()=>show(Number(slider.value)));
  prev.addEventListener('click',()=>show(Number(slider.value)-1));
  next.addEventListener('click',()=>show(Number(slider.value)+1));
  return ()=>{
    show(((compareMinute>=first&&compareMinute<=last?compareMinute:lastObserved)-first)/minute);
    mountChart(canvas,comparison.series,unit,[first,last]);
  };
}
// 按下到松手期间仍然轮询，暂缓重绘手指正在操作的控件。
let heldOverviewPointer = null;
app.addEventListener('pointerdown', event => {
  if (event.button === 0 && event.target.closest('.overview-selection,.overview-density,.node-compact-toggle,.node-compact-link,.node-traffic,.traffic-cycle-card,.card-foot,.compare-controls,.compare-plot,.compare-minute')) heldOverviewPointer = event.pointerId;
});
function releaseOverviewPointer(event) {
  if (heldOverviewPointer === event.pointerId) heldOverviewPointer = null;
}
window.addEventListener('pointerup', releaseOverviewPointer, true);
window.addEventListener('pointercancel', releaseOverviewPointer, true);
window.addEventListener('blur', () => { heldOverviewPointer = null; });
// A native select may remain open after pointerup. Let the focused control finish.
function holdOverviewCommit(context){
  return context.preserve&&(heldOverviewPointer!==null||
    (context.polling&&app.contains(document.activeElement)&&Boolean(document.activeElement?.dataset.overviewTargetPicker)));
}
async function renderOverview(context) {
  const requestJSON=context.request,metric=overviewMetric,range=compareRange,selected=compareNodes,requestedTarget=overviewTarget;
  const settle=promise=>promise.then(data=>({data}),error=>({error}));
  const fetchCompare=(target,ids)=>{
    if(!target||ids?.length===0)return Promise.resolve({data:{series:[]}});
    const params=new URLSearchParams({metric,range,target});
    ids?.forEach(id=>params.append('node',id));
    const url='/api/ui/v1/compare?'+params,cached=navigationData.get(url);
    if(range==='24h'&&cached&&Math.floor(cached.at/60000)===Math.floor(Date.now()/60000))return Promise.resolve({data:cached.data});
    return settle(requestJSON(url));
  };
  const summaryRequest=requestJSON('/api/ui/v1/summary'),alertsRequest=settle(requestJSON('/api/ui/v1/alerts?state=all&range=24h'));
  const firstComparison=range==='1h'&&selected===null?fetchCompare(requestedTarget,null):null;
  const allSummary=await summaryRequest;
  if(!context.current())return;
  const summary={...allSummary,nodes:allSummary.nodes.filter(node=>!node.revoked)};
  const visibleNodeIDs=new Set(summary.nodes.map(node=>node.node_id));
  const online = summary.nodes.filter(node=>node.online).length;
  const headingControls = el('div','overview-heading-controls');
  headingControls.append(el('div','summary-pill',online+' / '+summary.nodes.length+' 节点在线'));
  if (summary.nodes.length) headingControls.append(overviewDensityControls());
  const content=el('div','overview-page');
  content.append(pageHead('FLEET OVERVIEW','节点总览','公共目标线路质量与资源状态；离线数据保留显示，但明确标为过期。',headingControls));
  if(!summary.nodes.length){
    if(holdOverviewCommit(context))return;
    content.append(el('section','page-state',allSummary.nodes.length?'暂无在用节点，请到节点接入添加新节点。':'尚无 Agent 上报'));context.commit(content);freshness.replaceChildren(el('span','sync-dot'),'更新于 '+new Date(summary.generated_at).toLocaleTimeString());
    const results=await Promise.all([firstComparison,alertsRequest]);
    const denied=results.find(result=>result?.error?.status===401||result?.error?.status===403);if(denied)throw denied.error;
    return;
  }
  const known=[...new Set(summary.nodes.flatMap(nodeTargets))].sort();
  const targetID=known.includes(requestedTarget)?requestedTarget:known.includes('chongqing-unicom')?'chongqing-unicom':known[0]||'';
  const targetNotice=!targetID?'尚无已接入公共目标。':targetID!==requestedTarget?'此前选择的目标已不可用，当前显示 '+routeTargetLabel(targetID)+'。':overviewTargetNotice;
  const picked=new Set([...visibleNodeIDs].filter(id=>selected===null||selected.has(id))),ids=[...picked].sort();
  const compareView=JSON.stringify([targetID,metric,range,ids]);
  const comparisonRequest=targetID===requestedTarget&&firstComparison?firstComparison:fetchCompare(targetID,firstComparison?null:ids);
  const previousTarget=app.querySelector('.node-grid')?.dataset.target;
  const preserve=context.preserve&&previousTarget===targetID&&app.querySelector('.compare-section')?.dataset.view===compareView;
  const targetOptions=known.map(id=>[id,routeTargetLabel(id)]);
  const chooseTarget=target=>{
    if(!known.includes(target)||target===overviewTarget)return;
    heldOverviewPointer=null;
    overviewTarget=target;overviewTargetNotice='';saveOverviewTarget();
    for(const select of content.querySelectorAll('select'))if(select.dataset.overviewTargetPicker)select.value=target;
    comparisonUI.loading();route(true);
  };
  const comparisonUI=comparePanel(summary.nodes,picked,range,metric,overviewTargetField('测试点','测试点','compare',targetOptions,targetID,chooseTarget));
  const selection=el('section','panel overview-selection');
  const overviewField=overviewTargetField('统一观测目标','首页公共目标','overview',targetOptions,targetID,chooseTarget);
  selection.append(overviewField,el('p','route-meta','节点卡片、曲线和详情入口使用同一目标；未接入的节点不会沿用其他目标数据。'));
  if(targetNotice)selection.append(el('p','route-meta',targetNotice));
  content.append(selection);
  const grid=el('section','node-grid');grid.dataset.target=targetID;summary.nodes.forEach(node=>grid.append(renderNodeCard(node,targetID,summary.active_alert_events||[])));content.append(grid);
  const trafficRequest=window.TinyProbeTraffic?window.TinyProbeTraffic.loadOverview(content,context):Promise.resolve(false);
  const {section:compare,panel,legends,wrap}=comparisonUI;
  compare.dataset.view=compareView;content.append(compare);
  const recent=el('section','recent-alerts');const recentHead=sectionHead('最近告警','最近 24 小时 · 最多 5 条');const allAlerts=el('a','text-button','查看全部 →');allAlerts.href='#/alerts?state=all&range=24h';recentHead.append(allAlerts);recent.append(recentHead);const alertList=el('div','alert-list compact');alertList.append(el('div','alert-empty','正在读取最近告警…'));recent.append(alertList);recent.setAttribute('aria-busy','true');content.append(recent);
  const commitOverview=()=>{
    updateOverviewDensity(content);
    for (const card of grid.querySelectorAll('.node-card')) updateOverviewDisclosure(card,card.querySelector('.node-compact-toggle'));
    context.commit(content);overviewTarget=targetID||'chongqing-unicom';overviewTargetNotice=targetNotice;saveOverviewTarget();
  };
  const committedEarly=!preserve&&!holdOverviewCommit(context);
  if(committedEarly){commitOverview();freshness.replaceChildren(el('span','sync-dot'),'节点摘要已显示 · 正在读取曲线和告警');}
  const nodeColors=new Map(summary.nodes.map((node,index)=>[node.node_id,colors[index%colors.length]]));
  let mountComparison;
  const sectionFailed=result=>{if(result.error&&(preserve||result.error.status===401||result.error.status===403))throw result.error;};
  const [comparison,alerts,trafficFailed]=await Promise.all([
    comparisonRequest.then(result=>{
      if(!context.current())return result;sectionFailed(result);
      panel.setAttribute('aria-busy','false');
      if(result.error){
        wrap.replaceChildren(el('p','compare-empty','比较曲线读取失败，将在下次更新时重试。'));
      }else{
        const series=result.data.series.filter(item=>picked.has(item.node_id)&&item.target_id===targetID).map(item=>({...item,color:nodeColors.get(item.node_id)}));
        if(series.length){
          legends.replaceChildren(el('p','compare-legend-caption','各节点在所选时段的最后采样'),legend(series,metric));
          mountComparison=renderCompareChart(wrap,{...result.data,series},metric);
          if(committedEarly)mountComparison();
        }else{
          wrap.replaceChildren(el('p','compare-empty',!picked.size?'请选择要比较的节点。':'此目标暂无比较数据。'));
        }
      }
      return result;
    }),
    alertsRequest.then(result=>{
      if(!context.current())return result;sectionFailed(result);
      recent.setAttribute('aria-busy','false');alertList.replaceChildren();
      if(result.error){alertList.append(el('div','alert-empty','最近告警读取失败，将在下次更新时重试。'));}
      else if(result.data.events.some(event=>visibleNodeIDs.has(event.node_id))){result.data.events.filter(event=>visibleNodeIDs.has(event.node_id)).slice(0,5).forEach(event=>alertList.append(renderAlertEvent(event)));}
      else{alertList.append(el('div','alert-empty','最近 24 小时没有告警事件'));}
      return result;
    }),
    trafficRequest
  ]);
  if(!context.current()||holdOverviewCommit(context))return;
  if(!committedEarly){commitOverview();mountComparison?.();}
  context.partialFailure=!!(comparison.error||alerts.error||trafficFailed);
  freshness.replaceChildren(el('span','sync-dot'+(context.partialFailure?' offline':'')),context.partialFailure?'节点摘要已显示 · 部分数据读取失败':'更新于 '+new Date(summary.generated_at).toLocaleTimeString());
}
function alertNotificationText(event){const labels={disabled:'通知已关闭',pending:'等待投递',sent:'已发送',failed:'通知失败','':'无记录'};const parts=['触发 '+(labels[event.trigger_notification_status]||event.trigger_notification_status)];if(event.recovery_notification_status)parts.push('恢复 '+(labels[event.recovery_notification_status]||event.recovery_notification_status));return parts.join(' · ');}
function alertRange(event){const age=Date.now()-new Date(event.started_at).getTime();return age<=86400000?'24h':age<=604800000?'7d':'30d';}
function renderAlertEvent(event,focused=false){const meta=alertMeta[event.rule_type]||{label:event.rule_type,unit:'',severity:'高'};const item=el('article','alert-event '+event.state+(focused?' focused':''));if(focused)item.id='alert-'+event.id;const severity=el('div','alert-severity '+(event.state==='active'?'active':'recovered'));severity.append(el('span','status-dot '+(event.state==='active'?'offline':'online')),el('strong','',event.state==='active'?meta.severity:'已恢复'));const main=el('div','alert-main');main.append(el('strong','alert-title',(event.display_name||event.node_id)+' · '+meta.label),el('span','alert-meta',[event.region_label,event.target_id].filter(Boolean).join(' · ')));const value=el('div','alert-value');value.append(el('span','metric-label','触发值 / 阈值'),el('strong','',formatMetric(event.trigger_value,meta.unit)+' / '+formatMetric(event.threshold,meta.unit)));const timing=el('div','alert-timing');timing.append(el('span','',localTime(event.started_at)+' → '+(event.recovered_at?localTime(event.recovered_at):'仍在持续')),el('small','',durationText(event.started_at,event.recovered_at)));const notify=el('div','alert-notify '+((event.trigger_notification_status==='failed'||event.recovery_notification_status==='failed')?'failed':''),alertNotificationText(event));const link=el('a','text-button','查看节点 →');link.href='#/nodes/'+encodeURIComponent(event.node_id)+'?range='+alertRange(event)+'&alert='+event.id;item.append(severity,main,value,timing,notify,link);return item;}
function filterSelect(labelText,value,options,onChange){const label=el('label','filter-field');label.append(el('span','',labelText));const select=el('select','filter-select');options.forEach(([key,text])=>{const option=el('option','',text);option.value=key;option.selected=key===value;select.append(option);});select.addEventListener('change',()=>onChange(select.value));label.append(select);return label;}
async function renderAlerts(state,rangeName,nodeID,context){const requestJSON=context.request;const query=new URLSearchParams({state,range:rangeName});if(nodeID)query.set('node',nodeID);const [summary,data]=await Promise.all([requestJSON('/api/ui/v1/summary'),requestJSON('/api/ui/v1/alerts?'+query)]);if(!context.current())return;const navigate=changes=>{const next=new URLSearchParams({state,range:rangeName});if(nodeID)next.set('node',nodeID);Object.entries(changes).forEach(([key,value])=>value?next.set(key,value):next.delete(key));location.hash='#/alerts?'+next;};const filters=el('div','alert-filters');const nodes=[['','全部节点'],...summary.nodes.map(node=>[node.node_id,node.display_name||node.node_id])];filters.append(filterSelect('节点',nodeID,nodes,value=>navigate({node:value})),filterSelect('状态',state,[['all','全部'],['active','活动'],['recovered','已恢复'],['notification_failed','通知失败']],value=>navigate({state:value})),filterSelect('时间',rangeName,[['24h','24 小时'],['7d','7 天'],['30d','30 天']],value=>navigate({range:value})));const settings=el('a','alert-settings-link','Telegram 通知设置');settings.href='#/alerts/telegram';const aside=el('div','telegram-actions');aside.append(el('span','summary-pill',data.events.length+' 条结果'),settings);const content=el('div');content.append(pageHead('ALERT HISTORY','告警记录','事件先写入本地 SQLite，再异步投递 Telegram；投递失败不会抹掉事件。',aside),filters);const list=el('section','alert-list');if(data.events.length)data.events.forEach(event=>list.append(renderAlertEvent(event)));else list.append(el('div','alert-empty',state==='active'?'当前没有活动告警':'所选范围内没有告警记录'));content.append(list);context.commit(content);freshness.replaceChildren(el('span','sync-dot'),'更新于 '+new Date(data.generated_at).toLocaleTimeString());}
function detailStat(label,value,warning){const cell=el('div','detail-stat');cell.append(el('span','metric-label',label),el('strong','detail-stat-value'+(warning?' warning':''),value));return cell;}
function historyPoints(history,key){return history.map(point=>({at:point.bucket_at,value:point[key],gap_before:point.gap_before}));}
function renderRoute(route,ipInfo={}){
  const panel=el('section','panel route-panel');panel.append(sectionHead('ASN 与逐跳详情','最近一次路径采样 · 与质量统计独立'));
  const body=el('div','route-body');panel.append(body);
  if(!route){body.append(el('p','empty','尚无路径快照'));return panel;}
  const reached=route.reached==null?'终点到达未知':route.reached?'已到达目标':'未确认到达目标';
  const method=route.method?route.method.toUpperCase():'旧记录 · 协议未知';
  body.append(el('strong','route-state',(route.visibility==='visible'?'路径部分或全部可见':'路径不可见')+' · '+reached),el('p','route-meta',method+' · '+(route.resolved_address||'旧记录未保存目标 IP')+' · 采样 '+localTime(route.observed_at)+' · 已保存快照，不随页面刷新重新探测'));
  if(route.failure_kind)body.append(el('p','route-meta','采样状态：'+route.failure_kind));
  const path=el('div','asn-path');path.setAttribute('aria-label','可见 IP 的 ASN 摘要');let previousASN=null,previousNumber=0;
  (route.hops||[]).forEach(hop=>{
    if(hop.number>previousNumber+1){path.append(el('span','asn-chip unknown','… 未记录跳'));previousASN=null;}
    const info=ipInfo[hop.address]||{},asn=info.asn||null;
    if(!asn||asn!==previousASN)path.append(el('span','asn-chip'+(!asn?' unknown':''),asn?'AS'+asn:hop.address?'归属未知':'* 未回应'));
    previousASN=asn;previousNumber=hop.number;
  });body.append(path,el('p','route-meta','仅为可见 IP 的归属摘要，不是完整 BGP AS_PATH；不保证反向路径。IP 地区不是机房位置证明。'));
  const scroll=el('div','table-scroll'),table=el('table','hop-table'),head=el('thead'),heading=el('tr');
  ['跳','IP','RTT','ASN / 网络','地区','归属来源 / 查询时间'].forEach(text=>{const th=el('th','',text);th.setAttribute('scope','col');heading.append(th);});head.append(heading);table.append(head);
  const rows=el('tbody'),statuses={disabled:'归属查询未启用',pending:'查询中',busy:'等待查询',nonpublic:'非公网 · 不查询',unavailable:'查询暂不可用',quota:'查询额度暂歇',stale:'缓存已过期'};
  (route.hops||[]).forEach(hop=>{
    const info=ipInfo[hop.address]||{},row=el('tr');
    const network=[info.asn?'AS'+info.asn:'',info.network||info.isp].filter(Boolean).join(' · ')||(!hop.address?'未回应':statuses[info.status]||'未知');
    const region=[...new Set([info.country,info.region,info.city].filter(Boolean))].join(' · ')||'—';
    const source=info.source?info.source+' · '+localTime(info.queried_at)+(info.status==='stale'?' · 已过期':''):statuses[info.status]||'—';
    [hop.number,hop.address||'*',formatMetric(hop.rtt_ms,'ms'),network,region,source].forEach(value=>row.append(el('td','',value)));rows.append(row);
  });table.append(rows);scroll.append(table);body.append(scroll,el('p','route-meta','RTT 是本次单次 UDP 逐跳测量；* 表示未回应，不等于该跳丢包或线路中断。'));
  if(route.change_confirmed)body.append(el('div','route-diff','已确认路径变化 · '+localTime(route.changed_at)+' · 上一条可见路径 '+(route.previous_hops||[]).map(h=>h.address||'*').join(' → ')));
  return panel;
}
const routeCities=[['chongqing','重庆'],['beijing','北京'],['shanghai','上海'],['guangzhou','广州']];
const routeCarriers=[['telecom','电信'],['unicom','联通'],['mobile','移动']];
function routeURL(node,target){const params=new URLSearchParams();if(node)params.set('node',node);if(target)params.set('target',target);return '#/routes?'+params;}
function rememberReference(node,target){document.querySelector('#routes-link').href=routeURL(node,target);}
const chongqingReferences=[['chongqing-unicom','221.5.203.98','原参考目标'],['chongqing-unicom-alt','221.7.92.98','另一地址组'],['chongqing-unicom-v5','113.207.71.132','V5 公开机房测试点']];
function routeTargetLabel(id){const reference=chongqingReferences.find(item=>item[0]===id);if(reference)return '重庆联通 · '+reference[1]+' · '+reference[2];const [city,carrier]=id.split('-');const cityName=routeCities.find(item=>item[0]===city)?.[1],carrierName=routeCarriers.find(item=>item[0]===carrier)?.[1];return cityName&&carrierName?cityName+carrierName+' · '+id:id;}
function renderReferenceComparison(node,known,targetID){
  const panel=el('section','panel reference-comparison');
  panel.append(sectionHead('重庆联通 · 三点对照','分别观测，不合成一个地区延迟'));
  const scroll=el('div','table-scroll'),table=el('table','hop-table'),head=el('tr');
  // 窄屏下重排行内单元格，保留表头与单元格的关联。
  table.setAttribute('role','table');
  table.setAttribute('aria-label','重庆联通三点对照');
  const thead=el('thead'),body=el('tbody');
  thead.setAttribute('role','rowgroup');
  body.setAttribute('role','rowgroup');
  head.setAttribute('role','row');
  for (const label of ['公共目标','当前 RTT','P95 · 5 分钟','ICMP 未响应 · 5 分钟','采样时间']) {
    const th=el('th','',label);
    th.setAttribute('role','columnheader');
    th.setAttribute('scope','col');
    head.append(th);
  }
  thead.append(head);
  table.append(el('caption','reference-window','P95、ICMP 未响应率取近 5 分钟'),thead,body);
  const reading=(className,label,value)=>{
    const cell=el('td',className);
    cell.setAttribute('role','cell');
    if(label) {
      const hint=el('span','reference-mobile-label',label);
      hint.setAttribute('aria-hidden','true');
      cell.append(hint);
    }
    cell.append(el('span','reference-reading',value));
    return cell;
  };
  for (const [id,address,label] of chongqingReferences) {
    const row=el('tr'),sample=node.targets?.find(t=>t.target_id===id);
    row.setAttribute('role','row');
    const target=el('td','reference-target'),link=el('a','text-button',address+' · '+label);
    target.setAttribute('role','cell');
    link.href=routeURL(node.node_id,id);
    if(id===targetID)link.setAttribute('aria-current','true');
    target.append(link);
    row.append(target,
      reading('reference-metric','当前 RTT',formatMetric(sample?.current_rtt_ms,'ms')),
      reading('reference-metric','P95',formatMetric(sample?.p95_ms,'ms')),
      reading('reference-metric','未响应',formatMetric(sample?.loss_percent,'%')),
      reading('reference-time',sample?'采样':'',sample?localTime(sample.observed_at):known.includes(id)?'暂无近期采样':'未接入'));
    body.append(row);
  }
  scroll.append(table);
  panel.append(scroll,el('p','route-meta',node.online?'注册归属与公开测试点仅作参考；不保证独立路径，不代表家庭宽带。点击目标查看各自历史。':'节点离线，近期采样可能已过期；点击目标查看各自历史。'));
  return panel;
}
function regionCharts(node,known,targetID,summaryCard){
  const grid=el('div','region-charts'), bars=el('section','panel region-chart'), heat=el('section','panel region-chart');
  bars.append(sectionHead('各地延迟','当前 ICMP RTT · 毫秒'));
  heat.append(sectionHead('未响应分布','近 5 分钟 · ICMP 未响应占比'));
  const samples=new Map((node.targets||[]).map(t=>[t.target_id,t]));
  const scale=Math.max(400,...[...samples.values()].map(t=>Math.ceil((t.current_rtt_ms||0)/400)*400));
  const axis=el('div','region-axis');
  for(let tick=0;tick<=4;tick++)axis.append(el('span','',String(scale*tick/4)));
  bars.append(axis);
  const table=el('table','region-heat'),head=el('tr');
  for(const label of ['地区',...routeCarriers.map(c=>c[1])])head.append(el('th','',label));
  const thead=el('thead');thead.append(head);table.append(thead);
  const body=el('tbody');
  for(const [city,cityName] of routeCities){
    const group=el('div','region-group'), row=el('tr');
    group.append(el('strong','',cityName));row.append(el('th','',cityName));
    for(const [carrier,label] of routeCarriers){
      let id=city+'-'+carrier;
      if(id==='chongqing-unicom'&&known.includes('chongqing-unicom-v5'))id='chongqing-unicom-v5';
      const sample=samples.get(id), available=known.includes(id);
      const fallback=available?'暂无数据':'未接入';
      const link=(className,description)=>{
        const item=el(available?'a':'span',className);
        if(available)item.href=routeURL(node.node_id,id);
        item.setAttribute('aria-label',cityName+label+' · '+description);
        if(id===targetID)item.setAttribute('aria-current','true');
        return item;
      };
      const rtt=sample?.current_rtt_ms,loss=sample?.loss_percent;
      const rttText=Number.isFinite(rtt)?formatMetric(rtt,'ms'):fallback;
      const lane=link('region-lane '+carrier,rttText),track=el('span','region-track');
      if(Number.isFinite(rtt)){
        const fill=el('span','region-fill');fill.style.width=(100*rtt/scale)+'%';track.append(fill);
      }
      lane.append(el('span','',label),track,el('span','region-value',rttText));group.append(lane);
      const value=Number.isFinite(loss)?formatMetric(loss,'%'):fallback;
      const tile=link('region-tile',value),cell=el('td');
      tile.textContent=value;
      if(Number.isFinite(loss))tile.style.backgroundColor='color-mix(in srgb, var(--heat) '+Math.min(100,Math.max(0,loss))+'%, var(--surface))';
      tile.classList.toggle('no-sample',!Number.isFinite(loss));
      cell.append(tile);row.append(cell);
    }
    bars.append(group);body.append(row);
  }
  table.append(body);const key=el('p','region-key');key.append('0%',el('i'),'100%');heat.append(table,key);
  const side=el('div','region-side');side.append(heat,summaryCard);
  grid.append(bars,side);return grid;
}
async function renderObservatory(params,context){
  const allSummary=await context.request('/api/ui/v1/summary');if(!context.current())return;
  if(allSummary.nodes.some(node=>node.node_id===params.get('node')&&node.revoked)){const message=el('section','page-state');const back=el('a','text-button','选择其他节点 →');back.href='#/routes';message.append(el('strong','','节点已撤销'),el('p','','该节点已退出日常观测，请选择其他节点。'),back);context.commit(message);return;}
  const summary={...allSummary,nodes:allSummary.nodes.filter(node=>!node.revoked)};
  const selectedNode=params.get('node');const node=selectedNode?summary.nodes.find(n=>n.node_id===selectedNode):summary.nodes.find(n=>n.node_id.startsWith('hub-'))||summary.nodes[0];
  if(selectedNode&&!node)throw new Error('所选节点不存在');
  const known=node?(node.known_targets||node.targets?.map(t=>t.target_id)||[]):[];const targetID=params.get('target')||(known.includes('chongqing-unicom-v5')?'chongqing-unicom-v5':known.includes('chongqing-unicom')?'chongqing-unicom':known[0])||'';
  const target=known.includes(targetID);
  if(node)rememberReference(node.node_id,targetID);
  const content=el('div','route-page');const localTest=el('a','text-button route-local-test','测到我的电脑 ↗');if(node)localTest.href='#/local-test?node='+encodeURIComponent(node.node_id);
  content.append(pageHead('REGIONAL REFERENCE','地区线路参考','VPS → 运营商公共目标。先看质量，再看路径；不代表你家网络，也不测公共目标带宽。',node?localTest:null));
  if(!node){content.append(el('p','empty',allSummary.nodes.length?'暂无在用节点，请到节点接入添加新节点。':'尚无 Agent 上报'));context.commit(content);return;}
  const options=[...new Set([...known,...(targetID?[targetID]:[])])].map(id=>[id,routeTargetLabel(id)]);
  const selection=el('section','route-selection');selection.append(filterSelect('观测源',node.node_id,summary.nodes.map(n=>[n.node_id,(n.display_name||n.node_id)+(n.online?'':' · 离线')]),value=>{location.hash=routeURL(value,targetID);}),filterSelect('公共目标',targetID,options,value=>{location.hash=routeURL(node.node_id,value);}),el('span','route-data-state'+(node.online?'':' offline'),node.online?'节点在线 · 质量持续采样':'节点离线 · 历史数据已过期'));content.append(selection);
  const summaryCard=el('section','panel region-summary');
  if(target){
    const selected=node.targets?.find(t=>t.target_id===targetID),stats=el('section','route-stats');
    stats.append(metricCell('ICMP 当前 RTT',formatMetric(selected?.current_rtt_ms,'ms')),metricCell('P95 · 5 分钟',formatMetric(selected?.p95_ms,'ms')),metricCell('ICMP 未响应 · 5 分钟',formatMetric(selected?.loss_percent,'%')),metricCell('质量采样时间',localTime(selected?.observed_at)));if(!node.online)stats.classList.toggle('stale',true);summaryCard.append(sectionHead(routeTargetLabel(targetID),'选中目标'),stats);
    const detail=el('a','text-button','查看该目标历史趋势 →');detail.href='#/nodes/'+encodeURIComponent(node.node_id)+'?range=24h&target='+encodeURIComponent(targetID);summaryCard.append(detail);
  }else{
    summaryCard.append(sectionHead('选中目标',targetID||'—'),el('p','route-meta','该目标尚未接入'));
  }
  content.append(regionCharts(node,known,targetID,summaryCard));
  const detailHost=el('section','route-detail');content.append(detailHost);
  detailHost.append(el('p','route-meta','正在读取该目标的线路详情…'));
  if(!context.preserve)context.commit(content);
  let data=null;
  try{if(target)data=await context.request('/api/ui/v1/nodes/'+encodeURIComponent(node.node_id)+'?range=1h&target='+encodeURIComponent(targetID));}
  catch(error){
    if(!context.current())return;
    if(context.preserve)throw error;
    detailHost.replaceChildren(el('p','route-meta','线路详情读取失败，请重新选择目标重试。'));
    freshness.replaceChildren(el('span','sync-dot offline'),'摘要已显示 · 线路详情读取失败');return;
  }
  if(!context.current())return;
  detailHost.replaceChildren();
  if(!data){detailHost.append(el('div','alert-empty','该节点尚未接入 '+(targetID||'任何目标')+'，没有真实线路数据。不会沿用其他目标的数值。'));}
  else{
    if(chongqingReferences.some(([id])=>id===targetID))detailHost.append(renderReferenceComparison(node,known,targetID));
    const hops=el('details','region-hops');hops.open=context.preserve&&!!app.querySelector('.region-hops')?.open;
    hops.append(el('summary','','ASN 与逐跳快照'),el('p','route-meta','UDP 逐跳快照与 ICMP 质量采样独立；打开页面不会重测。'),renderRoute(data.route,data.ip_info));detailHost.append(hops);
  }
  if(context.preserve)context.commit(content);freshness.replaceChildren(el('span','sync-dot '+(node.online?'':'offline')),(node.online?'更新于 ':'节点离线 · ')+new Date(summary.generated_at).toLocaleTimeString());
}
const targetIDPattern=/^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$/;
function validTargetAddress(address){
  if(address.includes(':')){
    if(!/^[0-9a-fA-F:.]+$/.test(address))return false;
    try{new URL('http://['+address+']/');return true;}catch{return false;}
  }
  return address.length<=253&&address.split('.').every(label=>/^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$/.test(label));
}
function renderTargetForm(nodeID){
  const panel=el('details','target-add');
  const hint=el('p','target-add-hint','在这台 VPS 的 root 终端执行。命令需要带有 targets add 的新版 Agent，已发布的 v0.1.0 可继续手动编辑配置。');
  const form=el('form');form.noValidate=true;
  const idLabel=el('label','filter-field','目标 ID'),id=el('input','filter-select');
  const addressLabel=el('label','filter-field','IP 或域名'),address=el('input','filter-select');
  id.maxLength=64;address.maxLength=253;
  for(const input of [id,address]){input.required=true;input.autocomplete='off';input.spellcheck=false;}
  idLabel.append(id);addressLabel.append(address);
  const generate=el('button','button','生成命令');generate.type='submit';
  const notice=el('p','target-add-error');notice.setAttribute('role','status');
  const preview=el('div','target-add-preview');preview.hidden=true;
  form.append(idLabel,addressLabel,generate);
  panel.append(el('summary','','添加探测目标'),hint,form,notice,preview);

  function clear(){
    preview.hidden=true;preview.replaceChildren();notice.textContent='';
    id.removeAttribute('aria-invalid');address.removeAttribute('aria-invalid');
  }
  form.addEventListener('input',clear);
  form.addEventListener('submit',event=>{
    event.preventDefault();clear();
    const target=id.value.trim(),endpoint=address.value.trim();
    if(!targetIDPattern.test(nodeID)){notice.textContent='此节点 ID 无法生成命令。';return;}
    if(!targetIDPattern.test(target)){
      id.setAttribute('aria-invalid','true');id.focus();
      notice.textContent='目标 ID 须以字母或数字开头，最多 64 个字符，可用字母、数字、下划线和连字符。';return;
    }
    if(!validTargetAddress(endpoint)){
      address.setAttribute('aria-invalid','true');address.focus();
      notice.textContent='请输入有效的 IP 地址或域名。';return;
    }
    const command="/usr/local/bin/tinyprobe-agent targets add --agent-id '"+nodeID+"' --id '"+target+"' --address '"+endpoint+"'";
    const copy=copyEnrollment(command);copy.textContent='复制命令';
    const code=el('pre','install-command',command);code.tabIndex=0;
    preview.append(code,copy);preview.hidden=false;
  });
  return panel;
}
async function renderDetail(nodeID,rangeName,alertID,context,targetID=''){
  const requestJSON=context.request;const focusedAlert=alertID?await requestJSON('/api/ui/v1/alerts/'+alertID):null;if(focusedAlert?.target_id)targetID=focusedAlert.target_id;const data=await requestJSON('/api/ui/v1/nodes/'+encodeURIComponent(nodeID)+'?range='+rangeName+(targetID?'&target='+encodeURIComponent(targetID):''));if(!context.current())return;if(focusedAlert&&focusedAlert.node_id!==nodeID)throw new Error('告警事件与节点不匹配');targetID=data.primary_target_id||'';rememberReference(nodeID,targetID);const node=data.node,target=node.targets?.find(t=>t.target_id===targetID),state=statusInfo(node);const ranges=el('div','range-tabs');['1h','6h','24h','7d','30d'].forEach(value=>{const link=el('a','range-button'+(value===rangeName?' active':''),value);link.href='#/nodes/'+encodeURIComponent(nodeID)+'?range='+value+(alertID?'&alert='+alertID:'')+(targetID?'&target='+encodeURIComponent(targetID):'');ranges.append(link);});const content=el('div');const back=el('a','back-button','← 返回总览');back.href='#/';content.append(back,pageHead('NODE DETAIL',node.display_name||node.node_id,[node.region_label,node.node_id,'观测目标 '+(targetID||'—')].filter(Boolean).join(' · '),ranges));if(focusedAlert){const focus=el('section','focused-alert');focus.append(el('span','eyebrow','TELEGRAM DEEP LINK'),renderAlertEvent(focusedAlert,true));content.append(focus);}
  const reference=el('section','panel');reference.append(sectionHead('当前观测目标',targetID?routeTargetLabel(targetID):'尚无目标'),el('p','route-meta','本页查看这台 VPS 的状态与所选公共目标的历史趋势；不代表你家网络，也不表示带宽上限。'));const routeLink=el('a','text-button','查看该目标线路 →');routeLink.href=routeURL(nodeID,targetID);const localTest=el('a','text-button','测到我的电脑 →');localTest.href='#/local-test?node='+encodeURIComponent(nodeID);reference.append(routeLink,localTest);content.append(reference);
  // Keep the native time and select controls mounted while a plan is being edited.
  if(context.preserve&&!node.revoked&&app.querySelector('.traffic-cycle-form')?.hidden===false)return;
  const previousForm=context.preserve?app.querySelector('.target-add'):null;
  const focusedControl=previousForm?.contains(document.activeElement)?document.activeElement:null;
  if(!node.revoked)reference.append(previousForm||renderTargetForm(node.node_id));
  const stats=el('section','detail-stat-grid');stats.append(detailStat('状态',state.label,!node.online),detailStat('ICMP 当前 RTT',formatMetric(target?.current_rtt_ms,'ms')),detailStat('P95 · 5 分钟',formatMetric(target?.p95_ms,'ms'),target?.p95_ms>=250),detailStat('ICMP 延迟波动',formatMetric(target?.jitter_ms,'ms')),detailStat('ICMP 未响应 · 5 分钟',formatMetric(target?.loss_percent,'%'),target?.loss_percent>=5),detailStat('CPU',formatMetric(node.system?.cpu_percent,'%'),node.system?.cpu_percent>=85));content.append(stats);
  const chartGrid=el('section','detail-chart-grid'),mountCharts=[];const highlight=focusedAlert?{start:focusedAlert.started_at,end:focusedAlert.recovered_at}:null;Object.entries(metricMeta).forEach(([name,meta])=>{const chart=chartPanel(meta.label+'趋势',rangeName+' · '+data.resolution_seconds/60+' 分钟粒度');chartGrid.append(chart.panel);mountCharts.push(()=>mountChart(chart.canvas,[{color:name==='loss'?'--series-3':'--series-1',points:historyPoints(data.history,meta.key)}],meta.unit,null,highlight));});content.append(chartGrid);
  if(context.trafficDays===30)ranges.querySelectorAll('a').forEach(link=>{link.href+='&traffic=30';});
  const traffic=window.TinyProbeTraffic?.detail(nodeID,context.trafficDays||7,context,{focus:context.focusTraffic,cycle:!node.revoked&&!!document.querySelector('#appearance-link'),editPlan:context.editTrafficPlan});if(traffic)content.append(traffic.host);
  const lower=el('section','detail-lower node-config');const config=el('section','panel');config.append(sectionHead('资源与运行信息','只读摘要'));const rows=el('div','config-list');[['Agent version',node.agent_version],['Config digest',node.config_digest],['最后上报',localTime(node.last_seen_at)],['内存',node.system?formatBytes(node.system.memory_used_bytes)+' / '+formatBytes(node.system.memory_total_bytes):'—'],['Swap',node.system?formatBytes(node.system.swap_used_bytes)+' / '+formatBytes(node.system.swap_total_bytes):'—'],['磁盘',node.system?formatBytes(node.system.disk_used_bytes)+' / '+formatBytes(node.system.disk_total_bytes):'—'],['RX 累计',formatBytes(node.system?.rx_bytes)],['TX 累计',formatBytes(node.system?.tx_bytes)]].forEach(([label,value])=>{const row=el('div','config-row');row.append(el('span','',label),el('code','',value||'—'));rows.append(row);});config.append(rows);lower.append(config);content.append(lower);context.commit(content);mountCharts.forEach(mount=>mount());freshness.replaceChildren(el('span','sync-dot '+(node.online?'':'offline')),(node.online?'更新于 ':'数据已过期 · ')+new Date(data.generated_at).toLocaleTimeString());
  focusedControl?.focus({preventScroll:true});
  if(traffic)await traffic.load();
}
async function renderTelegramSettings(context,signal){
  const endpoint='/api/admin/v1/telegram';
  const back=el('a','text-button','← 告警记录');back.href='#/alerts';
  const page=el('div','telegram-settings');
  page.append(pageHead('ALERT NOTIFICATIONS','Telegram 通知设置','管理已有 Telegram 配置。页面不读取或保存 Bot Token 和 Chat ID。',back));
  const panel=el('section','panel telegram-panel'),notice=el('p','telegram-notice');notice.setAttribute('role','status');
  let busy=false,tested=false,resumeButton=null;
  async function request(action){
    const options={cache:'no-store',signal};
    if(action)Object.assign(options,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({action})});
    const response=await fetch(endpoint,options),data=await response.json().catch(()=>null);
    if(response.status===404)throw new Error('当前 Hub 需启用网页登录和告警规则，才能管理 Telegram 通知。');
    if(!response.ok||!data)throw new Error(data?.error||'无法读取 Telegram 设置，请稍后重试。');
    return data;
  }
  function button(label,run){
    const control=el('button','button',label);control.type='button';
    control.addEventListener('click',async()=>{
      if(busy||!context.current())return;
      busy=true;control.disabled=true;panel.setAttribute('aria-busy','true');notice.textContent='正在处理…';
      try{await run();}catch(error){if(context.current())notice.textContent=error.message||'操作失败，请重试。';}
      finally{busy=false;panel.removeAttribute('aria-busy');if(context.current()&&control.isConnected)control.disabled=false;}
    });
    return control;
  }
  async function load(){
    const data=await request();
    if(!context.current())return;
    tested=false;resumeButton=null;panel.replaceChildren();
    const state=data.enabled?'已启用':data.configured?'已暂停':'未配置';
    panel.append(sectionHead('通知状态',state));
    if(!data.configured){
      panel.append(el('p','route-meta','当前 Hub 没有可识别的 Telegram Bot Token 和 Chat ID。请由管理员在服务器私有配置文件中设置，本页面不接收凭据。'));
    }else{
      const source=data.source==='server'?'服务器私有配置':'本地设置文件';
      panel.append(el('p','telegram-current',[data.bot||'已配置 Bot',data.chat_id,'来源 '+source].join(' · ')));
      panel.append(el('p','route-meta',data.offline_only?'当前只推送节点离线和恢复。':'当前配置还包含其他告警规则；如需只推送离线和恢复，请在服务器配置中设置 offline_only: true。'));
      const actions=el('div','telegram-actions');
      const test=button('发送测试消息',async()=>{await request('test_current');tested=true;if(resumeButton)resumeButton.disabled=false;notice.textContent='测试消息已发送，请确认 Telegram 收到后再恢复通知。';});
      actions.append(test);
      if(data.enabled){
        actions.append(button('暂停通知',async()=>{await request('pause');await load();notice.textContent='已暂停 Telegram 推送。';}));
      }else{
        resumeButton=button('测试成功后恢复',async()=>{if(!tested){notice.textContent='请先发送测试消息。';return;}await request('resume');tested=false;await load();notice.textContent='已恢复节点离线和恢复通知。';});
        resumeButton.disabled=true;actions.append(resumeButton);
      }
      panel.append(actions);
    }
    panel.append(el('p','route-meta','通知事件仍先写入 Hub 的 SQLite，再由后台异步投递；失败会显示在告警记录。'));
    notice.textContent='';
  }
  page.append(panel,notice);context.commit(page);freshness.replaceChildren(el('span','sync-dot'),'通知设置');
  try{await load();}catch(error){if(context.current())notice.textContent=error.message||'无法读取 Telegram 设置。';}
}
const enrollmentState={name:'',invite:null,busy:false,error:'',confirmID:null};
async function enrollmentAction(path,body){
  if(enrollmentState.busy)return;
  invalidateNavigation();enrollmentState.busy=true;enrollmentState.error='';route(true);
  try{
    const response=await fetch('/api/admin/v1/'+path,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(body),cache:'no-store',signal:AbortSignal.timeout(15000)});
    const data=await response.json();if(!response.ok)throw new Error(data.error||'操作失败');
    if(path==='invites')enrollmentState.invite=data;
    if(path==='revoke')enrollmentState.confirmID=null;
  }catch(error){enrollmentState.error=(error.name==='TimeoutError'?'请求结果未确认，请先查看节点状态，不要连续重复操作。':error.message)||'操作失败';}
  finally{enrollmentState.busy=false;if(location.hash==='#/enroll')route(true);}
}
function copyEnrollment(text){const button=el('button','button','复制');button.addEventListener('click',async()=>{try{await navigator.clipboard.writeText(text);button.textContent='已复制';}catch{button.textContent='请选中文本复制';}});return button;}
async function renderEnrollment(context){
  const data=await context.request('/api/admin/v1/nodes');if(!context.current())return;
  const content=el('div');content.append(pageHead('SELF-SERVICE ENROLLMENT','节点接入','在新 VPS 自己执行安装命令，不需要提供 root 密码。现有本地配置节点保持不变。'));
  const active=data.nodes.filter(n=>!n.revoked).length+data.static_count;
  const panel=el('section','panel enrollment-panel');panel.append(sectionHead('新增节点',active+' / '+data.max_active+' 个有效节点'));
  const body=el('div','route-body'),label=el('label','filter-field','节点名称'),input=el('input','filter-select');input.value=enrollmentState.name;input.maxLength=64;input.placeholder='例如：东京备用 VPS';input.setAttribute('aria-label','节点名称');input.addEventListener('input',()=>{enrollmentState.name=input.value;});label.append(input);
  const create=el('button','button',enrollmentState.busy?'正在处理…':'生成安装命令与接入码');create.disabled=enrollmentState.busy||active>=data.max_active;create.addEventListener('click',()=>{if(!enrollmentState.name.trim()){enrollmentState.error='请填写节点名称';route(true);return;}enrollmentAction('invites',{name:enrollmentState.name.trim()});});body.append(label,create);
  if(enrollmentState.error){const error=el('p','warning',enrollmentState.error);error.setAttribute('role','alert');body.append(error);}panel.append(body);content.append(panel);
  const invite=enrollmentState.invite;
  if(invite){
    const registered=data.nodes.find(n=>n.agent_id===invite.agent_id),expired=new Date(invite.expires_at).getTime()<=Date.now();
    const status=registered?.revoked?'已撤销':registered?.last_seen_at?'已收到上报':registered?'已领取 · 等待首次上报':expired?'接入码已过期':'等待你在新 VPS 执行';
    const instructions=el('section','panel enrollment-panel');instructions.append(sectionHead('安装步骤',status));const steps=el('div','route-body');
    steps.append(el('p','','1. 新 VPS 首次安装：'),el('pre','install-command',data.install_command),copyEnrollment(data.install_command),el('p','','2. 已有 Agent 换到当前 Hub（在原 Agent 上执行）：'),el('pre','install-command',data.rejoin_command),copyEnrollment(data.rejoin_command),el('p','route-meta','两种命令使用同一个一次性接入码。重新接入命令已包含当前 Hub 地址和 --new，不再手动输入 IP、域名或端口。'),el('p','','3. 在终端提示时粘贴接入码（不要把接入码拼进命令）：'),el('pre','enrollment-code',invite.code),copyEnrollment(invite.code),el('p','route-meta','有效至 '+localTime(invite.expires_at)+'。完整码仅在本次页面会话显示；关闭页面后不再找回。已领取的同一安装有 24 小时重试窗口。'),el('p','route-meta','安装器会说明依赖、服务与 ICMP 权限改动；不修改代理、防火墙或 SSH。仅支持 Debian/Ubuntu + systemd。'));
    instructions.append(steps);content.append(instructions);
  }
  const list=el('section','panel enrollment-panel');list.append(sectionHead('自助注册节点','撤销保留历史，不会远程卸载'));const rows=el('div','route-body');
  if(!data.nodes.length)rows.append(el('p','empty','尚无自助注册节点；原有 '+data.static_count+' 台节点由本地配置管理。'));
  data.nodes.forEach(node=>{const row=el('article','enrollment-node');const status=node.revoked?'已撤销':!node.last_seen_at?'等待上报':Date.now()-new Date(node.last_seen_at).getTime()<180000?'在线':'离线';row.append(el('strong','',node.display_name),el('small','',node.agent_id),el('span','',status));if(!node.revoked){const revoke=el('button','button','撤销接入');revoke.disabled=enrollmentState.busy;revoke.addEventListener('click',()=>{enrollmentState.confirmID=node.agent_id;route(true);});row.append(revoke);if(enrollmentState.confirmID===node.agent_id){const confirmation=el('div','route-diff');confirmation.append(el('p','','确认撤销 '+node.display_name+'？后续上报将被拒绝，历史保留。远端 Agent 不会被卸载。'));const confirm=el('button','button','确认撤销'),cancel=el('button','button','取消');confirm.disabled=enrollmentState.busy;confirm.addEventListener('click',()=>enrollmentAction('revoke',{agent_id:node.agent_id}));cancel.addEventListener('click',()=>{enrollmentState.confirmID=null;route(true);});confirmation.append(confirm,cancel);row.append(confirmation);}}rows.append(row);});list.append(rows);content.append(list);context.commit(content);freshness.replaceChildren(el('span','sync-dot'),'接入状态已更新');
}
function showError(error){stateView('无法读取 Dashboard',error.message||'Hub 暂时不可用；不会用旧数据冒充实时状态。',true);freshness.replaceChildren(el('span','sync-dot offline'),'读取失败');}

const appearanceURL='/api/admin/v1/appearance';
const themeLabels={warm:'暖白',sea:'海盐青',berry:'莓果紫',night:'深海夜色'};
const readerTheme=window.TinyMonitorTheme;
const themeToggle=document.querySelector('#theme-toggle');
let endAppearancePreview=null;
let pauseAppearanceColorPreview=null;
readerTheme.attach(themeToggle);
themeToggle.addEventListener('click',()=>{
  if(readerTheme.toggle())pauseAppearanceColorPreview?.();
});
function applySiteName(siteName){
  const name=siteName||'tinymonitor';
  document.querySelector('.brand strong').textContent=name;
  document.title=name;
}
function applyAppearance(preference){
  readerTheme.setSiteTheme(preference.theme);
  applySiteName(preference.site_name);
}
async function appearanceRequest(options){
  const response=await fetch(appearanceURL,{cache:'no-store',credentials:'same-origin',...options});
  const data=await response.json();
  if(!response.ok)throw new Error(data.error||'无法读取外观设置。');
  return data;
}
async function renderAppearance(context,signal){
  let saved=await appearanceRequest({signal});
  if(!context.current())return;
  applyAppearance(saved);
  endAppearancePreview=()=>{
    readerTheme.setPreview(null);
    applySiteName(saved.site_name);
    pauseAppearanceColorPreview=null;
  };
  const content=el('div','appearance-page'),head=el('header','page-head');
  head.append(el('h1','','外观'));
  const form=el('form','panel appearance-form');
  form.noValidate=true;
  const nameLabel=el('label','appearance-field','网页站名');
  const input=el('input','filter-select');
  input.id='appearance-name';input.type='text';input.maxLength=80;input.placeholder='tinymonitor';
  input.setAttribute('aria-describedby','appearance-name-note');
  const hint=el('small','','登录前也会显示。留空使用 tinymonitor，最多 40 个字符。');
  hint.id='appearance-name-note';nameLabel.append(input,hint);
  const themeLabel=el('label','appearance-field','站点配色');
  const theme=el('select','filter-select');theme.id='appearance-theme';
  for(const [value,label] of Object.entries(themeLabels)){
    const option=el('option','',label);option.value=value;theme.append(option);
  }
  const themeHint=el('small','','页头的深色模式只影响当前浏览器。');
  themeHint.id='appearance-theme-note';theme.setAttribute('aria-describedby',themeHint.id);
  themeLabel.append(theme,themeHint);
  const preview=el('div','appearance-demo');
  preview.setAttribute('aria-hidden','true');
  preview.append(el('span','appearance-demo-blue'),el('span','appearance-demo-purple'),el('span','appearance-demo-warm'));
  const actions=el('div','appearance-actions'),save=el('button','button appearance-save','保存'),reset=el('button','button','恢复默认');
  save.type='submit';reset.type='button';actions.append(save,reset);
  const status=el('p','appearance-status');status.setAttribute('role','status');
  const read=()=>({site_name:input.value.trim(),theme:theme.value});
  const fill=p=>{input.value=p.site_name;theme.value=p.theme;};
  pauseAppearanceColorPreview=()=>{
    if(!input.disabled&&input.getAttribute('aria-invalid')!=='true'){
      status.textContent='已暂停配色预览，仍可保存站点设置。';
    }
  };
  const checkPreview=()=>{
    const draft=read(),valid=[...draft.site_name].length<=40&&!/[\u0000-\u001f\u007f-\u009f]/u.test(draft.site_name);
    const changed=draft.site_name!==saved.site_name||draft.theme!==saved.theme;
    input.setAttribute('aria-invalid',String(!valid));
    applySiteName(valid?draft.site_name:saved.site_name);
    readerTheme.setPreview(draft.theme!==saved.theme?draft.theme:null);
    save.disabled=!valid||!changed;
    status.textContent=!valid?'站名最多 40 个字符，不能包含控制字符。':changed?'正在预览，保存后对所有设备生效。':'当前已保存。';
  };
  form.addEventListener('input',checkPreview);
  reset.addEventListener('click',()=>{fill({site_name:'',theme:'warm'});checkPreview();});
  form.addEventListener('submit',async event=>{
    event.preventDefault();
    if(save.disabled)return;
    const draft=read();save.disabled=reset.disabled=input.disabled=theme.disabled=true;
    status.textContent='正在保存…';
    let failure;
    try{
      saved=await appearanceRequest({method:'PUT',headers:{'Content-Type':'application/json'},body:JSON.stringify(draft),signal:AbortSignal.timeout(10000)});
      if(context.current()||location.hash!=='#/appearance')applyAppearance(saved);
    }catch(error){failure=error;}
    if(!context.current())return;
    reset.disabled=input.disabled=theme.disabled=false;
    if(!failure)fill(saved);
    checkPreview();
    status.textContent=failure?(failure.message||'保存失败，请重试。'):'已保存，所有设备刷新后可见。';
  });
  form.append(nameLabel,themeLabel,preview,actions,status);content.append(head,form);
  fill(saved);checkPreview();
  context.commit(content);
  freshness.replaceChildren(el('span','sync-dot'),'外观设置');
}

// Initial navigation may replace the page; polling only commits a complete snapshot.
async function route(background=false,polling=false){
  localTestCleanup?.();localTestCleanup=null;
  endAppearancePreview?.();endAppearancePreview=null;
  clearTimeout(refreshTimer);
  refreshController?.abort();
  const controller=new AbortController();refreshController=controller;
  const generation=++routeGeneration,hash=location.hash||'#/';
  const preserve=background===true&&renderedHash===hash;
  const current=()=>generation===routeGeneration&&(location.hash||'#/')===hash;
  const deadline=setTimeout(()=>controller.abort(),15000);
  const context={
    current,
    preserve,
    polling,
    cached:false,
    forget:url=>navigationData.delete(url),
    request:url=>{
      const cached=navigationData.get(url);
      if(!background&&cached&&Date.now()-cached.at<15000)context.cached=true;
      return requestJSON(url,controller.signal,!background);
    },
    commit:content=>{
      if(!current())return;
      const active=document.activeElement;
      const buttons=[...app.querySelectorAll('button,a,select,input,summary')];
      const focusedIndex=preserve?buttons.indexOf(active):-1;
      const targetTop=focusedIndex>=0&&active.dataset.overviewTargetPicker?active.getBoundingClientRect().top:null;
      clearCharts();app.replaceChildren(content);renderedHash=hash;
      if(focusedIndex>=0){
        const controls=[...app.querySelectorAll('button,a,select,input,summary')];
        const key=['overviewTargetPicker','overviewDensity','overviewDisclosure','overviewNodeLink','compareNode','compareRange','comparePicker','compareTime','metric'].find(name=>active.dataset[name]);
        const equivalent=key&&controls.find(control=>control.dataset[key]===active.dataset[key]);
        const replacement=controls[focusedIndex];
        // Restore only the same control; never move focus to a different node/action.
        if(equivalent){
          equivalent.focus({preventScroll:true});
          if(targetTop!==null){
            const shift=equivalent.getBoundingClientRect().top-targetTop;
            if(Math.abs(shift)>1)window.scrollBy(0,shift);
          }
        }
        else if(!key&&replacement&&replacement.tagName===active.tagName&&replacement.textContent===active.textContent&&replacement.getAttribute('href')===active.getAttribute('href'))replacement.focus({preventScroll:true});
      }
    }
  };
  const appearanceLink=document.querySelector('#appearance-link'),onAppearance=Boolean(appearanceLink)&&hash==='#/appearance';
  const onTelegram=hash==='#/alerts/telegram',onAlerts=hash.startsWith('#/alerts'),onRoutes=hash.startsWith('#/routes'),onEnroll=hash==='#/enroll',onLocalTest=/^#\/local-test(?:\?|$)/.test(hash);
  document.querySelector('#overview-link').classList.toggle('active',!onAlerts&&!onRoutes&&!onEnroll&&!onLocalTest&&!onAppearance);
  appearanceLink?.classList.toggle('active',onAppearance);
  if(appearanceLink)appearanceLink.ariaCurrent=onAppearance?'page':null;
  document.querySelector('#local-test-link')?.classList.toggle('active',onLocalTest);
  document.querySelector('#alerts-link').classList.toggle('active',onAlerts);
  document.querySelector('#routes-link').classList.toggle('active',onRoutes);
  document.querySelector('#enroll-link').classList.toggle('active',onEnroll);
  if(!preserve){clearCharts();renderedHash=null;stateView(onAppearance?'外观':onLocalTest?'本机实测':onEnroll?'节点接入':onRoutes?'地区线路参考':onTelegram?'Telegram 通知设置':onAlerts?'告警记录':hash.startsWith('#/nodes/')?'节点详情':'节点总览','正在载入最新状态。');}
  try{
    const nodeMatch=hash.match(/^#\/nodes\/([^?]+)(?:\?(.*))?$/),alertMatch=hash.match(/^#\/alerts(?:\?(.*))?$/);
    if(onAppearance){await renderAppearance(context,controller.signal);}else if(onLocalTest){await renderLocalTest(new URLSearchParams(hash.split('?')[1]||''),context);}else if(nodeMatch){
      const params=new URLSearchParams(nodeMatch[2]||''),range=params.get('range')||'24h',alertID=params.get('alert');
      if(!['1h','6h','24h','7d','30d'].includes(range)||alertID&&!/^\d+$/.test(alertID))throw new Error('无效的节点详情链接');
      context.trafficDays=params.get('traffic')==='30'?30:7;context.focusTraffic=params.get('section')==='traffic';
      context.editTrafficPlan=context.focusTraffic&&params.get('plan')==='edit';
      await renderDetail(decodeURIComponent(nodeMatch[1]),range,alertID,context,params.get('target')||'');
    }else if(onTelegram){await renderTelegramSettings(context,controller.signal);
    }else if(alertMatch){
      const params=new URLSearchParams(alertMatch[1]||''),state=params.get('state')||'all',range=params.get('range')||'24h',node=params.get('node')||'';
      if(!['all','active','recovered','notification_failed'].includes(state)||!['24h','7d','30d'].includes(range))throw new Error('无效的告警筛选');
      await renderAlerts(state,range,node,context);
    }else if(onEnroll){await renderEnrollment(context);}else if(/^#\/routes(?:\?|$)/.test(hash)){await renderObservatory(new URLSearchParams(hash.split('?')[1]||''),context);}else{await renderOverview(context);}
  }catch(error){
    if(!current())return;
    if(preserve){freshness.replaceChildren(el('span','sync-dot offline'),'更新失败 · 显示上次数据');}
    else{showError(error);}
  }finally{
    clearTimeout(deadline);
    if(current()){
      if(context.cached&&!context.partialFailure)freshness.replaceChildren(el('span','sync-dot'),'最近读取的数据 · 正在更新');
      if(!onLocalTest&&!onTelegram&&!onAppearance)refreshTimer=setTimeout(()=>route(true,true),context.cached?1000:10000);
      if(!context.cached&&!onLocalTest&&!onTelegram&&!onAppearance)setTimeout(()=>{if(current())warmNavigation();},500);
      if(!preserve&&!app.contains(document.activeElement))app.focus({preventScroll:true});
    }
  }
}
window.addEventListener('pagehide',()=>localTestCleanup?.());
window.addEventListener('hashchange',()=>route());route();
`

const styleCSS = `
.account-area{display:flex;align-items:center;justify-self:end;gap:12px}.account-area .button{white-space:nowrap}
.enrollment-panel{margin:20px 0}.enrollment-panel .button{display:inline-block;margin:12px 8px 4px 0}.enrollment-panel .filter-field{max-width:420px}.enrollment-panel button:disabled{opacity:.5;cursor:wait}.install-command,.enrollment-code{padding:15px;border:1px solid var(--line);border-radius:9px;background:var(--bg);font:12px/1.7 var(--mono);white-space:pre-wrap;overflow-wrap:anywhere;user-select:all}.enrollment-code{color:var(--blue)}.enrollment-node{display:flex;gap:12px;align-items:center;flex-wrap:wrap;padding:15px 0;border-bottom:1px solid var(--line-soft)}.enrollment-node small{color:var(--muted);overflow-wrap:anywhere}.enrollment-node .route-diff{width:100%}@media(max-width:900px){.topbar-inner{grid-template-columns:1fr auto;height:auto;min-height:64px}.topbar nav{grid-column:1/-1;grid-row:2;justify-content:center;padding:6px 0}}
.route-nodes{display:grid;grid-template-columns:repeat(3,minmax(0,1fr));gap:12px;margin-bottom:24px}.route-node{display:grid;gap:10px;padding:20px;border:1px solid var(--line);border-radius:14px;background:var(--surface)}.route-node span,.route-node small{color:var(--muted);font-size:12px}.route-node.active,.matrix-cell.active{border-color:var(--blue);background:var(--raised)}.table-scroll{overflow-x:auto}.route-matrix{width:100%;border-spacing:10px;min-width:510px}.route-matrix th{font-size:13px;text-align:left;white-space:nowrap;color:var(--muted)}.matrix-cell{display:grid;gap:8px;padding:16px;border:1px solid var(--line-soft);border-radius:10px;min-height:110px}.matrix-cell strong{font:20px var(--mono)}.matrix-cell span,.matrix-cell small{font-size:11px;color:var(--muted)}.matrix-cell.missing strong{font:14px inherit;color:var(--subtle)}.matrix-panel{margin-bottom:18px}.route-stats{display:grid;grid-template-columns:repeat(4,1fr);margin:18px 0;border:1px solid var(--line-soft);border-radius:12px;background:var(--surface)}.route-stats .metric-cell{border:0}.route-stats .metric-value{font-size:13px}.asn-path{display:flex;align-items:center;flex-wrap:wrap;gap:8px;margin:22px 0 14px}.asn-chip{padding:8px 10px;border:1px solid var(--line);border-radius:7px;background:var(--raised);color:var(--blue);font:12px var(--mono)}.asn-chip.unknown{border-style:dashed;border-color:var(--line);background:transparent;color:var(--muted)}.hop-table{width:100%;border-collapse:collapse;font-size:12px;min-width:790px}.hop-table th,.hop-table td{text-align:left;vertical-align:top;padding:13px 10px;border-bottom:1px solid var(--line-soft)}.hop-table th{color:var(--subtle);font-size:11px;font-weight:500}.hop-table td:nth-child(-n+3){font-family:var(--mono);white-space:nowrap}.hop-table td:nth-child(4){max-width:290px;overflow-wrap:anywhere}.route-panel .route-meta{line-height:1.65}.route-panel{margin-top:18px}.detail-lower{min-width:0}.detail-lower>.panel{min-width:0}@media(max-width:760px){.route-nodes{grid-template-columns:1fr}.route-node{padding:15px}.route-stats{grid-template-columns:1fr 1fr}.route-stats .metric-cell{padding:12px}.topbar-inner{gap:8px}.freshness{max-width:150px}}
:root{font-family:-apple-system,"SF Pro Text","PingFang SC","Noto Sans SC",sans-serif;color:var(--text);background:var(--bg);font-synthesis:none;--radius:16px;--mono:"SFMono-Regular","Cascadia Code",ui-monospace,monospace}*{box-sizing:border-box}html{background:var(--bg)}body{margin:0;min-height:100vh;background:radial-gradient(circle at 18% -10%,var(--raised),transparent 34rem),linear-gradient(180deg,var(--bg),var(--bg) 36rem);color:var(--text)}a{color:inherit;text-decoration:none}button,a{font:inherit}:focus-visible{outline:2px solid var(--blue);outline-offset:3px}.topbar{position:sticky;top:0;z-index:20;border-bottom:1px solid var(--line-soft);background:var(--surface);backdrop-filter:blur(18px)}.topbar-inner{width:min(1180px,calc(100% - 36px));height:64px;margin:auto;display:grid;grid-template-columns:1fr auto 1fr;align-items:center}.brand{display:flex;align-items:center;gap:10px;width:max-content}.brand-mark{width:27px;height:27px;border:1px solid var(--blue);border-radius:8px;background:var(--raised);box-shadow:inset 0 0 0 5px var(--bg);position:relative}.brand-mark:after{content:"";position:absolute;width:5px;height:5px;right:3px;top:3px;border-radius:50%;background:var(--green);box-shadow:0 0 11px var(--green)}.brand strong{display:block;font-size:14px}.brand small{display:block;margin-top:2px;color:var(--subtle);font:9px/1 var(--mono);letter-spacing:.1em}.nav-link{display:block;padding:9px 14px;border:1px solid transparent;border-radius:9px;color:var(--muted);font-size:13px}.nav-link.active{background:var(--raised);border-color:var(--line-soft);color:var(--text)}.freshness{justify-self:end;color:var(--muted);font-size:12px}.sync-dot,.status-dot{display:inline-block;width:7px;height:7px;border-radius:50%;background:var(--green);box-shadow:0 0 10px var(--green);margin-right:8px}.sync-dot.offline,.status-dot.offline{background:var(--red);box-shadow:none}.status-dot.warning{background:var(--amber)}main{width:min(1180px,calc(100% - 36px));margin:auto;padding:50px 0 78px;outline:none}main:focus{outline:none}.page-head{display:flex;justify-content:space-between;align-items:end;gap:24px;margin:18px 0 30px}.eyebrow{margin:0 0 8px;color:var(--subtle);font:10px/1.2 var(--mono);letter-spacing:.12em}.page-head h1{margin:0;font-size:clamp(30px,5vw,48px);letter-spacing:-.045em}.page-note{margin:8px 0 0;color:var(--muted);font-size:14px;line-height:1.6}.summary-pill{padding:10px 13px;border:1px solid var(--line);border-radius:999px;color:var(--muted);font-size:12px;white-space:nowrap}.node-grid{display:grid;grid-template-columns:repeat(3,minmax(0,1fr));gap:14px}.node-card{min-width:0;border:1px solid var(--line-soft);border-radius:var(--radius);background:linear-gradient(180deg,var(--surface),var(--surface));overflow:hidden;transition:transform .18s,border-color .18s}.node-card:hover{transform:translateY(-2px);border-color:var(--line)}.node-card.warning{border-color:var(--warn-line)}.node-card.offline{border-color:var(--bad-line)}.card-head{padding:20px 20px 16px;display:flex;justify-content:space-between;gap:12px;border-bottom:1px solid var(--line-soft)}.node-title{display:flex;align-items:center}.node-title .status-dot{margin-right:10px}.node-name{margin:0;font-size:17px;letter-spacing:-.02em}.node-meta{margin:5px 0 0 25px;color:var(--subtle);font:10px/1.3 var(--mono)}.state-label{padding:5px 8px;border-radius:7px;background:var(--good-bg);color:var(--green);font:10px/1.2 var(--mono);height:max-content}.state-label.warning{background:var(--warn-bg);color:var(--amber)}.state-label.offline{background:var(--bad-bg);color:var(--red)}.hero-metric{padding:19px 20px 17px;display:flex;justify-content:space-between;align-items:end;gap:14px}.metric-label{display:block;color:var(--subtle);font-size:11px}.metric-big{margin-top:5px;font:33px/1 var(--mono);letter-spacing:-.07em}.metric-big span{margin-left:4px;color:var(--subtle);font-size:11px;letter-spacing:0}.quality-note{text-align:right;color:var(--muted);font-size:11px;line-height:1.65}.quality-note strong{color:var(--text);font-weight:500}.metric-grid{display:grid;grid-template-columns:1fr 1fr;border-top:1px solid var(--line-soft);border-bottom:1px solid var(--line-soft)}.metric-cell{padding:13px 20px}.metric-cell:nth-child(odd){border-right:1px solid var(--line-soft)}.metric-cell:nth-child(-n+2){border-bottom:1px solid var(--line-soft)}.metric-value{display:block;margin-top:5px;font:14px/1.2 var(--mono)}.warning{color:var(--amber)}.resource-list{padding:16px 20px;display:grid;gap:11px}.resource-row{display:grid;grid-template-columns:42px 1fr 34px;align-items:center;gap:9px;color:var(--muted);font-size:10px}.counter-row strong{grid-column:2/4;color:var(--text);text-align:right;font:10px/1 var(--mono)}.bar-track{height:3px;border-radius:99px;background:var(--line-soft);overflow:hidden}.bar-fill{display:block;height:100%;background:var(--blue)}.bar-fill.warning{background:var(--amber)}.resource-number{text-align:right;font:10px/1 var(--mono)}.card-foot{padding:11px 12px 11px 20px;border-top:1px solid var(--line-soft);display:flex;justify-content:space-between;align-items:center}.last-seen{color:var(--subtle);font-size:10px}.text-button{padding:8px 9px;border-radius:7px;color:var(--blue);font-size:11px}.text-button:hover{background:var(--raised)}.compare-section{margin-top:36px}.section-head{min-height:55px;padding:0 2px;display:flex;align-items:center;justify-content:space-between;gap:16px}.section-title{margin:0;font-size:16px}.section-meta{color:var(--subtle);font:10px/1.3 var(--mono)}.compare-panel,.panel{border:1px solid var(--line-soft);border-radius:var(--radius);background:var(--surface);overflow:hidden}.compare-toolbar,.panel>.section-head{min-height:65px;padding:13px 18px;border-bottom:1px solid var(--line-soft)}.compare-toolbar{display:flex;align-items:center;justify-content:space-between;gap:18px}.compare-subtitle{margin:5px 0 0;color:var(--subtle);font-size:11px}.metric-tabs,.range-tabs{display:flex;gap:4px;padding:4px;border:1px solid var(--line-soft);border-radius:10px;background:var(--bg);overflow-x:auto}.metric-tab,.range-button{min-height:34px;padding:0 12px;border:0;border-radius:7px;background:transparent;color:var(--muted);cursor:pointer;white-space:nowrap;font-size:12px;display:grid;place-items:center}.metric-tab.active,.range-button.active{color:var(--text);background:var(--raised)}.legend-host{min-height:43px;padding:12px 18px 0}.series-legend{display:flex;flex-wrap:wrap;gap:12px 22px}.series-key{display:grid;grid-template-columns:15px auto auto;align-items:center;gap:7px;color:var(--muted);font-size:10px}.series-line{height:2px}.series-value{color:var(--text);font:10px/1 var(--mono)}.compare-chart-wrap,.chart-wrap{padding:8px 16px 13px}.compare-chart-wrap{position:relative}.compare-tooltip{position:absolute;z-index:2;min-width:178px;padding:10px 11px;border:1px solid var(--line);border-radius:9px;background:var(--surface);box-shadow:0 18px 52px #0008;pointer-events:none;transform:translate(-50%,calc(-100% - 12px))}.tooltip-time{margin-bottom:6px;color:var(--subtle);font:9px/1.2 var(--mono)}.tooltip-row{display:flex;justify-content:space-between;gap:16px;min-height:21px;color:var(--muted);font-size:10px}.tooltip-row strong{color:var(--text);font:10px/1 var(--mono)}.chart{display:block;width:100%;height:255px}.compare-chart{height:285px}.chart-caption{margin:5px 0 0;color:var(--subtle);font:9px/1.3 var(--mono);text-align:right}.page-state{min-height:55vh;display:grid;place-content:center;gap:8px;text-align:center;color:var(--muted)}.page-state strong{color:var(--text);font-size:17px}.page-state p{margin:0;max-width:420px;line-height:1.6}.button,.back-button{min-height:36px;padding:0 12px;border:1px solid var(--line);border-radius:9px;background:var(--surface);color:var(--muted);cursor:pointer;display:grid;place-items:center}.button{justify-self:center;margin-top:8px}.back-button{width:max-content}.detail-stat-grid{display:grid;grid-template-columns:repeat(6,1fr);border:1px solid var(--line-soft);border-radius:var(--radius);background:var(--surface);overflow:hidden;margin-bottom:18px}.detail-stat{padding:17px;border-right:1px solid var(--line-soft)}.detail-stat:last-child{border-right:0}.detail-stat-value{display:block;margin-top:7px;font:16px/1.1 var(--mono)}.detail-chart-grid{display:grid;grid-template-columns:1fr 1fr;gap:14px}.detail-chart-grid .chart{height:220px}.detail-lower{display:grid;grid-template-columns:1.2fr .8fr;gap:14px;margin-top:14px}.route-body{padding:17px 18px}.route-summary{display:flex;align-items:center;justify-content:space-between;gap:12px}.route-state{display:flex;align-items:center;font-size:13px}.route-meta{margin:8px 0;color:var(--subtle);font-size:11px}.route-list{margin:17px 0 0;padding:0;list-style:none}.route-hop{display:grid;grid-template-columns:19px 1fr auto;gap:9px;min-height:36px;align-items:center;position:relative;color:var(--muted);font:10px/1.2 var(--mono)}.route-hop:before{content:"";position:absolute;left:3px;top:0;bottom:0;width:1px;background:var(--line)}.route-hop:first-child:before{top:50%}.route-hop:last-child:before{bottom:50%}.hop-dot{width:7px;height:7px;border-radius:50%;background:var(--blue);z-index:1}.hop-dot.changed{background:var(--amber)}.hop-rtt{color:var(--subtle)}.route-diff{margin-top:13px;padding:12px;border:1px solid var(--warn-line);background:var(--warn-bg);color:var(--muted);border-radius:9px;font-size:11px;line-height:1.65}.route-diff strong{color:var(--amber)}.config-list{padding:16px 18px;display:grid;gap:12px}.config-row{display:flex;justify-content:space-between;gap:15px;color:var(--muted);font-size:11px}.config-row code{max-width:64%;color:var(--text);font:10px/1.4 var(--mono);text-align:right;overflow-wrap:anywhere}.empty{color:var(--muted)}
.topnav{display:flex;gap:3px}.recent-alerts{margin-top:36px}.alert-filters{display:flex;gap:10px;margin:-14px 0 24px;padding:14px;border:1px solid var(--line-soft);border-radius:14px;background:var(--surface)}.filter-field{display:grid;gap:6px;min-width:160px;color:var(--subtle);font-size:10px}.filter-select{min-height:38px;padding:0 34px 0 11px;border:1px solid var(--line);border-radius:9px;background:var(--raised);color:var(--text)}.alert-list{display:grid;gap:9px}.alert-event{display:grid;grid-template-columns:92px minmax(180px,1.4fr) minmax(120px,.65fr) minmax(160px,.9fr) minmax(150px,.9fr) auto;align-items:center;gap:16px;padding:16px 17px;border:1px solid var(--line-soft);border-radius:13px;background:var(--surface)}.alert-event.active{border-color:var(--bad-line)}.alert-event.focused{border-color:var(--amber);box-shadow:0 0 0 3px var(--warn-bg)}.alert-severity{display:flex;align-items:center;font-size:11px}.alert-severity.active{color:var(--red)}.alert-severity.recovered{color:var(--green)}.alert-title{display:block;font-size:13px}.alert-meta{display:block;margin-top:6px;color:var(--subtle);font:9px/1.3 var(--mono)}.alert-value strong{display:block;margin-top:6px;font:11px/1.2 var(--mono)}.alert-timing{display:grid;gap:6px;color:var(--muted);font-size:10px}.alert-timing small{color:var(--subtle);font:9px/1 var(--mono)}.alert-notify{color:var(--muted);font-size:10px;line-height:1.5}.alert-notify.failed{color:var(--red)}.alert-empty{padding:42px 20px;border:1px dashed var(--line);border-radius:14px;text-align:center;color:var(--muted)}.focused-alert{margin-bottom:18px}.focused-alert>.eyebrow{color:var(--amber)}
@media(max-width:900px){.node-grid{grid-template-columns:1fr}.node-card{display:grid;grid-template-columns:1fr 1fr}.card-head,.resource-list,.card-foot{grid-column:1/-1}.hero-metric{border-right:1px solid var(--line-soft)}.metric-grid{border-top:0}.detail-stat-grid{grid-template-columns:repeat(3,1fr)}.detail-stat:nth-child(3){border-right:0}.detail-stat:nth-child(-n+3){border-bottom:1px solid var(--line-soft)}.detail-lower{grid-template-columns:1fr}.alert-event{grid-template-columns:90px 1fr 130px}.alert-timing,.alert-notify,.alert-event>.text-button{grid-column:2/4}.alert-filters{flex-wrap:wrap}.alert-filters>.filter-field{max-width:100%}.alert-filters .filter-select{min-width:0}}
@media(max-width:620px){.topbar-inner{width:calc(100% - 24px);grid-template-columns:1fr auto;height:58px}.topbar nav{display:none}.freshness{font-size:10px}.brand small{display:none}main{width:calc(100% - 24px);padding:24px 0 55px}.page-head{display:block;margin-bottom:20px}.page-head>*:last-child{margin-top:15px}.summary-pill{width:max-content}.node-card{display:block}.hero-metric{border-right:0}.metric-grid{border-top:1px solid var(--line-soft)}.compare-toolbar{align-items:flex-start;flex-direction:column}.metric-tabs{width:100%}.metric-tab{flex:1}.series-legend{display:grid;grid-template-columns:1fr 1fr}.chart,.compare-chart{height:225px}.detail-stat-grid{grid-template-columns:1fr 1fr}.detail-stat:nth-child(n){border-right:1px solid var(--line-soft);border-bottom:1px solid var(--line-soft)}.detail-stat:nth-child(even){border-right:0}.detail-stat:nth-last-child(-n+2){border-bottom:0}.detail-chart-grid{grid-template-columns:1fr}.range-tabs{width:100%}.range-button{flex:1}.card-foot{gap:10px}.last-seen{max-width:65%}}
@media(max-width:620px){.topbar-inner{height:auto;min-height:86px;padding-top:10px}.topbar nav{display:flex;flex-wrap:wrap;grid-column:1/-1;justify-content:center;padding:7px 0}.alert-filters{margin-top:0}.filter-field{min-width:140px}.alert-event{grid-template-columns:1fr;gap:10px}.alert-timing,.alert-notify,.alert-event>.text-button{grid-column:auto}.alert-value{display:flex;justify-content:space-between}.alert-value strong{margin:0}.alert-event>.text-button{justify-self:start}}
.topbar{background:var(--surface);backdrop-filter:none}
.brand-mark{background:var(--blue);border:0;box-shadow:6px -4px 0 var(--mark)}
.brand-mark:after{background:var(--mark);box-shadow:none}
.nav-link.active{background:var(--raised);border-color:transparent;color:var(--blue)}
.nav-link:hover,.text-button:hover{background:var(--raised);color:var(--blue)}
.sync-dot,.status-dot{box-shadow:none}
main{padding-top:30px}
.page-head h1{font-size:clamp(29px,4vw,38px);letter-spacing:-.04em}
.eyebrow{color:var(--blue)}
.node-card{background:var(--surface);border-color:var(--line);box-shadow:0 5px 0 var(--shadow)}
.node-card.warning{border-color:var(--warn-line)}.node-card.offline{border-color:var(--bad-line)}
.hero-metric{background:var(--metric-blue)}.node-card.offline .hero-metric{background:var(--bg)}
.metric-cell:nth-child(2){background:var(--metric-purple)}.metric-cell:nth-child(3){background:var(--metric-warm)}
.node-card.offline .metric-cell{background:transparent}
.state-label{background:var(--good-bg)}.state-label.warning{background:var(--warn-bg)}.state-label.offline{background:var(--bad-bg)}
.bar-track{background:var(--line-soft)}.bar-fill{background:var(--blue)}
.metric-tabs,.range-tabs{background:var(--bg)}
.metric-tab.active,.range-button.active{color:var(--blue)}
.compare-tooltip{background:var(--surface);box-shadow:0 12px 32px var(--float-shadow)}
.detail-stat:nth-child(1){background:var(--metric-blue)}.detail-stat:nth-child(2){background:var(--metric-purple)}.detail-stat:nth-child(3){background:var(--metric-warm)}
.route-diff{background:var(--warn-bg);border-color:var(--warn-line);color:var(--amber)}
.alert-event.active{border-color:var(--bad-line)}.alert-event.focused{box-shadow:0 0 0 3px var(--metric-warm)}
.button,.back-button{color:var(--text)}.button:hover,.back-button:hover{background:var(--raised);border-color:var(--blue)}
.enrollment-panel>.section-head{background:var(--raised)}
.panel>.route-meta,.panel>.text-button{margin-left:18px;margin-right:18px}
.install-command,.enrollment-code{background:var(--raised)}
a:focus-visible,button:focus-visible,input:focus-visible,select:focus-visible,summary:focus-visible{outline:2px solid var(--blue);outline-offset:3px}
.route-page .page-head{align-items:center}.route-page .page-head h1{font-size:clamp(29px,4vw,38px)}
.route-page .eyebrow{color:var(--blue)}.route-page .page-note{max-width:740px}
.route-page .route-local-test{display:inline-flex;align-items:center;justify-content:center;min-height:44px;padding:10px 17px;border-radius:10px;background:var(--blue);color:var(--accent-ink);white-space:nowrap;font-size:14px;font-weight:600}
.route-page .route-nodes{display:flex;gap:10px;flex-wrap:wrap;margin-bottom:18px}
.route-page .route-node{flex:1;min-width:200px;padding:14px 18px;gap:5px;box-shadow:0 4px 0 var(--shadow)}
.route-page .route-node.active{background:var(--raised);border-color:var(--blue)}
.route-selection{display:flex;justify-content:space-between;align-items:center;gap:16px;padding:16px 20px;border:1px solid var(--line);border-radius:16px;background:var(--surface)}
.route-selection .filter-field{font-size:13px;min-width:0;max-width:100%}.route-selection .filter-select{min-width:0;width:100%;max-width:100%;min-height:44px;background:var(--bg);font-family:inherit;font-size:14px}
.route-data-state{padding:6px 12px;border-radius:20px;background:var(--good-bg);color:var(--green);font-size:12px;white-space:nowrap}
.route-data-state.offline{background:var(--warn-bg);color:var(--amber)}
.reference-comparison{margin-top:18px;padding:18px 20px}.reference-comparison .hop-table{min-width:760px}.reference-comparison .hop-table td:first-child{font-family:inherit}.reference-comparison [aria-current=true]{font-weight:700;text-decoration:underline}
.reference-comparison .table-scroll{container:reference-points / inline-size}
.reference-comparison :is(.reference-window,.reference-mobile-label){display:none}
@container reference-points (width < 760px){
  .reference-comparison :is(.hop-table,tbody){display:block;min-width:0}
  .reference-comparison thead{position:absolute;width:1px;height:1px;overflow:hidden;clip-path:inset(50%);white-space:nowrap}
  .reference-comparison .reference-window{display:block;text-align:left;color:var(--muted);font-size:11px;padding:0 3px 6px}
  .reference-comparison tbody tr{
    display:grid;grid-template-columns:minmax(0,1.12fr) minmax(0,.88fr) minmax(0,1fr);align-items:baseline;
    gap:3px 6px;padding:0 3px 10px;border-block-start:1px solid var(--line-soft);
  }
  .reference-comparison .hop-table tbody td{min-width:0;padding:0;border:0;overflow-wrap:anywhere}
  .reference-comparison .reference-target{grid-column:1/3;grid-row:1}
  .reference-comparison .reference-target a{
    display:flex;align-items:center;min-height:44px;width:fit-content;max-width:100%;padding:0 2px;font-size:12px;
  }
  .reference-comparison .reference-target a:focus-visible{outline-offset:-1px}
  .reference-comparison .reference-time{grid-column:3;grid-row:1;text-align:right;font-size:11px;color:var(--muted)}
  .reference-comparison .reference-metric{grid-row:2;font-variant-numeric:tabular-nums}
  .reference-comparison .reference-mobile-label{display:inline;margin-inline-end:3px;color:var(--muted);font-size:11px}
}
.detail-lower.node-config{grid-template-columns:minmax(0,1fr)}
.overview-selection{display:flex;align-items:center;gap:20px;padding:18px 22px;margin-bottom:22px;flex-wrap:wrap}.overview-selection .filter-field{min-width:0;max-width:100%;flex:0 1 310px}.overview-selection .filter-select{width:100%;max-width:100%}.overview-selection .route-meta{flex:1 1 260px;margin:0}.card-alert-reasons{display:flex;flex-direction:column;gap:8px;padding:16px 22px;border-top:1px solid var(--line);font-size:12px;overflow-wrap:anywhere}.node-card.offline .metric-grid,.node-card.offline .hero-metric{background:var(--surface)}
.route-page .route-stats{gap:14px;border:0;background:transparent;margin:20px 0}
.route-page .route-stats .metric-cell{padding:21px 23px;border:0;border-radius:16px;min-height:126px;color:var(--text)}
.route-page .route-stats .metric-cell:nth-child(1){background:var(--metric-blue)}
.route-page .route-stats .metric-cell:nth-child(2){background:var(--metric-purple)}
.route-page .route-stats .metric-cell:nth-child(3){background:var(--metric-warm)}
.route-page .route-stats .metric-cell:nth-child(4){background:var(--surface);border:1px solid var(--line)}
.route-page .route-stats .metric-label{font-size:12px;color:var(--muted)}
.route-page .route-stats .metric-value{font-size:27px;line-height:1.4;margin-top:12px;letter-spacing:-1px}
.route-page .route-stats .metric-cell:last-child .metric-value{font-size:16px;letter-spacing:0}
.route-page .route-stats.stale .metric-cell{background:var(--surface);border:1px solid var(--line)}
.route-page .route-meta{font-size:12px;line-height:1.7}.route-page .route-panel{box-shadow:0 5px 0 var(--shadow)}
.route-page .route-panel .section-title{font-size:19px}.route-page .route-panel .section-meta{font-size:11px}
.route-page .route-body{padding:20px 24px}.route-page .asn-chip{padding:12px 15px;background:var(--raised);border-color:var(--line);font-size:14px}
.route-page .asn-chip.unknown{background:transparent;color:var(--muted)}
.route-page .hop-table{font-size:13px}.route-page .hop-table th{font-size:12px}.route-page .hop-table td{padding:15px 10px}
.route-page .route-detail>.text-button{display:inline-flex;min-height:44px;align-items:center;font-size:13px;margin-top:12px}
.route-coverage{margin-top:22px;padding:18px 20px;border:1px dashed var(--line);border-radius:16px;color:var(--muted)}
.route-coverage>summary{cursor:pointer;min-height:32px;line-height:32px;font-size:13px}.route-coverage .matrix-panel{margin:14px 0 0}
.route-page .matrix-cell.active{background:var(--raised)}
.route-page .route-diff{background:var(--warn-bg);border-color:var(--warn-line);color:var(--amber)}
@media(max-width:760px){.route-page .route-stats{grid-template-columns:1fr 1fr}.route-page .route-node{min-width:180px}}
@media(max-width:620px){.route-selection{align-items:stretch;flex-direction:column}.route-data-state{align-self:start}.route-page .route-stats .metric-cell{padding:17px 14px}.route-page .route-stats .metric-value{font-size:22px}.route-page .route-body{padding:16px}.route-page .page-head .route-local-test{width:100%;margin-top:14px}.route-page .route-node{min-width:100%}}
.region-charts{display:grid;grid-template-columns:minmax(0,1.35fr) minmax(0,1fr);gap:18px;margin:18px 0}
.region-chart{padding:18px;min-width:0}.region-chart .section-head{padding:0 0 12px}.region-axis{display:flex;justify-content:space-between;margin:4px 76px 4px 44px;font:11px var(--mono);color:var(--muted)}
.region-group{padding:7px 0;border-top:1px solid var(--line-soft)}.region-group>strong{font-size:14px}
.region-lane{display:grid;grid-template-columns:36px minmax(0,1fr) 68px;gap:5px;align-items:center;padding:4px 3px;border-radius:5px;font-size:13px}
.region-lane:hover[href],.region-tile:hover[href]{background:var(--raised)}.region-charts [aria-current=true]{outline:2px solid var(--blue);outline-offset:-2px}
.region-charts .region-lane[aria-current=true]{outline:0;background:var(--raised);box-shadow:inset 3px 0 var(--blue)}.region-charts .region-lane[aria-current=true]:focus-visible{outline:2px solid var(--blue)}
.region-track{height:12px;background:repeating-linear-gradient(to right,var(--line-soft) 0 1px,transparent 1px 25%)}.region-fill{display:block;height:100%;border-radius:0 5px 5px 0;background:var(--telecom)}.unicom .region-fill{background:var(--unicom)}.mobile .region-fill{background:var(--mobile)}
.region-value,.region-tile{font:12px var(--mono);text-align:right}.region-heat{width:100%;table-layout:fixed;border-spacing:4px}.region-heat th{font-size:13px}.region-heat th:first-child{width:40px}
.region-tile{display:block;text-align:center;padding:12px 1px;border:1px solid var(--line);border-radius:8px}.region-key{display:flex;justify-content:flex-end;align-items:center;gap:6px;color:var(--muted);font-size:12px}.region-key i{width:70px;height:9px;background:linear-gradient(to right,var(--surface),var(--heat));border:1px solid var(--line);border-radius:5px}.region-hops{margin:16px 0}.region-hops summary{cursor:pointer;padding:12px;color:var(--blue)}
@media(min-width:741px){.region-charts>.region-chart{display:flex;flex-direction:column}.region-charts>.region-chart .region-group{flex:1}}
@media(max-width:740px){.region-charts{grid-template-columns:minmax(0,1fr)}.region-lane{min-height:34px}.region-chart{padding:14px}.region-tile{padding:14px 1px}}

.region-side{display:grid;gap:14px;min-width:0}.region-summary{padding:15px 18px}.region-summary .section-head{padding:0 0 10px;flex-wrap:wrap;gap:6px}.region-summary .section-title{overflow-wrap:anywhere}
.route-page .region-summary .route-stats{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:8px;margin:10px 0}.route-page .region-summary .metric-cell{min-height:0;padding:8px 12px;border-radius:9px}.route-page .region-summary .metric-value{font-size:18px;margin-top:3px;letter-spacing:0}.region-summary>.text-button{display:inline-flex;align-items:center;min-height:36px}

.telegram-settings .page-head{gap:16px}.telegram-panel{margin:0 0 16px;padding:20px;max-width:780px}.telegram-panel>.section-title{margin:0 0 14px}.telegram-panel .section-head{padding:0 0 12px}.telegram-current{overflow-wrap:anywhere}.telegram-actions{display:flex;align-items:center;flex-wrap:wrap;gap:10px}.telegram-actions .button,.telegram-fields .button{margin:0;text-decoration:none}.telegram-panel .telegram-actions{margin-top:12px}.telegram-actions .button:disabled,.telegram-fields .button:disabled{opacity:.55;cursor:default}.telegram-fields{margin:0;padding:0;min-width:0;border:0}.telegram-field{display:grid;gap:6px;max-width:430px;font-size:14px}.telegram-field input{width:100%;min-width:0;box-sizing:border-box}.telegram-recipient{border-top:1px solid var(--line);margin-top:16px;padding-top:16px}.telegram-recipient .telegram-field{margin-top:14px}.telegram-notice{max-width:780px;overflow-wrap:anywhere;color:var(--text)}.telegram-settings [hidden]{display:none}

.page-head .telegram-actions > *{box-sizing:border-box;display:inline-flex;align-items:center;justify-content:center;min-height:38px;padding:8px 13px;border:1px solid var(--line);border-radius:999px;font:inherit;font-size:12px;line-height:1.4;white-space:nowrap}
.page-head .alert-settings-link{color:var(--blue);background:var(--raised);text-decoration:none}
.page-head .alert-settings-link:hover,.page-head .alert-settings-link:focus-visible{border-color:var(--blue)}

.target-add{margin:14px 18px 0;padding:12px 0;border-top:1px solid var(--line-soft);min-width:0}
.target-add summary{width:fit-content;color:var(--blue);font-size:13px;font-weight:650;cursor:pointer}
.target-add form{display:grid;grid-template-columns:minmax(0,1fr) minmax(0,1fr) auto;align-items:end;gap:10px;max-width:740px}
.target-add .filter-field{min-width:0;font-size:13px;color:var(--muted)}
.target-add .filter-select{width:100%;min-width:0;padding:0 10px;font-family:inherit}
.target-add .button,.target-add .filter-select{min-height:44px}
.target-add-hint,.target-add-error{margin:10px 0;font-size:13px;line-height:1.6;color:var(--muted)}
.target-add-error{color:var(--text)}.target-add-error:empty{display:none}
.target-add-preview{max-width:740px}
@media(max-width:620px){.target-add{margin-inline:14px}.target-add form{grid-template-columns:minmax(0,1fr)}.target-add .button{justify-self:start}}

body{background:var(--bg)}
.topbar-inner{grid-template-columns:minmax(0,1fr) auto minmax(max-content,1fr);height:auto;min-height:64px;gap:14px;padding-block:9px}
.topbar .brand{width:auto;min-width:0;overflow-wrap:anywhere}
.brand-mark{flex:0 0 27px}
.theme-toggle{display:grid;place-items:center;flex:none;width:44px;height:44px;padding:0;border:1px solid var(--line);border-radius:9px;background:var(--surface);color:var(--text);cursor:pointer}
.theme-toggle:hover{background:var(--raised)}
.theme-toggle svg{width:20px;height:20px;fill:none;stroke:currentColor;stroke-width:1.7;stroke-linecap:round;stroke-linejoin:round}
.theme-toggle[aria-pressed="false"] .theme-sun,.theme-toggle[aria-pressed="true"] .theme-moon{display:none}
.account-area #logout{margin:0;min-height:44px}
a:focus-visible,button:focus-visible,input:focus-visible,select:focus-visible,summary:focus-visible{outline-color:var(--focus)}
.region-tile.no-sample{background:var(--empty);border-color:var(--empty-line);border-style:dashed;color:var(--muted)}
.region-charts [aria-current=true]{outline-color:var(--accent)}
.appearance-form{display:grid;gap:18px;max-width:540px;padding:22px}
.appearance-field{display:grid;gap:7px;font-size:14px}
.appearance-field small{font-size:12px;color:var(--muted)}
.appearance-field .filter-select{width:100%;min-width:0;min-height:44px;padding:8px 10px;font:inherit;background:var(--bg)}
.appearance-demo{display:grid;grid-template-columns:repeat(3,1fr);gap:7px}
.appearance-demo>span{height:18px;border-radius:5px}
.appearance-demo-blue{background:var(--metric-blue)}
.appearance-demo-purple{background:var(--metric-purple)}
.appearance-demo-warm{background:var(--metric-warm)}
.appearance-actions{display:flex;gap:10px;flex-wrap:wrap}
.appearance-actions .button{min-height:44px;margin:0}
.appearance-actions .appearance-save{background:var(--accent);border-color:var(--accent);color:var(--accent-ink)}
.appearance-actions .appearance-save:hover:not(:disabled){background:var(--accent-hover)}
.appearance-actions .button:disabled{opacity:.55;cursor:default}
.appearance-status{margin:0;color:var(--muted);font-size:13px}
.compare-controls .compare-toolbar{align-items:flex-end;flex-wrap:wrap;gap:10px 14px}
.compare-target-field{flex:1 1 310px;min-width:0;max-width:min(460px,100%);font-size:12px}
.compare-target-field .filter-select{width:100%;min-width:0;min-height:48px;padding-right:24px;font:inherit;font-size:14px}
.compare-controls :is(.metric-tab,.range-button){min-height:38px}
.compare-node-filter{padding:0 18px 8px;border-bottom:1px solid var(--line-soft);color:var(--muted);font-size:13px}
.compare-node-filter summary{width:fit-content;padding:10px 4px;cursor:pointer;color:var(--blue)}
.compare-node-list{display:grid;grid-template-columns:repeat(auto-fit,minmax(min(170px,100%),1fr));gap:5px 14px;max-height:210px;overflow:auto}
.compare-node-option{display:flex;align-items:center;gap:9px;min-height:44px;padding:4px 8px;border-radius:8px;background:var(--bg);overflow-wrap:anywhere;cursor:pointer}
.compare-node-option input{flex:none;width:16px;height:16px;accent-color:var(--accent)}
.compare-node-actions{display:flex;gap:8px;padding-bottom:5px}
.compare-node-actions .button{min-height:44px}
.compare-legend-caption{margin:0 0 6px;color:var(--muted);font-size:11px}
.compare-empty{display:grid;place-items:center;min-height:84px;margin:0;color:var(--muted);font-size:13px;text-align:center}
.compare-panel[aria-busy="true"] .compare-empty{min-height:285px}
.compare-plot{position:relative}
.compare-guide{position:absolute;inset-block:18px 26px;border-left:1px dashed var(--muted);pointer-events:none}
.compare-minute{margin-top:10px;padding:10px 12px;background:var(--bg);border:1px solid var(--line-soft);border-radius:9px}
.compare-minute-time{font-size:12px}
.compare-time-controls{display:grid;grid-template-columns:44px minmax(0,1fr) 44px;align-items:center;gap:10px}
.compare-time-controls button{width:44px;height:44px;margin:0;font-size:19px}
.compare-time-controls button:disabled{opacity:.45;cursor:default}
.compare-time-slider{width:100%;margin:0;accent-color:var(--accent)}
.compare-minute-rows{margin:6px 0 0;padding:0;list-style:none;font-size:12px}
.compare-minute-rows li{display:grid;grid-template-columns:14px minmax(0,1fr) minmax(0,2fr);gap:8px;align-items:center;padding:7px 0;overflow-wrap:anywhere}
.compare-minute-rows li+li{border-top:1px solid var(--line-soft)}
.compare-minute-rows strong{text-align:right}
@media(max-width:1020px){
  .topbar-inner{grid-template-columns:minmax(0,1fr) auto;gap:6px 10px}
  .topbar .account-area{grid-column:2;grid-row:1}
  .topbar nav{display:flex;flex-wrap:wrap;justify-content:flex-start;grid-column:1/-1;grid-row:2}
}
@media(max-width:620px){
  .account-area .freshness{display:none}
  .appearance-form{padding:16px}
  .compare-controls .compare-toolbar{align-items:center;justify-content:flex-start}
  .compare-target-field{flex:none;width:100%}
  .compare-controls .metric-tabs{max-width:100%}
  .compare-node-list{grid-template-columns:minmax(0,1fr)}
}

.overview-heading-controls{display:flex;align-items:center;flex-wrap:wrap;gap:8px 12px}
.overview-density{display:flex;align-items:center;flex-wrap:wrap;gap:6px 10px}
.overview-density-options{display:inline-flex;max-width:100%;gap:2px;padding:2px;border:1px solid var(--line);border-radius:10px;background:var(--surface)}
.overview-density-choice{min-height:44px;padding:0 12px;border:0;border-radius:7px;background:transparent;color:var(--text);white-space:nowrap;cursor:pointer}
.overview-density-choice:hover,.overview-density-choice[aria-pressed=true]{background:var(--raised);color:var(--accent)}
.overview-density-choice[aria-pressed=true]{font-weight:650}
.overview-density-current{font-size:12px;color:var(--muted)}
.node-compact-toggle,.node-compact-report,.node-compact-link{display:none}

.node-grid[data-layout="compact"]{grid-template-columns:minmax(0,1fr);gap:8px}
.node-grid[data-layout="compact"] .node-card{
  display:grid;grid-template-columns:minmax(0,1.5fr) minmax(0,.8fr) minmax(0,.9fr) minmax(0,1.3fr) auto;
  grid-template-areas:"name rtt loss traffic toggle";
  align-items:center;gap:4px 14px;padding:8px 12px;border-radius:11px;
}
.node-grid[data-layout="compact"] .card-head{
  grid-area:name;display:grid;grid-template-columns:minmax(0,max-content) max-content;
  align-items:start;justify-content:start;min-width:0;gap:3px 6px;padding:0;border:0;
}
.node-grid[data-layout="compact"] .node-title-wrap{min-width:0}
.node-grid[data-layout="compact"] .node-name{font-size:15px;overflow-wrap:anywhere}
.node-grid[data-layout="compact"] .node-meta{margin:2px 0 0;overflow-wrap:anywhere}
.node-grid[data-layout="compact"] .card-head .state-label{justify-self:start;white-space:nowrap}
.node-grid[data-layout="compact"] :is(.node-standard-name,.card-head .status-dot){display:none}
.node-grid[data-layout="compact"] .node-compact-link{display:inline}
.node-compact-link:hover,.node-compact-link:focus-visible{text-decoration:underline;color:var(--accent)}
.node-grid[data-layout="compact"] .node-compact-report{display:block;grid-column:1/-1;font-size:11px;color:var(--red)}
.node-grid[data-layout="compact"] .hero-metric{grid-area:rtt;display:block;min-width:0;padding:0;border:0;background:none}
.node-grid[data-layout="compact"] .metric-big{margin-top:3px;font:650 15px/1.25 var(--mono)}
.node-grid[data-layout="compact"] .node-card.offline :is(.metric-big,.node-loss .metric-value){color:var(--muted)}
.node-grid[data-layout="compact"] .quality-note{display:none}
.node-grid[data-layout="compact"] .quality-note.missing{display:block;text-align:left}
.node-grid[data-layout="compact"] .quality-note :is(span,br){display:none}
.node-grid[data-layout="compact"] .metric-grid{display:contents}
.node-grid[data-layout="compact"] .metric-cell{min-width:0;padding:4px 0;border:0;background:none}
.node-grid[data-layout="compact"] .node-loss{grid-area:loss;padding:0}
.node-grid[data-layout="compact"] .metric-value{margin-top:3px;font-weight:650}
.node-grid[data-layout="compact"] .node-compact-toggle{
  grid-area:toggle;display:inline-flex;align-items:center;justify-content:center;gap:5px;
  min-height:44px;padding:0 8px;border:1px solid var(--line);border-radius:8px;
  background:var(--surface);color:var(--accent);white-space:nowrap;cursor:pointer;font-size:12px;
}
.node-compact-toggle::after{
  content:"";width:5px;height:5px;border:solid currentColor;border-width:0 1px 1px 0;
  transform:translateY(-2px) rotate(45deg);
}
.node-compact-toggle[aria-expanded=true]::after{transform:translateY(1px) rotate(225deg)}
.node-grid[data-layout="compact"] .node-compact-toggle:hover{background:var(--raised)}
.node-grid[data-layout="compact"] .node-card:not(.node-expanded) :is(.metric-cell:not(.node-loss),.resource-list:not(.cycle-resources),.resource-list>.resource-row,.card-alert-reasons,.card-foot){display:none}
.node-grid[data-layout="compact"] :is(.resource-list,.card-alert-reasons,.card-foot){grid-column:1/-1;padding:7px 0}
.node-grid[data-layout="compact"] :is(.card-foot .text-button,.offline .card-foot){display:none}
@media(max-width:620px){
  .overview-page>.page-head{margin-top:8px}
  .overview-selection{gap:10px;padding:14px;margin-bottom:16px}
  .node-grid[data-layout="compact"] .node-card{
    grid-template-columns:minmax(0,1fr) minmax(0,1.02fr) minmax(0,1.9fr) auto;
    grid-template-areas:"name name name toggle" "rtt loss traffic toggle";gap:4px 8px;padding:6px 10px 8px;
  }
  .node-grid[data-layout="compact"] .node-card:not(.node-expanded) .node-meta{display:none}
  .node-grid[data-layout="compact"] .node-loss-window{display:none}
  .node-grid[data-layout="compact"] :is(.metric-big,.metric-value){font-size:13px}
}

`
