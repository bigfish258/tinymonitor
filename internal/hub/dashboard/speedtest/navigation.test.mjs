import assert from 'node:assert/strict';
import {mountSpeedtest} from './online-test.mjs';

const calls=[];
globalThis.fetch=(url,options)=>{
  calls.push({url,options});
  return new Promise((resolve,reject)=>options.signal.addEventListener('abort',()=>reject(new Error('aborted')),{once:true}));
};
function root(){
  const nodes=new Map();
  return {
    getElementById(id){
      if(!nodes.has(id))nodes.set(id,{textContent:'',value:'',dataset:{},hidden:false,disabled:false});
      return nodes.get(id);
    },
    querySelector(){return {className:''};}
  };
}
for(const params of [new URLSearchParams(),new URLSearchParams('task=existing-task')]){
  const view=root();
  const dispose=mountSpeedtest(view,params);
  const call=calls.at(-1);
  assert.equal(call.options.method,'GET','opening a page must never create a task');
  assert.ok(call.url.endsWith(params.has('task')?'/tasks/existing-task':'/nodes'));
  dispose();
  assert.equal(call.options.signal.aborted,true,'leaving aborts page reads');
  assert.equal(view.getElementById('code').textContent,'');
  assert.equal(view.getElementById('command').textContent,'');
  await Promise.resolve();await Promise.resolve();
}
assert.equal(calls.length,2,'each mount makes only its intended read');
console.log('PASS: page mount is read-only, task link restoration, leave aborts and clears credentials');
