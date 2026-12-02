// 日用量独立于公共目标；缓存只用于刷新失败时保留带时间的旧结果。
(() => {
  const reports = new Map(), expanded = new Map(), chartPositions = new Map();
  const overviewTrafficURL = '/api/ui/v1/traffic?days=1';
  const make = (tag, className, text) => {
    const element = document.createElement(tag);
    if (className) element.className = className;
    if (text != null) element.textContent = text;
    return element;
  };
  const valid = day => day && Number.isFinite(day.rx_bytes) && Number.isFinite(day.tx_bytes) && day.rx_bytes >= 0 && day.tx_bytes >= 0;
  const total = day => valid(day) ? day.rx_bytes + day.tx_bytes : null;
  const bytes = value => {
    if (value == null || !Number.isFinite(value)) return '—';
    for (const [scale, unit] of [[1099511627776, 'TiB'], [1073741824, 'GiB'], [1048576, 'MiB'], [1024, 'KiB']]) {
      if (value >= scale) return (value / scale).toFixed(2) + ' ' + unit;
    }
    return value + ' B';
  };
  const chinaDate = (at = new Date()) => new Intl.DateTimeFormat('en-CA', {timeZone:'Asia/Shanghai', year:'numeric', month:'2-digit', day:'2-digit'}).format(at);
  const when = value => value ? new Date(value).toLocaleString('zh-CN', {timeZone:'Asia/Shanghai', month:'2-digit', day:'2-digit', hour:'2-digit', minute:'2-digit'}) : '—';
  const reasonLabels = {ambiguous_route:'存在多个出口，请指定统计网卡', no_default_route:'未找到默认出口，请指定统计网卡', unsupported_interface:'出口是隧道或虚拟接口，请指定统计网卡', interface_missing:'指定的统计网卡不存在', read_failed:'暂时无法读取网卡计数'};
  const gapLabels = {started_today:'接入后统计', first_day:'接入后统计', gap:'存在采样缺段', reset:'计数重置', source_changed:'统计网卡已变更', unavailable:'有不可用的采样', cross_day_gap:'跨日缺段无法拆分', pending_late_samples:'等待补传确认'};
  const dayLabel = day => {
    if (!day || day.state === 'not_started') return '未开始统计';
    if (day.state === 'waiting') return '等待第二份样本';
    if (day.state === 'partial') return (day.reasons || []).some(reason => reason === 'started_today' || reason === 'first_day') ? '接入后统计' : '部分数据';
    return day.state === 'collecting' ? day.date === chinaDate() ? '今日更新中' : '等待补传确认' : '正常采样';
  };
  const reportLabel = report => {
    if (!report) return '等待流量数据';
    if (report.status === 'upgrade_required') return '待升级 Agent';
    if (report.status === 'interface_required' || report.status === 'unavailable') return reasonLabels[report.reason] || '流量暂不可用';
    return '';
  };
  const remember = (key, report) => {
    reports.set(key, report);
    if (reports.size > 128) reports.delete(reports.keys().next().value);
  };
  const today = report => report?.days?.find(day => day.date === chinaDate());
  const detailURL = (node, targetID) => '#/nodes/' + encodeURIComponent(node.node_id) + '?range=24h&section=traffic' +
    ((node.known_targets || node.targets?.map(item => item.target_id) || []).includes(targetID) ? '&target=' + encodeURIComponent(targetID) : '');
  const card = (node, targetID) => {
    const link = make('a', 'node-traffic');
    link.dataset.node = node.node_id;
    link.dataset.overviewNodeLink = 'traffic:' + node.node_id;
    link.href = detailURL(node, targetID);
    link.setAttribute('aria-label', '查看 ' + (node.display_name || node.node_id) + ' 每日流量');
    paintCard(link, reports.get('today:' + node.node_id), false);
    return link;
  };
  function paintCard(link, report, failed) {
    const day = today(report), title = make('span', 'traffic-card-title');
    const partial = day?.state === 'partial', known = valid(day);
    const label = make('span', 'traffic-card-label', '今天流量 ↗');
    if (partial) label.append(make('span', 'traffic-badge', '部分数据'));
    title.append(label, make('strong', '', (partial && known ? '已计入 ' : '') + bytes(total(day))));
    const description = known ? '↓ 入站 ' + bytes(day.rx_bytes) + '　 ↑ 出站 ' + bytes(day.tx_bytes) : !report ? '正在读取今天流量…' : reportLabel(report) || (day ? dayLabel(day) : '今天暂无有效采样');
    const footer = failed ? '更新失败 · ' + (known ? '保留截至 ' + when(report.updated_at) + ' 的数据' : '下次自动重试') : known ? reportLabel(report) || (dayLabel(day) === '接入后统计' ? '接入后统计' : '') : '';
    link.replaceChildren(title, make('small', 'traffic-card-breakdown'+(known ? ' traffic-card-directions' : ''), description));
    if (footer) link.append(make('small', 'traffic-card-note', footer));
  }
  async function loadOverview(content, context) {
    const links = content.querySelectorAll('.node-traffic');
    if (!links.length) return false;
    const cycleCards = content.querySelectorAll('.node-cycle');
    try {
      const data = await context.request(overviewTrafficURL);
      if (!context.current()) return false;
      const byNode = new Map((data.nodes || []).map(report => [report.node_id, report]));
      links.forEach(link => {
        const report = byNode.get(link.dataset.node);
        if (report) remember('today:' + link.dataset.node, report);
        paintCard(link, report || {status:'upgrade_required'}, false);
      });
      const cycles = new Map(Object.entries(data.cycles || {}));
      let cycleFailed = false;
      for (const card of cycleCards) {
        const cycle = cycles.get(card.dataset.node);
        if (!cycle) cycleFailed = true;
        paintCycleCard(card, cycle, !cycle);
      }
      return cycleFailed;
    } catch (error) {
      if (!context.current()) return false;
      if (error.status === 401 || error.status === 403) throw error;
      links.forEach(link => paintCard(link, reports.get('today:' + link.dataset.node), true));
      cycleCards.forEach(card => paintCycleCard(card, null, true));
      return true;
    }
  }
  const exact = value => value == null ? '—' : value.toLocaleString('zh-CN') + ' 字节';
  function inspect(day, host) {
    host.replaceChildren(make('strong', '', day.date + ' · ' + dayLabel(day)), make('span', '', '↓ 入站 ' + bytes(day.rx_bytes) + '（' + exact(day.rx_bytes) + '）'), make('span', '', '↑ 出站 ' + bytes(day.tx_bytes) + '（' + exact(day.tx_bytes) + '）'), make('span', '', '合计 ' + bytes(total(day))));
    const gaps = (day.reasons || []).map(reason => gapLabels[reason] || '统计不完整');
    if (gaps.length) host.append(make('small', '', [...new Set(gaps)].join(' · ')));
  }
  function chart(report, inspection) {
    const days = report.days || [], maximum = Math.max(1, ...days.map(day => total(day) || 0));
    const scale = maximum >= 1073741824 ? 1073741824 : 1048576, unit = scale === 1073741824 ? 'GiB' : 'MiB';
    const wrapper = make('div', 'traffic-chart-scroll');
    const chart = make('div', 'traffic-days' + (days.length > 7 ? ' thirty' : ''));
    chart.setAttribute('aria-label', '每日入站与出站用量，柱顶合计单位 ' + unit);
    days.forEach(day => {
      const button = make('button', 'traffic-day' + (day.state === 'partial' ? ' partial' : ''));
      button.type = 'button';
      button.setAttribute('aria-label', day.date + '，合计 ' + bytes(total(day)) + '，' + dayLabel(day));
      button.append(make('span', 'traffic-bar-value', valid(day) ? (total(day) / scale).toFixed(1) : '—'));
      const canvas = make('canvas', 'traffic-bar');
      canvas.width = 88; canvas.height = 280;
      canvas.setAttribute('aria-hidden', 'true');
      const context = canvas.getContext('2d');
      if (valid(day)) {
        const rx = day.rx_bytes / maximum * 250, tx = day.tx_bytes / maximum * 250;
        context.fillStyle = '#73afea'; context.fillRect(14, 280 - rx, 60, rx);
        context.fillStyle = '#a18bd6'; context.fillRect(14, 280 - rx - tx, 60, tx);
        if (total(day) === 0) { context.fillStyle = '#a2a8b1'; context.fillRect(14, 278, 60, 2); }
      } else {
        context.strokeStyle = '#a2a8b1'; context.setLineDash([5, 5]); context.strokeRect(14, 266, 60, 10);
      }
      button.append(canvas, make('span', 'traffic-bar-date', day.date === chinaDate() ? '今天' : day.date.slice(5).replace('-', '/')), make('small', 'traffic-bar-state', dayLabel(day)));
      const select = () => inspect(day, inspection);
      button.addEventListener('focus', select); button.addEventListener('click', select);
      chart.append(button);
    });
    wrapper.append(chart, make('p', 'traffic-caption', '柱顶合计单位 ' + unit + ' · 点击或聚焦查看精确值 · 今天尚未结束，缺数据留空'));
    return wrapper;
  }
  function dailyTable(nodeID, days) {
    const details = make('details', 'traffic-daily-table');
    details.open = expanded.get(nodeID) || false;
    details.addEventListener('toggle', () => expanded.set(nodeID, details.open));
    details.append(make('summary', '', '查看逐日明细'));
    const table = make('table', 'traffic-table'), head = make('thead'), row = make('tr'), body = make('tbody');
    ['日期', '入站', '出站', '合计', '状态'].forEach(label => { const cell = make('th', '', label); cell.setAttribute('scope', 'col'); row.append(cell); });
    head.append(row);
    [...days].reverse().forEach(day => {
      const row = make('tr');
      [day.date, bytes(day.rx_bytes), bytes(day.tx_bytes), bytes(total(day)), dayLabel(day)].forEach((value, index) => {
        const cell = make('td', '', value); cell.dataset.label = ['日期', '入站', '出站', '合计', '状态'][index]; row.append(cell);
      }); body.append(row);
    });
    table.append(head, body); details.append(table); return details;
  }
  const quotaScales = {GB: 1e9, TB: 1e12, GiB: 2 ** 30, TiB: 2 ** 40};
  const cycleDirections = {rx: '只计入站', tx: '只计出站', both: '入站＋出站'};
  const cycleGaps = {
    started_mid_cycle: '从本期中途开始累计',
    missing_samples: '本期有采样缺口',
    stale_data: '最新采样已过期',
    future_sample: '等待采样时间同步',
  };
  function cycleBytes(value, unit) {
    const scale = quotaScales[unit], converted = value / scale;
    return scale && (value === 0 || converted >= 0.001)
      ? converted.toLocaleString('zh-CN', {maximumFractionDigits: 3}) + ' ' + unit
      : bytes(value);
  }
  const cycleTime = value => value ? value.slice(0, 16).replace('T', ' ') : '—';
  function cycleAmounts(report) {
    const unit = report.settings.quota?.unit, known = Number.isFinite(report.used_bytes);
    return {
      label: known ? (report.state === 'complete' ? '已用' : '至少已计入') : '',
      used: known ? cycleBytes(report.used_bytes, unit) : '暂无有效用量',
      remaining: report.settings.quota && report.state === 'complete' && Number.isFinite(report.remaining_bytes)
        ? cycleBytes(report.remaining_bytes, unit) : '',
    };
  }
  function overviewCycleBytes(value, unit, lowerBound) {
    const decimal = unit === 'GB' || unit === 'TB';
    const base = decimal ? 1000 : 1024;
    const units = decimal ? ['B', 'kB', 'MB', 'GB', 'TB', 'PB', 'EB'] : ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB', 'EiB'];
    let scale = 0;
    while (value >= base && scale < units.length - 1) { value /= base; scale++; }
    if (lowerBound) value = Math.floor(value * 100) / 100;
    return value.toLocaleString('zh-CN', {maximumFractionDigits: 2}) + ' ' + units[scale];
  }
  function cycleCard(node, targetID) {
    const host = make('div', 'node-cycle');
    host.dataset.node = node.node_id;
    host.dataset.nodeName = node.display_name || node.node_id;
    host.dataset.detailURL = detailURL(node, targetID);
    paintCycleCard(host);
    return host;
  }
  function paintCycleCard(host, report, failed = false) {
    const settings = report?.settings;
    const unconfigured = report?.state === 'unconfigured';
    const ready = unconfigured || Boolean(settings);
    const body = make(ready ? 'a' : 'div', 'resource-row traffic-cycle-card');
    body.append(make('span', 'traffic-cycle-card-label', '本期流量'));
    if (ready) {
      body.href = host.dataset.detailURL + (unconfigured ? '&plan=edit' : '');
      body.dataset.overviewNodeLink = 'cycle:' + host.dataset.node;
    }
    if (unconfigured) {
      body.setAttribute('aria-label', '为 ' + host.dataset.nodeName + ' 设置套餐');
      body.append(make('span', 'resource-number traffic-cycle-card-action', '设置套餐 →'));
    } else if (settings) {
      const used = report.used_bytes, quota = settings.quota;
      const known = Number.isFinite(used) && used >= 0;
      const lowerBound = report.state !== 'complete';
      const amount = known ? (lowerBound ? '至少 ' : '') + overviewCycleBytes(used, quota?.unit, lowerBound) : '暂无有效用量';
      const limit = Math.floor(Number(quota?.value) * quotaScales[quota?.unit]);
      if (known && Number.isFinite(limit) && limit > 0) {
        const track = make('span', 'bar-track'), fill = make('span', 'bar-fill');
        track.setAttribute('aria-hidden', 'true');
        fill.style.width = Math.min(100, used / limit * 100) + '%';
        track.append(fill);
        body.append(track);
      }
      body.setAttribute('aria-label', host.dataset.nodeName + ' 本期流量，' + amount);
      body.append(make(known ? 'strong' : 'span', 'resource-number', amount));
    } else {
      body.append(make('span', 'resource-number', failed ? '读取失败' : '正在读取…'));
    }
    host.replaceChildren(body);
  }
  function trafficCycle(nodeID, context, openInitially) {
    const key = 'cycle:' + nodeID;
    const endpoint = '/api/admin/v1/traffic-cycle/' + encodeURIComponent(nodeID);
    const host = make('section', 'traffic-cycle');
    host.setAttribute('aria-label', '本期流量');
    const summary = make('div', 'traffic-cycle-summary');
    const readout = make('div', 'traffic-cycle-readout');
    const action = make('button', 'button traffic-cycle-action', '设置套餐');
    action.type = 'button';
    action.setAttribute('aria-controls', 'traffic-cycle-form');
    summary.append(readout, action);
    const form = make('form', 'traffic-cycle-form');
    form.id = 'traffic-cycle-form';
    form.hidden = true;
    const fields = make('div', 'traffic-cycle-fields');
    const note = make('p', 'traffic-meta', '短月按当月最后一天重置。更改重置日或时间会重新累计，本期前段可能缺数据。网卡用量为估算，短采样跨重置时按时长分摊。');
    const notice = make('p', 'traffic-cycle-notice');
    notice.setAttribute('role', 'status');
    const actions = make('div', 'traffic-cycle-actions');
    const save = make('button', 'button', '保存套餐');
    save.type = 'submit';
    const cancel = make('button', 'button', '取消');
    cancel.type = 'button';
    actions.append(save, cancel);
    form.append(fields, note, actions);
    host.append(summary, form, notice);

    const field = (caption, control) => {
      const label = make('label', 'traffic-cycle-field', caption);
      label.append(control);
      fields.append(label);
      return control;
    };
    const select = (caption, choices, placeholder) => {
      const control = make('select');
      for (const [value, text] of Object.entries(placeholder ? {'': placeholder, ...choices} : choices)) {
        const option = make('option', '', text);
        option.value = value;
        control.append(option);
      }
      return field(caption, control);
    };
    const day = field('每月重置日', make('input'));
    day.type = 'number'; day.min = '1'; day.max = '31'; day.step = '1'; day.required = true;
    day.inputMode = 'numeric';
    const time = field('重置时间（北京时间）', make('input'));
    time.type = 'time'; time.step = '60'; time.required = true;
    const direction = select('计费方向', cycleDirections, '请选择');
    direction.required = true;
    const quota = field('月额度（可选）', make('input'));
    quota.type = 'text'; quota.pattern = '[0-9]+([.][0-9]{1,3})?'; quota.inputMode = 'decimal';
    const unit = select('额度单位', Object.fromEntries(Object.keys(quotaScales).map(name => [name, name])));

    let report = context.preserve ? reports.get(key) : null;
    if (report?.reset_at && Date.parse(report.reset_at) <= Date.now()) report = null;
    let failed = false, revision = 0;
    function render() {
      const settings = report?.settings;
      action.textContent = failed ? '重新读取' : settings ? '编辑套餐' : '设置套餐';
      action.hidden = !form.hidden || !(report || failed);
      action.setAttribute('aria-expanded', String(!form.hidden));
      if (failed || !report || !settings) {
        readout.replaceChildren(make('strong', '', '本期流量'));
        if (failed || !report) readout.append(make('span', '', failed ? '暂未读到用量' : '正在读取…'));
        return;
      }
      const {label, used, remaining} = cycleAmounts(report);
      const amount = make('div', 'traffic-cycle-amount');
      amount.append(make('span', '', label ? '本期' + label : '本期已用'), make('strong', '', used));
      const reset = make('p', '', '下次重置 ' + cycleTime(report.reset_at) + '（北京时间 UTC+8）');
      const startsLater = report.tracking_since && Date.parse(report.tracking_since) > Date.parse(report.start_at);
      const details = [cycleDirections[settings.direction]];
      if (settings.quota) details.push('月额度 ' + settings.quota.value + ' ' + settings.quota.unit);
      if (remaining) {
        details.push('估算剩余 ' + remaining);
      } else if (cycleGaps[report.reason] && !(startsLater && report.reason === 'started_mid_cycle')) {
        details.push(cycleGaps[report.reason]);
      }
      readout.replaceChildren(amount, reset, make('p', '', details.join(' · ')));
      if (startsLater) readout.append(make('p', '', '本期从 ' + cycleTime(report.tracking_since) + ' 开始累计（北京时间）'));
    }
    async function request(settings) {
      const options = {cache: 'no-store', signal: AbortSignal.timeout(8000)};
      if (settings) Object.assign(options, {
        method: 'PUT', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(settings),
      });
      const response = await fetch(endpoint, options);
      if (response.ok) return response.json();
      const body = await response.json().catch(() => null);
      throw Object.assign(new Error(body?.error || '套餐设置暂不可用，请重试。'), {status: response.status});
    }
    async function load() {
      const version = ++revision;
      try {
        const fresh = await request();
        if (version === revision && (context.current() || host.isConnected)) {
          report = fresh;
          remember(key, report);
          failed = false;
          if (openInitially) {
            openInitially = false;
            openEditor();
          } else render();
        }
      } catch (error) {
        if (version !== revision || !(context.current() || host.isConnected)) return;
        failed = true;
        render();
        if (error.status === 401 || error.status === 403) throw error;
      }
    }
    function openEditor() {
      const settings = report?.settings;
      day.value = settings?.reset_day ?? '';
      time.value = settings?.reset_time ?? '';
      direction.value = settings?.direction ?? '';
      quota.value = settings?.quota?.value ?? '';
      unit.value = settings?.quota?.unit ?? 'GB';
      notice.textContent = '';
      form.hidden = false;
      render();
      day.focus({preventScroll: true});
    }
    action.addEventListener('click', () => {
      if (failed) { void load().catch(() => {}); return; }
      openEditor();
    });
    const close = () => {
      form.hidden = true;
      render();
      if (host.isConnected) action.focus({preventScroll: true});
    };
    cancel.addEventListener('click', () => { notice.textContent = ''; close(); });
    form.addEventListener('submit', async event => {
      event.preventDefault();
      if (save.disabled) return;
      if (quota.value && !(Number(quota.value) > 0)) {
        notice.textContent = '月额度需大于 0，也可以留空。';
        quota.focus();
        return;
      }
      ++revision;
      const settings = {
        reset_day: Number(day.value), reset_time: time.value, direction: direction.value,
        quota: quota.value ? {value: quota.value, unit: unit.value} : null,
      };
      const controls = [day, time, direction, quota, unit, save, cancel];
      controls.forEach(control => { control.disabled = true; });
      notice.textContent = '正在保存…';
      try {
        report = await request(settings);
        if (context.current() || host.isConnected) remember(key, report);
        context.forget?.(overviewTrafficURL);
        failed = false;
        notice.textContent = '套餐已保存。';
        close();
      } catch (error) {
        notice.textContent = error.status ? error.message : '保存未确认，请重试。';
      } finally {
        controls.forEach(control => { control.disabled = false; });
      }
    });
    render();
    return {host, load};
  }
  function detailHeading(nodeID, days) {
    const header = make('div', 'traffic-heading'), title = make('div');
    const meta = make('p', 'traffic-meta');
    title.append(make('h2', '', '每日流量'), meta);
    const ranges = make('div', 'traffic-ranges');
    [7, 30].forEach(count => {
      const link = make('a', count === days ? 'active' : '', '最近 ' + count + ' 天');
      const params = new URLSearchParams(location.hash.split('?')[1] || '');
      params.set('traffic', String(count)); params.set('section', 'traffic');
      params.delete('plan');
      link.href = '#/nodes/' + encodeURIComponent(nodeID) + '?' + params;
      if (count === days) link.setAttribute('aria-current', 'true');
      ranges.append(link);
    });
    header.append(title, ranges);
    return {header, meta};
  }
  function paintDetail(daily, meta, report, nodeID, days, retry, failed) {
    meta.textContent = '北京时间自然日 · 统计网卡 ' + (report?.interface || '—') + ' · 更新于 ' + when(report?.updated_at) + (report?.started_at ? ' · 开始统计 ' + when(report.started_at) : '');
    const current = today(report);
    const comparison = make('div', 'traffic-comparison');
    const now = Date.now();
    for (const [offset, label] of [[0, '今天'], [1, '昨天']]) {
      const date = chinaDate(new Date(now - offset * 86400000));
      const day = report?.days?.find(item => item.date === date);
      const partial = day?.state === 'partial';
      const row = make('div', 'traffic-summary-row');
      row.append(make('strong', 'traffic-summary-date', label + ' · ' + date.slice(5).replace('-', '/')));
      for (const [key, caption, value] of [['rx','↓ 入站',day?.rx_bytes], ['tx','↑ 出站',day?.tx_bytes], ['sum','合计',total(day)]]) {
        const cell = make('div', 'traffic-summary-value ' + key);
        cell.append(make('small', '', caption), make('strong', '', bytes(value)));
        row.append(cell);
      }
      const status = day?.state === 'complete' ? '完整' : day ? dayLabel(day) : reportLabel(report) || '暂无有效采样';
      row.append(make('span', partial ? 'traffic-summary-status traffic-badge' : 'traffic-summary-status', status));
      if (partial) {
        const reasons = (day.reasons || []).map(reason => gapLabels[reason] || '统计不完整');
        row.append(make('small', 'traffic-summary-reason', [...new Set(reasons), '仅显示已计入的流量'].join(' · ')));
      }
      comparison.append(row);
    }
    daily.replaceChildren(comparison);
    const note = failed ? '更新失败 · ' + (report ? '保留截至 ' + when(report.updated_at) + ' 的数据' : '暂未取得流量数据') : reportLabel(report);
    if (note) daily.append(make('p', 'traffic-state', note));
    if (failed) { const button = make('button', 'traffic-retry', '重试流量读取'); button.addEventListener('click', retry); daily.append(button); }
    if (report?.days?.length) {
      const legend = make('p', 'traffic-legend'); legend.append(make('span', 'rx', '■ 入站'), make('span', 'tx', '■ 出站')); daily.append(legend);
      const inspection = make('div', 'traffic-inspection'); inspection.setAttribute('aria-live', 'polite');
      const visualization = chart(report, inspection), positionKey = nodeID + ':' + days;
      daily.append(visualization, inspection, dailyTable(nodeID, report.days));
      visualization.scrollLeft = chartPositions.get(positionKey) ?? visualization.scrollWidth;
      visualization.addEventListener('scroll', () => chartPositions.set(positionKey, visualization.scrollLeft));
      inspect(current || report.days.at(-1), inspection);
      const known = report.days.filter(valid);
      daily.append(make('p', 'traffic-period-total', '所选 ' + days + ' 天已知合计 ' + (known.length ? bytes(known.reduce((sum, day) => sum + total(day), 0)) : '—') + '；部分数据未补齐缺口。'));
    }
    daily.append(make('p', 'traffic-footnote', '主公网网卡观测，包含经过该网卡的代理、SSH、测速等流量。正常短采样区间跨零点按时间分摊；商家账单的计费方向、周期和单位可能不同。'));
  }
  function detail(nodeID, days, context, options = {}) {
    const host = make('section', 'panel traffic-detail'); host.id = 'daily-traffic';
    const {header, meta} = detailHeading(nodeID, days), daily = make('div');
    const cycle = options.cycle ? trafficCycle(nodeID, context, options.editPlan && !context.preserve) : null;
    host.append(header);
    if (cycle) host.append(cycle.host);
    host.append(daily);
    const key = nodeID + ':' + days;
    const paint = (report, failed) => paintDetail(daily, meta, report, nodeID, days, loadDaily, failed);
    async function loadDaily() {
      try {
        const report = await context.request('/api/ui/v1/nodes/' + encodeURIComponent(nodeID) + '/traffic?days=' + days);
        if (!context.current()) return;
        remember(key, report); paint(report, false);
        if (options.focus && !context.preserve) {
          const topbarHeight = document.querySelector('.topbar')?.getBoundingClientRect().height ?? 0;
          host.style.scrollMarginTop = (Math.ceil(topbarHeight) + 8) + 'px';
          host.scrollIntoView?.({block:'start'});
        }
      } catch (error) {
        if (!context.current()) return;
        if (error.status === 401 || error.status === 403) throw error;
        paint(reports.get(key), true);
      }
    }
    paint(reports.get(key), false);
    return {host, load: () => Promise.all([loadDaily(), cycle?.load()])};
  }
  window.TinyProbeTraffic = {card, cycleCard, loadOverview, detail};
})();
