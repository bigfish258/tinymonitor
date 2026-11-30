const form=document.querySelector('#login-form'),password=document.querySelector('#password'),submit=document.querySelector('#submit'),message=document.querySelector('#message');
function destination(){
  const raw=new URLSearchParams(location.search).get('next')||'/';
  try{const url=new URL(raw,location.origin);if(!raw.startsWith('/')||raw.startsWith('//')||raw.includes('\\')||url.origin!==location.origin||!['/','/local-test'].includes(url.pathname))return '/';if(!url.hash)url.hash=location.hash;return url.pathname+url.search+url.hash;}catch{return '/';}
}
document.querySelector('#toggle-password').addEventListener('click',event=>{const shown=password.type==='password';password.type=shown?'text':'password';event.currentTarget.textContent=shown?'隐藏':'显示';event.currentTarget.setAttribute('aria-pressed',String(shown));});
if(new URLSearchParams(location.search).get('expired')==='1'){message.hidden=false;message.textContent='登录已失效，请重新登录。';}
form.addEventListener('submit',async event=>{
 event.preventDefault();if(submit.disabled)return;
 submit.disabled=true;submit.textContent='正在登录…';message.hidden=true;
 try{
  const response=await fetch('/api/auth/login',{method:'POST',credentials:'same-origin',cache:'no-store',headers:{'Content-Type':'application/json'},body:JSON.stringify({username:document.querySelector('#username').value,password:password.value}),signal:AbortSignal.timeout(12000)});
  password.value='';
  if(response.status===204){location.replace(destination());return;}
  message.textContent=response.status===401?'用户名或密码不正确。':response.status===429?'尝试次数过多，请稍后再试。':response.status===400?'请检查账号和密码的长度。':'暂时无法登录，请重试。';
 }catch{password.value='';message.textContent='暂时无法连接，请重试。';}
 message.hidden=false;submit.disabled=false;submit.textContent='登录';
});
