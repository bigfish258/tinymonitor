// This module only interprets user-selected files; it never runs a test or sends data.
export const MAX_FILE_BYTES = 2 * 1024 * 1024;
const record = value => value !== null && typeof value === 'object' && !Array.isArray(value);
const finite = value => typeof value === 'number' && Number.isFinite(value);
const count = value => Number.isSafeInteger(value) && value >= 0;
const zero = value => value === undefined || value === 0;
const requireThat = (ok, message) => { if (!ok) throw new Error(message); };
const close = (a, b, tolerance = 0.002) => finite(a) && finite(b) && Math.abs(a - b) <= tolerance;
const label = (value, fallback = '未提供') => typeof value === 'string' && value.length > 0 && value.length <= 160 ? value : fallback;

export function parseIperf(text, expectedProtocol) {
  requireThat(typeof text === 'string' && text.length <= MAX_FILE_BYTES && new TextEncoder().encode(text).length <= MAX_FILE_BYTES, '文件超过 2 MiB 限制。');
  let data;
  try { data = JSON.parse(text); } catch { throw new Error('不是有效的单份 iperf3 JSON，请使用 -J 输出。'); }
  requireThat(record(data) && (!('error' in data) || data.error === null), '该文件记录了失败或中断的测试，不能作为完成结果。');
  const start = data.start, end = data.end;
  requireThat(record(start) && record(start.connecting_to) && record(start.test_start) && record(end), '缺少客户端结果；请导入本机 -J 文件，不是 VPS 服务端输出。');
  const test = start.test_start, rx = end.sum_received;
  requireThat(['TCP', 'UDP'].includes(test.protocol) && (!expectedProtocol || test.protocol === expectedProtocol), '协议不匹配，请选择对应的 TCP 或 UDP 文件。');
  requireThat((test.reverse === 1 || test.reverse === true) && (zero(test.bidir) || test.bidir === false) && test.num_streams === 1, '第一版仅支持单流反向测试（-R -P 1），不支持上行或双向。');
  requireThat(test.omit === 0 && zero(test.bytes) && zero(test.blocks) && Number.isInteger(test.duration) && test.duration >= 5 && test.duration <= 60, '仅支持 5–60 秒、无预热、按时长运行的测试。');
  requireThat(finite(test.target_bitrate) && test.target_bitrate >= 0, '缺少有效目标速率，不能判断限速口径。');
  requireThat(Array.isArray(start.connected) && start.connected.length === 1, '缺少唯一的连接记录。');
  const connection = start.connected[0];
  requireThat(record(connection) && typeof connection.remote_host === 'string' && connection.remote_host.length > 0 && connection.remote_host.length <= 160 && count(connection.remote_port) && connection.remote_port > 0 && connection.remote_port <= 65535 && connection.remote_port === start.connecting_to.port, '连接目标或端口不完整。');
  requireThat(record(rx) && rx.sender === false && count(rx.bytes) && rx.bytes > 0 && finite(rx.seconds) && rx.seconds > 0, '没有有效的本机接收统计，不能用发送端或零值代替。');
  requireThat(close(rx.start, 0) && finite(rx.end) && close(rx.end - rx.start, rx.seconds) && rx.seconds >= test.duration - 0.5 && rx.seconds <= test.duration + 2, '接收窗口不完整或与配置时长不符。');
  requireThat(Array.isArray(data.intervals) && data.intervals.length > 0 && data.intervals.length <= 120, '缺少完整区间数据，或超过 120 个区间。');

  let bytes = 0, packets = 0, lost = 0, cursor = 0;
  for (const interval of data.intervals) {
    const sum = interval?.sum;
    requireThat(record(sum) && sum.sender === false && sum.omitted === false && Array.isArray(interval.streams) && interval.streams.length === 1 && interval.streams[0]?.sender === false, '区间不是单流客户端接收记录。');
    requireThat(count(sum.bytes) && finite(sum.seconds) && sum.seconds > 0 && close(sum.start, cursor) && finite(sum.end) && close(sum.end - sum.start, sum.seconds), '接收区间缺失、重叠或计数无效。');
    const stream = interval.streams[0];
    requireThat(stream.bytes === sum.bytes && close(stream.start, sum.start) && close(stream.end, sum.end) && close(stream.seconds, sum.seconds) && stream.omitted === false, '单流统计与区间汇总不一致。');
    bytes += sum.bytes;
    requireThat(count(bytes), '接收字节超出可精确计算范围。');
    cursor = sum.end;
    if (test.protocol === 'UDP') {
      // Late/out-of-order arrivals may reduce the loss counter in an interval.
      requireThat(count(sum.packets) && Number.isSafeInteger(sum.lost_packets) && stream.packets === sum.packets && stream.lost_packets === sum.lost_packets, 'UDP 区间缺少有效接收计数，或与单流计数不一致。');
      packets += sum.packets; lost += sum.lost_packets;
      requireThat(count(packets) && Number.isSafeInteger(lost), 'UDP 计数超出可精确计算范围。');
    }
  }
  requireThat(bytes === rx.bytes && close(cursor, rx.seconds), '接收区间与最终字节/时长汇总不一致。');
  const warnings = [];
  const bps = bytes * 8 / rx.seconds;
  if (!finite(rx.bits_per_second) || Math.abs(rx.bits_per_second - bps) > Math.max(1, bps * 0.001)) warnings.push('原始实收速率缺失或与接收字节/时长不一致，已按接收计数复算。');
  let lossPercent = null, jitterMS = null, retransmits = null;
  if (test.protocol === 'UDP') {
    requireThat(count(rx.packets) && count(rx.lost_packets) && packets === rx.packets && lost === rx.lost_packets && lost <= packets && lost >= 0, 'UDP 区间与最终接收计数冲突，无法给出可信丢包率。');
    if (packets > 0) lossPercent = lost / packets * 100;
    else warnings.push('没有可计算的接收包数，丢包率未知。');
    if (lossPercent !== null && (!finite(rx.lost_percent) || Math.abs(rx.lost_percent - lossPercent) > 0.01)) warnings.push('原始丢包百分比与接收窗口计数不一致；此处按总丢失 / 总包数复算，不平均逐秒百分比。');
    if (finite(rx.jitter_ms) && rx.jitter_ms >= 0) jitterMS = rx.jitter_ms;
    else warnings.push('接收端抖动缺失，显示为未提供。');
  }
  const server = data.server_output_json;
  let serverVersion = '未提供';
  // Only use optional sender metrics when the embedded report belongs to this session.
  const serverTest = server?.start?.test_start;
  const matchingServer = record(server) && !server.error && record(server.start) && typeof start.cookie === 'string' && start.cookie.length >= 8 && server.start.cookie === start.cookie && record(serverTest) && ['protocol','reverse','num_streams','duration','omit','target_bitrate'].every(key => serverTest[key] === test[key]) && zero(serverTest.bytes) && zero(serverTest.blocks) && (zero(serverTest.bidir) || serverTest.bidir === false) && Array.isArray(server.start.connected) && server.start.connected.length === 1 && record(server.start.connected[0]) && server.start.connected[0].local_host === connection.remote_host && server.start.connected[0].local_port === connection.remote_port;
  if (matchingServer) {
    serverVersion = label(server.start.version);
    const tx = server.end?.sum_sent;
    if (test.protocol === 'TCP' && record(tx) && tx.sender === true && count(tx.bytes) && tx.bytes > 0 && finite(tx.seconds) && tx.seconds >= test.duration - 0.5 && tx.seconds <= test.duration + 3 && count(tx.retransmits)) retransmits = tx.retransmits;
  } else if (server != null) warnings.push('嵌套服务端报告无法与本次连接匹配，不采用其版本或重传数据。');
  const seconds = start.timestamp?.timesecs;
  const observedAt = finite(seconds) && seconds >= 946684800 && seconds <= 4102444800 ? new Date(seconds * 1000).toISOString() : null;
  if (!observedAt) warnings.push('文件没有可用测试时间，不以导入时间代替。');
  return {
    protocol: test.protocol, peer: connection.remote_host, port: connection.remote_port,
    observedAt, durationSeconds: rx.seconds, configuredSeconds: test.duration,
    targetMbps: test.target_bitrate === 0 ? null : test.target_bitrate / 1e6,
    receivedMbps: bps / 1e6, receivedBytes: rx.bytes,
    lossPercent, lostPackets: test.protocol === 'UDP' ? lost : null,
    packets: test.protocol === 'UDP' ? packets : null, jitterMS, retransmits,
    clientVersion: label(start.version), serverVersion, warnings,
  };
}
