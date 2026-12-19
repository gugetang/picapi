
const $=id=>document.getElementById(id);
async function api(method,path,body){
  const opt={method,headers:{'X-Picapi-Admin':'1'}};
  if(body!==undefined){opt.headers['Content-Type']='application/json';opt.body=JSON.stringify(body);}
  const r=await fetch(path,opt);
  let data={};try{data=await r.json();}catch(e){}
  return {status:r.status,data};
}
function tip(id,msg,ok){const el=$(id);el.textContent=msg||'';el.className='tip '+(ok?'ok':'err');}
function show(id,on){$(id).style.display=on?'':'none';}

async function init(){
  const {data}=await api('GET','/admin/api/status');
  if(!data.initialized && !data.authed){
    $('title').textContent='首次注册';
    show('registerCard',true);show('loginCard',false);show('settingsWrap',false);
    return;
  }
  if(!data.authed){
    $('title').textContent='管理员登录';
    show('registerCard',false);show('loginCard',true);show('settingsWrap',false);
    if(data.username)$('loginUser').value=data.username;
    return;
  }
  $('title').textContent='设置';
  show('registerCard',false);show('loginCard',false);show('settingsWrap',true);
  $('logoutWrap').style.display='';
  await loadSettings();
}

async function loadSettings(){
  const {status,data}=await api('GET','/admin/api/settings');
  if(status!==200){tip('saveTip',data.error||'加载设置失败');return;}
  const s=data.settings;
  $('picDir').value=s.pic_dir||'';
  $('olUrl').value=s.openlist_url||'';
  $('olToken').value='';$('clearToken').checked=false;
  $('olTokenHint').textContent=s.openlist_token_set?'已设置，留空不修改':'未设置；在 OpenList 后台「设置 → 其他 → 令牌」获取';
  $('olDir').value=s.openlist_dir||'/';
  $('olRedirect').checked=!!s.openlist_redirect;
  $('siteName').value=s.site_name||'';
  $('announcement').value=s.announcement||'';
  $('autoCrop').checked=!!s.auto_crop;
  $('rateLimit').value=s.rate_limit||'';
  $('rescanSec').value=s.rescan_sec||60;
  $('aiEnabled').checked=!!s.ai_enabled;
  $('aiProvider').value=s.ai_provider||'openai';
  $('aiBaseUrl').value=s.ai_base_url||'';
  $('aiApiKey').value='';$('clearAiKey').checked=false;
  $('aiKeyHint').textContent=s.ai_api_key_set?'已设置，留空不修改':'未设置则不识别';
  $('aiModel').value=s.ai_model||'';
  $('aiConcurrency').value=s.ai_concurrency||2;
  $('aiDailyLimit').value=s.ai_daily_limit||0;
  const ai=data.ai||{};
  $('aiProgress').textContent=ai.enabled
    ?`识别进度：已识别 ${ai.tagged||0} / 共 ${ai.total||0} · 待识别 ${ai.pending||0} · 失败 ${ai.failed||0} · 今日调用 ${ai.today||0}${ai.daily_limit?(' / 上限 '+ai.daily_limit):''}`
    :'AI 识别未启用';
  const st=data.stats||{};
  $('statsLine').textContent=`当前索引：图片 ${st.images||0} · 图集 ${st.galleries||0} · 分类 ${st.categories||0} · 标签 ${st.tags||0}`;
}

$('regBtn').onclick=async()=>{
  if($('regPass').value!==$('regPass2').value){tip('regTip','两次密码不一致');return;}
  const {status,data}=await api('POST','/admin/api/register',{username:$('regUser').value,password:$('regPass').value});
  if(status!==200){tip('regTip',data.error||'注册失败');return;}
  init();
};
$('loginBtn').onclick=async()=>{
  const {status,data}=await api('POST','/admin/api/login',{username:$('loginUser').value,password:$('loginPass').value});
  if(status!==200){tip('loginTip',data.error||'登录失败');return;}
  init();
};
$('loginPass').addEventListener('keydown',e=>{if(e.key==='Enter')$('loginBtn').click();});
$('logoutLink').onclick=async e=>{e.preventDefault();await api('POST','/admin/api/logout',{});location.reload();};

$('saveBtn').onclick=async()=>{
  tip('saveTip','保存并重新扫描中…',true);
  const body={
    pic_dir:$('picDir').value,openlist_url:$('olUrl').value,
    openlist_token:$('olToken').value,clear_token:$('clearToken').checked,
    openlist_dir:$('olDir').value,openlist_redirect:$('olRedirect').checked,
    site_name:$('siteName').value,announcement:$('announcement').value,
    auto_crop:$('autoCrop').checked,rate_limit:$('rateLimit').value,
    rescan_sec:parseInt($('rescanSec').value,10)||60,
    ai_enabled:$('aiEnabled').checked,ai_provider:$('aiProvider').value,
    ai_base_url:$('aiBaseUrl').value,ai_api_key:$('aiApiKey').value,
    clear_ai_key:$('clearAiKey').checked,ai_model:$('aiModel').value,
    ai_concurrency:parseInt($('aiConcurrency').value,10)||2,
    ai_daily_limit:parseInt($('aiDailyLimit').value,10)||0
  };
  const {status,data}=await api('POST','/admin/api/settings',body);
  if(status!==200){tip('saveTip',data.error||'保存失败');return;}
  tip('saveTip',data.scan_warning||'已保存并重新扫描生效',!data.scan_warning);
  loadSettings();
};
$('resetPassBtn').onclick=async()=>{
  const {status,data}=await api('POST','/admin/api/reset-password',{password:$('newPass').value});
  if(status!==200){tip('resetTip',data.error||'修改失败');return;}
  $('newPass').value='';tip('resetTip','密码已修改',true);
};

// 目录浏览（本地 / 云盘共用渲染）
function renderBrowse(el,data,onPick,onNav){
  el.innerHTML='';
  const cur=document.createElement('div');cur.className='cur';
  const pathSpan=document.createElement('span');pathSpan.textContent=data.path;
  const pick=document.createElement('button');pick.type='button';pick.textContent='选择此目录';
  pick.onclick=()=>{onPick(data.path);el.classList.remove('open');};
  cur.append(pathSpan,pick);el.appendChild(cur);
  const ul=document.createElement('ul');
  if(data.parent){
    const li=document.createElement('li');li.textContent='⬆ 上级目录';
    li.onclick=()=>onNav(data.parent);ul.appendChild(li);
  }
  (data.dirs||[]).forEach(d=>{
    const li=document.createElement('li');li.textContent='📁 '+d.name;
    li.onclick=()=>onNav(d.path);ul.appendChild(li);
  });
  if(!(data.dirs||[]).length&&!data.parent){
    const li=document.createElement('li');li.textContent='（无子目录）';ul.appendChild(li);
  }
  el.appendChild(ul);el.classList.add('open');
}
async function browseLocal(path){
  const el=$('localBrowse');
  const {status,data}=await api('GET','/admin/api/browse-local?path='+encodeURIComponent(path||''));
  if(status!==200){tip('saveTip',data.error||'浏览失败');return;}
  renderBrowse(el,data,p=>{$('picDir').value=p;},browseLocal);
}
$('browseLocalBtn').onclick=()=>browseLocal($('picDir').value);
async function browseCloud(path){
  const el=$('cloudBrowse');
  const body={url:$('olUrl').value,token:$('olToken').value,path:path||'/'};
  const {status,data}=await api('POST','/admin/api/browse-cloud',body);
  if(status!==200){tip('saveTip',data.error||'浏览云盘失败');return;}
  renderBrowse(el,data,p=>{$('olDir').value=p;},browseCloud);
}
$('browseCloudBtn').onclick=()=>browseCloud($('olDir').value||'/');

init();
