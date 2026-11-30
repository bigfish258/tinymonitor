import {MAX_FILE_BYTES, parseIperf} from './iperf-result.mjs';

const el = (tag, className, text) => { const n = document.createElement(tag); n.className = className; if (text != null) n.textContent = text; return n; };
const metric = (value, unit, digits = 2) => value === null ? '未提供' : value.toFixed(digits) + ' ' + unit;
const records = new Map();
const clearers = [];
function comparison() {
  const note = document.querySelector('#comparison-note'), tcp = records.get('TCP'), udp = records.get('UDP');
  let text = '两份文件独立展示，不合成线路评分，也不替代持续监控。';
  const differs = tcp && udp && (tcp.peer !== udp.peer || tcp.port !== udp.port || tcp.targetMbps !== udp.targetMbps || tcp.configuredSeconds !== udp.configuredSeconds);
  if (differs) text = '两份文件的目标或测试参数不同，不能直接比较。每张卡保留自己的来源与参数。';
  else if (tcp && udp) text = '目标及主要参数一致，但两项测试并非同时进行；时间与网络条件仍需自行核对，不据此自动排名。';
  note.textContent = text; note.className = 'local-comparison' + (differs ? ' warning' : '');
}
function renderResult(host, result) {
  const hero = el('div', 'local-hero'); hero.append(el('span', '', '接收端速率 · 按文件接收窗口计算'), el('strong', '', metric(result.receivedMbps, 'Mbps')));
  const facts = el('dl', 'local-facts');
  const fact = (name, value) => { const box = el('div', 'local-fact'); box.append(el('dt', '', name), el('dd', '', value)); facts.append(box); };
  fact('文件中的目标', result.peer + ' · 端口 ' + result.port);
  fact('测试时间（当前时区）', result.observedAt ? new Date(result.observedAt).toLocaleString() : '未知');
  fact('目标发送速率', result.targetMbps === null ? '未限速（不是推荐设置）' : metric(result.targetMbps, 'Mbps'));
  fact('接收窗口 / 配置时长', result.durationSeconds.toFixed(2) + ' / ' + result.configuredSeconds + ' 秒');
  fact('接收数据量', (result.receivedBytes / 1048576).toFixed(2) + ' MiB');
  if (result.protocol === 'TCP') fact('发送端重传', result.retransmits === null ? '未提供' : result.retransmits + ' 次');
  else { fact('接收端抖动', metric(result.jitterMS, 'ms')); fact('丢包 · 接收计数复算', metric(result.lossPercent, '%')); fact('丢失 / 接收窗口总包数', result.lostPackets + ' / ' + result.packets); }
  fact('客户端版本', result.clientVersion); fact('服务端版本', result.serverVersion);
  host.replaceChildren(hero, facts);
  for (const warning of result.warnings) host.append(el('p', 'local-warning', warning));
  host.append(el('p', 'local-provenance', '本地导入 · 未经 Hub 认证。文件记录的接收端不一定是当前设备；不能据文件证明重庆联通或直连。限速结果不代表最大带宽。'));
}
for (const protocol of ['TCP', 'UDP']) {
  const key = protocol.toLowerCase(), input = document.querySelector('#' + key + '-file'), clear = document.querySelector('#' + key + '-clear'), status = document.querySelector('#' + key + '-status'), host = document.querySelector('#' + key + '-result');
  let generation = 0;
  const reset = () => { records.delete(protocol); host.replaceChildren(); status.className = 'local-status'; comparison(); };
  const clearResult = () => { generation++; reset(); input.value = ''; clear.disabled = true; status.textContent = '已清空 ' + protocol + '，未保存任何结果'; host.append(el('p', 'local-empty', '选择文件查看结果。')); };
  clear.addEventListener('click', clearResult);
  clearers.push(clearResult);
  input.addEventListener('change', async () => {
    const selected = input.files?.[0]; if (!selected) return;
    const current = ++generation; reset(); clear.disabled = false; status.textContent = '正在本地读取 ' + protocol + ' 文件…';
    try {
      if (selected.size > MAX_FILE_BYTES) throw new Error('文件超过 2 MiB 限制。');
      const text = await selected.text(); if (current !== generation) return;
      const result = parseIperf(text, protocol); records.set(protocol, result); renderResult(host, result);
      status.textContent = '已读取 ' + selected.name.slice(0, 160) + (result.warnings.length ? ' · 有口径提示' : ' · 文件结构与接收计数已检查'); comparison();
    } catch (error) {
      if (current !== generation) return;
      reset(); input.value = ''; status.className = 'local-status error'; status.textContent = error instanceof Error && error.message ? error.message : '文件读取失败，请重新选择。';
    }
  });
}
// no-store alone is not a promise that browser back/forward caches discard DOM.
window.addEventListener('pagehide', () => clearers.forEach(clear => clear()));
window.addEventListener('pageshow', event => { if (event.persisted) clearers.forEach(clear => clear()); });
