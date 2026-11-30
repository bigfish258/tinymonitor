(()=>{
 const originalFetch=window.fetch.bind(window);let enabled=false,ending=false,expiryTimer;
 const channel=typeof BroadcastChannel==='function'?new BroadcastChannel('tinyprobe-login'):null;
 function leave(expired=true,broadcast=true){
  if(ending)return;ending=true;clearTimeout(expiryTimer);if(broadcast)channel?.postMessage('logout');
  document.body.replaceChildren();
  const next=location.pathname+location.search+location.hash;
  location.replace('/login?next='+encodeURIComponent(next)+(expired?'&expired=1':''));
 }
 window.fetch=async(...args)=>{const response=await originalFetch(...args);if(enabled&&response.status===401)leave();return response;};
 channel?.addEventListener('message',event=>{if(event.data==='logout'&&enabled)leave(false,false);});
 async function check(){
  try{
   const response=await originalFetch('/api/auth/session',{cache:'no-store',credentials:'same-origin',signal:AbortSignal.timeout(10000)});
   if(response.status===401){leave();return;}
   if(!response.ok)return;
   const data=await response.json();enabled=true;
   clearTimeout(expiryTimer);expiryTimer=setTimeout(()=>leave(),Math.max(0,new Date(data.expires_at).getTime()-Date.now()));
   if(document.querySelector('#logout'))return;
   const host=document.querySelector('.account-area')||document.querySelector('header .bar');if(!host)return;
   const button=document.createElement('button');button.id='logout';button.className='button';button.type='button';button.textContent='退出登录';
   button.addEventListener('click',async()=>{button.disabled=true;try{const response=await originalFetch('/api/auth/logout',{method:'POST',credentials:'same-origin',signal:AbortSignal.timeout(10000)});if(response.ok||response.status===401){leave(false);return;}}catch{}button.disabled=false;button.textContent='退出失败，重试';});host.append(button);
  }catch{}
 }
 document.addEventListener('visibilitychange',()=>{if(document.visibilityState==='visible'&&enabled)check();});
 window.addEventListener('pagehide',()=>{if(enabled)document.body.hidden=true;});
 window.addEventListener('pageshow',event=>{if(event.persisted&&enabled)location.reload();});
 check();
})();
