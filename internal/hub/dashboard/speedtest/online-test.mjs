export function mountSpeedtest(root, params = new URLSearchParams()) {
const $ = id => root.getElementById(id);
const API = '/api/admin/v1/speedtest';
const terminal = new Set(['complete', 'partial', 'failed', 'expired', 'cancelled']);
const states = {waiting_mac:'等待本机执行', preparing:'正在准备测试', running:'测试进行中', cancelling:'正在取消', complete:'测试完成', partial:'部分完成', failed:'测试失败', expired:'任务已过期', cancelled:'任务已取消'};
const phaseNames = {pending:'等待测试', preparing:'正在准备', ready:'等待本机连接', running:'正在测试', reported:'结果已回传', complete:'完成', failed:'失败'};
const errors = {connection_failed:'无法连接测速节点', connection_timeout:'连接超时', timeout:'测试超时', client_timeout:'本机执行超过本阶段期限，已停止', tool_missing:'本机未安装 iperf3', version_unsupported:'iperf3 版本不支持本次测试', client_failed:'本机测速执行失败', endpoint_failed:'节点测速进程失败或连接中断', cleanup_failed:'临时进程或凭据清理失败，已停止后续测试', worker_timeout:'节点未在期限内确认结束，本次测试已停止', server_failed:'节点测速进程失败', invalid_result:'接收统计不完整或与本次参数不一致，未采用该结果', upload_failed:'结果回传失败', cancelled:'已取消', worker_unavailable:'节点测速服务不可用', expired:'任务已过期'};
let nodes = [], task = null, credentials = null, busy = false, timer, generation = 0;
const controllers = new Set();
function text(id, value) { const node = $(id); const next = String(value ?? ''); if (node.textContent !== next) node.textContent = next; }
function message(value = '') { text('message', value); $('message').hidden = !value; }
function number(value, digits = 2) { return typeof value === 'number' && Number.isFinite(value) ? value.toLocaleString('zh-CN', {maximumFractionDigits:digits, minimumFractionDigits:digits}) : '不可用'; }
function date(value) { const d = new Date(value); return value && Number.isFinite(d.getTime()) ? d.toLocaleString('zh-CN', {hour12:false}) : '不可用'; }
function errorLabel(code) { return errors[code] || '执行未完成，请查看终端提示和节点状态'; }
function metrics(id, rows) {
  const node = $(id), key = JSON.stringify(rows);
  if (node.dataset.rows === key) return;
  node.dataset.rows = key;
  node.replaceChildren(...rows.map(([label,value]) => {
    const row = document.createElement('div'), dt = document.createElement('dt'), dd = document.createElement('dd');
    dt.textContent = label; dd.textContent = value ?? '不可用'; row.append(dt, dd); return row;
  }));
}
async function request(path, method = 'GET', body) {
  const controller = new AbortController(); controllers.add(controller);
  const timeout = setTimeout(() => controller.abort(), 12000);
  try {
    const response = await fetch(API + path, {method, credentials:'same-origin', cache:'no-store', signal:controller.signal, headers:body === undefined ? {} : {'Content-Type':'application/json'}, body:body === undefined ? undefined : JSON.stringify(body)});
    if (!response.ok) { const error = new Error('api'); error.status = response.status; throw error; }
    return await response.json();
  } finally { clearTimeout(timeout); controllers.delete(controller); }
}
function failure(error, creation = false) {
  if (error.status === 401 || error.status === 403) return '登录已失效，请重新登录面板后再试。';
  if (error.status === 404) return '任务已不存在，可能因 Hub 重启而结束。请返回选择 VPS。';
  if (error.status === 409 || error.status === 429) return '节点已有任务，或仍处于冷却期。请稍后再试。';
  if (error.status === 400) return '当前节点不能创建测速任务，请重新读取节点状态。';
  return creation ? '未收到创建确认，任务可能已创建。请等待本次任务过期后再试，避免重复测试。' : '暂时无法读取状态，页面已保留上次结果，将继续重试。';
}
function stop() { clearTimeout(timer); generation++; for (const controller of controllers) controller.abort(); }
function availability() {
  const selected = nodes.find(node => node.id === $('node').value);
  text('availability', !selected ? '暂无可用节点。' : !selected.enabled ? '此节点未启用测速，请选择其他节点。' : !selected.online ? '测速服务暂不可用，请等待节点上线。' : '已启用测速 · 可以创建任务');
  $('create').disabled = busy || !selected?.enabled || !selected?.online;
}
async function loadNodes() {
  $('reload').disabled = true;
  try {
    const response = await request('/nodes'); nodes = response.nodes || [];
    const previous = $('node').value || params.get('node');
    $('node').replaceChildren(...nodes.map(node => { const option = document.createElement('option'); option.value = node.id; option.textContent = `${node.display_name || node.id}${!node.enabled ? '（未启用）' : !node.online ? '（离线）' : ''}`; return option; }));
    if (nodes.some(node => node.id === previous)) $('node').value = previous;
    $('node').disabled = !nodes.length;
    message(); availability();
  } catch (error) { message(failure(error)); text('availability', '节点列表读取失败，请重新读取。'); }
  finally { $('reload').disabled = false; }
}
function renderPhase(protocol, phase) {
  const id = protocol.toLowerCase(), result = phase?.result;
  text(id + '-state', `${phaseNames[phase?.state] || '暂无结果'}${phase?.error ? ' · ' + errorLabel(phase.error) : ''}`);
  text(id + '-number', !result ? '不可用' : protocol === 'TCP' ? `${number(result.received_mbps)} Mbps` : `${number(result.loss_percent)} % 丢包`);
  const rows = result ? [
    ['目标发送速率', result.target_mbps == null ? '不可用' : `${number(result.target_mbps)} Mbps`],
    ['平均接收吞吐', `${number(result.received_mbps)} Mbps ≈ ${number(result.received_mbps / 8)} MB/s`],
    ['实际接收数据', `${number(result.received_bytes / 1e6)} MB（${number(result.received_bytes, 0)} 字节）`],
    ['实际接收时长', `${number(result.duration_seconds)} 秒`],
    ['测试时间', date(result.observed_at)],
    ...(protocol === 'TCP' ? [['发送端 TCP 重传', result.retransmits == null ? '不可用' : `${number(result.retransmits, 0)} 次`]] : [
      ['丢包数 / 总包数', `${number(result.lost_packets, 0)} / ${number(result.packets, 0)}`],
      ['成功接收包数', result.packets == null || result.lost_packets == null ? '不可用' : number(result.packets - result.lost_packets, 0)],
      ['接收端抖动', result.jitter_ms == null ? '不可用' : `${number(result.jitter_ms)} ms`]
    ]),
    ['客户端 / 服务端', `${result.client_version || '不可用'} / ${result.server_version || '不可用'}`],
    ['统计提示', result.warnings?.length ? result.warnings.join('；') : '无']
  ] : [['结果', phase?.error ? errorLabel(phase.error) : '尚未收到有效接收统计']];
  metrics(id + '-details', rows);
}
function render() {
  if (!task) return;
  const ended = terminal.has(task.state), waiting = task.state === 'waiting_mac';
  const stage = waiting ? 1 : ended ? 3 : 2;
  root.querySelectorAll('.steps li').forEach((node,index) => { node.className = index === stage ? 'current' : index < stage ? 'done' : ''; node.setAttribute('aria-current', index === stage ? 'step' : 'false'); });
  $('setup').hidden = true; $('task').hidden = false;
  text('state', states[task.state] || '等待状态更新'); text('name', task.display_name || task.node_id);
  $('udp-result').hidden = !!task.tcp_only;
  text('task-load', `${task.tcp_only ? '仅 TCP' : 'TCP / UDP'} · ${task.target_mbps || 10} Mbps · 10 秒 · 单流`);
  text('title', ended ? '本次任务已结束' : waiting ? '接下来，在 Mac 终端运行命令' : `${task.protocol || 'TCP / UDP'} · ${states[task.state] || '等待状态更新'}`);
  text('status', task.state === 'expired' ? '任务已过期，请使用新任务的命令和接入码。' : task.state === 'cancelled' ? '任务已取消，不会自动开始新测试。' : task.state === 'cancelling' ? '已请求停止测试，正在等待节点确认。' : ended ? '以下是本次已回传的统计；未完成项目显示具体原因。' : waiting ? '仅打开页面不会开始测试。请在当前 Mac 执行命令。' : '测试结束后结果会自动更新，请保留此页。');
  text('expiry', `任务有效期至 ${date(task.expires_at)} · 创建于 ${date(task.created_at)}`);
  $('instructions').hidden = !waiting || !credentials;
  $('resume').hidden = !waiting || !!credentials;
  if (!waiting) credentials = null;
  text('command', credentials?.command || ''); text('code', credentials?.code || '');
  $('results').hidden = !ended && !task.tcp?.result && !task.udp?.result;
  renderPhase('TCP', task.tcp); renderPhase('UDP', task.udp);
  metrics('context', [['测速节点', task.display_name || task.node_id], ['测试方向', 'VPS → 当前 Mac'], ['本机网卡', task.interface || '不可用'], ['协议与连接数', task.tcp_only ? '仅 TCP · 单流反向' : 'TCP → UDP · 单流反向'], ['设定时长', '每项 10 秒 · 无预热'], ['目标速率', `${task.target_mbps || 10} Mbps`], ['任务 ID', task.id], ['记录来源', '本机执行后回传的统计摘要']]);
  $('cancel').hidden = ended; $('cancel').disabled = busy || task.state === 'cancelling';
  $('back').hidden = !ended; $('node-link').href = `/#/nodes/${encodeURIComponent(task.node_id)}`;
}
async function poll(id, ticket) {
  if (ticket !== generation) return;
  try { const next = await request(`/tasks/${encodeURIComponent(id)}`); if (ticket !== generation) return; task = next; message(); render(); }
  catch (error) {
    if (ticket !== generation) return;
    message(failure(error));
    if (error.status === 404 || error.status === 401 || error.status === 403) {
      credentials = null; text('code', ''); text('command', '');
      $('task').hidden = false; $('instructions').hidden = true; $('cancel').hidden = true; $('back').hidden = false;
      if (!task) { text('title', '无法恢复任务'); text('status', '请返回选择 VPS，重新读取当前节点状态。'); $('node-link').hidden = true; }
      return;
    }
  }
  if (!terminal.has(task?.state)) timer = setTimeout(() => poll(id, ticket), 3000);
}
$('create').onclick = async () => {
  if (busy || $('create').disabled) return;
  busy = true; availability(); message('正在创建任务…');
  try {
    const rate = Number($('rate').value);
    if (!Number.isInteger(rate) || rate < 1 || rate > 500) { message('请输入 1–500 的整数 Mbps'); return; }
    const reply = await request('/tasks', 'POST', {node_id:$('node').value, target_mbps:rate, tcp_only:true});
    task = reply.task; credentials = {command:reply.command, code:reply.code};
    history.replaceState(null, '', `#/local-test?task=${encodeURIComponent(task.id)}`); stop(); message(); render();
    timer = setTimeout(() => poll(task.id, generation), 3000);
  } catch (error) { message(failure(error, true)); }
  finally { busy = false; availability(); if (task) render(); }
};
$('cancel').onclick = async () => {
  if (!task || busy) return;
  busy = true; stop(); render();
  try { task = await request(`/tasks/${encodeURIComponent(task.id)}/cancel`, 'POST', {}); message(); render(); }
  catch (error) { message(failure(error)); }
  finally { busy = false; render(); if (!terminal.has(task.state)) timer = setTimeout(() => poll(task.id, generation), 3000); }
};
$('back').onclick = () => {
  stop(); task = null; credentials = null;
  text('code', ''); text('command', ''); history.replaceState(null, '', '#/local-test');
  $('task').hidden = true; $('setup').hidden = false;
  $('node-link').hidden = false;
  root.querySelectorAll('.steps li').forEach((node,index) => { node.className = index === 0 ? 'current' : ''; node.setAttribute('aria-current', index === 0 ? 'step' : 'false'); });
  message(); loadNodes();
};
for (const key of ['command','code']) $(`copy-${key}`).onclick = async () => {
  if (!credentials?.[key]) return;
  try { await navigator.clipboard.writeText(credentials[key]); message(key === 'code' ? '接入码已复制，请在终端提示时粘贴。' : '命令已复制，请在 Mac 终端执行。'); }
  catch { message('浏览器未允许复制，请选中上方文本手动复制。'); }
};
$('node').onchange = availability; $('reload').onclick = loadNodes;
$('rate-preset').onchange = () => {
  if ($('rate-preset').value !== 'custom') $('rate').value = $('rate-preset').value;
  updateTraffic();
};
function updateTraffic() {
  const rate = Number($('rate').value);
  text('traffic', Number.isInteger(rate) && rate >= 1 && rate <= 500 ? `约 ${number(rate * 1.25)} MB` : '请输入 1–500 的整数 Mbps');
}
$('rate').oninput = () => { $('rate-preset').value = 'custom'; updateTraffic(); };
const restored = params.get('task');
if (restored && /^[a-zA-Z0-9_-]{1,100}$/.test(restored)) {
  $('setup').hidden = true; $('task').hidden = false; $('cancel').hidden = true; $('back').hidden = false;
  text('title', '正在恢复任务状态'); message('正在恢复任务状态…'); poll(restored, generation);
} else { root.querySelector('.steps li').className = 'current'; loadNodes(); }
return () => { stop(); credentials = null; text('code', ''); text('command', ''); };
}
