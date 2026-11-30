import assert from 'node:assert/strict';
import {test} from 'node:test';
import {parseIperf, MAX_FILE_BYTES} from './iperf-result.mjs';

// Synthetic records: no real client address, hostname, cookie or system info.
function fixture(protocol = 'UDP') {
  const bytes = protocol === 'TCP' ? 12500000 : 12390000;
  const rx = {sender:false, start:0, end:10, seconds:10, bytes, bits_per_second:bytes * 8 / 10, packets:10436, lost_packets:111, lost_percent:111/10656*100, jitter_ms:1.2561};
  const test_start = {protocol, reverse:1, bidir:0, num_streams:1, omit:0, bytes:0, blocks:0, duration:10, target_bitrate:10000000};
  const start = {test_start, version:'iperf 3.21', cookie:'fixture-cookie-123456', timestamp:{timesecs:1789569376}, connecting_to:{host:'192.0.2.1',port:53971}, connected:[{remote_host:'192.0.2.1',remote_port:53971}]};
  const intervals = [0,1].map(i => { const sum={sender:false, omitted:false, start:i*5,end:(i+1)*5,seconds:5,bytes:bytes/2,packets:5218,lost_packets:i?56:55}; return {streams:[{...sum}],sum}; });
  const server_output_json = {start:{cookie:start.cookie,version:'iperf 3.12',test_start:{...test_start},connected:[{local_host:'192.0.2.1',local_port:53971}]},end:{sum_sent:{sender:true,retransmits:0,seconds:10,bytes}}};
  return {start,intervals,end:{sum_received:rx},server_output_json};
}
const parse = (value, protocol) => parseIperf(JSON.stringify(value), protocol);

test('TCP uses receiver bytes/time, optional matching sender retransmissions', () => {
  const input = fixture('TCP'), result = parse(input,'TCP');
  assert.equal(result.receivedMbps,10); assert.equal(result.retransmits,0); assert.equal(result.lossPercent,null);
  assert.equal(result.serverVersion,'iperf 3.12'); assert.equal(result.targetMbps,10);
  assert.ok(!('cookie' in result)); assert.ok(!('local_host' in result));
  delete input.server_output_json; assert.equal(parse(input).retransmits,null);
  input.server_output_json = fixture().server_output_json; // Different protocol: must not reuse.
  assert.equal(parse(input).retransmits,null);
  for (const change of [{duration:60},{num_streams:16},{target_bitrate:50000000}]) {
    const mismatch=fixture('TCP'); Object.assign(mismatch.server_output_json.start.test_start,change);
    assert.equal(parse(mismatch).retransmits,null);
  }
  for (const broken of [[null],{length:1}]) { const bad=fixture('TCP'); bad.server_output_json.start.connected=broken; assert.equal(parse(bad).retransmits,null); }
});
test('UDP resolves the real observed percentage mismatch from receiver counts', () => {
  const result = parse(fixture(),'UDP');
  assert.equal(result.receivedMbps,9.912); assert.equal(result.lossPercent,111/10436*100);
  assert.equal(result.jitterMS,1.2561); assert.equal(result.packets,10436);
  assert.ok(result.warnings.some(x=>x.includes('百分比')));
});
test('negative interval loss is preserved as out-of-order recovery, not clamped', () => {
  const input=fixture(); input.intervals[0].sum.lost_packets=-2; input.intervals[1].sum.lost_packets=113;
  input.intervals[0].streams[0].lost_packets=-2; input.intervals[1].streams[0].lost_packets=113;
  assert.equal(parse(input).lostPackets,111);
});
test('failure and server-side root output cannot look like a successful client', () => {
  const input=fixture(); input.error='secret attacker message';
  assert.throws(()=>parse(input), /失败/);
  assert.throws(()=>parse(fixture().server_output_json), /客户端/);
  const server=fixture(); delete server.start.connecting_to; assert.throws(()=>parse(server), /客户端/);
});
test('unsupported modes and wrong protocol fail closed', () => {
  for (const change of [{reverse:0},{bidir:1},{num_streams:2},{omit:1},{bytes:100},{bytes:'invalid'},{blocks:null},{blocks:1},{duration:2},{duration:61}]) {
    const input=fixture(); Object.assign(input.start.test_start,change); assert.throws(()=>parse(input));
  }
  assert.throws(()=>parse(fixture(),'TCP'), /协议/);
});
test('missing, empty, nonnumeric and inconsistent reception is not zero', () => {
  for (const change of [{bytes:0},{bytes:null},{bytes:'12390000'},{seconds:0},{seconds:8},{packets:null},{packets:0},{lost_packets:99999},{sender:true}]) {
    const input=fixture(); Object.assign(input.end.sum_received,change); assert.throws(()=>parse(input));
  }
  for (const change of [{bytes:1},{start:2},{seconds:0},{sender:true},{omitted:true},{lost_packets:NaN},{packets:0}]) {
    const input=fixture(); Object.assign(input.intervals[0].sum,change); assert.throws(()=>parse(input));
  }
  const missing=fixture(); delete missing.end.sum_received; assert.throws(()=>parse(missing));
  const badStream=fixture(); badStream.intervals[0].streams[0].bytes=0; assert.throws(()=>parse(badStream),/单流/);
  const coerced=fixture(); coerced.end.sum_received.end='10'; assert.throws(()=>parse(coerced));
});
test('optional absent values are unknown; unsafe numbers, over-limit and malformed input rejected', () => {
  const input=fixture(); delete input.start.timestamp; delete input.end.sum_received.jitter_ms;
  const result=parse(input); assert.equal(result.observedAt,null); assert.equal(result.jitterMS,null);
  input.intervals[0].sum.bytes=Number.MAX_SAFE_INTEGER+1; assert.throws(()=>parse(input));
  assert.throws(()=>parseIperf(' '.repeat(MAX_FILE_BYTES+1)), /2 MiB/);
  assert.throws(()=>parseIperf('中'.repeat(MAX_FILE_BYTES/2)), /2 MiB/);
  assert.throws(()=>parseIperf('{}\n{}'), /JSON/);
  assert.throws(()=>parseIperf('null'));
});
test('unknown keys are never copied into normalized output, strings remain plain text', () => {
  const input=fixture(); input.start.version='<img src=x onerror=alert(1)>'; input.__proto_payload__={polluted:true};
  const result=parse(input); assert.equal(result.clientVersion,input.start.version); assert.ok(!('__proto_payload__' in result));
});

test('UI replacement, clear and stale File.text promises never resurrect old data', async () => {
  class Element {
    constructor() { this.children=[]; this.listeners={}; this.disabled=false; this.value=''; this.files=[]; }
    set textContent(text) { this.children=[String(text)]; }
    get textContent() { return this.children.map(x=>typeof x==='string'?x:x.textContent).join(' '); }
    append(...items) { this.children.push(...items); }
    replaceChildren(...items) { this.children=items; }
    addEventListener(name,fn) { this.listeners[name]=fn; }
  }
  const ids={}; for(const key of ['tcp','udp'])for(const suffix of ['file','clear','status','result'])ids['#'+key+'-'+suffix]=new Element();
  ids['#comparison-note']=new Element();
  globalThis.document={createElement:()=>new Element(),querySelector:id=>ids[id]};
  const pageEvents={}; globalThis.window={addEventListener:(type,fn)=>{pageEvents[type]=fn;}};
  await import('./local-test.mjs');
  const input=ids['#udp-file'], status=ids['#udp-status'], host=ids['#udp-result'], clear=ids['#udp-clear'];
  const choose=(text,name='result.json',size=3000)=>{input.files=[{name,size,text:async()=>text}];return input.listeners.change();};
  await choose(JSON.stringify(fixture()),'<img onerror=alert(1)>.json');
  assert.ok(status.textContent.includes('<img')); assert.ok(host.textContent.includes('1.06 %'));
  await choose('{bad'); assert.equal(host.children.length,0); assert.ok(status.className.includes('error'));
  let finish; input.files=[{name:'late.json',size:50,text:()=>new Promise(resolve=>{finish=resolve;})}];
  const late=input.listeners.change(); clear.listeners.click(); finish(JSON.stringify(fixture())); await late;
  assert.ok(!host.textContent.includes('1.06')); assert.ok(status.textContent.includes('已清空'));
  input.files=[{name:'old.json',size:50,text:()=>new Promise(resolve=>{finish=resolve;})}];
  const old=input.listeners.change(); await choose(JSON.stringify(fixture()),'new.json'); finish('{}'); await old;
  assert.ok(status.textContent.includes('new.json')); assert.ok(host.textContent.includes('1.06'));
  await choose('', 'large.json', MAX_FILE_BYTES+1); assert.equal(host.children.length,0); assert.ok(status.textContent.includes('2 MiB'));
  clear.listeners.click(); assert.equal(clear.disabled,true);
  await choose(JSON.stringify(fixture())); pageEvents.pagehide();
  assert.ok(!host.textContent.includes('1.06')); assert.equal(clear.disabled,true);
  await choose(JSON.stringify(fixture())); pageEvents.pageshow({persisted:true});
  assert.ok(!host.textContent.includes('1.06'));
  delete globalThis.document;
  delete globalThis.window;
});
